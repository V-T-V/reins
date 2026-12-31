package main

// 任务相关的 HTTP 入口:任务列表 / 详情 / 按标签同步批量 / 取消,以及各入口共用的
// 高危类型角色检查(requireTaskTypeRole)与载荷摘要(summarizePayload)。
// 路由注册仍在 router.go;单发入口 POST /api/tasks 在 task_submission.go。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// GET /api/tasks —— 任务历史（最新在前）。
//
// 查询参数(均可选,组合生效):
//
//	limit=N      返回条数(默认 50,上限 500)
//	offset=N     分页偏移(默认 0;与 limit 配合翻页)
//	status=S     状态过滤,逗号分隔多值(completed,failed);非空时走状态索引
//	agent_id=A   目标 Agent 过滤(精确匹配)
//	type=T       任务类型过滤(精确匹配)
//
// 响应: {"tasks":[…], "count":N(本页), "total":M(匹配总数), "offset":O, "enabled":true}
func (r *Relay) handleListTasks(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"tasks": []any{}, "count": 0, "total": 0, "offset": 0, "enabled": false})
		return
	}
	q := req.URL.Query()
	limit := 50
	if l := q.Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 500 {
		limit = 500
	}
	offset := 0
	if o := q.Get("offset"); o != "" {
		if n, err := strconv.Atoi(o); err == nil && n > 0 {
			offset = n
		}
	}
	agentFilter := q.Get("agent_id")
	typeFilter := q.Get("type")

	// status 非空走状态索引(F1);否则全量倒序(上限与旧 ListTasks(20000) 一致)。
	// 性能轮 2026-11-14:agent/type 过滤下推到存储层(ListTasksQuery),
	// bbolt 路径对非命中记录跳过 json.Unmarshal(必要条件子串预筛)。
	var statuses []string
	if s := q.Get("status"); s != "" {
		for _, part := range strings.Split(s, ",") {
			if part = strings.TrimSpace(part); part != "" {
				statuses = append(statuses, part)
			}
		}
	}
	tasks, err := r.store.ListTasksQuery(taskstore.TaskQuery{
		Statuses: statuses,
		AgentID:  agentFilter,
		Type:     typeFilter,
		Tenant:   id.Tenant, // 2026 租户加固:非 admin 只见本租户任务(旧记录 Tenant="" → 仅 admin 可见,fail-closed)
		Limit:    20000,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}

	// 统一排序:CreatedAt 降序(新在前),同毫秒按 taskID 降序保证稳定分页
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].CreatedAt != tasks[j].CreatedAt {
			return tasks[i].CreatedAt > tasks[j].CreatedAt
		}
		return tasks[i].Request.TaskID > tasks[j].Request.TaskID
	})

	total := len(tasks)
	start := offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	// 空页保持 [] 而非 null(Go nil 切片 marshal 成 null,前端/脚本消费不友好)
	page := tasks[start:end]
	if page == nil {
		page = []taskstore.StoredTask{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tasks":   page,
		"count":   end - start,
		"total":   total,
		"offset":  offset,
		"enabled": true,
	})
}

