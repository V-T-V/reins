package main

// 任务的生命周期(2026-12-30 Relay 架构优化 PR 2 建立,PR 3 把结果 / 取消 / 认领换成原子操作):持久化的任务状态只在这个文件里改。
//
// 每个方法做一次状态转换、回一个 Transition——转换前后的状态、这次调用有没有真的改了存储、
// 转换后的投递次数,以及在途计数该加多少(InFlightDelta)。在途计数的增减只按这个数来:此前
// 「这次转换成没成、要不要减」散在投递 / 拒收 / 取消 / 回收 / 结果五处各判各的,写失败的回退
// 连状态都不看就减。
//
// 状态机(proto 的 Status* 常量;终态不可再变):
//
//	pending      ──占坑(AcquireDispatch)──▶ dispatched ──ACK──▶ acknowledged
//	pending ──迟到的 ACK──▶ acknowledged                              (帧到了、投递却被回退了:在途补回来)
//	dispatched / acknowledged / pending ──结果(Complete / Fail)──▶ completed / failed
//	不在终态 ──取消(Cancel)──▶ cancelled        pending ──▶ cancelled(排队作废 CancelQueued)
//	dispatched ──帧没写出去(RollbackDispatch)──▶ pending
//	dispatched / acknowledged ──Agent 拒收(Reject)──▶ pending   (拒收退回这次记的次数)
//	dispatched / acknowledged ──超时回收(Reap)──▶ pending
//	已在终态的任务收到结果:状态不动;结果只在它还没有结果时落(取消之后才回来的输出留得住)
//
// 这里只管存储与计数,不做网络、通知、审计——那些在调用方按 Transition 的结果做,不夹在存储操作前后。
// 没开持久化(存储为 nil)时:创建不落盘、占坑不计次数不计在途、其余转换都是空操作。
//
// 写:结果 / 取消 / 认领各是一个写事务(存储的 RecordResult / CancelTask / MarkAcknowledged),「转换之前的状态」
// 由存储在同一事务里报出来——在途该不该动只看它,不拿进门时读到的记录当准(那可能已经过时)。
//
// 读:模块不重复读。调用方在校验归属 / 投递前检查时已经读到的记录(*StoredTask)直接交给模块——任务记录里
// 带着整段脚本,bbolt 这头每读一次就是一次整条 JSON 解码。模块自己读的只有两处:占坑失败时(看它当下的状态,
// 分清「在路上」与「终态 / 没有记录」)、写失败回退时(转换前的状态与租户)、回收时(reaper 手里是列任务时的
// 快照,在途只按它当下的状态减)。
//
// 范围:投递 / 回退 / ACK / 拒收 / 回收 / 结果 / 取消 / 启动恢复 / Relay 自己判失败的两处、以及建记录,都从这里走。
// 所有会产生任务的入口(POST /api/tasks / 流式 / 同步与异步批量 / power / DAG / cron / 脚本库 / 自更新)把请求、
// 租户、提交者、入口装进 Submission 交给 Create,创建规则只有 createTaskRecord 一份;DAG 投不出去的任务经 FailPending
// 落成结果(2026-12-31 Relay 架构优化 PR 6)。开着持久化时,Relay 里会写任务记录的只有这个文件——调度器自己拿着
// 存储,建的也是 createTaskRecord 那一份。
// 「投递时存储里没有记录」的调用方没有了:开了持久化,Deliver 先拒(task_delivery.go);没开持久化的 Relay 不经过存储。
// 存储里没有记录 / 记录读不出来时:占坑报错、回退什么都不改,在途都不动(2027-01-01 PR 7)——原先「也算占到、只记在途」
// 与「把在途减回去」的两个分支是给「帧写出去之后补记录」的调用方留的,已删。

import (
	"errors"
	"time"

	"github.com/V-T-V/reins/proto"
)

