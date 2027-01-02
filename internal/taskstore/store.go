package taskstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/V-T-V/reins/proto"
)

// TaskStore 任务持久化接口(M4 神级提升)。
// 抽象 Store 为接口,解锁 relay server 层单测(可 mock,不依赖真 bbolt)。
// 未来水平扩展时,可实现 RedisTaskStore / PostgresTaskStore 替换 bbolt。
type TaskStore interface {
	SaveTask(t StoredTask) error
	GetTask(taskID string) (*StoredTask, error)
	// TaskOwner 任务记录里写的归属 Agent(request.agent_id),不解码任务体——回流帧的归属校验用:Agent 每送一块 stdout
	// 就回一帧进度,每帧都要校验一次,整条读的话任务体 1 MiB 时每帧约 6 毫秒(2027-01-01 下一轮 P1 第一项)。
	// 任务不存在返回 ok=false。两个实现(bbolt / 内存)都必须实现——归属校验不允许只修一份。
	TaskOwner(taskID string) (agentID string, ok bool, err error)
	// PendingTasksForAgent 某个 Agent 名下排队中的任务(上线补投 / 被拒后的补投挑任务用),按任务号排好序。
	// 只读这个 Agent 的那几条——此前把全部 pending 读出来再筛自己的,队列 1 万条时每次约 55 毫秒 / 18 MB / 16 万次分配
	// (2027-01-01 下一轮 P1 第二项)。两个实现(bbolt / 内存)都必须实现——补投挑出来的必须一样。
	PendingTasksForAgent(agentID string) ([]StoredTask, error)
	// TerminalTaskStatuses 这几条任务里已经到终态的:任务号 → 终态;没到终态的、没有记录的不在结果里。
	// 只查状态索引里的三个终态键、一个读事务,不解码任务体——DAG 等终态每 100 毫秒查一遍,整条读的话任务体 1 MiB 的
	// 10 条任务一次约 78 毫秒(2027-01-01 下一轮 P1 第五项)。两个实现(bbolt / 内存)都必须实现。
	TerminalTaskStatuses(taskIDs []string) (map[string]string, error)
	UpdateTaskStatus(taskID, newStatus string) error
	SaveResult(taskID string, r proto.TaskResult) error
	GetResult(taskID string) (*proto.TaskResult, error)
	ListTasksByStatus(statuses ...string) ([]StoredTask, error)
	ListTasks(limit int) ([]StoredTask, error)
	// ListTasksQuery 过滤查询(性能轮 2026-11-14:/api/tasks 下推过滤到存储层,
	// bbolt 路径对非命中记录跳过 json.Unmarshal——2000 任务基准 allocs 26k→~8k)。
	ListTasksQuery(q TaskQuery) ([]StoredTask, error)
	DeleteTask(taskID string) error
	CASDispatchToPending(taskID string) error
	// ReapIfStale 超时回收:任务还是 expectStatus、更新时间不晚于 notAfter(reaper 列任务之后没被动过)才退回 pending、
	// 刷新更新时间,返回 true。列完之后被动过的(状态变了 / 时间变了):什么都不改、返回 false。
	// 已是终态返回 error(拒绝回退);不存在 / 读不出来返回 error。
	// 判断与回退在同一个事务里——调用方拿着的只是列任务时的快照,分两步(先读再回退)的话两步之间任务会被别的路径动过
	// (2027-01-01 下一轮第二批;修前 ReapToPending 不看快照,对已经被拒收 / 又投出去的任务照样回退)。
	// 两个实现(bbolt / 内存)都必须实现——回收不允许只修一份。
	ReapIfStale(taskID, expectStatus string, notAfter int64) (bool, error)
	// NackToPending Agent 拒收(pool_full)专用:非终态 → pending,并把这次投递记的 Attempt 退回去
	// (拒收是背压不是投递失败——不退次数,等空位的任务重投几次就被 MaxTaskAttempts 判成 poison)。
	// 返回 true = 这次调用真的退回了;已是 pending 的不改、返回 false;终态 / 不存在返回 error。
	// 两个实现(bbolt / 内存)都必须实现——补投记账不允许只修一份。
	NackToPending(taskID string) (bool, error)
	// CancelIfPending 排队中(还没投递出去)的任务由 Relay 直接作废:原子 CAS pending→cancelled,返回 true;
	// 已投递(dispatched / acknowledged)或已是终态的返回 false、什么都不改;不存在返回 error。
	// 投递前的 CASDispatchToPending 只认 pending——先在这里改成 cancelled 的,那一头就投不出去;反之亦然。
	// 两个实现(bbolt / 内存)都必须实现——取消排队任务不允许只修一份。
	CancelIfPending(taskID string) (bool, error)
	// RollbackDispatch 投递没成(任务帧没写出去)时的回退:只把还在 dispatched 的退回 pending,返回 true;
	// 投递次数不退(那一次投递确实记了)。任务已不在 dispatched(Agent 抢先 ACK / 回了结果、已被回退或取消)
	// 什么都不改、返回 false;不存在返回 error。
	// 两个实现(bbolt / 内存)都必须实现——投递回退不允许只修一份。
	RollbackDispatch(taskID string) (bool, error)
	// RecordResult Agent 回结果的原子提交:一个写事务里「落结果 + 改状态」。任务不在终态:落结果、转 status
	// (completed / failed),Changed=true。已在终态:结果只在它还没有结果时落(取消之后 Agent 才回来的输出留得住),
	// 已有的不覆盖,状态不动,Changed=false。不存在 / status 不是终态返回 error。
	// 两个实现(bbolt / 内存)都必须实现——结果提交不允许只修一份(修前 Relay 分两步调 SaveResult + UpdateTaskStatus:
	// 第二个结果覆盖第一个,两步之间出错时对外效果也照发)。
	RecordResult(taskID string, r proto.TaskResult, status string) (ResultCommit, error)
	// FailPending Relay 自己判失败(投递前的兜底:任务体过大 / 超过投递次数):排队中的任务 → failed,一个写事务里
	// 「落结果 + 改状态」,Changed=true。不在排队中的(在路上的 / 已终态)什么都不动、Changed=false、结果也不落。
	// 不存在返回 error。两个实现都必须实现——修前按投递之前的那一眼判,最后一次投递在路上时被别的路径判成失败
	// (Agent 正在执行的任务成了 failed、在途减掉、还落了一条假结果)。
	FailPending(taskID string, r proto.TaskResult) (ResultCommit, error)
	// CancelTask 原子取消:不在终态的(pending / dispatched / acknowledged)→ cancelled,返回转换前的状态与 true;
	// 已在终态的不动、返回它的状态与 false;不存在返回 error。两个实现都必须实现。
	CancelTask(taskID string) (string, bool, error)
	// MarkAcknowledged 原子认领:→ acknowledged,返回转换前的状态与 true;已是 acknowledged 的不动(false);
	// 终态返回 error。转换前的状态可能是 pending(帧其实到了、投递却被回退了)——调用方据此把在途补回来。
	// 两个实现都必须实现。
	MarkAcknowledged(taskID string) (string, bool, error)
	// CreateTask 新建任务记录:task_id 已存在时返回 ErrTaskExists、什么都不改。
	// SaveTask 是无条件覆盖——「先 GetTask 再 SaveTask」两步之间没有互斥,并发的同 ID 提交会全部过查重、
	// 互相覆盖(2026-12-22 实测:同一个 task_id 并发提交 8 次,8 个都回 202)。凡是「新建」语义的入口都走它。
	// 两个实现(bbolt / 内存)都必须实现——创建不覆盖不允许只修一份。
	CreateTask(task StoredTask) error
	// AgentTenant 返回 Agent 的服务端绑定租户(2026 租户加固:注册时由 Relay 按连接
	// 凭据写入,是 Agent 归属的权威来源;离线后仍可查)。未绑定返回 ok=false。
	// 两个实现(bbolt/内存)都必须实现——归属与租户过滤不允许只修一份。
	AgentTenant(agentID string) (string, bool)
	// BindAgentTenant 把 Agent 绑定到租户(insert-if-absent):返回**最终生效**的租户
	// (已绑定时返回既有绑定而不覆盖),调用方须比较返回值与期望值。
	BindAgentTenant(agentID, tenant string) (string, error)
	// UnbindAgentTenant 解除绑定(仅全局 admin 经管理接口调用:机器转手、绑错租户后的纠错出口)。
	// 返回是否存在过绑定。
	UnbindAgentTenant(agentID string) (bool, error)
	// ListAgentTenants 全部绑定(agentID → 租户;"" = admin 域),供管理接口枚举。
	ListAgentTenants() (map[string]string, error)
	Close() error
}

