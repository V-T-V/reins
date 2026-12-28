package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 第五轮第四十批:定时任务(cron)与「排队中的任务」。真机上把 cron 从建规则到触发、禁用、离线、
// 删除、Relay 重启逐个走了一遍,量到几处(修前 = d33f64c):
//   - 排队中(Agent 离线、还没投递)的任务取消不了——取消一律先找 Agent 的连接,离线回 404;Agent 一上线照样执行;
//   - 规则删了,离线期间攒下的任务上线后照跑;给不存在的 Agent 建的规则每次到点攒一条,删规则也不清;
//   - `cron add -disabled` 建出来的规则没有启用入口(CLI 没有子命令、REST 一律 405、同 ID 再建 409);
//   - `next_run` 字段从来没算过;`@every 100ms` 建得出来,实际每秒一次;删一条不存在的规则回 200。
// 这里用的都是加固前后都有的 API(REST + 既有方法),可以原样放到修前的代码上跑——修前应当红。

// b40TaskStatus 读一条任务的状态("" = 不存在)。
func b40TaskStatus(t *testing.T, srv *httptest.Server, token, taskID string) string {
	t.Helper()
	res := isoRequest(t, srv, "GET", "/api/tasks/"+taskID, token, nil)
	if res.code != http.StatusOK {
		return ""
	}
	task, _ := res.body["task"].(map[string]any)
	s, _ := task["status"].(string)
	return s
}

// b40AuditEntries 轮询审计查询(审计是异步落盘的),返回指定事件里带这个 task_id 的记录(detail 为 "" 时只要事件对得上)。
func b40AuditEntries(t *testing.T, srv *httptest.Server, token, event, taskID string) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		res := isoRequest(t, srv, "GET", "/api/audit/query?event="+event+"&limit=200", token, nil)
		var found []map[string]any
		if entries, _ := res.body["entries"].([]any); entries != nil {
			for _, e := range entries {
				m, _ := e.(map[string]any)
				if m == nil || m["event"] != event {
					continue
				}
				if taskID == "" || m["task_id"] == taskID {
					found = append(found, m)
				}
			}
		}
		if len(found) > 0 || time.Now().After(deadline) {
			return found
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// b40OfflineBoundAgent 让一台归属分明的 Agent 上线再下线:绑定留下了(租户凭据才能对它建规则 / 下发),人不在(任务只会排队)。
func b40OfflineBoundAgent(t *testing.T, r *Relay, srv *httptest.Server, token, agentID string) {
	t.Helper()
	tp := h2Dial(t, srv, token, agentID, nil)
	isoWaitOnline(t, r, agentID, true)
	tp.close()
	isoWaitOnline(t, r, agentID, false)
}

// b40TasksWithPrefix 存储里 ID 带这个前缀的任务。
func b40TasksWithPrefix(t *testing.T, r *Relay, prefix string) []StoredTask {
	t.Helper()
	var out []StoredTask
	for _, st := range []string{StatusPending, StatusDispatched, StatusAcknowledged, StatusCompleted, StatusFailed, StatusCancelled} {
		ts, err := r.store.ListTasksByStatus(st)
		if err != nil {
			t.Fatalf("按状态 %s 查任务: %v", st, err)
		}
		for _, task := range ts {
			if strings.HasPrefix(task.Request.TaskID, prefix) {
				out = append(out, task)
			}
		}
	}
	return out
}

// b40WaitTapLog 等 Agent 的帧日志里出现这一条。
func b40WaitTapLog(tp *h2Tap, entry string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		log, _ := tp.snapshot()
		for _, e := range log {
			if e == entry {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// --- 排队中的任务 ---

// TestQueuedTaskIsCancelledWithoutTheAgent 排队中的任务由 Relay 直接作废,不用经过 Agent。
//
// 修前:取消一律先找 Agent 的连接,离线回 404「agent 不在线」,任务一直 pending,Agent 一上线照样执行
// (真机:离线下发 → 取消 404 → 上线后输出 queued-ran)。取消也不进审计(这里一并记上)。
func TestQueuedTaskIsCancelledWithoutTheAgent(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoAcmeOp, "acme-01")
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAcmeOp, isoTaskBody("b40-queued-1", "acme-01")), http.StatusAccepted, "离线下发")
	if st, _ := res.body["status"].(string); st != StatusPending {
		t.Fatalf("离线下发应排队(pending),实际 %v", res.body["status"])
	}
	res = isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", isoAcmeOp, map[string]any{"task_id": "b40-queued-1", "reason": "发错了"}), http.StatusAccepted, "取消排队中的任务")
	if st, _ := res.body["status"].(string); st != StatusCancelled {
		t.Errorf("取消的应答应是 cancelled,实际 %v", res.body)
	}
	if got := b40TaskStatus(t, srv, isoAcmeOp, "b40-queued-1"); got != StatusCancelled {
		t.Fatalf("取消之后状态应是 cancelled,实际 %q", got)
	}
	if entries := b40AuditEntries(t, srv, isoAcmeOp, "task_cancelled", "b40-queued-1"); len(entries) != 1 {
		t.Errorf("取消应记一条审计 task_cancelled,实际 %d 条", len(entries))
	} else if op, _ := entries[0]["operator"].(string); op != "acme/operator" {
		t.Errorf("审计应记下是谁取消的,实际 operator=%q", op)
	}
	// Agent 上线之后:这条任务不会投出去
	tp := h2Dial(t, srv, isoAcmeOp, "acme-01", nil)
	isoWaitOnline(t, r, "acme-01", true)
	time.Sleep(500 * time.Millisecond)
	if log, _ := tp.snapshot(); len(log) != 0 {
		t.Fatalf("撤回过的任务不该再投给 Agent,实际收到帧 %v", log)
	}
	if got := b40TaskStatus(t, srv, isoAcmeOp, "b40-queued-1"); got != StatusCancelled {
		t.Fatalf("Agent 上线后状态应仍是 cancelled,实际 %q", got)
	}
}

// TestQueuedTaskCancelIsScopedToTheTenant 别的租户撤不了我排队的任务(归属以存储里的记录为准)。
func TestQueuedTaskCancelIsScopedToTheTenant(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoGlobOp, "globex-01")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoGlobOp, isoTaskBody("b40-queued-g", "globex-01")), http.StatusAccepted, "globex 离线下发")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", isoAcmeOp, map[string]any{"task_id": "b40-queued-g"}), http.StatusNotFound, "acme 撤 globex 的任务")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", isoGlobView, map[string]any{"task_id": "b40-queued-g"}), http.StatusForbidden, "viewer 撤任务")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", isoHcorpAdm, map[string]any{"task_id": "b40-queued-g"}), http.StatusNotFound, "别的租户的 admin 撤任务")
	if got := b40TaskStatus(t, srv, isoGlobOp, "b40-queued-g"); got != StatusPending {
		t.Fatalf("被拒的撤回不该改状态,实际 %q", got)
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", isoGlobOp, map[string]any{"task_id": "b40-queued-g"}), http.StatusAccepted, "本租户撤回")
	if got := b40TaskStatus(t, srv, isoGlobOp, "b40-queued-g"); got != StatusCancelled {
		t.Fatalf("本租户撤回后应是 cancelled,实际 %q", got)
	}
}

