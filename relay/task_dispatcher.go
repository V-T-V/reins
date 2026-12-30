package main

// 把 pending 的任务送到 Agent 的各条路径:直接下发(dispatchTask)、Agent 上线时全量补投、
// 被拒之后的补投(pumpPending)与退避探测重试。凭据与退避状态在 task_backlog.go。

import (
	"errors"
	"log"

	"github.com/V-T-V/reins/proto"
)

// dispatchTask 把任务封装为 Envelope 并转发给 Agent,更新持久化状态为 dispatched。
func (r *Relay) dispatchTask(conn *wsConn, task proto.TaskRequest) error {
	_, err := r.deliverTask(conn, task)
	return err
}

// dispatchPendingTasks 在 Agent 上线时调用:找出该 Agent 的 pending 任务并全部投递。
// 上线这一次不受凭据限制(修前只有这一条补投途径);超出的会被 Agent 拒收,之后由 backlog 调度——
// 见 task_backlog.go。
func (r *Relay) dispatchPendingTasks(agentID string) {
	if r.store == nil {
		return
	}
	conn := r.agents.Conn(agentID)
	if conn == nil {
		return
	}
	for _, t := range r.pendingTasksFor(agentID) {
		if err := r.dispatchTask(conn, t.Request); err != nil {
			// M5 修复：补投失败用 continue 而非 break，
			// 避免尾部任务在 Agent 频繁闪断时长期饥饿
			log.Printf("[task] 补投 task=%s 失败(跳过，继续下一个): %v", t.Request.TaskID, err)
			continue
		}
	}
}

// inFlightStatus 任务算不算在途:发出去了、还没结束。
func inFlightStatus(status string) bool {
	return status == StatusDispatched || status == StatusAcknowledged
}

// pendingTasksFor 某 Agent 名下 pending 的任务。
func (r *Relay) pendingTasksFor(agentID string) []StoredTask {
	if r.store == nil {
		return nil
	}
	pending, err := r.store.ListTasksByStatus(StatusPending)
	if err != nil {
		log.Printf("[task] 查询 pending 任务失败: %v", err)
		return nil
	}
	var mine []StoredTask
	for _, t := range pending {
		if t.Request.AgentID == agentID {
			mine = append(mine, t)
		}
	}
	return mine
}

// taskPassesGate 租户中央闸的判据:租户任务只经同租户连接投递;admin 域(没有租户)的任务不受限。
// 下发前的检查(deliverTask)与补投挑任务(pumpPending)共用这一条——写两份的话,滤掉的和放行的会对不上。
func taskPassesGate(t StoredTask, conn *wsConn) bool {
	return t.Tenant == "" || (conn != nil && conn.tenant == t.Tenant)
}

// undoDispatch 帧没写出去:这次投递不算。回退与在途都按生命周期模块的结果来——只回退还在 dispatched 的任务
// (在途是在写帧之前加的,跟着减回去);任务已被 Agent 认领 / 已出结果 / 已被别的路径回退的什么都不动。
func (r *Relay) undoDispatch(task proto.TaskRequest) {
	r.applyInFlight(r.lifecycle().RollbackDispatch(task))
}

// pumpPending 给被拒的 Agent 补投 pending 的任务:有凭据才投,一个凭据投一个。
//   - 租户与这条连接不符的任务(Agent 被改绑之后旧租户留下的)过不了中央闸:挑任务时就滤掉,
//     不占凭据、也不拿它反复地试;滤完没有要补的就退出被拒状态——否则它永远挡在队首;
//   - 帧没写出去(连接不行了):停下等重连,退避探测兜底(连接没断干净、也不重连的情况);
//   - 别的失败(超过最大投递次数 / 已终态):这一条不再挡后面的,凭据还回去;
//   - 输给了并发的另一条投递路径(结果触发的补投 / 探测 / 取消处理):凭据没花出去,还回去接着看下一个。
//
// 并发安全:deliverTask 里的 CAS 只放一个调用方投同一条任务。
func (r *Relay) pumpPending(agentID string) {
	if r.store == nil {
		return
	}
	conn := r.agents.Conn(agentID)
	if conn == nil {
		return // 离线:等它重连时 dispatchPendingTasks
	}
	var mine []StoredTask
	for _, t := range r.pendingTasksFor(agentID) {
		if !taskPassesGate(t, conn) {
			continue
		}
		mine = append(mine, t)
	}
	if len(mine) == 0 {
		r.backlog.settle(agentID)
		return
	}
	for _, t := range mine {
		if !r.backlog.take(agentID) {
			return
		}
		delivered, err := r.deliverTask(conn, t.Request)
		if err == nil {
			if !delivered {
				r.backlog.giveBack(agentID)
			}
			continue
		}
		if errors.Is(err, errTaskNotWritten) {
			log.Printf("[task] 补投 task=%s 没写出去,先停: %v", t.Request.TaskID, err)
			r.backlog.poolFull(agentID, func() { r.retryPending(agentID) })
			return
		}
		r.backlog.giveBack(agentID)
	}
}

// pumpIfRefused 只有被拒状态的 Agent 才需要别人替它补投(平时任务在提交路径上直接下发)。
func (r *Relay) pumpIfRefused(agentID string) {
	if r.backlog.isRefused(agentID) {
		r.pumpPending(agentID)
	}
}

// retryPending 探测到点了:按一个凭据补投。
func (r *Relay) retryPending(agentID string) {
	r.backlog.probe(agentID)
	r.pumpPending(agentID)
}
