package main

// 任务的生命周期(2026-12-30 Relay 架构优化 PR 2):持久化的任务状态只在这个文件里改。
//
// 每个方法做一次状态转换、回一个 Transition——转换前后的状态、这次调用有没有真的改了存储、
// 转换后的投递次数,以及在途计数该加多少(InFlightDelta)。在途计数的增减只按这个数来:此前
// 「这次转换成没成、要不要减」散在投递 / 拒收 / 取消 / 回收 / 结果五处各判各的,写失败的回退
// 连状态都不看就减。
//
// 状态机(proto 的 Status* 常量;终态不可再变):
//
//	pending      ──占坑(AcquireDispatch)──▶ dispatched ──ACK──▶ acknowledged
//	dispatched / acknowledged ──结果(Complete / Fail)──▶ completed / failed
//	dispatched / acknowledged ──取消(Cancel)──▶ cancelled      pending ──▶ cancelled
//	dispatched ──帧没写出去(RollbackDispatch)──▶ pending
//	dispatched / acknowledged ──Agent 拒收(Reject)──▶ pending   (拒收退回这次记的次数)
//	dispatched / acknowledged ──超时回收(Reap)──▶ pending
//
// 这里只管存储与计数,不做网络、通知、审计——那些在调用方按 Transition 的结果做,不夹在存储操作前后。
// 没开持久化(r.store == nil)时:创建不落盘、占坑不计次数不计在途、其余转换都是空操作。
//
// 范围(如实):投递 / 回退 / ACK / 拒收 / 回收 / 结果 / 取消 / 启动恢复 / Relay 自己判失败的两处都从这里走;
// 「建记录」目前只有单发与同步批量两个入口从 Create 走,其余会产生任务的入口(异步批量 / power / DAG / cron /
// 脚本库 / 流式 / 自更新)还是直接调 store.CreateTask,DAG 投递失败时也还是直接改 failed——它们在 PR 6 接入。
// 不经持久化的调用方在帧写出去之后补记录(task_delivery.go 的 SaveTask)也还在外面。

import (
	"errors"
	"log"
	"time"

	"github.com/V-T-V/reins/proto"
)

// Transition 一次状态转换的结果。
type Transition struct {
	TaskID  string
	AgentID string
	Tenant  string
	From    string // 转换前的状态;存储里没有这条任务时为空
	To      string // 转换后的状态;没改成时等于 From
	Changed bool   // 这次调用有没有真的改了存储
	Attempt int    // 转换后的投递次数(没改时是原来的)
	// InFlightDelta 在途计数该加多少:-1 / 0 / +1。pending → dispatched 是 +1;在途任务离场
	// (结果 / 取消 / 拒收 / 回收 / 写失败回退)是 -1;没改、或者本来就不在途的是 0。
	InFlightDelta int
}

// Submission 一次任务提交:请求体 + 是谁、以什么身份、从哪个入口提交的。所有会产生任务的入口都从这里建记录,
// 创建规则只有一份(pending、0 次、时间戳、提交者与租户、同 ID 不覆盖)。
type Submission struct {
	Request  proto.TaskRequest
	Tenant   string // 提交者凭据绑定的租户;admin 域为空
	Operator string // 审计用的提交者标签
	Source   string // 入口(single / batch / power / dag / cron / script / stream / update)
}

// errTaskAlreadyDispatched 占坑时发现任务已经在路上(别的路径抢先投了)——不是失败,调用方当作投递成功。
var errTaskAlreadyDispatched = errors.New("任务已被投递")

// taskLifecycle Relay 上的生命周期模块。值类型、零值可用:测试里有直接拿字面量构造的 Relay。
type taskLifecycle struct{ r *Relay }

// lifecycle 每次按 Relay 当下的存储算,不缓存(WithStore 可能在 NewRelay 之后才调)。
func (r *Relay) lifecycle() taskLifecycle { return taskLifecycle{r} }

// applyInFlight 按 Transition 增减在途计数。动在途计数的地方只有这里。
func (r *Relay) applyInFlight(tr Transition) {
	switch {
	case tr.InFlightDelta > 0:
		r.agents.IncInFlight(tr.AgentID)
	case tr.InFlightDelta < 0:
		r.agents.DecInFlight(tr.AgentID)
	}
}

// see 把任务当下的样子(状态 / 次数 / 租户)记进 Transition:From 与 To 先都是原样——没改成之前「转换后」就是它。
// 存储里没有这条任务时返回 false、什么都不记。
func (l taskLifecycle) see(tr *Transition, taskID string) bool {
	cur, err := l.r.store.GetTask(taskID)
	if err != nil || cur == nil {
		return false
	}
	tr.From, tr.To, tr.Attempt, tr.Tenant = cur.Status, cur.Status, cur.Attempt, cur.Tenant
	return true
}