// TestCancellingAnInFlightTaskIsStillForwardedToTheAgent 已经投出去的任务照旧把取消转发给 Agent(行为不变),同样记审计。
func TestCancellingAnInFlightTaskIsStillForwardedToTheAgent(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	tp := h2Dial(t, srv, isoAcmeOp, "acme-01", nil)
	isoWaitOnline(t, r, "acme-01", true)
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAcmeOp, isoTaskBody("b40-running-1", "acme-01")), http.StatusAccepted, "下发")
	if st, _ := res.body["status"].(string); st != StatusDispatched {
		t.Fatalf("在线下发应是 dispatched,实际 %v", res.body["status"])
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/cancel", isoAcmeOp, map[string]any{"task_id": "b40-running-1", "reason": "停"}), http.StatusAccepted, "取消在途任务")
	if !b40WaitTapLog(tp, proto.TypeTaskCancel, 3*time.Second) {
		t.Fatalf("在途任务的取消应转发给 Agent,Agent 收到的帧: %v", func() []string { l, _ := tp.snapshot(); return l }())
	}
	if got := b40TaskStatus(t, srv, isoAcmeOp, "b40-running-1"); got != StatusCancelled {
		t.Fatalf("取消之后状态应是 cancelled,实际 %q", got)
	}
	if entries := b40AuditEntries(t, srv, isoAcmeOp, "task_cancelled", "b40-running-1"); len(entries) != 1 {
		t.Errorf("取消在途任务也应记审计 task_cancelled,实际 %d 条", len(entries))
	}
}

// --- 删规则 ---

