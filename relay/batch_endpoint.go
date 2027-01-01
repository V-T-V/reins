// Package main — 批量分发端点化(P0-1)。
//
// round 8 的 BatchDispatcher 引擎(一对多/聚合/指数退避重试/实时进度)此前
// 只有测试在用;现有 POST /api/tasks/batch 是简单并行投递(无重试/无进度)。
// 本文件把引擎暴露为异步 REST 端点:
//
//	POST /api/batch                → 立即返回 batch_id(异步执行)
//	GET  /api/batch/{id}           → 进度快照(轮询用)
//	GET  /api/batch/{id}/progress  → SSE 实时进度,终态后发 done 事件收尾
//
// 批次注册表带 TTL 懒清理(完成 1h 后可回收),防无限增长。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// batchTTL 已完成批次的注册表保留时长。
const batchTTL = time.Hour

// trackedBatch 注册表中一个批次的条目。
type trackedBatch struct {
	progress  *BatchProgress
	result    *BatchResult // 等到各任务的执行结果之后才填充(2026-12-26 起;此前投递一结束就填、按投递计成败)
	done      chan struct{}
	wake      chan struct{} // 有任务的结局到了 / 到点了:叫醒等结果的 goroutine(缓冲 1)
	createdAt time.Time
	tenant    string // 2026 租户加固:启动者租户(status/progress 端点归属校验)
}

// batchTaskRef 批次里的一条任务 → 它属于哪个批次的哪个目标(Relay.batchTasks 的值)。
type batchTaskRef struct {
	tb      *trackedBatch
	agentID string
}

// wakeUp 叫醒等结果的 goroutine(叫多了不累计)。
func (tb *trackedBatch) wakeUp() {
	select {
	case tb.wake <- struct{}{}:
	default:
	}
}

// batchOutcomeWait 投递结束之后最多再等多久让任务的执行结果回来(用例调短):
// 两倍任务超时 + 30 秒——Agent 掉线后 reaper 可能补投一次,留出这一段的余地。
var batchOutcomeWait = func(timeoutSec int) time.Duration {
	if timeoutSec <= 0 {
		timeoutSec = proto.DefaultTaskTimeout
	}
	return time.Duration(2*timeoutSec+30) * time.Second
}

// awaitBatchOutcomes 等批次里各个任务的执行结果(结果到了会经 noteBatchOutcome 记进进度并叫醒这里),
// 全部有了结局、或者到了等待上限才返回;把每个目标的结局抄进聚合结果。
func (r *Relay) awaitBatchOutcomes(tb *trackedBatch, br *BatchResult, timeoutSec int) {
	deadline := time.Now().Add(batchOutcomeWait(timeoutSec))
	for !tb.progress.IsDone() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if n := tb.progress.expireExecuting("超时没有结果(Agent 掉线或任务卡住;可拿任务 ID 查 task result)"); n > 0 {
				log.Printf("[batch] 批次 %s:%d 个目标超时没有结果,按失败收尾", br.BatchID, n)
			}
			break
		}
		if remaining > 500*time.Millisecond {
			remaining = 500 * time.Millisecond // 兜底:叫醒信号丢了也会按这个节拍重新看一眼
		}
		timer := time.NewTimer(remaining)
		select {
		case <-tb.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
	for i := range br.Targets {
		t := &br.Targets[i]
		if st, ok := tb.progress.stateOf(t.AgentID); ok {
			t.Success = st.Status == TargetSucceeded
			if st.TaskID != "" {
				t.TaskID = st.TaskID
			}
			if st.Error != "" {
				t.Error = st.Error
			}
		}
		if t.TaskID != "" {
			r.batchTasks.Delete(t.TaskID) // 没等到结果的那几条:迟到的结果不再有人等
		}
	}
	br.FinishedAt = time.Now().UnixMilli()
}

