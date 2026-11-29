package main

// 2026-11-29 深度审查后的回归测试。
//
// 每个测试对应一个审查中**实测复现过**的缺口(当时的探针原样改写为"必须被拒"的断言),
// 或一个变异实验暴露的测试缺口(把某处守卫删掉而既有测试不红)。与 tenant_isolation_test.go
// 共用辅助函数(isoRequest / isoWantCode / isoDial / isoExpectRejected / isoSubscribe …)。

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/internal/ca"
	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// h2Caps 能力齐全的测试 Agent(高危类型旁路的测试需要 update / power 能力)。
var h2Caps = []string{proto.TaskPowerShell, proto.TaskScript, proto.TaskFile, proto.TaskScreenshot,
	proto.TaskBrowse, proto.TaskGUIClick, proto.TaskUpdate, proto.TaskPower, proto.TaskMonitor}

// h2Tap 一条 Agent 连接 + 常驻读协程的帧日志。不能用带超时的 Read 探测:coder/websocket 在
// Read 的 ctx 到期时会关闭连接。二进制帧按 transferID 累计字节数。
type h2Tap struct {
	c   *websocket.Conn
	mu  sync.Mutex
	log []string
	bin map[string]int
}

func newH2Tap(c *websocket.Conn) *h2Tap {
	tp := &h2Tap{c: c, bin: map[string]int{}}
	c.SetReadLimit(64 << 20)
	go func() {
		for {
			mt, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			tp.mu.Lock()
			if mt != websocket.MessageText {
				if tid, last, payload, perr := proto.ParseBinaryFrame(data); perr == nil {
					tp.bin[tid] += len(payload)
					tp.log = append(tp.log, fmt.Sprintf("BINARY %s last=%v", tid, last))
				} else {
					tp.log = append(tp.log, "BINARY(raw)")
				}
				tp.mu.Unlock()
				continue
			}
			var f struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			}
			entry := "TEXT(unparsed)"
			if json.Unmarshal(data, &f) == nil {
				entry = f.Type
				if f.Type == proto.TypeTaskRequest {
					var tk struct {
						TaskID string `json:"task_id"`
						Type   string `json:"type"`
					}
					_ = json.Unmarshal(f.Payload, &tk)
					entry = fmt.Sprintf("TASK_REQUEST id=%s type=%s", tk.TaskID, tk.Type)
				}
				if f.Type == proto.TypeFileTransferInit {
					var x struct {
						TransferID string `json:"transfer_id"`
					}
					_ = json.Unmarshal(f.Payload, &x)
					entry = fmt.Sprintf("%s %s", f.Type, x.TransferID) // 带 transferID:日志是累计的,别把上一次的 init 当成这一次
				}
			}
			tp.log = append(tp.log, entry)
			tp.mu.Unlock()
		}
	}()
	return tp
}

func (tp *h2Tap) send(typ string, payload any) bool {
	env, err := proto.NewEnvelope(typ, "h2", "relay", payload)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return tp.c.Write(ctx, websocket.MessageText, mustJSON(env)) == nil
}

func (tp *h2Tap) result(agentID, taskID, stdout string) bool {
	return tp.send(proto.TypeTaskResult, proto.TaskResult{TaskID: taskID, Success: true, Stdout: stdout, ExitCode: 0})
}

// snapshot 返回 (帧日志, 各 transferID 的二进制字节数) 的拷贝。
func (tp *h2Tap) snapshot() ([]string, map[string]int) {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	logCopy := append([]string(nil), tp.log...)
	binCopy := map[string]int{}
	for k, v := range tp.bin {
		binCopy[k] = v
	}
	return logCopy, binCopy
}

func (tp *h2Tap) close() { tp.c.CloseNow() }

// h2DialURL 以给定凭据拨一条 Agent WS 连接(不注册);path 例:"/agent"、"/agent?data=0"。
func h2DialURL(t *testing.T, srv *httptest.Server, token, path string) *h2Tap {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+token)
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+path, &websocket.DialOptions{HTTPHeader: hdr}) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("拨号 %s 失败: %v", path, err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return newH2Tap(c)
}

// h2Dial 注册一台能力齐全的 Agent。
func h2Dial(t *testing.T, srv *httptest.Server, token, agentID string, tags map[string]string) *h2Tap {
	t.Helper()
	tp := h2DialURL(t, srv, token, "/agent")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	regEnv, _ := proto.NewEnvelope(proto.TypeRegister, agentID, "relay", proto.Register{
		AgentID: agentID, Hostname: "host-" + agentID, OS: "windows/amd64", Capabilities: h2Caps, Tags: tags,
	})
	if err := tp.c.Write(ctx, websocket.MessageText, mustJSON(regEnv)); err != nil {
		t.Fatalf("agent %s register 失败: %v", agentID, err)
	}
	return tp
}

// h2ExpectHandshakeRejected 以给定凭据接入 /agent 必须在握手阶段被拒(响应码含 want)。
func h2ExpectHandshakeRejected(t *testing.T, srv *httptest.Server, token, want, why string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+token)
	_, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/agent", &websocket.DialOptions{HTTPHeader: hdr}) //nolint:bodyclose // coder/websocket:失败时 resp.Body 已由库关闭
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: 接入 /agent 应被 %s 拒绝,得到: %v", why, want, err)
	}
}

// h2Relay 与 newIsoRelay 相同,但凭据串可定制;返回 (Relay, 服务, 数据目录)。
func h2Relay(t *testing.T, token string) (*Relay, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	r := NewRelay(Config{Addr: ":0", Token: token, InstallToken: isoDeploy})
	store, err := OpenStore(filepath.Join(dir, "tasks.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	r.WithStore(store)
	t.Cleanup(func() { _ = store.Close() })
	audit, err := OpenAuditLog(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatalf("打开审计: %v", err)
	}
	r.WithAudit(audit)
	t.Cleanup(func() { _ = audit.Close() })
	sched := NewScheduler(store, r)
	if err := sched.Start(); err != nil {
		t.Fatalf("启动调度器: %v", err)
	}
	r.WithScheduler(sched)
	authority, err := ca.LoadOrCreateCA(dir)
	if err != nil {
		t.Fatalf("加载 CA: %v", err)
	}
	r.WithCA(authority)
	t.Cleanup(sched.Stop)
	oldLib := scriptLib
	lib, err := NewScriptLibrary(dir)
	if err != nil {
		t.Fatalf("脚本库: %v", err)
	}
	scriptLib = lib
	t.Cleanup(func() { scriptLib = oldLib })
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	mux.HandleFunc("/agent", r.handleAgentWS)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return r, srv, dir
}

// h2DrainEvents 收集 SSE 事件流截至 d 的事件(忽略 hello)。
func h2DrainEvents(ch <-chan isoEvent, d time.Duration) []isoEvent {
	out := []isoEvent{}
	deadline := time.After(d)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			if ev.kind != "hello" {
				out = append(out, ev)
			}
		case <-deadline:
			return out
		}
	}
}

