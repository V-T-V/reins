package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// 第五轮第四十一批:任务与结果的大小上限。
//
// 真机上量到(修前 = 578b338):一条 stdout 约 40 MiB 的 powershell 命令——Agent 把整个输出放进结果帧,Relay 读 Agent 帧有
// 32 MiB 的读上限,这一帧超了,Relay 断开这条连接:结果丢了,任务卡在 acknowledged;reaper 在 timeout×3(最小 300 秒)之后回退
// 重投,Agent 把幂等缓存里那份超大结果再发一次,连接又断;一直到 5 次投递机会用完任务才转 failed——约 20 分钟里这条 Agent 的
// 连接每 5 分钟断一次。反方向同理:任务体超过读上限的帧发给 Agent,Agent 那头断连接。
//
// 这里用到的都是加固前后都有的 API(REST + 既有方法),可以原样放到修前的代码上跑——修前应当红。

// b41BigPayload 生成约 n 字节的 script 载荷。内容是随机的十六进制注释行:全是同一个字符的话,「看序列化后的大小」
// 这类判定可能被内容骗过去(顺手也保证命令策略不会拦它——全是注释)。
// b41JustOver 序列化后刚过任务体上限(16 MiB)、整个请求体又不到 17 MiB 的载荷大小(内容里的换行在 JSON 里占两个字符,序列化后
// 约 1.03 倍)。第四十四批起,请求体超过 17 MiB 的在读的时候就被拒(413,审计 request_oversized),走不到任务体闸——
// 这个文件测的是任务体闸,所以要挑「过了 16 MiB、没过 17 MiB」的;读之前就拒的那道闸在 body_limit_test.go。
const b41JustOver = 16<<20 + 256<<10

func b41BigPayload(n int) map[string]any {
	rng := rand.New(rand.NewSource(41)) //nolint:gosec // 测试数据
	var b strings.Builder
	b.WriteString("Write-Output start\r\n")
	const hexDigits = "0123456789abcdef"
	line := make([]byte, 62)
	for b.Len() < n {
		for i := range line {
			line[i] = hexDigits[rng.Intn(16)]
		}
		b.WriteString("# ")
		b.Write(line)
		b.WriteString("\r\n")
	}
	return map[string]any{"lang": "ps1", "content": b.String()}
}

// b41StreamGuard 流式入口那条请求最多等多久。它只是防挂死的上限,不是被测的性质(被测的是状态码):
// 修前流式端点对超大任务回一个一直开着的 SSE 流,所以不能像别的入口那样把正文读完。
// 原先写 3 秒,平常够用;竞态检测下 18 MB 的请求体 3 秒发不完(2027-01-01 PR 6 的门禁里本机 `-race` 三跑三红,
// 报的是 Client.Timeout 而不是状态码不对)——放到 15 秒(2027-01-01 PR 7)。
const b41StreamGuard = 15 * time.Second

// b41PostTimed 发请求但最多等 d(流式端点在修前会回一个一直开着的 SSE 流——状态码到了就不等正文)。
func b41PostTimed(t *testing.T, srv *httptest.Server, path, token string, body any, d time.Duration) int {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("构造请求体: %v", err)
	}
	req, err := http.NewRequest("POST", srv.URL+path, strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: d}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 512)
	_, _ = resp.Body.Read(buf) // 正文读不读得到都无所谓(SSE 流会读到超时)
	return resp.StatusCode
}

// b41SawTask Agent 的帧日志里有没有这条任务。
func b41SawTask(tp *h2Tap, taskID string) bool {
	log, _ := tp.snapshot()
	for _, e := range log {
		if strings.Contains(e, "id="+taskID+" ") {
			return true
		}
	}
	return false
}

