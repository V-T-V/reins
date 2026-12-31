// Package main — 批量任务分发系统(round 8)。
//
// 在 handleBatchTask(按标签一对多下发)之上,补全:
//   - BatchDispatcher:一对多分发 + 结果聚合 + 失败重试。
//   - BatchResult:聚合每个目标的成功/失败/输出,计算整体成功率。
//   - 指数退避重试:对失败/超时的目标自动重投(可配 maxRetries)。
//
// 设计要点:
//   - 复用现有 Deliver(WS 转发),不重复实现投递路径。
//   - 结果聚合:监听 EventBus 的 task_result 事件,按 batchID 关联。
//   - 幂等:一个目标的任务号只由〔批次, Agent〕决定(batchTaskID),重试重投的是同一条任务记录——靠 TaskStore 的 CAS
//     (pending → dispatched)同一条任务不会同时投两次;批次放弃的目标经 abandonFn 作废记录,不留在队列里
//     (2027-01-01 下一轮第一批)。
//   - 与 handleBatchTask 共存:本模块提供更丰富的聚合 API,batch handler 可选用。
package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// BatchRequest 批量任务请求(一对多)。
type BatchRequest struct {
	BatchID    string   // 批次 ID(为空则自动生成)
	AgentIDs   []string // 目标 Agent 列表(一对多)
	Type       string   // 任务类型
	Payload    []byte   // 任务载荷
	Timeout    int      // 单任务超时秒
	MaxRetries int      // 失败重试次数(0=不重试)
}

// TargetResult 单个目标的结局。
//
// 2026-12-26 起(第五轮第三十一批)异步批次里 Success 说的是**任务的执行结果**:投递成功只算 Delivered,
// 要等 Agent 把结果送回来才定成败。此前投递函数一返回就记 Success——命令在目标上跑失败了,批次照样「成功率 100%」。
// 引擎的同步入口(Dispatch / DispatchWithRetry / DispatchTracked,投递函数是假的)没有「等结果」这一段,Success 仍等于投递成功。
type TargetResult struct {
	AgentID   string
	TaskID    string
	Delivered bool // 任务帧交给了 Agent
	Success   bool // 任务执行成功(同步入口里等于 Delivered)
	Output    string
	Error     string
	Attempt   int // 实际投递次数
}

// BatchResult 批量任务聚合结果。
type BatchResult struct {
	BatchID    string
	StartedAt  int64
	FinishedAt int64
	Targets    []TargetResult
}

// SuccessRate 返回成功率(0-1)。
func (br *BatchResult) SuccessRate() float64 {
	if len(br.Targets) == 0 {
		return 0
	}
	ok := 0
	for _, t := range br.Targets {
		if t.Success {
			ok++
		}
	}
	return float64(ok) / float64(len(br.Targets))
}

// Succeeded/Failed 返回成功/失败的目标 ID 列表。
func (br *BatchResult) Succeeded() []string {
	var out []string
	for _, t := range br.Targets {
		if t.Success {
			out = append(out, t.AgentID)
		}
	}
	return out
}
func (br *BatchResult) Failed() []string {
	var out []string
	for _, t := range br.Targets {
		if !t.Success {
			out = append(out, t.AgentID)
		}
	}
	return out
}

// batchDispatcher 批量分发器(对 Relay 的增强,独立可测)。
// 用 dispatchFn 抽象投递动作,便于测试注入 mock(不依赖真实 WS)。
type batchDispatcher struct {
	dispatchFn func(ctx context.Context, agentID string, task proto.TaskRequest) (taskID string, err error)
	// abandonFn 批次放弃某个目标时调一次(投递失败:没开重试 / 重试用尽 / 等重试时上下文取消)。给它的任务与最后一次投递
	// 是同一条(任务号相同),reason 是最后一次投递的报错。Relay 用它把没投出去的任务记录作废——不作废的话那条记录
	// 一直排在队列里,Agent 下次上线就被补投,批次已经报了失败的目标命令照样执行(2027-01-01 下一轮第一批)。
	// 重试途中的失败不调:下一次重试投的就是同一条记录。nil = 什么都不做。
	abandonFn func(task proto.TaskRequest, reason string)
}