// h2Upload 以 token 向 agentID 上传 payload;主连接 main 需应答 file_xfer_ready / complete。
// 返回上传接口的响应;二进制帧的去向看各连接的 snapshot()。
func h2Upload(t *testing.T, srv *httptest.Server, token, agentID, transferID, payload string, main *h2Tap) isoResult {
	t.Helper()
	done := make(chan isoResult, 1)
	go func() {
		done <- isoRequest(t, srv, "POST",
			"/api/transfer/upload?agent_id="+url.QueryEscape(agentID)+"&path=C:/tmp/x.bin&transfer_id="+url.QueryEscape(transferID), token, payload)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if lg, _ := main.snapshot(); h2HasPrefix(lg, proto.TypeFileTransferInit+" "+transferID) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("主连接未收到 file_xfer_init")
		}
		time.Sleep(20 * time.Millisecond)
	}
	main.send(proto.TypeFileTransferReady, proto.FileTransferReady{TransferID: transferID, Accepted: true})
	time.Sleep(1500 * time.Millisecond)
	sum := sha256.Sum256([]byte(payload))
	main.send(proto.TypeFileTransferComplete, proto.FileTransferComplete{TransferID: transferID, Success: true, Bytes: int64(len(payload)), SHA256Actual: hex.EncodeToString(sum[:])})
	select {
	case res := <-done:
		return res
	case <-time.After(8 * time.Second):
		t.Fatal("上传请求悬挂未返回")
		return isoResult{}
	}
}

func h2HasPrefix(log []string, prefix string) bool {
	for _, e := range log {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// h2TaskField 读单任务详情里的字段。
func h2TaskField(t *testing.T, res isoResult, field string) any {
	t.Helper()
	task, ok := res.body["task"].(map[string]any)
	if !ok {
		t.Fatalf("响应里没有 task: %.200s", res.raw)
	}
	return task[field]
}

// ---------------------------------------------------------------- 严重 1

// TestUnregisteredAgentFramesAreDropped 完成握手但未注册的连接发的帧一律丢弃。
// 审查实测:只读 viewer 凭据(乃至公开的部署 Token)握手后不发 register,直接发 shell_output /
// shell_close / task_result——别租户的 SSE 订阅者原样收到、受害任务的结果被替换。
func TestUnregisteredAgentFramesAreDropped(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	_ = h2Dial(t, srv, isoGlobOp, "globex-p1", nil)
	isoWaitOnline(t, r, "globex-p1", true)
	other, stop := isoSubscribe(t, srv, isoAcmeOp) // acme:与下面的发送者无关的租户
	defer stop()
	// admin 订阅者能收到所有租户的事件——用它盯住"注册前丢帧"这道闸本身:
	// 否则即使这道闸被删,后面的防线(租户不收空 AgentID 事件、空 agent 的结果被拒)也会让本测试通过
	admin, stopAdmin := isoSubscribe(t, srv, isoAdmin)
	defer stopAdmin()
	time.Sleep(300 * time.Millisecond)

	v := "cli-powershell-1700000000011"
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoGlobOp, isoTaskBody(v, "globex-p1")), http.StatusAccepted, "受害者提交任务")

	h2ExpectHandshakeRejected(t, srv, isoGlobView, "403", "只读 viewer 接入 Agent 通道")
	for _, tok := range []struct{ name, token string }{{"operator 凭据", isoGlobOp}, {"公开的部署 Token", isoDeploy}} {
		c := h2DialURL(t, srv, tok.token, "/agent")
		c.send(proto.TypeShellOutput, proto.ShellOutput{SessionID: "victim-shell", DataB64: base64.StdEncoding.EncodeToString([]byte("INJECTED\r\n"))})
		c.send(proto.TypeShellClose, proto.ShellClose{SessionID: "victim-shell"})
		c.result("x", v, "FORGED-BY-UNREGISTERED")
	}
	time.Sleep(900 * time.Millisecond)
	if evs := h2DrainEvents(other, 300*time.Millisecond); len(evs) != 0 {
		t.Errorf("未注册连接的帧漏进了无关租户的事件流: %+v", evs)
	}
	if evs := h2DrainEvents(admin, 300*time.Millisecond); len(evs) != 0 {
		t.Errorf("未注册连接的帧进了事件总线(连 admin 订阅者都不该看到): %+v", evs)
	}
	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/tasks/"+v, isoGlobOp, nil), http.StatusOK, "受害者读任务")
	if res.body["result"] != nil {
		t.Errorf("未注册连接伪造的结果被存下: %v", res.body["result"])
	}
	if st := h2TaskField(t, res, "status"); st != StatusDispatched {
		t.Errorf("任务状态被未注册连接改动: %v", st)
	}
}

// TestSSEDropsEmptyAgentEventsForTenants SSE 过滤本身:租户订阅者不收空 AgentID 的事件(服务端丢弃
// 未注册帧之外的第二道闸),admin 订阅者照收。
func TestSSEDropsEmptyAgentEventsForTenants(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	tenant, stopT := isoSubscribe(t, srv, isoAcmeOp)
	admin, stopA := isoSubscribe(t, srv, isoAdmin)
	defer stopT()
	defer stopA()
	time.Sleep(300 * time.Millisecond)
	r.console.Broadcast(Event{Kind: proto.TypeShellOutput, AgentID: "", Payload: json.RawMessage(`{"session_id":"s","data_b64":"eA=="}`), TS: time.Now().UnixMilli()})
	time.Sleep(400 * time.Millisecond)
	if evs := h2DrainEvents(tenant, 300*time.Millisecond); len(evs) != 0 {
		t.Errorf("租户订阅者不应收到空 AgentID 的事件: %+v", evs)
	}
	if evs := h2DrainEvents(admin, 300*time.Millisecond); len(evs) != 1 || evs[0].kind != proto.TypeShellOutput {
		t.Errorf("admin 订阅者应收到该事件: %+v", evs)
	}
}

// ---------------------------------------------------------------- 严重 1 / 2(agent 数据面)