// TestOversizedTaskIsRejectedWhileTheAgentIsOffline 离线分支:超大的任务不能排队——排了也永远投不出去,
// 还会在每次补投时把 Agent 的连接挤断。
func TestOversizedTaskIsRejectedWhileTheAgentIsOffline(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	const agent = "size-offline-01"
	b40OfflineBoundAgent(t, r, srv, isoAdmin, agent)

	body := isoTaskBody("b41-big-offline", agent)
	body["type"] = proto.TaskScript
	body["payload"] = b41BigPayload(b41JustOver)
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAdmin, body), http.StatusRequestEntityTooLarge, "超过单帧预算的任务(Agent 离线)")
	if msg, _ := res.body["error"].(string); !strings.Contains(msg, "16 MiB") {
		t.Errorf("应答应当说清上限是多少,得到: %q", msg)
	}
	if got := b40TaskStatus(t, srv, isoAdmin, "b41-big-offline"); got != "" {
		t.Errorf("被拒的任务不该留下记录,状态却是 %q", got)
	}
	if entries := b40AuditEntries(t, srv, isoAdmin, "task_oversized", "b41-big-offline"); len(entries) == 0 {
		t.Errorf("拒绝超大任务应当记审计 task_oversized")
	}

	// 同一条路上正常大小的任务照常排队
	small := isoTaskBody("b41-small-offline", agent)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAdmin, small), http.StatusAccepted, "正常大小的任务(Agent 离线)照常排队")
}

// TestOversizedTaskNeverReachesTheAgent Agent 在线:超大的任务回 413,不落盘,Agent 一帧都收不到。
func TestOversizedTaskNeverReachesTheAgent(t *testing.T) {
	r, srv, _ := h2Relay(t, isoTokenCfg)
	const agent = "size-online-01"
	tp := h2Dial(t, srv, isoAdmin, agent, nil)
	isoWaitOnline(t, r, agent, true)

	body := isoTaskBody("b41-big-online", agent)
	body["type"] = proto.TaskScript
	body["payload"] = b41BigPayload(b41JustOver)
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAdmin, body), http.StatusRequestEntityTooLarge, "超过单帧预算的任务(Agent 在线)")
	if msg, _ := res.body["error"].(string); !strings.Contains(msg, "字节") || !strings.Contains(msg, "16 MiB") {
		t.Errorf("应答应当说清这条任务有多大、上限是多少,得到: %q", msg)
	}
	time.Sleep(150 * time.Millisecond)
	if b41SawTask(tp, "b41-big-online") {
		t.Errorf("Agent 不该收到这条任务")
	}
	if cur, _ := r.store.GetTask("b41-big-online"); cur != nil {
		t.Errorf("被拒的任务不该落盘,状态 %s", cur.Status)
	}

	// 正常大小的照常下发
	ok := isoTaskBody("b41-small-online", agent)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAdmin, ok), http.StatusAccepted, "正常大小的任务照常下发")
	if !b40WaitTapLog(tp, "TASK_REQUEST id=b41-small-online type=powershell", 2*time.Second) {
		t.Errorf("正常大小的任务应当到达 Agent")
	}
}

