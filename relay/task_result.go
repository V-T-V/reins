package main

// 结果处理模块(taskResultHandler,2026-12-31 Relay 架构优化 PR 5):Agent 回来的四种任务帧(task_result / task_ack /
// task_nack / task_progress)只在这里处理——归属校验(task_ownership.go)、经生命周期模块提交、提交之后的对外效果。
// 别的文件只调 r.results() 的方法;读回流帧的入口只有 serveAgent 的分发那一处(接线守卫:task_result_wiring_test.go);
// 每种处境下做什么、不做什么见契约表(task_result_contract_test.go)。
//
// OnResult(task_result 回流):原子提交(落结果 + 改状态)、审计、批次进度、webhook、广播、释放在途。
// 对外效果(批次进度 / webhook / 指标 / 在途)只在提交真的落盘之后做;结果留下来了(哪怕任务已是终态)才广播。

import (
	"fmt"
	"log"
	"time"

	"github.com/V-T-V/reins/proto"
)

// resultHost 结果处理模块对 Relay 的依赖——只列它真用到的。此前模块里是整个 *Relay,用没用到靠自觉;
// 收窄成接口之后伸手法是编译期就拦住的(2027-01-01 下一轮 P2:依赖收窄)。
type resultHost interface {
	taskStore() TaskStore
	auditLog() *AuditLog
	eventBus() *EventBus
	agentRegistry() *Registry
	lifecycle() taskLifecycle
	dispatcher() taskDispatcher
	applyInFlight(tr Transition)
	noteBatchOutcome(taskID string, success bool, detail string)
}

// taskResultHandler 结果处理模块:挂在 Relay 上的一组方法,自己不带状态。
type taskResultHandler struct{ r resultHost }

// results 结果处理模块的入口。
func (r *Relay) results() taskResultHandler { return taskResultHandler{r} }

// OnResult 处理一条 task_result 回流:持久化 + 审计 + 广播给控制台。
// 性能轮 2026-11-14 从 serveAgent 抽出(单入口,基准测真实代码不测镜像):
// 广播载荷改用 env.Payload 原始字节(与 TaskProgress/ShellOutput 同语义),
// 消除 Decode 后 mustMarshal(res) 的重复序列化——stdout 大时可省一次全量 marshal。
func (h taskResultHandler) OnResult(agentID string, env *proto.Envelope) {
	r := h.r
	var res proto.TaskResult
	if err := env.Decode(&res); err != nil {
		return
	}
	// 结果必须属于本连接注册的 Agent:此前按载荷里的 task_id 直接落盘、改状态——任何一条
	// Agent 连接(租户 operator 自己就能起一条)都能给别家任务回伪造结果,连已完成任务的输出也能覆盖。
	// 归属校验;开着持久化时顺手拿到记录,转换接着用(没开持久化无从校验,照旧放行,记录留空)
	var cur *StoredTask
	if r.taskStore() != nil {
		cur = h.owned(agentID, res.TaskID)
		if cur == nil {
			h.rejectForeign(agentID, "task_result", res.TaskID)
			return
		}
	}
	resultTenant := "" // 任务的归属租户:让本租户在自己的审计视图里看得到这条结果
	resultDetail := fmt.Sprintf("success=%v exit=%d duration=%dms", res.Success, res.ExitCode, res.Duration)
	var finished Transition
	finished.Changed = true // 没开持久化:没有状态可转,照旧当作「这条任务到此结束」
	if r.taskStore() != nil {
		// 一个写事务里「落结果 + 改状态」(task_lifecycle.go 的 finish)。对外效果只在它真落盘之后做
		// (2026-12-30 Relay 架构优化 PR 3;修前是两步,写不写得进去都往下走)。
		var err error
		if res.Success {
			finished, err = r.lifecycle().Complete(agentID, cur, res)
		} else {
			finished, err = r.lifecycle().Fail(agentID, cur, res)
		}
		if err != nil {
			// 没写进存储:任务没有记成结束——不广播、不记批次、不告警、不动在途。留痕之后由 reaper 按超时回收重投
			log.Printf("[task] task=%s 的结果没写进存储(没有记成结束,没有通知任何人): %v", res.TaskID, err)
			if r.auditLog() != nil {
				r.auditLog().Log(AuditEntry{Event: "task_result", AgentID: agentID, TaskID: res.TaskID, Tenant: cur.Tenant,
					Detail: "没写进存储: " + err.Error() + "(" + resultDetail + ";任务没有记成结束,没有通知任何人)"})
			}
			return
		}
		resultTenant = finished.Tenant
		if !finished.Changed {
			// 任务已是终态(重复的结果 / 取消之后才回来的):状态不动、不算这次转换。结果留下来了就照常给
			// 控制台看,别的一概不做——第二个失败结果不再告警一次
			kept := "没有覆盖已存的"
			if finished.ResultSaved {
				kept = "已留存"
			}
			resultDetail = fmt.Sprintf("任务已是 %s,不改状态;结果%s;%s", finished.From, kept, resultDetail)
		}
		if finished.Changed {
			if res.Success {
				metrics.Inc("completed") // D7
			} else {
				metrics.Inc("failed")
			}
		}
	}
	// C9 审计:每一条到达的结果帧都留痕
	if r.auditLog() != nil {
		r.auditLog().Log(AuditEntry{Event: "task_result", AgentID: agentID, TaskID: res.TaskID, Detail: resultDetail, Tenant: resultTenant})
	}
	if finished.Changed {
		// 异步批次里的任务:把结局记回批次进度(批次按执行结果计数,不按投递;2026-12-26 第五轮第三十一批)
		r.noteBatchOutcome(res.TaskID, res.Success, taskFailureDetail(res))
		// F11:webhook 告警(任务失败;带退出码与 stderr 的末尾——第五轮第四十三批)
		if !res.Success {
			notifyTaskFailed(agentID, res.TaskID, res)
		}
	}
	if finished.Changed || finished.ResultSaved {
		r.eventBus().Broadcast(Event{
			Kind:    proto.TypeTaskResult,
			AgentID: agentID,
			TaskID:  res.TaskID, // 按任务订阅的(单任务实时流)照它投递,订阅者不必再解码载荷
			Payload: env.Payload,
			TS:      time.Now().UnixMilli(),
		})
	}
	if !finished.Changed {
		return
	}
	// 这一个不在途了(在途计数只在任务离开 dispatched / acknowledged 时减:已取消 / 已被 reaper
	// 回退的到这里已经减过——修前完成的任务永远算在途,SelectBestAgent 的评分被历史累计带偏)。
	// 空出来的位置留给被拒的任务:Agent 池满时退回 pending 的任务靠这个信号补投。
	r.applyInFlight(finished)
	r.dispatcher().SlotFreed(agentID)
}