// TestDeletingACronRuleCancelsItsQueuedTasks 删规则 = 这个规则不再执行:离线期间攒下、还没投递的任务一并作废;
// 别的规则与手工提交的排队任务不受影响。
//
// 修前:删规则只动规则本身,攒下的任务原样留在 pending,Agent 一上线全部执行(真机:离线 7 秒攒 3 条,删规则,上线后 3 条全跑完)。
func TestDeletingACronRuleCancelsItsQueuedTasks(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoAcmeOp, "acme-01")
	for _, id := range []string{"nightly", "hourly"} {
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": id, "cron_expr": "@every 1h"})), http.StatusCreated, "建规则 "+id)
	}
	nightly, ok := r.scheduler.GetRule("nightly")
	if !ok {
		t.Fatal("规则 nightly 不在")
	}
	hourly, _ := r.scheduler.GetRule("hourly")
	// 相当于到了四次点(Agent 离线,任务只会排队)
	for i := 0; i < 3; i++ {
		r.scheduler.executeRule(nightly)
	}
	r.scheduler.executeRule(hourly)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoAcmeOp, isoTaskBody("b40-manual-1", "acme-01")), http.StatusAccepted, "手工提交一条排队任务")
	if n := len(b40TasksWithPrefix(t, r, "cron-nightly-")); n != 3 {
		t.Fatalf("nightly 应攒下 3 条排队任务,实际 %d 条", n)
	}

	res := isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/crons/nightly", isoAcmeOp, nil), http.StatusOK, "删规则")
	if n, _ := res.body["cancelled_pending"].(float64); int(n) != 3 {
		t.Errorf("应答应说明撤回了 3 条排队任务,实际 %v", res.body)
	}
	for _, task := range b40TasksWithPrefix(t, r, "cron-nightly-") {
		if task.Status != StatusCancelled {
			t.Fatalf("删规则之后 %s 应作废,实际 %s", task.Request.TaskID, task.Status)
		}
	}
	if n := len(b40TasksWithPrefix(t, r, "cron-hourly-")); n != 1 {
		t.Fatalf("别的规则的任务不该受影响,实际 hourly 有 %d 条", n)
	}
	if got := b40TaskStatus(t, srv, isoAcmeOp, "b40-manual-1"); got != StatusPending {
		t.Fatalf("手工提交的排队任务不该受影响,实际 %q", got)
	}
	if entries := b40AuditEntries(t, srv, isoAcmeOp, "cron_deleted", ""); len(entries) == 0 {
		t.Errorf("删规则应记审计 cron_deleted")
	} else if d, _ := entries[len(entries)-1]["detail"].(string); !strings.Contains(d, "3") {
		t.Errorf("审计应写明一并撤回了几条,实际 detail=%q", d)
	}
	// Agent 上线:只收到 hourly 的那条与手工那条
	tp := h2Dial(t, srv, isoAcmeOp, "acme-01", nil)
	isoWaitOnline(t, r, "acme-01", true)
	deadline := time.Now().Add(3 * time.Second)
	for len(b40TasksWithPrefix(t, r, "cron-hourly-")) == 1 && b40TaskStatus(t, srv, isoAcmeOp, "b40-manual-1") == StatusPending && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	log, _ := tp.snapshot()
	for _, e := range log {
		if strings.Contains(e, "cron-nightly-") {
			t.Fatalf("已删规则攒下的任务不该投给 Agent,收到 %q", e)
		}
	}
	if !b40WaitTapLog(tp, "TASK_REQUEST id=b40-manual-1 type=powershell", 3*time.Second) {
		t.Fatalf("手工提交的排队任务应照常投递,Agent 收到的帧: %v", func() []string { l, _ := tp.snapshot(); return l }())
	}
}

// TestCronFireAfterDeletionCreatesNoTask 到点的回调读到了规则、还没建任务,这一刻规则被删了:不该再建任务。
//
// 修前照建(Agent 离线就攒成排队任务,没人再管它——规则已经不在了,删规则时的清理也早过去了)。
func TestCronFireAfterDeletionCreatesNoTask(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoAcmeOp, "acme-01")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": "nightly", "cron_expr": "@every 1h"})), http.StatusCreated, "建规则")
	rule, ok := r.scheduler.GetRule("nightly")
	if !ok {
		t.Fatal("规则 nightly 不在")
	}
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/crons/nightly", isoAcmeOp, nil), http.StatusOK, "删规则")
	r.scheduler.executeRule(rule) // 拿删之前的规则对象继续执行
	if tasks := b40TasksWithPrefix(t, r, "cron-nightly-"); len(tasks) != 0 {
		t.Fatalf("规则删了之后到点执行不该再建任务,实际 %d 条", len(tasks))
	}
}