// TestForeignTaskFramesAreRejected Agent 连接回的结果 / ack / nack 必须属于本连接注册的 Agent。
// 审查实测:acme 的 Agent(甚至只是 operator 自己起的一条连接)给 globex 的任务回"结果",globex
// 读到的就是伪造内容;已完成任务的输出也能被覆盖。
func TestForeignTaskFramesAreRejected(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	globex := h2Dial(t, srv, isoGlobOp, "globex-p2", nil)
	acme := h2Dial(t, srv, isoAcmeOp, "acme-p2", nil)
	rogue := h2Dial(t, srv, isoAcmeOp, "acme-rogue-p2", nil)
	for _, id := range []string{"globex-p2", "acme-p2", "acme-rogue-p2"} {
		isoWaitOnline(t, r, id, true)
	}
	submit := func(id, agent string) {
		t.Helper()
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoGlobOp, isoTaskBody(id, agent)), http.StatusAccepted, "globex 提交 "+id)
	}

	// 在途任务:别家 Agent 回的结果不落盘
	v1 := "cli-powershell-1700000000021"
	submit(v1, "globex-p2")
	acme.result("acme-p2", v1, "FORGED-BY-ACME")
	time.Sleep(300 * time.Millisecond)
	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/tasks/"+v1, isoGlobOp, nil), http.StatusOK, "读在途任务")
	if res.body["result"] != nil || h2TaskField(t, res, "status") != StatusDispatched {
		t.Errorf("别家 Agent 的结果被接受: result=%v status=%v", res.body["result"], h2TaskField(t, res, "status"))
	}
	// ack / nack 同理
	acme.send(proto.TypeTaskAck, proto.TaskAck{TaskID: v1})
	acme.send(proto.TypeTaskNack, proto.TaskNack{TaskID: v1, Reason: "pool full"})
	time.Sleep(300 * time.Millisecond)
	res = isoRequest(t, srv, "GET", "/api/tasks/"+v1, isoGlobOp, nil)
	if st := h2TaskField(t, res, "status"); st != StatusDispatched {
		t.Errorf("别家 Agent 的 ack/nack 改动了任务状态: %v", st)
	}

	// 已完成的任务:输出不得被覆盖
	v2 := "cli-powershell-1700000000022"
	submit(v2, "globex-p2")
	globex.result("globex-p2", v2, "REAL-OUTPUT")
	time.Sleep(300 * time.Millisecond)
	acme.result("acme-p2", v2, "OVERWRITTEN-BY-ACME")
	time.Sleep(300 * time.Millisecond)
	res = isoRequest(t, srv, "GET", "/api/tasks/"+v2, isoGlobOp, nil)
	if r2, _ := res.body["result"].(map[string]any); r2 == nil || r2["stdout"] != "REAL-OUTPUT" {
		t.Errorf("已完成任务的结果被别家 Agent 覆盖: %v", res.body["result"])
	}

	// operator 自己起的连接同样被拒
	v3 := "cli-powershell-1700000000023"
	submit(v3, "globex-p2")
	rogue.result("acme-rogue-p2", v3, "FORGED-BY-ROGUE")
	time.Sleep(300 * time.Millisecond)
	res = isoRequest(t, srv, "GET", "/api/tasks/"+v3, isoGlobOp, nil)
	if res.body["result"] != nil {
		t.Errorf("伪造连接的结果被接受: %v", res.body["result"])
	}

	// 自己任务的合法结果照常接受(对照),且带任务的租户进审计
	v4 := "cli-powershell-1700000000024"
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoGlobOp, isoTaskBody(v4, "globex-p2")), http.StatusAccepted, "提交 "+v4)
	globex.result("globex-p2", v4, "LEGIT")
	time.Sleep(300 * time.Millisecond)
	res = isoRequest(t, srv, "GET", "/api/tasks/"+v4, isoGlobOp, nil)
	if r2, _ := res.body["result"].(map[string]any); r2 == nil || r2["stdout"] != "LEGIT" {
		t.Errorf("本连接 Agent 的合法结果被误拒: %v", res.body["result"])
	}

	// 审计留痕:丢弃事件对本租户可见
	q := isoRequest(t, srv, "GET", "/api/audit/query", isoGlobOp, nil)
	if !strings.Contains(q.raw, "task_frame_rejected") {
		t.Errorf("被丢弃的回流帧应记审计: %.200s", q.raw)
	}
}

// TestDataPlaneJoinRequiresMatchingIdentity 数据面连接的身份必须与主连接一致。
// 审查实测:acme 的 operator 连 /agent?data=0 发 data_join 指向 globex 的 Agent,拿到 ack;
// globex 上传 300031 字节返回 200,全部字节到了攻击者连接,真 Agent 收到 0 帧。
func TestDataPlaneJoinRequiresMatchingIdentity(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	globex := h2Dial(t, srv, isoGlobOp, "globex-p3", nil)
	isoWaitOnline(t, r, "globex-p3", true)
	payload := "SECRET-FILE-CONTENT-" + strings.Repeat("A", 300000)

	// 他租户 operator / 公开部署 Token:挂不进传输池
	for _, tok := range []struct{ name, token string }{{"他租户 operator", isoAcmeOp}, {"公开的部署 Token", isoDeploy}} {
		att := h2DialURL(t, srv, tok.token, "/agent?data=0")
		att.send(proto.TypeDataConnJoin, proto.DataConnJoin{AgentID: "globex-p3", Index: 0})
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if lg, _ := att.snapshot(); h2HasPrefix(lg, proto.TypeDataConnAck) {
				t.Fatalf("%s 的数据面连接被接受(data_join_ack)", tok.name)
			}
			if n := r.agents.DataConnCount("globex-p3"); n != 0 {
				t.Fatalf("%s 进了受害者的传输池(池大小 %d)", tok.name, n)
			}
			time.Sleep(50 * time.Millisecond)
		}
		att.close()
	}
	// 受害者的上传照常走自己的主连接
	res := h2Upload(t, srv, isoGlobOp, "globex-p3", "p3-xfer-1", payload, globex)
	isoWantCode(t, res, http.StatusOK, "受害者的上传")
	if _, bin := globex.snapshot(); bin["p3-xfer-1"] != len(payload) {
		t.Errorf("真 Agent 主连接应收到全部上传字节,得到 %d", bin["p3-xfer-1"])
	}

	// 对照:同租户凭据的数据面连接可以加入,上传走它
	own := h2DialURL(t, srv, isoGlobOp, "/agent?data=0")
	own.send(proto.TypeDataConnJoin, proto.DataConnJoin{AgentID: "globex-p3", Index: 0})
	deadline := time.Now().Add(3 * time.Second)
	for r.agents.DataConnCount("globex-p3") != 1 {
		if time.Now().After(deadline) {
			t.Fatal("同租户的数据面连接应能加入传输池")
		}
		time.Sleep(20 * time.Millisecond)
	}
	res = h2Upload(t, srv, isoGlobOp, "globex-p3", "p3-xfer-2", payload, globex)
	isoWantCode(t, res, http.StatusOK, "经数据面的上传")
	if _, bin := own.snapshot(); bin["p3-xfer-2"] != len(payload) {
		t.Errorf("数据面连接应收到全部上传字节,得到 %d", bin["p3-xfer-2"])
	}
}

// ---------------------------------------------------------------- 严重 2