// newBatchDispatcher 构造分发器。dispatchFn 为单个目标的投递函数。
func newBatchDispatcher(dispatchFn func(ctx context.Context, agentID string, task proto.TaskRequest) (string, error)) *batchDispatcher {
	return &batchDispatcher{dispatchFn: dispatchFn}
}

// batchTaskID 批次里一个目标的任务号,只由〔批次, Agent〕决定。同一个目标重试时任务号不变——重投的是同一条任务记录
// (2027-01-01 下一轮第一批;修前带尝试序号和纳秒戳,每次重试新建一条,上一次没投出去的那条留在排队里,Agent 一上线就被执行)。
// 顺带挡住「帧其实到了、Relay 这头却报了写失败」之后的重试:那条记录已经在路上,投递按「已被别的路径投递」处理,不会再投第二遍。
func batchTaskID(batchID, agentID string) string {
	return "batch-" + batchID + "-" + agentID
}

// taskFor 某个目标对应的任务请求(任务号见 batchTaskID)。
func taskFor(req BatchRequest, agentID string) proto.TaskRequest {
	return proto.TaskRequest{
		TaskID:  batchTaskID(req.BatchID, agentID),
		Type:    req.Type,
		AgentID: agentID,
		Payload: req.Payload,
		Timeout: req.Timeout,
	}
}

// Dispatch 执行一对多分发,并发投递所有目标,聚合结果,对没投出去的目标收尾(abandonFn)。
// 不含重试(MaxRetries 在 DispatchWithRetry 中处理)。
func (d *batchDispatcher) Dispatch(ctx context.Context, req BatchRequest) BatchResult {
	br := d.dispatchOnce(ctx, req)
	d.abandonUndelivered(req, &br)
	return br
}

// dispatchOnce Dispatch 的主体:并发投递所有目标,聚合结果。不收尾——调用方可能还要重试。
func (d *batchDispatcher) dispatchOnce(ctx context.Context, req BatchRequest) BatchResult {
	br := BatchResult{
		BatchID:   req.BatchID,
		StartedAt: time.Now().UnixMilli(),
		Targets:   make([]TargetResult, len(req.AgentIDs)),
	}
	var wg sync.WaitGroup
	for i, aid := range req.AgentIDs {
		wg.Add(1)
		go func(idx int, agentID string) {
			defer wg.Done()
			taskID, err := d.dispatchOne(ctx, req, agentID)
			tr := TargetResult{AgentID: agentID, TaskID: taskID, Attempt: 1}
			if err != nil {
				tr.Error = err.Error()
			} else {
				tr.Delivered = true
				tr.Success = true
			}
			br.Targets[idx] = tr
		}(i, aid)
	}
	wg.Wait()
	br.FinishedAt = time.Now().UnixMilli()
	return br
}

// DispatchWithRetry 执行带重试的一对多分发。
// 对失败的目标按指数退避(初始 100ms,2x,封顶 1s)重投,最多 MaxRetries 次;重投的是同一条任务(任务号不变)。
// 到最后还没投出去的目标收尾(abandonFn)。
func (d *batchDispatcher) DispatchWithRetry(ctx context.Context, req BatchRequest) BatchResult {
	base := d.dispatchOnce(ctx, req)
	if req.MaxRetries <= 0 {
		d.abandonUndelivered(req, &base)
		return base
	}
	// 对失败目标重试
	for attempt := 1; attempt <= req.MaxRetries; attempt++ {
		var failedIdx []int
		for i, t := range base.Targets {
			if !t.Success {
				failedIdx = append(failedIdx, i)
			}
		}
		if len(failedIdx) == 0 {
			break // 全成功
		}
		// 指数退避(100ms * 2^(attempt-1),封顶 1s)
		backoff := time.Duration(100*(1<<(attempt-1))) * time.Millisecond
		if backoff > time.Second {
			backoff = time.Second
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			d.abandonUndelivered(req, &base)
			return base
		}
		var wg sync.WaitGroup
		for _, idx := range failedIdx {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				aid := base.Targets[i].AgentID
				taskID, err := d.dispatchOne(ctx, req, aid)
				if err == nil {
					base.Targets[i].Delivered = true
					base.Targets[i].Success = true
					base.Targets[i].Error = ""
					base.Targets[i].TaskID = taskID
				} else {
					base.Targets[i].Error = err.Error() // 收尾时带的是最后一次的报错
				}
				base.Targets[i].Attempt = attempt + 1
			}(idx)
		}
		wg.Wait()
	}
	base.FinishedAt = time.Now().UnixMilli()
	d.abandonUndelivered(req, &base)
	return base
}

