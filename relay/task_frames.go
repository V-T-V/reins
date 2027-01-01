package main

// task_ack / task_nack / task_progress 三种回流帧的处理(结果处理模块)。
//
// 2026-12-30(Relay 架构优化 PR 1)从 serveAgent 的分发里原样抽出:函数体逐行不变,只把 case 分支里的
// continue 换成 return(分支本来就在读循环的末尾,两者等价)。结果帧在 task_result.go,
// 归属校验在 task_ownership.go;分发本身仍在 server.go 的 serveAgent。

import (
	"log"
	"time"

	"github.com/V-T-V/reins/proto"
)

// OnAck 任务 ACK，更新状态。
//
// E1/B1 修复：改状态经终态锁校验（防 cancel 后被 ACK 改回）——现在是存储的原子操作 MarkAcknowledged。
func (h taskResultHandler) OnAck(agentID string, env *proto.Envelope) {
	r := h.r
	var ack proto.TaskAck
	if err := env.Decode(&ack); err == nil && r.taskStore() != nil {
		cur := h.owned(agentID, ack.TaskID) // 归属校验,顺手拿到记录:转换接着用,不再读
		if cur == nil {
			h.rejectForeign(agentID, "task_ack", ack.TaskID)
			return
		}
		tr, err := r.lifecycle().Acknowledge(agentID, cur)
		if err != nil {
			return // 终态(已被取消 / 已出结果)或没写进去:状态没改
		}
		r.applyInFlight(tr) // 迟到的 ACK(转换前是 pending):它其实在跑,把回退时减掉的在途补回来
		if tr.Changed {
			metrics.Inc("acked") // D7
		}
	}
}

// OnNack 任务拒绝（Agent 工作池满 / 无法执行），回退 pending——之后由 backlog 调度补投
// (Agent 每结束一个任务补投一个;没有结束信号时按退避探测;Agent 重连时全量补投)。
// 修前回退之后就没人管了:只有 Agent 重连才补投,不重连就一直卡在 pending。
// D5：终态校验在 NackToPending 里
func (h taskResultHandler) OnNack(agentID string, env *proto.Envelope) {
	r := h.r
	var nack proto.TaskNack
	if err := env.Decode(&nack); err == nil && r.taskStore() != nil {
		cur := h.owned(agentID, nack.TaskID) // 归属校验,顺手拿到记录:转换接着用,不再读
		if cur == nil {
			h.rejectForeign(agentID, "task_nack", nack.TaskID)
			return
		}
		metrics.Inc("nacked") // D7
		// 拒收是背压不是投递失败:退回 pending 的同时把这次投递记的次数退回去(转换与在途都按 Transition 来)
		tr, err := r.lifecycle().Reject(agentID, cur)
		if err != nil {
			log.Printf("[task] 收到 NACK task=%s reason=%s,但没能回退: %v", nack.TaskID, nack.Reason, err)
			return
		}
		if !tr.Changed {
			return // 已经是 pending(重复的拒收帧 / reaper 已经回退过)
		}
		log.Printf("[task] 收到 NACK task=%s reason=%s，回退 pending",
			nack.TaskID, nack.Reason)
		r.applyInFlight(tr)             // 这一个不在途了
		r.dispatcher().Refused(agentID) // 池满:进入被拒状态,等空位 / 探测再补投
	}
}

// OnProgress 任务进度:monitor 采样回流更新 Registry 的负载缓存,其余原样广播给控制台。
func (h taskResultHandler) OnProgress(agentID string, env *proto.Envelope) {
	r := h.r
	var p proto.TaskProgress
	if err := env.Decode(&p); err == nil {
		if !h.owns(agentID, p.TaskID) {
			h.rejectForeign(agentID, "task_progress", p.TaskID)
			return
		}
		// XL6:monitor 采样回流 → 更新 Registry 负载缓存(供 SelectBestAgent 评分)
		if p.Step == "monitor" {
			if cpu, memPct, ok := parseMonitorLoad(p.Message); ok {
				r.agentRegistry().UpdateLoad(agentID, cpu, memPct)
			}
		}
		r.eventBus().Broadcast(Event{
			Kind:    proto.TypeTaskProgress,
			AgentID: agentID,
			TaskID:  p.TaskID, // 按任务订阅的(单任务实时流)照它投递,订阅者不必再解码载荷
			Payload: env.Payload,
			TS:      time.Now().UnixMilli(),
		})
	}
}