// TestAdminDomainAgentsCannotBeClaimed admin 域的 Agent 不再"永远未绑定"。
// 审查实测:任何租户凭据(含只读 viewer)或公开部署 Token 都能注册 admin 域 Agent 的同一个 ID,
// admin 下发的任务落到冒名连接;用部署 Token 装的 Agent 被租户注册过一次后真机永久被拒。
func TestAdminDomainAgentsCannotBeClaimed(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	const adminID = "agent-WS01-abc12345"
	real := h2Dial(t, srv, isoAdmin, adminID, nil)
	isoWaitOnline(t, r, adminID, true)
	if tn, ok := r.agentBoundTenant(adminID); !ok || tn == "" {
		t.Errorf("全局 admin 凭据注册的 ID 应落 admin 域绑定,得到 %q,%v", tn, ok)
	}

	// 租户凭据(含 viewer)不得注册 / 认领 admin 域的 ID
	imp := isoDial(t, srv, isoAcmeOp, adminID, nil)
	isoExpectRejected(t, imp, "租户 operator 注册 admin 凭据接入的 Agent 的 ID")
	h2ExpectHandshakeRejected(t, srv, isoGlobView, "403", "只读 viewer 接入 Agent 通道")
	// 公开的部署 Token 同样不得顶替 admin 凭据接入的 Agent
	impTok := isoDial(t, srv, isoDeploy, adminID, nil)
	isoExpectRejected(t, impTok, "部署 Token 注册 admin 凭据接入的 Agent 的 ID")

	// admin 的任务只到真 Agent
	task := "cli-powershell-1700000000031"
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAdmin, isoTaskBody(task, adminID)), http.StatusAccepted, "admin 下发任务")
	time.Sleep(500 * time.Millisecond)
	if lg, _ := real.snapshot(); !h2HasPrefix(lg, "TASK_REQUEST id="+task+" ") {
		t.Errorf("真 Agent 应收到 admin 的任务,实际帧: %v", lg)
	}

	// 部署 Token 装的 Agent:租户注册其 ID 被拒,真机重连照常
	const tokID = "agent-WS02-aaaabbbb"
	realTok := h2Dial(t, srv, isoDeploy, tokID, nil)
	isoWaitOnline(t, r, tokID, true)
	isoExpectRejected(t, isoDial(t, srv, isoAcmeOp, tokID, nil), "租户凭据注册部署 Token 装的 Agent 的 ID")
	realTok.close()
	isoWaitOnline(t, r, tokID, false)
	h2Dial(t, srv, isoDeploy, tokID, nil)
	isoExpectAccepted(t, r, tokID, "部署 Token 的真机重连")
}

// TestAdminCredentialCannotDisplaceLiveAgent 全局 admin 凭据不得顶掉一条正在线的非 admin 连接;
// 该 ID 离线时 admin 可以注册,归属仍是原租户(租户不会被锁在自己的 Agent 之外)。
func TestAdminCredentialCannotDisplaceLiveAgent(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	const id = "acme-live-01"
	real := h2Dial(t, srv, isoAcmeOp, id, nil)
	isoWaitOnline(t, r, id, true)

	// 正在线:admin 注册被拒,租户的连接不受影响
	adm := isoDial(t, srv, isoAdmin, id, nil)
	isoExpectRejected(t, adm, "admin 连接顶替在线的租户 Agent")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAcmeOp, isoTaskBody("p5-live", id)), http.StatusAccepted, "租户仍可下发")

	// 离线后:admin 可以注册;归属仍是 acme——清单可见、对象级授权通过(投递闸会拦住发往 admin 连接的租户任务)
	real.close()
	isoWaitOnline(t, r, id, false)
	h2Dial(t, srv, isoAdmin, id, nil)
	isoExpectAccepted(t, r, id, "admin 注册离线的租户 Agent")
	if ids := isoStrs(t, isoRequest(t, srv, "GET", "/api/agents", isoAcmeOp, nil).body, "agents"); len(ids) != 1 || ids[0] != id {
		t.Errorf("admin 连接持有一个租户 Agent 的 ID 时,该租户的清单应仍能看到它: %v", ids)
	}
	if res := isoRequest(t, srv, "POST", "/api/tasks", isoAcmeOp, isoTaskBody("p5-off", id)); res.code == http.StatusForbidden {
		t.Errorf("租户对自己的 Agent 不应因 admin 持有该 ID 而被 403: %s", res.raw)
	}
}

// TestAgentUnbindEndpoints 绑定的纠错出口:只有全局 admin 能枚举与解除。
func TestAgentUnbindEndpoints(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	body := map[string]any{"agent_id": "acme-01"}

	isoWantCode(t, isoRequest(t, srv, "POST", "/api/agents/unbind", isoAcmeOp, body), http.StatusForbidden, "operator 解绑")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/agents/unbind", isoHcorpAdm, body), http.StatusForbidden, "租户级 admin 解绑")
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/agents/bindings", isoHcorpAdm, nil), http.StatusForbidden, "租户级 admin 枚举绑定")
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/agents/bindings", isoGlobView, nil), http.StatusForbidden, "viewer 枚举绑定")

	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/agents/bindings", isoAdmin, nil), http.StatusOK, "全局 admin 枚举绑定")
	if bindings, _ := res.body["bindings"].(map[string]any); bindings["acme-01"] != "acme" || bindings["globex-01"] != "globex" || bindings["admin-01"] != bindAdminCred {
		t.Errorf("绑定枚举不符: %v", res.body["bindings"])
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/agents/unbind", isoAdmin, body), http.StatusOK, "全局 admin 解绑")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/agents/unbind", isoAdmin, body), http.StatusNotFound, "再次解绑(已无绑定)")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/agents/unbind", isoAdmin, map[string]any{"agent_id": ""}), http.StatusBadRequest, "缺 agent_id")
	res = isoRequest(t, srv, "GET", "/api/agents/bindings", isoAdmin, nil)
	if bindings, _ := res.body["bindings"].(map[string]any); bindings["acme-01"] != nil {
		t.Errorf("解绑后仍能枚举到 acme-01: %v", bindings)
	}
}

// TestColdCacheBindingEnforcedFromStore 进程缓存冷(重启后)时,注册准入仍须以 store 里的绑定为据。
// 变异实验:去掉准入里读 store 的那条分支,既有测试不红——它们都只走到了热缓存。
func TestColdCacheBindingEnforcedFromStore(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	warm := NewRelay(Config{Token: isoTokenCfg}).WithStore(store)
	if err := warm.admitAgentRegistration(&wsConn{tenant: "acme", credClass: "tenant"}, "acme-cold"); err != nil {
		t.Fatalf("首次注册: %v", err)
	}
	cold := NewRelay(Config{Token: isoTokenCfg}).WithStore(store) // 新进程:agentPins 为空
	for _, c := range []struct {
		name, tenant, class string
	}{
		{"其它租户", "globex", "tenant"}, {"部署 Token", "", "deploy"}, {"仅证书", "", "anon"},
	} {
		if err := cold.admitAgentRegistration(&wsConn{tenant: c.tenant, credClass: c.class}, "acme-cold"); err == nil {
			t.Errorf("缓存冷时 %s 的连接不得注册已绑定的 ID", c.name)
		}
	}
	if err := cold.admitAgentRegistration(&wsConn{tenant: "acme", credClass: "tenant"}, "acme-cold"); err != nil {
		t.Errorf("缓存冷时同租户重连应接受: %v", err)
	}
}

// TestBindFailureIsFailClosed 绑定写不进存储时注册必须被拒——"绑不住就不放进来"。
// 变异实验:去掉写入错误检查,既有测试不红。
func TestBindFailureIsFailClosed(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	r := NewRelay(Config{Token: isoTokenCfg}).WithStore(store)
	if err := store.Close(); err != nil { // 之后的写入一律失败
		t.Fatal(err)
	}
	if err := r.admitAgentRegistration(&wsConn{tenant: "acme", credClass: "tenant"}, "acme-unwritable"); err == nil {
		t.Error("绑定写失败时注册应被拒(fail-closed)")
	}
}

