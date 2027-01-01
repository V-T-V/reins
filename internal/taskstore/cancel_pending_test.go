package taskstore

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// CancelIfPending(第五轮第四十批):排队中(还没投递出去)的任务由 Relay 直接作废。
// 起因是真机上量到的:Agent 离线时下发的任务取消不了——取消一律先找 Agent 的连接,离线回 404,
// 任务一直 pending,Agent 一上线照样执行。作废必须与投递互斥:投递前的 CAS 只认 pending。

// cancelPendingScenario 在给定的存储实现上走一遍。两个实现(bbolt / 内存)都要过同一段。
func cancelPendingScenario(t *testing.T, s TaskStore) {
	t.Helper()
	newTask := func(id, status string) StoredTask {
		return StoredTask{
			Request: proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a", Timeout: 30},
			Status:  status, CreatedAt: 1000, UpdatedAt: 1000, Submitted: "cron:job-1", Tenant: "acme",
		}
	}

	// 排队中的任务:作废成功
	if err := s.CreateTask(newTask("q1", StatusPending)); err != nil {
		t.Fatalf("新建: %v", err)
	}
	if done, err := s.CancelIfPending("q1"); err != nil || !done {
		t.Fatalf("排队中的任务应能作废(done=%v err=%v)", done, err)
	}
	got, _ := s.GetTask("q1")
	if got == nil || got.Status != StatusCancelled {
		t.Fatalf("作废之后应是 cancelled,实际 %+v", got)
	}
	if got.Tenant != "acme" || got.Submitted != "cron:job-1" || got.CreatedAt != 1000 || got.Request.AgentID != "a" {
		t.Fatalf("作废只改状态,别的字段应原样,实际 %+v", got)
	}
	// 索引跟着走:按状态查得到 / 查不到
	if pend, _ := s.ListTasksByStatus(StatusPending); len(pend) != 0 {
		t.Fatalf("pending 索引里不该再有它,实际 %d 条", len(pend))
	}
	if canc, _ := s.ListTasksByStatus(StatusCancelled); len(canc) != 1 || canc[0].Request.TaskID != "q1" {
		t.Fatalf("cancelled 索引里应有它,实际 %d 条", len(canc))
	}
	// 作废之后再作废:什么都不改
	if done, err := s.CancelIfPending("q1"); err != nil || done {
		t.Fatalf("已是 cancelled 的任务再作废应报 false(done=%v err=%v)", done, err)
	}
	// 作废之后投不出去,也不会被 reaper / 拒收拉回 pending
	if err := s.CASDispatchToPending("q1"); err == nil {
		t.Fatal("作废的任务不该还能投递(CASDispatchToPending 应报错)")
	}
	if _, err := s.ReapIfStale("q1", StatusCancelled, farFuture); err == nil {
		t.Fatal("作废的任务不该被 reaper 回退")
	}
	if _, err := s.NackToPending("q1"); err == nil {
		t.Fatal("作废的任务不该被拒收回退")
	}
	got, _ = s.GetTask("q1")
	if got.Status != StatusCancelled || got.Attempt != 0 {
		t.Fatalf("作废的任务应是 cancelled / Attempt 0,实际 %s / %d", got.Status, got.Attempt)
	}

	// 已投递 / 已受理 / 已完成:都不是「排队中」,不动
	for _, c := range []struct{ id, status string }{
		{"d1", StatusDispatched}, {"a1", StatusAcknowledged}, {"c1", StatusCompleted}, {"f1", StatusFailed},
	} {
		if err := s.CreateTask(newTask(c.id, c.status)); err != nil {
			t.Fatalf("新建 %s: %v", c.id, err)
		}
		done, err := s.CancelIfPending(c.id)
		if err != nil || done {
			t.Fatalf("%s(%s)不是排队中,不应作废(done=%v err=%v)", c.id, c.status, done, err)
		}
		got, _ := s.GetTask(c.id)
		if got.Status != c.status {
			t.Fatalf("%s 应还是 %s,实际 %s", c.id, c.status, got.Status)
		}
	}

	// 不存在的任务:报错(与 UpdateTaskStatus / ReapIfStale 同)
	if done, err := s.CancelIfPending("nope"); err == nil || done {
		t.Fatalf("不存在的任务应报错(done=%v err=%v)", done, err)
	}
}

// TestCancelIfPendingBolt bbolt 实现。
func TestCancelIfPendingBolt(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "cancel-pending.db"))
	if err != nil {
		t.Fatalf("打开: %v", err)
	}
	defer s.Close()
	cancelPendingScenario(t, s)
}

// TestCancelIfPendingMemory 内存实现。
func TestCancelIfPendingMemory(t *testing.T) {
	cancelPendingScenario(t, NewMemoryStore())
}

// TestCancelIfPendingRacesWithDispatch 同一条排队中的任务,一边作废一边投递(各 16 个协程):
// 只有一边赢。作废赢了:状态 cancelled、Attempt 0(从没投出去);投递赢了:状态 dispatched、Attempt 1。
// 两边都成功 = 任务既算作废、又投了出去。
func TestCancelIfPendingRacesWithDispatch(t *testing.T) {
	stores := map[string]func() TaskStore{
		"bolt": func() TaskStore {
			s, err := OpenStore(filepath.Join(t.TempDir(), "cancel-race.db"))
			if err != nil {
				t.Fatalf("打开: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		},
		"memory": func() TaskStore { return NewMemoryStore() },
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			for round := 0; round < 50; round++ {
				s := open()
				id := "race"
				if err := s.CreateTask(StoredTask{Request: proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a", Timeout: 30}, Status: StatusPending}); err != nil {
					t.Fatalf("新建: %v", err)
				}
				const n = 16
				var wg sync.WaitGroup
				var cancels, dispatches int
				var mu sync.Mutex
				for i := 0; i < 2*n; i++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						ok := false
						if i%2 == 0 {
							done, err := s.CancelIfPending(id)
							ok = err == nil && done
						} else {
							ok = s.CASDispatchToPending(id) == nil
						}
						if ok {
							mu.Lock()
							if i%2 == 0 {
								cancels++
							} else {
								dispatches++
							}
							mu.Unlock()
						}
					}(i)
				}
				wg.Wait()
				if cancels > 0 && dispatches > 0 {
					t.Fatalf("第 %d 轮:作废成功 %d 次、投递成功 %d 次——两边都赢了", round, cancels, dispatches)
				}
				got, _ := s.GetTask(id)
				switch got.Status {
				case StatusCancelled:
					if cancels != 1 || dispatches != 0 || got.Attempt != 0 {
						t.Fatalf("第 %d 轮:作废赢了应是「作废 1 次、投递 0 次、Attempt 0」,实际 %d / %d / %d", round, cancels, dispatches, got.Attempt)
					}
				case StatusDispatched:
					if cancels != 0 || dispatches != 1 || got.Attempt != 1 {
						t.Fatalf("第 %d 轮:投递赢了应是「作废 0 次、投递 1 次、Attempt 1」,实际 %d / %d / %d", round, cancels, dispatches, got.Attempt)
					}
				default:
					t.Fatalf("第 %d 轮:状态应是 cancelled 或 dispatched,实际 %s", round, got.Status)
				}
			}
		})
	}
}
