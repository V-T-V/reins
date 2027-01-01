package main

// 生命周期模块的在途增减表与几条模块级行为(2026-12-30 Relay 架构优化 PR 2)。
// 这里不起 HTTP、不接真 Agent(接了的在 task_delivery_rollback_test.go 与 task_lifecycle_test.go):
// 模块怎么转换、在途怎么加减,直接对着 Relay 调。

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// lcTableAgent 表里所有任务的 Agent。
const lcTableAgent = "lp-a"

// lcRelay 带存储的裸 Relay:注册表里先登记一个 Agent,在途计数才有地方记(没登记的 Agent 加减都是空操作)。
func lcRelay(s TaskStore, agentID string) *Relay {
	r := NewRelay(Config{Dev: true}).WithStore(s)
	r.agents.Register(proto.Register{AgentID: agentID}, nil)
	return r
}

// eachLifecycleStore 两种存储(bbolt / 内存)各跑一遍:方案要求存储的原子操作对两者是同一契约,
// 落到模块上就是同一串调用的每一步 Transition 都一样。
func eachLifecycleStore(t *testing.T, f func(t *testing.T, r *Relay, name string)) {
	t.Helper()
	t.Run("bbolt", func(t *testing.T) {
		s, err := OpenStore(filepath.Join(t.TempDir(), "table.db"))
		if err != nil {
			t.Fatalf("打开 bbolt: %v", err)
		}
		defer s.Close()
		f(t, lcRelay(s, lcTableAgent), "bbolt")
	})
	t.Run("memory", func(t *testing.T) { f(t, lcRelay(NewMemoryStore(), lcTableAgent), "memory") })
}

func lcGet(t *testing.T, r *Relay, taskID string) *StoredTask {
	t.Helper()
	cur, err := r.store.GetTask(taskID)
	if err != nil || cur == nil {
		t.Fatalf("读 %s: %v", taskID, err)
	}
	return cur
}

// lcCreate 建一条租户 acme 的任务记录。
func lcCreate(t *testing.T, r *Relay, taskID string) proto.TaskRequest {
	t.Helper()
	task := proto.TaskRequest{TaskID: taskID, Type: proto.TaskPowerShell, AgentID: lcTableAgent, Timeout: 30}
	tr, err := r.lifecycle().Create(Submission{Request: task, Tenant: "acme", Operator: "op", Source: "single"})
	if err != nil || !tr.Changed {
		t.Fatalf("建 %s: changed=%v err=%v", taskID, tr.Changed, err)
	}
	return task
}

// lcStoredInFlight 存储里在途(dispatched / acknowledged)的任务条数——注册表里的在途计数该等于它。
func lcStoredInFlight(t *testing.T, r *Relay) int {
	t.Helper()
	tasks, err := r.store.ListTasksByStatus(StatusDispatched, StatusAcknowledged)
	if err != nil {
		t.Fatalf("列在途任务: %v", err)
	}
	return len(tasks)
}

// lcErrKind 报错归成几类(两个实现对同一个错误的文案不一定一样)。
func lcErrKind(err error) string {
	switch {
	case err == nil:
		return "-"
	case errors.Is(err, taskstore.ErrTaskExists):
		return "ErrTaskExists"
	case errors.Is(err, errTaskAlreadyDispatched):
		return "already-dispatched"
	}
	return "err"
}

// lcLine 一步的摘要:改没改 / 前后状态 / 次数 / 在途增减 / 租户 / 报错 / 这一步之后注册表里的在途计数 / 结果存没存。
func lcLine(r *Relay, what string, tr Transition, err error) string {
	from, to := tr.From, tr.To
	if from == "" {
		from = "(none)" // 存储里没有这条任务的记录
	}
	if to == "" {
		to = "(none)" // 被拒绝的转换:没有记录可转
	}
	return fmt.Sprintf("%s: changed=%t %s→%s attempt=%d delta=%+d tenant=%q err=%s inflight=%d saved=%t",
		what, tr.Changed, from, to, tr.Attempt, tr.InFlightDelta, tr.Tenant, lcErrKind(err), r.agents.InFlight(lcTableAgent), tr.ResultSaved)
}

