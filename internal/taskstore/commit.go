package taskstore

// 任务终态的原子操作(2026-12-30 Relay 架构优化 PR 3;2026-12-31 PR 4 加 FailPending):结果提交、取消、认领各是一个事务,
// 并且把「转换之前任务是什么状态」交给调用方——在途计数该不该动,只看这个,调用方不必再读一遍、也不会读到过时的。
// 修前 Relay 分两步调 SaveResult + UpdateTaskStatus:第二个结果覆盖第一个,两步之间出错时对外效果照发。

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/V-T-V/reins/proto"
)

// ResultCommit RecordResult 的结果。
type ResultCommit struct {
	Prev        string // 提交之前任务的状态
	Changed     bool   // 这次调用有没有把任务转成终态
	ResultSaved bool   // 这次调用有没有把结果落下去(已在终态的任务只在它还没有结果时才落)
}

// 操作的内部信号:任务已经是那个样子了 / 入参不对——前两个对外是「false + nil」。
var (
	errAlreadyTerminal     = errors.New("任务已是终态")
	errAlreadyAcknowledged = errors.New("任务已是 acknowledged")
	errResultNotTerminal   = errors.New("结果提交的目标状态不是终态")
)

// RecordResult Agent 回结果的原子提交:一个写事务里「落结果 + 改状态」。
//
//   - 任务不在终态:落结果、转 status(completed / failed)——Changed、ResultSaved 都是 true;
//   - 任务已在终态:结果**只在它还没有结果时**落(取消之后 Agent 才回来的输出留得住),已有的不覆盖;
//     状态不动——Changed=false;
//   - 任务不存在、status 不是终态:报错,什么都不改。
//
// 结果只看 Batch 返回的 error 与 out;out 在闭包里每次运行都从零重算(与 CancelIfPending 同:
// 同一批里别的调用报错时闭包会被重跑,上一次运行的中间结果不能带过来)。
func (s *Store) RecordResult(taskID string, r proto.TaskResult, status string) (ResultCommit, error) {
	if status != StatusCompleted && status != StatusFailed {
		return ResultCommit{}, fmt.Errorf("%w: %s", errResultNotTerminal, status)
	}
	data, err := json.Marshal(r)
	if err != nil {
		return ResultCommit{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ResultCommit{}, ErrStoreClosed
	}
	var out ResultCommit
	err = s.db.Batch(func(tx *bolt.Tx) error {
		out = ResultCommit{}
		bucket := tx.Bucket([]byte(bucketTasks))
		raw := bucket.Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		out.Prev = current.Status
		results := tx.Bucket([]byte(bucketResults))
		if isTerminal(current.Status) {
			if results.Get([]byte(taskID)) != nil {
				return nil // 已经有结果了:不覆盖
			}
			if err := results.Put([]byte(taskID), data); err != nil {
				return err
			}
			out.ResultSaved = true
			return nil
		}
		if err := results.Put([]byte(taskID), data); err != nil {
			return err
		}
		oldStatus := current.Status
		current.Status = status
		saved, err := json.Marshal(current)
		if err != nil {
			return err
		}
		idxBucket := tx.Bucket([]byte(bucketTasksByStatus))
		idxBucket.Delete(statusKey(oldStatus, taskID))
		if err := idxBucket.Put(statusKey(status, taskID), []byte{}); err != nil {
			return err
		}
		if err := bucket.Put([]byte(taskID), saved); err != nil {
			return err
		}
		out.Changed, out.ResultSaved = true, true
		return nil
	})
	return out, err
}

// FailPending Relay 自己判失败的原子提交(投递前的兜底:任务体过大 / 超过投递次数):一个写事务里「落结果 + 转 failed」,
// 但**只认还在排队中的**。判失败依据的是投递之前读到的那一眼,判的时候任务可能刚被别的路径投出去——Agent 手上在跑;
// 这时什么都不动(Changed=false)、结果也不落(没有结局的任务不该有结果)。已终态的同理。任务不存在返回 error。
//
// 与 RecordResult 的分工:那个是 Agent 回结果,在路上的任务正该被它结束;这个是 Relay 自己判,只能判还没投出去的。
// 结果只看 Batch 返回的 error 与 out(闭包重跑时 out 从零重算,同 RecordResult)。
func (s *Store) FailPending(taskID string, r proto.TaskResult) (ResultCommit, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return ResultCommit{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ResultCommit{}, ErrStoreClosed
	}
	var out ResultCommit
	err = s.db.Batch(func(tx *bolt.Tx) error {
		out = ResultCommit{}
		bucket := tx.Bucket([]byte(bucketTasks))
		raw := bucket.Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		out.Prev = current.Status
		if current.Status != StatusPending {
			return errTaskNotPending
		}
		if err := tx.Bucket([]byte(bucketResults)).Put([]byte(taskID), data); err != nil {
			return err
		}
		current.Status = StatusFailed
		saved, err := json.Marshal(current)
		if err != nil {
			return err
		}
		idxBucket := tx.Bucket([]byte(bucketTasksByStatus))
		idxBucket.Delete(statusKey(StatusPending, taskID))
		if err := idxBucket.Put(statusKey(StatusFailed, taskID), []byte{}); err != nil {
			return err
		}
		if err := bucket.Put([]byte(taskID), saved); err != nil {
			return err
		}
		out.Changed, out.ResultSaved = true, true
		return nil
	})
	if errors.Is(err, errTaskNotPending) {
		return out, nil // 不在排队中:对外是「没改 + 没报错」
	}
	return out, err
}

// CancelTask 原子取消:不在终态的(pending / dispatched / acknowledged)→ cancelled,返回转换前的状态与 true;
// 已在终态的不动、返回它的状态与 false;不存在返回 error。更新时间与另两条取消路径同口径(只在原来为 0 时填)。
func (s *Store) CancelTask(taskID string) (string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return "", false, ErrStoreClosed
	}
	var prev string
	err := s.db.Batch(func(tx *bolt.Tx) error {
		prev = ""
		bucket := tx.Bucket([]byte(bucketTasks))
		raw := bucket.Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		prev = current.Status
		if isTerminal(current.Status) {
			return errAlreadyTerminal
		}
		current.Status = StatusCancelled
		if current.UpdatedAt == 0 {
			current.UpdatedAt = time.Now().UnixMilli()
		}
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		idxBucket := tx.Bucket([]byte(bucketTasksByStatus))
		idxBucket.Delete(statusKey(prev, taskID))
		if err := idxBucket.Put(statusKey(StatusCancelled, taskID), []byte{}); err != nil {
			return err
		}
		return bucket.Put([]byte(taskID), data)
	})
	if err == nil {
		return prev, true, nil
	}
	if errors.Is(err, errAlreadyTerminal) {
		return prev, false, nil
	}
	return prev, false, err
}

