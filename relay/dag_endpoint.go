// Package main — DAG 编排端点(v4.6,接入 internal/dagflow 调度核心)。
//
// 批量分发(P0-1)只会"同时对一批 Agent 发同一个任务";实际运维流程往往是
// 多阶段的:"备份 → 升级 → 健康检查 → 失败回滚"。本文件把 dagflow 的
// DAG 调度核心暴露为异步 REST 端点:
//
//	POST /api/dag      → 定义+提交 DAG(先 Validate,通过后异步执行),202 返回 dag_id
//	GET  /api/dag      → 编排列表(最近 50 条)
//	GET  /api/dag/{id} → 单次编排的状态快照(逐节点状态/错误/task_ids)
//
// 节点执行体:每个节点解析目标(agent_id 直指或 tag 扇出),复用既有任务
// 投递链路(store 持久化 + WS Deliver),然后轮询任务终态
// (completed/failed/cancelled)——节点成败完全由 Agent 回流的真实任务结果
// 决定,与 goroutine 调度解耦(dagflow 的确定性语义)。下游节点在失败
// 上游后由调度核心级联跳过(未投递任何任务)。
// 无 agent_id/tag 的节点为纯占位(汇聚/阶段分隔),立即成功。
//
// 注册表带 TTL 懒清理(与 batch 同款,完成 1h 后可回收)。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/V-T-V/reins/internal/dagflow"
	"github.com/V-T-V/reins/proto"
)

// dagTTL 已完成编排的注册表保留时长。
const dagTTL = time.Hour

// dagPollInterval 节点任务终态轮询粒度。
const dagPollInterval = 100 * time.Millisecond

// dagDispatchGrace 投递后等待终态的额外宽限(超出节点 timeout 的余量)。
const dagDispatchGrace = 15 * time.Second

// dagNodeStatus 单节点的实时状态(供快照视图)。
type dagNodeStatus struct {
	ID        string   `json:"id"`
	Status    string   `json:"status"`               // running/succeeded/failed/skipped
	Err       string   `json:"err,omitempty"`        // failed 时的原因文本
	Targets   []string `json:"targets,omitempty"`    // 解析后的目标 Agent
	TaskIDs   []string `json:"task_ids,omitempty"`   // 已投递的任务 ID
	Continue  bool     `json:"continue_on_error"`    // 软依赖标记
	StartedAt int64    `json:"started_at,omitempty"` // Unix 毫秒,未启动为 0
}

// trackedDAG 注册表中一次编排的条目。
type trackedDAG struct {
	id        string
	name      string
	createdAt time.Time
	done      chan struct{}
	finished  atomic.Bool
	tenant    string // 2026 租户加固:提交者租户(status/list 归属校验;派生任务继承)
	owner     string // 2026 租户加固:提交者审计标注(tenant/role)

	mu     sync.Mutex
	nodes  []dagNodeStatus // 按 ID 字典序
	result *dagflow.Result
}

// markRunning/markFinished 更新节点实时状态(执行闭包内调用)。
func (td *trackedDAG) markRunning(st *dagNodeStatus) {
	td.mu.Lock()
	defer td.mu.Unlock()
	st.StartedAt = time.Now().UnixMilli()
	st.Status = "running"
}

func (td *trackedDAG) markFinished(st *dagNodeStatus, err error) {
	td.mu.Lock()
	defer td.mu.Unlock()
	if err != nil {
		st.Status = "failed"
		st.Err = err.Error()
	} else {
		st.Status = "succeeded"
	}
}

// recordTaskIDs 投递成功后回填任务 ID(供状态查询/结果追溯)。
func (td *trackedDAG) recordTaskIDs(st *dagNodeStatus, ids []string) {
	td.mu.Lock()
	defer td.mu.Unlock()
	st.TaskIDs = append(st.TaskIDs, ids...)
}

// dagSubmitNode 提交体中的节点定义。
type dagSubmitNode struct {
	ID              string          `json:"id"`
	Deps            []string        `json:"deps"`
	AgentID         string          `json:"agent_id"`
	Tag             string          `json:"tag"`
	Type            string          `json:"type"`
	Payload         json.RawMessage `json:"payload"`
	Timeout         int             `json:"timeout"` // 单任务超时秒数
	ContinueOnError bool            `json:"continue_on_error"`
}

