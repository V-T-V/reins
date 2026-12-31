package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// 异步批次按任务的执行结果计数——走真实链路的用例(第五轮第三十一批):
// 真 WebSocket 连入的假 Agent + 真 store + Relay 的完整路由。结果帧是 Agent 从 WS 上送回来的,
// 经的是生产的 results().OnResult(归属校验、落盘、审计、钩子),不是直接调函数。

// wireAgent 真 WS 连入 Relay 的假 Agent:注册时带 tag(批次按 tag 选目标),把收到的任务 ID 交给用例。
type wireAgent struct {
	t   *testing.T
	id  string
	c   *websocket.Conn
	mu  sync.Mutex
	got chan string
}

func dialTaggedAgent(t *testing.T, srv *httptest.Server, id string, tags map[string]string) *wireAgent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/agent"
	c, _, err := websocket.Dial(ctx, url, nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil,无需关闭
	if err != nil {
		t.Fatalf("Agent %s 连接失败: %v", id, err)
	}
	a := &wireAgent{t: t, id: id, c: c, got: make(chan string, 16)}
	t.Cleanup(func() { _ = c.CloseNow() })
	a.send(proto.TypeRegister, proto.Register{AgentID: id, Hostname: "fake", OS: "windows/amd64", Capabilities: []string{proto.TaskPowerShell}, Tags: tags})
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var env proto.Envelope
			if json.Unmarshal(data, &env) != nil || env.Type != proto.TypeTaskRequest {
				continue
			}
			var task proto.TaskRequest
			if env.Decode(&task) != nil {
				continue
			}
			select {
			case a.got <- task.TaskID:
			default:
			}
		}
	}()
	return a
}

func (a *wireAgent) send(typ string, payload any) {
	env, err := proto.NewEnvelope(typ, a.id, "relay", payload)
	if err != nil {
		a.t.Errorf("构造 %s 失败: %v", typ, err)
		return
	}
	b, _ := json.Marshal(env)
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.c.Write(wctx, websocket.MessageText, b); err != nil {
		a.t.Errorf("发送 %s 失败: %v", typ, err)
	}
}

// result 把一条任务的结局从 WS 上送回去(生产的回流路径)。
func (a *wireAgent) result(taskID string, success bool, exitCode int, errMsg string) {
	a.send(proto.TypeTaskResult, proto.TaskResult{TaskID: taskID, Success: success, ExitCode: exitCode, Error: errMsg})
}

// waitTask 等 Relay 下发任务(上限 5 秒),返回任务 ID。
func (a *wireAgent) waitTask(t *testing.T) string {
	t.Helper()
	select {
	case id := <-a.got:
		return id
	case <-time.After(5 * time.Second):
		t.Fatalf("Agent %s 没收到任务下发", a.id)
		return ""
	}
}

