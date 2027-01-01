package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// 任务回流帧 / 补投 / 回收 / 取消 / 入口校验几条路径的基线行为测试(2026-12-30 Relay 架构优化·PR 1)。
//
// 拆分任务文件、把状态转换收拢到一处之前,先把现在成立的行为钉住:每一条用的都是现有入口
// (真 WS 连接上的假 Agent + bbolt 存储的 Relay),不引入新接缝;之后每一步重构都以「这些用例不变」为准。
// 只补现有测试没走到的分支——解不开的结果帧、不知道的任务、失败的结果与它的告警、回退之后才到的结果、重复的拒收、
// 结束后才到的 ACK / NACK、信封构造失败、不经存储的投递、离线时不补投、超时的 acknowledged 回收后重投、POST 的入参校验与策略拦截、
// 同一个 ID 一百路并发、取消的两个拒绝分支。

// lcOnline 拨一个假 Agent 并等它在 Relay 这边注册上。
func lcOnline(t *testing.T, srv *httptest.Server, r *Relay, id string, onTask func(string)) *backlogAgent {
	t.Helper()
	a := dialBacklogAgent(t, srv, id, onTask)
	waitBacklog(t, "Agent "+id+" 没注册上", 3*time.Second, func() bool { return r.agents.Conn(id) != nil })
	return a
}

// lcNoStoreRelay 一个没开持久化的 Relay(对照用:开了持久化才有的规矩,在它身上应当不成立——任务不经过存储)。
func lcNoStoreRelay(t *testing.T) (*Relay, *httptest.Server) {
	t.Helper()
	r := NewRelay(Config{Dev: true})
	mux := http.NewServeMux()
	mux.HandleFunc("/agent", r.handleAgentWS)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return r, srv
}

// sendRaw 发一帧「类型 + 原样载荷」:send 按结构体序列化,发不出结构不对的载荷。
func (a *backlogAgent) sendRaw(typ string, payload json.RawMessage) {
	a.t.Helper()
	env := proto.Envelope{
		Version: proto.Version, Type: typ, From: a.id, To: "relay", ID: "raw-" + typ,
		Payload: payload, TS: time.Now().UnixMilli(),
	}
	b, err := json.Marshal(env)
	if err != nil {
		a.t.Errorf("构造 %s 信封失败: %v", typ, err)
		return
	}
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.c.Write(wctx, websocket.MessageText, b); err != nil {
		a.t.Errorf("发送 %s 失败: %v", typ, err)
	}
}

// lcAudit 给 Relay 挂一份落盘的审计日志;返回读回全部条目的函数(审计是异步写的,要读到再断言)。
func lcAudit(t *testing.T, r *Relay) func() []auditRecord {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.log")
	a, err := OpenAuditLog(path)
	if err != nil {
		t.Fatalf("打开审计日志: %v", err)
	}
	r.WithAudit(a)
	t.Cleanup(func() { _ = a.Close() })
	return func() []auditRecord { return readAuditFile(path) }
}

// lcAuditCount 审计里某个事件的条数(给了 task_id 就只数这个任务的)。
func lcAuditCount(entries []auditRecord, event, taskID string) int {
	n := 0
	for _, e := range entries {
		if e.Event == event && (taskID == "" || e.TaskID == taskID) {
			n++
		}
	}
	return n
}

// lcMetric 读一个累计计数(Snapshot 的值按 any 存)。
func lcMetric(key string) int64 {
	v, _ := metrics.Snapshot()[key].(int64)
	return v
}