// h2RacyStore 让"查绑定"落空而"写绑定"返回别的租户——模拟并发首注册时另一个租户的连接抢先落了绑定。
type h2RacyStore struct{ TaskStore }

func (s h2RacyStore) BindAgentTenant(agentID, tenant string) (string, error) { return "globex", nil }

// TestConcurrentFirstRegistrationLoserIsRejected insert-if-absent 的后到者拿到的不是自己的租户,必须被拒。
func TestConcurrentFirstRegistrationLoserIsRejected(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	r := NewRelay(Config{Token: isoTokenCfg}).WithStore(h2RacyStore{store})
	if err := r.admitAgentRegistration(&wsConn{tenant: "acme", credClass: "tenant"}, "acme-race-01"); err == nil {
		t.Error("并发首注册的后到者(绑定被别的租户抢先)应被拒")
	}
	if tn, ok := r.agentBoundTenant("acme-race-01"); !ok || tn != "globex" {
		t.Errorf("后到者被拒后,归属应是先到者的租户: %q,%v", tn, ok)
	}
}

// ---------------------------------------------------------------- 严重 5

// TestEmptySecretCredentialNeverAuthenticates secret 为空的条目不构成"谁都能用"的凭据。
// 审查实测:配置 `:admin:,acme:operator:s1` 通过启动校验;出示 `x:y:` 即匹配为全局 admin。
func TestEmptySecretCredentialNeverAuthenticates(t *testing.T) {
	const cfgTok = ":admin:,acme:operator:qx-acme-secret-5c02"
	if _, err := parseCredentials(cfgTok); err == nil {
		t.Error("空 secret 条目应在启动校验阶段被拒")
	}
	// 绕过 NewRelay 的 Fatal 直接构造(模拟校验被跳过的极端情形):匹配环节仍须兜住
	r := &Relay{cfg: Config{Token: cfgTok}, agents: NewRegistry(), console: NewEventBus(), policy: DefaultCommandPolicy(), tenants: NewTenantManager()}
	r.provisionTenantOrgs(true)
	if _, ok := r.matchCredential("x:y:"); ok {
		t.Error("出示 `x:y:` 不得匹配空 secret 条目")
	}
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, presented := range []string{"x:y:", ":admin:", "::"} {
		if res := isoRequest(t, srv, "GET", "/api/agents", presented, nil); res.code != http.StatusUnauthorized {
			t.Errorf("出示 %q 应 401,得到 %d %s", presented, res.code, res.raw)
		}
	}
	// 列表里其余凭据照常可用
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/agents", "acme:operator:qx-acme-secret-5c02", nil), http.StatusOK, "合法条目仍可认证")
}

// ---------------------------------------------------------------- task_id 为键的写操作

// TestTaskIDKeyedWritesRespectOwnership 取消 / 同 ID 再提交以存储里的任务记录为准。
// 审查实测:填自己的 agent + 他人的 task_id 取消 → 202,对方任务变 cancelled;用同一 task_id 提交 →
// 覆盖对方记录,随后读到对方的任务输出。
func TestTaskIDKeyedWritesRespectOwnership(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	A, G := isoAcmeOp, isoGlobOp
	v := "cli-powershell-1700000000081"
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", G, isoTaskBody(v, "globex-01")), http.StatusAccepted, "globex 提交")

	// 跨租户取消:填自己的 agent / 不填 agent / 填对方的 agent,一律 404,任务不受影响
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", A, map[string]any{"task_id": v, "agent_id": "acme-01"}), http.StatusNotFound, "跨租户取消(填自己的 agent)")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", A, map[string]any{"task_id": v}), http.StatusNotFound, "跨租户取消(不填 agent)")
	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/tasks/"+v, G, nil), http.StatusOK, "globex 读任务")
	if st := h2TaskField(t, res, "status"); st == StatusCancelled {
		t.Error("跨租户取消改动了任务状态")
	}
	// 同租户:agent_id 与任务记录不符 → 400
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", G, map[string]any{"task_id": v, "agent_id": "admin-01"}), http.StatusBadRequest, "取消时 agent_id 与任务记录不符")

	// 同 task_id 再提交:409,不覆盖
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", A, isoTaskBody(v, "acme-01")), http.StatusConflict, "跨租户用同一 task_id 提交")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", G, isoTaskBody(v, "globex-01")), http.StatusConflict, "同租户用同一 task_id 提交")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/stream", A, isoTaskBody(v, "acme-01")), http.StatusConflict, "stream 用同一 task_id 提交")
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/tasks/"+v, A, nil), http.StatusNotFound, "acme 读 globex 的任务")
	res = isoRequest(t, srv, "GET", "/api/tasks/"+v, G, nil)
	if ag := h2TaskField(t, res, "request").(map[string]any)["agent_id"]; ag != "globex-01" {
		t.Errorf("任务记录被覆盖: agent_id=%v", ag)
	}
}

// ---------------------------------------------------------------- 高危任务类型

// TestHighRiskTaskTypesGatedOnEveryPath power / update 类型是 admin 专属,所有会产生任务的入口一视同仁。
// 审查实测:POST /api/tasks 是 403,但同步批量、异步批量、DAG、cron、stream 五个入口对 operator 放行,
// Agent 实际收到了 update / power 任务。
func TestHighRiskTaskTypesGatedOnEveryPath(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	h2Dial(t, srv, isoAcmeOp, "acme-p9", map[string]string{"env": "prod"})
	isoWaitOnline(t, r, "acme-p9", true)
	A := isoAcmeOp
	for _, typ := range []string{proto.TaskUpdate, proto.TaskPower} {
		pl := map[string]any{"command": "x"}
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", A, map[string]any{"task_id": "p9-" + typ + "-1", "type": typ, "agent_id": "acme-p9", "payload": pl}), http.StatusForbidden, typ+" via POST /api/tasks")
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/batch", A, map[string]any{"tag": "env=prod", "type": typ, "payload": pl}), http.StatusForbidden, typ+" via POST /api/tasks/batch")
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/batch", A, map[string]any{"tag": "env=prod", "type": typ, "payload": pl}), http.StatusForbidden, typ+" via POST /api/batch")
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/dag", A, map[string]any{"nodes": []any{map[string]any{"id": "n1", "agent_id": "acme-p9", "type": typ, "payload": pl}}}), http.StatusForbidden, typ+" via POST /api/dag")
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", A, map[string]any{"cron_expr": "* * * * *", "agent_id": "acme-p9", "task_type": typ, "payload": pl}), http.StatusForbidden, typ+" via POST /api/crons")
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/stream", A, map[string]any{"task_id": "p9-stream-" + typ, "type": typ, "agent_id": "acme-p9", "payload": pl, "timeout": 1}), http.StatusForbidden, typ+" via POST /api/tasks/stream")
	}
	// 对照:admin 可以经批量下发 update
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/batch", isoAdmin, map[string]any{"tag": "env=prod", "type": proto.TaskUpdate, "payload": map[string]any{"command": "x"}}), http.StatusAccepted, "admin 经批量下发 update")
}

