package taskstore

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// countID 任务列表里某个 task_id 出现几次(状态索引里多出来一份也会在这里现形)。
func countID(ts []StoredTask, taskID string) int {
	n := 0
	for _, t := range ts {
		if t.Request.TaskID == taskID {
			n++
		}
	}
	return n
}

// createScenario 走一遍「新建 → 同 ID 再建被拒 → 原记录不动 → 删掉之后可以重建」,在给定的存储实现上。
// 两个实现(bbolt / 内存)都要过同一段。
func createScenario(t *testing.T, s TaskStore) {
	t.Helper()
	first := proto.TaskRequest{TaskID: "c1", Type: proto.TaskPowerShell, AgentID: "a", Payload: json.RawMessage(`{"command":"first"}`), Timeout: 30}
	if err := s.CreateTask(StoredTask{Request: first, Status: StatusPending}); err != nil {
		t.Fatalf("新建: %v", err)
	}
	pending, _ := s.ListTasksByStatus(StatusPending)
	if n := countID(pending, "c1"); n != 1 {
		t.Fatalf("新建之后 pending 列表里应有 1 条 c1,实际 %d 条", n)
	}

	// 同 ID 再建:拒绝,原记录原样不动(SaveTask 是无条件覆盖)
	second := first
	second.AgentID = "b"
	second.Payload = json.RawMessage(`{"command":"second"}`)
	if err := s.CreateTask(StoredTask{Request: second, Status: StatusPending}); !errors.Is(err, ErrTaskExists) {
		t.Fatalf("同 ID 再建应返回 ErrTaskExists,实际 %v", err)
	}
	got, err := s.GetTask("c1")
	if err != nil || got == nil || got.Request.AgentID != "a" || !strings.Contains(string(got.Request.Payload), "first") {
		t.Fatalf("被拒的那次不该改动原记录,实际 %+v(err %v)", got, err)
	}
	pending, _ = s.ListTasksByStatus(StatusPending)
	if n := countID(pending, "c1"); n != 1 {
		t.Fatalf("被拒的创建之后 pending 列表里应还是 1 条 c1,实际 %d 条", n)
	}

	// 状态变了(投递过)之后同样不许覆盖
	if err := s.CASDispatchToPending("c1"); err != nil {
		t.Fatalf("投递: %v", err)
	}
	third := first
	third.AgentID = "c"
	if err := s.CreateTask(StoredTask{Request: third, Status: StatusPending}); !errors.Is(err, ErrTaskExists) {
		t.Fatalf("已投递的任务同 ID 再建也应返回 ErrTaskExists,实际 %v", err)
	}
	got, _ = s.GetTask("c1")
	if got == nil || got.Status != StatusDispatched || got.Attempt != 1 {
		t.Fatalf("被拒的创建不该改动原记录,实际 状态 %s / Attempt %d", got.Status, got.Attempt)
	}

	// 删掉之后可以重建
	if err := s.DeleteTask("c1"); err != nil {
		t.Fatalf("删除: %v", err)
	}
	if err := s.CreateTask(StoredTask{Request: third, Status: StatusPending}); err != nil {
		t.Fatalf("删掉之后重建: %v", err)
	}
	got, _ = s.GetTask("c1")
	if got == nil || got.Request.AgentID != "c" {
		t.Fatalf("重建之后应是新的一份,实际 %+v", got)
	}
}

func TestCreateTaskBolt(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "create.db"))
	if err != nil {
		t.Fatalf("打开: %v", err)
	}
	createScenario(t, s)
	if err := s.Close(); err != nil {
		t.Fatalf("关闭: %v", err)
	}
	// 关闭之后:如实报错,不悄悄成功
	if err := s.CreateTask(StoredTask{Request: proto.TaskRequest{TaskID: "closed"}, Status: StatusPending}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("存储关闭之后 CreateTask 应返回 ErrStoreClosed,实际 %v", err)
	}
}

func TestCreateTaskMemory(t *testing.T) {
	createScenario(t, NewMemoryStore())
}