// lcWantTransitions 在途增减表:每一行是一次调用的结果,逐字是表上的样子。
// 改状态机(或者只是改了增减)先改表——TestLifecycleTransitionsMatchTheTableOnBothStores 逐行对着它比。
var lcWantTransitions = []string{
	// 同 ID 不覆盖
	"create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	"create-again: changed=false (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=ErrTaskExists inflight=0 saved=false",
	// 占坑:pending → dispatched,+1;已在路上的不算失败
	"acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=1 saved=false",
	"acquire-again: changed=false dispatched→dispatched attempt=1 delta=+0 tenant=\"acme\" err=already-dispatched inflight=1 saved=false",
	// 帧没写出去:退回 pending,次数不退,−1
	"rollback: changed=true dispatched→pending attempt=1 delta=-1 tenant=\"acme\" err=- inflight=0 saved=false",
	"re-acquire: changed=true pending→dispatched attempt=2 delta=+1 tenant=\"acme\" err=- inflight=1 saved=false",
	// ACK:在途不变;认领之后写失败也不拖回去;重复的 ACK 不动
	"ack: changed=true dispatched→acknowledged attempt=2 delta=+0 tenant=\"acme\" err=- inflight=1 saved=false",
	"ack-again: changed=false acknowledged→acknowledged attempt=2 delta=+0 tenant=\"acme\" err=- inflight=1 saved=false",
	"rollback-acknowledged: changed=false acknowledged→acknowledged attempt=2 delta=+0 tenant=\"acme\" err=- inflight=1 saved=false",
	// 拒收:退回这次记的次数,−1;重复的拒收不动
	"nack: changed=true acknowledged→pending attempt=1 delta=-1 tenant=\"acme\" err=- inflight=0 saved=false",
	"nack-again: changed=false pending→pending attempt=1 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	"acquire-3: changed=true pending→dispatched attempt=2 delta=+1 tenant=\"acme\" err=- inflight=1 saved=false",
	"ack-3: changed=true dispatched→acknowledged attempt=2 delta=+0 tenant=\"acme\" err=- inflight=1 saved=false",
	// 超时回收:−1;排队中的作废不动在途;终态谁都动不了(取消、回收都只报「没改」,不报错)
	"reap: changed=true acknowledged→pending attempt=2 delta=-1 tenant=\"acme\" err=- inflight=0 saved=false",
	"cancel-queued: changed=true pending→cancelled attempt=2 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	"reap-terminal: changed=false cancelled→cancelled attempt=2 delta=+0 tenant=\"acme\" err=err inflight=0 saved=false",
	"cancel-terminal: changed=false cancelled→cancelled attempt=2 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	// 结果:在途任务离场,−1;已完成的不被第二个结果再记一次
	"u-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	"u-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=1 saved=false",
	"u-ack: changed=true dispatched→acknowledged attempt=1 delta=+0 tenant=\"acme\" err=- inflight=1 saved=false",
	"u-complete: changed=true acknowledged→completed attempt=1 delta=-1 tenant=\"acme\" err=- inflight=0 saved=true",
	"u-complete-again: changed=false completed→completed attempt=1 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	// 没 ACK 就失败 / 没 ACK 就取消:一样离场
	"v-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	"v-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=1 saved=false",
	"v-fail: changed=true dispatched→failed attempt=1 delta=-1 tenant=\"acme\" err=- inflight=0 saved=true",
	"w-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	"w-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=1 saved=false",
	"w-cancel: changed=true dispatched→cancelled attempt=1 delta=-1 tenant=\"acme\" err=- inflight=0 saved=false",
	// 存储里没有记录的占坑 / 回退:都拒绝——占坑报错、什么都不改、在途不动(2027-01-01 PR 7)。
	// 此前占坑「算占到、只记在途」是给「帧写出去之后补记录」的调用方留的;PR 6 起开着持久化的投递先拒不在存储里的任务,没有这样的调用方。
	"missing-acquire: changed=false (none)→(none) attempt=0 delta=+0 tenant=\"\" err=err inflight=0 saved=false",
	"missing-rollback: changed=false (none)→(none) attempt=0 delta=+0 tenant=\"\" err=- inflight=0 saved=false",
	// 回收之后迟到的结果:照常记成终态,但它已经不在途,计数不动
	"x-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	"x-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=1 saved=false",
	"x-reap: changed=true dispatched→pending attempt=1 delta=-1 tenant=\"acme\" err=- inflight=0 saved=false",
	"x-late-result: changed=true pending→completed attempt=1 delta=+0 tenant=\"acme\" err=- inflight=0 saved=true",
	// 留给「重启恢复」的两条:y 没 ACK、z 已认领
	"y-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=0 saved=false",
	"y-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=1 saved=false",
	"z-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=1 saved=false",
	"z-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=2 saved=false",
	"z-ack: changed=true dispatched→acknowledged attempt=1 delta=+0 tenant=\"acme\" err=- inflight=2 saved=false",
	// lp-q:回收之后才轮到取消(取消帧写出去要等 Agent 那头的这一步,这中间任务可能已经离场):不在途的不动计数
	"q-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=2 saved=false",
	"q-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=3 saved=false",
	"q-reap: changed=true dispatched→pending attempt=1 delta=-1 tenant=\"acme\" err=- inflight=2 saved=false",
	"q-cancel: changed=true pending→cancelled attempt=1 delta=+0 tenant=\"acme\" err=- inflight=2 saved=false",
	// lp-la:迟到的 ACK——帧其实到了、写失败却把投递回退成 pending(在途减回去了),ACK 随后才到:任务确实在跑,在途补回来
	"la-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=2 saved=false",
	"la-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=3 saved=false",
	"la-rollback: changed=true dispatched→pending attempt=1 delta=-1 tenant=\"acme\" err=- inflight=2 saved=false",
	"la-ack: changed=true pending→acknowledged attempt=1 delta=+1 tenant=\"acme\" err=- inflight=3 saved=false",
	// lp-ra:回收之后迟到的 ACK——ACK 处理手里是回收之前读到的记录(还是 dispatched),在途按写事务报出来的「pending」补回来
	"ra-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=3 saved=false",
	"ra-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=4 saved=false",
	"ra-reap: changed=true dispatched→pending attempt=1 delta=-1 tenant=\"acme\" err=- inflight=3 saved=false",
	"ra-late-ack: changed=true pending→acknowledged attempt=1 delta=+1 tenant=\"acme\" err=- inflight=4 saved=false",
	// lp-lc:取消之后才到的结果——状态不动(不算这次转换),输出留得住;第二个结果不覆盖
	"lc-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=4 saved=false",
	"lc-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=5 saved=false",
	"lc-cancel: changed=true dispatched→cancelled attempt=1 delta=-1 tenant=\"acme\" err=- inflight=4 saved=false",
	"lc-late-result: changed=false cancelled→cancelled attempt=1 delta=+0 tenant=\"acme\" err=- inflight=4 saved=true",
	"lc-late-result-again: changed=false cancelled→cancelled attempt=1 delta=+0 tenant=\"acme\" err=- inflight=4 saved=false",
	// lp-fp:Relay 自己判失败(投递次数用尽 / 任务体过大)——排队中的转 failed、落结果,在途不动;已在终态的不动、结果不覆盖
	"fp-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=4 saved=false",
	"fp-fail-queued: changed=true pending→failed attempt=0 delta=+0 tenant=\"acme\" err=- inflight=4 saved=true",
	"fp-fail-again: changed=false failed→failed attempt=0 delta=+0 tenant=\"acme\" err=- inflight=4 saved=false",
	// lp-fs:判失败时手里是投递之前的记录(还是排队中),别的路径已经把它投出去了——按写事务报出来的说,什么都不改
	"fs-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=4 saved=false",
	"fs-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=5 saved=false",
	"fs-fail-stale: changed=false dispatched→dispatched attempt=0 delta=+0 tenant=\"acme\" err=- inflight=5 saved=false",
	// lp-ft:反过来的过时——手里是投递之后的记录(在跑),reaper 已经把它回收回排队中;真判成了,「转换前」同样按写事务报出来的说
	"ft-create: changed=true (none)→pending attempt=0 delta=+0 tenant=\"acme\" err=- inflight=5 saved=false",
	"ft-acquire: changed=true pending→dispatched attempt=1 delta=+1 tenant=\"acme\" err=- inflight=6 saved=false",
	"ft-reap: changed=true dispatched→pending attempt=1 delta=-1 tenant=\"acme\" err=- inflight=5 saved=false",
	"ft-fail-stale: changed=true pending→failed attempt=1 delta=+0 tenant=\"acme\" err=- inflight=5 saved=true",
}

// runLifecycleTable 按表上的顺序调一遍模块;每一步之后注册表里的在途计数必须等于存储里在途的任务条数。返回每一步的摘要。
func runLifecycleTable(t *testing.T, r *Relay) []string {
	t.Helper()
	lc, agent := r.lifecycle(), lcTableAgent
	var lines []string
	step := func(what string, tr Transition, err error) {
		r.applyInFlight(tr)
		lines = append(lines, lcLine(r, what, tr, err))
		if got, stored := r.agents.InFlight(agent), int64(lcStoredInFlight(t, r)); got != stored {
			t.Errorf("%s 之后在途计数(%d)≠ 存储里在途的任务数(%d)", what, got, stored)
		}
	}
	sub := func(id string) Submission {
		return Submission{Request: proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: agent, Timeout: 30}, Tenant: "acme", Operator: "op", Source: "single"}
	}
	acquire := func(what, id string) {
		tr, err := lc.AcquireDispatch(lcGet(t, r, id), sub(id).Request)
		step(what, tr, err)
	}
	ack := func(what, id string) {
		tr, err := lc.Acknowledge(agent, lcGet(t, r, id))
		step(what, tr, err)
	}
	result := proto.TaskResult{TaskID: "lp-u", Success: true}

	// lp-t:一条任务把回退 / 认领 / 拒收 / 回收 / 排队作废都走一遍
	tr, err := lc.Create(sub("lp-t"))
	step("create", tr, err)
	tr, err = lc.Create(sub("lp-t"))
	step("create-again", tr, err)
	acquire("acquire", "lp-t")
	acquire("acquire-again", "lp-t")
	step("rollback", lc.RollbackDispatch(sub("lp-t").Request), nil)
	acquire("re-acquire", "lp-t")
	ack("ack", "lp-t")
	ack("ack-again", "lp-t")
	step("rollback-acknowledged", lc.RollbackDispatch(sub("lp-t").Request), nil)
	tr, err = lc.Reject(agent, lcGet(t, r, "lp-t"))
	step("nack", tr, err)
	tr, err = lc.Reject(agent, lcGet(t, r, "lp-t"))
	step("nack-again", tr, err)
	acquire("acquire-3", "lp-t")
	ack("ack-3", "lp-t")
	listed := *lcGet(t, r, "lp-t") // reaper 列任务时拿到的快照
	tr, err = lc.Reap(listed)
	step("reap", tr, err)
	tr, err = lc.CancelQueued(lcGet(t, r, "lp-t"))
	step("cancel-queued", tr, err)
	listed.Status = StatusPending // 回收之后列到的快照;动手之前任务被排队作废了
	tr, err = lc.Reap(listed)
	step("reap-terminal", tr, err)
	tr, err = lc.Cancel(lcGet(t, r, "lp-t"))
	step("cancel-terminal", tr, err)

	// lp-u:认领之后出结果;第二个结果什么都不改
	tr, err = lc.Create(sub("lp-u"))
	step("u-create", tr, err)
	acquire("u-acquire", "lp-u")
	ack("u-ack", "lp-u")
	tr, err = lc.Complete(agent, lcGet(t, r, "lp-u"), result)
	step("u-complete", tr, err)
	tr, err = lc.Complete(agent, lcGet(t, r, "lp-u"), result)
	step("u-complete-again", tr, err)

	// lp-v:没 ACK 就回失败结果;lp-w:没 ACK 就被取消
	tr, err = lc.Create(sub("lp-v"))
	step("v-create", tr, err)
	acquire("v-acquire", "lp-v")
	tr, err = lc.Fail(agent, lcGet(t, r, "lp-v"), proto.TaskResult{TaskID: "lp-v"})
	step("v-fail", tr, err)
	tr, err = lc.Create(sub("lp-w"))
	step("w-create", tr, err)
	acquire("w-acquire", "lp-w")
	tr, err = lc.Cancel(lcGet(t, r, "lp-w"))
	step("w-cancel", tr, err)

	// 存储里没有记录的占坑 / 回退:都拒绝,什么都不改
	none := proto.TaskRequest{TaskID: "lp-none", Type: proto.TaskPowerShell, AgentID: agent, Timeout: 30}
	tr, err = lc.AcquireDispatch(nil, none)
	step("missing-acquire", tr, err)
	step("missing-rollback", lc.RollbackDispatch(none), nil)
	if cur, _ := r.store.GetTask(none.TaskID); cur != nil {
		t.Errorf("存储里没有记录的任务,占坑与回退都不该在存储里建记录:%+v", cur)
	}

	// lp-x:回收之后结果才到
	tr, err = lc.Create(sub("lp-x"))
	step("x-create", tr, err)
	acquire("x-acquire", "lp-x")
	tr, err = lc.Reap(*lcGet(t, r, "lp-x"))
	step("x-reap", tr, err)
	result.TaskID = "lp-x"
	tr, err = lc.Complete(agent, lcGet(t, r, "lp-x"), result)
	step("x-late-result", tr, err)

	// lp-y / lp-z:留给调用方做「重启恢复」
	tr, err = lc.Create(sub("lp-y"))
	step("y-create", tr, err)
	acquire("y-acquire", "lp-y")
	tr, err = lc.Create(sub("lp-z"))
	step("z-create", tr, err)
	acquire("z-acquire", "lp-z")
	ack("z-ack", "lp-z")

	// lp-q:回收之后才轮到取消
	tr, err = lc.Create(sub("lp-q"))
	step("q-create", tr, err)
	acquire("q-acquire", "lp-q")
	tr, err = lc.Reap(*lcGet(t, r, "lp-q"))
	step("q-reap", tr, err)
	tr, err = lc.Cancel(lcGet(t, r, "lp-q"))
	step("q-cancel", tr, err)

	// lp-la:迟到的 ACK
	tr, err = lc.Create(sub("lp-la"))
	step("la-create", tr, err)
	acquire("la-acquire", "lp-la")
	step("la-rollback", lc.RollbackDispatch(sub("lp-la").Request), nil)
	ack("la-ack", "lp-la")

	// lp-ra:回收之后迟到的 ACK(ACK 处理手里是回收之前读到的记录)
	tr, err = lc.Create(sub("lp-ra"))
	step("ra-create", tr, err)
	acquire("ra-acquire", "lp-ra")
	stale := *lcGet(t, r, "lp-ra") // 回收之前读到的:还是 dispatched
	tr, err = lc.Reap(stale)
	step("ra-reap", tr, err)
	tr, err = lc.Acknowledge(agent, &stale)
	step("ra-late-ack", tr, err)

	// lp-lc:取消之后才到的结果
	tr, err = lc.Create(sub("lp-lc"))
	step("lc-create", tr, err)
	acquire("lc-acquire", "lp-lc")
	tr, err = lc.Cancel(lcGet(t, r, "lp-lc"))
	step("lc-cancel", tr, err)
	result.TaskID = "lp-lc"
	tr, err = lc.Complete(agent, lcGet(t, r, "lp-lc"), result)
	step("lc-late-result", tr, err)
	tr, err = lc.Complete(agent, lcGet(t, r, "lp-lc"), result)
	step("lc-late-result-again", tr, err)

	// lp-fp:Relay 自己判失败;第二次(已是终态)什么都不动,落过的结果不覆盖
	tr, err = lc.Create(sub("lp-fp"))
	step("fp-create", tr, err)
	tr, err = lc.FailPending(lcGet(t, r, "lp-fp"), proto.TaskResult{TaskID: "lp-fp", Success: false, Error: "达到最大投递次数"})
	step("fp-fail-queued", tr, err)
	tr, err = lc.FailPending(lcGet(t, r, "lp-fp"), proto.TaskResult{TaskID: "lp-fp", Success: false, Error: "第二次"})
	step("fp-fail-again", tr, err)
	if res, _ := r.store.GetResult("lp-fp"); res == nil || res.Error != "达到最大投递次数" {
		t.Errorf("判失败落的结果不该被第二次覆盖:实际 %+v", res)
	}

	// lp-fs:判失败时手里是投递之前的记录,任务其实已被别的路径投出去(在 Agent 手上跑着)
	tr, err = lc.Create(sub("lp-fs"))
	step("fs-create", tr, err)
	fsStale := *lcGet(t, r, "lp-fs") // 投递之前读到的:还是 pending
	acquire("fs-acquire", "lp-fs")
	tr, err = lc.FailPending(&fsStale, proto.TaskResult{TaskID: "lp-fs", Success: false})
	step("fs-fail-stale", tr, err)
	if res, _ := r.store.GetResult("lp-fs"); res != nil {
		t.Errorf("在路上的任务不该被过时的读数判成失败、落结果:实际 %+v", res)
	}
	// lp-ft:反过来过时——手里是投递之后的记录(在 Agent 上跑着),reaper 已经把它回收回排队中;真判成了,
	// 「转换前」是写事务报出来的排队中,不是手里那张过时的 dispatched
	tr, err = lc.Create(sub("lp-ft"))
	step("ft-create", tr, err)
	acquire("ft-acquire", "lp-ft")
	ftStale := *lcGet(t, r, "lp-ft") // 投递之后读到的:dispatched、1 次
	tr, err = lc.Reap(*lcGet(t, r, "lp-ft"))
	step("ft-reap", tr, err)
	tr, err = lc.FailPending(&ftStale, proto.TaskResult{TaskID: "lp-ft", Success: false})
	step("ft-fail-stale", tr, err)
	if res, _ := r.store.GetResult("lp-ft"); res == nil {
		t.Errorf("回收回排队中的任务该被判成失败、落结果,结果没落")
	}
	return lines
}