// ---------------------------------------------------------------- Secret

// TestSecretDeleteIsScopedAndAudited 删除凭据带归属约束,并记审计。
// 审查实测:租户级 admin 按 ref 能删任何租户的 secret(200),且不记审计。
func TestSecretDeleteIsScopedAndAudited(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/secrets", isoAdmin, map[string]any{"value": "GLOBEX-DB-PASSWORD", "tenant": "globex", "ttl": 600, "one_time": false}), http.StatusCreated, "admin 为 globex 存凭据")
	ref, _ := res.body["ref"].(string)

	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/secrets/"+ref, isoAcmeOp, nil), http.StatusForbidden, "operator 删除凭据")
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/secrets/"+ref, isoHcorpAdm, nil), http.StatusNotFound, "租户级 admin 删除别家的凭据")
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/secrets/"+ref, isoGlobOp, nil), http.StatusOK, "被拒的删除不得影响凭据")
	// 租户级 admin 可以删本租户作用域的凭据
	res = isoWantCode(t, isoRequest(t, srv, "POST", "/api/secrets", isoHcorpAdm, map[string]any{"value": "HCORP-KEY", "ttl": 600, "one_time": false}), http.StatusCreated, "租户级 admin 存本租户凭据")
	own, _ := res.body["ref"].(string)
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/secrets/"+own, isoHcorpAdm, nil), http.StatusOK, "租户级 admin 删除本租户凭据")
	// 全局 admin 可以删任意凭据,并留审计
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/secrets/"+ref, isoAdmin, nil), http.StatusOK, "全局 admin 删除凭据")
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/secrets/"+ref, isoAdmin, nil), http.StatusNotFound, "重复删除")
	if q := isoRequest(t, srv, "GET", "/api/audit/query", isoAdmin, nil); !strings.Contains(q.raw, "secret_deleted") {
		t.Errorf("删除凭据应记审计: %.200s", q.raw)
	}
}

// TestSecretPutRejectsInvalidTenantScope PUT secret 的 tenant 作用域必须合法。
func TestSecretPutRejectsInvalidTenantScope(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/secrets", isoAdmin, map[string]any{"value": "v", "tenant": "../x", "ttl": 60}), http.StatusBadRequest, "非法的 tenant 作用域")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/secrets", isoAdmin, map[string]any{"value": "v", "tenant": "bad tenant", "ttl": 60}), http.StatusBadRequest, "含空格的 tenant 作用域")
	// 租户级 admin 指定别人的 tenant:被忽略,落在本租户
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/secrets", isoHcorpAdm, map[string]any{"value": "v", "tenant": "globex", "ttl": 60}), http.StatusCreated, "租户级 admin 存凭据")
	ref, _ := res.body["ref"].(string)
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/secrets/"+ref, isoGlobOp, nil), http.StatusNotFound, "别的租户读不到")
}

// ---------------------------------------------------------------- 异步批量

// TestAsyncBatchTasksCarryTenant 异步批量的任务记录带租户与提交者。
// 审查实测:租户自己发起的异步批次,任务落盘时不带 tenant / submitted_by——租户查自己的任务列表是空的。
func TestAsyncBatchTasksCarryTenant(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	h2Dial(t, srv, isoAcmeOp, "acme-p11", map[string]string{"env": "prod"})
	isoWaitOnline(t, r, "acme-p11", true)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/batch", isoAcmeOp, map[string]any{"tag": "env=prod", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}}), http.StatusAccepted, "acme 异步批量")
	time.Sleep(700 * time.Millisecond)
	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/tasks", isoAcmeOp, nil), http.StatusOK, "acme 查任务列表")
	tasks, _ := res.body["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("acme 应看到自己的异步批次任务,得到 %d 条: %.200s", len(tasks), res.raw)
	}
	task, _ := tasks[0].(map[string]any)
	if task["tenant"] != "acme" || task["submitted_by"] != "acme/operator" {
		t.Errorf("异步批次任务的归属/提交者不符: tenant=%v submitted_by=%v", task["tenant"], task["submitted_by"])
	}
}

// ---------------------------------------------------------------- 更新仓库

// TestUpdateUploadVersionAndScope version 白名单 + 更新仓库只对全局 admin 开放。
// 审查实测:租户级 admin 用 version=..\..\pwned2 上传得 200,.exe 写到了仓库目录之外。
func TestUpdateUploadVersionAndScope(t *testing.T) {
	r, srv, dir := h2Relay(t, isoTokenCfg)
	ur, err := NewUpdateRepo(dir)
	if err != nil {
		t.Fatal(err)
	}
	r.WithUpdateRepo(ur)
	body := "MZ-FAKE-PE"
	// 角色与范围
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/updates/upload?version=v9.9.9", isoAcmeOp, body), http.StatusForbidden, "operator 上传")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/updates/upload?version=v9.9.8", isoHcorpAdm, body), http.StatusForbidden, "租户级 admin 上传(仓库是全 Relay 共享的)")
	// 路径穿越
	outside := filepath.Join(dir, "pwned2")
	rel, _ := filepath.Rel(ur.dir, outside)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/updates/upload?version="+url.QueryEscape(rel), isoAdmin, body), http.StatusBadRequest, "带路径的 version")
	for _, bad := range []string{"..", ".hidden", "v1/../../x", "v1 2"} {
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/updates/upload?version="+url.QueryEscape(bad), isoAdmin, body), http.StatusBadRequest, "非法 version "+bad)
	}
	if _, err := os.Stat(outside + ".exe"); !os.IsNotExist(err) {
		t.Errorf("越界文件被写出: %s.exe", outside)
	}
	if ur.BinPath(rel) != "" || ur.BinPath("../../x") != "" {
		t.Error("BinPath 不得解析带路径的 version")
	}
	// 合法上传
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/updates/upload?version=v9.9.7", isoAdmin, body), http.StatusOK, "全局 admin 合法上传")
	// 越界下载:即使那个位置上真有文件(被别的方式写进去的),带路径的 version 也读不到。
	// 不先造出这个文件的话,404 只是"文件碰巧不存在",把下载侧的校验删掉测试照样绿。
	if err := os.WriteFile(outside+".exe", []byte("MZ-PLANTED"), 0o644); err != nil {
		t.Fatal(err)
	}
	dl := isoRequest(t, srv, "GET", "/api/updates/download?version="+url.QueryEscape(rel), isoAcmeOp, nil)
	if dl.code != http.StatusNotFound || strings.Contains(dl.raw, "MZ-PLANTED") {
		t.Errorf("带路径的 version 不得读到仓库目录之外的文件: %d %.120s", dl.code, dl.raw)
	}
	// 对照:合法版本可下载
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/updates/download?version=v9.9.7", isoAcmeOp, nil), http.StatusOK, "合法 version 下载")
	// 对象级:租户级 admin 不得把更新推到别家 Agent
	h2Dial(t, srv, isoGlobOp, "globex-p12", nil)
	isoWaitOnline(t, r, "globex-p12", true)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/updates/apply", isoHcorpAdm, map[string]any{"agent_id": "globex-p12", "version": "v9.9.7"}), http.StatusForbidden, "租户级 admin 向别家 Agent 推更新")
}

