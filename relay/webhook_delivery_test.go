package main

// 第五轮第四十三批:webhook 告警真机上量到的几处(修前 = 第四十二批合并之后的主线),每条先对着修前代码跑红。
// 这里只用修前就有的入口(setWebhookURLs / initWebhooks / notifyWebhook / notifyAgentOffline / truncate / webhookClient),
// 整个文件放到修前代码上也编译得过——修前红靠这一点。队列容量、消息正文那种只有修后才有的东西在 webhook_queue_test.go。
//
// 真机上量到的(同一份扫描脚本:修前 6 项过 / 16 项红,修后 22 项全过):启动日志把发不出去的地址也算进「已启用」;文档说支持
// Slack / 钉钉 / 企业微信,实际只会发通用 JSON;发不出去只在 Debug 里说一句(默认级别看不见)、没有指标;
// 40 条告警同时来就是 40 个请求同时压出去;Agent 离线通知里 hostname 恒为空;失败原因在 500 字节处按字节切。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// --- 测试基建 ---

// b43LogSink 把 slog 的默认 logger 换成写进缓冲的 JSON handler(收到 Debug 及以上——断言里明确要 WARN 级的行,
// 修前那几句 Debug 不算「默认级别看得见」)。
type b43LogSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *b43LogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

type b43LogLine struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Raw   string `json:"-"`
}

func (s *b43LogSink) lines() []b43LogLine {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []b43LogLine
	for _, l := range strings.Split(s.buf.String(), "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		var x b43LogLine
		if json.Unmarshal([]byte(l), &x) == nil {
			x.Raw = l
			out = append(out, x)
		}
	}
	return out
}

func b43CaptureLogs(t *testing.T) *b43LogSink {
	t.Helper()
	sink := &b43LogSink{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(sink, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return sink
}

// b43Hit 接收端记下的一次请求。
type b43Hit struct {
	host string // Host 头(按主机名认格式的那条用例要把原主机名带到本地接收端)
	path string
	body map[string]any
}

// b43Recorder 按路径分发状态码的接收端:/fail500、/fail400 → 对应的状态码;/dingerr → 200 + errcode ≠ 0;/slow → 压 200ms;
// /fail/ 开头的 → 500(地址里带 token 的那条用例用);其余 200。
type b43Recorder struct {
	baseURL                string
	mu                     sync.Mutex
	hits                   []b43Hit
	inflight, peak, served atomic.Int64
}

func (r *b43Recorder) record(h b43Hit) {
	r.mu.Lock()
	r.hits = append(r.hits, h)
	r.mu.Unlock()
}

func (r *b43Recorder) byPath(path string) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, h := range r.hits {
		if h.path == path {
			out = append(out, h.body)
		}
	}
	return out
}

func (r *b43Recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.hits)
}

func newB43Recorder(t *testing.T) *b43Recorder {
	t.Helper()
	rec := &b43Recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		rec.record(b43Hit{host: req.Host, path: req.URL.Path, body: body})
		switch {
		case req.URL.Path == "/fail500" || strings.HasPrefix(req.URL.Path, "/fail/"):
			http.Error(w, "boom", http.StatusInternalServerError)
		case req.URL.Path == "/fail400": // 4xx:例如 Slack 收到没有 text 的请求体
			http.Error(w, "no_text", http.StatusBadRequest)
		case req.URL.Path == "/dingerr":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errcode":310000,"errmsg":"keywords Not In Content"}`))
		case req.URL.Path == "/slow":
			n := rec.inflight.Add(1)
			for {
				p := rec.peak.Load()
				if n <= p || rec.peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(200 * time.Millisecond)
			rec.inflight.Add(-1)
			_, _ = w.Write([]byte("ok"))
		default:
			_, _ = w.Write([]byte("ok"))
		}
		rec.served.Add(1)
	}))
	t.Cleanup(srv.Close)
	rec.baseURL = srv.URL
	return rec
}