// TestCronFireDoesNotResurrectADeletedRule 到点执行已经建了任务、正把任务帧写给 Agent(还没写 last_run),这一刻规则被删了:
// 不该把规则写回存储。修前执行完无条件整条覆盖——删掉的规则躺在库里,下次启动时复活。
// 用 dispatchWrite 接缝把「写帧」这一步卡住,删除确定地落在这个窗口里。
func TestCronFireDoesNotResurrectADeletedRule(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	h2Dial(t, srv, isoAcmeOp, "acme-01", nil)
	isoWaitOnline(t, r, "acme-01", true)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": "nightly", "cron_expr": "@every 1h"})), http.StatusCreated, "建规则")
	rule, ok := r.scheduler.GetRule("nightly")
	if !ok {
		t.Fatal("规则 nightly 不在")
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	dispatchWrite = func(_ *wsConn, _ context.Context, _ proto.Envelope) error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	}
	t.Cleanup(func() { dispatchWrite = nil })

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.scheduler.executeRule(rule)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		<-done
		t.Fatal("到点执行没有走到「写任务帧」这一步")
	}
	// 任务已建、规则还没写回:删除落在这个窗口里
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/crons/nightly", isoAcmeOp, nil), http.StatusOK, "删规则")
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("放行之后到点执行没有结束")
	}
	if _, ok := r.scheduler.GetRule("nightly"); ok {
		t.Fatal("已删除的规则被到点执行写回了存储(下次启动时会复活)")
	}
	if tasks := b40TasksWithPrefix(t, r, "cron-nightly-"); len(tasks) != 1 {
		t.Fatalf("删除之前建下的那一条任务应还在(它算规则还在时开始的),实际 %d 条", len(tasks))
	}
}

// TestDeletingAnUnknownCronRuleIsNotFound 删一条不存在的规则回 404。
//
// 修前 admin 回 200 deleted:true——CLI 的 `cron delete <写错的 ID>` 照样打印「✅ 已删除」(真机实录);
// 租户凭据那条路本来就回 404,两边不一致。
func TestDeletingAnUnknownCronRuleIsNotFound(t *testing.T) {
	_, srv, _ := newIsoRelay(t)
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/crons/never-existed", isoAdmin, nil), http.StatusNotFound, "admin 删不存在的规则")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAdmin, h3CronBody("acme-01", map[string]any{"id": "b40-tmp", "cron_expr": "@every 1h"})), http.StatusCreated, "建规则")
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/crons/b40-tmp", isoAdmin, nil), http.StatusOK, "删规则")
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/crons/b40-tmp", isoAdmin, nil), http.StatusNotFound, "重复删除")
}

// --- 启用 / 禁用 ---