// TestLifecycleTransitionsMatchTheTableOnBothStores 同一串调用在 bbolt 与内存两种存储上逐行等于在途增减表,
// 每一步之后注册表里的在途计数等于存储里在途的任务条数。
func TestLifecycleTransitionsMatchTheTableOnBothStores(t *testing.T) {
	eachLifecycleStore(t, func(t *testing.T, r *Relay, name string) {
		lines := runLifecycleTable(t, r)
		if len(lines) != len(lcWantTransitions) {
			t.Fatalf("%s: 步骤数不对:实际 %d,表上 %d", name, len(lines), len(lcWantTransitions))
		}
		for j, want := range lcWantTransitions {
			if lines[j] != want {
				t.Errorf("%s 第 %d 行与表不符:\n  表上 %s\n  实际 %s", name, j+1, want, lines[j])
			}
		}
	})
}

// TestRestartRecoveryPutsUnacknowledgedTasksBackAndLeavesTheRest 模拟重启:新进程的 Relay 接上同一份存储,
// 按 recoverInFlightTasks 的做法把没 ACK 的退回 pending(次数与更新时间都保留,补投的先后不变),
// 已认领的不动(重投会重复执行);新进程的在途计数从零开始,恢复不去动它。
func TestRestartRecoveryPutsUnacknowledgedTasksBackAndLeavesTheRest(t *testing.T) {
	eachLifecycleStore(t, func(t *testing.T, r *Relay, name string) {
		runLifecycleTable(t, r)

		fresh := lcRelay(r.store, lcTableAgent) // 新进程:同一份存储,内存里的计数是空的
		dispatched, err := fresh.store.ListTasksByStatus(StatusDispatched)
		onTheRoad := map[string]bool{}
		for _, d := range dispatched {
			onTheRoad[d.Request.TaskID] = true
		}
		if err != nil || len(dispatched) != 2 || !onTheRoad["lp-y"] || !onTheRoad["lp-fs"] {
			t.Fatalf("%s: 重启前列 dispatched 的应只有 lp-y 与 lp-fs(在路上的那条),实际 %+v / %v", name, dispatched, err)
		}
		var before StoredTask
		for _, d := range dispatched {
			if d.Request.TaskID == "lp-y" {
				before = d
			}
		}
		if err := fresh.lifecycle().Recover(before); err != nil {
			t.Fatalf("%s: 恢复 lp-y: %v", name, err)
		}
		after := lcGet(t, fresh, "lp-y")
		if after.Status != StatusPending || after.Attempt != before.Attempt || after.UpdatedAt != before.UpdatedAt {
			t.Errorf("%s: 恢复之后应是 pending、次数与更新时间保留:实际 %s / %d 次(原 %d)/ 更新时间 %d(原 %d)",
				name, after.Status, after.Attempt, before.Attempt, after.UpdatedAt, before.UpdatedAt)
		}
		if got := lcGet(t, fresh, "lp-z"); got.Status != StatusAcknowledged {
			t.Errorf("%s: 已认领的 lp-z 不该被恢复动到:实际 %s", name, got.Status)
		}
		if got := fresh.agents.InFlight(lcTableAgent); got != 0 {
			t.Errorf("%s: 恢复不动在途计数(新进程里本来就是 0),实际 %d", name, got)
		}
	})
}

