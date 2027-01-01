package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 超时回收只回收「reaper 列任务之后没被动过」的任务(2027-01-01 Relay 架构优化·下一轮第二批;复盘 P0 ②)。
//
// reaper 手里只是列任务时的快照。修前 lifecycle().Reap 是两步——先读当前状态(在途增减按它算),再调存储回退——
// 哪一步都不看快照过没过时:
//   - 列完之后任务被拒收退回了排队中:回退对排队中的任务照样「成功」(只刷新时间),在途却按读到的旧状态再减一次——
//     另一条还在途的任务被算少;回收计数多记一次;回退之后的那次补投把刚被拒收的任务立刻又投出去(绕过了被拒后的退避);
//   - 被拒收之后又投递成功:回退把刚投出去的拖回排队中,补投再投一次——同一个任务 Agent 手上跑着、又收到一遍。
//
// 现在「状态还是列出来的那个、更新时间没变」与回退在存储的同一个事务里(ReapIfStale),过时的快照不回收。
// 这里用一个包装存储,在「reaper 列完任务、还没逐条处理」的时候插进这段动作,确定性地排出这个先后。

// reapFarFuture 「列任务之后没被动过」的上限取到足够远:用例只关心状态这一头(直接调存储的那些用例用)。
const reapFarFuture = int64(1) << 62

// reapWindowStore 在 reaper 列任务(ListTasksByStatus)拿到含 target 的那张清单之后、返回给 reaper 之前调一次 hook:
// armed 由用例在调回收之前打开,第一次命中就关上(之后别的路径还会来列任务)。
type reapWindowStore struct {
	TaskStore
	target string
	hook   func(taskID string)
	armed  atomic.Bool
}

func (w *reapWindowStore) ListTasksByStatus(statuses ...string) ([]StoredTask, error) {
	out, err := w.TaskStore.ListTasksByStatus(statuses...)
	if !w.armed.Load() {
		return out, err
	}
	for i := range out { // 只在清单里真有它的那一次触发(reaper 先列 dispatched 再列 acknowledged)
		if out[i].Request.TaskID == w.target && w.armed.CompareAndSwap(true, false) {
			w.hook(w.target)
			break
		}
	}
	return out, err
}

// reapWindowRelay 真 Relay + 真 store(包一层 reapWindowStore,在 Agent 连上来之前换好)+ 一个在线的假 Agent。
func reapWindowRelay(t *testing.T, agentID string) (*Relay, *httptest.Server, *Store, *reapWindowStore, *backlogAgent) {
	t.Helper()
	r, srv, s := newBacklogRelay(t)
	w := &reapWindowStore{TaskStore: s}
	r.WithStore(w)
	a := lcOnline(t, srv, r, agentID, func(string) {})
	return r, srv, s, w, a
}

// ageTask 把一条在途任务的更新时间拨到十分钟前(超时回收的阈值最小 120 秒)。
func ageTask(t *testing.T, s *Store, taskID string) {
	t.Helper()
	cur, err := s.GetTask(taskID)
	if err != nil || cur == nil {
		t.Fatalf("读 %s: %v", taskID, err)
	}
	cur.UpdatedAt = time.Now().Add(-10 * time.Minute).UnixMilli()
	if err := s.SaveTask(*cur); err != nil {
		t.Fatalf("拨旧 %s: %v", taskID, err)
	}
}