// dispatchOne 投递单个目标。
func (d *batchDispatcher) dispatchOne(ctx context.Context, req BatchRequest, agentID string) (string, error) {
	if d.dispatchFn == nil {
		return "", fmt.Errorf("无投递函数")
	}
	return d.dispatchFn(ctx, agentID, taskFor(req, agentID))
}

// abandonUndelivered 批次对没投出去的目标收尾:每个目标调一次 abandonFn,带着最后一次投递的报错。
// 只在不再重试的时候调(没开重试 / 重试用尽 / 等重试时上下文取消)——重试途中的失败不作废,下一次重试投的就是同一条记录。
// 投递成功的不调:它们的记录在路上,等任务的执行结果。
func (d *batchDispatcher) abandonUndelivered(req BatchRequest, br *BatchResult) {
	if d.abandonFn == nil {
		return
	}
	for i := range br.Targets {
		if t := &br.Targets[i]; !t.Delivered {
			d.abandonFn(taskFor(req, t.AgentID), t.Error)
		}
	}
}

// --- 进度跟踪(Progress Tracking) ---
//
// BatchDispatcher 在 Dispatch / DispatchWithRetry 中是同步阻塞的——调用方要等所有目标结束。
// 但批量任务往往需要实时观察「已完成几个 / 失败几个 / 预计多久跑完」。
// BatchProgress 提供线程安全的实时进度快照,供:
//   - 控制台 SSE /api/batch/:id/progress 实时拉取。
//   - CLI `batch status <id>` 轮询。
//
// 状态机:pending → running → executing →(任务结果)succeeded | failed。投递失败重试时 failed → running。
// succeeded / failed 数的是**任务的结局**(2026-12-26 起,第五轮第三十一批):异步批次里投递成功的目标先记 executing,
// 等 Agent 把结果送回来才定成败;此前投递成功就记 succeeded,命令在目标上跑失败了批次也报「成功率 100%」。
// 引擎的同步入口(投递函数是假的、没有结果回流)仍由投递成功直接记 succeeded。

// 目标状态。
const (
	TargetPending   = "pending"   // 未投递
	TargetRunning   = "running"   // 投递中(含重试)
	TargetExecuting = "executing" // 已投递,等任务的执行结果
	TargetSucceeded = "succeeded" // 任务执行成功
	TargetFailed    = "failed"    // 投递失败(重试用尽)/ 任务执行失败 / 被取消 / 超时没有结果
)

// TargetState 单个目标的实时状态。
type TargetState struct {
	AgentID string
	Status  string // TargetPending/Running/Succeeded/Failed
	Attempt int    // 当前/最终投递次数
	TaskID  string
	Error   string
}

// BatchProgress 批次实时进度(线程安全快照)。
type BatchProgress struct {
	mu         sync.RWMutex
	batchID    string
	total      int
	startedAt  int64
	states     map[string]*TargetState // agentID → state
	succeeded  int
	failed     int
	executing  int // 已投递、还没出结果的
	dispatched int // 已投递(executing+succeeded+failed)
}