// TestOversizedPayloadIsRejectedAtEveryEntryPoint 会产生任务的入口逐个过:正常大小的收,超大的 413,Agent 只收到正常的那几条。
func TestOversizedPayloadIsRejectedAtEveryEntryPoint(t *testing.T) {
	r, srv, _ := h2Relay(t, isoTokenCfg)
	const agent = "size-entries-01"
	tp := h2Dial(t, srv, isoAdmin, agent, map[string]string{"env": "prod"})
	isoWaitOnline(t, r, agent, true)
	defer func() {
		for _, id := range []string{"b41-e-cron-small", "b41-e-cron-big"} {
			_ = isoRequest(t, srv, "DELETE", "/api/crons/"+id, isoAdmin, nil)
		}
	}()

	small := map[string]any{"lang": "ps1", "content": "Write-Output ok"}
	single := func(id string, p map[string]any) map[string]any {
		b := isoTaskBody(id, agent)
		b["type"] = proto.TaskScript
		b["payload"] = p
		return b
	}
	cases := []struct {
		what  string
		slug  string // 进任务 ID / 规则 ID 的英文短名(规则 ID 只认字母、数字、. _ -)
		path  string
		body  func(id string, p map[string]any) any
		small int  // 正常大小的应当回什么
		timed bool // 修前的成功应答是一个一直开着的流:只等状态码
	}{
		{"单发", "single", "/api/tasks", func(id string, p map[string]any) any { return single(id, p) }, http.StatusAccepted, false},
		{"流式", "stream", "/api/tasks/stream", func(id string, p map[string]any) any { return single(id, p) }, http.StatusOK, true},
		{"同步批量", "syncbatch", "/api/tasks/batch", func(_ string, p map[string]any) any {
			return map[string]any{"tag": "env=prod", "type": proto.TaskScript, "payload": p, "timeout": 30}
		}, http.StatusAccepted, false},
		{"异步批量", "asyncbatch", "/api/batch", func(_ string, p map[string]any) any {
			return map[string]any{"tag": "env=prod", "type": proto.TaskScript, "payload": p, "timeout": 30}
		}, http.StatusAccepted, false},
		{"编排", "dag", "/api/dag", func(_ string, p map[string]any) any {
			return map[string]any{"name": "b41-entries", "nodes": []map[string]any{{"id": "n1", "tag": "env=prod", "type": proto.TaskScript, "payload": p, "timeout": 30}}}
		}, http.StatusAccepted, false},
		{"定时规则", "cron", "/api/crons", func(id string, p map[string]any) any {
			return map[string]any{"id": id, "cron_expr": "@every 1h", "task_type": proto.TaskScript, "agent_id": agent, "payload": p, "timeout": 30}
		}, http.StatusCreated, false},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			post := func(id string, p map[string]any) int {
				if c.timed {
					return b41PostTimed(t, srv, c.path, isoAdmin, c.body(id, p), b41StreamGuard)
				}
				return isoRequest(t, srv, "POST", c.path, isoAdmin, c.body(id, p)).code
			}
			if got := post("b41-e-"+c.slug+"-small", small); got != c.small {
				t.Errorf("正常大小:状态码 = %d,期望 %d", got, c.small)
			}
			if got := post("b41-e-"+c.slug+"-big", b41BigPayload(b41JustOver)); got != http.StatusRequestEntityTooLarge {
				t.Errorf("超大:状态码 = %d,期望 413", got)
			}
			if c.what == "定时规则" {
				if _, ok := r.scheduler.GetRule("b41-e-" + c.slug + "-big"); ok {
					t.Errorf("超大的规则不该建出来")
				}
			}
		})
	}

	// 脚本库运行:库里的两份脚本。大的那份从第四十二批起传不上来了(上传有 8 MiB 的上限,回 413)——
	// 直接写进脚本库目录,扮「上限之前就在库里」的旧文件;运行它的那一道闸照旧要拦。
	for _, s := range []struct{ name, content string }{{"b41-small.ps1", "Write-Output ok"}, {"b41-big.ps1", b41BigPayload(17 << 20)["content"].(string)}} {
		res := isoRequest(t, srv, "POST", "/api/scripts", isoAdmin, map[string]any{"name": s.name, "content": s.content})
		if len(s.content) > 8<<20 {
			isoWantCode(t, res, http.StatusRequestEntityTooLarge, "上传超限的脚本 "+s.name)
			if err := os.WriteFile(filepath.Join(scriptLib.dir, s.name), []byte(s.content), 0644); err != nil {
				t.Fatalf("直接写进脚本库: %v", err)
			}
			continue
		}
		isoWantCode(t, res, http.StatusCreated, "上传脚本 "+s.name)
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts/b41-small.ps1/run", isoAdmin, map[string]any{"agent_id": agent}), http.StatusAccepted, "运行库里的脚本(正常大小)")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts/b41-big.ps1/run", isoAdmin, map[string]any{"agent_id": agent}), http.StatusRequestEntityTooLarge, "运行库里的脚本(超大)")

	time.Sleep(200 * time.Millisecond)
	log, _ := tp.snapshot()
	var got []string
	for _, e := range log {
		if strings.HasPrefix(e, "TASK_REQUEST") {
			got = append(got, e)
		}
	}
	for _, e := range got {
		t.Logf("Agent 收到: %s", e)
	}
	for _, e := range got {
		if strings.Contains(e, "-big") {
			t.Errorf("Agent 收到了超大的任务: %s", e)
		}
	}
	// 单发 / 流式 / 同步批量 / 异步批量 / 编排 / 脚本库:各一条小的
	if len(got) < 6 {
		t.Errorf("正常大小的那几条应当到达 Agent(单发 / 流式 / 同步批量 / 异步批量 / 编排 / 脚本库),实际 %d 条", len(got))
	}
}