// POST /api/tasks/batch —— 按标签批量下发任务（C10）。
//
// 请求体:
//
//	{"tag": "env=prod", "type": "powershell", "payload": {...}, "timeout": 30}
//
// 响应: {"dispatched": ["agent-1","agent-2"], "offline": [], "task_ids": {...}}
func (r *Relay) handleBatchTask(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		Tag     string          `json:"tag"` // 如 "env=prod"
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
		Timeout int             `json:"timeout"`
	}
	if !r.readJSONLimited(w, req, &body, taskBodyLimit, "/api/tasks/batch") {
		return
	}
	if body.Tag == "" || body.Type == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tag 和 type 不能为空")))
		return
	}
	if !proto.IsValidTaskType(body.Type) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("未知的任务类型: %s", body.Type)))
		return
	}

	if !r.requireTaskTypeRole(w, id, body.Type) {
		return
	}
	if n, tooBig := payloadTooLarge(body.Type, body.Payload); tooBig {
		r.rejectOversizedPayload(w, id, proto.TaskRequest{Type: body.Type, Payload: body.Payload}, n, "同步批量 tag="+body.Tag)
		return
	}
	// P1-1 修复（致命安全洞）：批量下发必须经过命令策略校验，否则可绕过 S4 下发 Format-Volume
	if err := r.policy.CheckCommandPayload(body.Type, body.Payload); err != nil {
		log.Printf("[policy] 批量任务被拦截 tag=%s type=%s: %v", body.Tag, body.Type, err)
		metrics.Inc("blocked")
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "task_blocked", Type: body.Type, Operator: id.auditLabel(), Detail: "batch:" + body.Tag + " " + err.Error(), Tenant: id.Tenant})
		}
		notifyPolicyBlocked("", body.Type, "batch:"+body.Tag+" "+err.Error()) // F11:webhook 告警
		writeJSON(w, http.StatusForbidden, errMap(err))
		return
	}

	// 找匹配 Agent(2026 租户加固:标签解析收口到本租户可见集——admin 全量)
	agentIDs := r.agents.FindByTagForTenant(body.Tag, id.Tenant)
	if len(agentIDs) == 0 {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("无带标签 %s 的在线 Agent", body.Tag)))
		return
	}

	taskIDs := make(map[string]string)
	dispatched := []string{}
	// D2 优化:并行投递(当前串行 dispatchTask → 并行 goroutine)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, aid := range agentIDs {
		taskID := "batch-" + body.Type + "-" + aid + "-" + fmt.Sprint(uniqueNano()) + "-" + randSuffix(4)
		task := proto.TaskRequest{
			TaskID:  taskID,
			Type:    body.Type,
			AgentID: aid,
			Payload: body.Payload,
			Timeout: body.Timeout,
		}
		if r.store != nil {
			// 新建:ID 已存在时不覆盖(uniqueNano + 随机后缀之后实际上撞不了)。建不出来就不投、不记提交、不写审计——
			// 此前 SaveTask 的错误被丢掉:任务照样往下投,审计里也记一笔「已提交」。
			if _, err := r.lifecycle().Create(Submission{Request: task, Tenant: id.Tenant, Operator: id.auditLabel(), Source: "batch"}); err != nil {
				log.Printf("[task] 批量任务落盘失败,跳过 %s: %v", aid, err)
				continue
			}
		}
		metrics.Inc("submitted")
		wg.Add(1)
		go func(agentID, tid string, t proto.TaskRequest) {
			defer wg.Done()
			conn := r.agents.Conn(agentID)
			if conn != nil {
				if err := r.dispatchTask(conn, t); err == nil {
					mu.Lock()
					dispatched = append(dispatched, agentID)
					taskIDs[agentID] = tid
					mu.Unlock()
				}
			}
		}(aid, taskID, task)
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "task_submitted", AgentID: aid, TaskID: taskID, Type: body.Type, Operator: id.auditLabel(), Detail: "batch:" + body.Tag, Tenant: id.Tenant})
		}
	}
	wg.Wait() // D2:等所有并行投递完成
	log.Printf("[task] 批量下发 tag=%s → %d agents", body.Tag, len(dispatched))
	writeJSON(w, http.StatusAccepted, map[string]any{
		"tag":        body.Tag,
		"dispatched": dispatched,
		"count":      len(dispatched),
		"task_ids":   taskIDs,
	})
}

// summarizePayload 提取载荷摘要用于审计（命令前 200 字符，避免完整记录敏感数据）。
func summarizePayload(taskType string, payload []byte) string {
	const maxLen = 200
	// 复用 proto.ExtractCommand 注册表(命令类摘要=命令文本;非命令类回退字节数)
	text := proto.ExtractCommand(taskType, payload)
	if text == "" {
		return fmt.Sprintf("%s(%d bytes)", taskType, len(payload))
	}
	if len(text) > maxLen {
		text = text[:maxLen] + "..."
	}
	return text
}

