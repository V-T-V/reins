package taskstore

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 查哪几条任务到终态了(2027-01-01 下一轮 P1 第五项):DAG 等终态每 100 毫秒问一遍,不整条读任务记录。

// TestBothStoresReportOnlyTerminalTasks 三种终态都报得出、报得对;在跑的、认领了没完的、排队中的、没有记录的任务号都不报;
// 同一个任务号问两遍只算一条;不问的就算到了终态也不报。
func TestBothStoresReportOnlyTerminalTasks(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		now := int64(1000)
		create := func(id, status string) {
			t.Helper()
			task := proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30}
			if err := s.CreateTask(StoredTask{Request: task, Status: status, UpdatedAt: now}); err != nil {
				t.Fatalf("%s · 新建 %s(%s): %v", name, id, status, err)
			}
		}
		for _, tc := range []struct{ id, status string }{
			{"t-done", StatusCompleted}, {"t-failed", StatusFailed}, {"t-cancelled", StatusCancelled},
			{"t-pending", StatusPending}, {"t-dispatched", StatusDispatched}, {"t-acked", StatusAcknowledged},
		} {
			create(tc.id, tc.status)
		}

		ask := []string{"t-done", "t-failed", "t-cancelled", "t-pending", "t-dispatched", "t-acked", "t-never-created", "t-done"}
		got, err := s.TerminalTaskStatuses(ask)
		if err != nil {
			t.Fatalf("%s · 查终态: %v", name, err)
		}
		want := map[string]string{"t-done": StatusCompleted, "t-failed": StatusFailed, "t-cancelled": StatusCancelled}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s · 到终态的应是 %v,实际 %v", name, want, got)
		}

		// 不在问的那一串里的,就算到了终态也不报
		got, err = s.TerminalTaskStatuses([]string{"t-pending", "t-dispatched"})
		if err != nil {
			t.Fatalf("%s · 再查终态: %v", name, err)
		}
		if len(got) != 0 {
			t.Fatalf("%s · 问的两条都还在跑,应一条都不报,实际 %v", name, got)
		}
		if got, err = s.TerminalTaskStatuses(nil); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("%s · 不问任何任务应回空的(不是 nil)、不报错,实际 %v err=%v", name, got, err)
		}
	})
}

// TestTerminalStatusesAreTheOnesTerminalTaskStatusesLooksFor 查终态探的那几个状态与 isTerminal 认的终态是同一份:
// 多一种终态只改 terminalStatuses 一处,两边不会走散。
func TestTerminalStatusesAreTheOnesTerminalTaskStatusesLooksFor(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "terminal.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, status := range []string{StatusPending, StatusDispatched, StatusAcknowledged, StatusCompleted, StatusFailed, StatusCancelled, "something-new"} {
		id := "probe-" + status
		task := proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30}
		if err := s.CreateTask(StoredTask{Request: task, Status: status, UpdatedAt: 1}); err != nil {
			t.Fatalf("新建 %s: %v", id, err)
		}
		got, err := s.TerminalTaskStatuses([]string{id})
		if err != nil {
			t.Fatalf("查 %s: %v", id, err)
		}
		_, reported := got[id]
		if reported != isTerminal(status) {
			t.Fatalf("状态 %s:isTerminal=%t,查终态报没报=%t——两边对不上", status, isTerminal(status), reported)
		}
		if reported && got[id] != status {
			t.Fatalf("状态 %s:报出来的是 %q", status, got[id])
		}
	}
}

// TestStoreReportsTerminalTasksAfterRealTransitions 走真实的状态转换(投出去 → 认领 → 完成 / 判失败 / 取消 / 拒收回排队),
// 查终态的结果跟着变——它查的是状态索引,索引在各条转换路径上都得跟上。
func TestStoreReportsTerminalTasksAfterRealTransitions(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "terminal.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	for _, id := range []string{"r-done", "r-failed", "r-cancelled", "r-nacked", "r-running"} {
		task := proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30}
		must("新建 "+id, s.CreateTask(StoredTask{Request: task, Status: StatusPending, UpdatedAt: 1}))
	}
	ids := []string{"r-done", "r-failed", "r-cancelled", "r-nacked", "r-running"}
	see := func(step string, want map[string]string) {
		t.Helper()
		got, err := s.TerminalTaskStatuses(ids)
		must("查终态("+step+")", err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s之后到终态的应是 %v,实际 %v", step, want, got)
		}
	}
	see("新建", map[string]string{})
	for _, id := range ids {
		must("投出去 "+id, s.CASDispatchToPending(id))
	}
	see("投出去", map[string]string{})
	for _, id := range ids {
		if _, ok, err := s.MarkAcknowledged(id); err != nil || !ok {
			t.Fatalf("认领 %s: ok=%v err=%v", id, ok, err)
		}
	}
	see("认领", map[string]string{})
	if ok, err := s.NackToPending("r-nacked"); err != nil || !ok {
		t.Fatalf("拒收 r-nacked: ok=%v err=%v", ok, err)
	}
	must("投回去 r-nacked", s.CASDispatchToPending("r-nacked"))
	if _, err := s.RecordResult("r-done", proto.TaskResult{TaskID: "r-done", Success: true}, StatusCompleted); err != nil {
		t.Fatalf("完成 r-done: %v", err)
	}
	see("一条完成", map[string]string{"r-done": StatusCompleted})
	if _, err := s.RecordResult("r-failed", proto.TaskResult{TaskID: "r-failed", Success: false, Error: "boom"}, StatusFailed); err != nil {
		t.Fatalf("判失败 r-failed: %v", err)
	}
	see("一条判失败", map[string]string{"r-done": StatusCompleted, "r-failed": StatusFailed})
	if _, ok, err := s.CancelTask("r-cancelled"); err != nil || !ok {
		t.Fatalf("取消 r-cancelled: ok=%v err=%v", ok, err)
	}
	see("一条取消", map[string]string{"r-done": StatusCompleted, "r-failed": StatusFailed, "r-cancelled": StatusCancelled})
	got, err := s.TerminalTaskStatuses(ids)
	must("查终态(最后)", err)
	if status := got["r-nacked"]; status != "" {
		t.Fatalf("拒收又投出去的那条还在跑,不该报终态,实际 %q", status)
	}
}