// Transition 一次状态转换的结果。
type Transition struct {
	TaskID  string
	AgentID string
	Tenant  string
	From    string // 转换前的状态(结果 / 取消 / 认领:存储在写事务里报出来的);存储里没有这条任务时为空
	To      string // 转换后的状态;没改成时等于 From
	Changed bool   // 这次调用有没有真的改了存储
	Attempt int    // 转换后的投递次数(没改时是原来的)
	// ResultSaved 这次调用有没有把结果落下去。任务已在终态时结果照落(取消之后 Agent 才回来的输出留得住),
	// 但只在它还没有结果时——第二个结果不覆盖第一个。
	ResultSaved bool
	// InFlightDelta 在途计数该加多少:-1 / 0 / +1。pending → dispatched 是 +1;在途任务离场
	// (结果 / 取消 / 拒收 / 回收 / 写失败回退)是 -1;没改、或者本来就不在途的是 0;
	// 迟到的 ACK(转换前是 pending)把它确实在跑的那一个补回来,是 +1。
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

// lifecycleHost 生命周期模块对 Relay 的依赖:只有任务存储(只列它真用到的;2027-01-01 下一轮 P2:依赖收窄)。
// 存储每次经 taskStore() 现取,不缓存。
type lifecycleHost interface {
	taskStore() TaskStore
}

// taskLifecycle 生命周期模块。值类型、零值可用:测试里有直接拿字面量构造的 Relay。
type taskLifecycle struct{ r lifecycleHost }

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

// snapshot 按调用方交来的记录起一份 Transition:From 与 To 先都是原样——没改成之前「转换后」就是它;
// 次数与租户也取记录里的。记录为空(存储里没有这条任务)时只留任务号与 Agent。
func snapshot(cur *StoredTask, taskID, agentID string) Transition {
	tr := Transition{TaskID: taskID, AgentID: agentID}
	if cur != nil {
		if tr.TaskID == "" {
			tr.TaskID = cur.Request.TaskID
		}
		if tr.AgentID == "" {
			tr.AgentID = cur.Request.AgentID
		}
		tr.From, tr.To, tr.Attempt, tr.Tenant = cur.Status, cur.Status, cur.Attempt, cur.Tenant
	}
	return tr
}

// current 模块自己读任务当下的样子(存储里没有时 nil)。
func (l taskLifecycle) current(taskID string) *StoredTask {
	cur, _ := l.r.taskStore().GetTask(taskID)
	return cur
}

// Create 新建任务记录:pending、0 次、创建 / 更新时间为现在。同 ID 已存在返回 taskstore.ErrTaskExists、什么都不改。
// 没开持久化:不落盘,回 Changed=false、err=nil——要不要如实拒绝由调用方定。
//
// 所有会产生任务的入口(POST /api/tasks / 流式 / 批量 / DAG / power / cron / 脚本库 / 自更新)都从这里建记录,
// 创建规则只有 createTaskRecord 这一份(2026-12-31 Relay 架构优化 PR 6;接线守卫:task_producer_wiring_test.go)。
func (l taskLifecycle) Create(sub Submission) (Transition, error) {
	tr := Transition{TaskID: sub.Request.TaskID, AgentID: sub.Request.AgentID, Tenant: sub.Tenant, To: StatusPending}
	if l.r.taskStore() == nil {
		return tr, nil
	}
	changed, err := createTaskRecord(l.r.taskStore(), sub)
	tr.Changed = changed
	return tr, err
}

// createTaskRecord 创建规则的唯一一份:往存储里建一条 pending、0 次、时间戳为现在的记录,带上提交者与租户;
// 同 ID 已存在返回 taskstore.ErrTaskExists、什么都不改。调度器自己拿着存储、不经 Relay,也调它。
func createTaskRecord(st TaskStore, sub Submission) (bool, error) {
	now := time.Now().UnixMilli()
	if err := st.CreateTask(StoredTask{
		Request: sub.Request, Status: StatusPending, CreatedAt: now, UpdatedAt: now,
		Submitted: sub.Operator, Tenant: sub.Tenant,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// AcquireDispatch 投递前占坑:pending → dispatched、次数 +1、在途 +1(在途要在帧写出去之前加:
// Agent 拒收 / 回结果可以快到赶在写帧的收尾之前,先减后加的话减的那一下被钳在 0)。
//
// cur 是调用方投递前检查(租户闸 / 大小 / 次数)时读到的记录。开着持久化时 Deliver 先拒「不在存储里」的任务(2026-12-31 PR 6),
// 所以带存储走到这里的 cur 一定有记录;传 nil 只剩测试与没开持久化两条路。
//
//   - 占到了:Changed、To=dispatched、InFlightDelta=+1;
//   - 已在路上(dispatched / acknowledged):别的路径抢先投了,Changed=false,回 errTaskAlreadyDispatched——
//     调用方当作投递成功(报错的话 POST /api/tasks 会回 502,任务其实在跑);
//   - 终态 / 存储里没有这条记录 / 记录读不出来:Changed=false,带存储的错误,在途不动
//     (存储里没有记录也算占到、只记在途——那一条是给「帧写出去之后补记录」的调用方留的,2027-01-01 PR 7 删);
//   - 没开持久化:不计次数不计在途,Changed=true(照旧允许投递)。
func (l taskLifecycle) AcquireDispatch(cur *StoredTask, task proto.TaskRequest) (Transition, error) {
	tr := snapshot(cur, task.TaskID, task.AgentID)
	if l.r.taskStore() == nil {
		tr.To, tr.Changed = StatusDispatched, true
		return tr, nil
	}
	if err := l.r.taskStore().CASDispatchToPending(task.TaskID); err != nil {
		// 没占到:看它当下的状态——在路上不算失败,终态 / 没有记录才是(GetTask 对不存在的任务回 nil、nil)
		if now, gerr := l.r.taskStore().GetTask(task.TaskID); gerr == nil && now != nil && inFlightStatus(now.Status) {
			tr.From, tr.To = now.Status, now.Status
			return tr, errTaskAlreadyDispatched
		}
		return tr, err
	}
	tr.To, tr.Changed, tr.InFlightDelta = StatusDispatched, true, 1
	tr.Attempt++ // 占坑记的一次
	return tr, nil
}

// RollbackDispatch 帧没写出去:这次投递不算——还在 dispatched 的退回 pending(次数不退:那一次确实记了)、
// 在途减回去。任务已经被 Agent 认领(ACK)、已经出了结果、或者已被别的路径回退 / 取消:什么都不改、在途不动——
// 帧其实到了,Agent 已经在跑的任务拖回 pending 会再投一次、重复执行;结果那次已经减过的在途再减会算少。
// 存储里已经没有这条记录:同样什么都不改、在途不动。
// 只在 Deliver 的写失败路径上调用(占坑一定刚发生过)。
func (l taskLifecycle) RollbackDispatch(task proto.TaskRequest) Transition {
	tr := Transition{TaskID: task.TaskID, AgentID: task.AgentID}
	if l.r.taskStore() == nil {
		return tr // 没开持久化:占坑时没计在途,没什么可退
	}
	tr = snapshot(l.current(task.TaskID), task.TaskID, task.AgentID)
	if done, err := l.r.taskStore().RollbackDispatch(task.TaskID); err == nil && done {
		tr.To, tr.Changed, tr.InFlightDelta = StatusPending, true, -1
	}
	return tr
}

// Acknowledge Agent 认领:→ acknowledged。cur 是归属校验时读到的记录。终态不动(防取消之后被 ACK 改回),报错。
//
// 在途:平常的认领(dispatched → acknowledged)不动。转换前是 pending 的——帧其实到了、Relay 这头却报了写失败
// (投递被回退成 pending、在途减了回去),ACK 随后才到——任务确实在跑,把减掉的那一下补回来(+1)。
func (l taskLifecycle) Acknowledge(agentID string, cur *StoredTask) (Transition, error) {
	tr := snapshot(cur, "", agentID)
	if l.r.taskStore() == nil || cur == nil {
		return tr, nil
	}
	prev, changed, err := l.r.taskStore().MarkAcknowledged(cur.Request.TaskID)
	tr.From = prev
	if err != nil || !changed {
		return tr, err
	}
	tr.To, tr.Changed = StatusAcknowledged, true
	if prev == StatusPending {
		tr.InFlightDelta = 1 // 回退时减掉的那个位置:它其实在跑
	}
	return tr, nil
}

// Reject Agent 拒收(工作池满):→ pending,退回这次记的次数,在途 −1。已经是 pending 的(重复的拒收帧 / 已被
// 回收)不动;终态不动、报错。拒收是背压不是投递失败——次数不退的话,等空位的任务重投几次就被判成 poison。
func (l taskLifecycle) Reject(agentID string, cur *StoredTask) (Transition, error) {
	tr := snapshot(cur, "", agentID)
	if l.r.taskStore() == nil || cur == nil {
		return tr, nil
	}
	moved, err := l.r.taskStore().NackToPending(cur.Request.TaskID)
	if err != nil || !moved {
		return tr, err
	}
	tr.To, tr.Changed, tr.InFlightDelta = StatusPending, true, -1
	if tr.Attempt > 0 {
		tr.Attempt-- // 拒收退回这次记的次数(存储在同一个事务里退的)
	}
	return tr, nil
}

// Reap 超时回收:在途任务 → pending,在途 −1。终态不动(防「Agent 已回结果、reaper 又拿旧快照回退」重复执行),带存储的错误。
//
// listed 是 reaper 列任务时拿到的快照。只回收「列任务之后没被动过」的:判断与回退在存储的同一个事务里
// (ReapIfStale:状态还是列出来的那个、更新时间没变)。列完之后被拒收 / 被别的路径回收 / 又投出去 / 已认领的不碰——
// Changed=false、在途不动;这时 From / To 是它当下的样子(调用方只看 Changed 与 err)。
//
// 修前(2027-01-01 下一轮第二批)是两步:先读当前状态(在途按它算),再回退——两步之间任务被拒收的话,回退对排队中的
// 任务照样「成功」(只刷新时间),在途却按读到的旧状态再减一次;回收之后 reaper 还会补投,把刚被拒收的又投出去、
// 把被拒收之后刚投出去的拖回排队再投一次。
func (l taskLifecycle) Reap(listed StoredTask) (Transition, error) {
	id := listed.Request.TaskID
	tr := Transition{TaskID: id, AgentID: listed.Request.AgentID}
	if l.r.taskStore() == nil {
		return tr, nil
	}
	moved, err := l.r.taskStore().ReapIfStale(id, listed.Status, listed.UpdatedAt)
	if !moved {
		if cur := l.current(id); cur != nil {
			tr = snapshot(cur, id, listed.Request.AgentID) // 没动:转换前后都是它当下的样子(快照可能已经过时)
		} else {
			tr = snapshot(&listed, id, listed.Request.AgentID)
		}
		return tr, err
	}
	tr = snapshot(&listed, id, listed.Request.AgentID)
	tr.To, tr.Changed = StatusPending, true
	if inFlightStatus(tr.From) {
		tr.InFlightDelta = -1
	}
	return tr, nil
}

// finish Agent 回结果:一个写事务里落结果 + 在途任务 → completed / failed,在途 −1(2026-12-30 Relay 架构优化 PR 3:
// 修前是 SaveResult + UpdateTaskStatus 两步,第二个结果覆盖第一个)。
//
//   - 任务不在终态:落结果、转终态——Changed;转换之前在途的才减在途(已被回收回 pending 的任务收到迟到的结果,
//     照常记成终态——它确实执行了——但不在途、计数不动);
//   - 任务已在终态:状态不动、不算这次转换(已被取消的保持 cancelled、已完成的不被覆盖);结果只在它还没有结果时落
//     (ResultSaved——取消之后 Agent 才回来的输出留得住),已有的不覆盖;
//   - 存储报错:什么都不算——调用方不得把它当成「结果到了」对外说(没写成就是没写成,任务留在原状态等 reaper 回收重投)。
func (l taskLifecycle) finish(agentID string, cur *StoredTask, res proto.TaskResult, status string) (Transition, error) {
	tr := snapshot(cur, "", agentID)
	if l.r.taskStore() == nil || cur == nil {
		return tr, nil
	}
	out, err := l.r.taskStore().RecordResult(cur.Request.TaskID, res, status)
	tr.From = out.Prev
	if err != nil {
		return tr, err
	}
	tr.ResultSaved = out.ResultSaved
	if !out.Changed {
		return tr, nil // To 留着原样:这次没改状态
	}
	tr.To, tr.Changed = status, true
	if inFlightStatus(out.Prev) {
		tr.InFlightDelta = -1
	}
	return tr, nil
}

// Complete 成功的结果 → completed。
func (l taskLifecycle) Complete(agentID string, cur *StoredTask, res proto.TaskResult) (Transition, error) {
	return l.finish(agentID, cur, res, StatusCompleted)
}

// Fail 失败的结果 → failed。
func (l taskLifecycle) Fail(agentID string, cur *StoredTask, res proto.TaskResult) (Transition, error) {
	return l.finish(agentID, cur, res, StatusFailed)
}

// FailPending Relay 自己判失败(投递前的兜底:任务体过大 / 投递次数用尽)——排队中的任务直接转 failed,
// 一个写事务里落结果 + 改状态(2026-12-31 Relay 架构优化 PR 4)。
//
// 只动还在排队中的。判失败依据的是投递之前读到的那一眼(cur),判的时候任务可能刚被别的路径投出去——Agent 手上在跑;
// 修前这里走 Fail,把它一并判成失败:在途减掉、落一条假结果,Agent 之后送回的真结果只落库、不再计指标 / 批次 / webhook。
// 在路上的 / 已终态的都不碰——Changed=false、结果也不落。在途不动:排队中的任务不在途,改完也不在。
// 存储报错:什么都不算(带 err)——调用方不得把它当成「已判失败」对外说。
func (l taskLifecycle) FailPending(cur *StoredTask, res proto.TaskResult) (Transition, error) {
	tr := snapshot(cur, "", "")
	if l.r.taskStore() == nil || cur == nil {
		return tr, nil
	}
	out, err := l.r.taskStore().FailPending(res.TaskID, res)
	tr.From = out.Prev
	if err != nil {
		return tr, err
	}
	tr.ResultSaved = out.ResultSaved
	if !out.Changed {
		tr.From, tr.To = out.Prev, out.Prev // 没改:转换前后都是写事务报出来的当下状态(cur 可能已经过时)
		return tr, nil
	}
	tr.To, tr.Changed = StatusFailed, true
	return tr, nil
}

// Recover Relay 启动时恢复:重启前停在 dispatched(未 ACK)的任务退回 pending,等 Agent 重连后补投。
// 次数不动(它们确实投过);更新时间也保留(补投的先后与重启前一致);acknowledged 的不归这里(重投会重复执行)。
// 进程内存里的在途计数在重启后本来就是空的,所以不动计数。
func (l taskLifecycle) Recover(t StoredTask) error {
	if l.r.taskStore() == nil {
		return nil
	}
	t.Status = StatusPending
	return l.r.taskStore().SaveTask(t)
}

// CancelQueued 排队中(pending)的任务由 Relay 直接作废:→ cancelled,在途不变(没投出去过)。
// 已经投出去或已是终态:什么都不改。cur 是调用方校验归属 / 列排队任务时拿到的记录:成没成只看
// CancelIfPending 的返回值(它和投递抢同一个前置状态),记录只用来看转换前的样子。
func (l taskLifecycle) CancelQueued(cur *StoredTask) (Transition, error) {
	tr := snapshot(cur, "", "")
	if l.r.taskStore() == nil || cur == nil {
		return tr, nil
	}
	done, err := l.r.taskStore().CancelIfPending(cur.Request.TaskID)
	if err != nil || !done {
		return tr, err
	}
	tr.From, tr.To, tr.Changed = StatusPending, StatusCancelled, true // 成了就一定是 pending → cancelled
	return tr, nil
}

// Cancel 取消一条任务(取消帧已经转发给 Agent 之后):不在终态的 → cancelled;转换之前在途的在途 −1。
// 已经是终态(结果抢在前面)的什么都不改、在途不动——From 带着它当下的状态,调用方照实回给用户。
// cur 是取消入口校验归属时读到的记录(只用来看租户与次数);成没成、转换之前是什么状态以写事务报出来的为准——
// 取消帧写出去要等 Agent 那头的这一步,这中间任务可能已经离场。
func (l taskLifecycle) Cancel(cur *StoredTask) (Transition, error) {
	tr := snapshot(cur, "", "")
	if l.r.taskStore() == nil || cur == nil {
		return tr, nil
	}
	prev, changed, err := l.r.taskStore().CancelTask(cur.Request.TaskID)
	tr.From = prev
	if err != nil || !changed {
		return tr, err
	}
	tr.To, tr.Changed = StatusCancelled, true
	if inFlightStatus(prev) {
		tr.InFlightDelta = -1
	}
	return tr, nil
}
