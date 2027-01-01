package taskstore

import (
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// TestBothStoresReportTheSameTransitions 同一串操作,两个实现记下的每一步(改没改 / 状态 / 次数 / 有没有报错)必须一样。
func TestBothStoresReportTheSameTransitions(t *testing.T) {
	run := func(t *testing.T, s TaskStore) []string {
		var log []string
		step := func(what string, changed bool, err error) {
			e := "nil"
			switch {
			case errors.Is(err, ErrTaskExists):
				e = "ErrTaskExists"
			case err != nil:
				e = "err"
			}
			st, attempt, _ := stateOf(t, s, "t")
			log = append(log, what+":"+strconv.FormatBool(changed)+":"+st+":"+strconv.Itoa(attempt)+":"+e)
		}
		mk := func() StoredTask {
			return StoredTask{Request: proto.TaskRequest{TaskID: "t", Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30}, Status: StatusPending}
		}
		err := s.CreateTask(mk())
		step("create", err == nil, err)
		err = s.CreateTask(mk())
		step("create-again", err == nil, err)
		err = s.CASDispatchToPending("t")
		step("acquire", err == nil, err)
		err = s.CASDispatchToPending("t")
		step("acquire-again", err == nil, err)
		done, err := s.RollbackDispatch("t")
		step("rollback", done, err)
		err = s.CASDispatchToPending("t")
		step("re-acquire", err == nil, err)
		moved, err := s.NackToPending("t")
		step("nack", moved, err)
		moved, err = s.NackToPending("t")
		step("nack-again", moved, err)
		err = s.UpdateTaskStatus("t", StatusAcknowledged)
		step("ack-from-pending", err == nil, err)
		done, err = s.RollbackDispatch("t")
		step("rollback-acknowledged", done, err)
		var reaped bool
		reaped, err = s.ReapIfStale("t", StatusAcknowledged, farFuture)
		step("reap", reaped, err)
		cancelled, err := s.CancelIfPending("t")
		step("cancel-queued", cancelled, err)
		moved, err = s.NackToPending("t")
		step("nack-terminal", moved, err)
		done, err = s.RollbackDispatch("t")
		step("rollback-terminal", done, err)
		err = s.UpdateTaskStatus("t", StatusCompleted)
		step("complete-terminal", err == nil, err)
		return log
	}
	s, err := OpenStore(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	defer s.Close()
	boltLog := run(t, s)
	memLog := run(t, NewMemoryStore())
	for i := range boltLog {
		if i >= len(memLog) || boltLog[i] != memLog[i] {
			t.Fatalf("第 %d 步两个实现不一致:\n  bbolt   %s\n  memory  %s", i+1, boltLog[i], memLog[i])
		}
	}
	if len(boltLog) != 15 || len(memLog) != 15 {
		t.Fatalf("步骤数不对: bbolt %d / memory %d(应 15)", len(boltLog), len(memLog))
	}
}