// TestReapingWithAStaleSnapshotDoesNotCountTheTaskAsInFlight reaper 拿的是列任务时的快照。列完之后任务被拒收
// 退回了 pending——这一轮不该回收它(2027-01-01 下一轮第二批起:Changed=false、在途不动)。
//
// 历史:2026-12-30 之前 Reap 不看任务当下的状态,回退成功就 −1;之后改成按当下状态算在途,回收本身却照样「成功」
// (只刷新时间)。「读完之后才被拒收」的那个窗口由 TestAReapDoesNotTouchATaskThatMovedAfterTheReaperReadIt 守。
func TestReapingWithAStaleSnapshotDoesNotCountTheTaskAsInFlight(t *testing.T) {
	eachLifecycleStore(t, func(t *testing.T, r *Relay, name string) {
		lc := r.lifecycle()
		refused, other := lcCreate(t, r, "lp-stale-a"), lcCreate(t, r, "lp-stale-b")
		for _, task := range []proto.TaskRequest{refused, other} {
			tr, err := lc.AcquireDispatch(lcGet(t, r, task.TaskID), task)
			if err != nil || !tr.Changed {
				t.Fatalf("%s: 占坑 %s: changed=%v err=%v", name, task.TaskID, tr.Changed, err)
			}
			r.applyInFlight(tr)
		}
		if got := r.agents.InFlight(lcTableAgent); got != 2 {
			t.Fatalf("%s: 两条都下发之后在途应为 2,实际 %d", name, got)
		}

		listed := *lcGet(t, r, refused.TaskID)                          // reaper 列任务时:两条都在途
		tr, err := lc.Reject(lcTableAgent, lcGet(t, r, refused.TaskID)) // 列完之后、动手之前:一条被拒收
		if err != nil || !tr.Changed {
			t.Fatalf("%s: 拒收 %s: changed=%v err=%v", name, refused.TaskID, tr.Changed, err)
		}
		r.applyInFlight(tr)
		if got := r.agents.InFlight(lcTableAgent); got != 1 {
			t.Fatalf("%s: 拒收之后在途应为 1,实际 %d", name, got)
		}

		tr, err = lc.Reap(listed) // reaper 拿旧快照回收
		if err != nil {
			t.Fatalf("%s: 回收: %v", name, err)
		}
		if tr.Changed {
			t.Errorf("%s: 列完之后被拒收的任务不该再被回收: %+v", name, tr)
		}
		if tr.InFlightDelta != 0 {
			t.Errorf("%s: 任务已经不在途,回收不该再减在途:InFlightDelta=%+d", name, tr.InFlightDelta)
		}
		r.applyInFlight(tr)
		if got := r.agents.InFlight(lcTableAgent); got != 1 {
			t.Errorf("%s: 另一条还在途,在途应仍为 1,实际 %d", name, got)
		}
		if got := lcStoredInFlight(t, r); got != 1 {
			t.Errorf("%s: 存储里在途的任务应只有 1 条,实际 %d", name, got)
		}
	})
}

