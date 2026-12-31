package main

// 结果提交与取消 / 完成的竞态(2026-12-30 Relay 架构优化 PR 3)。
// 修前「落结果」与「改状态」是两步,对外效果(指标 / 审计 / 批次进度 / webhook / 广播 / 在途)不看这两步成没成就做:
//   - 同一条任务的第二个结果覆盖第一个,失败的结果还会再告警一次;
//   - 存储写不进去(磁盘满 / 库被锁)时,任务没记成完成,控制台 / 批次 / webhook 却都收到了「完成」;
//   - 结果抢在取消前面时,取消接口照旧回「已取消」;取消自己没写进存储时也回「已取消」。
// 另:帧其实到了、Relay 这头报了写失败(投递被回退成 pending),Agent 的 ACK 随后才到——任务被改成
// acknowledged,在途却停在 0(回退时减掉的那一下没有补回来)。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// flakyResultStore 让「落结果 / 改成终态 / 取消」报错(模拟磁盘满、库被锁)。
// 成套拦:一步的(RecordResult / CancelTask)与分两步的(SaveResult / UpdateTaskStatus)都拦——
// 这份测试放在修前的代码上也是红的(那时走的是分两步的接口)。只拦这几样,别的照常。
type flakyResultStore struct {
	TaskStore
	failResult atomic.Bool
	failCancel atomic.Bool
}

func (d *flakyResultStore) SaveResult(taskID string, r proto.TaskResult) error {
	if d.failResult.Load() {
		return errors.New("disk full")
	}
	return d.TaskStore.SaveResult(taskID, r)
}

func (d *flakyResultStore) UpdateTaskStatus(taskID, newStatus string) error {
	if d.failResult.Load() && (newStatus == StatusCompleted || newStatus == StatusFailed) {
		return errors.New("disk full")
	}
	if d.failCancel.Load() && newStatus == StatusCancelled {
		return errors.New("disk full")
	}
	return d.TaskStore.UpdateTaskStatus(taskID, newStatus)
}

func (d *flakyResultStore) RecordResult(taskID string, r proto.TaskResult, status string) (taskstore.ResultCommit, error) {
	if d.failResult.Load() {
		return taskstore.ResultCommit{}, errors.New("disk full")
	}
	return d.TaskStore.RecordResult(taskID, r, status)
}

func (d *flakyResultStore) CancelTask(taskID string) (string, bool, error) {
	if d.failCancel.Load() {
		return "", false, errors.New("disk full")
	}
	return d.TaskStore.CancelTask(taskID)
}

// rcSubscribe 订阅控制台事件。
func rcSubscribe(t *testing.T, r *Relay) (<-chan Event, func()) {
	t.Helper()
	subID, events := r.console.Subscribe(64)
	return events, func() { r.console.Unsubscribe(subID) }
}

// rcDrain 把此刻已经到了的事件都取出来(不等)。
func rcDrain(events <-chan Event) []Event {
	var got []Event
	for {
		select {
		case ev := <-events:
			got = append(got, ev)
		default:
			return got
		}
	}
}

// rcHasEvent 控制台事件里有没有这一帧(类型 + 结果里的任务号)。
func rcHasEvent(events []Event, kind, taskID string) bool {
	return rcCountEvent(events, kind, taskID) > 0
}

// rcCountEvent 控制台事件里这一帧(类型 + 结果里的任务号)有几条。
func rcCountEvent(events []Event, kind, taskID string) int {
	n := 0
	for _, ev := range events {
		if ev.Kind != kind {
			continue
		}
		var res proto.TaskResult
		if err := json.Unmarshal(ev.Payload, &res); err == nil && res.TaskID == taskID {
			n++
		}
	}
	return n
}

// rcSendResult 以 Agent 的身份回一条结果。
func rcSendResult(a *backlogAgent, taskID string, success bool, stdout, errMsg string) {
	if success {
		a.send(proto.TypeTaskResult, proto.TaskResult{TaskID: taskID, Success: true, Stdout: stdout, ExitCode: 0})
		return
	}
	a.send(proto.TypeTaskResult, proto.TaskResult{TaskID: taskID, Success: false, Error: errMsg, ExitCode: 1})
}