// lcPost 发一个 JSON 请求,回状态码与响应体(传输出错回 0 与错误文本;不在 goroutine 里 Fatal)。
func lcPost(srv *httptest.Server, path, body string) (int, string) {
	resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestTaskResultThatCannotBeDecodedIsIgnored 载荷解不成 TaskResult 的 task_result 帧:整帧丢弃,
// 状态 / 在途 / 结果都不动。
func TestTaskResultThatCannotBeDecodedIsIgnored(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-agent", func(string) {})
	task := submitBacklogTask(t, r, s, "lc-agent", "lc-bad-result")
	waitInFlight(t, r, "lc-agent", 1, "下发之后")

	a.sendRaw(proto.TypeTaskResult, json.RawMessage(`{"task_id": 123, "success": true}`)) // task_id 不是字符串
	time.Sleep(300 * time.Millisecond)

	if st, attempt := taskStatus(s, task.TaskID); st != StatusDispatched || attempt != 1 {
		t.Errorf("解不开的结果帧不该动任务:应为 dispatched / 1 次,实际 %s / %d 次", st, attempt)
	}
	if got := r.agents.InFlight("lc-agent"); got != 1 {
		t.Errorf("解不开的结果帧不该动在途:应为 1,实际 %d", got)
	}
	if res, _ := s.GetResult(task.TaskID); res != nil {
		t.Errorf("解不开的结果帧不该留下结果: %+v", res)
	}
}

// TestTaskResultForAnUnknownTaskIsRejectedAndAudited 回一条存储里没有的任务的结果:不落盘、记审计
// task_frame_rejected(与「别家任务的结果」同一条路:不知道的任务一律视为不属于本连接)。
func TestTaskResultForAnUnknownTaskIsRejectedAndAudited(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	readAudit := lcAudit(t, r)
	a := lcOnline(t, srv, r, "lc-unknown", func(string) {})

	a.result("lc-no-such-task")
	waitBacklog(t, "丢弃未知任务的结果帧没有记审计", 3*time.Second, func() bool {
		return lcAuditCount(readAudit(), "task_frame_rejected", "lc-no-such-task") == 1
	})
	if res, _ := s.GetResult("lc-no-such-task"); res != nil {
		t.Errorf("未知任务的结果不该落盘: %+v", res)
	}
	if st, _ := taskStatus(s, "lc-no-such-task"); st != "<不存在>" {
		t.Errorf("未知任务不该因为一条结果帧被建出来:状态 %s", st)
	}
}

// TestFailedResultMarksTheTaskFailedAndNotifiesOnce 失败的结果:状态 failed、结果连错误信息一起落盘、
// 审计 task_result 一次、失败告警排一次 webhook(带 task_id 与退出码)、在途减掉——都只做一次。
func TestFailedResultMarksTheTaskFailedAndNotifiesOnce(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	readAudit := lcAudit(t, r)
	rec := newB43Recorder(t)
	setWebhookURLs([]string{rec.baseURL + "/hook"})
	t.Cleanup(func() { setWebhookURLs(nil) })
	a := lcOnline(t, srv, r, "lc-failed", func(string) {})
	before := lcMetric("tasks_failed")
	submitBacklogTask(t, r, s, "lc-failed", "lc-fails")

	a.send(proto.TypeTaskResult, proto.TaskResult{TaskID: "lc-fails", Success: false, Error: "exit status 1", ExitCode: 1, Stderr: "boom\n"})
	waitBacklog(t, "失败的结果没有把任务变成 failed", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "lc-fails")
		return st == StatusFailed
	})
	waitInFlight(t, r, "lc-failed", 0, "失败的结果之后")
	res, _ := s.GetResult("lc-fails")
	if res == nil || res.Success || res.Error != "exit status 1" || res.ExitCode != 1 {
		t.Errorf("失败的结果应连错误信息一起落盘: %+v", res)
	}
	if got := lcMetric("tasks_failed") - before; got != 1 {
		t.Errorf("应记 1 次失败,实际 %d 次", got)
	}
	waitBacklog(t, "失败告警没有送到 webhook", 3*time.Second, func() bool { return len(rec.byPath("/hook")) == 1 })
	waitBacklog(t, "结果审计没有落盘", 3*time.Second, func() bool {
		return lcAuditCount(readAudit(), "task_result", "lc-fails") == 1
	})
	time.Sleep(300 * time.Millisecond) // 再等一会儿:不该有第二条
	hits := rec.byPath("/hook")
	if len(hits) != 1 {
		t.Fatalf("失败告警应只发一条,实际 %d 条", len(hits))
	}
	data, _ := hits[0]["data"].(map[string]any)
	if hits[0]["event"] != "task_failed" || data["task_id"] != "lc-fails" || data["exit_code"] != float64(1) {
		t.Errorf("失败告警的事件 / 任务 / 退出码不对: %+v", hits[0])
	}
	if n := lcAuditCount(readAudit(), "task_result", "lc-fails"); n != 1 {
		t.Errorf("结果审计应只记一条,实际 %d 条", n)
	}
}

