package main

import (
	"context"
	"log"
	"time"

	"github.com/V-T-V/reins/proto"
)

// reaperLoop 周期扫描在途任务,回退超时项。
//
// 修复 P1-2(致命):Deliver 写 WS 失败或 Agent 离线后,任务永远卡在 dispatched,
// at-least-once 语义失效。reaper 周期把"超时未完成"的任务回退 pending,
// 下次 Agent 上线时 OnConnect 自动补投。
//
// 超时阈值计算:
//   - dispatched 状态:任务 timeout × 2(留足 ACK + 执行时间),最小 120s
//   - acknowledged 状态:任务 timeout × 3(Agent 已在执行,给更多时间),最小 300s
//
// P2 修复:支持优雅退出(响应 shutdown ctx)。
func reaperLoop(ctx context.Context, r *Relay) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.reapStaleTasks()
		}
	}
}

// reapStaleTasks 扫描并回退超时的在途任务。
//
// P0-C2 修复:回退走生命周期模块(存储里判断与回退是同一个事务、终态拒绝回退),替代裸 SaveTask,
// 防止"reaper 快照含 dispatched X → Agent 补发结果转 completed → reaper 覆盖回 pending → 重复执行"。
// 只回收「列任务之后没被动过」的:终态、或列完之后被拒收 / 又投出去 / 已认领的,Reap 报错或 Changed=false,这一轮跳过
// (2027-01-01 下一轮第二批:修前没回收成的也算一次回收、还立刻补投)。
func (r *Relay) reapStaleTasks() {
	if r.store == nil {
		return
	}
	now := time.Now().UnixMilli()

	// 扫描 dispatched:超时阈值 = timeout×2(最小 120s)
	dispatched, err := r.store.ListTasksByStatus(StatusDispatched)
	if err != nil {
		log.Printf("[reaper] 查询 dispatched 失败: %v", err)
		return
	}
	reapedDispatched := 0
	for _, t := range dispatched {
		threshold := taskTimeoutSeconds(t.Request) * 2 * 1000 // 毫秒
		if threshold < 120*1000 {
			threshold = 120 * 1000
		}
		staleSecs := (now - t.UpdatedAt) / 1000 // P1-C6 修复:先算 stale 再改 UpdatedAt
		if now-t.UpdatedAt > int64(threshold) {
			if tr, err := r.lifecycle().Reap(t); err == nil && tr.Changed {
				r.applyInFlight(tr) // H2
				reapedDispatched++
				metrics.Inc("reaped")
				log.Printf("[reaper] 回退 dispatched→pending task=%s (超时 %ds)", t.Request.TaskID, staleSecs)
				r.dispatcher().Redispatch(t)
			} // 已是终态,或列完之后被别的路径动过:skip(不重复执行、不重复减在途)
		}
	}

	// 扫描 acknowledged:超时阈值 = timeout×3(最小 300s)
	// acknowledged 是 Agent 已收到正在执行,只处理明显超时的(如 Agent 崩溃)
	acknowledged, err := r.store.ListTasksByStatus(StatusAcknowledged)
	if err != nil {
		return
	}
	reapedAck := 0
	for _, t := range acknowledged {
		threshold := taskTimeoutSeconds(t.Request) * 3 * 1000
		if threshold < 300*1000 {
			threshold = 300 * 1000
		}
		staleSecs := (now - t.UpdatedAt) / 1000
		if now-t.UpdatedAt > int64(threshold) {
			if tr, err := r.lifecycle().Reap(t); err == nil && tr.Changed {
				r.applyInFlight(tr) // H2
				reapedAck++
				metrics.Inc("reaped")
				log.Printf("[reaper] 回退 acknowledged→pending task=%s (超时 %ds,Agent 可能崩溃)", t.Request.TaskID, staleSecs)
				r.dispatcher().Redispatch(t) // 目标在线就立刻补投;离线等它上线后补投
			} // P0-C2:终态拒绝回退;列完之后被动过的这一轮不动
		}
	}

	if reapedDispatched+reapedAck > 0 {
		log.Printf("[reaper] 本轮回退 %d dispatched + %d acknowledged", reapedDispatched, reapedAck)
	}
}

// taskTimeoutSeconds 取任务的 timeout 秒数（默认 60）。
func taskTimeoutSeconds(req proto.TaskRequest) int {
	if req.Timeout > 0 {
		return req.Timeout
	}
	return proto.DefaultTaskTimeout
}
