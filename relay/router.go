package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/internal/uniq"
	"github.com/V-T-V/reins/proto"
)

// registerHTTP 注册 REST 路由（控制台调用）。
//
// 2026 角色落地:/api/ 路由整体挂在 enforceRolePolicy 之下(viewer 默认拒绝,
// 见 rbac.go);/healthz 与 /metrics 不在 /api/ 前缀下,直接注册在外层 mux。
// 外层若另有更具体的 /api/... 精确注册(测试常见),按 ServeMux 的特异性规则优先,不受影响。
func (r *Relay) registerHTTP(mux *http.ServeMux) {
	api := http.NewServeMux()
	mux.Handle("/api/", r.enforceRolePolicy(api))
	mux.HandleFunc("GET /healthz", r.handleHealthz) // D8 深度健康检查
	// S6:Prometheus 文本格式(供 Prometheus scraper)
	// P1:有 MetricsToken 时校验(独立于主 Token),都空才真无鉴权
	mux.HandleFunc("GET /metrics", r.handlePromMetrics)
	r.registerAPIRoutes(api)
	// 以下不在 /api/ 前缀下,必须注册在**外层** mux(内层只经 /api/ 前缀可达):
	// D1:Agent 二进制下载（一行安装用）
	r.registerDownloadDir(mux)
	// 一行零参数部署:/install.ps1 服务时动态烘焙外部地址(精确匹配优先于 "/" 静态兜底)
	r.registerInstallScript(mux)
	// S6:pprof 调试端点。P1 生产硬化:仅 dev 模式或显式 -debug-pprof 才注册,
	// 默认不注册(防 heap/goroutine/内存侦察泄露)。注册到独立 mux 不污染 DefaultServeMux。
	if r.cfg.DebugPprof || r.cfg.Dev {
		mux.Handle("/debug/pprof/", http.DefaultServeMux)
		mux.Handle("/debug/pprof/cmdline", http.DefaultServeMux)
		mux.Handle("/debug/pprof/profile", http.DefaultServeMux)
		mux.Handle("/debug/pprof/symbol", http.DefaultServeMux)
		mux.Handle("/debug/pprof/trace", http.DefaultServeMux)
	}
}

// registerAPIRoutes 在给定的 mux 上注册全部 /api/ 路由(经 enforceRolePolicy 挂载)。
func (r *Relay) registerAPIRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/agents", r.handleListAgents)
	mux.HandleFunc("POST /api/tasks", r.handlePostTask)
	mux.HandleFunc("POST /api/tasks/batch", r.handleBatchTask)                                            // C10 批量下发
	mux.HandleFunc("POST /api/batch", r.handleBatchStart)                                                 // P0-1 异步批量(重试+进度)
	mux.HandleFunc("GET /api/batch/{id}", r.handleBatchStatus)                                            // P0-1 批次进度快照
	mux.HandleFunc("GET /api/batch/{id}/progress", r.handleBatchProgressSSE)                              // P0-1 批次进度 SSE
	mux.HandleFunc("POST /api/dag", r.handleDAGSubmit)                                                    // v4.6 DAG 编排提交
	mux.HandleFunc("GET /api/dag", r.handleDAGList)                                                       // v4.6 编排列表
	mux.HandleFunc("GET /api/dag/{id}", r.handleDAGStatus)                                                // v4.6 编排状态快照
	mux.HandleFunc("POST /api/tasks/cancel", r.handleCancelTask)                                          // C6 取消任务
	mux.HandleFunc("GET /api/tasks", r.handleListTasks)                                                   // C4/F1 任务历史
	mux.HandleFunc("GET /api/tasks/", r.handleGetTask)                                                    // C4 单任务详情+结果
	mux.HandleFunc("POST /api/enroll-token", r.RequireRole("agent.enroll-token", r.handleGenEnrollToken)) // C7(短1守卫)
	mux.HandleFunc("POST /api/enroll", r.handleEnroll)
	mux.HandleFunc("POST /api/renew", r.handleRenew)                                              // C7 Agent 换证书
	mux.HandleFunc("POST /api/agents/revoke", r.RequireRole("agent.revoke", r.handleRevokeAgent)) // G2(短1守卫)
	mux.HandleFunc("GET /api/crons", r.handleListCrons)                                           // H2 cron 列表
	mux.HandleFunc("POST /api/crons", r.handleAddCron)                                            // H2 新建 cron
	mux.HandleFunc("DELETE /api/crons/", r.handleDeleteCron)                                      // H2 删除 cron
	mux.HandleFunc("POST /api/crons/{id}/enable", r.handleSetCronEnabled)                         // 启用 cron 规则
	mux.HandleFunc("POST /api/crons/{id}/disable", r.handleSetCronEnabled)                        // 禁用 cron 规则
	mux.HandleFunc("POST /api/shell/open", r.handleShellOpen)                                     // H3 开终端会话
	mux.HandleFunc("POST /api/shell/input", r.handleShellInput)                                   // H3 发 stdin
	mux.HandleFunc("POST /api/shell/close", r.handleShellClose)                                   // H3 关会话
	mux.HandleFunc("POST /api/transfer/upload", r.handleTransferUpload)                           // J2 上传
	mux.HandleFunc("POST /api/transfer/download", r.handleTransferDownload)                       // J2 下载
	mux.HandleFunc("POST /api/transfer/direct", r.handleTransferDirect)                           // Phase1 直连票据
	mux.HandleFunc("GET /api/events", r.handleSSE)
	mux.HandleFunc("GET /api/metrics", r.handleMetrics) // C10 可观测性
	// 阶段 3.1:隧道(端口转发)
	mux.HandleFunc("POST /api/tunnel/open", r.handleTunnelOpen)
	mux.HandleFunc("POST /api/tunnel/data", r.handleTunnelData)
	mux.HandleFunc("GET /api/tunnel/poll", r.handleTunnelPoll)
	mux.HandleFunc("POST /api/tunnel/close", r.handleTunnelClose)
	// 自更新:Agent 版本仓库 + 分发
	mux.HandleFunc("GET /api/updates", r.handleUpdateList)
	mux.HandleFunc("GET /api/updates/latest", r.handleUpdateLatest)
	mux.HandleFunc("GET /api/updates/download", r.handleUpdateDownload)
	// 2026 角色落地:上传 Agent 二进制 / 触发自更新 = 在目标机执行任意代码,
	// 与 POST /api/tasks 的 update 类型同属 update.push(admin-only)——
	// 此前这两个端点只验凭据,等于绕过了那道检查。上传进的是全 Relay 共享的仓库,
	// 再收窄到全局 admin(租户级 admin 不应能向所有租户的 Agent 都会拉的仓库里写)。
	mux.HandleFunc("POST /api/updates/upload", r.RequireGlobalAdmin("update.push", r.handleUpdateUpload))
	mux.HandleFunc("POST /api/updates/apply", r.RequireRole("update.push", r.handleUpdateApply))
	mux.HandleFunc("GET /api/version", r.handleVersion)
	// 电源操作(标签白名单鉴权)
	mux.HandleFunc("POST /api/power", r.RequireRole("power.shutdown", r.handlePower))
	// 2026-11-29:归属绑定的纠错出口(仅全局 admin)——枚举与解除
	mux.HandleFunc("POST /api/agents/unbind", r.RequireRole("agent.unbind", r.handleUnbindAgent))
	mux.HandleFunc("GET /api/agents/bindings", r.RequireRole("agent.unbind", r.handleListAgentBindings))
	// XL1:Secret Management(凭据下发不落 audit)
	mux.HandleFunc("POST /api/secrets", r.RequireRole("secret.put", r.handleSecretPut))
	mux.HandleFunc("GET /api/secrets/", r.RequireRole("secret.get", r.handleSecretGet))
	mux.HandleFunc("DELETE /api/secrets/", r.RequireRole("secret.delete", r.handleSecretDelete))
	// XL4:审计 SIEM 导出(CEF/JSON/Syslog)
	mux.HandleFunc("GET /api/audit/export", r.handleAuditExport)
	// 审计 JSON 查询(控制台审计浏览面板:过滤+分页)
	mux.HandleFunc("GET /api/audit/query", r.handleAuditQuery)
	// XL6:智能调度(负载均衡选择最优 Agent)
	mux.HandleFunc("GET /api/scheduler/best", r.handleSelectBest)
	// D2:工具发现(供 AI Agent)
	mux.HandleFunc("GET /api/tools", r.handleListTools)
	// O2:流式任务(SSE 实时 stdout)
	mux.HandleFunc("POST /api/tasks/stream", r.handleStreamTask)
	// F8:脚本库
	mux.HandleFunc("GET /api/scripts", r.handleScriptList)
	mux.HandleFunc("POST /api/scripts", r.handleScriptUpload)
	mux.HandleFunc("GET /api/scripts/", r.handleScriptGet)
	mux.HandleFunc("DELETE /api/scripts/", r.handleScriptDelete)
	mux.HandleFunc("POST /api/scripts/", r.handleScriptRun)
	// B2:部署引导(一行安装命令)
	mux.HandleFunc("GET /api/bootstrap", r.handleBootstrap)
}

// GET /healthz —— 深度健康检查(D8 / P3-1)。
// 检查 store 可用性,返回各组件状态 JSON。
// P1-S7 修复:加鉴权(原无鉴权泄漏 agents 数 + store 错误信息)。
// 浅健康检查(无需鉴权)用 /healthz/simple,深度需鉴权。
func (r *Relay) handleHealthz(w http.ResponseWriter, req *http.Request) {
	id, err := r.authenticate(req)
	if err != nil {
		// 无鉴权时只返回最基本的 "ok"，不泄漏组件信息
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
		return
	}
	status := map[string]any{
		"relay":    "ok",
		"store":    "disabled",
		"agents":   len(r.agents.SnapshotForTenant(id.Tenant)), // 2026 租户加固:租户只见本租户在线数
		"uptime_s": int(time.Since(metrics.StartedAt).Seconds()),
	}
	// V5:附带文件传输指标(快速判断传输健康度)
	snap := metrics.Snapshot()
	status["xfer_uploads"] = snap["xfer_uploads_total"]
	status["xfer_downloads"] = snap["xfer_downloads_total"]
	status["xfer_upload_bytes"] = snap["xfer_upload_bytes"]
	status["xfer_download_bytes"] = snap["xfer_download_bytes"]
	status["xfer_failures"] = snap["xfer_upload_failures"].(int64) + snap["xfer_download_failures"].(int64)
	httpStatus := http.StatusOK
	if r.store != nil {
		// 探测 store：能否查询（不实际读数据）
		if _, err := r.store.ListTasksByStatus(StatusPending); err != nil {
			status["store"] = "error: " + err.Error()
			httpStatus = http.StatusServiceUnavailable
		} else {
			status["store"] = "ok"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	json.NewEncoder(w).Encode(status)
}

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
			if err := r.store.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: time.Now().UnixMilli(), Submitted: id.auditLabel(), Tenant: id.Tenant}); err != nil {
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
	taskType := "" // 审计用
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
	if r.cancelQueuedTask(id, body.TaskID, agentID, taskType, body.Reason) {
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

	// 更新持久化状态（D5：状态机校验，终态不可变更）
	if r.store != nil {
		// 还在途的任务（dispatched / acknowledged）取消之后就不在途了——在途计数要跟着减,
		// 但只在这次取消真的改成了状态时才减:结果抢在前面把它变成终态的话,那一头已经减过。
		wasInFlight := false
		if t, _ := r.store.GetTask(body.TaskID); t != nil {
			wasInFlight = inFlightStatus(t.Status)
		}
		if err := r.store.UpdateTaskStatus(body.TaskID, StatusCancelled); err == nil {
			metrics.Inc("cancelled") // D7
			if wasInFlight {
				r.agents.DecInFlight(agentID)
			}
		}
		// Agent 停掉这条任务后会空出一个位置:留给被拒的任务(位置还没真的空出来也只是被再拒一次)
		r.backlog.slotFreed(agentID)
		r.pumpIfRefused(agentID)
	}
	// 异步批次里的任务被取消:批次别再等它的结果(2026-12-26 第五轮第三十一批;不是批次里的任务什么也不做)
	r.noteBatchOutcome(body.TaskID, false, "任务已取消")
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "task_cancelled", TaskID: body.TaskID, AgentID: agentID, Type: taskType,
			Operator: id.auditLabel(), Detail: cancelAuditDetail("已转发给 Agent", body.Reason), Tenant: id.Tenant})
	}
	log.Printf("[task] 取消 task=%s → agent=%s", body.TaskID, agentID)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"task_id":  body.TaskID,
		"status":   StatusCancelled,
		"agent_id": agentID,
	})
}