// POST /api/tasks/cancel —— 取消任务（C6）。转发 task_cancel 到 Agent，并更新状态。
// 排队中(还没投递出去)的任务不经 Agent,由 Relay 直接作废(2026-12-27 第五轮第四十批)。两条路都记审计。
func (r *Relay) handleCancelTask(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		TaskID  string `json:"task_id"`
		AgentID string `json:"agent_id"`
		Reason  string `json:"reason,omitempty"`
	}
	if !r.readJSONLimited(w, req, &body, jsonBodyLimit, "/api/tasks/cancel") {
		return
	}
	if body.TaskID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("task_id 不能为空")))
		return
	}

	// 任务归属以存储里的记录为准:此前校验的是请求体自带的 agent_id,改状态却用自带的
	// task_id——填自己的 agent + 他人的 task_id 就能把别家任务置为 cancelled。
	agentID := body.AgentID
	taskType := ""       // 审计用
	var task *StoredTask // 任务的记录(开着持久化时):接着的转换用它,不再读
	if r.store != nil {
		t, err := r.store.GetTask(body.TaskID)
		if err != nil || t == nil {
			writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("任务不存在")))
			return
		}
		if id.Tenant != "" && t.Tenant != id.Tenant {
			writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("任务不存在"))) // 跨租户 → 404,不泄漏存在性
			return
		}
		if agentID != "" && agentID != t.Request.AgentID {
			writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 与任务记录不符")))
			return
		}
		agentID = t.Request.AgentID
		taskType = t.Request.Type
		task = t
	}
	if agentID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("无法确定任务的 agent_id")))
		return
	}
	// 2026 租户加固:取消是动作——目标 Agent 必须归属本租户(admin 全量)。
	if !r.requireAgentAccess(w, id, agentID) {
		return
	}

	// 排队中(还没投递出去)的任务不用经过 Agent:Relay 自己就能作废。
	// 此前一律先找 Agent 的连接,离线就回 404「agent 不在线」——排队中的任务谁也取消不了,Agent 一上线照样执行
	// (2026-12-27 真机实测:离线下发 → 取消 404 → 上线后输出 queued-ran)。CancelIfPending 与投递互斥
	// (投递前的 CAS 只认 pending):这里先改成 cancelled,那一头就投不出去;投递抢先了这里返回 false,照旧转发给 Agent。
	if r.cancelQueuedTask(id, task, body.Reason) {
		r.noteBatchOutcome(body.TaskID, false, "任务已取消")
		writeJSON(w, http.StatusAccepted, map[string]any{
			"task_id":  body.TaskID,
			"status":   StatusCancelled,
			"agent_id": agentID,
		})
		return
	}

	conn := r.agents.Conn(agentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", agentID)))
		return
	}

	cancel := proto.TaskCancel{TaskID: body.TaskID, Reason: body.Reason}
	env, _ := proto.NewEnvelope(proto.TypeTaskCancel, "relay", agentID, cancel)
	ctx, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := conn.writeJSON(ctx, env); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("转发取消失败: %w", err)))
		return
	}

	// 取消帧转到了 Agent。任务状态由一个写事务改掉(task_lifecycle.go 的 Cancel):结果抢在前面的 / 已被别的路径
	// 取消的,状态不动——照实回它当下的状态,不回「已取消」(2026-12-30 Relay 架构优化 PR 3;修前一律回 cancelled)。
	status, detail := StatusCancelled, "已转发给 Agent"
	if r.store != nil {
		tr, err := r.lifecycle().Cancel(task)
		if err != nil {
			// 没写进存储:Agent 那头会停掉这条任务,可记录里它还在途——如实报错,不回「已取消」
			log.Printf("[task] 取消 task=%s 的帧已转给 Agent,但状态没写进存储: %v", body.TaskID, err)
			if r.audit != nil {
				r.audit.Log(AuditEntry{Event: "task_cancelled", TaskID: body.TaskID, AgentID: agentID, Type: taskType,
					Operator: id.auditLabel(), Detail: cancelAuditDetail("已转发给 Agent,但状态没写进存储: "+err.Error(), body.Reason), Tenant: id.Tenant})
			}
			writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("取消帧已转给 Agent,但任务状态没写进存储: %w", err)))
			return
		}
		if !tr.Changed {
			status, detail = tr.From, "已转发给 Agent,但任务已是 "+tr.From+"(没有改成取消)"
		} else {
			metrics.Inc("cancelled") // D7
			r.applyInFlight(tr)      // 转换之前在途的才减:结果抢在前面的话那一头已经减过
			// Agent 停掉这条任务后会空出一个位置:留给被拒的任务(位置还没真的空出来也只是被再拒一次)
			r.backlog.slotFreed(agentID)
			r.pumpIfRefused(agentID)
		}
	}
	// 异步批次里的任务被取消:批次别再等它的结果(2026-12-26 第五轮第三十一批;不是批次里的任务什么也不做;
	// 任务早已结束的话批次已经收到过结局,这里什么也不做)
	if status == StatusCancelled {
		r.noteBatchOutcome(body.TaskID, false, "任务已取消")
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "task_cancelled", TaskID: body.TaskID, AgentID: agentID, Type: taskType,
			Operator: id.auditLabel(), Detail: cancelAuditDetail(detail, body.Reason), Tenant: id.Tenant})
	}
	log.Printf("[task] 取消 task=%s → agent=%s(%s)", body.TaskID, agentID, status)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"task_id":  body.TaskID,
		"status":   status,
		"agent_id": agentID,
	})
}