// noteBatchOutcome 批次里的一条任务有了结局(执行结果回来了 / 被取消):记到批次进度上并叫醒等结果的那头。
// 不是批次里的任务、或这个批次已经收尾了:什么也不做(登记项取走即删,迟到的 / 重复的结果自然被忽略)。
func (r *Relay) noteBatchOutcome(taskID string, success bool, detail string) {
	if !strings.HasPrefix(taskID, "batch-") {
		return
	}
	v, loaded := r.batchTasks.LoadAndDelete(taskID)
	if !loaded {
		return
	}
	ref, ok := v.(batchTaskRef)
	if !ok {
		return
	}
	ref.tb.progress.markExecuted(ref.agentID, taskID, success, detail)
	ref.tb.wakeUp()
}

// taskFailureDetail 任务失败时给批次进度看的一句话:退出码 + 错误的首行(截到 200 字节)。
func taskFailureDetail(res proto.TaskResult) string {
	msg := strings.TrimSpace(res.Error)
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	if len(msg) > 200 {
		cut := 200 // 别把一个汉字切成两半
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "…"
	}
	if msg == "" {
		return fmt.Sprintf("任务执行失败(退出码 %d)", res.ExitCode)
	}
	return fmt.Sprintf("任务执行失败(退出码 %d): %s", res.ExitCode, msg)
}

// handleBatchStart POST /api/batch —— 异步启动带重试与进度跟踪的批量分发。
//
// 请求体: {"tag":"env=prod","type":"powershell","payload":{...},"timeout":30,"max_retries":2}
// 响应 202: {"batch_id":"b-...","total":N}
func (r *Relay) handleBatchStart(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		Tag        string          `json:"tag"`
		Type       string          `json:"type"`
		Payload    json.RawMessage `json:"payload"`
		Timeout    int             `json:"timeout"`
		MaxRetries int             `json:"max_retries"`
	}
	if !r.readJSONLimited(w, req, &body, taskBodyLimit, "/api/batch") {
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
		r.rejectOversizedPayload(w, id, proto.TaskRequest{Type: body.Type, Payload: body.Payload}, n, "异步批量 tag="+body.Tag)
		return
	}
	// 策略校验(与 handleBatchTask 同款,批量是策略绕过的高危面)
	if err := r.policy.CheckCommandPayload(body.Type, body.Payload); err != nil {
		log.Printf("[policy] 异步批次被拦截 tag=%s type=%s: %v", body.Tag, body.Type, err)
		metrics.Inc("blocked")
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "task_blocked", Type: body.Type, Operator: id.auditLabel(), Detail: "batch-async:" + body.Tag + " " + err.Error(), Tenant: id.Tenant})
		}
		writeJSON(w, http.StatusForbidden, errMap(err))
		return
	}

	// 2026 租户加固:目标解析收口到本租户可见集(admin 全量)
	agentIDs := r.agents.FindByTagForTenant(body.Tag, id.Tenant)
	if len(agentIDs) == 0 {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("无带标签 %s 的在线 Agent", body.Tag)))
		return
	}

	// 纳秒戳(uniqueNano)而不是裸 time.Now:Windows 上连续调用常拿到同一个值,同时提交的两个批次会撞号,
	// 后一个在登记表(sync.Map)里顶掉前一个——前一个批量的进度从此查不到
	batchID := fmt.Sprintf("b-%d-%s", uniqueNano(), randSuffix(4))
	progress := newBatchProgress(batchID, len(agentIDs))
	tb := &trackedBatch{progress: progress, done: make(chan struct{}), wake: make(chan struct{}, 1), createdAt: time.Now(), tenant: id.Tenant}
	r.batches.Store(batchID, tb)
	r.gcBatches()

	owner, submitter := id.Tenant, id.auditLabel()
	// 异步执行:引擎主体接受外部 progress,查询端点从启动起即可拿到进度。
	go func() {
		d := newBatchDispatcher(func(ctx context.Context, agentID string, task proto.TaskRequest) (string, error) {
			// 先登记再投:Agent 可能在投递函数返回之前就把结果送回来(results().OnResult 按这个登记项找到批次)
			r.batchTasks.Store(task.TaskID, batchTaskRef{tb: tb, agentID: agentID})
			taskID, err := r.dispatchForBatch(ctx, agentID, task, owner, submitter)
			if err != nil {
				r.batchTasks.Delete(task.TaskID)
			}
			return taskID, err
		})
		// 批次放弃的目标(没开重试 / 重试用尽):没投出去的任务记录作废,不留在队列里等 Agent 上线补投
		d.abandonFn = r.abandonBatchTarget
		br := d.dispatchWithRetryTracked(context.Background(), BatchRequest{
			BatchID:    batchID,
			AgentIDs:   agentIDs,
			Type:       body.Type,
			Payload:    body.Payload,
			Timeout:    body.Timeout,
			MaxRetries: body.MaxRetries,
		}, progress)
		// 投递完不算完:接着等各任务的执行结果(2026-12-26 起,第五轮第三十一批——此前到这里就「结束」了)
		r.awaitBatchOutcomes(tb, &br, body.Timeout)
		tb.result = &br
		close(tb.done)
		log.Printf("[batch] 批次 %s 结束: %d 目标,成功率 %.0f%%", batchID, len(br.Targets), br.SuccessRate()*100)
	}()

	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "task_submitted", Type: body.Type, Operator: id.auditLabel(), Detail: fmt.Sprintf("batch-async:%s targets=%d retries=%d", body.Tag, len(agentIDs), body.MaxRetries), Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id":    batchID,
		"total":       len(agentIDs),
		"progress":    "/api/batch/" + batchID + "/progress",
		"max_retries": body.MaxRetries,
	})
}

