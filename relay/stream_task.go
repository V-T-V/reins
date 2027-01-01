// Package main — 流式任务端点(O1/O2:实时 stdout SSE 推送)。
//
// POST /api/tasks/stream —— 下发任务 + SSE 实时推送进度/输出/结果。
//
// 与 POST /api/tasks 的区别:
//   - /api/tasks    → 返回 task_id,需轮询 GET /api/tasks/{id} 拿结果
//   - /api/tasks/stream → 单连接 SSE,实时推送 task_progress + task_result
//
// AI Agent / CLI 用此端点拿实时输出(类似 kubectl logs -f)。
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// handleStreamTask POST /api/tasks/stream —— 下发任务 + SSE 实时推送。
//
// 请求体: proto.TaskRequest(同 POST /api/tasks)
// 响应: SSE 事件流
//
//	event: task_progress
//	data: {"task_id":"...","step":"...","message":"...","percent":50}
//
//	event: task_result
//	data: {"task_id":"...","success":true,"stdout":"..."}
//
// 2026-12-17 复查:鉴权、角色、策略、离线排队、审计的口径与 handlePostTask 逐项对齐——
// 此前这个端点提交与拦截都不写审计、不计入拦截计数、不发 webhook;Agent 离线时
// 先被能力校验挡成 400「不支持」(离线即清能力缓存),偶发走进离线分支时任务已落盘
// 却回 error 事件;订阅又发生在投递之后,结果回来得快就可能错过。
func (r *Relay) handleStreamTask(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var task proto.TaskRequest
	if !r.readJSONLimited(w, req, &task, taskBodyLimit, "/api/tasks/stream") {
		return
	}
	if task.TaskID == "" || task.AgentID == "" || task.Type == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("task_id/agent_id/type 不能为空")))
		return
	}
	if !proto.IsValidTaskType(task.Type) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("未知任务类型: %s", task.Type)))
		return
	}
	// 角色门先于对象校验(与 POST /api/tasks 同):不向 viewer 泄漏 Agent 是否存在
	if id.Role == RoleViewer && !viewerTaskTypes[task.Type] {
		writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("角色 viewer 为只读,只能提交 monitor 类型任务")))
		return
	}
	if !r.requireTaskTypeRole(w, id, task.Type) {
		return
	}
	// 2026 租户加固:目标 Agent 归属校验(与 POST /api/tasks 同一道闸)
	if !r.requireAgentAccess(w, id, task.AgentID) {
		return
	}
	// 单帧上限(与 POST /api/tasks 同;见 tasksize.go)
	if n, tooBig := taskTooLarge(task); tooBig {
		r.rejectOversizedPayload(w, id, task, n, "流式")
		return
	}
	if r.store != nil {
		if existing, _ := r.store.GetTask(task.TaskID); existing != nil {
			writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("task_id %s 已存在", task.TaskID)))
			return
		}
	}

	// 策略校验:拦截要进审计、计数与 webhook(与 POST /api/tasks 同)
	if err := r.policy.CheckCommandPayload(task.Type, task.Payload); err != nil {
		log.Printf("[policy] 拦截流式任务 task=%s type=%s: %v", task.TaskID, task.Type, err)
		metrics.Inc("blocked")
		if r.audit != nil {
			r.audit.Log(AuditEntry{
				Event:    "task_blocked",
				AgentID:  task.AgentID,
				TaskID:   task.TaskID,
				Type:     task.Type,
				Operator: id.auditLabel(),
				Detail:   err.Error(),
				Tenant:   id.Tenant,
			})
		}
		notifyPolicyBlocked(task.AgentID, task.Type, err.Error())
		writeJSON(w, http.StatusForbidden, errMap(err))
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("streaming 不支持")))
		return
	}

	// 能力校验 / 离线分支:口径同 handlePostTask
	conn := r.agents.Conn(task.AgentID)
	caps := r.agentCapabilities(task.AgentID)
	if conn == nil {
		if len(caps) > 0 && !r.agentSupports(task.AgentID, task.Type) {
			writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent %s 不支持任务类型 %s (能力: %v)", task.AgentID, task.Type, caps)))
			return
		}
		if r.store == nil {
			writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("agent 离线,且持久化未启用,无法缓存任务")))
			return
		}
		// 新建走生命周期模块的 Create(与 POST /api/tasks 同):并发的同 ID 提交只有一个能建出来
		if _, err := r.lifecycle().Create(Submission{Request: task, Tenant: id.Tenant, Operator: id.auditLabel(), Source: "stream"}); err != nil {
			if errors.Is(err, taskstore.ErrTaskExists) {
				writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("task_id %s 已存在", task.TaskID)))
				return
			}
			writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("缓存离线任务失败: %w", err)))
			return
		}
		metrics.Inc("submitted")
		if r.audit != nil {
			r.audit.Log(AuditEntry{
				Event:    "task_submitted",
				AgentID:  task.AgentID,
				TaskID:   task.TaskID,
				Type:     task.Type,
				Operator: id.auditLabel(),
				Detail:   "queued(offline) " + summarizePayload(task.Type, task.Payload),
				Tenant:   id.Tenant,
			})
		}
		// 如实告知:任务已排队,Agent 上线后执行;这条流上不会再有输出
		startStream(w, flusher)
		writeSSE(w, flusher, "task_submitted", map[string]any{
			"task_id": task.TaskID, "agent_id": task.AgentID, "type": task.Type,
		})
		writeSSE(w, flusher, "task_queued", map[string]any{
			"task_id": task.TaskID, "agent_id": task.AgentID, "status": StatusPending,
			"message": "agent 离线,任务已缓存待投递",
		})
		flusher.Flush()
		return
	}
	if !r.agentSupports(task.AgentID, task.Type) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent %s 不支持任务类型 %s (能力: %v)", task.AgentID, task.Type, caps)))
		return
	}

	// 新建走生命周期模块的 Create(与 POST /api/tasks 同):并发的同 ID 提交只有一个能建出来。
	// 落盘失败就不投(2026-12-31 PR 6;修前记一行日志「继续投递」):没有记录的任务收不到结果——这条流会挂到超时
	if _, err := r.lifecycle().Create(Submission{Request: task, Tenant: id.Tenant, Operator: id.auditLabel(), Source: "stream"}); err != nil {
		if errors.Is(err, taskstore.ErrTaskExists) {
			writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("task_id %s 已存在", task.TaskID)))
			return
		}
		log.Printf("[task] 任务 %s 落盘失败,不投: %v", task.TaskID, err)
		writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("任务落盘失败: %w", err)))
		return
	}
	metrics.Inc("submitted")
	if r.audit != nil {
		r.audit.Log(AuditEntry{
			Event:    "task_submitted",
			AgentID:  task.AgentID,
			TaskID:   task.TaskID,
			Type:     task.Type,
			Operator: id.auditLabel(),
			Detail:   summarizePayload(task.Type, task.Payload),
			Tenant:   id.Tenant,
		})
	}

	// 先订阅再投递:Agent 可能在投递后的几毫秒内就回结果,晚订阅会错过终态事件
	subID, ch := r.subscribeTaskStream(task.TaskID, task.AgentID)
	defer r.console.Unsubscribe(subID)

	startStream(w, flusher)
	writeSSE(w, flusher, "task_submitted", map[string]any{
		"task_id": task.TaskID, "agent_id": task.AgentID, "type": task.Type,
	})
	flusher.Flush()

	if _, err := r.dispatcher().Deliver(conn, task); err != nil {
		writeSSE(w, flusher, "error", map[string]any{"task_id": task.TaskID, "message": fmt.Sprintf("投递失败: %v", err)})
		flusher.Flush()
		return
	}
	writeSSE(w, flusher, "task_dispatched", map[string]any{"task_id": task.TaskID})
	flusher.Flush()

	notify := req.Context().Done()
	timeout := time.Duration(task.Timeout+10) * time.Second
	if timeout > 600*time.Second {
		timeout = 600 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-notify:
			return
		case <-timer.C:
			writeSSE(w, flusher, "timeout", map[string]any{"task_id": task.TaskID})
			flusher.Flush()
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if !taskStreamWants(ev, task.TaskID, task.AgentID) {
				continue
			}
			// 推送
			writeSSE(w, flusher, ev.Kind, map[string]any{
				"agent_id": ev.AgentID,
				"data":     ev.Payload,
				"ts":       ev.TS,
			})
			flusher.Flush()
			// task_result 是终态
			if ev.Kind == proto.TypeTaskResult {
				return
			}
		}
	}
}

// subscribeTaskStream 给一条任务流订阅事件总线:之后 ch 上来的只该是「这条任务、且上报者是它的目标 Agent」的事件
// (任务流的两个步骤——订阅、挑事件——单独成函数,基准 BenchmarkTaskStreamFanout / BenchmarkTaskStreamDiscard 量的就是这两步)。
func (r *Relay) subscribeTaskStream(taskID, agentID string) (string, <-chan Event) {
	_, _ = taskID, agentID // 还没按任务订阅:总线是全量广播,靠 taskStreamWants 在流的那一头挑
	return r.console.Subscribe(128)
}

// taskStreamWants 一条任务流要不要推这个事件:只推当前 task 的,且上报者必须是该任务的目标 Agent——
// 只按 task_id 匹配的话,别人(别的连接)伪造的同 ID 事件会直接终止受害者的流。
func taskStreamWants(ev Event, taskID, agentID string) bool {
	var p struct {
		TaskID string `json:"task_id"`
	}
	json.Unmarshal(ev.Payload, &p)
	return p.TaskID == taskID && ev.AgentID == agentID
}

// startStream 写出 SSE 响应头(状态码此时已定为 200)。
func startStream(w http.ResponseWriter, flusher http.Flusher) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
}