// TestAResultThatArrivesAfterTheTaskWasReapedIsStillRecorded 任务被回退 pending(reaper 超时回收)之后,Agent 把它
// 其实已经跑完的结果补回来了:现状是照常记成终态(completed)、结果落盘,在途不动(回退的时候已经减过)——
// 别的任务的在途不被这条迟到的结果带走。「回退之后才到的结果」怎么定策略是后面的事,这里先把现状钉住。
func TestAResultThatArrivesAfterTheTaskWasReapedIsStillRecorded(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-late", func(string) {})
	submitBacklogTask(t, r, s, "lc-late", "lc-still-running") // 另一条,一直在途
	reaped := submitBacklogTask(t, r, s, "lc-late", "lc-reaped")
	waitInFlight(t, r, "lc-late", 2, "两条都下发之后")

	// reaper 回收时的那两步:回退 pending、在途减掉(补投交给 reaper 的重投,这里不触发)
	if moved, err := s.ReapIfStale(reaped.TaskID, StatusDispatched, reapFarFuture); err != nil || !moved {
		t.Fatalf("回退 %s: moved=%v err=%v", reaped.TaskID, moved, err)
	}
	r.agents.DecInFlight("lc-late")
	waitInFlight(t, r, "lc-late", 1, "回退之后")

	a.result(reaped.TaskID) // 迟到的结果
	waitBacklog(t, "迟到的结果没有落成终态", 3*time.Second, func() bool {
		st, _ := taskStatus(s, reaped.TaskID)
		return st == StatusCompleted
	})
	if res, _ := s.GetResult(reaped.TaskID); res == nil || !res.Success {
		t.Errorf("迟到的结果应照常落盘: %+v", res)
	}
	time.Sleep(200 * time.Millisecond)
	if got := r.agents.InFlight("lc-late"); got != 1 {
		t.Errorf("迟到的结果不该带走别的任务在途:应为 1,实际 %d", got)
	}
	if st, _ := taskStatus(s, "lc-still-running"); st != StatusDispatched {
		t.Errorf("另一条任务不该受影响:实际 %s", st)
	}
}

