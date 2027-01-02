package main

// 回流帧的归属校验(结果处理模块私有,2026-12-31 Relay 架构优化 PR 5):task_result / task_ack / task_nack / task_progress
// 里的 task_id 是不是本连接注册的 Agent 的任务;不是的丢弃并审计 task_frame_rejected。
// 帧只能经模块的入口(taskResultHandler 的 OnResult / OnAck / OnNack / OnProgress)进来,别处不自己判归属。

import (
	"log"
)

// owns 回流帧里的 task_id 是否属于本连接注册的 Agent——不解码任务体,查存储的归属索引(TaskOwner)。
// 进度帧走这一道:Agent 每送一块 stdout 就回一帧,每帧都要校验,整条读任务记录的话任务体 1 MiB 时每帧约 6 毫秒
// (2027-01-01 下一轮 P1 第一项;此前 owns 就是 owned != nil)。
// 持久化未启用时无从校验(单信任域模式),放行;启用时未知任务一律视为不属于——
// 所有投递路径都先落盘再投递,不存在"没记录却合法在跑"的任务。
func (h taskResultHandler) owns(agentID, taskID string) bool {
	if h.r.taskStore() == nil {
		return true
	}
	if agentID == "" || taskID == "" {
		return false
	}
	owner, ok, err := h.r.taskStore().TaskOwner(taskID)
	return err == nil && ok && owner == agentID
}

// owned 同 owns,但把校验时读到的记录交给调用方——生命周期模块接着要用它(任务记录里带着
// 整段脚本,bbolt 这头每读一次就是一次整条 JSON 解码)。不属于本连接的 Agent、或没开持久化(没有记录)时返回 nil。
func (h taskResultHandler) owned(agentID, taskID string) *StoredTask {
	if h.r.taskStore() == nil || agentID == "" || taskID == "" {
		return nil
	}
	t, err := h.r.taskStore().GetTask(taskID)
	if err != nil || t == nil || t.Request.AgentID != agentID {
		return nil
	}
	return t
}

// rejectForeign 丢弃并审计一条"任务不属于本连接 Agent"的回流帧。
// 审计记到**受害任务**的租户名下:该租户要能在自己的审计视图里看到这次企图。
func (h taskResultHandler) rejectForeign(agentID, kind, taskID string) {
	log.Printf("[tenant] 丢弃回流帧 %s:task=%s 不属于 agent %s", kind, taskID, agentID)
	if h.r.auditLog() == nil {
		return
	}
	victimTenant := ""
	if h.r.taskStore() != nil {
		if t, _ := h.r.taskStore().GetTask(taskID); t != nil {
			victimTenant = t.Tenant
		}
	}
	h.r.auditLog().Log(AuditEntry{Event: "task_frame_rejected", AgentID: agentID, TaskID: taskID, Detail: kind, Tenant: victimTenant})
}