// handleDAGSubmit POST /api/dag —— 定义+提交 DAG 编排。
//
// 请求体: {"name":"upgrade-flow","max_concurrency":2,"nodes":[
//
//	{"id":"backup","tag":"env=prod","type":"powershell","payload":{...},"timeout":60},
//	{"id":"upgrade","deps":["backup"],"tag":"env=prod",...},
//	{"id":"alert","deps":["upgrade"],"continue_on_error":true,...}
//
// ]}
// 响应 202: {"dag_id":"dag-...","node_count":N}
func (r *Relay) handleDAGSubmit(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		Name           string          `json:"name"`
		MaxConcurrency int             `json:"max_concurrency"`
		Nodes          []dagSubmitNode `json:"nodes"`
	}
	if !r.readJSONLimited(w, req, &body, dagBodyLimit, "/api/dag") {
		return
	}
	if body.Name == "" {
		body.Name = "unnamed"
	}
	if len(body.Nodes) == 0 {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("nodes 不能为空")))
		return
	}
	// 2026 租户加固:直指 agent_id 的节点逐个做归属校验(动作类 403);
	// tag 扇出节点在 dagResolveTargets 内收口到本租户可见集。
	for i := range body.Nodes {
		if body.Nodes[i].AgentID != "" && !r.canAccessAgent(id, body.Nodes[i].AgentID) {
			writeJSON(w, http.StatusForbidden, errMap(fmt.Errorf("无权访问该 Agent")))
			return
		}
	}

	// 每个节点提交期校验:任务类型 + 策略(编排是策略绕过的高危面,逐节点检查)。
	for i := range body.Nodes {
		n := &body.Nodes[i]
		if n.AgentID == "" && n.Tag == "" {
			continue // 纯占位节点,无任务可检
		}
		if n.Type == "" || !proto.IsValidTaskType(n.Type) {
			writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("节点 %q 缺少合法 type", n.ID)))
			return
		}
		if !r.requireTaskTypeRole(w, id, n.Type) {
			return
		}
		if nsize, tooBig := payloadTooLarge(n.Type, n.Payload); tooBig {
			r.rejectOversizedPayload(w, id, proto.TaskRequest{Type: n.Type, Payload: n.Payload, AgentID: n.AgentID}, nsize, "编排 "+body.Name+"/"+n.ID)
			return
		}
		if err := r.policy.CheckCommandPayload(n.Type, n.Payload); err != nil {
			log.Printf("[policy] DAG 节点被拦截 name=%s node=%s type=%s: %v", body.Name, n.ID, n.Type, err)
			metrics.Inc("blocked")
			if r.audit != nil {
				r.audit.Log(AuditEntry{Event: "task_blocked", Type: n.Type, Operator: id.auditLabel(), Detail: fmt.Sprintf("dag:%s/%s %s", body.Name, n.ID, err.Error()), Tenant: id.Tenant})
			}
			notifyPolicyBlocked(n.AgentID, n.Type, fmt.Sprintf("dag:%s/%s %s", body.Name, n.ID, err.Error())) // F11:webhook 告警
			writeJSON(w, http.StatusForbidden, errMap(err))
			return
		}
	}

	// 构造调度图并 Validate(Kahn 判环,非法图在提交期拒绝)。
	graph := dagflow.Graph{MaxConcurrency: body.MaxConcurrency}
	for i := range body.Nodes {
		sn := &body.Nodes[i]
		graph.Nodes = append(graph.Nodes, dagflow.Node{ID: sn.ID, Deps: sn.Deps, ContinueOnError: sn.ContinueOnError})
	}
	if err := graph.Validate(); err != nil {
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "dag_rejected", Operator: id.auditLabel(), Detail: body.Name + " " + err.Error(), Tenant: id.Tenant})
		}
		writeJSON(w, http.StatusBadRequest, errMap(err))
		return
	}

	// 纳秒戳(uniqueNano):撞号时后一个编排顶掉前一个的状态快照(同批量作业)
	dagID := fmt.Sprintf("dag-%d-%s", uniqueNano(), randSuffix(4))
	td := &trackedDAG{id: dagID, name: body.Name, createdAt: time.Now(), done: make(chan struct{}), tenant: id.Tenant, owner: id.auditLabel()}
	// 快照视图节点(按 ID 字典序)与执行闭包共享同一份 dagNodeStatus。
	statuses := make(map[string]*dagNodeStatus, len(body.Nodes))
	for i := range body.Nodes {
		sn := &body.Nodes[i]
		st := &dagNodeStatus{ID: sn.ID, Continue: sn.ContinueOnError, Targets: r.dagResolveTargets(sn, id.Tenant)}
		statuses[sn.ID] = st
		td.nodes = append(td.nodes, *st)
	}
	sort.SliceStable(td.nodes, func(i, j int) bool { return td.nodes[i].ID < td.nodes[j].ID })
	// 修正共享指针:sort 拷贝后 statuses 里的指针须指向 td.nodes 的元素,
	// 否则闭包更新的是切片外的副本。重新指向排序后的槽位。
	for i := range td.nodes {
		statuses[td.nodes[i].ID] = &td.nodes[i]
	}
	r.dags.Store(dagID, td)
	r.gcDAGs()

	// 异步执行:节点 Action = 目标投递 + 轮询终态,成败完全由 Agent 回流决定。
	run := dagflow.Graph{MaxConcurrency: body.MaxConcurrency}
	for i := range body.Nodes {
		sn := &body.Nodes[i]
		st := statuses[sn.ID]
		run.Nodes = append(run.Nodes, dagflow.Node{
			ID: sn.ID, Deps: sn.Deps, ContinueOnError: sn.ContinueOnError,
			Action: func(ctx context.Context) error {
				td.markRunning(st)
				err := r.executeDAGNode(ctx, td, sn, st)
				td.markFinished(st, err)
				return err
			},
		})
	}
	go func() {
		res := run.Run(context.Background())
		// 用调度核心的权威终态回填快照(skipped 节点从未执行 Action,
		// 实时字段不会更新;失败原因保留 Action 记录的文本)。
		//
		// 回填和结果在同一把锁里一起落地(2026-12-26 起):状态端点一次锁里把节点状态和结果一起取走(见 dagStatusView)。
		// 此前这里先回填、出锁之后才写「结束」标记(结果还是在锁外写的),读的一头先拷节点、出锁之后才看「结束了没」——
		// 两头都是分两次看,中间编排收了尾,就回出「已结束」配上几毫秒前的旧节点状态(被跳过的节点还显示未启动;CI 上真实发生过)。
		td.mu.Lock()
		for i := range td.nodes {
			for _, nr := range res.Nodes {
				if nr.ID == td.nodes[i].ID {
					td.nodes[i].Status = string(nr.Status)
					if nr.Err != "" {
						td.nodes[i].Err = nr.Err
					}
					break
				}
			}
		}
		td.result = res
		td.mu.Unlock()
		// 「结束」标记只给列表和清理看:它们不读这条编排的别的状态。状态端点以「结果在不在」为准(和节点状态同一次加锁里取)。
		td.finished.Store(true)
		close(td.done)
		log.Printf("[dag] 编排 %s(%s) 结束: 成功 %d / 失败 %d / 跳过 %d",
			dagID, body.Name, res.Succeeded, res.Failed, res.Skipped)
	}()

	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "dag_submitted", Operator: id.auditLabel(), Detail: fmt.Sprintf("%s nodes=%d concurrency=%d", body.Name, len(body.Nodes), body.MaxConcurrency), Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"dag_id":     dagID,
		"name":       body.Name,
		"node_count": len(body.Nodes),
		"status":     "/api/dag/" + dagID,
	})
}

