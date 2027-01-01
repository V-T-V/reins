package taskstore

import (
	"path/filepath"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// nackScenario 走一遍「投递 → 拒收」的记账,在给定的存储实现上。两个实现(bbolt / 内存)都要过同一段。
func nackScenario(t *testing.T, s TaskStore) {
	t.Helper()
	task := proto.TaskRequest{TaskID: "n1", Type: proto.TaskPowerShell, AgentID: "a", Timeout: 30}
	if err := s.SaveTask(StoredTask{Request: task, Status: StatusPending}); err != nil {
		t.Fatalf("保存: %v", err)
	}

	// 投了一次(记一次次数),Agent 拒收:退回 pending,这次记的次数退回去
	if err := s.CASDispatchToPending("n1"); err != nil {
		t.Fatalf("投递: %v", err)
	}
	moved, err := s.NackToPending("n1")
	if err != nil || !moved {
		t.Fatalf("拒收应把任务退回 pending(moved=%v err=%v)", moved, err)
	}
	got, _ := s.GetTask("n1")
	if got.Status != StatusPending || got.Attempt != 0 {
		t.Fatalf("拒收之后应 pending / Attempt 0,实际 %s / %d", got.Status, got.Attempt)
	}

	// 重复的拒收帧:不改、不再多退
	moved, err = s.NackToPending("n1")
	if err != nil || moved {
		t.Fatalf("已是 pending 的任务再收到拒收应什么都不改(moved=%v err=%v)", moved, err)
	}
	got, _ = s.GetTask("n1")
	if got.Attempt != 0 {
		t.Fatalf("重复的拒收把 Attempt 改成了 %d", got.Attempt)
	}

	// 投递 → Agent 受理(acknowledged)→ 拒收:同样退回
	if err := s.CASDispatchToPending("n1"); err != nil {
		t.Fatalf("第二次投递: %v", err)
	}
	if err := s.UpdateTaskStatus("n1", StatusAcknowledged); err != nil {
		t.Fatalf("受理: %v", err)
	}
	moved, err = s.NackToPending("n1")
	if err != nil || !moved {
		t.Fatalf("已受理的任务被拒也应退回 pending(moved=%v err=%v)", moved, err)
	}

	// 真正投失败的次数留着:投递 → reaper 回退 → 投递 → 拒收,只退最后一次
	for i := 0; i < 2; i++ {
		if err := s.CASDispatchToPending("n1"); err != nil {
			t.Fatalf("投递: %v", err)
		}
		if i == 0 {
			if moved, err := s.ReapIfStale("n1", StatusDispatched, farFuture); err != nil || !moved {
				t.Fatalf("reaper 回退: moved=%v err=%v", moved, err)
			}
		}
	}
	if moved, err = s.NackToPending("n1"); err != nil || !moved {
		t.Fatalf("拒收(moved=%v err=%v)", moved, err)
	}
	got, _ = s.GetTask("n1")
	if got.Attempt != 1 {
		t.Fatalf("两次投递一次被拒:Attempt 应为 1,实际 %d", got.Attempt)
	}
	// 再来一帧重复的拒收:那次真实投递失败的次数不能被退掉
	if moved, err = s.NackToPending("n1"); err != nil || moved {
		t.Fatalf("重复的拒收(moved=%v err=%v)", moved, err)
	}
	got, _ = s.GetTask("n1")
	if got.Attempt != 1 {
		t.Fatalf("重复的拒收把 Attempt 改成了 %d", got.Attempt)
	}

	// 终态不回退
	if err := s.CASDispatchToPending("n1"); err != nil {
		t.Fatalf("投递: %v", err)
	}
	if err := s.UpdateTaskStatus("n1", StatusCompleted); err != nil {
		t.Fatalf("完成: %v", err)
	}
	if moved, err = s.NackToPending("n1"); err == nil || moved {
		t.Fatalf("终态任务不该被拒收回退(moved=%v err=%v)", moved, err)
	}
	got, _ = s.GetTask("n1")
	if got.Status != StatusCompleted {
		t.Fatalf("终态被改成了 %s", got.Status)
	}

	// 不存在的任务
	if _, err = s.NackToPending("nope"); err == nil {
		t.Fatal("不存在的任务应报错")
	}
}

// TestNackToPendingBolt bbolt 实现。
func TestNackToPendingBolt(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "nack.db"))
	if err != nil {
		t.Fatalf("打开: %v", err)
	}
	defer s.Close()
	nackScenario(t, s)
}

// TestNackToPendingMemory 内存实现。
func TestNackToPendingMemory(t *testing.T) {
	nackScenario(t, NewMemoryStore())
}

// TestNackToPendingKeepsTheStatusIndexConsistent 拒收之后按状态查得到 / 查不到(索引跟着走)。
func TestNackToPendingKeepsTheStatusIndexConsistent(t *testing.T) {
	stores := map[string]func() TaskStore{
		"bolt": func() TaskStore {
			s, err := OpenStore(filepath.Join(t.TempDir(), "nack-idx.db"))
			if err != nil {
				t.Fatalf("打开: %v", err)
			}
			t.Cleanup(func() { s.Close() })
			return s
		},
		"memory": func() TaskStore { return NewMemoryStore() },
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			s := open()
			task := proto.TaskRequest{TaskID: "idx1", Type: proto.TaskPowerShell, AgentID: "a", Timeout: 30}
			if err := s.SaveTask(StoredTask{Request: task, Status: StatusPending}); err != nil {
				t.Fatal(err)
			}
			if err := s.CASDispatchToPending("idx1"); err != nil {
				t.Fatal(err)
			}
			if moved, err := s.NackToPending("idx1"); err != nil || !moved {
				t.Fatalf("拒收(moved=%v err=%v)", moved, err)
			}
			if list, _ := s.ListTasksByStatus(StatusPending); len(list) != 1 || list[0].Request.TaskID != "idx1" {
				t.Fatalf("拒收之后按 pending 应查到这一条,实际 %d 条", len(list))
			}
			if list, _ := s.ListTasksByStatus(StatusDispatched); len(list) != 0 {
				t.Fatalf("拒收之后按 dispatched 不该再查到,实际 %d 条", len(list))
			}
			if err := s.CASDispatchToPending("idx1"); err != nil {
				t.Fatalf("拒收之后应能再次投递: %v", err)
			}
		})
	}
}
