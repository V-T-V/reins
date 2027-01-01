package taskstore

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 两个实现(bbolt / 内存)对同一串操作必须给出同一口径的结果:状态、投递次数、更新时间有没有刷新、
// 「这次调用改没改」的返回值、有没有报错(2026-12-30 Relay 架构优化 PR 2)。
// 这里只认 TaskStore 接口——两个实现各跑一遍,哪一边单独修坏了这里先红。

// eachStore 两个实现各跑一遍:bbolt 落在临时目录,内存版直接建。
func eachStore(t *testing.T, f func(t *testing.T, s TaskStore, name string)) {
	t.Helper()
	t.Run("bbolt", func(t *testing.T) {
		s, err := OpenStore(filepath.Join(t.TempDir(), "store.db"))
		if err != nil {
			t.Fatalf("打开 bbolt: %v", err)
		}
		defer s.Close()
		f(t, s, "bbolt")
	})
	t.Run("memory", func(t *testing.T) { f(t, NewMemoryStore(), "memory") })
}

// putTask 存一条任务(更新时间与创建时间都拨到一小时前,好看出「刷新了」)。
func putTask(t *testing.T, s TaskStore, id, status string, attempt int) StoredTask {
	t.Helper()
	old := time.Now().Add(-time.Hour).UnixMilli()
	task := StoredTask{Request: proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30},
		Status: status, Attempt: attempt, CreatedAt: old, UpdatedAt: old, Tenant: "acme", Submitted: "op"}
	if err := s.SaveTask(task); err != nil {
		t.Fatalf("保存 %s: %v", id, err)
	}
	return task
}

func stateOf(t *testing.T, s TaskStore, id string) (string, int, int64) {
	t.Helper()
	got, err := s.GetTask(id)
	if err != nil || got == nil {
		t.Fatalf("读 %s: %v", id, err)
	}
	return got.Status, got.Attempt, got.UpdatedAt
}

// TestBothStoresRefreshUpdatedAtTheSameWay 回退到 pending(回收 / 回退)之后 UpdatedAt 要刷新成现在——
// 否则回收过的任务下一轮立刻又超时;不带更新时间的保存要填现在。bbolt 版一直是这样。
//
// 修前内存版三处都不一样:UpdateTaskStatus 把它清成 0(注释写「caller sets」,没有 caller 设)、
// ReapToPending 不动、SaveTask 不填。
func TestBothStoresRefreshUpdatedAtTheSameWay(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		// 1) 回收
		putTask(t, s, "u1", StatusDispatched, 1)
		time.Sleep(5 * time.Millisecond)
		mark := time.Now().UnixMilli()
		if moved, err := s.ReapIfStale("u1", StatusDispatched, mark); err != nil || !moved {
			t.Fatalf("%s: 回收 u1: moved=%v err=%v", name, moved, err)
		}
		if st, _, upd := stateOf(t, s, "u1"); st != StatusPending || upd < mark {
			t.Errorf("%s: 回收之后应是 pending 且更新时间刷新到现在:状态 %s,更新时间差 %d 毫秒", name, st, mark-upd)
		}

		// 2) 回退到 pending(UpdateTaskStatus)
		if err := s.CASDispatchToPending("u1"); err != nil {
			t.Fatalf("%s: 占坑 u1: %v", name, err)
		}
		time.Sleep(5 * time.Millisecond)
		mark = time.Now().UnixMilli()
		if err := s.UpdateTaskStatus("u1", StatusPending); err != nil {
			t.Fatalf("%s: 回退 u1: %v", name, err)
		}
		if st, _, upd := stateOf(t, s, "u1"); st != StatusPending || upd < mark {
			t.Errorf("%s: 回退之后应是 pending 且更新时间刷新到现在:状态 %s,更新时间差 %d 毫秒", name, st, mark-upd)
		}

		// 3) 不带更新时间的保存:填现在
		time.Sleep(5 * time.Millisecond)
		mark = time.Now().UnixMilli()
		if err := s.SaveTask(StoredTask{Request: proto.TaskRequest{TaskID: "u2", Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30}, Status: StatusPending}); err != nil {
			t.Fatalf("%s: 保存 u2: %v", name, err)
		}
		if st, _, upd := stateOf(t, s, "u2"); st != StatusPending || upd < mark {
			t.Errorf("%s: 不带更新时间的保存应填现在:状态 %s,更新时间 %d(应 ≥ %d)", name, st, upd, mark)
		}

		// 4) 带了更新时间的保存:原样保留(拨回一小时前的任务要能用来测回收)
		u3 := putTask(t, s, "u3", StatusAcknowledged, 1)
		if _, _, upd := stateOf(t, s, "u3"); upd != u3.UpdatedAt {
			t.Errorf("%s: 带了更新时间的保存不该被改掉:更新时间 %d(存进去的是 %d)", name, upd, u3.UpdatedAt)
		}
	})
}