// MarkAcknowledged 原子认领:→ acknowledged,返回转换前的状态与 true。已经是 acknowledged 的不动、false;
// 已在终态的报错(防取消之后被 ACK 改回)。
//
// 转换前的状态可能是 pending:帧其实到了、Relay 这头却报了写失败(投递被回退成 pending、在途减了回去),
// Agent 的 ACK 随后才到——任务确实在跑,调用方按这个「pending」把在途补回来。
func (s *Store) MarkAcknowledged(taskID string) (string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return "", false, ErrStoreClosed
	}
	var prev string
	err := s.db.Batch(func(tx *bolt.Tx) error {
		prev = ""
		bucket := tx.Bucket([]byte(bucketTasks))
		raw := bucket.Get([]byte(taskID))
		if raw == nil {
			return fmt.Errorf("任务 %s 不存在", taskID)
		}
		var current StoredTask
		if err := json.Unmarshal(raw, &current); err != nil {
			return fmt.Errorf("任务 %s 解析失败: %w", taskID, err)
		}
		prev = current.Status
		if current.Status == StatusAcknowledged {
			return errAlreadyAcknowledged
		}
		if isTerminal(current.Status) {
			return fmt.Errorf("任务 %s 已是终态 %s,拒绝改回 acknowledged", taskID, current.Status)
		}
		current.Status = StatusAcknowledged
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		idxBucket := tx.Bucket([]byte(bucketTasksByStatus))
		idxBucket.Delete(statusKey(prev, taskID))
		if err := idxBucket.Put(statusKey(StatusAcknowledged, taskID), []byte{}); err != nil {
			return err
		}
		return bucket.Put([]byte(taskID), data)
	})
	if err == nil {
		return prev, true, nil
	}
	if errors.Is(err, errAlreadyAcknowledged) {
		return prev, false, nil
	}
	return prev, false, err
}