// postWireBatch 经完整路由提交一个批次(10 秒超时、不重试),返回 batch_id。Relay 是 dev 模式、没配 token,不带鉴权。
func postWireBatch(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	body := `{"tag":"env=prod","type":"powershell","payload":{"command":"Get-Date"},"timeout":10,"max_retries":0}`
	resp, err := http.Post(srv.URL+"/api/batch", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("提交批次失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("提交批次应 202,实际 %d", resp.StatusCode)
	}
	var started struct {
		BatchID string `json:"batch_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&started); err != nil || started.BatchID == "" {
		t.Fatalf("拿不到 batch_id: %v %+v", err, started)
	}
	return started.BatchID
}

// wireSnap 取一张快照(完整路由,不带鉴权)。
func wireSnap(t *testing.T, srv *httptest.Server, batchID string) map[string]any {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/batch/" + batchID)
	if err != nil {
		t.Fatalf("取快照失败: %v", err)
	}
	defer resp.Body.Close()
	var snap map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("解析快照失败: %v", err)
	}
	return snap
}

// waitWireBatch 轮询到条件成立(上限 5 秒),返回那一张快照。
func waitWireBatch(t *testing.T, srv *httptest.Server, batchID string, cond func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var snap map[string]any
	for {
		snap = wireSnap(t, srv, batchID)
		if cond(snap) {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("等不到要的快照,最后一张: %v", snap)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// countBatchRegistry Relay 里还挂着多少条「批次里的任务」的登记项。
func countBatchRegistry(r *Relay) int {
	n := 0
	r.batchTasks.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

func stateError(snap map[string]any, agentID string) string {
	st := stateOf(snap, agentID)
	if st == nil {
		return "<没有这个目标>"
	}
	s, _ := st["Error"].(string)
	return s
}

// TestBatchOverTheWireWaitsForResults 两个目标都收到了任务、都没出结果:批次 running、在跑 2;
// 一条失败(退出码 3)之后还在等另一条;另一条成功之后才 finished——成功 1 / 失败 1 / 成功率 0.5,
// 终态聚合(SSE done 事件带的那个)同口径,登记项清空。
func TestBatchOverTheWireWaitsForResults(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a1 := dialTaggedAgent(t, srv, "w-1", map[string]string{"env": "prod"})
	a2 := dialTaggedAgent(t, srv, "w-2", map[string]string{"env": "prod"})
	waitBacklog(t, "两个 Agent 没注册上", 3*time.Second, func() bool {
		return r.agents.Conn("w-1") != nil && r.agents.Conn("w-2") != nil
	})
	id := postWireBatch(t, srv)
	t1 := a1.waitTask(t)
	t2 := a2.waitTask(t)
	snap := waitWireBatch(t, srv, id, func(s map[string]any) bool { return numOf(s, "executing") == 2 })
	if snap["status"] != "running" || numOf(snap, "succeeded") != 0 || numOf(snap, "done") != 0 {
		t.Fatalf("两个任务都交出去了、都还没出结果:应 running / 成功 0 / 已出结局 0,实际 %v", snap)
	}
	if st, _ := taskStatus(s, t1); st != StatusDispatched {
		t.Fatalf("任务确实交出去了(落盘是 dispatched),实际 %s", st)
	}
	a1.result(t1, false, 3, "exit status 3")
	snap = waitWireBatch(t, srv, id, func(s map[string]any) bool { return numOf(s, "failed") == 1 })
	if snap["status"] != "running" || numOf(snap, "executing") != 1 {
		t.Fatalf("一条失败之后还在等另一条:应 running / 在跑 1,实际 %v", snap)
	}
	if e := stateError(snap, "w-1"); !strings.Contains(e, "3") || !strings.Contains(e, "exit status 3") {
		t.Fatalf("失败的目标应写明退出码和错误,实际 %q", e)
	}
	a2.result(t2, true, 0, "")
	snap = waitWireBatch(t, srv, id, func(s map[string]any) bool { return s["status"] == "finished" })
	if numOf(snap, "succeeded") != 1 || numOf(snap, "failed") != 1 || numOf(snap, "executing") != 0 || numOf(snap, "success_rate") != 0.5 {
		t.Fatalf("终态应成功 1 / 失败 1 / 在跑 0 / 成功率 0.5,实际 %v", snap)
	}
	tb, _ := r.lookupBatch(id)
	if tb.result == nil || tb.result.SuccessRate() != 0.5 {
		t.Fatalf("终态聚合应按执行结果(成功率 0.5),实际 %+v", tb.result)
	}
	for _, tg := range tb.result.Targets {
		if want := tg.AgentID == "w-2"; tg.Success != want || !tg.Delivered {
			t.Fatalf("聚合结果里 %s:应 Delivered 且 Success=%v,实际 %+v", tg.AgentID, want, tg)
		}
	}
	if n := countBatchRegistry(r); n != 0 {
		t.Fatalf("批次收尾后登记项应清空,实际 %d 条", n)
	}
}

// TestBatchTimesOutWhenAResultNeverComes Agent 收了任务一直不回结果:到了等待上限按失败收尾(「超时没有结果」),
// 任务本身没被动;之后迟到的结果照常落盘,但批次不改判。
func TestBatchTimesOutWhenAResultNeverComes(t *testing.T) {
	old := batchOutcomeWait
	batchOutcomeWait = func(int) time.Duration { return 200 * time.Millisecond }
	t.Cleanup(func() { batchOutcomeWait = old })
	r, srv, s := newBacklogRelay(t)
	a1 := dialTaggedAgent(t, srv, "w-1", map[string]string{"env": "prod"})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("w-1") != nil })
	id := postWireBatch(t, srv)
	t1 := a1.waitTask(t)
	snap := waitWireBatch(t, srv, id, func(s map[string]any) bool { return s["status"] == "finished" })
	if numOf(snap, "succeeded") != 0 || numOf(snap, "failed") != 1 || numOf(snap, "success_rate") != 0 {
		t.Fatalf("没等到结果:应成功 0 / 失败 1 / 成功率 0,实际 %v", snap)
	}
	if e := stateError(snap, "w-1"); !strings.Contains(e, "超时没有结果") {
		t.Fatalf("应写明「超时没有结果」,实际 %q", e)
	}
	if st, _ := taskStatus(s, t1); st != StatusDispatched {
		t.Fatalf("收尾只动批次、不动任务本身(仍应是 dispatched),实际 %s", st)
	}
	if n := countBatchRegistry(r); n != 0 {
		t.Fatalf("收尾后登记项应清空,实际 %d 条", n)
	}
	a1.result(t1, true, 0, "")
	waitBacklog(t, "迟到的结果没被落盘", 3*time.Second, func() bool {
		st, _ := taskStatus(s, t1)
		return st == StatusCompleted
	})
	snap = wireSnap(t, srv, id)
	if numOf(snap, "succeeded") != 0 || numOf(snap, "failed") != 1 {
		t.Fatalf("迟到的结果不该改写已经收尾的批次,实际 %v", snap)
	}
}

// TestBatchStopsWaitingWhenTheTaskIsCancelled 任务被取消(POST /api/tasks/cancel):批次不再等它,按失败收尾、写明「任务已取消」。
func TestBatchStopsWaitingWhenTheTaskIsCancelled(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a1 := dialTaggedAgent(t, srv, "w-1", map[string]string{"env": "prod"})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("w-1") != nil })
	id := postWireBatch(t, srv)
	t1 := a1.waitTask(t)
	waitWireBatch(t, srv, id, func(s map[string]any) bool { return numOf(s, "executing") == 1 })
	resp, err := http.Post(srv.URL+"/api/tasks/cancel", "application/json", strings.NewReader(`{"task_id":"`+t1+`","reason":"test"}`))
	if err != nil {
		t.Fatalf("取消失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("取消应 202,实际 %d", resp.StatusCode)
	}
	snap := waitWireBatch(t, srv, id, func(s map[string]any) bool { return s["status"] == "finished" })
	if numOf(snap, "failed") != 1 || numOf(snap, "succeeded") != 0 {
		t.Fatalf("任务被取消:应失败 1 / 成功 0,实际 %v", snap)
	}
	if e := stateError(snap, "w-1"); e != "任务已取消" {
		t.Fatalf("应写明「任务已取消」,实际 %q", e)
	}
	if st, _ := taskStatus(s, t1); st != StatusCancelled {
		t.Fatalf("任务本身应是 cancelled,实际 %s", st)
	}
	if n := countBatchRegistry(r); n != 0 {
		t.Fatalf("收尾后登记项应清空,实际 %d 条", n)
	}
}

// TestBatchCountsOneOutcomePerTask 同一条任务送回两次结局(先失败后成功):只认第一个。
func TestBatchCountsOneOutcomePerTask(t *testing.T) {
	_, srv, _ := newBacklogRelay(t)
	a1 := dialTaggedAgent(t, srv, "w-1", map[string]string{"env": "prod"})
	id := postWireBatch(t, srv)
	t1 := a1.waitTask(t)
	a1.result(t1, false, 1, "boom")
	waitWireBatch(t, srv, id, func(s map[string]any) bool { return s["status"] == "finished" })
	a1.result(t1, true, 0, "")
	time.Sleep(150 * time.Millisecond)
	snap := wireSnap(t, srv, id)
	if numOf(snap, "succeeded") != 0 || numOf(snap, "failed") != 1 {
		t.Fatalf("同一条任务送回两次结局:只认第一个(失败 1 / 成功 0),实际 %v", snap)
	}
}

// TestBatchMixedDeliveryFailureAndExecution 一个目标投递失败(Agent 掉线)、另一个投递成功后执行成功:
// 失败 1 / 成功 1;投递失败的那条不会被当成执行结果再等。
func TestBatchMixedDeliveryFailureAndExecution(t *testing.T) {
	r, srv, _ := newBacklogRelay(t)
	a1 := dialTaggedAgent(t, srv, "w-1", map[string]string{"env": "prod"})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("w-1") != nil })
	// w-2 在注册表里带着同一个 tag,但连接是空的 → 投递函数报「离线」
	r.agents.Register(proto.Register{AgentID: "w-2", Tags: map[string]string{"env": "prod"}}, nil)
	t.Cleanup(func() { r.agents.Unregister("w-2", nil) }) // 收尾时别让 Relay 的清理等它等满 3 秒
	id := postWireBatch(t, srv)
	t1 := a1.waitTask(t)
	snap := waitWireBatch(t, srv, id, func(s map[string]any) bool { return numOf(s, "failed") == 1 })
	if snap["status"] != "running" || numOf(snap, "executing") != 1 {
		t.Fatalf("投递结束:应失败 1(投递失败)/ 在跑 1 / 还没完,实际 %v", snap)
	}
	if e := stateError(snap, "w-2"); !strings.Contains(e, "离线") {
		t.Fatalf("投递失败的目标应写明投递错误,实际 %q", e)
	}
	a1.result(t1, true, 0, "")
	snap = waitWireBatch(t, srv, id, func(s map[string]any) bool { return s["status"] == "finished" })
	if numOf(snap, "succeeded") != 1 || numOf(snap, "failed") != 1 || numOf(snap, "success_rate") != 0.5 {
		t.Fatalf("终态应成功 1 / 失败 1 / 成功率 0.5,实际 %v", snap)
	}
}