// dagResolveTargets 解析节点目标:agent_id 直指优先,否则按 tag 扇出。
// 无目标(占位节点)返回 nil。
// 2026 租户加固:tag 扇出收口到 tenant 可见集(空=admin 全量);
// 直指 agent 的归属校验在提交期完成(handleDAGSubmit)。
func (r *Relay) dagResolveTargets(n *dagSubmitNode, tenant string) []string {
	if n.AgentID != "" {
		return []string{n.AgentID}
	}
	if n.Tag == "" {
		return nil
	}
	ids := r.agents.FindByTagForTenant(n.Tag, tenant)
	sort.Strings(ids)
	return ids
}

// executeDAGNode 节点执行体:对全部目标投递任务并轮询终态。
//
// 投递:store 持久化(pending) → Deliver(WS);投递失败即节点失败
// (任务标 failed 终态,防 reaper 重投)。
// 轮询:100ms 粒度查 store,全部 completed → 成功;任一 failed/cancelled
// → 失败;超过 timeout+宽限仍非终态 → 失败(防无限等待)。
func (r *Relay) executeDAGNode(ctx context.Context, td *trackedDAG, sn *dagSubmitNode, st *dagNodeStatus) error {
	if len(st.Targets) == 0 {
		return nil // 纯占位节点
	}
	var (
		taskIDs []string
		failed  []string
	)
	for _, aid := range st.Targets {
		taskID := fmt.Sprintf("dag-%s-%s-%s-%s", td.id, sn.ID, aid, randSuffix(4))
		task := proto.TaskRequest{TaskID: taskID, Type: sn.Type, AgentID: aid, Payload: sn.Payload, Timeout: sn.Timeout}
		if r.store != nil {
			// 新建:ID 已存在时不覆盖;落盘失败就不投(此前错误被丢掉,投出去的任务可能没有记录)。创建规则只有一份(生命周期模块的 Create)
			if _, err := r.lifecycle().Create(Submission{Request: task, Tenant: td.tenant, Operator: td.owner, Source: "dag"}); err != nil {
				log.Printf("[dag] %s/%s 的任务 %s 落盘失败: %v", td.id, sn.ID, taskID, err)
				failed = append(failed, fmt.Sprintf("%s: 任务落盘失败: %v", aid, err))
				continue
			}
		}
		conn := r.agents.Conn(aid)
		if conn == nil {
			r.failUndeliveredDagTask(task, "agent 离线")
			failed = append(failed, fmt.Sprintf("%s: agent 离线", aid))
			continue
		}
		metrics.Inc("submitted")
		if _, err := r.dispatcher().Deliver(conn, task); err != nil {
			r.failUndeliveredDagTask(task, err.Error())
			failed = append(failed, fmt.Sprintf("%s: %v", aid, err))
			continue
		}
		taskIDs = append(taskIDs, taskID)
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "task_submitted", AgentID: aid, TaskID: taskID, Type: sn.Type, Operator: td.owner, Detail: "dag:" + td.id + "/" + sn.ID, Tenant: td.tenant})
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("投递失败: %v", failed)
	}
	td.recordTaskIDs(st, taskIDs)

	// 轮询终态:deadline = 单任务超时 + 投递宽限。
	deadline := time.Time{}
	if sn.Timeout > 0 {
		deadline = time.Now().Add(time.Duration(sn.Timeout)*time.Second + dagDispatchGrace)
	}
	for {
		allDone, err := r.pollDAGTasks(taskIDs)
		if err != nil {
			return err
		}
		if allDone {
			return nil
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return fmt.Errorf("等待任务终态超时(> %ds+宽限): %v", sn.Timeout, taskIDs)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("编排上下文取消")
		case <-time.After(dagPollInterval):
		}
	}
}