// cancelQueuedTask 排队中(pending)的任务直接作废并记审计;任务已经投递出去或已是终态时什么都不做、返回 false。
// 没开持久化(没有存储记录)时也返回 false——那种任务只在投递路径上存在,照旧走 Agent。
func (r *Relay) cancelQueuedTask(id Identity, taskID, agentID, taskType, reason string) bool {
	if r.store == nil {
		return false
	}
	done, err := r.store.CancelIfPending(taskID)
	if err != nil || !done {
		return false
	}
	metrics.Inc("cancelled")
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "task_cancelled", TaskID: taskID, AgentID: agentID, Type: taskType,
			Operator: id.auditLabel(), Detail: cancelAuditDetail("排队中(还没投递),Relay 直接作废", reason), Tenant: id.Tenant})
	}
	log.Printf("[task] 取消排队中的任务 task=%s → agent=%s(没投递过,不用经过 Agent)", taskID, agentID)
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

// GET /api/agents —— 返回在线 Agent(按调用者租户过滤)。
//
// 2026 租户加固:
//   - 正常凭据:admin(无租户)见全量;租户凭据只见本租户 Agent(服务端绑定归属)。
//   - 部署专用 Token:它烘焙在**未鉴权**的 install.ps1 里,视同半公开——只回答
//     「?agent_id=<id> 这一台在不在线」,不带 agent_id 直接 403,且绝不返回主机名/
//     系统/标签/传输画像等任何清单信息(原实现可凭它拉到全局 Agent 清单)。
func (r *Relay) handleListAgents(w http.ResponseWriter, req *http.Request) {
	id, authErr := r.authenticate(req)
	if authErr != nil {
		if !r.installTokenOK(req) {
			writeJSON(w, http.StatusUnauthorized, errMap(authErr))
			return
		}
		agentID := req.URL.Query().Get("agent_id")
		if agentID == "" {
			writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("部署 Token 仅支持 agent_id 单机查询")))
			return
		}
		writeJSON(w, http.StatusOK, r.installProbeView(agentID))
		return
	}
	// P2-10 修复：只调一次 Snapshot（原双次调用有 2x 拷贝开销 + 可能不一致）
	list := r.agents.SnapshotForTenant(id.Tenant)
	// V1:为每个 agent 附带传输画像(ub/db/uc/dc/fc,来自心跳上报)
	agentsWithStats := make([]map[string]any, 0, len(list))
	for _, a := range list {
		entry := map[string]any{
			"agent_id":     a.AgentID,
			"hostname":     a.Hostname,
			"os":           a.OS,
			"version":      a.Version,
			"capabilities": a.Capabilities,
			"tags":         a.Tags,
			"online_since": r.agents.OnlineSince(a.AgentID), // CLI "在线自"列,原漏填恒显"—"
		}
		if stats, ok := r.agents.XferStatsOf(a.AgentID); ok {
			entry["xfer_stats"] = map[string]any{
				"upload_bytes":   stats.UploadBytes,
				"download_bytes": stats.DownloadBytes,
				"upload_count":   stats.UploadCount,
				"download_count": stats.DownloadCount,
				"failed_count":   stats.FailedCount,
			}
		}
		agentsWithStats = append(agentsWithStats, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agents": agentsWithStats,
		"count":  len(agentsWithStats),
	})
}

// installProbeView 部署 Token 的单机探活视图:仅 agent_id,在线才有条目。
// 「不在线」与「从未存在」给同一个答案(空),不提供超出在线存在性的信息。
func (r *Relay) installProbeView(agentID string) map[string]any {
	agents := []map[string]any{}
	if _, online := r.agents.TenantOf(agentID); online {
		agents = append(agents, map[string]any{"agent_id": agentID})
	}
	return map[string]any{"agents": agents, "count": len(agents)}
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

// POST /api/tasks —— 控制台下发任务到指定 Agent。
//
// 请求体即 proto.TaskRequest。Relay 找到目标 Agent 连接后，把任务封装成 Envelope 转发。
func (r *Relay) handlePostTask(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var task proto.TaskRequest
	if !r.readJSONLimited(w, req, &task, taskBodyLimit, "/api/tasks") {
		return
	}
	if task.TaskID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("task_id 不能为空")))
		return
	}
	if task.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 不能为空")))
		return
	}
	if task.Type == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("type 不能为空")))
		return
	}
	// R5 修复：校验 type 在已知集合内，防透传未知类型给 Agent 制造噪音
	if !proto.IsValidTaskType(task.Type) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("未知的任务类型: %s", task.Type)))
		return
	}
	// 2026 角色落地:viewer 只能提交只读型任务(先于对象校验——不向 viewer 泄漏 Agent 是否存在)
	if id.Role == RoleViewer && !viewerTaskTypes[task.Type] {
		log.Printf("[rbac] 拒绝 viewer 下发 %s 类型任务 %s", task.Type, task.TaskID)
		writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("角色 viewer 为只读,只能提交 monitor 类型任务")))
		return
	}
	// 2026 租户加固:对象级授权——目标 Agent 必须归属本租户(admin 全量);
	// 离线/未知 Agent 对非 admin 一律拒绝(fail-closed,防向别家缓存任务)。
	if !r.requireAgentAccess(w, id, task.AgentID) {
		return
	}
	// 短1:高危任务类型 RBAC(power/update)——与其它会产生任务的入口走同一个检查
	if !r.requireTaskTypeRole(w, id, task.Type) {
		return
	}
	// 单帧上限(2026-12-27 第五轮第四十一批,见 tasksize.go):超大的任务在落盘 / 排队之前就拒掉——
	// 排了也投不出去,投出去 Agent 那头会断连接
	if n, tooBig := taskTooLarge(task); tooBig {
		r.rejectOversizedPayload(w, id, task, n, "单发")
		return
	}
	// task_id 由调用方指定,已存在的 ID 一律 409:此前 SaveTask 无条件覆盖——用他人任务的
	// task_id 提交一次,对方记录就划进了自己租户,随后能读到原任务的结果。
	if r.store != nil {
		if existing, _ := r.store.GetTask(task.TaskID); existing != nil {
			writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("task_id %s 已存在", task.TaskID)))
			return
		}
	}
	// C9 命令安全策略校验：拦截高危命令。
	// P1-7 修复(2026-09-14):校验必须在离线缓存分支**之前**——否则高危命令发给
	// 离线 Agent 会以 202 缓存绕过策略,等 Agent 上线由 dispatchPendingTasks
	// 补投时无二次校验,命令直达 Agent(与 P1-1 批量路径绕过同构)。
	if err := r.policy.CheckCommandPayload(task.Type, task.Payload); err != nil {
		log.Printf("[policy] 拦截高危任务 task=%s type=%s: %v", task.TaskID, task.Type, err)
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
		notifyPolicyBlocked(task.AgentID, task.Type, err.Error()) // F11:webhook 告警
		writeJSON(w, http.StatusForbidden, errMap(err))
		return
	}
	// H-2:离线分支——缓存为 pending,Agent 上线后由 dispatchPendingTasks 补投。
	//
	// 2026 修复(既有缺陷,非本次加固引入):原实现在这里直接 202「任务已缓存待投递」并返回,
	// 而下面 C4 的 SaveTask 在它之后——**任务从未落盘**。CLI 还会据此打印「已缓存,上线后
	// 自动投递」,实际是被静默丢弃,连审计都没有。现在真正落盘;未启用持久化时如实拒绝,
	// 不再假称已缓存。补投时仍过 dispatchTask 的租户中央闸(只经同租户连接投递)。
	conn := r.agents.Conn(task.AgentID)
	caps := r.agentCapabilities(task.AgentID)
	if conn == nil {
		// 已知能力的 Agent 不支持该类型 → 400(缓存一个永远无法执行的任务没有意义)
		if len(caps) > 0 && !r.agentSupports(task.AgentID, task.Type) {
			writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent %s 不支持任务类型 %s (能力: %v)", task.AgentID, task.Type, caps)))
			return
		}
		if r.store == nil {
			writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("agent 离线,且持久化未启用,无法缓存任务")))
			return
		}
		now := time.Now().UnixMilli()
		queued := StoredTask{
			Request: task, Status: StatusPending, Attempt: 0,
			CreatedAt: now, UpdatedAt: now,
			Submitted: id.auditLabel(),
			Tenant:    id.Tenant,
		}
		// 新建走 CreateTask:前面那次查重与这里的写入之间没有互斥,并发的同 ID 提交会全部过查重——
		// CreateTask 在同一个写事务里「不存在才建」
		if err := r.store.CreateTask(queued); err != nil {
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
		writeJSON(w, http.StatusAccepted, map[string]any{
			"task_id": task.TaskID, "status": StatusPending, "agent_id": task.AgentID,
			"message": "agent 离线,任务已缓存待投递",
		})
		return
	}
	if !r.agentSupports(task.AgentID, task.Type) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent %s 不支持任务类型 %s (能力: %v)", task.AgentID, task.Type, caps)))
		return
	}

	// C4 持久化：先存为 pending（即使 Agent 离线也不丢）。新建走 CreateTask——前面那次查重与这里的写入之间
	// 没有互斥,并发的同 ID 提交会全部过查重;CreateTask 在同一个写事务里「不存在才建」。
	now := time.Now().UnixMilli()
	stored := StoredTask{
		Request:   task,
		Status:    StatusPending,
		Attempt:   0,
		CreatedAt: now,
		UpdatedAt: now,
		Submitted: id.auditLabel(), // 2026 租户加固:启用预留的提交者字段
		Tenant:    id.Tenant,
	}
	if r.store != nil {
		if err := r.store.CreateTask(stored); err != nil {
			if errors.Is(err, taskstore.ErrTaskExists) {
				writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("task_id %s 已存在", task.TaskID)))
				return
			}
			log.Printf("[task] 持久化失败(继续投递): %v", err)
		}
	}

	// C9 审计：记录任务提交(2026 租户加固:记 Operator/Tenant)——建成了才记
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

	// S3 修复:能力感知路由——校验 Agent 是否支持该任务类型(在投递前,不管在线否)
	// 避免向不支持 browse 的 Agent 投递 browse,浪费投递配额
	if !r.agentSupports(task.AgentID, task.Type) {
		log.Printf("[task] Agent %s 不支持任务类型 %s,拒绝", task.AgentID, task.Type)
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent %s 不支持任务类型 %s (能力: %v)",
			task.AgentID, task.Type, r.agentCapabilities(task.AgentID))))
		return
	}

	if err := r.dispatchTask(conn, task); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("转发任务失败: %w", err)))
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"task_id":  task.TaskID,
		"status":   StatusDispatched,
		"agent_id": task.AgentID,
	})
}