// TestDisabledCronRuleCanBeEnabledAndDisabled `cron add -disabled` 建出来的规则能启用,也能再禁用;禁用时不触发、启用后到点触发。
//
// 修前没有启用入口:CLI「未知 cron 子命令: enable」,REST 的各种写法一律 405,同一个 ID 再建 409——只能删了重建。
func TestDisabledCronRuleCanBeEnabledAndDisabled(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoAcmeOp, "acme-01")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": "nightly", "enabled": false})), http.StatusCreated, "建禁用规则")
	if rule, _ := r.scheduler.GetRule("nightly"); rule.Enabled {
		t.Fatalf("新建的规则应是禁用,实际 Enabled=%v", rule.Enabled)
	}
	time.Sleep(2500 * time.Millisecond)
	if n := len(b40TasksWithPrefix(t, r, "cron-nightly-")); n != 0 {
		t.Fatalf("禁用的规则不该触发,实际 %d 条任务", n)
	}

	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/nightly/enable", isoAcmeOp, nil), http.StatusOK, "启用")
	if en, _ := res.body["enabled"].(bool); !en {
		t.Errorf("启用的应答 enabled 应为 true,实际 %v", res.body)
	}
	if rule, _ := r.scheduler.GetRule("nightly"); rule.Enabled != true {
		t.Fatalf("启用之后规则应是启用,实际 Enabled=%v", rule.Enabled)
	}
	if entries := r.scheduler.cron.Entries(); len(entries) != 1 {
		t.Fatalf("启用的规则应登记进 cron 引擎,实际 %d 条", len(entries))
	}
	// 启用之后到点触发(表达式是 @every 1s)
	deadline := time.Now().Add(5 * time.Second)
	for len(b40TasksWithPrefix(t, r, "cron-nightly-")) == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := len(b40TasksWithPrefix(t, r, "cron-nightly-")); n == 0 {
		t.Fatal("启用之后 5 秒内应触发(规则是 @every 1s)")
	}

	res = isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/nightly/disable", isoAcmeOp, nil), http.StatusOK, "禁用")
	if en, _ := res.body["enabled"].(bool); en {
		t.Errorf("禁用的应答 enabled 应为 false,实际 %v", res.body)
	}
	if rule, _ := r.scheduler.GetRule("nightly"); rule.Enabled != false {
		t.Fatalf("禁用之后规则应是禁用,实际 Enabled=%v", rule.Enabled)
	}
	if entries := r.scheduler.cron.Entries(); len(entries) != 0 {
		t.Fatalf("禁用的规则应从 cron 引擎摘掉,实际 %d 条", len(entries))
	}
	before := len(b40TasksWithPrefix(t, r, "cron-nightly-"))
	time.Sleep(2500 * time.Millisecond)
	if after := len(b40TasksWithPrefix(t, r, "cron-nightly-")); after != before {
		t.Fatalf("禁用之后不该再触发,之前 %d 条,之后 %d 条", before, after)
	}
	// 重复操作是幂等的 200
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/nightly/disable", isoAcmeOp, nil), http.StatusOK, "重复禁用")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/no-such-rule/enable", isoAcmeOp, nil), http.StatusNotFound, "启用不存在的规则")
	// 启用 / 禁用都进审计
	if entries := b40AuditEntries(t, srv, isoAcmeOp, "cron_enabled", ""); len(entries) == 0 {
		t.Errorf("启用应记审计 cron_enabled")
	}
	if entries := b40AuditEntries(t, srv, isoAcmeOp, "cron_disabled", ""); len(entries) == 0 {
		t.Errorf("禁用应记审计 cron_disabled")
	}
}

// TestEnablingAPowerCronRuleNeedsTheRole power / update 类型的规则,启用与新建走同一道角色闸:operator 启不了,本租户的 admin 可以。
func TestEnablingAPowerCronRuleNeedsTheRole(t *testing.T) {
	const globAdmin = "globex:admin:qx-glob-admin-5e11"
	r, srv, _ := h2Relay(t, isoTokenCfg+","+globAdmin)
	h2Dial(t, srv, globAdmin, "globex-pw", nil)
	isoWaitOnline(t, r, "globex-pw", true)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", globAdmin, h3CronBody("globex-pw", map[string]any{
		"id": "pw-nightly", "enabled": false, "cron_expr": "@every 1h", "task_type": proto.TaskPower, "payload": map[string]any{"op": "restart"},
	})), http.StatusCreated, "本租户 admin 建禁用的 power 规则")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/pw-nightly/enable", isoGlobOp, nil), http.StatusForbidden, "operator 启用 power 规则")
	if rule, _ := r.scheduler.GetRule("pw-nightly"); rule.Enabled {
		t.Fatal("被拒的启用不该改规则")
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/pw-nightly/enable", globAdmin, nil), http.StatusOK, "本租户 admin 启用")
	// 禁用不受角色限制(operator 能停掉本租户的规则)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/pw-nightly/disable", isoGlobOp, nil), http.StatusOK, "operator 禁用 power 规则")
}

// TestCronEnableIsScopedToTheTenant 启用 = 今后会定时执行:与删规则同一道归属校验,viewer 只读。
func TestCronEnableIsScopedToTheTenant(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoGlobOp, "globex-01")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoGlobOp, h3CronBody("globex-01", map[string]any{"id": "g-nightly", "enabled": false, "cron_expr": "@every 1h"})), http.StatusCreated, "globex 建禁用规则")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/g-nightly/enable", isoAcmeOp, nil), http.StatusNotFound, "别的租户的 operator 启用")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/g-nightly/enable", isoHcorpAdm, nil), http.StatusNotFound, "别的租户的 admin 启用")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/g-nightly/enable", isoGlobView, nil), http.StatusForbidden, "viewer 启用")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/g-nightly/disable", isoGlobView, nil), http.StatusForbidden, "viewer 禁用")
	if rule, _ := r.scheduler.GetRule("g-nightly"); rule.Enabled {
		t.Fatal("被拒的启用不该改规则")
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/g-nightly/enable", isoGlobOp, nil), http.StatusOK, "本租户启用")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/g-nightly/disable", isoAdmin, nil), http.StatusOK, "全局 admin 禁用")
	if rule, _ := r.scheduler.GetRule("g-nightly"); rule.Enabled {
		t.Fatal("禁用之后规则应是禁用")
	}
}