// b43WaitUntil 轮询到条件成立或超时。
func b43WaitUntil(t *testing.T, what string, cond func() bool, timeout time.Duration) {
	t.Helper()
	end := time.Now().Add(timeout)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s:%v 内没有等到", what, timeout)
}

// b43TargetID 地址的指纹(sha256 前 8 位)——日志里用它认地址,不写地址本身(三家的地址里都带着 token)。
func b43TargetID(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%x", sum[:4])
}

// b43RewriteTransport 把请求改送到本地接收端,Host 头留着原来的主机名(按主机名认格式,不能真去连那三家)。
type b43RewriteTransport struct{ target *url.URL }

func (tr b43RewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = tr.target.Scheme
	clone.URL.Host = tr.target.Host
	clone.Host = req.URL.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// --- 用例 ---

// TestWebhookFormatPrefixesSendWhatEachChatPlatformExpects 带格式前缀的地址,发出去的要合那家的格式:
// Slack 要 text;钉钉 / 企业微信要 msgtype=text + text.content。不带前缀的仍是通用 JSON(与修前相同)。
// 修前:前缀被当成地址的一部分,一个请求都发不出去。
func TestWebhookFormatPrefixesSendWhatEachChatPlatformExpects(t *testing.T) {
	rec := newB43Recorder(t)
	setWebhookURLs([]string{"slack=" + rec.baseURL + "/slack", "dingtalk=" + rec.baseURL + "/ding", "wecom=" + rec.baseURL + "/wecom", rec.baseURL + "/json"})
	t.Cleanup(func() { setWebhookURLs(nil) })

	notifyWebhook("policy_blocked", map[string]any{"agent_id": "a-1", "type": "powershell", "detail": "blocked by policy"})
	b43WaitUntil(t, "四个地址各收到一次", func() bool {
		return len(rec.byPath("/slack")) >= 1 && len(rec.byPath("/ding")) >= 1 && len(rec.byPath("/wecom")) >= 1 && len(rec.byPath("/json")) >= 1
	}, 5*time.Second)

	if b := rec.byPath("/slack")[0]; fmt.Sprint(b["text"]) == "" || !strings.Contains(fmt.Sprint(b["text"]), "policy_blocked") || !strings.Contains(fmt.Sprint(b["text"]), "a-1") {
		t.Errorf("Slack 的地址应收到带 text(说得出是什么事)的消息,得到 %v", b)
	}
	for _, path := range []string{"/ding", "/wecom"} {
		b := rec.byPath(path)[0]
		txt, _ := b["text"].(map[string]any)
		content := ""
		if txt != nil {
			content = fmt.Sprint(txt["content"])
		}
		if b["msgtype"] != "text" || !strings.Contains(content, "policy_blocked") || !strings.Contains(content, "a-1") {
			t.Errorf("%s 的地址应收到 msgtype=text、content 说得出是什么事的消息,得到 %v", path, b)
		}
	}
	if b := rec.byPath("/json")[0]; b["source"] != "reins" || b["event"] != "policy_blocked" {
		t.Errorf("不带前缀的地址应收到通用 JSON(source / event),得到 %v", b)
	}
}

// TestWebhookFormatIsInferredFromTheHost 不带前缀时按主机名认:hooks.slack.com → Slack、oapi.dingtalk.com → 钉钉、
// qyapi.weixin.qq.com → 企业微信;别的主机名仍是通用 JSON。请求改送到本地接收端,不真连那三家。
// 修前:四个地址收到的都是通用 JSON。
func TestWebhookFormatIsInferredFromTheHost(t *testing.T) {
	rec := newB43Recorder(t)
	target, _ := url.Parse(rec.baseURL)
	old := webhookClient
	webhookClient = &http.Client{Transport: b43RewriteTransport{target: target}}
	t.Cleanup(func() { webhookClient = old; setWebhookURLs(nil) })

	setWebhookURLs([]string{"https://hooks.slack.com/services/T000/B000/XXX", "https://oapi.dingtalk.com/robot/send?access_token=abc", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc", "https://ops.example.com/hook"})
	notifyWebhook("task_failed", map[string]any{"agent_id": "a-1", "task_id": "t-1", "error": "boom"})
	b43WaitUntil(t, "四个地址各收到一次", func() bool { return rec.count() >= 4 }, 5*time.Second)

	rec.mu.Lock()
	hits := append([]b43Hit(nil), rec.hits...)
	rec.mu.Unlock()
	seen := map[string]map[string]any{}
	for _, h := range hits {
		seen[h.host] = h.body
	}
	if text, _ := seen["hooks.slack.com"]["text"].(string); !strings.Contains(text, "task_failed") {
		t.Errorf("hooks.slack.com 的地址应收到 Slack 格式(带 text),得到 %v", seen["hooks.slack.com"])
	}
	for host := range map[string]bool{"oapi.dingtalk.com": true, "qyapi.weixin.qq.com": true} {
		if seen[host]["msgtype"] != "text" {
			t.Errorf("%s 的地址应收到 msgtype=text 的消息,得到 %v", host, seen[host])
		}
	}
	if b := seen["ops.example.com"]; b["source"] != "reins" || b["event"] != "task_failed" {
		t.Errorf("别的主机名应收到通用 JSON,得到 %v", b)
	}
}

// TestWebhookBadEntriesAreNamedAtStartupAndSkipped 列表里写坏的地址在启动日志里逐条点名(WARN,默认级别看得见)、
// 不算进「已启用」的个数;写得对的那一项照常发。
// 修前:启动日志只说「已启用 count=N」,把发不出去的也算在 N 里,哪一项坏了不说。
func TestWebhookBadEntriesAreNamedAtStartupAndSkipped(t *testing.T) {
	rec := newB43Recorder(t)
	logs := b43CaptureLogs(t)
	t.Cleanup(func() { setWebhookURLs(nil) })

	initWebhooks("not-a-url, ftp://files.example/hook, " + rec.baseURL + "/hook")
	notifyWebhook("unit_event", map[string]any{"k": "v"})
	b43WaitUntil(t, "写得对的地址收到", func() bool { return len(rec.byPath("/hook")) >= 1 }, 5*time.Second)

	lines := logs.lines()
	warn := func(sub string) bool {
		for _, l := range lines {
			if l.Level == "WARN" && strings.Contains(l.Raw, sub) {
				return true
			}
		}
		return false
	}
	if !warn("not-a-url") || !warn("ftp://files.example/hook") {
		t.Errorf("两个写坏的地址都应在 WARN 行里被点名,日志:%v", lines)
	}
	enabled := false
	for _, l := range lines {
		if l.Level == "INFO" && strings.Contains(l.Msg, "webhook 告警已启用") && strings.Contains(l.Raw, `"count":1`) {
			enabled = true
		}
	}
	if !enabled {
		t.Errorf("「已启用」那行的 count 应只算写得对的那一项(1),日志:%v", lines)
	}
}

// TestWebhookFailureIsCountedAndLogged 发不出去要看得见:对方回 500、回 400、钉钉格式回 200 但 errcode ≠ 0,
// 都记进指标(webhook_failed_total)并在 WARN 行里说清是哪个地址(按指纹,不写地址)、什么原因;发成功的记 webhook_sent_total。
// 修前:失败只在 Debug 里说一句(默认级别看不见),/api/metrics 里没有 webhook 的计数。
func TestWebhookFailureIsCountedAndLogged(t *testing.T) {
	rec := newB43Recorder(t)
	logs := b43CaptureLogs(t)
	u500, u400, uerr, uok := rec.baseURL+"/fail500", rec.baseURL+"/fail400", "dingtalk="+rec.baseURL+"/dingerr", rec.baseURL+"/ok"
	setWebhookURLs([]string{u500, u400, uerr, uok})
	t.Cleanup(func() { setWebhookURLs(nil) })

	before := metrics.Snapshot()
	notifyWebhook("unit_event", map[string]any{"k": "v"})
	b43WaitUntil(t, "四个地址各收到一次", func() bool {
		return len(rec.byPath("/fail500")) >= 1 && len(rec.byPath("/fail400")) >= 1 && len(rec.byPath("/dingerr")) >= 1 && len(rec.byPath("/ok")) >= 1
	}, 5*time.Second)
	b43WaitUntil(t, "指标记上失败", func() bool {
		s := metrics.Snapshot()
		return num(s["webhook_failed_total"]) >= num(before["webhook_failed_total"])+3 && num(s["webhook_sent_total"]) >= num(before["webhook_sent_total"])+1
	}, 5*time.Second)

	lines := logs.lines()
	find := func(id, why string) bool {
		for _, l := range lines {
			if l.Level == "WARN" && strings.Contains(l.Raw, `"target":"`+id+`"`) && strings.Contains(l.Raw, why) {
				return true
			}
		}
		return false
	}
	if !find(b43TargetID(u500), "HTTP 500") {
		t.Errorf("回 500 的那个地址应有一条 WARN(带它的指纹与 HTTP 500),日志:%v", lines)
	}
	if !find(b43TargetID(u400), "HTTP 400") {
		t.Errorf("回 400 的那个地址应有一条 WARN(带它的指纹与 HTTP 400),日志:%v", lines)
	}
	if !find(b43TargetID(rec.baseURL+"/dingerr"), "errcode=310000") {
		t.Errorf("钉钉格式、errcode ≠ 0 的那个地址应有一条 WARN(带 errcode=310000),日志:%v", lines)
	}
}

// num 把 Snapshot 里的数当成 int64(Snapshot 是先有键后有类型,缺键是 nil)。
func num(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

// TestWebhookStormDoesNotOpenUnlimitedConnections 一串告警同时来:同一时刻压向同一个地址的请求有上限(每个地址一个工作协程按先来后到发),
// 且一条不丢。修前每个事件一个协程,40 条同时来就是 40 个请求同时压出去——聊天机器人都有限流。
func TestWebhookStormDoesNotOpenUnlimitedConnections(t *testing.T) {
	rec := newB43Recorder(t)
	setWebhookURLs([]string{rec.baseURL + "/slow"})
	t.Cleanup(func() { setWebhookURLs(nil) })

	const n = 40
	for i := 0; i < n; i++ {
		notifyWebhook("storm", map[string]any{"i": i})
	}
	b43WaitUntil(t, "40 条都送到", func() bool { return int(rec.served.Load()) >= n }, 60*time.Second)
	if p := rec.peak.Load(); p > 4 {
		t.Errorf("同一时刻压向接收端的请求应有个上限(峰值 ≤ 4),实际峰值 %d", p)
	}
}

// TestWebhookOfflineNoticeCarriesTheRegisteredHostname Agent 离线通知里带它注册上来的主机名。
// 修前调用点写死了空串(参数 hostname 从来没人给)。走真实的 Agent 连接:注册(Hostname=wh-host)→ 断开 → 通知。
func TestWebhookOfflineNoticeCarriesTheRegisteredHostname(t *testing.T) {
	sink := startWebhookSink(t)

	relay := NewRelay(Config{Dev: true, Addr: ":0"})
	mux := http.NewServeMux()
	relay.registerHTTP(mux)
	mux.HandleFunc("/agent", relay.handleAgentWS)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, strings.Replace(srv.URL+"/agent", "http://", "ws://", 1), nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("agent 连接失败: %v", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	regEnv, _ := proto.NewEnvelope(proto.TypeRegister, "wh-off-agent", "relay", proto.Register{
		AgentID: "wh-off-agent", Hostname: "wh-host", OS: "linux/amd64", Capabilities: []string{proto.TaskPowerShell},
	})
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(regEnv)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(relay.agents.Snapshot()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("agent 未上线")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := conn.Close(websocket.StatusNormalClosure, "bye"); err != nil {
		t.Fatalf("关闭连接失败: %v", err)
	}
	n := sink.waitEvent(t, "agent_offline")
	if n.Data["hostname"] != "wh-host" {
		t.Errorf("离线通知应带注册上来的主机名 wh-host,得到 %v", n.Data["hostname"])
	}
}

// b43ClosedPort 拿一个此刻没人监听的本机端口(先听上再放掉)——连过去是「连接被拒」。
func b43ClosedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// TestWebhookLogsDoNotContainTheAddressToken 三家的 webhook 地址里都带着 token。没发成功的 WARN 行要让人认得出是哪个地址
// (指纹 + 主机名),但地址本身不能进日志——对方回 500 时如此,连不上时也如此(net/http 的错误信息形如
// `Post "http://…/SECRET…/hook": dial tcp …: connection refused`,地址原样在里面,得把它去掉)。
// 修前:没有 WARN 行,Debug 行把整个地址写进去(这条在修前是红的)。
func TestWebhookLogsDoNotContainTheAddressToken(t *testing.T) {
	rec := newB43Recorder(t)
	logs := b43CaptureLogs(t)
	raw := rec.baseURL + "/fail/services/T000/B000/SECRET-TOKEN-9f3a/hook"
	dead := "http://" + b43ClosedPort(t) + "/services/T000/B000/SECRET-TOKEN-9f3a/hook"
	setWebhookURLs([]string{raw, dead})
	t.Cleanup(func() { setWebhookURLs(nil) })

	notifyWebhook("unit_event", map[string]any{"k": "v"})
	warnFor := func(id string) []string {
		var out []string
		for _, l := range logs.lines() {
			if l.Level == "WARN" && strings.Contains(l.Raw, `"target":"`+id+`"`) {
				out = append(out, l.Raw)
			}
		}
		return out
	}
	b43WaitUntil(t, "两个地址各记了一条 WARN(回 500 的、连不上的)", func() bool {
		return len(warnFor(b43TargetID(raw))) >= 1 && len(warnFor(b43TargetID(dead))) >= 1
	}, 5*time.Second)

	var all string
	for _, l := range logs.lines() {
		all += l.Raw + "\n"
	}
	for _, secret := range []string{"SECRET-TOKEN-9f3a", "/services/T000"} {
		if strings.Contains(all, secret) {
			t.Errorf("日志里不能出现地址(token 或路径)%q,日志:\n%s", secret, all)
		}
	}
	// 认地址靠指纹与主机名
	for _, u := range []string{raw, dead} {
		if w := strings.Join(warnFor(b43TargetID(u)), "\n"); !strings.Contains(w, `"host":"`) || strings.Contains(w, "http://") {
			t.Errorf("WARN 行里应有主机名、不该有地址本身,实际:%s", w)
		}
	}
	// 连不上的那个:留下操作名与原因(dial tcp … refused),去掉地址
	if w := strings.Join(warnFor(b43TargetID(dead)), "\n"); !strings.Contains(w, `"error":"Post: `) || !strings.Contains(strings.ToLower(w), "refus") {
		t.Errorf("连不上的地址:WARN 里应留下操作名与原因、不含地址,实际:%s", w)
	}
}

// TestTruncateKeepsCharactersWhole 截断不能把一个汉字切成两半(修前按字节切,JSON 编码时坏掉的那半个被换成 �)。
func TestTruncateKeepsCharactersWhole(t *testing.T) {
	src := strings.Repeat("错", 300) // 900 字节
	got := truncate(src, 500)
	if !utf8.ValidString(got) {
		t.Errorf("截断后应是完好的 UTF-8,实际尾部字节 % x", got[len(got)-6:])
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("超长应以省略号收尾,得到 %q", got[len(got)-12:])
	}
	if kept := strings.TrimSuffix(got, "..."); utf8.RuneCountInString(kept) != 166 || len(kept) != 498 {
		t.Errorf("应保留 166 个完整的字(498 字节),实际 %d 个字 %d 字节", utf8.RuneCountInString(kept), len(kept))
	}
	if short := truncate(strings.Repeat("错", 100), 500); short != strings.Repeat("错", 100) {
		t.Errorf("不超长应原样")
	}
}

// TestTaskFailedWebhookCarriesExitCodeAndStderrTail 任务失败通知里带退出码与 stderr 的末尾(不切坏字)。
// 修前只有一句 Error——真机上就是「exit exit status 1」,收到告警的人不知道为什么失败。真 WS 假 Agent 走全链路。
func TestTaskFailedWebhookCarriesExitCodeAndStderrTail(t *testing.T) {
	sink := startWebhookSink(t)

	relay := NewRelay(Config{Dev: true, Addr: ":0"})
	mux := http.NewServeMux()
	relay.registerHTTP(mux)
	mux.HandleFunc("/agent", relay.handleAgentWS)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, strings.Replace(srv.URL+"/agent", "http://", "ws://", 1), nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("agent 连接失败: %v", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	regEnv, _ := proto.NewEnvelope(proto.TypeRegister, "wh-fail-agent", "relay", proto.Register{
		AgentID: "wh-fail-agent", Hostname: "wh-host", OS: "linux/amd64", Capabilities: []string{proto.TaskPowerShell},
	})
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(regEnv)); err != nil {
		t.Fatal(err)
	}
	stderr := "line one\r\n" + strings.Repeat("错", 300)
	go func() {
		for {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var env proto.Envelope
			if json.Unmarshal(data, &env) == nil && env.Type == proto.TypeTaskRequest {
				var task proto.TaskRequest
				_ = env.Decode(&task)
				resEnv, _ := proto.NewEnvelope(proto.TypeTaskResult, "wh-fail-agent", "relay", proto.TaskResult{
					TaskID: task.TaskID, Success: false, ExitCode: 1, Error: "exit exit status 1", Stderr: stderr,
				})
				_ = conn.Write(ctx, websocket.MessageText, mustJSON(resEnv))
			}
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for len(relay.agents.Snapshot()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("agent 未上线")
		}
		time.Sleep(10 * time.Millisecond)
	}
	taskBody, _ := json.Marshal(map[string]any{
		"task_id": "webhook-fail-2", "agent_id": "wh-fail-agent", "type": proto.TaskPowerShell,
		"payload": mustJSON(proto.PowerShellTask{Command: "exit 1"}),
	})
	resp, err := http.Post(srv.URL+"/api/tasks", "application/json", bytes.NewReader(taskBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /api/tasks 期望 202,得到 %d", resp.StatusCode)
	}

	n := sink.waitEvent(t, "task_failed")
	if n.Data["error"] != "exit exit status 1" {
		t.Errorf("data.error 应原样带着,得到 %v", n.Data["error"])
	}
	if n.Data["exit_code"] != float64(1) {
		t.Errorf("data.exit_code 应为 1,得到 %v", n.Data["exit_code"])
	}
	tail, _ := n.Data["stderr_tail"].(string)
	if !strings.HasPrefix(tail, "…") || !strings.Contains(tail, "错") || strings.Contains(tail, "line one") {
		t.Errorf("data.stderr_tail 应是 stderr 的末尾(带着省略号、不含开头那半行),得到 %q", tail)
	}
	if !utf8.ValidString(tail) || len(tail) > 3+500+2 {
		t.Errorf("stderr_tail 应是完好的 UTF-8、不超过 500 字节多一点,实际有效=%v 长度=%d", utf8.ValidString(tail), len(tail))
	}
}