// TestEnablingARuleWithAnOversizedPayloadIsRejected 规则本身是在闸之前建下的(或直接写进存储的):启用时同样过大小这道闸。
func TestEnablingARuleWithAnOversizedPayloadIsRejected(t *testing.T) {
	r, srv, _ := h2Relay(t, isoTokenCfg)
	const agent = "size-cron-01"
	h2Dial(t, srv, isoAdmin, agent, nil)
	isoWaitOnline(t, r, agent, true)

	payload, err := json.Marshal(b41BigPayload(17 << 20))
	if err != nil {
		t.Fatal(err)
	}
	rule := CronRule{ID: "b41-big-rule", CronExpr: "@every 1h", TaskType: proto.TaskScript, AgentID: agent, Payload: payload, Timeout: 30, Enabled: false, CreatedAt: -1}
	if err := r.scheduler.AddRule(rule); err != nil {
		t.Fatalf("直接写进存储: %v", err)
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/b41-big-rule/enable", isoAdmin, nil), http.StatusRequestEntityTooLarge, "启用超大载荷的规则")
	if got, ok := r.scheduler.GetRule("b41-big-rule"); !ok || got.Enabled {
		t.Errorf("规则应当还是禁用的,得到 enabled=%v", got.Enabled)
	}
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/crons/b41-big-rule", isoAdmin, nil), http.StatusOK, "删除超大载荷的规则(删除照常)")
}

// TestQueuedOversizedTaskFailsInsteadOfBeingDispatched 闸之前就排进存储的超大任务(旧 Relay 留下的、或者别的路径写进来的):
// 投递这一步兜底——不发帧,任务直接转 failed 并说明原因,而不是每轮补投都去挤断 Agent 的连接。
func TestQueuedOversizedTaskFailsInsteadOfBeingDispatched(t *testing.T) {
	r, srv, _ := h2Relay(t, isoTokenCfg)
	const agent = "size-queued-01"
	tp := h2Dial(t, srv, isoAdmin, agent, nil)
	isoWaitOnline(t, r, agent, true)

	payload, err := json.Marshal(b41BigPayload(17 << 20))
	if err != nil {
		t.Fatal(err)
	}
	task := proto.TaskRequest{TaskID: "b41-queued-big", Type: proto.TaskScript, AgentID: agent, Payload: payload, Timeout: 30}
	now := time.Now().UnixMilli()
	if err := r.store.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now, Submitted: "admin"}); err != nil {
		t.Fatalf("写进存储: %v", err)
	}

	r.dispatcher().OnConnect(agent)

	if b41SawTask(tp, "b41-queued-big") {
		t.Errorf("超大的任务不该被投出去")
	}
	cur, err := r.store.GetTask("b41-queued-big")
	if err != nil || cur == nil {
		t.Fatalf("读任务: %v", err)
	}
	if cur.Status != StatusFailed {
		t.Errorf("超大的排队任务应当转 failed,状态 %s", cur.Status)
	}
	res, err := r.store.GetResult("b41-queued-big")
	if err != nil || res == nil {
		t.Fatalf("读结果: %v", err)
	}
	if res.Success || !strings.Contains(res.Error, "过大") {
		t.Errorf("结果应当说明任务体过大,得到 success=%v error=%q", res.Success, res.Error)
	}
	if n := r.agents.InFlight(agent); n != 0 {
		t.Errorf("没投出去就不该计在途,在途 = %d", n)
	}

	// 已完成的超大任务(闸之前执行完的)再被递到投递这一步:不发帧,也不改写成失败——
	// 这一条修前修后都该是绿的,守的是这道兜底别把做完的事抹掉
	done := proto.TaskRequest{TaskID: "b41-queued-done", Type: proto.TaskScript, AgentID: agent, Payload: payload, Timeout: 30}
	if err := r.store.CreateTask(StoredTask{Request: done, Status: StatusCompleted, CreatedAt: now, UpdatedAt: now, Submitted: "admin"}); err != nil {
		t.Fatalf("写进存储(已完成): %v", err)
	}
	if err := r.store.SaveResult("b41-queued-done", proto.TaskResult{TaskID: "b41-queued-done", Success: true, Stdout: "ok"}); err != nil {
		t.Fatalf("写结果: %v", err)
	}
	conn := r.agents.Conn(agent)
	if conn == nil {
		t.Fatal("Agent 不在线")
	}
	if sent, err := r.dispatcher().Deliver(conn, done); err == nil || sent {
		t.Errorf("已完成的任务不该再投:sent=%v err=%v", sent, err)
	}
	if cur, _ := r.store.GetTask("b41-queued-done"); cur == nil || cur.Status != StatusCompleted {
		t.Errorf("已完成的任务不该被改写,状态 %v", cur)
	}
	if res, _ := r.store.GetResult("b41-queued-done"); res == nil || !res.Success || res.Stdout != "ok" {
		t.Errorf("已完成任务的结果不该被覆盖,得到 %+v", res)
	}
	if b41SawTask(tp, "b41-queued-done") {
		t.Errorf("已完成的任务不该发出去")
	}
}