// cancelQueuedTask 排队中(pending)的任务直接作废并记审计;任务已经投递出去或已是终态时什么都不做、返回 false。
// 没开持久化(没有存储记录)时也返回 false——那种任务只在投递路径上存在,照旧走 Agent。
// task 是取消入口校验归属时读到的记录(没开持久化时 nil)。
func (r *Relay) cancelQueuedTask(id Identity, task *StoredTask, reason string) bool {
	if r.store == nil || task == nil {
		return false
	}
	tr, err := r.lifecycle().CancelQueued(task)
	if err != nil || !tr.Changed {
		return false
	}
	metrics.Inc("cancelled")
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "task_cancelled", TaskID: task.Request.TaskID, AgentID: task.Request.AgentID, Type: task.Request.Type,
			Operator: id.auditLabel(), Detail: cancelAuditDetail("排队中(还没投递),Relay 直接作废", reason), Tenant: id.Tenant})
	}
	log.Printf("[task] 取消排队中的任务 task=%s → agent=%s(没投递过,不用经过 Agent)", task.Request.TaskID, task.Request.AgentID)
	return true
}

// cancelAuditDetail 审计里取消的说明:走的是哪条路,带上了原因就附在后面。
func cancelAuditDetail(path, reason string) string {
	if reason = strings.TrimSpace(reason); reason != "" {
		return path + " · " + reason
	}
	return path
}

// GET /api/tasks/{id} —— 单任务详情 + 结果。
func (r *Relay) handleGetTask(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("持久化未启用")))
		return
	}
	taskID := strings.TrimPrefix(req.URL.Path, "/api/tasks/")
	if taskID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("缺少 task_id")))
		return
	}
	t, err := r.store.GetTask(taskID)
	if err != nil || t == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("任务不存在")))
		return
	}
	// 2026 租户加固:跨租户任务详情 → 404(不泄漏存在性);admin 域任务(Tenant="")仅 admin 可见。
	if id.Tenant != "" && t.Tenant != id.Tenant {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("任务不存在")))
		return
	}
	result, _ := r.store.GetResult(taskID)
	writeJSON(w, http.StatusOK, map[string]any{"task": t, "result": result})
}

// requireTaskTypeRole 高危任务类型(power / update = admin 专属)的角色检查。所有会产生任务的入口
// ——单发、同步与异步批量、DAG 节点、cron、流式、脚本库——都必须调用:此前只有 POST /api/tasks
// 检查,operator 经其余入口即可在 Agent 上执行自更新 / 电源操作(SECURITY.md 却写着无旁路)。
func (r *Relay) requireTaskTypeRole(w http.ResponseWriter, id Identity, taskType string) bool {
	action := ""
	switch taskType {
	case proto.TaskPower:
		action = "power.shutdown"
	case proto.TaskUpdate:
		action = "update.push"
	default:
		return true
	}
	if !id.CanPerform(action) {
		log.Printf("[rbac] 拒绝 %s 下发 %s 类型任务 (role=%s tenant=%s)", id.Role, taskType, id.Role, id.Tenant)
		writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("角色 %s 无权下发 %s 任务", id.Role, taskType)))
		return false
	}
	return true
}