// TestEnablingACronRuleRechecksThePolicy 规则建好之后策略收紧了:启用时要再过一遍命令策略。
// cron 是持久化定时执行;建规则时过策略、启用时不查,收紧策略之前建的规则一启用就是永久后门。
func TestEnablingACronRuleRechecksThePolicy(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoGlobOp, "globex-01")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoGlobOp, h3CronBody("globex-01", map[string]any{
		"id": "g-write", "enabled": false, "cron_expr": "@every 1h", "payload": map[string]any{"command": "Write-Output hi"},
	})), http.StatusCreated, "建禁用规则")
	if err := r.policy.SetAllowlist([]string{"^Get-"}); err != nil {
		t.Fatal(err)
	}
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/g-write/enable", isoGlobOp, nil), http.StatusForbidden, "策略收紧之后启用")
	if msg, _ := res.body["error"].(string); !strings.Contains(msg, "白名单") {
		t.Errorf("403 应说明是策略拦的,实际 %v", res.body)
	}
	if rule, _ := r.scheduler.GetRule("g-write"); rule.Enabled {
		t.Fatal("被策略拦下的启用不该改规则")
	}
	if entries := b40AuditEntries(t, srv, isoGlobOp, "cron_blocked", ""); len(entries) == 0 {
		t.Errorf("启用被策略拦下应记审计 cron_blocked")
	}
	// 策略放宽之后可以启用
	if err := r.policy.SetAllowlist(nil); err != nil {
		t.Fatal(err)
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons/g-write/enable", isoGlobOp, nil), http.StatusOK, "策略放宽之后启用")
}

// --- 列表 / 参数 ---

// TestCronListCarriesNextRun 规则列表带下一次触发时刻(next_run);禁用的规则没有下一次。
// 修前 next_run 字段恒为 0(从来没算过),CLI 的 cron list 也不显示上次 / 下次运行。
func TestCronListCarriesNextRun(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoAcmeOp, "acme-01")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": "hourly", "cron_expr": "@every 1h"})), http.StatusCreated, "建规则")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": "off", "cron_expr": "@every 1h", "enabled": false})), http.StatusCreated, "建禁用规则")
	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/crons", isoAcmeOp, nil), http.StatusOK, "规则列表")
	crons, _ := res.body["crons"].([]any)
	next := map[string]float64{}
	for _, c := range crons {
		m, _ := c.(map[string]any)
		id, _ := m["id"].(string)
		next[id], _ = m["next_run"].(float64)
	}
	now := float64(time.Now().UnixMilli())
	if nr := next["hourly"]; nr <= now || nr > now+float64((time.Hour+10*time.Second).Milliseconds()) {
		t.Errorf("hourly 的 next_run 应在现在之后、一小时多之内,实际 %v(现在 %v)", nr, now)
	}
	if nr := next["off"]; nr != 0 {
		t.Errorf("禁用的规则没有下一次,next_run 应为 0,实际 %v", nr)
	}
}

// TestCronRuleIntervalBelowOneSecondIsRejected `@every` 不足 1 秒的表达式回 400。
// 引擎按秒调度:`@every 100ms` 修前建得出来(201),实际每秒触发一次(真机 3.2 秒 4 条任务)——
// 接受一个它不会按其字面执行、还容易被当成「每秒十次」的规则。
func TestCronRuleIntervalBelowOneSecondIsRejected(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	b40OfflineBoundAgent(t, r, srv, isoAcmeOp, "acme-01")
	for _, expr := range []string{"@every 100ms", "@every 1ms", "@every 999ms"} {
		res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": "fast", "cron_expr": expr})), http.StatusBadRequest, "建规则 "+expr)
		if msg, _ := res.body["error"].(string); !strings.Contains(msg, "1 秒") {
			t.Errorf("%s: 400 应说明间隔不能小于 1 秒,实际 %v", expr, res.body)
		}
	}
	if _, ok := r.scheduler.GetRule("fast"); ok {
		t.Fatal("被拒的规则不该落库")
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": "fast", "cron_expr": "@every 1s"})), http.StatusCreated, "整秒照常能建")
}
