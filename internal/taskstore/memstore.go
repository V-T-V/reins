// Package main — 内存版 TaskStore(L4 神级提升)。
//
// 实现 TaskStore 接口的纯内存版本,用途:
//  1. 单元测试:不依赖 bbolt 文件,可 mock 任意场景(终态校验/CAS/状态机)
//  2. 未来 Redis 后端的参考实现:所有方法语义一致,换 Redis hash 即可
//  3. 轻量部署:内存模式(无持久化)的底层存储
//
// 并发安全(全程 mu 串行,与 bbolt 单写事务语义一致)。
package taskstore

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// MemoryStore 内存版 TaskStore。
type MemoryStore struct {
	mu      sync.Mutex
	tasks   map[string]*StoredTask
	results map[string]*proto.TaskResult
	// agentTenants 2026 租户加固:agentID → tenant(与 bbolt 的 agent_tenants 同语义;
	// 惰性初始化,容忍测试里的零值构造)。
	agentTenants map[string]string
}

// NewMemoryStore 构造内存存储。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		tasks:        make(map[string]*StoredTask),
		results:      make(map[string]*proto.TaskResult),
		agentTenants: make(map[string]string),
	}
}

func (s *MemoryStore) SaveTask(t StoredTask) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.UpdatedAt == 0 {
		t.UpdatedAt = time.Now().UnixMilli() // 与 Store 同口径:没带更新时间就填现在
	}
	cp := t
	s.tasks[t.Request.TaskID] = &cp
	return nil
}

// CreateTask 与 Store 同语义:ID 已存在返回 ErrTaskExists,不覆盖。
func (s *MemoryStore) CreateTask(t StoredTask) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tasks[t.Request.TaskID]; exists {
		return ErrTaskExists
	}
	cp := t
	s.tasks[t.Request.TaskID] = &cp
	return nil
}

func (s *MemoryStore) GetTask(taskID string) (*StoredTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return nil, fmt.Errorf("任务 %s 不存在", taskID)
	}
	cp := *t
	return &cp, nil
}

// TaskOwner 与 Store 同语义:任务记录里写的归属 Agent;任务不存在返回 ok=false。
func (s *MemoryStore) TaskOwner(taskID string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return "", false, nil
	}
	return t.Request.AgentID, true, nil
}

func (s *MemoryStore) UpdateTaskStatus(taskID, newStatus string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return fmt.Errorf("任务 %s 不存在", taskID)
	}
	if !validTransition(t.Status, newStatus) {
		return fmt.Errorf("非法状态转换 %s→%s", t.Status, newStatus)
	}
	t.Status = newStatus
	// 与 Store 同口径:没带过更新时间、或者这次是回退到 pending,就刷新成现在——回收 / 回退过的任务靠这个
	// 才不会下一轮立刻又超时。(2026-12-30 修:此前这里清成 0。)
	if t.UpdatedAt == 0 || newStatus == StatusPending {
		t.UpdatedAt = time.Now().UnixMilli()
	}
	return nil
}

func (s *MemoryStore) SaveResult(taskID string, r proto.TaskResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := r
	s.results[taskID] = &cp
	return nil
}

