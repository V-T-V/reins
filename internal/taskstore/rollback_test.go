package taskstore

import (
	"testing"
	"time"
)

// TestRollbackDispatchOnlyUndoesATaskThatIsStillDispatched 投递没成(帧没写出去)时的回退:只把还在 dispatched 的
// 退回 pending,投递次数不退(那一次投递确实记了)。任务已经被 Agent 认领(ACK)、已经出了结果、或者已被别的路径
// 回退过,什么都不改、返回 false——在途计数与补投都按这个返回值定,各自再查一遍状态会错位。
func TestRollbackDispatchOnlyUndoesATaskThatIsStillDispatched(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		putTask(t, s, "r1", StatusPending, 0)
		if err := s.CASDispatchToPending("r1"); err != nil {
			t.Fatalf("%s: 占坑 r1: %v", name, err)
		}
		time.Sleep(5 * time.Millisecond)
		mark := time.Now().UnixMilli()
		done, err := s.RollbackDispatch("r1")
		if err != nil || !done {
			t.Fatalf("%s: 回退一条 dispatched 的任务应返回 true,实际 %v / %v", name, done, err)
		}
		if st, attempt, upd := stateOf(t, s, "r1"); st != StatusPending || attempt != 1 || upd < mark {
			t.Errorf("%s: 回退之后应是 pending、次数不退(1)、更新时间刷新到现在(与别的回退同口径):实际 %s / %d 次 / 更新时间差 %d 毫秒", name, st, attempt, mark-upd)
		}
		if got, _ := s.ListTasksByStatus(StatusDispatched); len(got) != 0 {
			t.Errorf("%s: 回退之后 dispatched 的状态索引里不该还有它:实际 %d 条", name, len(got))
		}
		if got, _ := s.ListTasksByStatus(StatusPending); len(got) != 1 || got[0].Request.TaskID != "r1" {
			t.Errorf("%s: 回退之后应能在 pending 的状态索引里找到它(补投按索引挑任务):实际 %+v", name, got)
		}

		// 没投递过的 / 已被 Agent 认领的 / 已出结果的:不动
		putTask(t, s, "r2", StatusPending, 0)
		putTask(t, s, "r3", StatusAcknowledged, 1)
		putTask(t, s, "r4", StatusCompleted, 1)
		for _, id := range []string{"r2", "r3", "r4"} {
			done, err := s.RollbackDispatch(id)
			if err != nil || done {
				t.Errorf("%s: 回退 %s 应什么都不改(false / nil),实际 %v / %v", name, id, done, err)
			}
		}
		if st, attempt, _ := stateOf(t, s, "r3"); st != StatusAcknowledged || attempt != 1 {
			t.Errorf("%s: acknowledged 的任务被回退改动了:%s / %d", name, st, attempt)
		}
		if st, _, _ := stateOf(t, s, "r4"); st != StatusCompleted {
			t.Errorf("%s: 已完成的任务被回退改动了:%s", name, st)
		}

		// 回退之后能再占坑:次数接着记
		if err := s.CASDispatchToPending("r1"); err != nil {
			t.Fatalf("%s: 回退之后再占坑 r1: %v", name, err)
		}
		if st, attempt, _ := stateOf(t, s, "r1"); st != StatusDispatched || attempt != 2 {
			t.Errorf("%s: 回退之后再占坑应是 dispatched / 2 次:实际 %s / %d", name, st, attempt)
		}

		// 不存在的任务:报错、不建记录
		if done, err := s.RollbackDispatch("nope"); err == nil || done {
			t.Errorf("%s: 回退不存在的任务应报错(false / error),实际 %v / %v", name, done, err)
		}
		if got, _ := s.GetTask("nope"); got != nil {
			t.Errorf("%s: 回退不该把不存在的任务建出来:%+v", name, got)
		}
	})
}