// Create 新建任务记录:pending、0 次、创建 / 更新时间为现在。同 ID 已存在返回 taskstore.ErrTaskExists、什么都不改。
// 没开持久化:不落盘,回 Changed=false、err=nil——要不要如实拒绝由调用方定。
func (l taskLifecycle) Create(sub Submission) (Transition, error) {
	tr := Transition{TaskID: sub.Request.TaskID, AgentID: sub.Request.AgentID, Tenant: sub.Tenant, To: StatusPending}
	if l.r.store == nil {
		return tr, nil
	}
	now := time.Now().UnixMilli()
	if err := l.r.store.CreateTask(StoredTask{
		Request: sub.Request, Status: StatusPending, CreatedAt: now, UpdatedAt: now,
		Submitted: sub.Operator, Tenant: sub.Tenant,
	}); err != nil {
		return tr, err
	}
	tr.Changed = true
	return tr, nil
}

// AcquireDispatch 投递前占坑:pending → dispatched、次数 +1、在途 +1(在途要在帧写出去之前加:
// Agent 拒收 / 回结果可以快到赶在写帧的收尾之前,先减后加的话减的那一下被钳在 0)。
//
//   - 占到了:Changed、To=dispatched、InFlightDelta=+1。存储里没有这条记录(不经持久化的调用方)也算占到:
//     记录是帧写出去之后才补的;
//   - 已在路上(dispatched / acknowledged):别的路径抢先投了,Changed=false,回 errTaskAlreadyDispatched——
//     调用方当作投递成功(报错的话 POST /api/tasks 会回 502,任务其实在跑);
//   - 终态:Changed=false,带存储的错误;
//   - 没开持久化:不计次数不计在途,Changed=true(照旧允许投递)。
func (l taskLifecycle) AcquireDispatch(task proto.TaskRequest) (Transition, error) {
	tr := Transition{TaskID: task.TaskID, AgentID: task.AgentID}
	if l.r.store == nil {
		tr.To, tr.Changed = StatusDispatched, true
		return tr, nil
	}
	l.see(&tr, task.TaskID)
	if err := l.r.store.CASDispatchToPending(task.TaskID); err != nil {
		if inFlightStatus(tr.From) {
			return tr, errTaskAlreadyDispatched
		}
		return tr, err
	}
	tr.To, tr.Changed, tr.InFlightDelta = StatusDispatched, true, 1
	l.see(&tr, task.TaskID) // 转换后的次数
	tr.To = StatusDispatched
	return tr, nil
}

// RollbackDispatch 帧没写出去:这次投递不算——还在 dispatched 的退回 pending(次数不退:那一次确实记了)、
// 在途减回去。任务已经被 Agent 认领(ACK)、已经出了结果、或者已被别的路径回退 / 取消:什么都不改、在途不动——
// 帧其实到了,Agent 已经在跑的任务拖回 pending 会再投一次、重复执行;结果那次已经减过的在途再减会算少。
// 只在 deliverTask 的写失败路径上调用(占坑一定刚发生过)。
func (l taskLifecycle) RollbackDispatch(task proto.TaskRequest) Transition {
	tr := Transition{TaskID: task.TaskID, AgentID: task.AgentID}
	if l.r.store == nil {
		return tr // 没开持久化:占坑时没计在途,没什么可退
	}
	if !l.see(&tr, task.TaskID) {
		// 没有记录(不经持久化的调用方):占坑时只记了在途——把它减回去
		tr.To, tr.Changed, tr.InFlightDelta = StatusPending, true, -1
		return tr
	}
	if done, err := l.r.store.RollbackDispatch(task.TaskID); err == nil && done {
		tr.To, tr.Changed, tr.InFlightDelta = StatusPending, true, -1
	}
	return tr
}

// Acknowledge Agent 认领:→ acknowledged。终态不动(防取消之后被 ACK 改回);在途不变。
func (l taskLifecycle) Acknowledge(agentID, taskID string) (Transition, error) {
	tr := Transition{TaskID: taskID, AgentID: agentID}
	if l.r.store == nil {
		return tr, nil
	}
	l.see(&tr, taskID)
	if err := l.r.store.UpdateTaskStatus(taskID, StatusAcknowledged); err != nil {
		return tr, err
	}
	tr.To, tr.Changed = StatusAcknowledged, true
	return tr, nil
}

// Reject Agent 拒收(工作池满):→ pending,退回这次记的次数,在途 −1。已经是 pending 的(重复的拒收帧 / 已被
// 回收)不动;终态不动、报错。拒收是背压不是投递失败——次数不退的话,等空位的任务重投几次就被判成 poison。
func (l taskLifecycle) Reject(agentID, taskID string) (Transition, error) {
	tr := Transition{TaskID: taskID, AgentID: agentID}
	if l.r.store == nil {
		return tr, nil
	}
	l.see(&tr, taskID)
	moved, err := l.r.store.NackToPending(taskID)
	if err != nil || !moved {
		return tr, err
	}
	l.see(&tr, taskID) // 退回之后的次数
	tr.To, tr.Changed, tr.InFlightDelta = StatusPending, true, -1
	return tr, nil
}