// TestDuplicateNackRollsTheDeliveryBackOnce 同一条任务连收两帧拒收:只退一次——状态 pending、次数退回 0、
// 在途退回 0,也不按第二次「池满」处理(退避不翻倍)。被拒之后的补投靠探测,这里换成不真正起定时器的探测。
func TestDuplicateNackRollsTheDeliveryBackOnce(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-nack", func(string) {})
	useFakeProbes(r)
	submitBacklogTask(t, r, s, "lc-nack", "lc-nack-twice")
	waitInFlight(t, r, "lc-nack", 1, "下发之后")

	a.nackFull("lc-nack-twice")
	waitBacklog(t, "第一帧拒收之后没有回到 pending", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "lc-nack-twice")
		return st == StatusPending
	})
	waitInFlight(t, r, "lc-nack", 0, "第一帧拒收之后")
	time.Sleep(200 * time.Millisecond) // 「池满」的退避是在减在途之后记的,等这一帧的处理走完
	if got := lcBackoff(r, "lc-nack"); got != backlogFirstRetry {
		t.Fatalf("前置:第一帧拒收之后退避应是 %v,实际 %v", backlogFirstRetry, got)
	}

	a.nackFull("lc-nack-twice") // 迟到的第二帧
	time.Sleep(300 * time.Millisecond)

	if st, attempt := taskStatus(s, "lc-nack-twice"); st != StatusPending || attempt != 0 {
		t.Errorf("重复的拒收只退一次:应为 pending / 0 次,实际 %s / %d 次", st, attempt)
	}
	if got := r.agents.InFlight("lc-nack"); got != 0 {
		t.Errorf("重复的拒收不该再动在途:应为 0,实际 %d", got)
	}
	if n := a.received("lc-nack-twice"); n != 1 {
		t.Errorf("被拒的任务不该因为重复的拒收被再投:收到 %d 次", n)
	}
	if got := lcBackoff(r, "lc-nack"); got != backlogFirstRetry {
		t.Errorf("重复的拒收不该再按一次池满处理(退避翻倍):应仍是 %v,实际 %v", backlogFirstRetry, got)
	}
}

// lcWaitReceived 等假 Agent 至少收到 n 次:它的读循环是另一个 goroutine,Relay 这头写完帧那边不会立刻记下——
// 断言「收到几次」之前要先等,否则偶尔读到旧值(2026-12-30:回收后重投那条在门禁里就这么红过一次)。
func lcWaitReceived(t *testing.T, a *backlogAgent, taskID string, n int, what string) {
	t.Helper()
	waitBacklog(t, what+" Agent 还没有收到 "+strconv.Itoa(n)+" 次", 3*time.Second, func() bool { return a.received(taskID) >= n })
}

// lcBackoff 某 Agent 下一次探测要等多久(被拒状态下的退避;表有自己的锁)。
func lcBackoff(r *Relay, agentID string) time.Duration {
	r.backlog.mu.Lock()
	defer r.backlog.mu.Unlock()
	if a, ok := r.backlog.agents[agentID]; ok {
		return a.backoff
	}
	return 0
}

// TestNackForATaskThatAlreadyFinishedChangesNothing 任务已经完成之后才到的拒收帧:什么都不改
// (终态拒绝回退),结果原样留着。
func TestNackForATaskThatAlreadyFinishedChangesNothing(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-late-nack", func(string) {})
	submitBacklogTask(t, r, s, "lc-late-nack", "lc-nack-after-done")
	a.result("lc-nack-after-done")
	waitBacklog(t, "结果之后没有完成", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "lc-nack-after-done")
		return st == StatusCompleted
	})
	waitInFlight(t, r, "lc-late-nack", 0, "结果之后")

	a.nackFull("lc-nack-after-done")
	time.Sleep(300 * time.Millisecond)

	if st, attempt := taskStatus(s, "lc-nack-after-done"); st != StatusCompleted || attempt != 1 {
		t.Errorf("完成后的拒收帧不该改任务:应为 completed / 1 次,实际 %s / %d 次", st, attempt)
	}
	if res, _ := s.GetResult("lc-nack-after-done"); res == nil || !res.Success {
		t.Errorf("完成后的拒收帧不该动结果: %+v", res)
	}
	if got := r.agents.InFlight("lc-late-nack"); got != 0 {
		t.Errorf("完成后的拒收帧不该动在途:应为 0,实际 %d", got)
	}
}

