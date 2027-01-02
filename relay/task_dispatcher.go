package main

// 投递模块(taskDispatcher,2026-12-31 Relay 架构优化 PR 4):把任务送到 Agent 的唯一出口。
// 投递原语(Deliver,task_delivery.go)与各条投递路径的编排都在这里——直接下发、Agent 上线时全量补投(OnConnect)、
// 被拒之后的补投(Pump / PumpIfRefused / SlotFreed / Refused)、退避探测(Probe)、reaper 重投(Redispatch)。
// 别的文件(提交入口 / 批量 / DAG / cron / 脚本库 / 流式 / 自更新 / 回帧处理)只调这里的方法,不碰投递原语、
// 也不自己往连接里写任务帧——边界守卫见 task_dispatcher_wiring_test.go。凭据与退避状态在 task_backlog.go。

import (
	"errors"
	"log"

	"github.com/V-T-V/reins/proto"
)

// dispatchHost 投递模块(各条路径的编排 + 投递原语 Deliver)对 Relay 的依赖——只列它真用到的。
// 此前模块里是整个 *Relay,用没用到靠自觉;收窄成接口之后伸手法是编译期就拦住的(2027-01-01 下一轮 P2)。
// 存储每次经 taskStore() 现取:WithStore 可能在 NewRelay 之后才调,不缓存。
type dispatchHost interface {
	taskStore() TaskStore
	agentRegistry() *Registry
	backlogTable() *backlogTable
	auditLog() *AuditLog
	lifecycle() taskLifecycle
	applyInFlight(tr Transition)
	failOversizedTask(task proto.TaskRequest, size int) (Transition, error)
}

// taskDispatcher 投递模块。值类型、零值可用:测试里有直接拿字面量构造的 Relay。
type taskDispatcher struct{ r dispatchHost }

// dispatcher 每次按 Relay 当下的存储算,不缓存(WithStore 可能在 NewRelay 之后才调)。
func (r *Relay) dispatcher() taskDispatcher { return taskDispatcher{r} }

// OnConnect 在 Agent 上线时调用:找出该 Agent 的 pending 任务并全部投递。
// 上线这一次不受凭据限制(修前只有这一条补投途径);超出的会被 Agent 拒收,之后由 backlog 调度——
// 见 task_backlog.go。
func (d taskDispatcher) OnConnect(agentID string) {
	r := d.r
	if r.taskStore() == nil {
		return
	}
	conn := r.agentRegistry().Conn(agentID)
	if conn == nil {
		return
	}
	for _, t := range d.pendingTasksFor(agentID) {
		if _, err := d.Deliver(conn, t.Request); err != nil {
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

// pendingTasksFor 某 Agent 名下 pending 的任务:存储按「排队中」的按 Agent 索引只读这个 Agent 的那几条
// (2027-01-01 下一轮 P1 第二项;此前把全部 pending 读出来再筛自己的,队列 1 万条时每次约 55 毫秒)。
func (d taskDispatcher) pendingTasksFor(agentID string) []StoredTask {
	r := d.r
	if r.taskStore() == nil {
		return nil
	}
	mine, err := r.taskStore().PendingTasksForAgent(agentID)
	if err != nil {
		log.Printf("[task] 查询 %s 的 pending 任务失败: %v", agentID, err)
		return nil
	}
	return mine
}

// taskPassesGate 租户中央闸的判据:租户任务只经同租户连接投递;admin 域(没有租户)的任务不受限。
// 下发前的检查(Deliver)与补投挑任务(Pump)共用这一条——写两份的话,滤掉的和放行的会对不上。
func taskPassesGate(t StoredTask, conn *wsConn) bool {
	return t.Tenant == "" || (conn != nil && conn.tenant == t.Tenant)
}

// Pump 给被拒的 Agent 补投 pending 的任务:有凭据才投,一个凭据投一个。
//   - 租户与这条连接不符的任务(Agent 被改绑之后旧租户留下的)过不了中央闸:挑任务时就滤掉,
//     不占凭据、也不拿它反复地试;滤完没有要补的就退出被拒状态——否则它永远挡在队首;
//   - 帧没写出去(连接不行了):停下等重连,退避探测兜底(连接没断干净、也不重连的情况);
//   - 别的失败(超过最大投递次数 / 已终态):这一条不再挡后面的,凭据还回去;
//   - 输给了并发的另一条投递路径(结果触发的补投 / 探测 / 取消处理):凭据没花出去,还回去接着看下一个。
//
// 并发安全:Deliver 里的 CAS 只放一个调用方投同一条任务。
func (d taskDispatcher) Pump(agentID string) {
	r := d.r
	if r.taskStore() == nil {
		return
	}
	conn := r.agentRegistry().Conn(agentID)
	if conn == nil {
		return // 离线:等它重连时 OnConnect
	}
	var mine []StoredTask
	for _, t := range d.pendingTasksFor(agentID) {
		if !taskPassesGate(t, conn) {
			continue
		}
		mine = append(mine, t)
	}
	if len(mine) == 0 {
		r.backlogTable().settle(agentID)
		return
	}
	for _, t := range mine {
		if !r.backlogTable().take(agentID) {
			return
		}
		delivered, err := d.Deliver(conn, t.Request)
		if err == nil {
			if !delivered {
				r.backlogTable().giveBack(agentID)
			}
			continue
		}
		if errors.Is(err, errTaskNotWritten) {
			log.Printf("[task] 补投 task=%s 没写出去,先停: %v", t.Request.TaskID, err)
			r.backlogTable().poolFull(agentID, func() { d.Probe(agentID) })
			return
		}
		r.backlogTable().giveBack(agentID)
	}
}

// PumpIfRefused 只有被拒状态的 Agent 才需要别人替它补投(平时任务在提交路径上直接下发)。
func (d taskDispatcher) PumpIfRefused(agentID string) {
	if d.r.backlogTable().isRefused(agentID) {
		d.Pump(agentID)
	}
}

// Probe 探测到点了:按一个凭据补投。
func (d taskDispatcher) Probe(agentID string) {
	d.r.backlogTable().probe(agentID)
	d.Pump(agentID)
}

// Refused Agent 刚说了池满(task_nack 回帧处理完之后):进入被拒状态、过一阵探测,再看一眼有没有能补投的。
func (d taskDispatcher) Refused(agentID string) {
	d.r.backlogTable().poolFull(agentID, func() { d.Probe(agentID) })
	d.Pump(agentID)
}

// SlotFreed Agent 结束了一个任务(结果 / 取消):空出来的位置留给被拒的任务。
func (d taskDispatcher) SlotFreed(agentID string) {
	d.r.backlogTable().slotFreed(agentID)
	d.PumpIfRefused(agentID)
}

// Redispatch reaper 刚把一条任务回退成 pending:目标 Agent 在线就立刻补投。
func (d taskDispatcher) Redispatch(t StoredTask) {
	r := d.r
	conn := r.agentRegistry().Conn(t.Request.AgentID)
	if conn == nil {
		return // Agent 离线，等上线后 OnConnect 补投
	}
	if _, err := d.Deliver(conn, t.Request); err != nil {
		log.Printf("[reaper] 立即补投 task=%s 失败(等 Agent 重连): %v", t.Request.TaskID, err)
	}
}