// dispatchForBatch 单目标投递函数(供 batchDispatcher 引擎):持久化 + WS 投递。
// tenant / submitted 是批次的归属与提交者:此前落盘不带这两项,租户的异步批次任务成了 admin 域
// 记录——租户在自己的任务列表里查不到,也不受投递中央闸约束,审计里也无主。
func (r *Relay) dispatchForBatch(ctx context.Context, agentID string, task proto.TaskRequest, tenant, submitted string) (string, error) {
	_ = ctx
	if r.store != nil {
		// 新建规则只有一份(生命周期模块的 Create)。任务号只由〔批次, Agent〕决定,同一个目标重试时任务号不变——
		// 同 ID 已存在 = 这个目标上一次尝试建的记录:帧没写出去 / Agent 离线,投递回退成了排队中;或者那次的帧其实到了、
		// 任务正在路上。都不覆盖,交给 Deliver 按记录当下的状态说(排队中的照常投;已在路上的当作已被投递)。
		// 别的错误照旧报(2027-01-01 下一轮第一批;修前每次重试新建一条记录,上一次没投出去的那条留在排队里)。
		if _, err := r.lifecycle().Create(Submission{Request: task, Tenant: tenant, Operator: submitted, Source: "batch"}); err != nil && !errors.Is(err, taskstore.ErrTaskExists) {
			return "", fmt.Errorf("任务落盘失败: %w", err)
		}
	}
	conn := r.agents.Conn(agentID)
	if conn == nil {
		return "", fmt.Errorf("agent %s 离线", agentID)
	}
	metrics.Inc("submitted")
	if _, err := r.dispatcher().Deliver(conn, task); err != nil {
		return "", err
	}
	return task.TaskID, nil
}

// abandonBatchTarget 批次放弃了一个目标(投递失败:没开重试 / 重试用尽——批量引擎在不再重试时调,给它的任务与最后一次
// 投递是同一条)。它的任务记录还排在队列里:帧没写出去 / Agent 离线,投递回退成了 pending。经生命周期模块判失败,把最后一次
// 的报错落成结果。不作废的话,这条记录一直排在队列里,Agent 下次上线补投时被再投一次——批次已经报了失败的目标,命令又执行
// 一遍(2027-01-01 下一轮第一批;修前每次重试都新建一条记录,重试 N 次留下 N + 1 条)。
//
// 记录已经在路上(帧其实到了、Relay 这头却报了写失败,Agent 已认领)/ 已终态(投递次数用尽时 Deliver 自己判过失败)的不碰:
// FailPending 只动排队中的。没开持久化 / 记录没建成(落盘失败):没有记录可作废。
func (r *Relay) abandonBatchTarget(task proto.TaskRequest, reason string) {
	if r.store == nil {
		return
	}
	cur, _ := r.store.GetTask(task.TaskID)
	if cur == nil {
		return
	}
	msg := "批量投递失败:没有投出去"
	if reason != "" {
		msg += "(" + reason + ")"
	}
	tr, err := r.lifecycle().FailPending(cur, proto.TaskResult{TaskID: task.TaskID, Success: false, Error: msg})
	if err != nil {
		log.Printf("[batch] 任务 %s 放弃后转 failed 没写成: %v", task.TaskID, err)
		return
	}
	if !tr.Changed {
		return
	}
	metrics.Inc("failed")
	log.Printf("[batch] task=%s 批次放弃,转 failed:%s", task.TaskID, msg)
	if r.audit != nil {
		r.audit.Log(AuditEntry{
			Event: "task_abandoned", AgentID: task.AgentID, TaskID: task.TaskID, Type: task.Type,
			Operator: cur.Submitted, Detail: msg, Tenant: cur.Tenant,
		})
	}
}