// TaskQuery ListTasksQuery 的过滤条件(全空=等价 ListTasks 全量倒序)。
type TaskQuery struct {
	Statuses []string // 状态过滤(非空走 tasks_by_status 索引,与 ListTasksByStatus 同路径)
	AgentID  string   // 精确匹配;空=不过滤
	Type     string   // 精确匹配;空=不过滤
	Tenant   string   // 2026 租户加固:租户过滤(非空=只返回该租户的任务;空=admin 视角不过滤)
	Limit    int      // 返回条数上限(<=0=不限);两路径都按"已收录数"计数
}

// 任务状态机：
//
//	pending     —— Console 已提交，待 Agent 上线投递
//	dispatched  —— 已投递给 Agent，等待 ACK/结果
//	acknowledged—— Agent 已 ACK（收到）
//	completed   —— Agent 已回结果（终态）
//	failed      —— 执行失败（终态）
//
// cancelled   —— 被取消(终态)
//
// R1 修复:Status 常量统一用 proto 包定义(单一真相源)。
// relay 包通过 alias 引用,消除双份定义的漂移风险。
const (
	StatusPending      = proto.StatusPending
	StatusDispatched   = proto.StatusDispatched
	StatusAcknowledged = proto.StatusAcknowledged
	StatusCompleted    = proto.StatusCompleted
	StatusFailed       = proto.StatusFailed
	StatusCancelled    = proto.StatusCancelled
)

// bbolt bucket 名。
const (
	bucketTasks   = "tasks"
	bucketResults = "results"
	// F1：状态索引 bucket，key="status\x00taskID"，value=nil。
	// ListTasksByStatus 按前缀扫描，避免全表遍历 + 逐条 Unmarshal。
	bucketTasksByStatus = "tasks_by_status"
	// 任务 → 归属 Agent 的索引(2027-01-01 下一轮 P1 第一项),key=taskID,value=ownerValue(agentID)。
	// 回流帧的归属校验走它,不解码任务体;加索引之前写下的记录第一次查到时补上(见 TaskOwner)。
	bucketTaskOwner = "task_owner"
	// 「排队中」的按 Agent 索引(2027-01-01 下一轮 P1 第二项),key=agentID+"\x00"+taskID,value 空。
	// 给某个 Agent 挑排队中的任务(上线补投 / 被拒后的补投)按前缀扫它,只读这个 Agent 的那几条;进 / 出排队中
	// 都经 leaveTaskStatus / enterTaskStatus 记这一笔。每次打开库按排队中的记录整个重建一遍(见 OpenStore)。
	bucketTasksPendingByAgent = "tasks_pending_by_agent"
)

// ownerValue 归属索引的值:头一个字节只是为了让值不为空(别依赖 bbolt 对「键在、值空」回什么)。
func ownerValue(agentID string) []byte { return append([]byte{1}, agentID...) }

// statusKey 构造状态索引 key："status\x00taskID"。
func statusKey(status, taskID string) []byte {
	return []byte(status + "\x00" + taskID)
}

// pendingAgentKey 「排队中」的按 Agent 索引的 key："agentID\x00taskID"。
func pendingAgentKey(agentID, taskID string) []byte {
	return []byte(agentID + "\x00" + taskID)
}

// leaveTaskStatus 任务离开某个状态(写事务里):从状态索引里拿掉;离开的是排队中,再从「排队中」的按 Agent 索引里拿掉。
// agentID 是它在这个状态期间的归属(覆盖保存改了归属时,是旧记录里的那个)。
func leaveTaskStatus(tx *bolt.Tx, taskID, status, agentID string) error {
	if err := tx.Bucket([]byte(bucketTasksByStatus)).Delete(statusKey(status, taskID)); err != nil {
		return err
	}
	if status == StatusPending {
		return tx.Bucket([]byte(bucketTasksPendingByAgent)).Delete(pendingAgentKey(agentID, taskID))
	}
	return nil
}

// enterTaskStatus 任务进入某个状态(写事务里):记进状态索引;进入的是排队中,再记进「排队中」的按 Agent 索引。
func enterTaskStatus(tx *bolt.Tx, taskID, status, agentID string) error {
	if status == StatusPending {
		if err := tx.Bucket([]byte(bucketTasksPendingByAgent)).Put(pendingAgentKey(agentID, taskID), []byte{}); err != nil {
			return err
		}
	}
	return tx.Bucket([]byte(bucketTasksByStatus)).Put(statusKey(status, taskID), []byte{})
}