// TestASecondFailedResultDoesNotNotifyAgain 同一条任务的第二个失败结果(Agent 重发 / 被回收后重投、两次都回了结果):
// 任务已是终态,不该再告警一次;第一个结果不被覆盖。
func TestASecondFailedResultDoesNotNotifyAgain(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	readAudit := lcAudit(t, r)
	rec := newB43Recorder(t)
	setWebhookURLs([]string{rec.baseURL + "/hook"})
	t.Cleanup(func() { setWebhookURLs(nil) })
	a := lcOnline(t, srv, r, "rc-fail2", func(string) {})
	submitBacklogTask(t, r, s, "rc-fail2", "rc-failed-twice")

	rcSendResult(a, "rc-failed-twice", false, "", "exit status 1")
	waitBacklog(t, "第一个失败结果没有落盘", 3*time.Second, func() bool { st, _ := taskStatus(s, "rc-failed-twice"); return st == StatusFailed })
	waitBacklog(t, "失败告警没有送到 webhook", 3*time.Second, func() bool { return len(rec.byPath("/hook")) >= 1 })

	rcSendResult(a, "rc-failed-twice", false, "", "exit status 1 (again)")
	time.Sleep(500 * time.Millisecond)

	if hits := rec.byPath("/hook"); len(hits) != 1 {
		t.Errorf("同一条任务的第二个失败结果不该再告警:应 1 条,实际 %d 条", len(hits))
	}
	if res, _ := s.GetResult("rc-failed-twice"); res == nil || res.Error != "exit status 1" {
		t.Errorf("第一个结果不该被第二个覆盖:实际 %+v", res)
	}
	said := false
	for _, e := range readAudit() {
		if e.Event == "task_result" && e.TaskID == "rc-failed-twice" && strings.Contains(e.Detail, "没有覆盖已存的") {
			said = true
		}
	}
	if !said {
		t.Errorf("第二个结果的审计该写明它没有覆盖已存的:%+v", readAudit())
	}
}

// TestASecondResultDoesNotOverwriteTheFirst 同一条任务的第二个成功结果:状态、指标、存下来的输出都不变。
func TestASecondResultDoesNotOverwriteTheFirst(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "rc-twice", func(string) {})
	events, unsub := rcSubscribe(t, r)
	defer unsub()
	before := lcMetric("tasks_completed")
	submitBacklogTask(t, r, s, "rc-twice", "rc-done-twice")

	rcSendResult(a, "rc-done-twice", true, "FIRST", "")
	waitBacklog(t, "第一个结果没有落盘", 3*time.Second, func() bool { st, _ := taskStatus(s, "rc-done-twice"); return st == StatusCompleted })
	rcSendResult(a, "rc-done-twice", true, "SECOND", "")
	time.Sleep(500 * time.Millisecond)

	if res, _ := s.GetResult("rc-done-twice"); res == nil || res.Stdout != "FIRST" {
		t.Errorf("第二个结果不该覆盖第一个:存下来的输出应为 FIRST,实际 %+v", res)
	}
	if got := lcMetric("tasks_completed") - before; got != 1 {
		t.Errorf("第二个结果不该再记一次完成:应 +1,实际 +%d", got)
	}
	if n := rcCountEvent(rcDrain(events), proto.TypeTaskResult, "rc-done-twice"); n != 1 {
		t.Errorf("没存下来的第二个结果不该再给控制台播一次:应只有 1 条 task_result,实际 %d 条", n)
	}
}