// dispatchWritten 测试接缝:任务帧写进 WS 之后、收尾之前的通知点(nil = 什么都不做)。
// Agent 的回帧(ACK / NACK / result)可能比收尾先到;测试用它把收尾挡住,确定性地排出这个先后。
var dispatchWritten func(taskID string)

// dispatchWrite 测试接缝:替换「把任务帧写进 WS」这一步(nil = 真的写)。
// 测试用它确定性地模拟写失败——真把连接弄断的话,断开与补投谁先谁后要看调度。
var dispatchWrite func(conn *wsConn, ctx context.Context, env proto.Envelope) error

// dispatchTask 把任务封装为 Envelope 并转发给 Agent,更新持久化状态为 dispatched。
func (r *Relay) dispatchTask(conn *wsConn, task proto.TaskRequest) error {
	_, err := r.deliverTask(conn, task)
	return err
}

// deliverTask 投递一条任务,返回这次调用是不是真的把它投出去了(false + nil = 别的路径刚好抢先
// 投了同一条任务——它在路上,不算失败;补投据此知道自己的凭据没花出去)。
//
// P0-C3 修复:投递前 CAS 占坑(CASDispatchToPending),只允许 pending→dispatched。
// 防止 reaper.tryRedispatch 与 dispatchPendingTasks 并发向 Agent 发同一任务两次。
func (r *Relay) deliverTask(conn *wsConn, task proto.TaskRequest) (bool, error) {
	// 信封先于一切构造:构造失败时任务还留在 pending,不占坑、不计在途
	env, err := proto.NewEnvelope(proto.TypeTaskRequest, "relay", task.AgentID, task)
	if err != nil {
		return false, err
	}
	existed := false // store 里本来就有这条任务(与「不经持久化的调用方」区分)
	if r.store != nil {
		existing, _ := r.store.GetTask(task.TaskID)
		existed = existing != nil
		if existed {
			// 2026 租户加固·中央闸:租户任务只经**同租户**连接投递。这是全部投递路径
			// (直接下发/离线补投/reaper 重投/batch 重试/DAG/cron)的唯一咽喉——
			// 即使某条路径的目标解析有疏漏,任务也出不了本租户。admin 域任务不受限。
			// 必须在 CAS 之前:被拒的投递不改任务状态(留在 pending)。
			// 判据在 taskPassesGate(backlog.go):补投挑任务用的是同一条。
			if !taskPassesGate(*existing, conn) {
				connTenant := ""
				if conn != nil {
					connTenant = conn.tenant
				}
				log.Printf("[tenant] 拒绝投递 task=%s: 任务归属租户 %q 与连接租户 %q 不符",
					task.TaskID, existing.Tenant, connTenant)
				return false, fmt.Errorf("任务 %s 归属租户与目标连接不符", task.TaskID)
			}
			// 单帧上限兜底(2026-12-27 第五轮第四十一批,见 tasksize.go):闸之前排进存储的超大任务在这里转 failed,
			// 不发帧——发出去 Agent 那头会断连接,没 ACK、reaper 回退重投、再断,直到投递次数用完。
			// 留 dispatchSlackBytes 的余量:入口只按类型 + 载荷量过,别把入口收下的任务在这里判成过大
			if len(env.Payload) > maxTaskPayloadBytes+dispatchSlackBytes {
				r.failOversizedTask(task, len(env.Payload))
				return false, fmt.Errorf("%w: %s(%d 字节),已转 failed", errTaskTooLarge, task.TaskID, len(env.Payload))
			}
			// E2/W1:maxAttempts 兜底,防 poison task 无限重投
			if existing.Attempt >= MaxTaskAttempts {
				log.Printf("[task] task=%s 达到最大投递次数 %d,转 failed", task.TaskID, MaxTaskAttempts)
				r.store.UpdateTaskStatus(task.TaskID, StatusFailed)
				r.store.SaveResult(task.TaskID, proto.TaskResult{
					TaskID: task.TaskID, Success: false,
					Error: fmt.Sprintf("达到最大投递次数 %d", MaxTaskAttempts),
				})
				metrics.Inc("failed")
				if r.audit != nil {
					r.audit.Log(AuditEntry{Event: "task_max_attempts", TaskID: task.TaskID, Detail: fmt.Sprintf("超过 %d 次", MaxTaskAttempts)})
				}
				return false, fmt.Errorf("任务 %s 超过最大投递次数", task.TaskID)
			}
		}
		// P0-C3:CAS 占坑——只允许 pending→dispatched,防止并发重复投递
		// 已 dispatched/acknowledged/终态的任务跳过(返回 error,调用方可 log 后继续)
		if err := r.store.CASDispatchToPending(task.TaskID); err != nil {
			// 别的路径(空位补投 / reaper 重投 / 重连补投)刚好先把这条任务投出去了:它已经在路上,
			// 当作投递成功。报错的话 POST /api/tasks 会回 502「转发任务失败」——任务其实在跑。
			// 终态(已取消 / 已失败)的仍然报错。
			if cur, _ := r.store.GetTask(task.TaskID); cur != nil && inFlightStatus(cur.Status) {
				log.Printf("[task] task=%s 已被别的路径投递(状态 %s),不重复下发", task.TaskID, cur.Status)
				return false, nil
			}
			log.Printf("[task] task=%s 已被并发投递或终态,跳过: %v", task.TaskID, err)
			return false, err
		}
		// 在途 +1 要在帧写出去**之前**:Agent 拒收 / 回结果可以快到赶在下发的收尾之前——
		// 先减后加的话,减的那一下被钳在 0,任务结束了在途却还多 1。
		r.agents.IncInFlight(task.AgentID) // H2
	}
	// 不经持久化的超大任务(没地方记失败):同样不发帧
	if len(env.Payload) > maxTaskPayloadBytes+dispatchSlackBytes {
		return false, fmt.Errorf("%w: %s(%d 字节)", errTaskTooLarge, task.TaskID, len(env.Payload))
	}

	// 用独立 ctx(不绑请求生命周期,因 Agent 可能慢)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var werr error
	if dispatchWrite != nil {
		werr = dispatchWrite(conn, ctx, env)
	} else {
		werr = conn.writeJSON(ctx, env)
	}
	if werr != nil {
		// WS 写失败:这次投递不算(状态回 pending、在途减回去)。错误带着「没写出去」的标记——
		// 补投据此停下等重连;别的失败(这一条任务过不了这条连接)是跳过去看下一个
		r.undoDispatch(task)
		return false, fmt.Errorf("%w: %w", errTaskNotWritten, werr)
	}
	if dispatchWritten != nil {
		dispatchWritten(task.TaskID)
	}
	// 更新持久化状态
	if r.store != nil {
		cur, _ := r.store.GetTask(task.TaskID)
		if cur == nil && !existed {
			// 条目一直不存在(不经持久化的调用方):建一条
			now := time.Now().UnixMilli()
			cur = &StoredTask{Request: task, Status: StatusDispatched, Attempt: 1, CreatedAt: now, UpdatedAt: now}
			_ = r.store.SaveTask(*cur)
		}
		// 条目本来就有的时候这里**不回写**:CAS 已经一步记好了状态 / 次数 / 时间。曾经还会再存一份
		// dispatched 快照——Attempt 被记两次(MaxTaskAttempts=5 实际只允许投 3 次),夹在写帧与回写之间
		// 到达的 ACK / NACK / result 还会被盖回 dispatched(任务被执行第二次、被拒的任务要等 reaper 超时才重投)。
		metrics.Inc("dispatched")
		if cur == nil {
			log.Printf("[task] 下发 task=%s type=%s → agent=%s", task.TaskID, task.Type, task.AgentID)
		} else {
			log.Printf("[task] 下发 task=%s type=%s → agent=%s (attempt=%d)", task.TaskID, task.Type, task.AgentID, cur.Attempt)
		}
	} else {
		log.Printf("[task] 下发 task=%s type=%s → agent=%s", task.TaskID, task.Type, task.AgentID)
	}
	return true, nil
}

// agentSupports 检查 Agent 是否支持任务类型(S3 能力感知路由)。
func (r *Relay) agentSupports(agentID, taskType string) bool {
	return r.agents.Supports(agentID, taskType)
}

// agentCapabilities 返回 Agent 能力列表。
func (r *Relay) agentCapabilities(agentID string) []string {
	return r.agents.Capabilities(agentID)
}

// dispatchPendingTasks 在 Agent 上线时调用:找出该 Agent 的 pending 任务并全部投递。
// 上线这一次不受凭据限制(修前只有这一条补投途径);超出的会被 Agent 拒收,之后由 backlog 调度——
// 见 backlog.go。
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

// recoverInFlightTasks 在 Relay 启动时调用：把 dispatched 但未 ACK 的任务重新投递。
// 修复 R2：Relay 重启后内存丢失，但持久化的 dispatched 任务可重投。
//
// P1-5 修复：只重置 StatusDispatched（Agent 未 ACK），**不动 StatusAcknowledged**。
// acknowledged 表示 Agent 已收到正在执行，重投会导致重复执行（即使有幂等兜底，
// Agent 重启后幂等缓存也空了）。acknowledged 任务由 reaper 按超时阈值单独处理。
func (r *Relay) recoverInFlightTasks() {
	if r.store == nil {
		return
	}
	// 只恢复 dispatched（未 ACK），acknowledged 保持原状
	dispatched, err := r.store.ListTasksByStatus(StatusDispatched)
	if err != nil {
		log.Printf("[task] 恢复在途任务查询失败: %v", err)
		return
	}
	if len(dispatched) > 0 {
		log.Printf("[task] 发现 %d 个未 ACK 的 dispatched 任务待恢复", len(dispatched))
	}
	for _, t := range dispatched {
		t.Status = StatusPending
		_ = r.store.SaveTask(t)
	}
}