// newBatchProgress 构造进度跟踪器,total 为目标数。
func newBatchProgress(batchID string, total int) *BatchProgress {
	states := make(map[string]*TargetState, total)
	return &BatchProgress{
		batchID:   batchID,
		total:     total,
		startedAt: time.Now().UnixMilli(),
		states:    states,
	}
}

// markRunning 标记某目标开始投递(第 attempt 次)。
// 状态语义:succeeded/failed 计数只反映「当前」处于该终态的目标数。
// markRunning 把目标移出终态(若之前是 Failed/Succeeded 则扣减对应计数),进入 Running。
func (p *BatchProgress) markRunning(agentID, taskID string, attempt int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.states[agentID]
	if !ok {
		st = &TargetState{AgentID: agentID, Status: TargetPending}
		p.states[agentID] = st
		p.dispatched++
	}
	// 离开旧终态前扣减计数
	switch st.Status {
	case TargetFailed:
		p.failed--
	case TargetSucceeded:
		p.succeeded--
	case TargetExecuting:
		p.executing--
	}
	st.Status = TargetRunning
	st.Attempt = attempt
	st.TaskID = taskID
}

// markSucceeded 标记某目标成功(任务的执行结果;同步入口里投递成功就直接记成功)。
func (p *BatchProgress) markSucceeded(agentID, taskID string, attempt int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.states[agentID]
	if !ok {
		st = &TargetState{AgentID: agentID}
		p.states[agentID] = st
		p.dispatched++
	}
	// 离开旧终态前扣减计数
	switch st.Status {
	case TargetFailed:
		p.failed--
	case TargetSucceeded:
		// 已是成功,幂等:仅刷新字段,不重复计数
		st.Attempt = attempt
		st.TaskID = taskID
		st.Error = ""
		return
	case TargetExecuting:
		p.executing--
	}
	p.succeeded++
	st.Status = TargetSucceeded
	st.Attempt = attempt
	st.TaskID = taskID
	st.Error = ""
}

// markFailed 标记某目标失败(投递失败——不一定终态,还会重试;或任务的执行结果)。
func (p *BatchProgress) markFailed(agentID string, attempt int, errStr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.states[agentID]
	if !ok {
		st = &TargetState{AgentID: agentID}
		p.states[agentID] = st
		p.dispatched++
	}
	// 离开旧终态前扣减计数
	switch st.Status {
	case TargetFailed:
		// 已是失败,幂等:仅刷新字段
		st.Attempt = attempt
		st.Error = errStr
		return
	case TargetSucceeded:
		p.succeeded--
	case TargetExecuting:
		p.executing--
	}
	p.failed++
	st.Status = TargetFailed
	st.Attempt = attempt
	st.Error = errStr
}

// markDelivered 任务帧交给了 Agent:目标进 executing,等执行结果。
// 结果可能比「投递函数返回」还早(Agent 几毫秒就回结果):那时目标已是终态,保持不动、只补任务 ID。
func (p *BatchProgress) markDelivered(agentID, taskID string, attempt int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.states[agentID]
	if !ok {
		st = &TargetState{AgentID: agentID, Status: TargetPending}
		p.states[agentID] = st
		p.dispatched++
	}
	if st.TaskID == "" {
		st.TaskID = taskID
	}
	st.Attempt = attempt
	switch st.Status {
	case TargetSucceeded, TargetFailed, TargetExecuting:
		return // 结果已经到了(或早被判失败)/ 已经在等结果
	}
	st.Status = TargetExecuting
	st.Error = ""
	p.executing++
}

// markExecuted 任务的结局到了:记成 succeeded / failed。已是终态的不改(重复的结果、已经被判超时的)。
// 不动 Attempt——投递次数是投递那一段的事。
func (p *BatchProgress) markExecuted(agentID, taskID string, success bool, errStr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.states[agentID]
	if !ok {
		st = &TargetState{AgentID: agentID, Status: TargetPending}
		p.states[agentID] = st
		p.dispatched++
	}
	switch st.Status {
	case TargetSucceeded, TargetFailed:
		return
	case TargetExecuting:
		p.executing--
	}
	st.TaskID = taskID
	if success {
		p.succeeded++
		st.Status = TargetSucceeded
		st.Error = ""
		return
	}
	p.failed++
	st.Status = TargetFailed
	st.Error = errStr
}