// Reap 超时回收:在途任务 → pending,在途 −1。终态不动(防「Agent 已回结果、reaper 又拿旧快照回退」重复执行)。
func (l taskLifecycle) Reap(t StoredTask) (Transition, error) {
	tr := Transition{TaskID: t.Request.TaskID, AgentID: t.Request.AgentID, Tenant: t.Tenant}
	if l.r.store == nil {
		return tr, nil
	}
	l.see(&tr, t.Request.TaskID)
	if err := l.r.store.ReapToPending(t.Request.TaskID); err != nil {
		return tr, err
	}
	tr.To, tr.Changed, tr.InFlightDelta = StatusPending, true, -1
	return tr, nil
}

// finish Agent 回结果:落结果 + 在途任务 → completed / failed,在途 −1。
// 终态不动(已被取消的任务保持 cancelled、已完成的不被覆盖);已被回收回 pending 的任务收到迟到的结果,
// 照常记成终态(它确实执行了),但不在途、计数不动。
//
// 这里的「落结果」与「改状态」还是两步(与修前同)。合成一个原子操作、以及取消 / 重复结果 / 存储失败时
// 对外效果怎么取舍(审计 / 通知 / 广播只在真落盘之后做),是 PR 3 的事。
func (l taskLifecycle) finish(agentID, taskID string, res proto.TaskResult, status string) (Transition, error) {
	tr := Transition{TaskID: taskID, AgentID: agentID}
	if l.r.store == nil {
		return tr, nil
	}
	l.see(&tr, taskID)
	_ = l.r.store.SaveResult(taskID, res) // 结果写不写得进去先不管——与修前同;PR 3 把「落结果 + 改状态」合成一个原子操作时再定
	if err := l.r.store.UpdateTaskStatus(taskID, status); err != nil {
		return tr, err
	}
	tr.To, tr.Changed = status, true
	if inFlightStatus(tr.From) {
		tr.InFlightDelta = -1
	}
	return tr, nil
}

// Complete 成功的结果 → completed。
func (l taskLifecycle) Complete(agentID, taskID string, res proto.TaskResult) (Transition, error) {
	return l.finish(agentID, taskID, res, StatusCompleted)
}

// Fail 失败的结果 → failed。
func (l taskLifecycle) Fail(agentID, taskID string, res proto.TaskResult) (Transition, error) {
	return l.finish(agentID, taskID, res, StatusFailed)
}

// mustFail Relay 侧的 Fail:存储报错只记日志、回 Transition 给调用方记账。用于 Relay 自己判失败的两处
// (任务体过大 / 投递次数用尽)——它们本来就丢着这个错误,任务该记的账(指标 / 审计)不因此不做。
func (r *Relay) mustFail(agentID, taskID string, res proto.TaskResult) Transition {
	tr, err := r.lifecycle().Fail(agentID, taskID, res)
	if err != nil {
		log.Printf("[task] task=%s 转 failed 没写成: %v", taskID, err)
	}
	return tr
}

// Recover Relay 启动时恢复:重启前停在 dispatched(未 ACK)的任务退回 pending,等 Agent 重连后补投。
// 次数不动(它们确实投过);更新时间也保留(补投的先后与重启前一致);acknowledged 的不归这里(重投会重复执行)。
// 进程内存里的在途计数在重启后本来就是空的,所以不动计数。
func (l taskLifecycle) Recover(t StoredTask) error {
	if l.r.store == nil {
		return nil
	}
	t.Status = StatusPending
	return l.r.store.SaveTask(t)
}

// CancelQueued 排队中(pending)的任务由 Relay 直接作废:→ cancelled,在途不变(没投出去过)。
// 已经投出去或已是终态:什么都不改。
func (l taskLifecycle) CancelQueued(taskID string) (Transition, error) {
	tr := Transition{TaskID: taskID}
	if l.r.store == nil {
		return tr, nil
	}
	l.see(&tr, taskID)
	done, err := l.r.store.CancelIfPending(taskID)
	if err != nil || !done {
		return tr, err
	}
	tr.To, tr.Changed = StatusCancelled, true
	return tr, nil
}

// Cancel 取消一条在途任务(取消帧已经转发给 Agent 之后):→ cancelled,在途 −1。
// 已经是终态(结果抢在前面)的什么都不改、在途不动——那一头已经减过。
func (l taskLifecycle) Cancel(taskID string) (Transition, error) {
	tr := Transition{TaskID: taskID}
	if l.r.store == nil {
		return tr, nil
	}
	l.see(&tr, taskID)
	if cur, _ := l.r.store.GetTask(taskID); cur != nil {
		tr.AgentID = cur.Request.AgentID
	}
	if err := l.r.store.UpdateTaskStatus(taskID, StatusCancelled); err != nil {
		return tr, err
	}
	tr.To, tr.Changed = StatusCancelled, true
	if inFlightStatus(tr.From) {
		tr.InFlightDelta = -1
	}
	return tr, nil
}