// GET /api/events —— SSE 推送实时事件给控制台。
//
// 事件流格式：
//
//	event: agent_online
//	data: {"agent_id":"...",...}
//
//	event: task_result
//	data: {"task_id":"...","success":true,...}
func (r *Relay) handleSSE(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // Nginx 关闭缓冲

	// P1-C4 修复:SSE 写超时改为 per-write(每次写前重置 deadline),
	// 而非绝对 deadline(旧实现连接 30s 后所有写 deadline exceeded 静默丢事件)。
	rc := http.NewResponseController(w)
	defer rc.SetWriteDeadline(time.Time{}) // 清除 deadline

	// P1 集成 SubscribeWithFilter:支持 ?events= 过滤,减少无关事件推送
	// 用法: GET /api/events?events=task_result,agent_online
	eventsParam := req.URL.Query().Get("events")
	var subID string
	var ch <-chan Event
	if eventsParam != "" {
		filter := make(map[string]bool)
		for _, e := range strings.Split(eventsParam, ",") {
			filter[strings.TrimSpace(e)] = true
		}
		subID, ch = r.console.SubscribeWithFilter(64, filter)
	} else {
		subID, ch = r.console.Subscribe(64)
	}
	defer r.console.Unsubscribe(subID)
	log.Printf("[sse] 控制台订阅 %s 建立连接 (filter=%s)", subID, eventsParam)

	// 先推一个 hello 事件,便于客户端确认连接建立
	rc.SetWriteDeadline(time.Now().Add(30 * time.Second)) // per-write
	writeSSE(w, flusher, "hello", map[string]any{"sub_id": subID})
	flusher.Flush()

	notify := req.Context().Done()
	for {
		select {
		case <-notify:
			log.Printf("[sse] 控制台订阅 %s 断开", subID)
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			// 2026 租户加固:事件按 Agent 归属过滤——带 AgentID 的事件只发本租户/admin;
			// 事件按 Agent 归属过滤——租户订阅者只收**带 AgentID 且归属本租户**的事件。
			// 空 AgentID 的事件对租户一律不投:正常业务里没有本来就不带 AgentID 的事件,
			// "relay 级事件发所有人"这条豁免实际只会放过未注册连接注入的流量
			// (服务端现已丢弃注册前的帧,这里是第二道闸)。
			// 归属取服务端绑定:在线看注册表,离线(agent_offline 本身、迟到的 task_result)
			// 回落持久绑定——本租户自己 Agent 的离线事件照常送达;他租户/未知 Agent 一律不投。
			if id.Tenant != "" {
				if ev.AgentID == "" {
					continue
				}
				tenant, known := r.agentBoundTenant(ev.AgentID)
				if !known || tenant != id.Tenant {
					continue
				}
			}
			// P1-C4:每次写前重置 deadline(空闲超时,而非连接绝对超时)
			rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if writeSSEErr(w, flusher, ev.Kind, map[string]any{
				"agent_id": ev.AgentID,
				"data":     ev.Payload,
				"ts":       ev.TS,
			}) {
				return // 写失败,退出
			}
			flusher.Flush()
		}
	}
}

// writeSSEErr 写 SSE 事件并返回是否出错(用于决定是否退出循环)。
func writeSSEErr(w http.ResponseWriter, _ http.Flusher, event string, data any) bool {
	payload, err := json.Marshal(data)
	if err != nil {
		return false // marshal 失败不算写失败
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload); err != nil {
		return true // 写失败(客户端断开)
	}
	return false
}

// --- HTTP 辅助 ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errMap(err error) map[string]any {
	return map[string]any{"error": err.Error()}
}

// randSuffix 生成 n 字符的十六进制随机后缀,用于 taskID 去重。
// uniqueNano 任务 ID 里的「纳秒戳」:进程内严格递增(uniq.Nano)。做成变量是为了测试能换成不动的时钟。
var uniqueNano = uniq.Nano

func randSuffix(n int) string {
	// 此前是「连续调 n 次 time.Now()、各取 4 个位」:名字叫随机,其实是时钟位——Windows 上连续调用拿到
	// 同一个值,「随机后缀」每次都一样。现在用系统随机源;读不到时退化为 uniqueNano 的低位(仍不重复)。
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		for i := range b {
			b[i] = "0123456789abcdef"[byte(uniqueNano()>>(uint(i)*4))&0xf]
		}
		return string(b)
	}
	for i := range b {
		b[i] = "0123456789abcdef"[b[i]&0xf]
	}
	return string(b)
}

func writeSSE(w http.ResponseWriter, _ http.Flusher, event string, data any) {
	payload, _ := json.Marshal(data)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload)
}

// POST /api/agents/unbind —— 全局 admin 解除某 agentID 的归属绑定。
// 绑定此前只增不删:ID 一旦被错绑(或机器转手、"认领"了不该认领的 ID)只能停机手改 bbolt。
// 解除后该 ID 回到"从未见过"的状态,下一次注册重新落绑定;正在线的那条连接不受影响。
// 请求体: {"agent_id":"..."};响应: {"agent_id":"...","unbound":true}
func (r *Relay) handleUnbindAgent(w http.ResponseWriter, req *http.Request) {
	id, ok := r.identityOf(req)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("无效的鉴权 token")))
		return
	}
	if !isGlobalAdmin(id) {
		writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("该操作仅全局 admin 可执行")))
		return
	}
	var body struct {
		AgentID string `json:"agent_id"`
	}
	if !r.readJSONLimited(w, req, &body, jsonBodyLimit, "/api/agents/unbind") {
		return
	}
	if body.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 不能为空")))
		return
	}
	existed, err := r.unbindAgent(body.AgentID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	if !existed {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 没有绑定", body.AgentID)))
		return
	}
	log.Printf("[tenant] 已解除 agent %s 的归属绑定 (by %s)", body.AgentID, id.auditLabel())
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "agent_unbound", AgentID: body.AgentID, Operator: id.auditLabel(), Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent_id": body.AgentID, "unbound": true})
}

// GET /api/agents/bindings —— 全局 admin 枚举全部归属绑定(agentID → 租户;"" = admin 域)。
// 没有它,admin 无从发现某个 ID 已被哪个租户认领。
func (r *Relay) handleListAgentBindings(w http.ResponseWriter, req *http.Request) {
	id, ok := r.identityOf(req)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("无效的鉴权 token")))
		return
	}
	if !isGlobalAdmin(id) {
		writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("该操作仅全局 admin 可执行")))
		return
	}
	bindings, err := r.listAgentBindings()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bindings": bindings, "count": len(bindings)})
}

// POST /api/enroll-token —— 管理员为指定 agentID 生成一次性注册令牌（C7）。
//
// 请求体: {"agent_id": "agent-host01"}
// 响应: {"agent_id":"...", "token":"<32字节hex>", "expires_in":3600}
func (r *Relay) handleGenEnrollToken(w http.ResponseWriter, req *http.Request) {
	// RequireRole("agent.enroll-token") 已完成鉴权并把身份写入上下文。
	id, ok := r.identityOf(req)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("无效的鉴权 token")))
		return
	}
	if r.ca == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("CA 未启用")))
		return
	}
	var body struct {
		AgentID string `json:"agent_id"`
	}
	if !r.readJSONLimited(w, req, &body, jsonBodyLimit, "/api/enroll-token") {
		return
	}
	if body.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 不能为空")))
		return
	}
	// 2026 租户加固:租户内的 admin 只能给自己租户(或尚未绑定)的 Agent 签发注册令牌。
	// 注册令牌 → 该 ID 的客户端证书;证书在 mTLS 数据面连接上就是身份本身,
	// 给别家已绑定的 ID 签证等于可能把正主的文件传输挂到冒充者的连接上。
	// 判定用 mayClaimAgent 而非 requireAgentAccess:这里的目标恰恰是尚未接入的新 Agent,
	// 「未知即拒」会把租户接入自己的新机器一并挡掉。
	if !r.mayClaimAgent(id, body.AgentID) {
		log.Printf("[tenant] 拒绝为 Agent %s 签发注册令牌(调用者租户 %q 不匹配)", body.AgentID, id.Tenant)
		writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("无权访问该 Agent")))
		return
	}
	token, err := r.ca.GenerateEnrollmentToken(body.AgentID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "enroll_token_issued", AgentID: body.AgentID, Operator: id.auditLabel(), Tenant: id.Tenant})
	}
	log.Printf("[ca] 为 %s 生成注册令牌", body.AgentID)
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id":   body.AgentID,
		"token":      token,
		"expires_in": 3600,
	})
}

// POST /api/enroll —— Agent 用一次性令牌 + CSR 换取客户端证书（C7）。
//
// 请求体: proto.Enroll
// 响应: proto.EnrollResp
func (r *Relay) handleEnroll(w http.ResponseWriter, req *http.Request) {
	if r.ca == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("CA 未启用")))
		return
	}
	var enroll proto.Enroll
	if !r.readJSONLimited(w, req, &enroll, enrollBodyLimit, "/api/enroll") {
		return
	}
	if enroll.AgentID == "" || enroll.Token == "" || enroll.CSRPEM == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id/token/csr_pem 不能为空")))
		return
	}

	// 校验令牌（一次性，校验后作废）
	if !r.ca.ValidateEnrollmentToken(enroll.Token, enroll.AgentID) {
		log.Printf("[ca] 注册拒绝: 无效令牌 agent=%s", enroll.AgentID)
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("无效或已使用的注册令牌")))
		return
	}

	// 签发证书（24h）
	const certTTL = 24 * time.Hour
	certPEM, err := r.ca.SignAgentCSR([]byte(enroll.CSRPEM), enroll.AgentID, certTTL)
	if err != nil {
		log.Printf("[ca] 签发失败 agent=%s: %v", enroll.AgentID, err)
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}

	resp := proto.EnrollResp{
		AgentID:   enroll.AgentID,
		CertPEM:   string(certPEM),
		CAPEM:     string(r.ca.CAPEM()),
		ExpiresAt: time.Now().Add(certTTL).Unix(),
		Success:   true,
	}
	log.Printf("[ca] 签发证书 agent=%s (24h)", enroll.AgentID)
	writeJSON(w, http.StatusOK, resp)
}

// POST /api/agents/revoke —— 撤销 Agent 证书（G2/A2 修复）。
//
// 请求体: {"agent_id": "agent-prod-01"}
// 撤销后该 Agent 的 mTLS 握手会被 VerifyPeerCertificate 钩子拒绝（CRL 校验）。
// 撤销状态持久化到 ca-state.json，Relay 重启不丢失。
func (r *Relay) handleRevokeAgent(w http.ResponseWriter, req *http.Request) {
	if err := r.authorize(req); err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.ca == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("CA 未启用")))
		return
	}
	var body struct {
		AgentID string `json:"agent_id"`
	}
	if !r.readJSONLimited(w, req, &body, jsonBodyLimit, "/api/agents/revoke") {
		return
	}
	if body.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 不能为空")))
		return
	}
	// 2026 租户加固:吊销证书 = 让该 Agent 永久掉线。RequireRole("agent.revoke") 只管角色,
	// 租户内的 admin 角色原本可凭 ID 吊销**别家** Agent 的证书(跨租户拒绝服务)。
	id, ok := r.identityOf(req)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("无效的鉴权 token")))
		return
	}
	if !r.requireAgentAccess(w, id, body.AgentID) {
		return
	}

	r.ca.RevokeAgent(body.AgentID)
	// C3 修复：撤销后主动关闭 WS 连接（踢下线）。
	// 已建立的 mTLS 连接不会被 CRL 中断（握手已过），必须主动断开。
	// Agent 重连时在握手阶段被 CRL 拒绝。
	conn := r.agents.Conn(body.AgentID)
	if conn != nil {
		conn.close(websocket.StatusPolicyViolation, "certificate revoked")
	}
	r.agents.Unregister(body.AgentID, conn)
	r.backlog.forget(body.AgentID)
	r.console.Broadcast(Event{
		Kind:    proto.TypeAgentOffline,
		AgentID: body.AgentID,
		TS:      time.Now().UnixMilli(),
	})
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "agent_revoked", AgentID: body.AgentID, Operator: id.auditLabel(), Detail: "证书撤销", Tenant: id.Tenant})
	}
	notifyAgentRevoked(body.AgentID) // F11:webhook 告警(证书撤销)
	log.Printf("[ca] 撤销 Agent %s 证书", body.AgentID)
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id": body.AgentID,
		"status":   "revoked",
	})
}

// validCronRuleID 规则 ID 进 URL 路径与 bbolt 键:只允许字母、数字、. _ -,最长 64。
func validCronRuleID(id string) bool {
	if id == "" || len(id) > 64 || strings.Trim(id, ".") == "" { // ".", ".." 会被 URL 路径清洗吃掉
		return false
	}
	for i := 0; i < len(id); i++ {
		if !cronIDChar(id[i]) {
			return false
		}
	}
	return true
}

func cronIDChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
}

// --- H2 定时任务 ---

// GET /api/crons —— 列出定时规则(按调用者租户过滤)。
func (r *Relay) handleListCrons(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.scheduler == nil {
		writeJSON(w, http.StatusOK, map[string]any{"crons": []any{}, "enabled": false})
		return
	}
	rules := r.scheduler.ListRules()
	if id.Tenant != "" { // 2026 租户加固:只保留本租户规则(旧规则无租户 → 仅 admin 可见)
		visible := make([]CronRule, 0, len(rules))
		for _, rl := range rules {
			if rl.Tenant == id.Tenant {
				visible = append(visible, rl)
			}
		}
		rules = visible
	}
	writeJSON(w, http.StatusOK, map[string]any{"crons": rules, "count": len(rules), "enabled": true})
}

// POST /api/crons —— 新建定时规则。
func (r *Relay) handleAddCron(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.scheduler == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("调度器未启用")))
		return
	}
	var rule CronRule
	raw, err := io.ReadAll(io.LimitReader(withIdleTimeout(w, req), cronBodyLimit+1))
	if err != nil {
		if bodyTimedOut(err) {
			writeBodyTimeout(w, "/api/crons")
			return
		}
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("请求体读取失败: %w", err)))
		return
	}
	// 请求体超上限:413 并说清上限(2026-12-27 第五轮第四十一批)。修前读满 1 MiB 就截断,接着按「JSON 解析失败」
	// 回 400——调用方照着「请求体解析失败」改不出来。
	if len(raw) > cronBodyLimit {
		log.Printf("[cron] 拒绝超大请求体: %d 字节 > 上限 %d 字节", len(raw), cronBodyLimit)
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "task_oversized", Operator: id.auditLabel(), Detail: fmt.Sprintf("定时规则请求体:%d 字节,上限 %d MiB", len(raw), cronBodyLimit>>20), Tenant: id.Tenant})
		}
		writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("请求体过大:超过 %d MiB(定时规则连载荷一起的上限;大脚本请走文件传输,在 Agent 上落地后再执行)", cronBodyLimit>>20)))
		return
	}
	if err := json.Unmarshal(raw, &rule); err != nil {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("请求体解析失败: %w", err)))
		return
	}
	if rule.CronExpr == "" || rule.AgentID == "" || rule.TaskType == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("cron_expr/agent_id/task_type 不能为空")))
		return
	}
	if !proto.IsValidTaskType(rule.TaskType) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("未知的任务类型: %s", rule.TaskType)))
		return
	}
	// 2026 租户加固:cron 是持久化定时执行——目标 Agent 归属校验 + 规则记录租户(派生任务继承)
	if !r.requireAgentAccess(w, id, rule.AgentID) {
		return
	}
	if !r.requireTaskTypeRole(w, id, rule.TaskType) {
		return
	}
	// P0-S2 修复:cron 规则必须经过命令策略校验(原来完全绕过)
	// cron 是持久化执行,绕过策略 = 永久后门,危害比单次任务更大
	if err := r.policy.CheckCommandPayload(rule.TaskType, rule.Payload); err != nil {
		log.Printf("[policy] 拦截高危 cron 规则 agent=%s type=%s: %v", rule.AgentID, rule.TaskType, err)
		metrics.Inc("blocked")
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "cron_blocked", AgentID: rule.AgentID, Type: rule.TaskType, Operator: id.auditLabel(), Detail: err.Error(), Tenant: id.Tenant})
		}
		writeJSON(w, http.StatusForbidden, errMap(err))
		return
	}
	// 生成 ID;调用方给了 ID 就必须是安全的——它进 URL 路径(DELETE /api/crons/{id})与 bbolt 键,
	// 带斜杠 / 空白的 ID 建出来就删不掉
	if rule.ID == "" {
		// 纳秒戳(uniqueNano):此前是毫秒戳——Windows 上系统时间隔一阵才走一格,脚本连着建规则会拿到同一个 ID,
		// 第二条被当成「规则 ID 已存在」回 409(调用方根本没给 ID)
		rule.ID = "cron-" + fmt.Sprint(uniqueNano())
	} else if !validCronRuleID(rule.ID) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("规则 ID 只能由字母、数字、. _ - 组成,最长 64 个字符")))
		return
	}
	rule.Tenant = id.Tenant // 服务端维护,请求体声明不参与
	// enabled 省略 = 启用,显式 false = 禁用。CronRule.Enabled 是 bool,解码后两者无法区分,
	// 所以单独看一眼请求体里有没有这个字段;CLI 的 --disabled 另带 CreatedAt<0 标记(兼容)。
	var probe struct {
		Enabled *bool `json:"enabled"`
	}
	_ = json.Unmarshal(raw, &probe)
	if (probe.Enabled != nil && !*probe.Enabled) || rule.CreatedAt < 0 {
		rule.CreatedAt = -1 // AddRule 识别为「创建为禁用」
	} else {
		rule.CreatedAt = 0
	}
	if err := r.scheduler.AddRule(rule); err != nil {
		if errors.Is(err, errCronRuleExists) {
			writeJSON(w, http.StatusConflict, errMap(err))
			return
		}
		writeJSON(w, http.StatusBadRequest, errMap(err))
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "cron_added", AgentID: rule.AgentID, Operator: id.auditLabel(), Detail: rule.CronExpr, Tenant: id.Tenant})
	}
	// 回落库后的规则(ID / enabled / created_at 已由调度器定稿),不回显请求体
	if stored, ok := r.scheduler.GetRule(rule.ID); ok {
		rule = stored
	}
	writeJSON(w, http.StatusCreated, rule)
}

// DELETE /api/crons/{id} —— 删除定时规则。规则攒下的、还没投递的任务一并作废(应答里给条数)。
//
// 2026-12-27 第五轮第四十批:
//   - 删一条不存在的规则回 404(修前 admin 回 200 deleted:true——CLI 的 `cron delete <写错的 ID>` 照样打印「已删除」;
//     租户凭据那条路本来就回 404,两边不一致);
//   - 修前只动规则本身:Agent 离线期间攒下的任务原样留在 pending,Agent 一上线全部执行
//     (真机:离线 7 秒攒 3 条,删规则,上线后 3 条全跑完)。删规则 = 这个规则不再执行。
func (r *Relay) handleDeleteCron(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	ruleID := strings.TrimPrefix(req.URL.Path, "/api/crons/")
	if ruleID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("缺少规则 ID")))
		return
	}
	if r.scheduler == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("调度器未启用")))
		return
	}
	// 2026 租户加固:非本租户的规则按不存在处理
	rule, ok := r.scheduler.GetRule(ruleID)
	if !ok || (id.Tenant != "" && rule.Tenant != id.Tenant) {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("规则不存在")))
		return
	}
	if err := r.scheduler.RemoveRule(ruleID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	cancelled := r.cancelQueuedCronTasks(ruleID, id.auditLabel())
	if r.audit != nil {
		detail := ruleID
		if cancelled > 0 {
			detail += fmt.Sprintf(" · 一并作废排队中的任务 %d 条", cancelled)
		}
		r.audit.Log(AuditEntry{Event: "cron_deleted", Operator: id.auditLabel(), Detail: detail, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": ruleID, "deleted": true, "cancelled_pending": cancelled})
}

// cancelQueuedCronTasks 作废某条规则攒下的、还没投递的任务(它们的提交者是 "cron:<规则 ID>")。返回作废了几条。
// 已经投递出去(dispatched / acknowledged)与已经结束的不动——那些是规则还在的时候开始的。
func (r *Relay) cancelQueuedCronTasks(ruleID, operator string) int {
	if r.store == nil {
		return 0
	}
	pending, err := r.store.ListTasksByStatus(StatusPending)
	if err != nil {
		log.Printf("[cron] 删规则 %s 之后查排队任务失败: %v", ruleID, err)
		return 0
	}
	by := "cron:" + ruleID
	n := 0
	for _, t := range pending {
		if t.Submitted != by {
			continue
		}
		done, err := r.store.CancelIfPending(t.Request.TaskID)
		if err != nil {
			log.Printf("[cron] 作废规则 %s 的排队任务 %s 失败: %v", ruleID, t.Request.TaskID, err)
			continue
		}
		if !done {
			continue // 刚被投出去:算规则还在时开始的
		}
		n++
		metrics.Inc("cancelled")
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "task_cancelled", TaskID: t.Request.TaskID, AgentID: t.Request.AgentID, Type: t.Request.Type,
				Operator: operator, Detail: "规则 " + ruleID + " 已删除,排队中(还没投递)的任务一并作废", Tenant: t.Tenant})
		}
	}
	return n
}

// POST /api/crons/{id}/enable、/disable —— 启用 / 禁用定时规则(2026-12-27 第五轮第四十批)。
//
// 此前没有这条路:`cron add -disabled` 建出来的规则只能删了重建。启用 = 今后会定时执行,所以与新建规则走同一道闸:
// 目标 Agent 归属、任务类型的角色、命令策略(规则建好之后策略可能收紧过——建规则时查、启用时不查,
// 收紧之前建的规则一启用就是绕过)。
func (r *Relay) handleSetCronEnabled(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.scheduler == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("调度器未启用")))
		return
	}
	ruleID := req.PathValue("id")
	if ruleID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("缺少规则 ID")))
		return
	}
	enabled := strings.HasSuffix(req.URL.Path, "/enable")
	rule, ok := r.scheduler.GetRule(ruleID)
	if !ok || (id.Tenant != "" && rule.Tenant != id.Tenant) {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("规则不存在")))
		return
	}
	if enabled {
		if !r.requireAgentAccess(w, id, rule.AgentID) {
			return
		}
		if !r.requireTaskTypeRole(w, id, rule.TaskType) {
			return
		}
		// 单帧上限与新建规则同一道(规则可能是闸之前建下的;见 tasksize.go)
		if n, tooBig := payloadTooLarge(rule.TaskType, rule.Payload); tooBig {
			r.rejectOversizedPayload(w, id, proto.TaskRequest{Type: rule.TaskType, Payload: rule.Payload, AgentID: rule.AgentID}, n, "定时规则 "+ruleID)
			return
		}
		if err := r.policy.CheckCommandPayload(rule.TaskType, rule.Payload); err != nil {
			log.Printf("[policy] 拦截启用 cron 规则 agent=%s type=%s: %v", rule.AgentID, rule.TaskType, err)
			metrics.Inc("blocked")
			if r.audit != nil {
				r.audit.Log(AuditEntry{Event: "cron_blocked", AgentID: rule.AgentID, Type: rule.TaskType, Operator: id.auditLabel(), Detail: err.Error(), Tenant: id.Tenant})
			}
			writeJSON(w, http.StatusForbidden, errMap(err))
			return
		}
	}
	if err := r.scheduler.SetEnabled(ruleID, enabled); err != nil {
		if errors.Is(err, errCronRuleNotFound) {
			writeJSON(w, http.StatusNotFound, errMap(err))
			return
		}
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	event := "cron_disabled"
	if enabled {
		event = "cron_enabled"
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: event, AgentID: rule.AgentID, Operator: id.auditLabel(), Detail: ruleID, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": ruleID, "enabled": enabled})
}

// --- H3 交互式终端 REST ---

// POST /api/shell/open —— 开启终端会话。
// 请求体: {"agent_id":"...", "cols":80, "rows":24, "shell":"powershell"}
func (r *Relay) handleShellOpen(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		AgentID string `json:"agent_id"`
		Cols    int    `json:"cols"`
		Rows    int    `json:"rows"`
		Shell   string `json:"shell"`
	}
	if !r.readJSONLimited(w, req, &body, jsonBodyLimit, "/api/shell/open") {
		return
	}
	if body.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 不能为空")))
		return
	}
	// 2026 租户加固:shell 是高危通道——目标 Agent 必须归属本租户(admin 全量)
	if !r.requireAgentAccess(w, id, body.AgentID) {
		return
	}
	conn := r.agents.Conn(body.AgentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", body.AgentID)))
		return
	}
	// 纳秒戳(uniqueNano):此前是裸 time.Now——Windows 上同时打开的两个会话会拿到同一个 ID,Agent 侧与
	// Relay 的会话表按 ID 认会话,两个终端的输出会串到一起
	sessionID := "shell-" + fmt.Sprint(uniqueNano())
	open := proto.ShellOpen{
		SessionID: sessionID, Cols: body.Cols, Rows: body.Rows, Shell: body.Shell,
	}
	env, _ := proto.NewEnvelope(proto.TypeShellOpen, "relay", body.AgentID, open)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.writeJSON(ctx, env); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("转发 shell_open 失败: %w", err)))
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "shell_opened", AgentID: body.AgentID, Operator: id.auditLabel(), Detail: sessionID, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": sessionID,
		"agent_id":   body.AgentID,
	})
}