// expireExecuting 还在等结果的目标一律按失败收尾(到了批次等待的上限),返回收尾的目标数。
func (p *BatchProgress) expireExecuting(errStr string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, st := range p.states {
		if st.Status != TargetExecuting {
			continue
		}
		p.executing--
		p.failed++
		st.Status = TargetFailed
		st.Error = errStr
		n++
	}
	return n
}

// stateOf 取某个目标的当前状态。
func (p *BatchProgress) stateOf(agentID string) (TargetState, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st, ok := p.states[agentID]
	if !ok {
		return TargetState{}, false
	}
	return *st, true
}

// ProgressSnapshot 进度只读快照。
type ProgressSnapshot struct {
	BatchID    string
	Total      int
	Dispatched int
	Succeeded  int // 任务执行成功
	Failed     int // 投递失败 / 任务执行失败 / 被取消 / 超时没有结果
	Executing  int // 已投递、还没出结果
	Pending    int // total - dispatched
	Done       int // Succeeded + Failed(已出结局)
	Percent    float64
	Elapsed    int64 // ms
	ETA        int64 // ms,按当前吞吐估算(0=无法估算)
	States     []TargetState
}

// Snapshot 返回当前进度快照(并发安全)。States 按 Agent ID 升序
// (第五轮第三十三批——此前是 map 的遍历序,`batch status` / `batch watch` 每次轮询行序都换一遍)。
func (p *BatchProgress) Snapshot() ProgressSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	states := make([]TargetState, 0, len(p.states))
	for _, st := range p.states {
		states = append(states, *st)
	}
	slices.SortFunc(states, func(a, b TargetState) int { return strings.Compare(a.AgentID, b.AgentID) })
	done := p.succeeded + p.failed
	pending := p.total - p.dispatched
	if pending < 0 {
		pending = 0
	}
	elapsed := time.Now().UnixMilli() - p.startedAt
	var percent float64
	if p.total > 0 {
		percent = float64(done) / float64(p.total) * 100
	}
	// ETA:按已出结局的平均耗时估算剩余(没投的 + 在跑的)
	var eta int64
	if done > 0 {
		avg := elapsed / int64(done)
		eta = avg * int64(pending+p.executing)
	}
	return ProgressSnapshot{
		BatchID:    p.batchID,
		Total:      p.total,
		Dispatched: p.dispatched,
		Succeeded:  p.succeeded,
		Failed:     p.failed,
		Executing:  p.executing,
		Pending:    pending,
		Done:       done,
		Percent:    percent,
		Elapsed:    elapsed,
		ETA:        eta,
		States:     states,
	}
}

// IsDone 是否全部结束(没有 pending/running)。
func (p *BatchProgress) IsDone() bool {
	s := p.Snapshot()
	return s.Done >= s.Total && s.Total > 0
}

// DispatchTracked 执行带实时进度跟踪的一对多分发(不含重试)。
// 返回聚合结果与进度跟踪器;调用方可在分发完成后用 Snapshot() 取最终快照,
// 或在分发 goroutine 外并发地周期性 Snapshot() 拿实时进度。
func (d *batchDispatcher) DispatchTracked(ctx context.Context, req BatchRequest) (BatchResult, *BatchProgress) {
	progress := newBatchProgress(req.BatchID, len(req.AgentIDs))
	// 包装 dispatchFn,在投递前后更新进度
	orig := d.dispatchFn
	br := BatchResult{
		BatchID:   req.BatchID,
		StartedAt: time.Now().UnixMilli(),
		Targets:   make([]TargetResult, len(req.AgentIDs)),
	}
	var wg sync.WaitGroup
	for i, aid := range req.AgentIDs {
		wg.Add(1)
		go func(idx int, agentID string) {
			defer wg.Done()
			progress.markRunning(agentID, "", 1)
			taskID, err := d.dispatchOne(ctx, req, agentID)
			tr := TargetResult{AgentID: agentID, TaskID: taskID, Attempt: 1}
			if err != nil {
				tr.Error = err.Error()
				progress.markFailed(agentID, 1, err.Error())
			} else {
				tr.Delivered = true
				tr.Success = true
				progress.markSucceeded(agentID, taskID, 1)
			}
			br.Targets[idx] = tr
		}(i, aid)
	}
	wg.Wait()
	br.FinishedAt = time.Now().UnixMilli()
	_ = orig
	d.abandonUndelivered(req, &br)
	return br, progress
}