// handleBatchStatus GET /api/batch/{id} —— 进度快照(轮询用)。
func (r *Relay) handleBatchStatus(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	tb, ok := r.lookupBatch(req.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("批次不存在或已过期")))
		return
	}
	// 2026 租户加固:非本租户的批次按不存在处理(404,不泄漏存在性)
	if id.Tenant != "" && tb.tenant != id.Tenant {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("批次不存在或已过期")))
		return
	}
	writeJSON(w, http.StatusOK, batchStatusView(tb))
}

// handleBatchProgressSSE GET /api/batch/{id}/progress —— SSE 实时进度。
// 每秒推送一帧 snapshot;终态后推送 done 事件(带聚合结果)并关闭流。
func (r *Relay) handleBatchProgressSSE(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	tb, ok := r.lookupBatch(req.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("批次不存在或已过期")))
		return
	}
	// 2026 租户加固:非本租户的批次按不存在处理(404,不泄漏存在性)
	if id.Tenant != "" && tb.tenant != id.Tenant {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("批次不存在或已过期")))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("streaming 不支持")))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	writeSSE(w, flusher, "progress", batchStatusView(tb))
	flusher.Flush()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-req.Context().Done():
			return
		case <-tb.done:
			writeSSE(w, flusher, "done", batchStatusView(tb))
			flusher.Flush()
			return
		case <-ticker.C:
			writeSSE(w, flusher, "progress", batchStatusView(tb))
			flusher.Flush()
		}
	}
}

// lookupBatch 查注册表。
func (r *Relay) lookupBatch(batchID string) (*trackedBatch, bool) {
	v, ok := r.batches.Load(batchID)
	if !ok {
		return nil, false
	}
	return v.(*trackedBatch), true
}

// gcBatches 懒清理过期批次(完成超过 batchTTL)。
func (r *Relay) gcBatches() {
	now := time.Now()
	r.batches.Range(func(k, v any) bool {
		tb := v.(*trackedBatch)
		select {
		case <-tb.done:
			if now.Sub(tb.createdAt) > batchTTL {
				r.batches.Delete(k)
			}
		default:
		}
		return true
	})
}

// batchStatusView 批次的对外视图(快照 + 终态聚合)。
// succeeded / failed / success_rate 说的是任务的执行结果;executing 是已投递、还没出结果的目标数。
// status 为 finished 只会在每个目标都有了结局之后(2026-12-26 起;此前投递一结束就 finished)。
func batchStatusView(tb *trackedBatch) map[string]any {
	snap := tb.progress.Snapshot()
	out := map[string]any{
		"batch_id":   snap.BatchID,
		"total":      snap.Total,
		"dispatched": snap.Dispatched,
		"succeeded":  snap.Succeeded,
		"failed":     snap.Failed,
		"executing":  snap.Executing,
		"pending":    snap.Pending,
		"done":       snap.Done,
		"percent":    snap.Percent,
		"elapsed_ms": snap.Elapsed,
		"eta_ms":     snap.ETA,
		"states":     snap.States,
	}
	select {
	case <-tb.done:
		out["status"] = "finished"
		if tb.result != nil {
			out["success_rate"] = tb.result.SuccessRate()
		}
	default:
		out["status"] = "running"
	}
	return out
}
