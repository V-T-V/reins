package main

// 接线守卫(2026-12-30 Relay 架构优化 PR 2):变异体第二层试出来的没人管的改坏——代码没错,是没有用例盯着这几条
// 「调用方把什么交给了生命周期模块 / 回流帧进门时查了什么」。每条对着一个当时存活的变异体。

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// TestForeignAckAndNackAreDroppedAndAudited 别的 Agent 连接回的 ACK / NACK:不改动任务,并且留审计——哪种帧各留一笔。
// 此前的用例只断言「状态没变」与「审计里有 task_frame_rejected」,分不清丢的是结果帧还是 ACK / NACK。
func TestForeignAckAndNackAreDroppedAndAudited(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	read := lcAudit(t, r)
	lcOnline(t, srv, r, "fx-owner", func(string) {})
	intruder := lcOnline(t, srv, r, "fx-other", func(string) {})
	submitBacklogTask(t, r, s, "fx-owner", "fx-acked-by-other")
	waitInFlight(t, r, "fx-owner", 1, "下发之后")

	intruder.send(proto.TypeTaskAck, proto.TaskAck{TaskID: "fx-acked-by-other"})
	intruder.send(proto.TypeTaskNack, proto.TaskNack{TaskID: "fx-acked-by-other", Reason: "pool full"})
	waitBacklog(t, "外来的 ACK / NACK 没有都留下审计", 3*time.Second, func() bool {
		return lcAuditCount(read(), "task_frame_rejected", "fx-acked-by-other") >= 2
	})

	if st, attempt := taskStatus(s, "fx-acked-by-other"); st != StatusDispatched || attempt != 1 {
		t.Errorf("外来的 ACK / NACK 不该改动任务:应为 dispatched / 1 次,实际 %s / %d 次", st, attempt)
	}
	var kinds []string
	for _, e := range read() {
		if e.Event == "task_frame_rejected" && e.TaskID == "fx-acked-by-other" {
			kinds = append(kinds, e.Detail)
		}
	}
	sort.Strings(kinds)
	if got := strings.Join(kinds, ","); got != "task_ack,task_nack" {
		t.Errorf("外来的 ACK 与 NACK 应各留一笔审计:实际 %v", kinds)
	}
}