// TestAReapDoesNotTouchATaskThatMovedAfterTheReaperListedIt reaper 列完任务之后、处理到它之前,它被别的路径动过:这一轮不该动它。
func TestAReapDoesNotTouchATaskThatMovedAfterTheReaperListedIt(t *testing.T) {
	// 拒收之后补投写不出去(连接不行了):只剩「回收」自己的一减——被拒收时已经减过一次,另一条还在途的任务被算少
	t.Run("列完之后被拒收:不再减在途、不算回收", func(t *testing.T) {
		r, _, s, w, a := reapWindowRelay(t, "rw-nack")
		submitBacklogTask(t, r, s, "rw-nack", "rw-nack-x")
		submitBacklogTask(t, r, s, "rw-nack", "rw-nack-y")
		lcWaitReceived(t, a, "rw-nack-x", 1, "X 首次下发")
		lcWaitReceived(t, a, "rw-nack-y", 1, "Y 首次下发")
		waitInFlight(t, r, "rw-nack", 2, "两条都在途")
		ageTask(t, s, "rw-nack-x")
		var writesFail atomic.Bool
		dispatchWrite = func(conn *wsConn, ctx context.Context, env proto.Envelope) error {
			if writesFail.Load() {
				return errors.New("连接已断")
			}
			return conn.writeJSON(ctx, env)
		}
		t.Cleanup(func() { dispatchWrite = nil })
		reapedBefore := lcMetric("tasks_reaped")

		w.target, w.hook = "rw-nack-x", func(string) {
			a.nackFull("rw-nack-x") // Agent 拒收(工作池满):任务回退排队中,在途 −1
			waitBacklog(t, "拒收之后 X 没有回到排队中", 3*time.Second, func() bool {
				st, _ := taskStatus(s, "rw-nack-x")
				return st == StatusPending
			})
			writesFail.Store(true) // 之后写帧都失败:回收之后的补投投不出去
		}
		w.armed.Store(true)
		r.reapStaleTasks()

		if got := lcMetric("tasks_reaped") - reapedBefore; got != 0 {
			t.Errorf("快照已经过时(列完之后被拒收),不该算回收了一次,实际 +%d", got)
		}
		if n := r.agents.InFlight("rw-nack"); n != 1 {
			t.Errorf("Y 还在途:在途应为 1,实际 %d", n)
		}
		if got := lcStoredInFlight(t, r); got != 1 {
			t.Errorf("存储里在途的任务应只有 Y 一条,实际 %d 条", got)
		}
		if st, _ := taskStatus(s, "rw-nack-x"); st != StatusPending {
			t.Errorf("被拒收的 X 应留在排队中等被拒后的补投,实际 %s", st)
		}
	})

	// 拒收之后又投递成功(空位补投):刚投出去的不该被拖回排队中再补投一次
	t.Run("列完之后被拒收后又投递成功:新投递不被拖回、不再补投", func(t *testing.T) {
		r, _, s, w, a := reapWindowRelay(t, "rw-redeliver")
		submitBacklogTask(t, r, s, "rw-redeliver", "rw-redeliver-x")
		lcWaitReceived(t, a, "rw-redeliver-x", 1, "首次下发")
		waitInFlight(t, r, "rw-redeliver", 1, "在途")
		ageTask(t, s, "rw-redeliver-x")
		reapedBefore := lcMetric("tasks_reaped")

		w.target, w.hook = "rw-redeliver-x", func(string) {
			a.nackFull("rw-redeliver-x")
			waitBacklog(t, "拒收之后没有回到排队中", 3*time.Second, func() bool {
				st, _ := taskStatus(s, "rw-redeliver-x")
				return st == StatusPending
			})
			// 空位补投(与上线补投同一条路):又投出去一次,Agent 手上在跑
			if _, err := r.dispatcher().Deliver(r.agents.Conn("rw-redeliver"), proto.TaskRequest{TaskID: "rw-redeliver-x", Type: proto.TaskPowerShell, AgentID: "rw-redeliver"}); err != nil {
				t.Errorf("补投 X: %v", err)
			}
		}
		w.armed.Store(true)
		r.reapStaleTasks()

		if got := lcMetric("tasks_reaped") - reapedBefore; got != 0 {
			t.Errorf("快照已经过时(列完之后被拒收、又投出去了),不该算回收了一次,实际 +%d", got)
		}
		if st, n := taskStatus(s, "rw-redeliver-x"); st != StatusDispatched || n != 1 {
			// 次数:首次投递记 1,拒收退回这一次,补投再记 1
			t.Errorf("刚投出去的 X 应还在路上(补投那次记的 1 次),实际 状态=%s 次数=%d", st, n)
		}
		if inFlight := r.agents.InFlight("rw-redeliver"); inFlight != 1 {
			t.Errorf("在途应为 1,实际 %d", inFlight)
		}
		if got := a.received("rw-redeliver-x"); got != 2 {
			t.Errorf("Agent 应只收到 2 次(首次 + 拒收后的补投),回收不该再投一次:实际 %d 次", got)
		}
	})

	// 已认领(在跑)的任务走另一个扫描(超时阈值 ×3):列完之后被动过,同样不回收、不补投
	t.Run("已认领的任务列完之后被拒收:不回收、不补投", func(t *testing.T) {
		r, _, s, w, a := reapWindowRelay(t, "rw-acked")
		submitBacklogTask(t, r, s, "rw-acked", "rw-acked-x")
		lcWaitReceived(t, a, "rw-acked-x", 1, "首次下发")
		a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: "rw-acked-x"})
		waitBacklog(t, "X 没有被认领", 3*time.Second, func() bool {
			st, _ := taskStatus(s, "rw-acked-x")
			return st == StatusAcknowledged
		})
		waitInFlight(t, r, "rw-acked", 1, "在途")
		ageTask(t, s, "rw-acked-x") // 十分钟前:超过已认领任务的阈值(最小 300 秒)
		reapedBefore := lcMetric("tasks_reaped")

		w.target, w.hook = "rw-acked-x", func(string) {
			a.nackFull("rw-acked-x")
			waitBacklog(t, "拒收之后没有回到排队中", 3*time.Second, func() bool {
				st, _ := taskStatus(s, "rw-acked-x")
				return st == StatusPending
			})
		}
		w.armed.Store(true)
		r.reapStaleTasks()

		if got := lcMetric("tasks_reaped") - reapedBefore; got != 0 {
			t.Errorf("快照已经过时(列完之后被拒收),不该算回收了一次,实际 +%d", got)
		}
		if st, _ := taskStatus(s, "rw-acked-x"); st != StatusPending {
			t.Errorf("被拒收的 X 应留在排队中等被拒后的补投,实际 %s", st)
		}
		if got := a.received("rw-acked-x"); got != 1 {
			t.Errorf("Agent 应只收到 1 次,回收不该补投:实际 %d 次", got)
		}
		if inFlight := r.agents.InFlight("rw-acked"); inFlight != 0 {
			t.Errorf("拒收之后不在途,在途应为 0,实际 %d", inFlight)
		}
	})
}