// pollDAGTasks 检查任务终态:全部 completed → (true,nil);
// 任一 failed/cancelled → (false, 点名错误);否则 (false,nil) 继续等。
// 只问存储「哪几条到终态了、是什么终态」(TerminalTaskStatuses:查状态索引,不解码任务体)——每 100 毫秒一轮,
// 整条读记录的话任务体大时可观(2027-01-01 下一轮 P1 第五项;基线见 dag_poll_bench_test.go)。没有记录的任务号不算到终态。
func (r *Relay) pollDAGTasks(taskIDs []string) (bool, error) {
	if r.store == nil {
		return true, nil // 无持久化时无从判定——视为完成(测试/降级模式)
	}
	terminal, err := r.store.TerminalTaskStatuses(taskIDs)
	if err != nil {
		return false, err
	}
	completed := 0
	for _, id := range taskIDs {
		switch terminal[id] {
		case StatusCompleted:
			completed++
		case StatusFailed:
			return false, fmt.Errorf("任务 %s 执行失败", id)
		case StatusCancelled:
			return false, fmt.Errorf("任务 %s 被取消", id)
		}
	}
	return completed == len(taskIDs), nil
}

// handleDAGList GET /api/dag —— 编排列表(最近 50 条,新在前;按租户过滤)。
func (r *Relay) handleDAGList(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	type entry struct {
		ID    string `json:"dag_id"`
		Name  string `json:"name"`
		State string `json:"state"` // running/finished
	}
	var list []entry
	r.dags.Range(func(k, v any) bool {
		td := v.(*trackedDAG)
		if id.Tenant != "" && td.tenant != id.Tenant { // 2026 租户加固:非本租户不可见
			return true
		}
		state := "running"
		if td.finished.Load() {
			state = "finished"
		}
		list = append(list, entry{ID: td.id, Name: td.name, State: state})
		return true
	})
	sort.SliceStable(list, func(i, j int) bool { return list[i].ID > list[j].ID })
	if len(list) > 50 {
		list = list[:50]
	}
	writeJSON(w, http.StatusOK, map[string]any{"dags": list, "count": len(list)})
}

