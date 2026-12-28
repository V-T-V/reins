package main

// 第五轮第四十四批(2026-12-28):读 JSON 请求体的入口「读之前就限」。
//
// 修前(第四十三批合并之后的主线)这些入口用 json.NewDecoder(req.Body) 不设上限地读:谁拿着一份能用的凭据,POST 一个多大的
// 请求体 Relay 就读多少进内存。真机上逐个入口试(每个入口一个全新的 Relay 进程),64 MiB 的请求体让 15 个入口的私有内存涨
// 257 ~ 452 MiB。修后请求体先套上 http.MaxBytesReader:超过上限回 413、记审计 request_oversized,读到上限(外加标准库为判断
// 超限多拿的 1 个字节)就停。
//
// 这里用到的都是修前修后都有的 API(REST + 审计查询 + 指标快照),可以原样放到修前的代码上跑——修前应当红。
// 用到第四十四批才有的名字(readJSONLimited / humanBytes)的在 body_limit_helper_test.go。

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 第四十四批定下的上限(这里照抄数字:修前没有这些常量,这个文件要能在修前的代码上编译)。
const (
	b44SmallLimit  = 1 << 20
	b44EnrollLimit = 64 << 10
	b44TaskLimit   = 17 << 20
	b44DAGLimit    = 64 << 20
)

// b44Endpoint 一个读 JSON 请求体的入口。
type b44Endpoint struct {
	what string // 进日志 / 审计 / 应答的名字(就是 readJSONLimited 的 what);也是请求的路径(path 非空时除外)
	path string // 请求的路径(脚本库运行入口的 what 是带占位的 "/api/scripts/<name>/run")
	// fields 请求体里这个入口真正认的字段:以 "{" 开头、以逗号结尾(没有字段时只有 "{"),后面直接接 "pad":"…""}"。
	// 都是「解码得出来、但过不了解码后面那道必填校验」的样子——修前把整个请求体读完之后也只会回 400,不落盘、不下发。
	fields string
	limit  int64
	needs  string // script = 库里得先有一份脚本(脚本不存在时在读请求体之前就回 404);update = 版本仓库要启用;
	//            // mtls = 走 mTLS;enroll = 不带凭据(注册令牌在请求体里,审计里不该有操作者)
	token string // 用哪份凭据;空 = 不带
}

func (e b44Endpoint) url(base string) string {
	if e.path != "" {
		return base + e.path
	}
	return base + e.what
}