// moveTaskStatus 同一个 Agent 名下的任务从 from 转到 to:离开 from、进入 to。改任务状态的各条路径都走它——
// 各写各的索引代码时,加一个索引就要改十余处,漏一处就和状态索引对不上。
func moveTaskStatus(tx *bolt.Tx, taskID, agentID, from, to string) error {
	if err := leaveTaskStatus(tx, taskID, from, agentID); err != nil {
		return err
	}
	return enterTaskStatus(tx, taskID, to, agentID)
}

// rebuildPendingByAgent 把「排队中」的按 Agent 索引整个重建一遍(只扫排队中的那些),每次打开库都做。
// 不靠「已经建过」的记号:加索引之前写下的记录在索引里没有;回退过旧版本再升回来,旧版本新建的排队任务也没有——
// 记号在、记录却是旧版本写的,那些任务就永远挑不出来。代价是排队中的条数 × 一次解码(1 万条约 55 毫秒)。
func rebuildPendingByAgent(tx *bolt.Tx) error {
	idx := tx.Bucket([]byte(bucketTasksByStatus))
	byAgent := tx.Bucket([]byte(bucketTasksPendingByAgent))
	tasks := tx.Bucket([]byte(bucketTasks))
	// 先清空:删掉之后不能再 Next(当前这一条已经没了,Next 会跳过一条),从刚删掉的键再定位
	c := byAgent.Cursor()
	for k, _ := c.First(); k != nil; k, _ = c.Seek(k) {
		if err := c.Delete(); err != nil {
			return err
		}
	}
	prefix := []byte(StatusPending + "\x00")
	c = idx.Cursor()
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
		raw := tasks.Get(k[len(prefix):])
		if raw == nil {
			continue
		}
		var t StoredTask
		if json.Unmarshal(raw, &t) != nil {
			continue
		}
		if err := byAgent.Put(pendingAgentKey(t.Request.AgentID, t.Request.TaskID), []byte{}); err != nil {
			return err
		}
	}
	return nil
}

// StoredTask 持久化的任务记录。
type StoredTask struct {
	Request   proto.TaskRequest `json:"request"`
	Status    string            `json:"status"`
	Attempt   int               `json:"attempt"`
	CreatedAt int64             `json:"created_at"` // Unix 毫秒
	UpdatedAt int64             `json:"updated_at"`
	Submitted string            `json:"submitted_by,omitempty"` // 提交者（审计用，C9 填充）
	Tenant    string            `json:"tenant,omitempty"`       // 2026 租户加固:提交者凭据绑定的租户;空=旧记录/admin 域(仅 admin 可见)
}

// MaxTaskAttempts 任务最大投递次数（E2/W1）。
// 超过后转 failed 终态，避免 poison task（永远失败）无限重投。
const MaxTaskAttempts = 5

// terminalStatuses 三种终态(不可再变更)。isTerminal 与 TerminalTaskStatuses(按状态索引探这三个键)共用这一份——
// 多一种终态只改这里。
var terminalStatuses = []string{StatusCompleted, StatusFailed, StatusCancelled}

// isTerminal 判断状态是否为终态（不可再变更）。
// P2-2 修复：终态一旦写入，拒绝后续变更，避免 cancel 与 result 竞态导致状态漂移。
func isTerminal(status string) bool {
	for _, terminal := range terminalStatuses {
		if status == terminal {
			return true
		}
	}
	return false
}

// validTransition 校验从 from 到 to 的状态转换是否合法。
//
// 规则：
//   - 终态不可变更（completed/failed/cancelled → 任何 都拒绝）
//   - pending → dispatched/acknowledged/cancelled 允许
//   - dispatched → acknowledged/pending(回退)/cancelled 允许
//   - acknowledged → completed/failed/pending(超时回退)/cancelled 允许
func validTransition(from, to string) bool {
	if isTerminal(from) {
		return false // 终态锁死
	}
	// 非终态间的转换基本都允许（具体语义由调用方保证）
	return true
}

// UpdateTaskStatus 带状态机校验的状态更新。
// 若当前状态为终态或转换非法，返回错误且不更新。
//
// E1/B2 修复：把"读当前态→校验→写新态"合并进单个 db.Update 写事务。
// bbolt 写事务天然串行，保证 reaper 与 result 并发时不会丢失更新
// （原 View+Update 两步非原子，可能 completed 被 reaper 覆盖为 pending）。
func (s *Store) UpdateTaskStatus(taskID, newStatus string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketTasks))
		raw := bucket.Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		if !validTransition(current.Status, newStatus) {
			return fmt.Errorf("非法状态转换 %s→%s（终态不可变更）", current.Status, newStatus)
		}
		oldStatus := current.Status
		current.Status = newStatus
		now := time.Now().UnixMilli()
		if current.UpdatedAt == 0 || newStatus == StatusPending {
			current.UpdatedAt = now // reaper 回退时刷新 UpdatedAt(m3 修复)
		}
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		id := []byte(taskID)
		// F1：更新状态索引（删旧加新）
		if oldStatus != newStatus {
			if err := moveTaskStatus(tx, taskID, current.Request.AgentID, oldStatus, newStatus); err != nil {
				return err
			}
		}
		return tx.Bucket([]byte(bucketTasks)).Put(id, data)
	})
}

// CASDispatchToPending 原子 CAS:只允许 pending→dispatched 转换成功。
// 用于 P0-C3 修复:dispatchTask 投递前占坑,防止并发重复投递。
// 返回 nil 表示 CAS 成功(本调用方获得投递权),返回 error 表示已被投递 / 终态 / 任务不存在 / 记录读不出来。
//
// 任务不存在与记录读不出来都报错(2027-01-01 Relay 架构优化 PR 7):此前「不在 store 就允许投递」是给不经持久化的调用方
// 留的——开着持久化的投递现在先拒「不在存储里」的任务,没有这样的调用方了,留着就是一扇旁路(绕过入口直接调投递,存储这头放行);
// 记录读不出来时返回 nil 更糟——放行了,记录却没改成 dispatched,之后还会再投。
func (s *Store) CASDispatchToPending(taskID string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketTasks))
		raw := bucket.Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		// 只允许从 pending 转为 dispatched(占坑)
		// 已是 dispatched/acknowledged 说明并发投递,跳过(幂等)
		if current.Status != StatusPending {
			return fmt.Errorf("任务 %s 状态为 %s,已被投递或终态,跳过", taskID, current.Status)
		}
		// W2:原子完成 pending→dispatched + Attempt++ + 索引(一步到位)。
		// 原实现"只检查不改",dispatchTask 后续用 SaveTask 裸覆盖——若 Agent 极快回 result
		// 使任务 completed,SaveTask(dispatched) 会覆盖终态 → reaper 重投 → 重复执行。
		current.Status = StatusDispatched
		current.Attempt++
		current.UpdatedAt = time.Now().UnixMilli()
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		id := []byte(taskID)
		if err := moveTaskStatus(tx, taskID, current.Request.AgentID, StatusPending, StatusDispatched); err != nil {
			return err
		}
		return bucket.Put(id, data)
	})
}