// POST /api/shell/input —— 向会话发送 stdin。
// 请求体: {"session_id":"...", "agent_id":"...", "data_b64":"..."}
//
// P0-S1 修复:shell input 之前完全绕过命令策略,可执行 Format-Volume 等高危命令。
// 现在解码 base64 后过 CommandPolicy.CheckCommand,拦截高危命令。
// 局限:shell 是交互式流,用户可分多次输入绕过单行检测(如 'Forma'+'t-Volume')。
// 根本防线是 P0-S3(Agent 侧强制校验),这里做行级快速过滤。
func (r *Relay) handleShellInput(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
		AgentID   string `json:"agent_id"`
		DataB64   string `json:"data_b64"`
	}
	if !r.readJSONLimited(w, req, &body, shellInputBodyLimit, "/api/shell/input") {
		return
	}
	if body.SessionID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("session_id 不能为空")))
		return
	}
	// 2026 租户加固:向会话注入 stdin 属于动作——目标 Agent 归属校验
	if body.AgentID != "" && !r.requireAgentAccess(w, id, body.AgentID) {
		return
	}
	// P0-S1:解码 base64 后过命令策略校验
	if body.DataB64 != "" {
		if decoded, err := base64.StdEncoding.DecodeString(body.DataB64); err == nil {
			if err := r.policy.CheckCommand(string(decoded)); err != nil {
				log.Printf("[policy] 拦截高危 shell input agent=%s: %v", body.AgentID, err)
				metrics.Inc("blocked")
				if r.audit != nil {
					r.audit.Log(AuditEntry{Event: "shell_blocked", AgentID: body.AgentID, Operator: id.auditLabel(), Detail: err.Error(), Tenant: id.Tenant})
				}
				writeJSON(w, http.StatusForbidden, errMap(err))
				return
			}
		}
	}
	conn := r.agents.Conn(body.AgentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent 不在线")))
		return
	}
	// P2-S4 修复:shell input 必须审计(原来完全无审计)
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "shell_input", AgentID: body.AgentID, Operator: id.auditLabel(), Detail: summarizeBase64(body.DataB64, 200), Tenant: id.Tenant})
	}
	input := proto.ShellInput{SessionID: body.SessionID, DataB64: body.DataB64}
	env, _ := proto.NewEnvelope(proto.TypeShellInput, "relay", body.AgentID, input)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.writeJSON(ctx, env); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(err))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"session_id": body.SessionID})
}

// summarizeBase64 解码 base64 截取前 maxLen 字符,用于审计日志。
func summarizeBase64(b64 string, maxLen int) string {
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "<decode error>"
	}
	s := string(decoded)
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\r", "")
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

// POST /api/shell/close —— 关闭会话。
func (r *Relay) handleShellClose(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
		AgentID   string `json:"agent_id"`
	}
	if !r.readJSONLimited(w, req, &body, jsonBodyLimit, "/api/shell/close") {
		return
	}
	if body.SessionID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("session_id 不能为空")))
		return
	}
	if body.AgentID != "" && !r.requireAgentAccess(w, id, body.AgentID) {
		return
	}
	conn := r.agents.Conn(body.AgentID)
	if conn != nil {
		sc := proto.ShellClose{SessionID: body.SessionID, Reason: "console closed"}
		env, _ := proto.NewEnvelope(proto.TypeShellClose, "relay", body.AgentID, sc)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.writeJSON(ctx, env)
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "shell_closed", AgentID: body.AgentID, Operator: id.auditLabel(), Detail: body.SessionID, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": body.SessionID, "closed": true})
}

// --- J2 大文件传输 stream-through ---

// normalizeSHA256 校验并归一化请求里的 sha256 参数:空串原样返回(不带摘要的上传仍允许),
// 其余必须是 64 位十六进制(大小写均可),返回小写。
func normalizeSHA256(s string) (string, bool) {
	if s == "" {
		return "", true
	}
	if len(s) != 64 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if !hexDigit(s[i]) {
			return "", false
		}
	}
	return strings.ToLower(s), true
}

func hexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// xferReadyTimeout 传输(上传 / 下载)等 Agent 回 ready 的上限;测试里调短。
// 慢 Agent 初始化、已满快路径算整文件哈希都算在这 30 秒里。
var xferReadyTimeout = 30 * time.Second //nolint:gochecknoglobals // 测试要调短

// xferTransferTimeout 一次中继传输(上传 / 下载)从头到尾的上限;测试里调短。
var xferTransferTimeout = 30 * time.Minute //nolint:gochecknoglobals // 测试要调短

// tellAgentToStopXfer Relay 放弃一次传输时让 Agent 一起收尾(2026-12-25)。会话在 Agent 回 ready 之前就建好了、
// 占着目标路径:Relay 这头只回错误就走了,那头的会话一直占到空闲清扫(2 分钟),期间同一个文件重传被
// 「路径被占用」拒绝;下载的话 Agent 回了 ready 就开始往外发,整个文件白发。
// Agent 的读循环按顺序处理信令:取消排在 init 后面,一定在建会话之后被处理——哪怕取消发出时 init 还没处理完。
// keep_partial:收到的部分是完整文件的前缀,Agent 留着它续传;false 走「取消」,上传连 .part 一起删。
func tellAgentToStopXfer(conn *wsConn, agentID, transferID, reason string, keepPartial bool) {
	cancelEnv, err := proto.NewEnvelope(proto.TypeFileTransferCancel, "relay", agentID,
		proto.FileTransferCancel{TransferID: transferID, Reason: reason, KeepPartial: keepPartial})
	if err != nil {
		return
	}
	// 不能拿请求的 ctx 写:连接断了它已经取消,多半写不出去(实测 30 次里丢 13 次)
	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer notifyCancel()
	conn.writeJSON(notifyCtx, cancelEnv)
}

// uploadDrainMaxBytes / uploadDrainTimeout 上传还没读完请求体就要回错误时,替客户端把剩下的请求体读掉的预算
// (见 drainUploadBody);没通过鉴权的请求只给 uploadDrainAnonBytes / uploadDrainAnonTimeout。
var (
	uploadDrainMaxBytes    int64         = 64 << 20
	uploadDrainTimeout     time.Duration = 30 * time.Second
	uploadDrainAnonBytes   int64         = 1 << 20
	uploadDrainAnonTimeout time.Duration = 5 * time.Second
)

// uploadBodyProbe 套在请求体外面的读数:读到 EOF / 读出错之后,就不用再替它读。
type uploadBodyProbe struct {
	io.ReadCloser
	eof  bool
	stop bool
}

func (b *uploadBodyProbe) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	switch err {
	case nil:
	case io.EOF:
		b.eof = true
	default:
		b.stop = true
	}
	return n, err
}

// uploadStatusWriter 记下处理函数写的第一个状态码,以及这次拒绝是不是发生在鉴权 / 归属校验(authDenied)。
type uploadStatusWriter struct {
	http.ResponseWriter
	status     int
	authDenied bool
}

func (u *uploadStatusWriter) WriteHeader(code int) {
	if u.status == 0 {
		u.status = code
	}
	u.ResponseWriter.WriteHeader(code)
}

func (u *uploadStatusWriter) Write(p []byte) (int, error) {
	if u.status == 0 {
		u.status = http.StatusOK
	}
	return u.ResponseWriter.Write(p)
}

// Flush / Unwrap:让 http.ResponseController 与 Flusher 能穿到真正的 ResponseWriter(读超时要设在连接上)。
func (u *uploadStatusWriter) Flush() {
	if f, ok := u.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (u *uploadStatusWriter) Unwrap() http.ResponseWriter { return u.ResponseWriter }

// markUploadAuthDenied 记一笔:这次拒绝发生在鉴权 / 归属校验(没到 Agent)——后面的替读只给小预算。
func markUploadAuthDenied(w http.ResponseWriter) {
	if uw, ok := w.(*uploadStatusWriter); ok {
		uw.authDenied = true
	}
}

// handleTransferUpload POST /api/transfer/upload:外层只管一件事——应答是错误(≥ 400)而请求体还没读完时,
// 把剩下的请求体读掉再返回(第五轮第三十八批)。原因见 drainUploadBody;上传本身在 handleTransferUploadInner。
func (r *Relay) handleTransferUpload(w http.ResponseWriter, req *http.Request) {
	body := &uploadBodyProbe{ReadCloser: req.Body}
	req.Body = body
	w2 := &uploadStatusWriter{ResponseWriter: w}
	r.handleTransferUploadInner(w2, req)
	if w2.status < http.StatusBadRequest || body.eof || body.stop || req.ContentLength == 0 {
		return
	}
	maxBytes, timeout := uploadDrainMaxBytes, uploadDrainTimeout
	if w2.authDenied {
		// 没通过鉴权的请求少花点:只为让对方读到「鉴权失败」
		maxBytes, timeout = uploadDrainAnonBytes, uploadDrainAnonTimeout
	}
	drainUploadBody(w2, body, maxBytes, timeout)
}

// drainUploadBody 替客户端把还没读的请求体读掉(有字节 / 时间预算),读到的内容丢掉。
//
// 上传还没读完请求体就要回错误(入口的 4xx / 5xx、Agent 回 ready 不接受、转发到一半 Agent 掉了)时不读的话:
// net/http 在处理函数返回之后最多只替它读 256 KB,多出来的还在路上时连接被带 RST 关掉——浏览器里的 XHR / fetch
// 只看到「网络错误」,读不到这里给的状态码和原因(真机:300 KB 的文件、目标目录不存在,Chromium 里是
// net::ERR_CONNECTION_RESET;curl 拿得到 500 的 JSON)。错误应答还在缓冲里,读完了才发出去:客户端先发完、再读到它。
// 预算用完(字节数 / 时间)或客户端断开就停:这一段只为对方读得到应答,不值得无限等。
//
// 时间预算到了之后读超时不清掉(2026-12-28 第五轮第四十五批):处理函数返回之后 net/http 还会替它把剩下的请求体读掉
// (不足 256 KiB 的那部分,同样没有自己的超时)——读超时还在,它一读就超时、把连接关掉,应答才发得出去。
// 此前这里清回 0:请求体发一半停住的客户端(凭据不对的上传)连 401 都一直收不到(时间预算等于没有)。
// 读完了(EOF)的时候 net/http 自己会清掉读超时,连接照常复用。
func drainUploadBody(w http.ResponseWriter, body *uploadBodyProbe, maxBytes int64, timeout time.Duration) {
	if timeout > 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
	}
	buf := Get256K()
	defer Put256K(buf)
	left := maxBytes
	for left > 0 {
		chunk := buf
		if int64(len(chunk)) > left {
			chunk = buf[:left]
		}
		n, err := body.Read(chunk)
		left -= int64(n)
		if err != nil {
			return // EOF:读完了;别的错:超时 / 客户端走了
		}
	}
}