// TestAckForATaskThatAlreadyFinishedIsIgnored 任务已经完成之后才到的 ACK:状态不动,也不记成一次 ACK。
func TestAckForATaskThatAlreadyFinishedIsIgnored(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-late-ack", func(string) {})
	submitBacklogTask(t, r, s, "lc-late-ack", "lc-ack-after-done")
	a.result("lc-ack-after-done")
	waitBacklog(t, "结果之后没有完成", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "lc-ack-after-done")
		return st == StatusCompleted
	})

	before := lcMetric("tasks_acked")
	// 前置:活着的任务认领一次,计数要真的动。读快照里不存在的键只会得到 0,「前后差 0」那样的断言恒真——
	// tasks_acked 在 2026-12-31(PR 5)之前就不在快照里,这条用例的最后一句一直是空过的。
	submitBacklogTask(t, r, s, "lc-late-ack", "lc-ack-live")
	a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: "lc-ack-live"})
	waitBacklog(t, "活着的任务认领之后 tasks_acked 没有涨(这个计数器是不是没进快照?)", 3*time.Second, func() bool {
		return lcMetric("tasks_acked")-before == 1
	})

	a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: "lc-ack-after-done"})
	time.Sleep(300 * time.Millisecond)

	if st, _ := taskStatus(s, "lc-ack-after-done"); st != StatusCompleted {
		t.Errorf("完成后的 ACK 不该把任务改回 acknowledged:实际 %s", st)
	}
	if got := lcMetric("tasks_acked") - before; got != 1 {
		t.Errorf("被终态挡下的 ACK 不该计数:连活任务那一次应是 1 次,实际 %d 次", got)
	}
}

// TestTaskAPayloadThatCannotBeMarshalledIsNotDispatched 载荷不是合法 JSON 的任务:信封构造不出来——
// 不发帧、不占坑、不计在途、存储里也不留记录。存储本身存不进这样的任务(SaveTask / CreateTask 都要先序列化),
// 所以开着持久化时这样的任务根本建不出记录:信封先于一切构造,这一步就停了,轮不到下面「不在存储里」的拒绝。
func TestTaskAPayloadThatCannotBeMarshalledIsNotDispatched(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-badpayload", func(string) {})
	task := proto.TaskRequest{TaskID: "lc-bad-json", Type: proto.TaskPowerShell, AgentID: "lc-badpayload", Timeout: 30, Payload: json.RawMessage(`{"command": `)}

	if _, err := r.dispatcher().Deliver(r.agents.Conn("lc-badpayload"), task); err == nil {
		t.Fatalf("载荷不是合法 JSON 的任务不该投出去")
	}
	time.Sleep(200 * time.Millisecond)

	if st, _ := taskStatus(s, task.TaskID); st != "<不存在>" {
		t.Errorf("信封构造失败不该在存储里留下记录:状态 %s", st)
	}
	if got := r.agents.InFlight("lc-badpayload"); got != 0 {
		t.Errorf("信封构造失败不该计在途:实际 %d", got)
	}
	if n := a.received(task.TaskID); n != 0 {
		t.Errorf("Agent 不该收到这一帧:收到 %d 次", n)
	}
}