// errTaskMovedSinceListing ReapIfStale 的内部信号:reaper 列任务之后这条任务被动过(状态 / 更新时间变了),
// 对外是「没改 + nil」。
var errTaskMovedSinceListing = errors.New("列任务之后任务被动过")

// ReapIfStale 超时回收(reaper 专用):任务还是 expectStatus、更新时间不晚于 notAfter(reaper 列任务之后没被动过)
// 才回退 pending、刷新 UpdatedAt(m3 修复:刷新避免下轮立即回收)。
//
// P0-C2:reaper 用它替代裸 SaveTask——终态任务拒绝回退、返回 error,防止覆盖终态导致重复执行。
// 列完之后被动过的(被拒收 / 又投出去 / 已认领 / 已被别的路径回收)什么都不改:reaper 手里只是列任务时的快照。
// 修前不看快照,判断与回退在 Relay 那头分两步(先读当前状态、再回退):两步之间任务被拒收的话,回退对排队中的任务
// 照样「成功」,在途却按读到的旧状态再减一次,回收之后的那次补投把刚被拒收的又投出去;被拒收之后又投出去的会被拖回排队、
// 再补投一次(2027-01-01 下一轮第二批)。
//
// 结果只看 Batch 返回的 error,不在闭包里记(闭包重跑时中间结果不能带过来,同 CancelIfPending)。
func (s *Store) ReapIfStale(taskID, expectStatus string, notAfter int64) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return false, ErrStoreClosed
	}
	err := s.db.Batch(func(tx *bolt.Tx) error {
		raw := tx.Bucket([]byte(bucketTasks)).Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		// P0-C2 核心:终态任务拒绝回退,避免重复执行
		if isTerminal(current.Status) {
			return fmt.Errorf("任务 %s 已是终态 %s,拒绝回退", taskID, current.Status)
		}
		if current.Status != expectStatus || current.UpdatedAt > notAfter {
			return errTaskMovedSinceListing // 列任务之后被动过:不是这一轮要回收的那一眼
		}
		oldStatus := current.Status
		current.Status = StatusPending
		current.UpdatedAt = time.Now().UnixMilli()
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if oldStatus != StatusPending {
			if err := moveTaskStatus(tx, taskID, current.Request.AgentID, oldStatus, StatusPending); err != nil {
				return err
			}
		}
		return tx.Bucket([]byte(bucketTasks)).Put([]byte(taskID), data)
	})
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errTaskMovedSinceListing) {
		return false, nil
	}
	return false, err
}

// errTaskNotPending CancelIfPending / FailPending 的内部信号:任务不在排队中(已投递 / 已是终态),对外是「没改 + nil」。
var errTaskNotPending = errors.New("任务不在排队中")

// CancelIfPending 排队中的任务直接作废(原子 CAS pending→cancelled),返回是否真的改了。
//
// 2026-12-27 第五轮第四十批:此前取消一律先找 Agent 的连接,离线就回 404「不在线」——排队中的任务谁也取消不了,
// Agent 一上线照样执行。这里与投递(deliverTask 的 CASDispatchToPending)抢同一个前置状态:
// 先改成 cancelled 的,投递那一头就占不到坑;投递先占到的,这里返回 false、什么都不改(由调用方转发给 Agent)。
//
// 结果只看 Batch 返回的 error,不在闭包里记:bbolt 的 Batch 在同一批里别的调用报错时会把整批回滚、去掉出错的那个
// 再跑一遍,闭包可能被调用多次——第一次调用里改成了、事务却被回滚,闭包里记下的「成功」就是假的
// (与投递并发的用例第一版就是这么「两边都赢了」的)。闭包每次按当下的事务重算,结果才是提交了的那个。
func (s *Store) CancelIfPending(taskID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return false, ErrStoreClosed
	}
	err := s.db.Batch(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketTasks))
		raw := bucket.Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		if current.Status != StatusPending {
			return errTaskNotPending // 已投递 / 已是终态:不是「排队中」,不动
		}
		current.Status = StatusCancelled
		// UpdatedAt 与 UpdateTaskStatus 同口径(只在原来为 0 时填):两条取消路径落下的记录一个样
		if current.UpdatedAt == 0 {
			current.UpdatedAt = time.Now().UnixMilli()
		}
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if err := moveTaskStatus(tx, taskID, current.Request.AgentID, StatusPending, StatusCancelled); err != nil {
			return err
		}
		return bucket.Put([]byte(taskID), data)
	})
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errTaskNotPending) {
		return false, nil
	}
	return false, err
}

// errAlreadyPending NackToPending 的内部信号:任务已经在排队中(重复的拒收帧 / 已被回退),对外是「false + nil」。
var errAlreadyPending = errors.New("任务已在排队中")

// NackToPending Agent 拒收(pool_full)专用:非终态 → pending,并把这次投递记的 Attempt 退回去。
// 已经是 pending 的(重复的拒收帧、reaper 已经回退过)什么都不改——不然同一条任务每收到一帧就多退一次。
// 已是终态的返回 error,不修改。
//
// 结果只看 Batch 返回的 error,不在闭包里记(2027-01-01 下一轮第二批):修前在闭包里给 `moved` 赋值——
// bbolt 的 Batch 在同一批里别的调用报错时会把整批回滚、重跑闭包,上一次运行记下的「退回了」会带过来
// (第一次运行改成了、事务却被回滚;重跑时任务已被别的路径退回,走了「已是 pending」那条、没有重新赋值)——
// 调用方据此把在途再减一次。同文件的 CancelIfPending / RollbackDispatch 与 commit.go 里的四个都是按信号传的。
func (s *Store) NackToPending(taskID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return false, ErrStoreClosed
	}
	err := s.db.Batch(func(tx *bolt.Tx) error {
		raw := tx.Bucket([]byte(bucketTasks)).Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		if isTerminal(current.Status) {
			return fmt.Errorf("任务 %s 已是终态 %s,拒绝回退", taskID, current.Status)
		}
		oldStatus := current.Status
		if oldStatus == StatusPending {
			return errAlreadyPending
		}
		current.Status = StatusPending
		if current.Attempt > 0 {
			current.Attempt--
		}
		current.UpdatedAt = time.Now().UnixMilli()
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if err := moveTaskStatus(tx, taskID, current.Request.AgentID, oldStatus, StatusPending); err != nil {
			return err
		}
		return tx.Bucket([]byte(bucketTasks)).Put([]byte(taskID), data)
	})
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errAlreadyPending) {
		return false, nil
	}
	return false, err
}