// TestWithoutAStoreTheLifecycleChangesNothing 没开持久化:创建不落盘、其余转换都是空操作(Changed=false、在途不动),
// 只有占坑照旧放行(Changed=true,但不计次数不计在途)。
func TestWithoutAStoreTheLifecycleChangesNothing(t *testing.T) {
	r := NewRelay(Config{Dev: true})
	r.agents.Register(proto.Register{AgentID: lcTableAgent}, nil)
	lc := r.lifecycle()
	task := proto.TaskRequest{TaskID: "lp-nostore", Type: proto.TaskPowerShell, AgentID: lcTableAgent, Timeout: 30}
	res := proto.TaskResult{TaskID: task.TaskID}

	tr, err := lc.Create(Submission{Request: task})
	if err != nil || tr.Changed {
		t.Errorf("没开持久化,创建不该记成改了存储:changed=%v err=%v", tr.Changed, err)
	}
	tr, err = lc.AcquireDispatch(nil, task)
	if err != nil || !tr.Changed || tr.InFlightDelta != 0 {
		t.Errorf("没开持久化,占坑应放行但不计在途:changed=%v delta=%+d err=%v", tr.Changed, tr.InFlightDelta, err)
	}
	r.applyInFlight(tr)
	steps := []struct {
		what string
		run  func() (Transition, error)
	}{
		{"ack", func() (Transition, error) { return lc.Acknowledge(lcTableAgent, nil) }},
		{"reject", func() (Transition, error) { return lc.Reject(lcTableAgent, nil) }},
		{"complete", func() (Transition, error) { return lc.Complete(lcTableAgent, nil, res) }},
		{"fail", func() (Transition, error) { return lc.Fail(lcTableAgent, nil, res) }},
		{"cancel", func() (Transition, error) { return lc.Cancel(nil) }},
		{"cancel-queued", func() (Transition, error) { return lc.CancelQueued(nil) }},
		{"reap", func() (Transition, error) { return lc.Reap(StoredTask{Request: task, Status: StatusDispatched}) }},
	}
	for _, s := range steps {
		tr, err := s.run()
		if err != nil || tr.Changed || tr.InFlightDelta != 0 {
			t.Errorf("没开持久化,%s 应是空操作:changed=%v delta=%+d err=%v", s.what, tr.Changed, tr.InFlightDelta, err)
		}
		r.applyInFlight(tr)
	}
	if tr := lc.RollbackDispatch(task); tr.Changed || tr.InFlightDelta != 0 {
		t.Errorf("没开持久化,写失败回退应是空操作:changed=%v delta=%+d", tr.Changed, tr.InFlightDelta)
	}
	if err := lc.Recover(StoredTask{Request: task, Status: StatusDispatched}); err != nil {
		t.Errorf("没开持久化,启动恢复应是空操作:%v", err)
	}
	if got := r.agents.InFlight(lcTableAgent); got != 0 {
		t.Errorf("没开持久化,在途计数应一直是 0,实际 %d", got)
	}
}