// handleDAGStatus GET /api/dag/{id} —— 单次编排快照(逐节点状态)。
func (r *Relay) handleDAGStatus(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	v, ok := r.dags.Load(req.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("编排不存在或已过期")))
		return
	}
	td := v.(*trackedDAG)
	// 2026 租户加固:非本租户的编排按不存在处理(404,不泄漏存在性)
	if id.Tenant != "" && td.tenant != id.Tenant {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("编排不存在或已过期")))
		return
	}
	writeJSON(w, http.StatusOK, dagStatusView(td))
}

// dagStatusView 编排的对外视图。
// 节点状态和结果在一次加锁里一起取(2026-12-26 起):两样要么都是收尾之前的,要么都是收尾之后的;「已结束」以结果在不在为准
// (收尾把回填和结果放在同一把锁里一起落地,见 handleDAGSubmit)。此前先在锁里拷节点、出锁之后才看「结束了没」,
// 两次观察之间编排收了尾,就回出「已结束」配上几毫秒前的旧节点状态。
func dagStatusView(td *trackedDAG) map[string]any {
	td.mu.Lock()
	nodes := make([]dagNodeStatus, len(td.nodes))
	copy(nodes, td.nodes)
	res := td.result
	td.mu.Unlock()

	out := map[string]any{
		"dag_id":     td.id,
		"name":       td.name,
		"created_at": td.createdAt.UnixMilli(),
		"nodes":      nodes,
	}
	if res != nil {
		out["status"] = "finished"
		out["start_order"] = res.StartOrder
		out["succeeded"] = res.Succeeded
		out["failed"] = res.Failed
		out["skipped"] = res.Skipped
		out["success"] = res.Success()
	} else {
		out["status"] = "running"
	}
	return out
}

// gcDAGs 懒清理过期编排(完成超过 dagTTL)。
func (r *Relay) gcDAGs() {
	now := time.Now()
	r.dags.Range(func(k, v any) bool {
		td := v.(*trackedDAG)
		if td.finished.Load() && now.Sub(td.createdAt) > dagTTL {
			r.dags.Delete(k)
		}
		return true
	})
}

// failUndeliveredDagTask 编排的一个目标没投出去(Agent 离线 / 投递报错):记录才建好、还在排队中——经生命周期模块判失败,
// 把原因落成结果(2026-12-31 Relay 架构优化 PR 6;修前直接改状态、不留原因)。不记指标,与修前一样。
// 别的路径抢先把它投出去 / 已终态的(没判成)不动。
func (r *Relay) failUndeliveredDagTask(task proto.TaskRequest, reason string) {
	if r.store == nil {
		return
	}
	cur, _ := r.store.GetTask(task.TaskID) // 存储里已经没有这条记录时,FailPending 自己是空操作
	if _, err := r.lifecycle().FailPending(cur, proto.TaskResult{TaskID: task.TaskID, Success: false, Error: reason}); err != nil {
		log.Printf("[dag] 任务 %s 没投出去,转 failed 也没写成: %v", task.TaskID, err)
	}
}