// DispatchWithRetryTracked 带重试 + 进度跟踪的版本。
func (d *batchDispatcher) DispatchWithRetryTracked(ctx context.Context, req BatchRequest) (BatchResult, *BatchProgress) {
	progress := newBatchProgress(req.BatchID, len(req.AgentIDs))
	return d.dispatchWithRetryTracked(ctx, req, progress), progress
}

// dispatchWithRetryTracked 主体:progress 由调用方传入——异步端点(P0-1 批量
// 分发端点化)需要在 goroutine 启动前就持有跟踪器,否则查询端点拿不到进度。
//
// 这里只管投递:投递成功的目标停在 executing,等调用方(异步端点)把任务的执行结果记进来
// (markExecuted / awaitBatchOutcomes)才是终态。重试只针对投递失败的目标——任务跑失败了不重投
// (重跑一条已经执行过的命令可能不是幂等的)。
func (d *batchDispatcher) dispatchWithRetryTracked(ctx context.Context, req BatchRequest, progress *BatchProgress) BatchResult {
	base := BatchResult{
		BatchID:   req.BatchID,
		StartedAt: time.Now().UnixMilli(),
		Targets:   make([]TargetResult, len(req.AgentIDs)),
	}

	// 初始并发投递
	dispatchRound := func(attempt int, idxs []int) {
		var wg sync.WaitGroup
		for _, i := range idxs {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				aid := base.Targets[idx].AgentID
				if aid == "" {
					aid = req.AgentIDs[idx]
				}
				progress.markRunning(aid, "", attempt)
				taskID, err := d.dispatchOne(ctx, req, aid)
				if err == nil {
					// 投递成功只是「交给 Agent 了」:记 executing,成败等任务结果(第五轮第三十一批)
					base.Targets[idx].Delivered = true
					base.Targets[idx].Error = ""
					base.Targets[idx].TaskID = taskID
					progress.markDelivered(aid, taskID, attempt)
				} else {
					base.Targets[idx].Error = err.Error()
					progress.markFailed(aid, attempt, err.Error())
				}
				base.Targets[idx].Attempt = attempt
			}(i)
		}
		wg.Wait()
	}

	// 首轮:全部目标
	all := make([]int, len(req.AgentIDs))
	for i := range all {
		all[i] = i
		base.Targets[i] = TargetResult{AgentID: req.AgentIDs[i], Attempt: 0}
	}
	dispatchRound(1, all)

	if req.MaxRetries <= 0 {
		base.FinishedAt = time.Now().UnixMilli()
		d.abandonUndelivered(req, &base)
		return base
	}
	// 重试:只对投递失败的目标
	for attempt := 1; attempt <= req.MaxRetries; attempt++ {
		var failedIdx []int
		for i, t := range base.Targets {
			if !t.Delivered {
				failedIdx = append(failedIdx, i)
			}
		}
		if len(failedIdx) == 0 {
			break
		}
		backoff := time.Duration(100*(1<<(attempt-1))) * time.Millisecond
		if backoff > time.Second {
			backoff = time.Second
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			base.FinishedAt = time.Now().UnixMilli()
			d.abandonUndelivered(req, &base)
			return base
		}
		dispatchRound(attempt+1, failedIdx)
	}
	base.FinishedAt = time.Now().UnixMilli()
	d.abandonUndelivered(req, &base)
	return base
}
