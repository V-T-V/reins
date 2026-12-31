package main

// POST /api/tasks——控制台下发任务到指定 Agent(单发入口)。
// 其余会产生任务的入口各自在自己的文件里:batch_endpoint.go(异步批量)、power.go、dag_endpoint.go、
// scheduler.go(cron)、scriptlib.go、stream_task.go、update_repo.go。

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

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
	// 离线 Agent 会以 202 缓存绕过策略,等 Agent 上线由 OnConnect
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
	// H-2:离线分支——缓存为 pending,Agent 上线后由 OnConnect 补投。
	//
	// 2026 修复(既有缺陷,非本次加固引入):原实现在这里直接 202「任务已缓存待投递」并返回,
	// 而下面 C4 的 SaveTask 在它之后——**任务从未落盘**。CLI 还会据此打印「已缓存,上线后
	// 自动投递」,实际是被静默丢弃,连审计都没有。现在真正落盘;未启用持久化时如实拒绝,
	// 不再假称已缓存。补投时仍过 Deliver 的租户中央闸(只经同租户连接投递)。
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
		// 新建走生命周期模块的 Create:前面那次查重与这里的写入之间没有互斥,并发的同 ID 提交会全部过查重——
		// CreateTask 在同一个写事务里「不存在才建」;创建规则(pending / 0 次 / 时间戳 / 提交者与租户)只有那一份
		if _, err := r.lifecycle().Create(Submission{Request: task, Tenant: id.Tenant, Operator: id.auditLabel(), Source: "single"}); err != nil {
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

	// C4 持久化：先存为 pending（即使 Agent 离线也不丢）。新建走生命周期模块的 Create——同 ID 不覆盖
	// (见上面离线分支的说明)。落盘失败就不投(2026-12-31 Relay 架构优化 PR 6;修前记一行日志「继续投递」):
	// 开了持久化却没有记录的任务发出去,Agent 照常执行,结果帧却过不了归属校验——被当成别家任务的结果丢弃;
	// 帧写出去之后「补记录」存回去的那条不带租户、不带提交者,成了无主记录,不过投递中央闸。
	// 批量 / DAG / power / cron / 脚本库 / 自更新本来就是落盘失败就不投。
	if r.store != nil {
		if _, err := r.lifecycle().Create(Submission{Request: task, Tenant: id.Tenant, Operator: id.auditLabel(), Source: "single"}); err != nil {
			if errors.Is(err, taskstore.ErrTaskExists) {
				writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("task_id %s 已存在", task.TaskID)))
				return
			}
			log.Printf("[task] 任务 %s 落盘失败,不投: %v", task.TaskID, err)
			writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("任务落盘失败: %w", err)))
			return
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

	if _, err := r.dispatcher().Deliver(conn, task); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("转发任务失败: %w", err)))
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"task_id":  task.TaskID,
		"status":   StatusDispatched,
		"agent_id": task.AgentID,
	})
}