// TestDeliveryOfATaskThatWasNeverStoredIsRefused 开了持久化,存储里没有记录的任务不投(2026-12-31 Relay 架构优化 PR 6):
// 租户中央闸与回流帧的归属校验都看记录里的归属。修前照发,帧写出去之后补一条不带租户、不带提交者的记录。
// 现在回一个错——Agent 收不到、在途不计、投递指标不动、存储里也不留东西;没开持久化时照旧照发(它本来就不经过存储)。
func TestDeliveryOfATaskThatWasNeverStoredIsRefused(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-unstored", func(string) {})
	before := lcMetric("tasks_dispatched")
	task := proto.TaskRequest{TaskID: "lc-unstored", Type: proto.TaskPowerShell, AgentID: "lc-unstored", Timeout: 30}
	if st, _ := taskStatus(s, task.TaskID); st != "<不存在>" {
		t.Fatalf("前置:存储里不该有这条任务,实际 %s", st)
	}

	done, err := r.dispatcher().Deliver(r.agents.Conn("lc-unstored"), task)
	if err == nil || done {
		t.Fatalf("开了持久化,存储里没有记录的任务不该投出去:投出=%v err=%v", done, err)
	}
	if !strings.Contains(err.Error(), "不在存储里") {
		t.Errorf("错误应说明任务不在存储里,实际 %v", err)
	}
	time.Sleep(200 * time.Millisecond)

	if n := a.received(task.TaskID); n != 0 {
		t.Errorf("Agent 不该收到这一帧:收到 %d 次", n)
	}
	if got := r.agents.InFlight("lc-unstored"); got != 0 {
		t.Errorf("没投出去不该计在途:实际 %d", got)
	}
	if st, _ := taskStatus(s, task.TaskID); st != "<不存在>" {
		t.Errorf("没投出去不该补记录:存储里出现 %s", st)
	}
	if got := lcMetric("tasks_dispatched") - before; got != 0 {
		t.Errorf("没投出去不该计投递指标:实际 +%d", got)
	}

	// 对照:没开持久化的 Relay 不经过存储,同样的调用照发
	nr, nsrv := lcNoStoreRelay(t)
	na := lcOnline(t, nsrv, nr, "lc-unstored-nostore", func(string) {})
	task.AgentID = "lc-unstored-nostore"
	if done, err := nr.dispatcher().Deliver(nr.agents.Conn("lc-unstored-nostore"), task); err != nil || !done {
		t.Fatalf("没开持久化,不经存储的投递应照常投出:投出=%v err=%v", done, err)
	}
	lcWaitReceived(t, na, task.TaskID, 1, "没开持久化的投递之后")
	if got := nr.agents.InFlight("lc-unstored-nostore"); got != 0 {
		t.Errorf("没开持久化不计在途:实际 %d", got)
	}
}

// TestPendingTasksAreNotPumpedForAnAgentThatIsOffline 给离线 Agent 补投:什么都不做(等它重连时再补),
// 任务原样留在 pending。
func TestPendingTasksAreNotPumpedForAnAgentThatIsOffline(t *testing.T) {
	r, _, s := newBacklogRelay(t)
	savePendingTask(t, s, "lc-offline", "lc-pending-offline", 0)

	r.dispatcher().OnConnect("lc-offline")

	if st, attempt := taskStatus(s, "lc-pending-offline"); st != StatusPending || attempt != 0 {
		t.Errorf("离线时不该补投:应为 pending / 0 次,实际 %s / %d 次", st, attempt)
	}
}

// TestStaleAcknowledgedTaskIsReapedAndRedispatched acknowledged 超过阈值(默认 timeout×3,至少 300 秒;这里把
// 更新时间拨到十分钟前):回退 pending、在途减掉、记一次 reaped,Agent 还在线就立刻重投(次数 +1、在途 +1);
// 重投之后的结果照常落地。
func TestStaleAcknowledgedTaskIsReapedAndRedispatched(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-stale", func(string) {})
	submitBacklogTask(t, r, s, "lc-stale", "lc-ack-stale")
	a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: "lc-ack-stale"})
	waitBacklog(t, "ACK 之后没变成 acknowledged", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "lc-ack-stale")
		return st == StatusAcknowledged
	})
	waitInFlight(t, r, "lc-stale", 1, "ACK 之后")

	cur, err := s.GetTask("lc-ack-stale")
	if err != nil || cur == nil {
		t.Fatalf("读任务: %v", err)
	}
	cur.UpdatedAt = time.Now().Add(-10 * time.Minute).UnixMilli() // Agent 崩溃之后一直没有下文
	if err := s.SaveTask(*cur); err != nil {
		t.Fatalf("拨回更新时间: %v", err)
	}

	before := lcMetric("tasks_reaped")
	r.reapStaleTasks()

	if st, attempt := taskStatus(s, "lc-ack-stale"); st != StatusDispatched || attempt != 2 {
		t.Errorf("超时的 acknowledged 应回退并重投:应为 dispatched / 2 次,实际 %s / %d 次", st, attempt)
	}
	waitInFlight(t, r, "lc-stale", 1, "回收并重投之后")
	lcWaitReceived(t, a, "lc-ack-stale", 2, "重投之后")
	if n := a.received("lc-ack-stale"); n != 2 {
		t.Errorf("重投之后 Agent 应收到 2 次(首次 + 重投),实际 %d 次", n)
	}
	if got := lcMetric("tasks_reaped") - before; got != 1 {
		t.Errorf("应记 1 次 reaped,实际 %d 次", got)
	}

	a.result("lc-ack-stale")
	waitBacklog(t, "重投之后的结果没有落地", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "lc-ack-stale")
		return st == StatusCompleted
	})
}