// ---------------------------------------------------------------- Agent 数据面(心跳)

// TestHeartbeatIsBoundToConnection 心跳只作用于本连接注册的 Agent。
func TestHeartbeatIsBoundToConnection(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	globex := h2Dial(t, srv, isoGlobOp, "globex-p13", nil)
	acme := h2Dial(t, srv, isoAcmeOp, "acme-p13", nil)
	isoWaitOnline(t, r, "globex-p13", true)
	isoWaitOnline(t, r, "acme-p13", true)
	// acme 的连接发一条"自报是 globex-p13"的心跳
	acme.send(proto.TypeHeartbeat, proto.Heartbeat{AgentID: "globex-p13", Seq: 4242, UploadBytes: 77})
	time.Sleep(300 * time.Millisecond)
	if hb, ok := r.agents.XferStatsOf("globex-p13"); !ok || hb.Seq == 4242 {
		t.Errorf("别家连接的心跳改写了 globex Agent 的注册表条目: ok=%v seq=%d", ok, hb.Seq)
	}
	if hb, ok := r.agents.XferStatsOf("acme-p13"); !ok || hb.Seq != 4242 {
		t.Errorf("心跳应记到本连接注册的 Agent 上: ok=%v seq=%d", ok, hb.Seq)
	}
	_ = globex
}

// ---------------------------------------------------------------- 变异实验暴露的缺口

// TestCrossTenantGuardsMissingCoverage 这几处归属检查此前删掉也不会有测试变红:隧道的 data / poll /
// close、shell close、电源、批次进度 SSE。它们此前靠读码确认是安全的——现在有断言守着。
func TestCrossTenantGuardsMissingCoverage(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	// 电源端点在归属检查之后还有一道 power_allowed 标签白名单(同样回 403):目标 Agent 必须带上
	// 这个标签,403 才只能来自归属检查——否则把归属检查删掉,测试照样绿(变异实验实测如此)。
	h2Dial(t, srv, isoGlobOp, "globex-pw", map[string]string{PowerTagKey: "true"})
	isoWaitOnline(t, r, "globex-pw", true)
	A, H := isoAcmeOp, isoHcorpAdm
	G := "globex-01"
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tunnel/data?tunnel_id=t&agent_id="+G, A, "x"), http.StatusForbidden, "acme 经 globex Agent 发隧道数据")
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/tunnel/poll?tunnel_id=t&agent_id="+G, A, nil), http.StatusForbidden, "acme 轮询 globex Agent 的隧道")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/stream", A, isoTaskBody("x-stream-1", G)), http.StatusForbidden, "acme 对 globex Agent 发起流式任务")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tunnel/close", A, map[string]any{"tunnel_id": "t", "agent_id": G}), http.StatusForbidden, "acme 关 globex Agent 的隧道")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/shell/close", A, map[string]any{"session_id": "s", "agent_id": G}), http.StatusForbidden, "acme 关 globex Agent 的 shell")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/power", H, map[string]any{"op": "restart", "agent_id": "globex-pw"}), http.StatusForbidden, "租户级 admin 对别家(带 power_allowed 标签的)Agent 做电源操作")

	// 批次进度 SSE:别租户 404(归属检查在开流之前)。自己的进度是一条 SSE 长流,这里不读。
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/batch", isoGlobOp, map[string]any{"tag": "env=prod", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}}), http.StatusAccepted, "globex 异步批次")
	batchID, _ := res.body["batch_id"].(string)
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/batch/"+batchID+"/progress", A, nil), http.StatusNotFound, "acme 读 globex 批次进度")

	// 隧道开启有审计(此前四个隧道端点完全没有审计)。开启后会等 Agent 的 ready(假 Agent 不回),
	// 请求用可取消的 ctx 发出,只看审计是否落盘。
	{
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rq, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/tunnel/open", strings.NewReader(`{"tunnel_id":"tg","agent_id":"globex-01","network":"tcp","target":"127.0.0.1:1"}`))
		rq.Header.Set("Authorization", "Bearer "+isoGlobOp)
		go func() { _, _ = http.DefaultClient.Do(rq) }() //nolint:bodyclose // 响应体随 ctx 取消丢弃
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if q := isoRequest(t, srv, "GET", "/api/audit/query", isoGlobOp, nil); strings.Contains(q.raw, "tunnel_opened") {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Error("隧道开启应记审计(tunnel_opened)")
	}
}

// TestBoltTenantFilterIsExact bbolt 任务列表的租户过滤必须是精确匹配,不能被子串预筛代替:
// 预筛只看"这一行 JSON 里是否出现租户名",命令里恰好含别家租户名的任务会通过预筛。
func TestBoltTenantFilterIsExact(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.SaveTask(StoredTask{
		Request: proto.TaskRequest{TaskID: "t-g-1", Type: proto.TaskPowerShell, AgentID: "g1", Payload: json.RawMessage(`{"command":"Write-Output acme"}`)},
		Status:  StatusPending, Tenant: "globex",
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.ListTasksQuery(taskstore.TaskQuery{Tenant: "acme"}); len(got) != 0 {
		t.Errorf("命令里含 'acme' 的 globex 任务泄漏给了 acme: %d 条", len(got))
	}
	if got, _ := store.ListTasksQuery(taskstore.TaskQuery{Tenant: "globex"}); len(got) != 1 {
		t.Errorf("本租户应查到自己的任务: %d 条", len(got))
	}
}

// TestOrgProvisioningFromCredentials 凭据里的租户在启动时建组织;已禁用的组织不会被重新启用。
func TestOrgProvisioningFromCredentials(t *testing.T) {
	m := NewTenantManager()
	m.CreateOrg(Organization{ID: "globex", Name: "globex", Enabled: true})
	m.SetOrgEnabled("globex", false)
	r := NewRelay(Config{Token: isoTokenCfg}).WithTenants(m)
	if o := r.tenants.GetOrg("acme"); o == nil || !o.Enabled {
		t.Errorf("凭据里的租户应自动建立启用的组织: %+v", o)
	}
	if o := r.tenants.GetOrg("globex"); o == nil || o.Enabled {
		t.Errorf("已禁用的组织不得被启动时的自动供给重新启用: %+v", o)
	}
}

// TestEnrollTokenScopeByBinding 注册令牌的签发范围 = 调用者租户(或全局 admin)。
func TestEnrollTokenScopeByBinding(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/enroll-token", isoAdmin, map[string]any{"agent_id": "acme-01"}), http.StatusOK, "全局 admin 为租户已绑定的 ID 签发注册令牌")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/enroll-token", isoHcorpAdm, map[string]any{"agent_id": "acme-01"}), http.StatusForbidden, "租户级 admin 为别家已绑定的 ID 签发")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/enroll-token", isoHcorpAdm, map[string]any{"agent_id": "agent-WS09-unknown1"}), http.StatusOK, "租户级 admin 为尚未绑定的 ID 签发")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/enroll-token", isoHcorpAdm, map[string]any{"agent_id": "admin-01"}), http.StatusForbidden, "租户级 admin 为 admin 域已接入的 ID 签发")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/enroll-token", isoAcmeOp, map[string]any{"agent_id": "acme-01"}), http.StatusForbidden, "operator 签发注册令牌")
}