func (s *MemoryStore) GetResult(taskID string) (*proto.TaskResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.results[taskID]
	if !ok {
		return nil, fmt.Errorf("结果不存在")
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) ListTasksByStatus(statuses ...string) ([]StoredTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []StoredTask
	for _, t := range s.tasks {
		for _, st := range statuses {
			if t.Status == st {
				out = append(out, *t)
				break
			}
		}
	}
	return out, nil
}

// PendingTasksForAgent 与 Store 同语义:某个 Agent 名下排队中的任务,按任务号排好序(Store 那头按键的顺序 natural 就是这样)。
func (s *MemoryStore) PendingTasksForAgent(agentID string) ([]StoredTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []StoredTask
	for _, t := range s.tasks {
		if t.Status == StatusPending && t.Request.AgentID == agentID {
			out = append(out, *t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Request.TaskID < out[j].Request.TaskID })
	return out, nil
}

// TerminalTaskStatuses 与 Store 同语义:这几条任务里已经到终态的(任务号 → 终态)。
func (s *MemoryStore) TerminalTaskStatuses(taskIDs []string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(taskIDs))
	for _, id := range taskIDs {
		if _, seen := out[id]; seen {
			continue
		}
		if t, ok := s.tasks[id]; ok && isTerminal(t.Status) {
			out[id] = t.Status
		}
	}
	return out, nil
}

func (s *MemoryStore) ListTasks(limit int) ([]StoredTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []StoredTask
	for _, t := range s.tasks {
		out = append(out, *t)
		// limit<=0=不限(与 bbolt Store.ListTasks 口径对齐;原版 limit=0 返回 1 条)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ListTasksQuery 内存版过滤(结构体已在手,无解析可省——直配即可;
// 语义与 Store.ListTasksQuery 对齐:Statuses 非空按状态过滤,Limit 按收录数计)。
func (s *MemoryStore) ListTasksQuery(q TaskQuery) ([]StoredTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]StoredTask, 0, 64)
	statusSet := make(map[string]bool, len(q.Statuses))
	for _, st := range q.Statuses {
		statusSet[st] = true
	}
	for _, t := range s.tasks {
		if len(statusSet) > 0 && !statusSet[t.Status] {
			continue
		}
		if q.AgentID != "" && t.Request.AgentID != q.AgentID {
			continue
		}
		if q.Type != "" && t.Request.Type != q.Type {
			continue
		}
		// 2026 租户加固:与 bbolt Store 同判据——非空 Tenant 只返回该租户的任务
		// (旧记录 Tenant="" 仅 admin 可见)。两实现的租户过滤必须同步,漏一份即泄漏。
		if q.Tenant != "" && t.Tenant != q.Tenant {
			continue
		}
		out = append(out, *t)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out, nil
}

// AgentTenant 返回 Agent 的服务端绑定租户;未绑定返回 ok=false。
func (s *MemoryStore) AgentTenant(agentID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.agentTenants[agentID]
	return t, ok
}

// BindAgentTenant insert-if-absent(锁内查无才写),返回最终生效的租户。
func (s *MemoryStore) BindAgentTenant(agentID, tenant string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if agentID == "" {
		return "", fmt.Errorf("agent_id 不能为空")
	}
	if s.agentTenants == nil {
		s.agentTenants = make(map[string]string)
	}
	if cur, ok := s.agentTenants[agentID]; ok {
		return cur, nil
	}
	s.agentTenants[agentID] = tenant
	return tenant, nil
}

// UnbindAgentTenant 删除绑定;返回是否存在过。
func (s *MemoryStore) UnbindAgentTenant(agentID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if agentID == "" {
		return false, fmt.Errorf("agent_id 不能为空")
	}
	_, existed := s.agentTenants[agentID]
	delete(s.agentTenants, agentID)
	return existed, nil
}

// ListAgentTenants 返回全部绑定(agentID → 租户)的拷贝。
func (s *MemoryStore) ListAgentTenants() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.agentTenants))
	for k, v := range s.agentTenants {
		out[k] = v
	}
	return out, nil
}

func (s *MemoryStore) DeleteTask(taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, taskID)
	delete(s.results, taskID)
	return nil
}

// CASDispatchToPending 与 Store 同语义:pending → dispatched;任务不存在 / 已在别的状态都报错
// (任务不存在也报错:2027-01-01 Relay 架构优化 PR 7,此前「不在 store 就允许投递」)。
func (s *MemoryStore) CASDispatchToPending(taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return fmt.Errorf("任务 %s 不存在", taskID)
	}
	if t.Status != StatusPending {
		return fmt.Errorf("任务 %s 状态 %s,跳过", taskID, t.Status)
	}
	// W2:原子 CAS(与 Store 一致)
	t.Status = StatusDispatched
	t.Attempt++
	t.UpdatedAt = time.Now().UnixMilli()
	return nil
}

// ReapIfStale 与 Store 同语义:任务还是 expectStatus、更新时间不晚于 notAfter(列任务之后没被动过)才回退 pending、刷新更新时间,
// 返回 true;列完之后被动过的什么都不改、返回 false;终态与不存在返回 error(2027-01-01 下一轮第二批)。
func (s *MemoryStore) ReapIfStale(taskID, expectStatus string, notAfter int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return false, fmt.Errorf("任务 %s 不存在", taskID)
	}
	if isTerminal(t.Status) {
		return false, fmt.Errorf("任务 %s 终态 %s,拒绝回退", taskID, t.Status)
	}
	if t.Status != expectStatus || t.UpdatedAt > notAfter {
		return false, nil
	}
	t.Status = StatusPending
	t.UpdatedAt = time.Now().UnixMilli() // 与 Store 同口径:刷新,下一轮不会立刻又回收(2026-12-30 修:此前不动)
	return true, nil
}