// TestPostTaskRejectsMalformedBodiesWithoutCreatingATask POST /api/tasks 的入参校验:缺 task_id / agent_id / type、
// 类型不在已知集合里——都是 400,存储里不留记录,Agent 收不到;对照:合格的请求 202 且 Agent 收到 1 次。
func TestPostTaskRejectsMalformedBodiesWithoutCreatingATask(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-post", func(string) {})

	bad := map[string]string{
		`{"agent_id":"lc-post","type":"powershell","payload":{}}`:                     "缺 task_id",
		`{"task_id":"lc-x1","type":"powershell","payload":{}}`:                        "缺 agent_id",
		`{"task_id":"lc-x1","agent_id":"lc-post","payload":{}}`:                       "缺 type",
		`{"task_id":"lc-x1","agent_id":"lc-post","type":"no-such-type","payload":{}}`: "未知类型",
	}
	for body, what := range bad {
		code, resp := lcPost(srv, "/api/tasks", body)
		if code != http.StatusBadRequest {
			t.Errorf("%s 应回 400,实际 %d:%s", what, code, resp)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if st, _ := taskStatus(s, "lc-x1"); st != "<不存在>" {
		t.Errorf("被拒的请求不该在存储里留下记录:状态 %s", st)
	}
	if n := a.received("lc-x1"); n != 0 {
		t.Errorf("被拒的请求不该投给 Agent:收到 %d 次", n)
	}

	code, resp := lcPost(srv, "/api/tasks", `{"task_id":"lc-ok","agent_id":"lc-post","type":"powershell","payload":{}}`)
	if code != http.StatusAccepted {
		t.Fatalf("对照:合格的请求应回 202,实际 %d:%s", code, resp)
	}
	waitBacklog(t, "对照:合格的任务没有投给 Agent", 3*time.Second, func() bool { return a.received("lc-ok") == 1 })
}

// TestPostTaskBlockedByTheCommandPolicyIsAuditedAndNeverDispatched 被命令安全策略拦下的提交:403、
// 记审计 task_blocked(带 task_id)、存储里不留记录、Agent 收不到。
func TestPostTaskBlockedByTheCommandPolicyIsAuditedAndNeverDispatched(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	readAudit := lcAudit(t, r)
	a := lcOnline(t, srv, r, "lc-policy", func(string) {})

	code, resp := lcPost(srv, "/api/tasks", `{"task_id":"lc-blocked","agent_id":"lc-policy","type":"powershell","payload":{"command":"Format-Volume -DriveLetter D"}}`)
	if code != http.StatusForbidden {
		t.Fatalf("被策略拦下的提交应回 403,实际 %d:%s", code, resp)
	}
	waitBacklog(t, "策略拦截没有记审计", 3*time.Second, func() bool {
		return lcAuditCount(readAudit(), "task_blocked", "lc-blocked") == 1
	})
	time.Sleep(200 * time.Millisecond)
	if st, _ := taskStatus(s, "lc-blocked"); st != "<不存在>" {
		t.Errorf("被拦下的任务不该落盘:状态 %s", st)
	}
	if n := a.received("lc-blocked"); n != 0 {
		t.Errorf("被拦下的任务不该投给 Agent:收到 %d 次", n)
	}
}

// TestPostTaskSameIDFromAHundredConcurrentSubmitsCreatesOneTask 同一个 task_id 一百路并发提交(不设栅栏,
// 谁先到都一样):恰好一路 202,其余全部 409;存储里一条记录、Agent 收到 1 次。
func TestPostTaskSameIDFromAHundredConcurrentSubmitsCreatesOneTask(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-same", func(string) {})

	const n = 100
	body := `{"task_id":"lc-same","agent_id":"lc-same","type":"powershell","payload":{}}`
	codes := make([]int, n)
	problems := make([]string, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			codes[i], problems[i] = lcPost(srv, "/api/tasks", body)
		}(i)
	}
	close(start)
	wg.Wait()

	accepted, conflict := 0, 0
	for i, c := range codes {
		switch c {
		case http.StatusAccepted:
			accepted++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("第 %d 路既不是 202 也不是 409:%d %s", i, c, problems[i])
		}
	}
	if accepted != 1 || conflict != n-1 {
		t.Errorf("应恰好一路 202、其余 %d 路 409,实际 202 × %d、409 × %d", n-1, accepted, conflict)
	}
	if st, attempt := taskStatus(s, "lc-same"); st != StatusDispatched || attempt != 1 {
		t.Errorf("存储里应只有这一条、投过 1 次:实际 %s / %d 次", st, attempt)
	}
	lcWaitReceived(t, a, "lc-same", 1, "并发提交之后")
	if got := a.received("lc-same"); got != 1 {
		t.Errorf("Agent 应只收到 1 次,实际 %d 次", got)
	}
}

// TestCancelRejectsAnAgentIDThatDoesNotMatchTheTask 取消请求里带的 agent_id 与任务记录不符:400,任务不动。
// (归属以存储里的记录为准——校验的是自带的 agent_id、改状态的却是自带的 task_id 的话,就能动别家的任务。)
func TestCancelRejectsAnAgentIDThatDoesNotMatchTheTask(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	lcOnline(t, srv, r, "lc-cancel", func(string) {})
	submitBacklogTask(t, r, s, "lc-cancel", "lc-cancel-mismatch")

	code, resp := lcPost(srv, "/api/tasks/cancel", `{"task_id":"lc-cancel-mismatch","agent_id":"someone-else"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("agent_id 与记录不符应回 400,实际 %d:%s", code, resp)
	}
	if !strings.Contains(resp, "不符") {
		t.Errorf("应说明是 agent_id 与记录不符:%s", resp)
	}
	if st, _ := taskStatus(s, "lc-cancel-mismatch"); st != StatusDispatched {
		t.Errorf("被拒的取消不该改任务:实际 %s", st)
	}
}

// TestCancelOfAnInFlightTaskOnAnOfflineAgentIsNotFound 排队中的任务离线也能取消;已经投出去的任务要经 Agent,
// Agent 不在线时回 404、任务原样留在 dispatched(之后由 reaper 按超时回退)。现状如实钉住。
func TestCancelOfAnInFlightTaskOnAnOfflineAgentIsNotFound(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "lc-away", func(string) {})
	submitBacklogTask(t, r, s, "lc-away", "lc-inflight-offline")
	a.c.CloseNow()
	waitBacklog(t, "Agent 断开之后 Relay 这边还留着它", 3*time.Second, func() bool { return r.agents.Conn("lc-away") == nil })

	code, resp := lcPost(srv, "/api/tasks/cancel", `{"task_id":"lc-inflight-offline"}`)
	if code != http.StatusNotFound {
		t.Fatalf("Agent 不在线时取消在途任务应回 404,实际 %d:%s", code, resp)
	}
	if st, _ := taskStatus(s, "lc-inflight-offline"); st != StatusDispatched {
		t.Errorf("没取消成的任务不该被改:实际 %s", st)
	}
}