// TestAWriteFailureWithoutAStoreCarriesTheNotWrittenMark 没开持久化(Deliver 直接被调、不经过存储):帧没写出去
// 仍带「没写出去」的标记(补投据此停下等重连),在途从头到尾是 0。开着持久化而存储里没有记录的任务根本不投
// (2026-12-31 PR 6,见 TestDeliveryOfATaskThatWasNeverStoredIsRefused),没有这一段可走。
func TestAWriteFailureWithoutAStoreCarriesTheNotWrittenMark(t *testing.T) {
	r, srv := lcNoStoreRelay(t)
	lcOnline(t, srv, r, "rb-nostore", func(string) {})
	task := proto.TaskRequest{TaskID: "rb-nostore-write", Type: proto.TaskPowerShell, AgentID: "rb-nostore", Timeout: 30}
	dispatchWrite = func(*wsConn, context.Context, proto.Envelope) error {
		if got := r.agents.InFlight("rb-nostore"); got != 0 { // 没开持久化,写帧之前也不计在途
			t.Errorf("没开持久化,写帧之前在途应是 0,实际 %d", got)
		}
		return errors.New("连接已断")
	}
	t.Cleanup(func() { dispatchWrite = nil })

	if _, err := r.dispatcher().Deliver(r.agents.Conn("rb-nostore"), task); !errors.Is(err, errTaskNotWritten) {
		t.Fatalf("没写出去应带「没写出去」的标记,实际 %v", err)
	}
	if got := r.agents.InFlight("rb-nostore"); got != 0 {
		t.Errorf("没开持久化,写失败之后在途应仍是 0:实际 %d", got)
	}
}