// errTaskNotDispatched RollbackDispatch 的内部信号:任务不在 dispatched(没投出去过 / 已被 Agent 认领 / 已终态),
// 对外是「false + nil」。
var errTaskNotDispatched = errors.New("任务不在投递中")

// RollbackDispatch 投递没成(任务帧没写出去)时的回退:只把还在 dispatched 的任务退回 pending,返回 true;
// 投递次数不退(那一次投递确实记了),更新时间刷新(与别的回退同口径)。
//
// 2026-12-30(Relay 架构优化 PR 2):此前回退走的是 UpdateTaskStatus——它只挡终态,Agent 抢在「写失败」
// 回报之前 ACK 了(帧其实到了)的任务会被从 acknowledged 拖回 pending,随后再投一次、重复执行。
// 现在只认 dispatched:任务已不在 dispatched 的什么都不改、返回 false——在途计数与补投都按这个返回值定,
// 调用方各自再查一遍状态会和这里错位。不存在返回 error。
// 结果只看 Batch 返回的 error,不在闭包里记(与 CancelIfPending 同:同一批里别的调用报错时闭包会被重跑)。
func (s *Store) RollbackDispatch(taskID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return false, ErrStoreClosed
	}
	err := s.db.Batch(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketTasks))
		raw := bucket.Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		if current.Status != StatusDispatched {
			return errTaskNotDispatched // 已被 Agent 认领 / 已终态 / 已经回退过:不动
		}
		current.Status = StatusPending
		current.UpdatedAt = time.Now().UnixMilli()
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if err := moveTaskStatus(tx, taskID, current.Request.AgentID, StatusDispatched, StatusPending); err != nil {
			return err
		}
		return bucket.Put([]byte(taskID), data)
	})
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errTaskNotDispatched) {
		return false, nil
	}
	return false, err
}

// Store 基于 bbolt 的任务持久化层。
//
// 修复 R2(P0) + F1(P1)：Relay 重启后内存任务全部丢失。
// bbolt 单文件、纯 Go、单写多读，与单二进制部署契合。
//
// 并发：bbolt 自身支持多读单写（读事务可并发，写事务由它自己串行），业务层的写不需要再互斥。
// Store 这把锁只保护一件事：Close 换掉 s.db——其余方法持读锁用 s.db，Close 持写锁等它们都返回。
type Store struct {
	db   *bolt.DB
	mu   sync.RWMutex // 写锁只给 Close(换掉 s.db);其余方法读锁——用 s.db 期间库不会被关,读之间不互斥
	path string
}

// batchWindow bbolt 合并写事务的窗口(MaxBatchDelay):走 db.Batch 的写,头一个调用最多等这么久,等别的调用凑进同一次提交。
//
// bbolt 默认 10 ms,对这个存储两头都不划算。没有并发可以合并时,孤立的一次写白等一个窗口——状态更新 / 投递占位 / 结果落盘
// 都走 Batch,一个任务的生命周期至少三次。有并发时,一起等锁的那些调用在上一批提交之后同一瞬间回来,几微秒内就凑齐下一批,
// 窗口再长只是多等。2027-01-02 下一轮第四批按基准定成 1 ms(batch_window_bench_test.go;改前改后两个二进制交错量):
// 孤立的一次写(状态更新 / 保存)约 13.6 ms → 约 4.4 ms——省下的就是窗口,剩下的是 fsync;16 个协程并发新建 400 条
// 1.24 s → 0.17 s。fsync 没动:每次提交照旧落盘。
const batchWindow = time.Millisecond

// OpenStore 打开（或创建）持久化存储。path 为 .db 文件路径。
func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("打开 bbolt 失败: %w", err)
	}
	db.MaxBatchDelay = batchWindow
	// 初始化 buckets;「排队中」的按 Agent 索引每次打开都重建一遍(理由见 rebuildPendingByAgent)
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range []string{bucketTasks, bucketResults, bucketTasksByStatus, bucketTaskOwner, bucketTasksPendingByAgent} {
			if _, err := tx.CreateBucketIfNotExists([]byte(b)); err != nil {
				return err
			}
		}
		return rebuildPendingByAgent(tx)
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db, path: path}, nil
}

// Close 关闭存储:等正在进行的读写(它们持读锁)都返回,再关库;之后各方法报 ErrStoreClosed(读方法按 P2-7 回空值)。
//
// 2026-12-23 之前只有写方法持锁:其余方法不加锁读 s.db、这里加锁写 s.db = nil——读与写并发是数据竞争
// (竞态检测下报),更要紧的是「检查非 nil → 这里置 nil → 调 s.db.View」会空指针 panic,而且不等正在跑的读写。
// 写方法原来持的也是这把锁:它们的互斥由 bbolt 负责(写事务串行、Batch 自己合批),所以一律改成读锁。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// SaveTask 保存/更新任务记录，并维护状态索引。
//
// UpdatedAt 处理：若调用方未设（为 0）则自动填当前时间；若已设则保留。
// F1：同时更新 bucketTasksByStatus 索引，让 ListTasksByStatus 走索引而非全表扫描。
func (s *Store) SaveTask(t StoredTask) error {
	if t.UpdatedAt == 0 {
		t.UpdatedAt = time.Now().UnixMilli()
	}
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		taskID := []byte(t.Request.TaskID)
		// 若已有旧记录,先让旧记录从它的旧状态里离开(状态索引;旧状态是排队中的,还有旧归属名下的按 Agent 索引——
		// 归属可能也变了)。解不开的旧记录不动索引(与修前同)
		if old := tx.Bucket([]byte(bucketTasks)).Get(taskID); old != nil {
			var prev StoredTask
			if json.Unmarshal(old, &prev) == nil {
				if err := leaveTaskStatus(tx, t.Request.TaskID, prev.Status, prev.Request.AgentID); err != nil {
					return err
				}
			}
		}
		// 写任务记录与它的归属
		if err := tx.Bucket([]byte(bucketTasks)).Put(taskID, data); err != nil {
			return err
		}
		if err := tx.Bucket([]byte(bucketTaskOwner)).Put(taskID, ownerValue(t.Request.AgentID)); err != nil {
			return err
		}
		// 进新状态(状态索引;排队中的话还有按 Agent 索引)
		return enterTaskStatus(tx, t.Request.TaskID, t.Status, t.Request.AgentID)
	})
}