// TestScriptRunPassesCommandPolicy 脚本库运行与 script 类型任务过同一道命令策略。
func TestScriptRunPassesCommandPolicy(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts", isoGlobOp, map[string]any{"name": "fmt.ps1", "content": "Format-Volume -DriveLetter D"}), http.StatusCreated, "globex 上传脚本")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts/fmt.ps1/run", isoGlobOp, map[string]any{"agent_id": "globex-01"}), http.StatusForbidden, "运行含高危命令的脚本")
	if q := isoRequest(t, srv, "GET", "/api/audit/query", isoGlobOp, nil); !strings.Contains(q.raw, "task_blocked") {
		t.Errorf("脚本库的拦截应记审计: %.200s", q.raw)
	}
}

// TestCEFAndSyslogEscapeRecordFields CEF / Syslog 导出对记录里的字段转义(此前只转义 Detail)。
func TestCEFAndSyslogEscapeRecordFields(t *testing.T) {
	rec := auditRecord{AuditEntry: AuditEntry{TS: 1, Event: "task_result", AgentID: "evil|src=1.2.3.4\nCEF:0|fake", Operator: "acme/op=x", Detail: "d"}}
	cef := formatCEF(rec)
	// dst 里的 | 与 = 被转义、换行写成字面量:SIEM 侧不会再把它读成新的扩展字段 / 新记录
	if !strings.Contains(cef, `dst=evil\|src\=1.2.3.4\nCEF:0\|fake`) || strings.Contains(cef, "\n") {
		t.Errorf("CEF 未正确转义 dst: %s", cef)
	}
	if !strings.Contains(cef, `suser=acme/op\=x`) {
		t.Errorf("CEF 未正确转义 suser: %s", cef)
	}
	if sl := formatSyslog(rec); strings.Contains(sl, "\n") || !strings.Contains(sl, "evil|src=1.2.3.4\\nCEF") {
		t.Errorf("Syslog 未转义换行: %q", sl)
	}
}

// TestInvalidAgentIDRejectedAtRegistration 含分隔符 / 控制字符的 agent ID 在注册时被拒。
func TestInvalidAgentIDRejectedAtRegistration(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	for _, bad := range []string{"evil|src=1", "a b", "x\ny"} {
		c := isoDial(t, srv, isoAcmeOp, bad, nil)
		isoExpectRejected(t, c, "非法 agent ID "+fmt.Sprintf("%q", bad))
	}
	isoWaitOnline(t, r, "evil|src=1", false)
}

// ---------------------------------------------------------------- 第二轮变异实验补的缺口

// TestForeignTaskProgressIsRejected 进度帧同样绑定到本连接的 Agent(结果 / ack / nack 之外的第四种)。
func TestForeignTaskProgressIsRejected(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	h2Dial(t, srv, isoGlobOp, "globex-p14", nil)
	acme := h2Dial(t, srv, isoAcmeOp, "acme-p14", nil)
	isoWaitOnline(t, r, "globex-p14", true)
	isoWaitOnline(t, r, "acme-p14", true)
	v := "cli-powershell-1700000000141"
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoGlobOp, isoTaskBody(v, "globex-p14")), http.StatusAccepted, "globex 提交")
	own, stop := isoSubscribe(t, srv, isoAcmeOp) // 上报者自己租户的订阅者:合法的进度会到这里
	defer stop()
	time.Sleep(300 * time.Millisecond)
	acme.send(proto.TypeTaskProgress, proto.TaskProgress{TaskID: v, Step: "step", Message: "FORGED-PROGRESS", Percent: 50})
	time.Sleep(500 * time.Millisecond)
	for _, ev := range h2DrainEvents(own, 300*time.Millisecond) {
		if ev.kind == proto.TypeTaskProgress {
			t.Errorf("别家任务的进度帧被广播了: %+v", ev)
		}
	}
}

// TestCancelWithoutPersistenceStillChecksAgentAccess 未启用持久化时无从查任务记录,取消请求里的
// agent_id 就是唯一的依据——归属检查必须仍然生效。
func TestCancelWithoutPersistenceStillChecksAgentAccess(t *testing.T) {
	r := NewRelay(Config{Addr: ":0", Token: isoTokenCfg, InstallToken: isoDeploy})
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	mux.HandleFunc("/agent", r.handleAgentWS)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	h2Dial(t, srv, isoAcmeOp, "acme-p15", nil)
	h2Dial(t, srv, isoGlobOp, "globex-p15", nil)
	isoWaitOnline(t, r, "acme-p15", true)
	isoWaitOnline(t, r, "globex-p15", true)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", isoGlobOp, map[string]any{"task_id": "x-1", "agent_id": "acme-p15"}), http.StatusForbidden, "无持久化时跨租户取消(填对方的 agent)")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", isoGlobOp, map[string]any{"task_id": "x-1", "agent_id": "globex-p15"}), http.StatusAccepted, "无持久化时取消自己 Agent 上的任务")
}

// TestScriptLibraryRejectsInvalidTenantScope 全局 admin 可用 ?tenant= 指定命名空间,但值必须合法
// (它会成为脚本库的子目录名)。
func TestScriptLibraryRejectsInvalidTenantScope(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	for _, bad := range []string{"../x", "bad tenant", "a/b"} {
		q := url.QueryEscape(bad)
		isoWantCode(t, isoRequest(t, srv, "GET", "/api/scripts?tenant="+q, isoAdmin, nil), http.StatusBadRequest, "非法 tenant 列脚本 "+bad)
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts?tenant="+q, isoAdmin, map[string]any{"name": "s.ps1", "content": "x"}), http.StatusBadRequest, "非法 tenant 传脚本 "+bad)
	}
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/scripts?tenant=acme", isoAdmin, nil), http.StatusOK, "合法 tenant 列脚本")
}

// TestUnboundOnlineAgentResolvesFromRegistry 单 admin 部署不写绑定:在线 Agent 的归属回落到注册表里的
// 连接租户(admin 域);从未见过的 ID 才是未知。
func TestUnboundOnlineAgentResolvesFromRegistry(t *testing.T) {
	single := NewRelay(Config{Token: "legacy-secret-123"})
	single.agents.Register(proto.Register{AgentID: "s-online"}, &wsConn{tenant: ""})
	if tn, ok := single.agentBoundTenant("s-online"); !ok || tn != "" {
		t.Errorf("未绑定但在线的 Agent 应从注册表回落出归属(空租户),得到 %q,%v", tn, ok)
	}
	if _, ok := single.agentBoundTenant("s-never-seen"); ok {
		t.Error("从未注册过的 ID 应是未知")
	}
}