// TestASecondResultForTheSameTaskCountsOnce 同一条任务的第二个结果(Agent 重发 / 重复投递后的第二次执行):
// 任务已经是终态,什么都不改——完成指标只记一次、在途不再减、状态不变。
// (第二个结果覆盖不覆盖第一个、失败的结果要不要再通知一次,是 PR 3 的事;这里只钉「只记一次」。)
func TestASecondResultForTheSameTaskCountsOnce(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	before := lcMetric("tasks_completed")
	a := lcOnline(t, srv, r, "dup-done", func(string) {})
	submitBacklogTask(t, r, s, "dup-done", "dup-result")
	waitInFlight(t, r, "dup-done", 1, "下发之后")
	a.result("dup-result")
	waitBacklog(t, "第一条结果没有落盘", 3*time.Second, func() bool { st, _ := taskStatus(s, "dup-result"); return st == StatusCompleted })
	waitInFlight(t, r, "dup-done", 0, "第一条结果之后")

	a.result("dup-result")
	time.Sleep(300 * time.Millisecond)

	if got := lcMetric("tasks_completed") - before; got != 1 {
		t.Errorf("重复的结果只记一次:完成指标应 +1,实际 +%d", got)
	}
	if got := r.agents.InFlight("dup-done"); got != 0 {
		t.Errorf("重复的结果不该再动在途:应为 0,实际 %d", got)
	}
	if st, _ := taskStatus(s, "dup-result"); st != StatusCompleted {
		t.Errorf("重复的结果不该改动任务状态:实际 %s", st)
	}
}