// handleTransferUploadInner 上传：Console HTTP body → Relay 转发 init → Agent ready → 二进制帧流。
//
// Console 用 multipart 或 raw body 上传文件。Relay 做 stream-through：
// 1. 发 file_xfer_init 给 Agent
// 2. 等 Agent ready（含续传偏移）
// 3. 读 HTTP body 分块转二进制 WS 帧发给 Agent
// 4. Agent 收完算 SHA256 + 回 complete
// Relay 不落盘，仅 256KB 缓冲转发。
func (r *Relay) handleTransferUploadInner(w http.ResponseWriter, req *http.Request) {
	xferStart := time.Now() // Q4:传输耗时日志
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		markUploadAuthDenied(w)
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	agentID := req.URL.Query().Get("agent_id")
	path := req.URL.Query().Get("path")
	transferID := req.URL.Query().Get("transfer_id")
	if agentID == "" || path == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 和 path 不能为空")))
		return
	}
	// 2026 租户加固:上传是写动作——目标 Agent 归属校验
	if !r.requireAgentAccess(w, id, agentID) {
		markUploadAuthDenied(w)
		return
	}
	// 摘要会原样进 Agent 的上传 init 并参与完成比对:非 64 位十六进制在这里就拒绝
	// (畸形值走到 Agent 才在失败日志的定长切片上出问题)。大写归一成小写——Agent 比对区分大小写。
	sha256sum, ok := normalizeSHA256(req.URL.Query().Get("sha256"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("sha256 必须是 64 位十六进制")))
		return
	}
	// 调用方没给 transfer_id:纳秒戳(uniqueNano)。此前是裸 time.Now——Windows 上同时发起的两次上传会拿到
	// 同一个 ID,Relay 与 Agent 都按它登记通道 / 落盘分片,两次上传的分片混进同一个文件
	if transferID == "" {
		transferID = "xfer-" + fmt.Sprint(uniqueNano())
	}

	conn := r.agents.Conn(agentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", agentID)))
		return
	}

	// 2026-12-23:先占住 transfer_id——已在进行中(同一个 ID 的上传 / 下载 / 隧道还没结束)回 409。
	// 此前按 ID 无条件登记:后到的请求顶掉先到的通道,任一方退出时还把对方的通道一并删掉。
	if !conn.xferBegin(transferID) {
		writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("transfer_id %s 已在进行中", transferID)))
		return
	}
	// 1. 注册 ready + complete channel（A4/A5 修复）
	readyCh := conn.registerReadyChannel(transferID)
	completeCh := conn.registerCompleteChannel(transferID)
	defer conn.unregisterXferChannels(transferID)

	// 2. 发 init
	// FT 修复:大文件经 nginx 反代时,Content-Length 可能不可靠或 -1(chunked)。
	// 优先用 query 参数 size(CLI 显式传),其次用 ContentLength。
	fileSize := req.ContentLength
	if sizeStr := req.URL.Query().Get("size"); sizeStr != "" {
		if parsed, err := strconv.ParseInt(sizeStr, 10, 64); err == nil && parsed > 0 {
			fileSize = parsed
		}
	}
	init := proto.FileTransferInit{
		TransferID: transferID,
		Direction:  "upload",
		Path:       path,
		Size:       fileSize,
		SHA256:     sha256sum,
	}
	initEnv, _ := proto.NewEnvelope(proto.TypeFileTransferInit, "relay", agentID, init)
	ctx, cancel := context.WithTimeout(req.Context(), xferTransferTimeout)
	defer cancel()
	if err := conn.writeJSON(ctx, initEnv); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("发送 init 失败: %w", err)))
		return
	}

	// A4 修复:等 Agent ready(检查路径校验是否通过 + 获取续传偏移)
	// P1-P10 修复:加 case <-ctx.Done() 让客户端断开及时取消
	select {
	case ready, ok := <-readyCh:
		if !ok || ready == nil {
			// Agent 在回 ready 之前断线:等待通道被关闭(2026-12-23 起回 502;此前对着空指针取字段 panic,
			// 被 net/http 接住、连接直接被掐断,客户端只拿到 EOF)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 断开等待 ready")))
			return
		}
		if !ready.Accepted {
			// 状态码按拒绝的种类来(2026-12-24):只有策略拦截才是 403——CLI 把 403 当成「策略拦截」的终态退出码。
			writeJSON(w, proto.RefusalHTTPStatus(ready.Refuse, ready.Reason), errMap(fmt.Errorf("agent 拒绝: %s", ready.Reason)))
			return
		}
		// A6 修复:续传偏移——丢弃 HTTP body 前 N 字节
		if ready.ResumeOffset > 0 {
			if _, err := io.CopyN(io.Discard, req.Body, ready.ResumeOffset); err != nil {
				// 请求体比续传偏移短,或者跳到一半客户端的流断了(这一段客户端在满速上传,断线概率与正式传一样)。
				// 这一次没往 Agent 的半成品里写过:已有的 .part 原样留着(keep_partial)。
				log.Printf("[xfer] 续传 %s: 跳过前 %d 字节时请求体断了: %v", transferID, ready.ResumeOffset, err)
				tellAgentToStopXfer(conn, agentID, transferID, "resume skip failed: "+err.Error(), true)
				writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("续传 seek 失败: %w", err)))
				return
			}
			log.Printf("[xfer] 续传 %s: 跳过 %d 字节", transferID, ready.ResumeOffset)
		}
	case <-time.After(xferReadyTimeout): // S5:10s→30s,慢 Agent 初始化/已满快路径算 hash
		// Agent 迟早回 ready、建起会话(比如已满快路径的哈希还在算):得有人让它收掉
		tellAgentToStopXfer(conn, agentID, transferID, "relay stopped waiting for ready", true)
		writeJSON(w, http.StatusGatewayTimeout, errMap(fmt.Errorf("等待 Agent ready 超时")))
		return
	case <-ctx.Done():
		tellAgentToStopXfer(conn, agentID, transferID, "client left before ready", true)
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("客户端断开等待 ready")))
		return
	}

	// 3. stream-through:读 HTTP body → 二进制 WS 帧
	// P1-#7 修复:只有 Read 返回 io.EOF(正常结束)才发 isLast;
	// 其它错误(客户端断开/超时)不发 isLast,避免 Agent 把截断的文件当完整文件校验。
	buf := Get256K()
	defer Put256K(buf)
	totalSent := int64(0)
	aborted := false
	// Phase2:帧写入走数据面连接池轮转(池空回落主连接)——单 TCP 吞吐天花板
	// 与"传输挤死心跳"一并解决;isLast/cancel 等控制帧仍走主连接。
	writeFrame := func(frame []byte) error {
		if dc := r.agents.DataConnFor(agentID, transferID); dc != nil {
			metrics.IncXfer("dataconn_frames", 1) // D:数据面分流量观测
			return dc.writeBinaryData(ctx, frame)
		}
		return conn.writeBinaryData(ctx, frame)
	}
	for {
		n, readErr := req.Body.Read(buf)
		if n > 0 {
			frame := proto.BuildBinaryFrame(transferID, false, buf[:n])
			if err := writeFrame(frame); err != nil {
				// 数据帧送不到 Agent 了(数据面连接断了 / 这次传输的总超时到了):会话开着等后面的数据——
				// 让它收尾。已经写过去的都是这个文件的前缀,留着续传。
				tellAgentToStopXfer(conn, agentID, transferID, "relay could not forward the data: "+err.Error(), true)
				writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("WS写失败: %w", err)))
				return
			}
			totalSent += int64(n)
		}
		if readErr != nil {
			if readErr != io.EOF {
				// 客户端中断或读错误:不发 isLast,通知 Agent 停下。
				aborted = true
				log.Printf("[xfer] 上传中断 %s: 已发 %d bytes, 错误: %v", transferID, totalSent, readErr)
				metrics.IncXfer("upload_fail", 1)
				if r.audit != nil {
					// 已经写到 Agent 上的字节留在 .part 里等续传——单独记一笔,不混进上传成功的记录
					r.audit.Log(AuditEntry{Event: "file_upload_aborted", AgentID: agentID, Operator: id.auditLabel(), Tenant: id.Tenant,
						Detail: fmt.Sprintf("%s aborted after %d bytes", transferID, totalSent)})
				}
				// keep_partial:收到的部分是完整文件的前缀,Agent 留着它续传(以前走「取消」,连 .part 一起删)。
				// 取消信令拿单独的短 ctx 写,理由见 tellAgentToStopXfer。
				tellAgentToStopXfer(conn, agentID, transferID, "client aborted: "+readErr.Error(), true)
			}
			break
		}
	}
	if !aborted {
		// 正常结束:发 isLast 帧——必须与数据帧同路(writeFrame 同 transferID
		// 恒绑同一条连接):走主连接会与数据连接上的尾帧赛跑,isLast 先到
		// 致 Agent 对不完整数据算 hash(SHA 不匹配,E2E 并行上传逮住)
		frame := proto.BuildBinaryFrame(transferID, true, nil)
		// H-5:isLast 写错检查(原 ignoring 让 Agent 悬挂→Relay 卡 completeCh 至 30 分钟)
		if wErr := writeFrame(frame); wErr != nil {
			// isLast 没送到:Agent 不知道已经传完,会话开着等后面的数据——同上,让它收尾(半成品是完整的前缀)
			tellAgentToStopXfer(conn, agentID, transferID, "relay could not deliver the last frame: "+wErr.Error(), true)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("isLast 帧写失败: %w", wErr)))
			return
		}
	} else {
		// 中断:不等 complete,直接返回错误
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("上传中断: 已传 %d bytes", totalSent)))
		return
	}

	// A5 修复:等 Agent 完成校验后再返回(而非发完就 200)
	// P1-P10:加 ctx.Done() 让客户端断开及时取消
	select {
	case complete, ok := <-completeCh:
		if !ok || complete == nil {
			// Agent 在回校验结果之前断线:等待通道被关闭(2026-12-23 起回 502;此前对着空指针取字段 panic,
			// 被 net/http 接住、连接直接被掐断,客户端只拿到 EOF——数据已经全部发出,写没写成功无从得知)
			log.Printf("[xfer] 上传后 Agent 断线 %s agent=%s: 已发 %d bytes,没有收到校验结果", transferID, agentID, totalSent)
			metrics.IncXfer("upload_fail", 1)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 断开等待校验结果: 已发 %d bytes,是否写入成功未知", totalSent)))
			return
		}
		elapsed := time.Since(xferStart) // Q4:传输耗时
		if complete.Success {
			rate := float64(complete.Bytes) / 1024 / 1024 / elapsed.Seconds()
			log.Printf("[xfer] 上传完成 %s agent=%s: %d bytes %.2f MB/s %s sha=%s",
				transferID, agentID, complete.Bytes, rate, elapsed.Truncate(time.Millisecond), truncate(complete.SHA256Actual, 16))
			// M1:文件传输指标埋点(成功次数 + 字节)
			metrics.IncXfer("upload_success", 1)
			metrics.IncXfer("upload_bytes", complete.Bytes)
			if r.audit != nil {
				r.audit.Log(AuditEntry{Event: "file_upload", AgentID: agentID, Operator: id.auditLabel(), Detail: fmt.Sprintf("%s %d bytes sha=%s", transferID, complete.Bytes, complete.SHA256Actual), Tenant: id.Tenant})
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"transfer_id": transferID,
				"bytes":       complete.Bytes,
				"sha256":      complete.SHA256Actual,
				"status":      "uploaded",
			})
		} else {
			log.Printf("[xfer] 上传失败 %s agent=%s %s: %s", transferID, agentID, elapsed.Truncate(time.Millisecond), complete.Error)
			metrics.IncXfer("upload_fail", 1) // M1:失败计数
			writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("agent 校验失败: %s", complete.Error)))
		}
	case <-ctx.Done():
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("客户端断开等待校验完成")))
	case <-time.After(5 * time.Minute):
		// 超时:已发送但 Agent 校验未完成
		writeJSON(w, http.StatusAccepted, map[string]any{
			"transfer_id": transferID,
			"bytes":       totalSent,
			"status":      "uploaded_pending_verification",
		})
	}
}