// TestAProgressFrameForAnOwnedTaskIsBroadcastAndUpdatesTheLoad 自己任务的进度帧(开着持久化):原样广播给控制台,
// monitor 采样顺带更新注册表里的负载。此前没有一条用例走过「合法进度帧 + 开着持久化」这条路(只有「外来进度帧被拒」)。
func TestAProgressFrameForAnOwnedTaskIsBroadcastAndUpdatesTheLoad(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "pg-owner", func(string) {})
	submitBacklogTask(t, r, s, "pg-owner", "pg-progress")
	waitInFlight(t, r, "pg-owner", 1, "下发之后")
	subID, events := r.console.Subscribe(16)
	defer r.console.Unsubscribe(subID)

	sample, err := json.Marshal(proto.MonitorSample{CPUUsage: 37.5, MemUsedPct: 52.25})
	if err != nil {
		t.Fatalf("构造采样: %v", err)
	}
	a.send(proto.TypeTaskProgress, proto.TaskProgress{TaskID: "pg-progress", Step: "monitor", Message: "load " + string(sample)})
	waitBacklog(t, "进度帧没有更新负载", 3*time.Second, func() bool {
		_, _, _, ok := r.agents.LoadOf("pg-owner")
		return ok
	})
	if cpu, mem, _, ok := r.agents.LoadOf("pg-owner"); !ok || cpu != 37.5 || mem != 52.25 {
		t.Errorf("monitor 采样应更新注册表里的负载:实际 ok=%v cpu=%v mem=%v", ok, cpu, mem)
	}

	deadline := time.Now().Add(3 * time.Second)
	for found := false; !found; {
		select {
		case ev := <-events:
			found = ev.Kind == proto.TypeTaskProgress && ev.AgentID == "pg-owner"
		default:
			if time.Now().After(deadline) {
				t.Fatalf("进度帧应原样广播给控制台,3 秒内没等到")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// TestAResultIsAuditedUnderTheTasksTenant 结果的审计记在任务的租户名下——租户在自己的审计视图里才看得到这条结果。
// 结果帧进门时读到的记录经生命周期模块带回租户(Transition.Tenant),这条用例钉着它没在路上丢。
func TestAResultIsAuditedUnderTheTasksTenant(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	owner := h2Dial(t, srv, isoGlobOp, "globex-audit-1", nil)
	isoWaitOnline(t, r, "globex-audit-1", true)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoGlobOp, isoTaskBody("lc-audit-1", "globex-audit-1")), http.StatusAccepted, "提交")

	owner.result("globex-audit-1", "lc-audit-1", "DONE")
	waitBacklog(t, "结果没有落盘", 3*time.Second, func() bool {
		return taskStatusOf(t, r, "lc-audit-1") == StatusCompleted
	})
	waitBacklog(t, "租户自己的审计视图里没有这条结果", 3*time.Second, func() bool {
		q := isoRequest(t, srv, "GET", "/api/audit/query", isoGlobOp, nil)
		return strings.Contains(q.raw, `"event":"task_result"`) && strings.Contains(q.raw, "lc-audit-1")
	})
}

// taskStatusOf 从存储读任务状态(多租户那套夹具把 store 挂在 Relay 上)。
func taskStatusOf(t *testing.T, r *Relay, taskID string) string {
	t.Helper()
	cur, err := r.store.GetTask(taskID)
	if err != nil || cur == nil {
		t.Fatalf("读 %s: %v", taskID, err)
	}
	return cur.Status
}

// TestASubmittedTaskRecordsWhoSubmittedIt 单发入口建出的任务记录带着租户与提交者(租户/角色)。
func TestASubmittedTaskRecordsWhoSubmittedIt(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	h2Dial(t, srv, isoGlobOp, "globex-submitted-1", nil)
	isoWaitOnline(t, r, "globex-submitted-1", true)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoGlobOp, isoTaskBody("lc-submitted-1", "globex-submitted-1")), http.StatusAccepted, "提交")

	cur, err := r.store.GetTask("lc-submitted-1")
	if err != nil || cur == nil {
		t.Fatalf("读 lc-submitted-1: %v", err)
	}
	if cur.Tenant != "globex" || cur.Submitted != "globex/operator" {
		t.Errorf("任务记录应带租户与提交者:实际租户 %q / 提交者 %q", cur.Tenant, cur.Submitted)
	}
}

// TestSyncBatchTasksBelongToTheSubmittingTenant 同步批量入口建出的任务记录带租户——租户在自己的任务列表里查得到,
// 投递也才受中央闸约束(异步批量那边 2026-12 修过同一件事;同步这一头此前没有用例钉)。
func TestSyncBatchTasksBelongToTheSubmittingTenant(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/batch", isoGlobOp, map[string]any{
		"tag": "env=prod", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}}), http.StatusAccepted, "同步批量下发")
	targets, _ := res.body["dispatched"].([]any)
	if len(targets) == 0 {
		t.Fatalf("同步批量应至少投出去一条: %s", res.raw)
	}

	tasks, err := r.store.ListTasksQuery(taskstore.TaskQuery{Tenant: "globex"})
	if err != nil {
		t.Fatalf("列 globex 的任务: %v", err)
	}
	if len(tasks) != len(targets) {
		t.Errorf("同步批量建出的任务应都记在提交者的租户名下:投出去 %d 条,租户名下 %d 条", len(targets), len(tasks))
	}
	for _, task := range tasks {
		if task.Submitted != "globex/operator" {
			t.Errorf("同步批量的任务应带提交者:实际 %q", task.Submitted)
		}
	}
}