// CreateTask 新建任务记录:task_id 已存在时返回 ErrTaskExists、什么都不改——「查有没有」与「写进去」
// 在同一个写事务里。UpdatedAt 为 0 时填当前时间;同时写状态索引与归属索引(与 SaveTask 同)。
// 经 db.Batch 提交(与其余写路径一样,2027-01-02 下一轮第四批;此前是 Update):批量下发是每个目标一个协程,
// 几百个目标同时建记录,各提交一次就是几百次 fsync 排队——走 Batch 才能凑进同一次提交。
// Batch 的函数在整批事务被退回时会被重跑,所以函数里只做事务内的读写、不带别的副作用。
// inCreateTaskTx 测试接缝:CreateTask 的事务函数开跑时调用(带任务号和所在事务;生产里是 nil)。
// 用来验证并发新建确实合并进了同一个事务——几个调用拿到的是同一个 *bolt.Tx。
var inCreateTaskTx func(taskID string, tx *bolt.Tx)

func (s *Store) CreateTask(t StoredTask) error {
	if t.UpdatedAt == 0 {
		t.UpdatedAt = time.Now().UnixMilli()
	}
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		if inCreateTaskTx != nil {
			inCreateTaskTx(t.Request.TaskID, tx)
		}
		id := []byte(t.Request.TaskID)
		if tx.Bucket([]byte(bucketTasks)).Get(id) != nil {
			return ErrTaskExists
		}
		if err := tx.Bucket([]byte(bucketTasks)).Put(id, data); err != nil {
			return err
		}
		if err := tx.Bucket([]byte(bucketTaskOwner)).Put(id, ownerValue(t.Request.AgentID)); err != nil {
			return err
		}
		// 进初始状态(状态索引;一开始就排队中的话还有按 Agent 索引)
		return enterTaskStatus(tx, t.Request.TaskID, t.Status, t.Request.AgentID)
	})
}

// afterOwnerExistsView 测试接缝:TaskOwner 的慢路径里「看记录在不在」的读事务结束之后调用(生产里是 nil)。
var afterOwnerExistsView func()

// TaskOwner 任务记录里写的归属 Agent,不解码任务体:查归属索引。
// 索引里没有的(加索引之前写下的记录)走慢路径——先只读地看记录在不在(乱写的任务号到此为止,不占写锁),
// 在的话一个写事务里「重读记录 + 写索引」:看与补之间任务被删了 / 归属被改了,补进去的仍是它当下的归属,不会留下错的。
func (s *Store) TaskOwner(taskID string) (string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return "", false, nil
	}
	var owner string
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket([]byte(bucketTaskOwner)).Get([]byte(taskID))
		if raw == nil {
			return nil
		}
		owner, found = string(raw[1:]), true
		return nil
	})
	if err != nil || found {
		return owner, found, err
	}
	exists, err := s.taskRecordExists(taskID)
	if afterOwnerExistsView != nil {
		afterOwnerExistsView()
	}
	if err != nil || !exists {
		return "", false, err
	}
	return s.backfillOwner(taskID)
}

// taskRecordExists 任务记录在不在(只读事务,不解码)。
func (s *Store) taskRecordExists(taskID string) (bool, error) {
	exists := false
	err := s.db.View(func(tx *bolt.Tx) error {
		exists = tx.Bucket([]byte(bucketTasks)).Get([]byte(taskID)) != nil
		return nil
	})
	return exists, err
}

// backfillOwner 一个写事务里重读任务记录、把它的归属写进索引。
func (s *Store) backfillOwner(taskID string) (string, bool, error) {
	var owner string
	found := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		raw := tx.Bucket([]byte(bucketTasks)).Get([]byte(taskID))
		if raw == nil {
			return nil
		}
		var t StoredTask
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		owner, found = t.Request.AgentID, true
		return tx.Bucket([]byte(bucketTaskOwner)).Put([]byte(taskID), ownerValue(t.Request.AgentID))
	})
	return owner, found, err
}

// PendingTasksForAgent 某个 Agent 名下排队中的任务:按前缀扫「排队中」的按 Agent 索引,只读这个 Agent 的那几条
// (键是 agentID + 任务号,所以结果按任务号排好序,与 ListTasksByStatus 再筛的顺序一样)。
// 记录已经不在了的、或者读出来已经不是「这个 Agent 名下排队中」了的,跳过——索引和记录在同一个写事务里改,后一种
// 只在索引维护有错时出现;挑任务的这一头不把「已经投出去的」当成排队中的交出去(那会白占一次投递)。
func (s *Store) PendingTasksForAgent(agentID string) ([]StoredTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, nil
	}
	var out []StoredTask
	prefix := pendingAgentKey(agentID, "")
	err := s.db.View(func(tx *bolt.Tx) error {
		byAgent := tx.Bucket([]byte(bucketTasksPendingByAgent))
		tasks := tx.Bucket([]byte(bucketTasks))
		c := byAgent.Cursor()
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			raw := tasks.Get(k[len(prefix):])
			if raw == nil {
				continue // 索引里有、记录已经不在了:跳过
			}
			var t StoredTask
			if json.Unmarshal(raw, &t) == nil && t.Status == StatusPending && t.Request.AgentID == agentID {
				out = append(out, t)
			}
		}
		return nil
	})
	return out, err
}

// TerminalTaskStatuses 这几条任务里已经到终态的:任务号 → 终态;没到终态的、没有记录的不在结果里。
// 只查状态索引里的三个终态键,一个读事务里查完,不解码任务体。关闭之后回空(没有一条算到终态)。
func (s *Store) TerminalTaskStatuses(taskIDs []string) (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]string, len(taskIDs))
	if s.db == nil {
		return out, nil
	}
	err := s.db.View(func(tx *bolt.Tx) error {
		idx := tx.Bucket([]byte(bucketTasksByStatus))
		for _, id := range taskIDs {
			if _, seen := out[id]; seen {
				continue
			}
			for _, status := range terminalStatuses {
				if idx.Get(statusKey(status, id)) != nil {
					out[id] = status
					break
				}
			}
		}
		return nil
	})
	return out, err
}

// afterReadView 测试接缝:GetTask / GetResult 的读事务结束之后调用(测试里在这里让库扩容、重新映射;生产里是 nil)。
var afterReadView func()

// GetTask 读取单个任务。
// P2-7：db==nil 返回 nil（优雅降级）。
//
// 2026-12-23:解析挪进读事务里。bucket.Get 给的字节直接指向 bbolt 的内存映射,只在这次事务期间有效——
// 此前在事务结束之后才解析,并发写入让库扩容(重新映射、旧地址被解除映射)时进程段错误退出
// (Linux 门禁上被「同时提交 40 个电源操作」的用例撞出来一次:fatal error: fault,调用栈 json.Unmarshal ← GetTask)。
func (s *Store) GetTask(taskID string) (*StoredTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, nil
	}
	var t StoredTask
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket([]byte(bucketTasks)).Get([]byte(taskID))
		if raw == nil {
			return nil
		}
		found = true
		return json.Unmarshal(raw, &t)
	})
	if afterReadView != nil {
		afterReadView()
	}
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return &t, nil
}

