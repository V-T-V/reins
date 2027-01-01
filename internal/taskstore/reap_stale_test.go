package taskstore

import "testing"

// farFuture 「列任务之后没被动过」的上限取到足够远:用例只关心状态这一头。
const farFuture = int64(1) << 62

// TestBothStoresReapOnlyWhatHasNotMovedSinceListing 超时回收只回收「reaper 列任务之后没被动过」的(2027-01-01 下一轮第二批)。
// 还是列出来的那一眼(状态是它、更新时间没变)→ 回退 pending、刷新更新时间。列完之后被动过的不碰:被拒收 / 又投出去
// (更新时间变了)、已认领(状态变了)。终态与不存在报错。两个实现同一契约。
//
// 修前 ReapToPending 不看快照:被拒收之后(已在排队中)照样回退「成功」,只刷新时间。
func TestBothStoresReapOnlyWhatHasNotMovedSinceListing(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		for _, id := range []string{"rs-kept", "rs-touched", "rs-acked", "rs-again"} {
			putTask(t, s, id, StatusDispatched, 1)
			setUpdatedAt(t, s, id, 1000)
		}
		putTask(t, s, "rs-done", StatusCompleted, 0)

		// reaper 列任务(拿到四张快照)之后、动手之前:一条被拒收(回退排队中、更新时间刷新),一条被认领(状态变了),
		// 一条被拒收之后又投出去(状态还是 dispatched,只有更新时间变了)
		if moved, err := s.NackToPending("rs-touched"); err != nil || !moved {
			t.Fatalf("%s: 拒收 rs-touched: moved=%v err=%v", name, moved, err)
		}
		if err := s.UpdateTaskStatus("rs-acked", StatusAcknowledged); err != nil {
			t.Fatalf("%s: 认领 rs-acked: %v", name, err)
		}
		if moved, err := s.NackToPending("rs-again"); err != nil || !moved {
			t.Fatalf("%s: 拒收 rs-again: moved=%v err=%v", name, moved, err)
		}
		if err := s.CASDispatchToPending("rs-again"); err != nil {
			t.Fatalf("%s: rs-again 再投出去: %v", name, err)
		}
		touchedBefore := updatedAtOf(t, s, "rs-touched")
		againBefore := updatedAtOf(t, s, "rs-again")

		// 还是列出来的那一眼:回收,更新时间刷新
		if moved, err := s.ReapIfStale("rs-kept", StatusDispatched, 1000); err != nil || !moved {
			t.Errorf("%s: 没被动过的应回收: moved=%v err=%v", name, moved, err)
		}
		if st, _, upd := stateOf(t, s, "rs-kept"); st != StatusPending || upd <= 1000 {
			t.Errorf("%s: 回收之后应 pending、更新时间刷新:状态 %s 更新时间 %d", name, st, upd)
		}

		// 列完之后被动过的:不碰
		if moved, err := s.ReapIfStale("rs-touched", StatusDispatched, 1000); err != nil || moved {
			t.Errorf("%s: 列完之后被拒收的不该回收: moved=%v err=%v", name, moved, err)
		}
		if st, _, upd := stateOf(t, s, "rs-touched"); st != StatusPending || upd != touchedBefore {
			t.Errorf("%s: 被拒收的那条不该被动:状态 %s 更新时间 %d(拒收时是 %d)", name, st, upd, touchedBefore)
		}
		if moved, err := s.ReapIfStale("rs-acked", StatusDispatched, farFuture); err != nil || moved {
			t.Errorf("%s: 列完之后已认领的不该按旧快照回收: moved=%v err=%v", name, moved, err)
		}
		if st, _, _ := stateOf(t, s, "rs-acked"); st != StatusAcknowledged {
			t.Errorf("%s: 已认领的那条应还在 acknowledged,实际 %s", name, st)
		}
		if moved, err := s.ReapIfStale("rs-again", StatusDispatched, 1000); err != nil || moved {
			t.Errorf("%s: 列完之后被拒收又投出去的不该按旧快照回收(状态一样、更新时间变了): moved=%v err=%v", name, moved, err)
		}
		if st, _, upd := stateOf(t, s, "rs-again"); st != StatusDispatched || upd != againBefore {
			t.Errorf("%s: 刚投出去的那条不该被动:状态 %s 更新时间 %d(投出去时是 %d)", name, st, upd, againBefore)
		}

		// 终态:拒绝回退;不存在:报错
		if _, err := s.ReapIfStale("rs-done", StatusCompleted, farFuture); err == nil {
			t.Errorf("%s: 终态任务应拒绝回退", name)
		}
		if _, err := s.ReapIfStale("rs-missing", StatusDispatched, farFuture); err == nil {
			t.Errorf("%s: 不存在的任务应报错", name)
		}
	})
}

// setUpdatedAt / updatedAtOf 用例里直接改 / 读更新时间(不经过状态转换)。
func setUpdatedAt(t *testing.T, s TaskStore, taskID string, at int64) {
	t.Helper()
	cur, err := s.GetTask(taskID)
	if err != nil || cur == nil {
		t.Fatalf("读 %s: %v", taskID, err)
	}
	cur.UpdatedAt = at
	if err := s.SaveTask(*cur); err != nil {
		t.Fatalf("保存 %s: %v", taskID, err)
	}
}

func updatedAtOf(t *testing.T, s TaskStore, taskID string) int64 {
	t.Helper()
	_, _, upd := stateOf(t, s, taskID)
	return upd
}