// RollbackDispatch 与 Store 同语义:只把还在 dispatched 的退回 pending(次数不退、更新时间刷新),返回 true;
// 其余状态不动、返回 false;不存在返回 error。
func (s *MemoryStore) RollbackDispatch(taskID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return false, fmt.Errorf("任务 %s 不存在", taskID)
	}
	if t.Status != StatusDispatched {
		return false, nil
	}
	t.Status = StatusPending
	t.UpdatedAt = time.Now().UnixMilli()
	return true, nil
}

// NackToPending 与 Store 同语义:非终态 → pending 并退回这次记的 Attempt;已是 pending 的不改。
func (s *MemoryStore) NackToPending(taskID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return false, fmt.Errorf("任务 %s 不存在", taskID)
	}
	if isTerminal(t.Status) {
		return false, fmt.Errorf("任务 %s 终态 %s,拒绝回退", taskID, t.Status)
	}
	if t.Status == StatusPending {
		return false, nil
	}
	t.Status = StatusPending
	if t.Attempt > 0 {
		t.Attempt--
	}
	t.UpdatedAt = time.Now().UnixMilli()
	return true, nil
}

// CancelIfPending 与 Store 同语义:排队中(pending)的任务作废并返回 true;其余状态不动、返回 false。
func (s *MemoryStore) CancelIfPending(taskID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return false, fmt.Errorf("任务 %s 不存在", taskID)
	}
	if t.Status != StatusPending {
		return false, nil
	}
	t.Status = StatusCancelled
	if t.UpdatedAt == 0 {
		t.UpdatedAt = time.Now().UnixMilli()
	}
	return true, nil
}

func (s *MemoryStore) Close() error { return nil }

// RecordResult 与 Store 同语义(见 commit.go):一个临界区里「落结果 + 改状态」;已在终态的只在还没有结果时落、不覆盖。
func (s *MemoryStore) RecordResult(taskID string, r proto.TaskResult, status string) (ResultCommit, error) {
	if status != StatusCompleted && status != StatusFailed {
		return ResultCommit{}, fmt.Errorf("%w: %s", errResultNotTerminal, status)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return ResultCommit{}, fmt.Errorf("任务 %s 不存在", taskID)
	}
	out := ResultCommit{Prev: t.Status}
	if isTerminal(t.Status) && s.results[taskID] != nil {
		return out, nil // 已经有结果了:不覆盖
	}
	cp := r
	s.results[taskID] = &cp
	out.ResultSaved = true
	if !isTerminal(t.Status) {
		t.Status = status
		out.Changed = true
	}
	return out, nil
}

// FailPending 与 Store 同语义(见 commit.go):只把还在排队中的任务转 failed 并落结果;其余状态什么都不动、结果也不落。
func (s *MemoryStore) FailPending(taskID string, r proto.TaskResult) (ResultCommit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return ResultCommit{}, fmt.Errorf("任务 %s 不存在", taskID)
	}
	out := ResultCommit{Prev: t.Status}
	if t.Status != StatusPending {
		return out, nil
	}
	cp := r
	s.results[taskID] = &cp
	t.Status = StatusFailed
	out.Changed, out.ResultSaved = true, true
	return out, nil
}

// CancelTask 与 Store 同语义:不在终态的 → cancelled;已在终态的不动。
func (s *MemoryStore) CancelTask(taskID string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return "", false, fmt.Errorf("任务 %s 不存在", taskID)
	}
	if isTerminal(t.Status) {
		return t.Status, false, nil
	}
	prev := t.Status
	t.Status = StatusCancelled
	if t.UpdatedAt == 0 {
		t.UpdatedAt = time.Now().UnixMilli()
	}
	return prev, true, nil
}

// MarkAcknowledged 与 Store 同语义:→ acknowledged,返回转换前的状态;已是 acknowledged 的不动;终态报错。
func (s *MemoryStore) MarkAcknowledged(taskID string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return "", false, fmt.Errorf("任务 %s 不存在", taskID)
	}
	prev := t.Status
	if prev == StatusAcknowledged {
		return prev, false, nil
	}
	if isTerminal(prev) {
		return prev, false, fmt.Errorf("任务 %s 已是终态 %s,拒绝改回 acknowledged", taskID, prev)
	}
	t.Status = StatusAcknowledged
	return prev, true, nil
}