// TestAResultThatCannotBeStoredIsNotReportedAsCompleted 结果写不进存储(磁盘满 / 库被锁):任务没有记成完成,
// 就不能对控制台说「完成了」——不广播、不记指标、不动在途;审计里留一笔写不进去的痕迹。任务留在原状态,
// 之后由 reaper 按超时回收重投(at-least-once)。
func TestAResultThatCannotBeStoredIsNotReportedAsCompleted(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	d := &flakyResultStore{TaskStore: s}
	r.store = d // 在 Agent 连入之前换上(处理 Agent 帧的 goroutine 读 r.store);收尾关的是原始的 store
	readAudit := lcAudit(t, r)
	events, unsub := rcSubscribe(t, r)
	defer unsub()
	a := lcOnline(t, srv, r, "rc-lost", func(string) {})
	submitBacklogTask(t, r, s, "rc-lost", "rc-unstored-result")
	waitInFlight(t, r, "rc-lost", 1, "下发之后")
	d.failResult.Store(true)
	before := lcMetric("tasks_completed")

	a.result("rc-unstored-result")
	waitBacklog(t, "结果到了却没有任何审计留痕", 3*time.Second, func() bool {
		return lcAuditCount(readAudit(), "task_result", "rc-unstored-result") >= 1
	})
	time.Sleep(300 * time.Millisecond)

	if got := lcMetric("tasks_completed") - before; got != 0 {
		t.Errorf("结果没写进存储,不该记完成:记了 %d 次", got)
	}
	if rcHasEvent(rcDrain(events), proto.TypeTaskResult, "rc-unstored-result") {
		t.Errorf("结果没写进存储,不该当成完成广播给控制台")
	}
	if st, _ := taskStatus(s, "rc-unstored-result"); st != StatusDispatched {
		t.Errorf("结果没写进存储,任务应留在原状态:实际 %s", st)
	}
	if got := r.agents.InFlight("rc-lost"); got != 1 {
		t.Errorf("任务没有离场,在途应仍为 1:实际 %d", got)
	}
	var noted bool
	for _, e := range readAudit() {
		if e.Event == "task_result" && e.TaskID == "rc-unstored-result" && strings.Contains(e.Detail, "没写进存储") {
			noted = true
		}
	}
	if !noted {
		t.Errorf("审计里应写明这条结果没写进存储(不是「结果到了」):%+v", readAudit())
	}
}

// TestCancellingATaskThatAlreadyFinishedReportsItsRealStatus 结果抢在取消前面:任务已是 completed,取消的响应
// 不该还说「已取消」。
func TestCancellingATaskThatAlreadyFinishedReportsItsRealStatus(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "rc-race", func(string) {})
	submitBacklogTask(t, r, s, "rc-race", "rc-finished-first")
	a.result("rc-finished-first")
	waitBacklog(t, "任务没有完成", 3*time.Second, func() bool { st, _ := taskStatus(s, "rc-finished-first"); return st == StatusCompleted })
	waitInFlight(t, r, "rc-race", 0, "完成之后")

	code, body := lcPost(srv, "/api/tasks/cancel", `{"task_id":"rc-finished-first"}`)
	if code != http.StatusAccepted {
		t.Fatalf("取消请求应被受理:状态码 %d(%s)", code, body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("响应不是 JSON:%s", body)
	}
	if got["status"] != StatusCompleted {
		t.Errorf("任务早已完成,取消的响应该说实情:应为 completed,实际 %v", got["status"])
	}
}

// TestACancelThatCannotBeStoredIsNotReportedAsCancelled 取消帧转给了 Agent,但任务状态没写进存储:不该回「已取消」。
func TestACancelThatCannotBeStoredIsNotReportedAsCancelled(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	d := &flakyResultStore{TaskStore: s}
	r.store = d
	lcOnline(t, srv, r, "rc-cancel-lost", func(string) {})
	submitBacklogTask(t, r, s, "rc-cancel-lost", "rc-cancel-unstored")
	d.failCancel.Store(true)
	before := lcMetric("tasks_cancelled")

	code, body := lcPost(srv, "/api/tasks/cancel", `{"task_id":"rc-cancel-unstored"}`)
	if code == http.StatusAccepted {
		t.Errorf("取消没写进存储,不该回 202「已取消」:状态码 %d(%s)", code, body)
	}
	if got := lcMetric("tasks_cancelled") - before; got != 0 {
		t.Errorf("取消没写成,不该记「已取消」:记了 %d 次", got)
	}
	if st, _ := taskStatus(s, "rc-cancel-unstored"); st != StatusDispatched {
		t.Errorf("存储没改成,任务应留在原状态:实际 %s", st)
	}
}