// TestOversizedTaskIsNotWrittenToTheConnectionWithoutAStore 没开持久化的 Relay(任务不落盘、直接下发):同样不发帧。
// 这里单独立一个 Relay 实例,只借同一个 Agent 注册表和同一条连接——不动正在跑的那个(后台的补投协程在读它)。
func TestOversizedTaskIsNotWrittenToTheConnectionWithoutAStore(t *testing.T) {
	r, srv, _ := h2Relay(t, isoTokenCfg)
	const agent = "size-nostore-01"
	tp := h2Dial(t, srv, isoAdmin, agent, nil)
	isoWaitOnline(t, r, agent, true)

	payload, err := json.Marshal(b41BigPayload(17 << 20))
	if err != nil {
		t.Fatal(err)
	}
	conn := r.agents.Conn(agent)
	if conn == nil {
		t.Fatal("Agent 不在线")
	}
	bare := &Relay{agents: r.agents}

	sent, err := bare.dispatcher().Deliver(conn, proto.TaskRequest{TaskID: "b41-direct-big", Type: proto.TaskScript, AgentID: agent, Payload: payload, Timeout: 30})
	if err == nil || !strings.Contains(err.Error(), "上限") {
		t.Errorf("超大的任务应当被拒并说明原因,得到 sent=%v err=%v", sent, err)
	}
	if sent {
		t.Errorf("没发出去不该算投出")
	}
	time.Sleep(150 * time.Millisecond)
	if b41SawTask(tp, "b41-direct-big") {
		t.Errorf("超大的任务不该写进连接")
	}

	// 正常大小的照常发
	small, err := json.Marshal(map[string]any{"lang": "ps1", "content": "Write-Output ok"})
	if err != nil {
		t.Fatal(err)
	}
	sent, err = bare.dispatcher().Deliver(conn, proto.TaskRequest{TaskID: "b41-direct-small", Type: proto.TaskScript, AgentID: agent, Payload: small, Timeout: 30})
	if err != nil || !sent {
		t.Fatalf("正常大小的任务应当投出:sent=%v err=%v", sent, err)
	}
	if !b40WaitTapLog(tp, "TASK_REQUEST id=b41-direct-small type=script", 2*time.Second) {
		t.Errorf("正常大小的任务应当到达 Agent")
	}
}

// TestOversizedRuleIsNotExecutedWhenItFires 到点回调是第三道:规则是闸之前建下的,到点时同样不建任务——
// 建了也投不出去,每次到点都会去断 Agent 的连接。
func TestOversizedRuleIsNotExecutedWhenItFires(t *testing.T) {
	r, srv, _ := h2Relay(t, isoTokenCfg)
	const agent = "size-fire-01"
	tp := h2Dial(t, srv, isoAdmin, agent, nil)
	isoWaitOnline(t, r, agent, true)

	payload, err := json.Marshal(b41BigPayload(17 << 20))
	if err != nil {
		t.Fatal(err)
	}
	// 规则要真的在库里:回调建任务前会「再看一眼规则」,不在库里的规则本来就不执行,那样考不到这道闸
	if err := r.scheduler.AddRule(CronRule{ID: "b41-fire-big", CronExpr: "@every 1h", TaskType: proto.TaskScript, AgentID: agent, Payload: payload, Timeout: 30}); err != nil {
		t.Fatalf("建规则: %v", err)
	}
	t.Cleanup(func() { _ = r.scheduler.RemoveRule("b41-fire-big") })
	rule, ok := r.scheduler.GetRule("b41-fire-big")
	if !ok {
		t.Fatal("规则没建出来")
	}

	r.scheduler.executeRule(rule)

	time.Sleep(150 * time.Millisecond)
	if b41SawAny(tp, "cron-b41-fire-big") {
		t.Errorf("超大的规则到点不该把任务发出去")
	}
	noted := false
	for _, e := range b40AuditEntries(t, srv, isoAdmin, "task_oversized", "") {
		if d, _ := e["detail"].(string); strings.Contains(d, "规则 b41-fire-big") {
			noted = true
		}
	}
	if !noted {
		t.Errorf("到点不执行应当记审计 task_oversized")
	}
}

// b41SawAny Agent 的帧日志里有没有含这段的帧。
func b41SawAny(tp *h2Tap, part string) bool {
	log, _ := tp.snapshot()
	for _, e := range log {
		if strings.Contains(e, part) {
			return true
		}
	}
	return false
}