// SaveResult 保存任务结果。
// P2-7 修复：检查 db != nil，防 Close 后写 panic。
func (s *Store) SaveResult(taskID string, r proto.TaskResult) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(bucketResults)).Put([]byte(taskID), data)
	})
}

// GetResult 读取任务结果(解析在读事务里做,理由同 GetTask)。
func (s *Store) GetResult(taskID string) (*proto.TaskResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, nil
	}
	var r proto.TaskResult
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket([]byte(bucketResults)).Get([]byte(taskID))
		if raw == nil {
			return nil
		}
		found = true
		return json.Unmarshal(raw, &r)
	})
	if afterReadView != nil {
		afterReadView()
	}
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return &r, nil
}

// ListTasksByStatus 列出指定状态的任务（用于 reaper / recoverInFlightTasks）。
//
// F1 优化：走 bucketTasksByStatus 索引按前缀扫描，O(匹配数) 而非 O(全表)。
// 原 1000 任务全表扫描 11ms → 索引扫描仅遍历匹配状态的任务。
func (s *Store) ListTasksByStatus(statuses ...string) ([]StoredTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, nil
	}
	var out []StoredTask
	err := s.db.View(func(tx *bolt.Tx) error {
		idxBucket := tx.Bucket([]byte(bucketTasksByStatus))
		taskBucket := tx.Bucket([]byte(bucketTasks))
		for _, status := range statuses {
			prefix := []byte(status + "\x00")
			c := idxBucket.Cursor()
			for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
				// k = "status\x00taskID"，提取 taskID
				taskID := k[len(prefix):]
				raw := taskBucket.Get(taskID)
				if raw == nil {
					continue // 索引与数据不一致（理论上不会），跳过
				}
				var t StoredTask
				if json.Unmarshal(raw, &t) == nil {
					out = append(out, t)
				}
			}
		}
		return nil
	})
	return out, err
}

// ListTasks 列出全部任务（最新在前），供审计/查询。
func (s *Store) ListTasks(limit int) ([]StoredTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, ErrStoreClosed
	}
	var out []StoredTask
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket([]byte(bucketTasks)).Cursor()
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			var t StoredTask
			if json.Unmarshal(v, &t) == nil {
				out = append(out, t)
				if limit > 0 && len(out) >= limit {
					break
				}
			}
		}
		return nil
	})
	return out, err
}

// ListTasksQuery 过滤查询(性能轮 2026-11-14)。
//
// 与"ListTasks 全量 + handler 内存过滤"的差别:agent/type 过滤在存储层用
// 必要条件子串预筛——精确匹配的记录,其 JSON 字节必含过滤值子串(仅对
// JSON 安全串生效,见 jsonSafePlainTask);子串不命中直接跳过整条
// json.Unmarshal。2000 任务 + agent 过滤基准:非命中 80% 免解析。
//
// 行为口径:Statuses 非空走状态索引(与 ListTasksByStatus 同路径);
// Limit 按"已收录(匹配)数"计数——与 ListTasks 的"解析成功数"上限同义,
// 内存上界一致(Limit × sizeof(StoredTask))。
func (s *Store) ListTasksQuery(q TaskQuery) ([]StoredTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, ErrStoreClosed
	}
	// 必要条件 needle(过滤值 JSON 不安全时不启用,正确性优先)
	var agentNeedle, typeNeedle, tenantNeedle []byte
	if q.AgentID != "" && jsonSafePlainTask(q.AgentID) {
		agentNeedle = []byte(q.AgentID)
	}
	if q.Type != "" && jsonSafePlainTask(q.Type) {
		typeNeedle = []byte(q.Type)
	}
	if q.Tenant != "" && jsonSafePlainTask(q.Tenant) {
		tenantNeedle = []byte(q.Tenant)
	}
	out := make([]StoredTask, 0, 64)
	visit := func(raw []byte) bool {
		// 预筛:子串不命中必不匹配,免 unmarshal
		if agentNeedle != nil && !bytes.Contains(raw, agentNeedle) {
			return false
		}
		if typeNeedle != nil && !bytes.Contains(raw, typeNeedle) {
			return false
		}
		if tenantNeedle != nil && !bytes.Contains(raw, tenantNeedle) {
			return false
		}
		var t StoredTask
		if json.Unmarshal(raw, &t) != nil {
			return false
		}
		// 精确判据(预筛只是必要条件)
		if q.AgentID != "" && t.Request.AgentID != q.AgentID {
			return false
		}
		if q.Type != "" && t.Request.Type != q.Type {
			return false
		}
		if q.Tenant != "" && t.Tenant != q.Tenant {
			return false
		}
		out = append(out, t)
		return true
	}
	err := s.db.View(func(tx *bolt.Tx) error {
		taskBucket := tx.Bucket([]byte(bucketTasks))
		full := q.Limit > 0
		if len(q.Statuses) > 0 {
			// 状态索引路径(F1)
			idxBucket := tx.Bucket([]byte(bucketTasksByStatus))
			for _, status := range q.Statuses {
				prefix := []byte(status + "\x00")
				c := idxBucket.Cursor()
				for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
					raw := taskBucket.Get(k[len(prefix):])
					if raw == nil {
						continue // 索引与数据不一致(理论上不会),跳过
					}
					if visit(raw) && full && len(out) >= q.Limit {
						return nil
					}
				}
			}
			return nil
		}
		// 全量倒序路径(与 ListTasks 同向)
		c := taskBucket.Cursor()
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			if visit(v) && full && len(out) >= q.Limit {
				break
			}
		}
		return nil
	})
	return out, err
}

// jsonSafePlainTask 判断 s 的 JSON 编码与原串逐字节相同(可打印 ASCII 且不含
// '"'/'\\')。与 relay/audit_query.go 的 jsonSafePlain 同判据(两包独立,注释互指)。
func jsonSafePlainTask(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// DeleteTask 删除任务（通常不用，审计保留；测试可清）。同时清理状态索引。
func (s *Store) DeleteTask(taskID string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		id := []byte(taskID)
		// 先读当前记录,让它从它的状态里离开(状态索引;排队中的话还有按 Agent 索引)
		if raw := tx.Bucket([]byte(bucketTasks)).Get(id); raw != nil {
			var t StoredTask
			if json.Unmarshal(raw, &t) == nil {
				if err := leaveTaskStatus(tx, taskID, t.Status, t.Request.AgentID); err != nil {
					return err
				}
			}
		}
		// 归属索引跟着记录一起走(不管记录还在不在,索引里的这一条都清掉)
		if err := tx.Bucket([]byte(bucketTaskOwner)).Delete(id); err != nil {
			return err
		}
		return tx.Bucket([]byte(bucketTasks)).Delete(id)
	})
}