// TestAnAckThatArrivesAfterTheDeliveryWasRolledBackCountsTheTaskAsInFlight 帧其实到了、Relay 这头报了写失败
// (投递被回退成 pending、在途减回去),Agent 的 ACK 随后才到:任务被改成 acknowledged——它在跑,在途要补回来。
func TestAnAckThatArrivesAfterTheDeliveryWasRolledBackCountsTheTaskAsInFlight(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "rc-late-ack", func(id string) {
		time.Sleep(200 * time.Millisecond) // 认领比「写失败」的回报晚到一步
		a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: id})
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("rc-late-ack") != nil })
	task := proto.TaskRequest{TaskID: "rc-acked-late", Type: proto.TaskPowerShell, AgentID: "rc-late-ack", Timeout: 30}
	now := time.Now().UnixMilli()
	if err := s.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("建任务: %v", err)
	}
	dispatchWrite = func(conn *wsConn, ctx context.Context, env proto.Envelope) error {
		if err := conn.writeJSON(ctx, env); err != nil {
			return err
		}
		return errors.New("写超时:连接在收尾时断了") // 帧其实到了
	}
	t.Cleanup(func() { dispatchWrite = nil })

	if _, err := r.dispatcher().Deliver(r.agents.Conn("rc-late-ack"), task); !errors.Is(err, errTaskNotWritten) {
		t.Fatalf("写失败应当作投递失败回报,实际 %v", err)
	}
	if st, _ := taskStatus(s, task.TaskID); st != StatusPending {
		t.Fatalf("写失败的投递应先回退:实际 %s", st)
	}
	if got := r.agents.InFlight("rc-late-ack"); got != 0 {
		t.Fatalf("回退之后在途应先回到 0:实际 %d", got)
	}

	waitBacklog(t, "迟到的 ACK 没有把任务变成 acknowledged", 3*time.Second, func() bool { st, _ := taskStatus(s, task.TaskID); return st == StatusAcknowledged })
	waitInFlight(t, r, "rc-late-ack", 1, "迟到的 ACK 之后")
}

// cancelRacingResultStore 包一层存储:取消改状态之前,先让这条任务的结果落下去——
// 「取消帧已经转给 Agent、状态还没改的这中间任务出了结果」这个窗口靠等是排不出来的。
type cancelRacingResultStore struct {
	TaskStore
	relay  *Relay
	agent  string
	taskID string
	armed  atomic.Bool
}

func (s *cancelRacingResultStore) CancelTask(taskID string) (string, bool, error) {
	if taskID == s.taskID && s.armed.CompareAndSwap(true, false) {
		env, err := proto.NewEnvelope(proto.TypeTaskResult, s.agent, "relay", proto.TaskResult{TaskID: taskID, Success: true, Stdout: "done", ExitCode: 0})
		if err != nil {
			return "", false, err
		}
		s.relay.results().OnResult(s.agent, &env) // 结果走它平时走的那条路
	}
	return s.TaskStore.CancelTask(taskID)
}

// TestAResultThatLandsBeforeTheCancelsStatusWriteIsReportedAsCompleted 取消帧已经转给 Agent、状态还没改的这中间
// 任务出了结果:响应与审计照实说「已是 completed」,不记「已取消」,在途只由结果那一头减一次。
func TestAResultThatLandsBeforeTheCancelsStatusWriteIsReportedAsCompleted(t *testing.T) {
	const agent, taskID = "rc-result-first", "rc-done-before-cancel"
	r, srv, s := newBacklogRelay(t)
	d := &cancelRacingResultStore{TaskStore: s, relay: r, agent: agent, taskID: taskID}
	r.store = d
	readAudit := lcAudit(t, r)
	lcOnline(t, srv, r, agent, func(string) {})
	submitBacklogTask(t, r, s, agent, taskID)
	waitInFlight(t, r, agent, 1, "下发之后")
	d.armed.Store(true)
	before := lcMetric("tasks_cancelled")

	code, body := lcPost(srv, "/api/tasks/cancel", `{"task_id":"`+taskID+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("取消请求应被受理:状态码 %d(%s)", code, body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("响应不是 JSON:%s", body)
	}
	if got["status"] != StatusCompleted {
		t.Errorf("结果抢在前面落了下去,取消的响应该说实情:应为 completed,实际 %v", got["status"])
	}
	if n := lcMetric("tasks_cancelled") - before; n != 0 {
		t.Errorf("任务是被结果结束的,不该记「已取消」:记了 %d 次", n)
	}
	if n := r.agents.InFlight(agent); n != 0 {
		t.Errorf("在途只该减一次(结果那一头减的):应为 0,实际 %d", n)
	}
	if st, _ := taskStatus(s, taskID); st != StatusCompleted {
		t.Errorf("任务应保持 completed:实际 %s", st)
	}
	said := false
	for _, e := range readAudit() {
		if e.Event == "task_cancelled" && e.TaskID == taskID && strings.Contains(e.Detail, "任务已是 completed") {
			said = true
		}
	}
	if !said {
		t.Errorf("取消的审计该写明任务已是 completed:%+v", readAudit())
	}
}