// TestTaskAcceptedAtAnEntryPointIsNotFailedAtDispatch 批量 / 编排 / 定时规则 / 脚本库运行只按「类型 + 载荷」量大小,
// 真任务还带着 task_id / agent_id / timeout(一两百字节)。贴着上限交上来、入口收下的任务,投递兜底不能再判它过大——
// 兜底留了余量。这一条修前修后都该是绿的,守的是「入口收下的,投递不翻账」。
func TestTaskAcceptedAtAnEntryPointIsNotFailedAtDispatch(t *testing.T) {
	r, srv, _ := h2Relay(t, isoTokenCfg)
	const agent = "size-edge-01"
	tp := h2Dial(t, srv, isoAdmin, agent, map[string]string{"env": "edge"})
	isoWaitOnline(t, r, agent, true)

	// 载荷按「类型 + 载荷」量出来恰好 = 上限 − 40 字节(内容是 ASCII,每多一个字符多一个字节)
	payload := func(n int) json.RawMessage {
		b, _ := json.Marshal(proto.ScriptTask{Lang: "ps1", Content: strings.Repeat("a", n)})
		return b
	}
	probe, _ := payloadTooLarge(proto.TaskScript, payload(1<<20))
	p := payload((1<<20 + maxTaskPayloadBytes - 40) - probe)
	if size, tooBig := payloadTooLarge(proto.TaskScript, p); tooBig || size != maxTaskPayloadBytes-40 {
		t.Fatalf("构造载荷:量出来 %d 字节 tooBig=%v,期望恰好 %d", size, tooBig, maxTaskPayloadBytes-40)
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/batch", isoAdmin, map[string]any{"tag": "env=edge", "type": proto.TaskScript, "payload": p, "timeout": 30}), http.StatusAccepted, "贴着上限的任务,入口收下")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !b41SawAny(tp, "type=script") {
		time.Sleep(20 * time.Millisecond)
	}
	if !b41SawAny(tp, "type=script") {
		t.Errorf("入口收下的任务应当在投递时照常发出去(真任务比入口量出来的多 task_id / agent_id / timeout)")
	}
	if entries := b40AuditEntries(t, srv, isoAdmin, "task_oversized", ""); len(entries) != 0 {
		t.Errorf("这条任务不该被记成 task_oversized,得到 %d 条", len(entries))
	}
}

// TestOversizedFrameFromAnOldAgentIsExplainedInTheLog 旧版 Agent(没有大小上限)连到新 Relay:超大帧照样挤断连接——
// 这是读上限的行为,Relay 这头拦不住。日志里得说清是哪回事、该怎么办(光一行「read limited at 33554433 bytes」看不出来)。
func TestOversizedFrameFromAnOldAgentIsExplainedInTheLog(t *testing.T) {
	r, srv, _ := h2Relay(t, isoTokenCfg)
	const agent = "size-oldagent-01"
	tp := h2Dial(t, srv, isoAdmin, agent, nil)
	isoWaitOnline(t, r, agent, true)

	// 日志落点要带锁:Relay 的别的协程(这条连接的 serveAgent、后台的调度 / 回收)也在往里写,测试协程同时在读。
	// 修前这里是裸的 bytes.Buffer——PR 的 CI 开着 -race,当场报数据竞争;Windows 上不开 -race 的门禁看不见。
	var logs b41LogSink
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = tp.c.Write(ctx, websocket.MessageText, bytes.Repeat([]byte("x"), agentReadLimit+(1<<20))) // 读上限一过就断,内容无所谓

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs.String(), "超过读上限") {
		time.Sleep(20 * time.Millisecond)
	}
	got := logs.String()
	if !strings.Contains(got, "message too big") {
		t.Errorf("照旧要有连接断开的那一行日志,得到: %q", b41TailOf(got, 300))
	}
	if !strings.Contains(got, "超过读上限 32 MiB") || !strings.Contains(got, "升级") {
		t.Errorf("超过读上限时应当再说一行:是哪回事、该怎么办。得到: %q", b41TailOf(got, 400))
	}
	isoWaitOnline(t, r, agent, false)
}

// b41LogSink 可并发写的日志落点(log 的输出端会被好几条协程同时写;读它的内容要与写互斥)。
type b41LogSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *b41LogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *b41LogSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// b41TailOf 字符串末尾最多 n 字节。
func b41TailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
