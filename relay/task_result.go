package main

// task_result 回流(onTaskResult):落盘、改状态、审计、批次进度、webhook、广播、释放在途。

import (
	"fmt"
	"time"

	"github.com/V-T-V/reins/proto"
)

// onTaskResult 处理一条 task_result 回流:持久化 + 审计 + 广播给控制台。
// 性能轮 2026-11-14 从 serveAgent 抽出(单入口,基准测真实代码不测镜像):
// 广播载荷改用 env.Payload 原始字节(与 TaskProgress/ShellOutput 同语义),
// 消除 Decode 后 mustMarshal(res) 的重复序列化——stdout 大时可省一次全量 marshal。
func (r *Relay) onTaskResult(agentID string, env *proto.Envelope) {
	var res proto.TaskResult
	if err := env.Decode(&res); err != nil {
		return
	}
	// 结果必须属于本连接注册的 Agent:此前按载荷里的 task_id 直接落盘、改状态——任何一条
	// Agent 连接(租户 operator 自己就能起一条)都能给别家任务回伪造结果,连已完成任务的输出也能覆盖。
	if !r.taskBelongsTo(agentID, res.TaskID) {
		r.rejectForeignTaskFrame(agentID, "task_result", res.TaskID)
		return
	}
	resultTenant := ""    // 任务的归属租户:让本租户在自己的审计视图里看得到这条结果
	leftInFlight := false // 这条结果让一个在途任务离场了(在途计数要减)
	if r.store != nil {
		if t, _ := r.store.GetTask(res.TaskID); t != nil {
			resultTenant = t.Tenant
			leftInFlight = inFlightStatus(t.Status)
		}
	}
	if r.store != nil {
		_ = r.store.SaveResult(res.TaskID, res)
		// D5：用状态机校验更新（终态不可变更，防 cancel/result 竞态）
		newStatus := StatusFailed
		if res.Success {
			newStatus = StatusCompleted
		}
		// 只有这次转换真的成了才减在途:任务已被取消 / 已被 reaper 回退的到这里已是别的状态,
		// 那条路径已经减过——两边都减会把在途算少
		if err := r.store.UpdateTaskStatus(res.TaskID, newStatus); err == nil {
			if res.Success {
				metrics.Inc("completed") // D7
			} else {
				metrics.Inc("failed")
			}
		} else {
			leftInFlight = false
		}
	}
	// C9 审计：记录任务结果
	if r.audit != nil {
		r.audit.Log(AuditEntry{
			Event:   "task_result",
			AgentID: agentID,
			TaskID:  res.TaskID,
			Detail:  fmt.Sprintf("success=%v exit=%d duration=%dms", res.Success, res.ExitCode, res.Duration),
			Tenant:  resultTenant,
		})
	}
	// 异步批次里的任务:把结局记回批次进度(批次按执行结果计数,不按投递;2026-12-26 第五轮第三十一批)
	r.noteBatchOutcome(res.TaskID, res.Success, taskFailureDetail(res))
	// F11:webhook 告警(任务失败;带退出码与 stderr 的末尾——第五轮第四十三批)
	if !res.Success {
		notifyTaskFailed(agentID, res.TaskID, res)
	}
	r.console.Broadcast(Event{
		Kind:    proto.TypeTaskResult,
		AgentID: agentID,
		Payload: env.Payload,
		TS:      time.Now().UnixMilli(),
	})

	// 这一个不在途了(在途计数只在任务离开 dispatched / acknowledged 时减:已取消 / 已被 reaper
	// 回退的到这里已经减过——修前完成的任务永远算在途,SelectBestAgent 的评分被历史累计带偏)。
	// 空出来的位置留给被拒的任务:Agent 池满时退回 pending 的任务靠这个信号补投。
	if leftInFlight {
		r.agents.DecInFlight(agentID)
	}
	r.backlog.slotFreed(agentID)
	r.pumpIfRefused(agentID)
}
