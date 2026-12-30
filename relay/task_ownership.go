package main

// 回流帧的归属校验:task_result / task_ack / task_nack / task_progress 里的 task_id 是不是本连接注册的
// Agent 的任务;不是的丢弃并审计 task_frame_rejected。

import (
	"log"
)

// taskBelongsTo 回流帧(task_result / ack / nack / progress)里的 task_id 是否属于本连接注册的
// Agent。持久化未启用时无从校验(单信任域模式),放行;启用时未知任务一律视为不属于——
// 所有投递路径都先落盘再投递,不存在"没记录却合法在跑"的任务。
func (r *Relay) taskBelongsTo(agentID, taskID string) bool {
	if r.store == nil {
		return true
	}
	if agentID == "" || taskID == "" {
		return false
	}
	t, err := r.store.GetTask(taskID)
	if err != nil || t == nil {
		return false
	}
	return t.Request.AgentID == agentID
}

// rejectForeignTaskFrame 丢弃并审计一条"任务不属于本连接 Agent"的回流帧。
// 审计记到**受害任务**的租户名下:该租户要能在自己的审计视图里看到这次企图。
func (r *Relay) rejectForeignTaskFrame(agentID, kind, taskID string) {
	log.Printf("[tenant] 丢弃回流帧 %s:task=%s 不属于 agent %s", kind, taskID, agentID)
	if r.audit == nil {
		return
	}
	victimTenant := ""
	if r.store != nil {
		if t, _ := r.store.GetTask(taskID); t != nil {
			victimTenant = t.Tenant
		}
	}
	r.audit.Log(AuditEntry{Event: "task_frame_rejected", AgentID: agentID, TaskID: taskID, Detail: kind, Tenant: victimTenant})
}
