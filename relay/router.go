package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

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
		// 探测 store:能否查询。只取 1 条——此前调 ListTasksByStatus(pending),注释写着「不实际读数据」,实际把全部
		// 排队中的任务读出来解码了一遍(队列 1 万条时每次健康检查约 55 毫秒;2027-01-01 下一轮 P1 第二项顺手改掉)。
		if _, err := r.store.ListTasksQuery(TaskQuery{Statuses: []string{StatusPending}, Limit: 1}); err != nil {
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

	// ?events=task_result,agent_online:只收列出的类型——建订阅的入口抽成 consoleSubscription(测试走同一条路)
	eventsParam := req.URL.Query().Get("events")
	subID, ch := r.consoleSubscription(eventsParam)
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
			// 帧的字节:总线带下来缓存的那份几条连接共用(只渲染一次),没有缓存的现渲染(consoleEventFrame)。
			// 渲染不出帧(载荷不是合法 JSON)的这一条跳过:不算写失败,连接不断。
			frame := consoleEventFrame(ev)
			if len(frame) == 0 {
				continue
			}
			// P1-C4:每次写前重置 deadline(空闲超时,而非连接绝对超时)
			rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, err := w.Write(frame); err != nil {
				return // 写失败(客户端断开)
			}
			flusher.Flush()
		}
	}
}

// consoleSubscription 给一条控制台连接建订阅:?events= 列了类型就只收那几种,没列就全收。
// 条件在总线那一头判(SubscribeWhere):没订的类型不进这条连接的通道,也不记进 dropped。
func (r *Relay) consoleSubscription(eventsParam string) (string, <-chan Event) {
	if eventsParam == "" {
		return r.console.Subscribe(consoleEventBuffer)
	}
	filter := make(map[string]bool)
	for _, e := range strings.Split(eventsParam, ",") {
		if kind := strings.TrimSpace(e); kind != "" {
			filter[kind] = true
		}
	}
	return r.console.SubscribeWhere(consoleEventBuffer, func(ev Event) bool { return filter[ev.Kind] })
}

// consoleEventBuffer 一条控制台连接的事件通道能积压几条;满了(客户端读得慢)再来的事件丢弃并计数。
const consoleEventBuffer = 64

// consoleEventFrame 一条控制台事件的 SSE 帧。总线广播下来的事件带一个缓存(Event.frame):同一条事件推给几条连接,
// 帧只渲染一次——第一个用到的连接渲染,其余的等它那一份;不是从总线下来的事件(测试里直接调)没有缓存,现渲染。
// 载荷不是合法 JSON 时返回 nil。
func consoleEventFrame(ev Event) []byte {
	if ev.frame == nil {
		return renderConsoleEvent(ev)
	}
	ev.frame.once.Do(func() { ev.frame.b = renderConsoleEvent(ev) })
	return ev.frame.b
}

// consoleEventEnvelope SSE 帧 data 行的信封:agent_id / data / ts。字段顺序就是输出顺序
// (与此前按 map 编码、键排好序之后的顺序相同)。
type consoleEventEnvelope struct {
	AgentID string          `json:"agent_id"`
	Data    json.RawMessage `json:"data"`
	TS      int64           `json:"ts"`
}

// renderConsoleEvent 把一条事件渲染成一帧 SSE:event 行 + data 行(信封:agent_id / data / ts)+ 空行。
// 字节与此前每条连接各写一遍的相同(event: <Kind>\ndata: <JSON>\n\n)。
// 整帧装在一个缓冲里:前缀写进去,编码器把信封直接写进同一个缓冲(载荷不再多拷一份),末尾补空行。
func renderConsoleEvent(ev Event) []byte {
	buf := bytes.NewBuffer(make([]byte, 0, len("event: \ndata: \n\n")+len(ev.Kind)+len(ev.Payload)+64))
	buf.WriteString("event: ")
	buf.WriteString(ev.Kind)
	buf.WriteString("\ndata: ")
	if err := json.NewEncoder(buf).Encode(consoleEventEnvelope{AgentID: ev.AgentID, Data: ev.Payload, TS: ev.TS}); err != nil {
		return nil
	}
	// 编码器在 JSON 后面补了一个换行,正好是 data 行的行尾;再补一个空行,这一帧才算完
	buf.WriteByte('\n')
	return buf.Bytes()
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
		tr, err := r.lifecycle().CancelQueued(&t)
		if err != nil {
			log.Printf("[cron] 作废规则 %s 的排队任务 %s 失败: %v", ruleID, t.Request.TaskID, err)
			continue
		}
		if !tr.Changed {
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