func b44Endpoints() []b44Endpoint {
	return []b44Endpoint{
		{what: "/api/power", fields: `{"agent_id":"b44-nobody",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/tasks", fields: `{"task_id":"b44-body",`, limit: b44TaskLimit, token: isoAdmin},
		{what: "/api/tasks/stream", fields: `{"task_id":"b44-body",`, limit: b44TaskLimit, token: isoAdmin},
		{what: "/api/tasks/batch", fields: `{"type":"powershell",`, limit: b44TaskLimit, token: isoAdmin},
		{what: "/api/batch", fields: `{"type":"powershell",`, limit: b44TaskLimit, token: isoAdmin},
		{what: "/api/tasks/cancel", fields: `{"reason":"b44",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/dag", fields: `{"name":"b44",`, limit: b44DAGLimit, token: isoAdmin},
		{what: "/api/tunnel/open", fields: `{"tunnel_id":"b44-t",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/tunnel/close", fields: `{"tunnel_id":"b44-t",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/transfer/direct", fields: `{"direction":"download",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/updates/apply", fields: `{"version":"1.0.0",`, limit: b44SmallLimit, needs: "update", token: isoAdmin},
		{what: "/api/shell/input", fields: `{"data_b64":"",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/shell/open", fields: `{"shell":"powershell",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/shell/close", fields: `{"agent_id":"b44-nobody",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/agents/unbind", fields: `{`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/enroll-token", fields: `{`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/agents/revoke", fields: `{`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/scripts/<name>/run", path: "/api/scripts/b44-body.ps1/run", fields: `{`, limit: b44SmallLimit, needs: "script", token: isoAdmin},
		// 注册与续签在读请求体之前没有凭据可验:注册令牌在请求体里,续签的身份是 TLS 层的客户端证书
		{what: "/api/enroll", fields: `{"agent_id":"b44-nobody","token":"nope","csr_pem":"x",`, limit: b44EnrollLimit, needs: "enroll"},
		{what: "/api/renew", fields: `{"csr_pem":"x",`, limit: b44EnrollLimit, needs: "mtls"},
	}
}

// b44ForeverAs 一个永远吐 'a' 的读入端:请求体边发边生成,测试进程里不先拼出几十 MiB 的字符串。
type b44ForeverAs struct{}

func (b44ForeverAs) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

// b44Counting 数着一个读入端一共被读了多少字节(应答先到、请求体没发完的时候,用它核对服务端没有多读)。
type b44Counting struct {
	r io.Reader
	n atomic.Int64
}

func (c *b44Counting) Read(p []byte) (int, error) {
	k, err := c.r.Read(p)
	c.n.Add(int64(k))
	return k, err
}

// b44Reply 一次 POST 的结果。
type b44Reply struct {
	status int
	raw    string
	body   map[string]any
	sent   int64 // 应答到的时候客户端已经发出去的字节数
	sentTo int64 // 再等一小会儿之后一共发出去的字节数(连接被服务端关掉之后,后台的写协程就停了)
}

// b44Post POST 一个 fields + `"pad":"` + pad 个 'a' + `"}` 的请求体。填充放在谁也不认的字段 pad 里:
// 修前的解码照样把整个请求体读完,读完才发现这个字段没用。
func b44Post(t *testing.T, client *http.Client, url, token, fields string, pad int64) b44Reply {
	t.Helper()
	const head, tail = `"pad":"`, `"}`
	// 计数器包住整个请求体(字段、填充、结尾都算):修前 Relay 读完才应答,应答回来的时候这个数就是请求体的总长
	counting := &b44Counting{r: io.MultiReader(strings.NewReader(fields+head), io.LimitReader(b44ForeverAs{}, pad), strings.NewReader(tail))}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", url, counting)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(fields)+len(head)+len(tail)) + pad
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	sent := counting.n.Load()
	time.Sleep(100 * time.Millisecond)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return b44Reply{status: resp.StatusCode, raw: string(raw), body: m, sent: sent, sentTo: counting.n.Load()}
}

// b44Want413 超限的请求体应当回 413,应答是完整的一段 JSON、说清是哪个入口、上限多少、大东西该走哪条路。
func b44Want413(t *testing.T, res b44Reply, e b44Endpoint, what string) {
	t.Helper()
	if res.status != http.StatusRequestEntityTooLarge {
		t.Errorf("%s:状态码 = %d,期望 413(响应: %.200s)", what, res.status, res.raw)
		return
	}
	msg, _ := res.body["error"].(string)
	if msg == "" {
		t.Errorf("%s:413 的应答应当是一段带 error 的 JSON,得到: %.200s(应答写了两段?)", what, res.raw)
		return
	}
	for _, want := range []string{e.what, "上限", "文件传输"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%s:应答应当提到 %q,得到: %q", what, want, msg)
		}
	}
}

// b44Client 这个文件里自己发的请求都走它:带超时。不用 http.DefaultClient——请求卡住的时候要变成一条带原因的失败,
// 而不是一直等到 go test 的总超时(门禁里有一次:测试进程在第 3 条用例上挂了 15 分钟,运行器的输出里看不出卡在哪)。
var b44Client = &http.Client{Timeout: 60 * time.Second}

// b44Request 发一次 REST 请求,约定与 isoRequest 相同(body 为 string 时原样发送,否则 JSON 编码),走带超时的客户端。
func b44Request(t *testing.T, srv *httptest.Server, method, path, token string, body any) isoResult {
	t.Helper()
	var rd io.Reader
	if body != nil {
		if s, ok := body.(string); ok {
			rd = strings.NewReader(s)
		} else {
			buf, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rd = bytes.NewReader(buf)
		}
	}
	req, err := http.NewRequest(method, srv.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := b44Client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return isoResult{code: resp.StatusCode, body: m, raw: string(raw)}
}

// b44Audit 审计查询的一次快照(不等待):事件为 event、字段 key 的值等于 value 的记录。
func b44Audit(t *testing.T, srv *httptest.Server, event, key, value string) []map[string]any {
	t.Helper()
	res := b44Request(t, srv, "GET", "/api/audit/query?event="+event+"&limit=500", isoAdmin, nil)
	var out []map[string]any
	if entries, _ := res.body["entries"].([]any); entries != nil {
		for _, x := range entries {
			if m, _ := x.(map[string]any); m != nil && m["event"] == event && m[key] == value {
				out = append(out, m)
			}
		}
	}
	return out
}

// b44WaitAudit 等审计里(事件 event、字段 key = value)的记录数达到 n。审计是异步落盘的。
func b44WaitAudit(t *testing.T, srv *httptest.Server, event, key, value string, n int) []map[string]any {
	t.Helper()
	var entries []map[string]any
	b43WaitUntil(t, "审计 "+event+" "+key+"="+value+" 记到 "+strconv.Itoa(n)+" 条", func() bool {
		entries = b44Audit(t, srv, event, key, value)
		return len(entries) >= n
	}, 5*time.Second)
	return entries
}

// b44RenewClient 给 /api/renew 用的 mTLS 客户端:现生成一对密钥 + CSR,让 Relay 自己的 CA 签一张客户端证书
// (签证书的方法修前修后都有)。
func b44RenewClient(t *testing.T, r *Relay, srv *httptest.Server) *http.Client {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const agent = "b44-renew-agent"
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: agent}}, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err := r.ca.SignAgentCSRNoRevoke(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}), agent, time.Hour)
	if err != nil {
		t.Fatalf("签客户端证书: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	tc := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tc.Certificates = []tls.Certificate{pair}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: tc}, Timeout: 60 * time.Second}
}

// b44Harness 一个 Relay,两个监听:普通 HTTP;另一个要求客户端证书(续签走这个)。
type b44Harness struct {
	r     *Relay
	srv   *httptest.Server
	mtls  *httptest.Server
	admin *http.Client // 普通 HTTP,带超时
	renew *http.Client // mTLS
}

func newB44Harness(t *testing.T) *b44Harness {
	t.Helper()
	r, srv, _ := newIsoRelay(t)
	// 脚本库运行入口:脚本不存在时在读请求体之前就回 404,先传一份上去
	isoWantCode(t, b44Request(t, srv, "POST", "/api/scripts", isoAdmin, map[string]any{"name": "b44-body.ps1", "content": "Write-Output b44"}),
		http.StatusCreated, "上传脚本")
	// 自更新入口:版本仓库没启用时在读请求体之前就回 503
	repo, err := NewUpdateRepo(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r.WithUpdateRepo(repo)

	// mTLS 监听:与 Relay 的数据面一样,客户端证书就是身份
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	mtls := httptest.NewUnstartedServer(mux)
	pool := x509.NewCertPool()
	pool.AddCert(r.ca.RootCert())
	mtls.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12}
	mtls.StartTLS()
	t.Cleanup(mtls.Close)
	return &b44Harness{r: r, srv: srv, admin: &http.Client{Timeout: 60 * time.Second}, mtls: mtls, renew: b44RenewClient(t, r, mtls)}
}

// send 按入口走对应的监听与凭据。
func (h *b44Harness) send(t *testing.T, e b44Endpoint, pad int64) b44Reply {
	t.Helper()
	url, client := e.url(h.srv.URL), h.admin
	if e.needs == "mtls" {
		url, client = e.url(h.mtls.URL), h.renew
	}
	return b44Post(t, client, url, e.token, e.fields, pad)
}

// b44OverLimit 让请求体总长 = e.limit + extra。
func b44OverLimit(e b44Endpoint, extra int64) int64 {
	return e.limit + extra - int64(len(e.fields)) - 9 // `"pad":"` 与 `"}` 一共 9 字节
}

// TestOversizedRequestBodyIsRejectedAtEveryJSONEndpoint 每个入口各发一个「上限 + 64 KiB」的请求体:413,应答说清上限,
// 审计记一条 request_oversized(入口、操作者),被拦计数加一。修前这些请求体被整个读进内存,应答是解码之后的那道校验。
func TestOversizedRequestBodyIsRejectedAtEveryJSONEndpoint(t *testing.T) {
	h := newB44Harness(t)
	for _, e := range b44Endpoints() {
		t.Run(e.what, func(t *testing.T) {
			before := len(b44Audit(t, h.srv, "request_oversized", "type", e.what))
			blocked := num(metrics.Snapshot()["tasks_blocked"])
			res := h.send(t, e, b44OverLimit(e, 64<<10))
			b44Want413(t, res, e, "超限 64 KiB")
			if got := num(metrics.Snapshot()["tasks_blocked"]) - blocked; got != 1 {
				t.Errorf("被拦计数应当加 1,得到 %d", got)
			}

			entries := b44WaitAudit(t, h.srv, "request_oversized", "type", e.what, before+1)
			if len(entries) != before+1 {
				t.Fatalf("审计应当恰好记一条 request_oversized(type=%s),得到 %d 条", e.what, len(entries)-before)
			}
			m := entries[before]
			if detail, _ := m["detail"].(string); !strings.Contains(detail, "请求体超过") || !strings.Contains(detail, "读之前就拒") {
				t.Errorf("审计详情应当说清超了多少、是读之前拒的,得到: %q", detail)
			}
			op, _ := m["operator"].(string)
			tenant, _ := m["tenant"].(string)
			switch e.needs {
			case "mtls", "enroll":
				// 注册不带凭据(令牌在请求体里)、续签的身份在 TLS 层:操作者与租户留空,不冒领
				if op != "" || tenant != "" {
					t.Errorf("%s:审计的操作者 / 租户应当留空,得到 %q / %q", e.what, op, tenant)
				}
			default:
				if op != "admin" || tenant != "" {
					t.Errorf("审计的操作者应当是全局 admin 的标签 admin,得到 %q / %q", op, tenant)
				}
			}
		})
	}
}

// TestOversizedBodyIsAnsweredBeforeTheClientFinishesSending 「读之前就限」的实证:请求体远大于上限时,413 在客户端还没发完的时候
// 就回来了,客户端总共发出去的字节停在上限附近。修前 Relay 把请求体读完才应答——客户端把 64 / 128 MiB 全发完了才等到应答。
func TestOversizedBodyIsAnsweredBeforeTheClientFinishesSending(t *testing.T) {
	h := newB44Harness(t)
	const slack = 32 << 20 // 上限之外允许客户端多发出去的:两边套接字的缓冲 + 服务端应答后顺手读掉的那一点
	for _, e := range b44Endpoints() {
		t.Run(e.what, func(t *testing.T) {
			total := int64(64 << 20)
			if e.limit == b44DAGLimit {
				total = 128 << 20
			}
			res := h.send(t, e, total-int64(len(e.fields))-9)
			b44Want413(t, res, e, "远超上限")
			if res.sent >= total {
				t.Errorf("%s:应答回来的时候客户端已经把整个请求体(%d 字节)发完了——Relay 是读完才应答的", e.what, total)
			}
			if res.sentTo > e.limit+slack {
				t.Errorf("%s:客户端一共发出去 %d 字节,上限 %d + 余量 %d——Relay 读的不止上限", e.what, res.sentTo, e.limit, slack)
			}
			t.Logf("%s:上限 %d 字节;应答到时已发 %d,最后 %d", e.what, e.limit, res.sent, res.sentTo)
		})
	}
}

// TestBodyExactlyAtTheLimitIsReadAndOneByteMoreIsRejected 边界:四档上限各取一个入口,请求体总长正好等于上限的照常读完
// (应答来自解码之后的校验),多一个字节的 413。
func TestBodyExactlyAtTheLimitIsReadAndOneByteMoreIsRejected(t *testing.T) {
	h := newB44Harness(t)
	for _, e := range []b44Endpoint{
		{what: "/api/enroll", fields: `{"agent_id":"b44-nobody","token":"nope","csr_pem":"x",`, limit: b44EnrollLimit, needs: "enroll"},
		{what: "/api/power", fields: `{"agent_id":"b44-nobody",`, limit: b44SmallLimit, token: isoAdmin},
		{what: "/api/tasks", fields: `{"task_id":"b44-body",`, limit: b44TaskLimit, token: isoAdmin},
		{what: "/api/dag", fields: `{"name":"b44",`, limit: b44DAGLimit, token: isoAdmin},
	} {
		t.Run(e.what, func(t *testing.T) {
			before := len(b44Audit(t, h.srv, "request_oversized", "type", e.what))
			exact := h.send(t, e, e.limit-int64(len(e.fields))-9)
			if exact.status == http.StatusRequestEntityTooLarge {
				t.Errorf("%s:请求体正好等于上限(%d 字节)应当照常读完,却回了 413(响应: %.200s)", e.what, e.limit, exact.raw)
			}
			oneMore := h.send(t, e, e.limit+1-int64(len(e.fields))-9)
			b44Want413(t, oneMore, e, "多一个字节")
			// 多一个字节的那次记上之后再看一眼总数:正好等于上限的那次没记
			entries := b44WaitAudit(t, h.srv, "request_oversized", "type", e.what, before+1)
			time.Sleep(150 * time.Millisecond)
			if got := len(b44Audit(t, h.srv, "request_oversized", "type", e.what)) - before; got != 1 || len(entries) != before+1 {
				t.Errorf("%s:多一个字节的请求体应当恰好记一条 request_oversized(等于上限的那条不记),记了 %d 条", e.what, got)
			}
			t.Logf("%s:正好 %d 字节 → %d;多 1 字节 → %d", e.what, e.limit, exact.status, oneMore.status)
		})
	}
}

// TestTaskOverThePayloadLimitStillGetsThePreciseMessage 任务类入口有两道闸,先后分明:任务体序列化后超过 16 MiB、但请求体没超过
// 17 MiB 的,照旧走到第四十一批那道闸——应答说清这条任务多大、审计带任务 ID;请求体超过 17 MiB 的在读之前就拒,审计只有入口
// (还没解码,不知道任务 ID)。修后者的应答与审计;修前 17 MiB 以上的也走前一道闸。
func TestTaskOverThePayloadLimitStillGetsThePreciseMessage(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	const agent = "b44-two-gates"
	b40OfflineBoundAgent(t, r, srv, isoAdmin, agent)
	post := func(id string, n int) b44Reply {
		body := isoTaskBody(id, agent)
		body["type"] = proto.TaskScript
		body["payload"] = b41BigPayload(n)
		res := b44Request(t, srv, "POST", "/api/tasks", isoAdmin, body)
		return b44Reply{status: res.code, raw: res.raw, body: res.body}
	}

	justOver := post("b44-just-over", 16<<20+256<<10)
	if justOver.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("任务体超过 16 MiB:状态码 = %d,期望 413(响应: %.200s)", justOver.status, justOver.raw)
	}
	if msg, _ := justOver.body["error"].(string); !strings.Contains(msg, "任务体过大") || !strings.Contains(msg, "16 MiB") {
		t.Errorf("任务体闸的应答应当说清上限 16 MiB,得到: %q", msg)
	}
	if len(b44WaitAudit(t, srv, "task_oversized", "task_id", "b44-just-over", 1)) != 1 {
		t.Errorf("任务体闸应当记审计 task_oversized,带上任务 ID")
	}

	wayOver := post("b44-way-over", 17<<20+1<<20)
	if wayOver.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("请求体远超 17 MiB:状态码 = %d,期望 413(响应: %.200s)", wayOver.status, wayOver.raw)
	}
	if msg, _ := wayOver.body["error"].(string); !strings.Contains(msg, "请求体过大") || !strings.Contains(msg, "/api/tasks 的上限是 17 MiB") {
		t.Errorf("请求体闸的应答应当说清是请求体的上限、上限是 17 MiB,得到: %q", msg)
	}
	if len(b44WaitAudit(t, srv, "request_oversized", "type", "/api/tasks", 1)) != 1 {
		t.Errorf("请求体闸应当记审计 request_oversized(type=/api/tasks)")
	}
	if got := len(b44Audit(t, srv, "task_oversized", "task_id", "b44-way-over")); got != 0 {
		t.Errorf("请求体在读之前就拒了,不该走到任务体闸的审计(task_oversized 带 ID),得到 %d 条", got)
	}
	if got := b40TaskStatus(t, srv, isoAdmin, "b44-way-over"); got != "" {
		t.Errorf("被拒的任务不该留下记录,状态却是 %q", got)
	}
}

// TestOversizedBodyIsAttributedToTheTenantOperator 审计里的操作者与租户跟着凭据走:租户里的 operator 发的超限请求体,
// 审计记的是 acme/operator,不是全局 admin。
func TestOversizedBodyIsAttributedToTheTenantOperator(t *testing.T) {
	h := newB44Harness(t)
	e := b44Endpoint{what: "/api/tasks", fields: `{"task_id":"b44-body",`, limit: b44TaskLimit, token: isoAcmeOp}
	res := h.send(t, e, b44OverLimit(e, 64<<10))
	b44Want413(t, res, e, "租户 operator")
	entries := b44WaitAudit(t, h.srv, "request_oversized", "type", "/api/tasks", 1)
	if len(entries) != 1 {
		t.Fatalf("审计应当恰好记一条 request_oversized(type=/api/tasks),得到 %d 条", len(entries))
	}
	if op, _ := entries[0]["operator"].(string); op != "acme/operator" {
		t.Errorf("审计的操作者应当是 acme/operator,得到 %q", op)
	}
	if tenant, _ := entries[0]["tenant"].(string); tenant != "acme" {
		t.Errorf("审计的租户应当是 acme,得到 %q", tenant)
	}
}