// handleTransferDownload 下载：Agent 读文件 → 二进制帧 → Relay → Console HTTP response。
func (r *Relay) handleTransferDownload(w http.ResponseWriter, req *http.Request) {
	xferStart := time.Now() // Q4:传输耗时
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	agentID := req.URL.Query().Get("agent_id")
	path := req.URL.Query().Get("path")
	transferID := req.URL.Query().Get("transfer_id")
	if agentID == "" || path == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 和 path 不能为空")))
		return
	}
	// 2026 租户加固:下载是读动作——目标 Agent 归属校验(cookie 路径的身份同样生效)
	if !r.requireAgentAccess(w, id, agentID) {
		return
	}
	// 调用方没给 transfer_id:纳秒戳(uniqueNano),理由同上传
	if transferID == "" {
		transferID = "xfer-" + fmt.Sprint(uniqueNano())
	}

	conn := r.agents.Conn(agentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", agentID)))
		return
	}

	// 2026-12-23:先占住 transfer_id——已在进行中回 409(理由同上传)
	if !conn.xferBegin(transferID) {
		writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("transfer_id %s 已在进行中", transferID)))
		return
	}
	// B1/D9 修复：先注册 channel 再发 init，防止 Agent 处理过快时
	// 二进制帧在 channel 就绪前到达被 routeXferData 丢弃。
	ch := conn.registerXferChannel(transferID)
	sess, _ := conn.xferSession(transferID) // 下面的循环要看它的 done(Agent 断线 / 传输被取消)
	readyCh := conn.registerReadyChannel(transferID)
	defer conn.unregisterXferChannels(transferID)

	// 发 init（download 方向）
	init := proto.FileTransferInit{
		TransferID: transferID,
		Direction:  "download",
		Path:       path,
	}
	// O3:分片下载支持。offset > 0 时 Agent Seek 到指定偏移;
	// limit > 0 时只读 limit 字节(Size 字段在分片模式下复用为本次长度)。
	if v := req.URL.Query().Get("offset"); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			init.Offset = parsed
		}
	}
	if v := req.URL.Query().Get("limit"); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			init.Size = parsed
		}
	}
	// S4:能力协商。分片下载(offset>0)需要 Agent 支持 xfer_offset。
	// 旧 Agent 无此能力 → 显式拒绝(而非静默从头读返回错误内容,导致 CLI 死循环重试)。
	if init.Offset > 0 && !r.agents.Supports(agentID, proto.CapXferOffset) {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 不支持分片下载(xfer_offset),请升级 Agent")))
		return
	}
	initEnv, _ := proto.NewEnvelope(proto.TypeFileTransferInit, "relay", agentID, init)
	ctx, cancel := context.WithTimeout(req.Context(), xferTransferTimeout)
	defer cancel()
	if err := conn.writeJSON(ctx, initEnv); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("发送 init 失败: %w", err)))
		return
	}

	// D9 修复：等待 Agent ready（检查文件是否存在、路径策略是否通过）
	// ready 留到 select 之外用:下面的应答头要带它报的文件大小。
	var ready *proto.FileTransferReady
	var readyOK bool
	select {
	case ready, readyOK = <-readyCh:
		if !readyOK || ready == nil {
			// Agent 在回 ready 之前断线:等待通道被关闭(2026-12-23 起回 502;此前对着空指针取字段 panic,
			// 被 net/http 接住、连接直接被掐断,客户端只拿到 EOF)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 断开等待 ready")))
			return
		}
		if !ready.Accepted {
			// 状态码按拒绝的种类来(2026-12-24):只有策略拦截才是 403——CLI 把 403 当成「策略拦截」的终态退出码。
			writeJSON(w, proto.RefusalHTTPStatus(ready.Refuse, ready.Reason), errMap(fmt.Errorf("agent 拒绝: %s", ready.Reason)))
			return
		}
	case <-time.After(xferReadyTimeout): // S5:10s→30s
		// Agent 迟到的 ready 之后跟着的是整个文件:得让它停下(理由见 tellAgentToStopXfer)
		tellAgentToStopXfer(conn, agentID, transferID, "relay stopped waiting for ready", true)
		writeJSON(w, http.StatusGatewayTimeout, errMap(fmt.Errorf("等待 Agent 就绪超时")))
		return
	case <-ctx.Done():
		// 客户端走了就别干等了(2026-12-25;此前要等满上面的超时才收尾)
		tellAgentToStopXfer(conn, agentID, transferID, "client left before ready", true)
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("客户端断开等待 ready")))
		return
	}

	// 整文件下载的应答头带文件大小:客户端据此对长度(2026-12-25)。分片下载(offset / limit)的应答只是文件的
	// 一段,不带。
	if init.Offset == 0 && init.Size == 0 && ready.Size > 0 {
		w.Header().Set("X-Xfer-Size", strconv.FormatInt(ready.Size, 10))
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", filepath.Base(path)))
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	totalWritten := int64(0)
	complete := false // Agent 的 isLast 到了、而且每一笔都写给客户端了
	for {
		var data []byte
		var ok bool
		select {
		case <-ctx.Done():
			goto done
		case data, ok = <-ch:
		case <-sess.done:
			// Agent 断线 / 这次传输被取消:缓冲里还有的就发完(2026-12-23 起;此前不看 done,一律挂到 30 分钟超时)
			select {
			case data, ok = <-ch:
			default:
				goto done
			}
		}
		if !ok {
			goto done // channel 关闭
		}
		if data == nil {
			// isLast 空帧 → EOF（D9 修复：不能忽略 nil，否则永久阻塞）
			complete = true
			goto done
		}
		if len(data) > 0 {
			if _, werr := w.Write(data); werr != nil {
				goto done // 客户端断了:这一笔没写出去,别再往里灌
			}
			if flusher != nil {
				flusher.Flush()
			}
			totalWritten += int64(len(data))
		}
	}
done:
	elapsed := time.Since(xferStart) // Q4:下载耗时日志
	if complete && ctx.Err() == nil {
		// 注:数据交给了内核缓冲就算写出去了——客户端在处理函数返回之后才断开,这里看不到。
		rate := float64(totalWritten) / 1024 / 1024 / elapsed.Seconds()
		if elapsed.Seconds() > 0 && totalWritten > 0 {
			log.Printf("[xfer] 下载完成 %s agent=%s: %d bytes %.2f MB/s %s",
				transferID, agentID, totalWritten, rate, elapsed.Truncate(time.Millisecond))
		}
		// M1:下载指标埋点(传完的才算成功——空文件也是传完)
		metrics.IncXfer("download_success", 1)
		metrics.IncXfer("download_bytes", totalWritten)
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "file_download", AgentID: agentID, Operator: id.auditLabel(), Detail: fmt.Sprintf("%s %d bytes", transferID, totalWritten), Tenant: id.Tenant})
		}
		return
	}

	// 没传完(2026-12-24):客户端中途断了,或者 Agent 那头断了 / 这次传输被取消。
	//   - 让 Agent 停下:以前不发取消,客户端 Ctrl+C 之后 Agent 照样把剩下的整个文件发完;
	//   - 记成失败:以前只要写出过字节就记成功、日志写「下载完成」,审计里和传完的下载分不开;
	//   - 写不出去的那一笔不算字节(以前连它一起加)。
	// 取消信令用单独的短 ctx 写:请求的 ctx 这时候多半已经取消,拿它写不出去(同上传中断)。
	log.Printf("[xfer] 下载中断 %s agent=%s: 客户端收到 %d bytes 之后断开 %s",
		transferID, agentID, totalWritten, elapsed.Truncate(time.Millisecond))
	metrics.IncXfer("download_fail", 1)
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "file_download_aborted", AgentID: agentID, Operator: id.auditLabel(), Tenant: id.Tenant,
			Detail: fmt.Sprintf("%s aborted after %d bytes", transferID, totalWritten)})
	}
	if cancelEnv, err := proto.NewEnvelope(proto.TypeFileTransferCancel, "relay", agentID,
		proto.FileTransferCancel{TransferID: transferID, Reason: "client aborted download"}); err == nil {
		notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn.writeJSON(notifyCtx, cancelEnv)
		notifyCancel()
	}
	// 没传完的应答不能正常收尾(2026-12-25)。收尾了,客户端看到的就是「读完了」:整文件下载(不超过 50MB 的
	// 文件走的正是这条路)把半截文件落盘、报成功——修前这里照常 return,应答正常收尾。掐断连接,客户端读到的是错误。
	// 已经写给客户端的字节收不回来,所以上面的 X-Xfer-Size 是第二道(中间的代理可能把掐断「理顺」成正常收尾)。
	if !complete {
		panic(http.ErrAbortHandler)
	}
}

// POST /api/renew —— Agent 用现有 mTLS 客户端证书续签(W7:不依赖一次性 token)。
func (r *Relay) handleRenew(w http.ResponseWriter, req *http.Request) {
	if r.ca == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("CA 未启用")))
		return
	}
	if req.TLS == nil || len(req.TLS.PeerCertificates) == 0 {
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("renew 需要 mTLS 客户端证书")))
		return
	}
	leaf := req.TLS.PeerCertificates[0]
	agentID := leaf.Subject.CommonName
	if agentID == "" {
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("客户端证书无 CN")))
		return
	}
	if r.ca.IsRevoked(leaf.SerialNumber) {
		writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("证书已撤销")))
		return
	}
	var body struct {
		CSRPEM string `json:"csr_pem"`
	}
	if !r.readJSONLimited(w, req, &body, enrollBodyLimit, "/api/renew") {
		return
	}
	if body.CSRPEM == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("csr_pem 不能为空")))
		return
	}
	const certTTL = 24 * time.Hour
	certPEM, err := r.ca.SignAgentCSRNoRevoke([]byte(body.CSRPEM), agentID, certTTL)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	log.Printf("[ca] 续签证书 agent=%s (renew,不撤销旧证)", agentID)
	writeJSON(w, http.StatusOK, proto.EnrollResp{
		AgentID: agentID, CertPEM: string(certPEM), CAPEM: string(r.ca.CAPEM()),
		ExpiresAt: time.Now().Add(certTTL).Unix(), Success: true,
	})
}