// ErrStoreClosed 存储已关闭。
var ErrStoreClosed = errors.New("store closed")

// ErrTaskExists CreateTask 时 task_id 已存在——新建不许覆盖(要覆盖用 SaveTask)。
var ErrTaskExists = errors.New("task already exists")

// --- H2 Cron 规则持久化 ---

// ErrCronRuleExists CreateCronRule 时规则 ID 已存在——新建不许覆盖(要覆盖用 SaveCronRule)。
var ErrCronRuleExists = errors.New("cron rule already exists")

// CreateCronRule 新建定时规则:ID 已存在时返回 ErrCronRuleExists、什么都不改。
// SaveCronRule 是无条件覆盖——调度器此前「先查再存」且两步之间没有互斥,并发的同 ID 提交会全部过查重、互相覆盖
// (2026-12-22 实测:两个租户同时用同一个规则 ID 建规则,两个都回 201)。新建语义的入口走它。
func (s *Store) CreateCronRule(rule CronRule) error {
	data, err := json.Marshal(rule)
	if err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(bucketCrons))
		if err != nil {
			return err
		}
		if bucket.Get([]byte(rule.ID)) != nil {
			return ErrCronRuleExists
		}
		return bucket.Put([]byte(rule.ID), data)
	})
}

// SaveCronRule 保存定时任务规则(无条件覆盖;新建走 CreateCronRule)。
func (s *Store) SaveCronRule(rule CronRule) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	data, err := json.Marshal(rule)
	if err != nil {
		return err
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(bucketCrons))
		if err != nil {
			return err
		}
		return bucket.Put([]byte(rule.ID), data)
	})
}

// DeleteCronRule 删除定时任务规则。
func (s *Store) DeleteCronRule(ruleID string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketCrons))
		if bucket == nil {
			return nil
		}
		return bucket.Delete([]byte(ruleID))
	})
}

// LoadCronRules 加载所有定时任务规则。
func (s *Store) LoadCronRules() []CronRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil
	}
	var out []CronRule
	s.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketCrons))
		if bucket == nil {
			return nil
		}
		c := bucket.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var rule CronRule
			if json.Unmarshal(v, &rule) == nil {
				out = append(out, rule)
			}
		}
		return nil
	})
	return out
}

// CronRule 定时任务规则(存储 DTO,随 taskstore 拆入;relay 经 alias 引用)。
type CronRule struct {
	ID        string            `json:"id"`
	CronExpr  string            `json:"cron_expr"`
	TaskType  string            `json:"task_type"`
	AgentID   string            `json:"agent_id"`
	Payload   json.RawMessage   `json:"payload"`
	Timeout   int               `json:"timeout"`
	Enabled   bool              `json:"enabled"`
	CreatedAt int64             `json:"created_at"`
	LastRun   int64             `json:"last_run"`
	NextRun   int64             `json:"next_run"`
	Tags      map[string]string `json:"tags,omitempty"`
	Tenant    string            `json:"tenant,omitempty"` // 2026 租户加固:创建者凭据绑定的租户;派生任务继承
}

// bucketCrons 存 cron 规则的 bbolt bucket。
const bucketCrons = "crons"

// --- 多租户组织持久化(P0-1) ---

// StoredOrg 持久化的组织记录(存储 DTO;relay 的 Organization 经字段映射引用)。
type StoredOrg struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Quota   int    `json:"quota"`
	Enabled bool   `json:"enabled"`
}

// SaveOrg 保存组织(含配额与启停状态)。
func (s *Store) SaveOrg(org StoredOrg) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	data, err := json.Marshal(org)
	if err != nil {
		return err
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(bucketTenants))
		if err != nil {
			return err
		}
		return bucket.Put([]byte(org.ID), data)
	})
}

// DeleteOrg 删除组织。
func (s *Store) DeleteOrg(orgID string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.db.Batch(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketTenants))
		if bucket == nil {
			return nil
		}
		return bucket.Delete([]byte(orgID))
	})
}

// LoadOrgs 加载所有组织。
func (s *Store) LoadOrgs() []StoredOrg {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil
	}
	var out []StoredOrg
	s.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketTenants))
		if bucket == nil {
			return nil
		}
		c := bucket.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var org StoredOrg
			if json.Unmarshal(v, &org) == nil {
				out = append(out, org)
			}
		}
		return nil
	})
	return out
}

// bucketTenants 存多租户组织的 bbolt bucket。
const bucketTenants = "tenants"

// --- Agent 租户绑定(2026 租户加固) ---

// bucketAgentTenants 存 agentID → tenant 绑定的 bbolt bucket(懒建,旧库零迁移)。
const bucketAgentTenants = "agent_tenants"

// AgentTenant 返回 Agent 的服务端绑定租户;未绑定返回 ok=false。
func (s *Store) AgentTenant(agentID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil || agentID == "" {
		return "", false
	}
	var tenant string
	found := false
	s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketAgentTenants))
		if b == nil {
			return nil
		}
		if v := b.Get([]byte(agentID)); v != nil {
			tenant, found = string(v), true
		}
		return nil
	})
	return tenant, found
}

// BindAgentTenant insert-if-absent:同一事务内"查无才写",返回最终生效的租户。
// 并发的两个不同租户首次注册同一 agentID 时,后到者拿到先到者的绑定并被拒。
func (s *Store) BindAgentTenant(agentID, tenant string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return "", ErrStoreClosed
	}
	if agentID == "" {
		return "", errors.New("agent_id 不能为空")
	}
	bound := ""
	err := s.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(bucketAgentTenants))
		if err != nil {
			return err
		}
		if cur := b.Get([]byte(agentID)); cur != nil {
			bound = string(cur)
			return nil
		}
		if err := b.Put([]byte(agentID), []byte(tenant)); err != nil {
			return err
		}
		bound = tenant
		return nil
	})
	return bound, err
}

// UnbindAgentTenant 删除绑定;返回是否存在过。
func (s *Store) UnbindAgentTenant(agentID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return false, ErrStoreClosed
	}
	if agentID == "" {
		return false, errors.New("agent_id 不能为空")
	}
	existed := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketAgentTenants))
		if b == nil {
			return nil
		}
		existed = b.Get([]byte(agentID)) != nil
		return b.Delete([]byte(agentID))
	})
	return existed, err
}

// ListAgentTenants 返回全部绑定(agentID → 租户)。
func (s *Store) ListAgentTenants() (map[string]string, error) {
	out := map[string]string{}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return out, nil
	}
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketAgentTenants))
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			out[string(k)] = string(v)
			return nil
		})
	})
	return out, err
}
