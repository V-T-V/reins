package taskstore

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/V-T-V/reins/proto"
)

// 「排队中」的按 Agent 索引(2027-01-01 下一轮 P1 第二项):给某个 Agent 挑排队中的任务只读它自己的那几条。

// pickedIDsPending 存储按 Agent 挑出来的排队任务号(顺序照存储给的)。
func pickedIDsPending(t *testing.T, s TaskStore, agentID string) []string {
	t.Helper()
	tasks, err := s.PendingTasksForAgent(agentID)
	if err != nil {
		t.Fatalf("挑 %q 的排队任务: %v", agentID, err)
	}
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.Request.TaskID)
	}
	return ids
}

// filteredIDsPending 旧口径「列全部 pending 再筛」,按任务号排好序——新口径挑出来的要和它一样。
func filteredIDsPending(t *testing.T, s TaskStore, agentID string) []string {
	t.Helper()
	all, err := s.ListTasksByStatus(StatusPending)
	if err != nil {
		t.Fatalf("列 pending: %v", err)
	}
	var ids []string
	for _, task := range all {
		if task.Request.AgentID == agentID {
			ids = append(ids, task.Request.TaskID)
		}
	}
	sort.Strings(ids)
	return ids
}

// samePick 两种口径挑出来的一样;不一样就让用例失败,带上是哪一步。
func samePick(t *testing.T, s TaskStore, name, step, agentID string) {
	t.Helper()
	picked, filtered := pickedIDsPending(t, s, agentID), filteredIDsPending(t, s, agentID)
	if !reflect.DeepEqual(picked, filtered) {
		t.Fatalf("%s · %s之后给 %q 挑出来的排队任务是 %v,「列全部再筛」是 %v", name, step, agentID, picked, filtered)
	}
}

// pendingIndexCensus bbolt 那头「排队中」的按 Agent 索引里的条数要和排队中的任务数一样(任务数直接数记录,不经过
// 任何一个索引)。出排队中时漏删一笔,挑的时候会被复核跳过、结果还是对的,可索引里那一条一直留着——同一个 Agent
// 名下攒得越多,按前缀扫它越慢,这种错只数得出来。内存实现没有索引(每次现筛),不数。
func pendingIndexCensus(t *testing.T, s TaskStore, name, step string) {
	t.Helper()
	store, ok := s.(*Store)
	if !ok {
		return
	}
	pending, indexed := 0, 0
	err := store.db.View(func(tx *bolt.Tx) error {
		records := tx.Bucket([]byte(bucketTasks)).Cursor()
		for k, v := records.First(); k != nil; k, v = records.Next() {
			var task StoredTask
			if json.Unmarshal(v, &task) == nil && task.Status == StatusPending {
				pending++
			}
		}
		c := tx.Bucket([]byte(bucketTasksPendingByAgent)).Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			indexed++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s · %s: 数索引: %v", name, step, err)
	}
	if indexed != pending {
		t.Fatalf("%s · %s之后排队中的任务有 %d 条,按 Agent 索引里有 %d 条(多出来的是出排队中时漏删的,少的是进排队中时漏记的)",
			name, step, pending, indexed)
	}
}

// TestBothStoresTrackPendingTasksThroughEveryTransition 每一条改状态的路径走过之后,按 Agent 挑出来的排队任务都和
// 「列全部 pending 再筛」的一样:进 / 出排队中少记一笔,挑出来的就少一条——少掉的那条没人投(多出来的一条有复核
// 挡着,靠 pendingIndexCensus 数出来)。a10 的 Agent 号以 a1 为前缀:按前缀扫 a1 不能把 a10 名下的也扫进来。
func TestBothStoresTrackPendingTasksThroughEveryTransition(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		const now = int64(1000)
		check := func(step string) {
			t.Helper()
			samePick(t, s, name, step, "a1")
			samePick(t, s, name, step, "a2")
			samePick(t, s, name, step, "a10")
			pendingIndexCensus(t, s, name, step)
		}
		must := func(step string, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s · %s: %v", name, step, err)
			}
		}
		moved := func(step string, ok bool, err error) {
			t.Helper()
			if err != nil || !ok {
				t.Fatalf("%s · %s: 改了=%v err=%v", name, step, ok, err)
			}
		}
		create := func(id, agentID, status string) {
			t.Helper()
			must("新建 "+id, s.CreateTask(StoredTask{Request: proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: agentID, Timeout: 30},
				Status: status, UpdatedAt: now}))
		}

		// a1 名下 p01 ~ p12 排队中;a2 名下 q1、q2 排队中;a1 名下 d1 已投出
		for i := 1; i <= 12; i++ {
			create(fmt.Sprintf("p%02d", i), "a1", StatusPending)
		}
		create("q1", "a2", StatusPending)
		create("q2", "a2", StatusPending)
		create("d1", "a1", StatusDispatched)
		create("z1", "a10", StatusPending)
		check("新建")

		must("投出去 p01", s.CASDispatchToPending("p01"))
		check("投出去")
		ok, err := s.NackToPending("p01")
		moved("拒收 p01", ok, err)
		check("拒收")
		must("投出去 p02", s.CASDispatchToPending("p02"))
		ok, err = s.RollbackDispatch("p02")
		moved("投递没写出去、回退 p02", ok, err)
		check("投递回退")
		ok, err = s.CancelIfPending("p03")
		moved("取消排队中的 p03", ok, err)
		check("取消排队中的")
		must("投出去 p04", s.CASDispatchToPending("p04"))
		if _, ok, err := s.MarkAcknowledged("p04"); err != nil || !ok {
			t.Fatalf("%s · 认领 p04: ok=%v err=%v", name, ok, err)
		}
		ok, err = s.ReapIfStale("p04", StatusAcknowledged, farFuture)
		moved("超时回收 p04", ok, err)
		check("超时回收")
		must("改状态 p05 → dispatched", s.UpdateTaskStatus("p05", StatusDispatched))
		check("改状态出去")
		must("改状态 p05 → pending", s.UpdateTaskStatus("p05", StatusPending))
		check("改状态回来")
		must("状态没变的保存 p05", s.UpdateTaskStatus("p05", StatusPending))
		check("状态没变的保存")
		if _, ok, err := s.CancelTask("p06"); err != nil || !ok {
			t.Fatalf("%s · 取消 p06: ok=%v err=%v", name, ok, err)
		}
		check("取消")
		if _, err := s.FailPending("p07", proto.TaskResult{TaskID: "p07", Success: false, Error: "too big"}); err != nil {
			t.Fatalf("%s · Relay 判失败 p07: %v", name, err)
		}
		check("Relay 判失败")
		if _, err := s.RecordResult("p08", proto.TaskResult{TaskID: "p08", Success: true}, StatusCompleted); err != nil {
			t.Fatalf("%s · 结果提交 p08: %v", name, err)
		}
		check("结果提交")
		if _, ok, err := s.MarkAcknowledged("q1"); err != nil || !ok {
			t.Fatalf("%s · 从排队中认领 q1: ok=%v err=%v", name, ok, err)
		}
		check("从排队中认领")

		resave := func(id string, edit func(*StoredTask)) {
			t.Helper()
			cur, err := s.GetTask(id)
			if err != nil || cur == nil {
				t.Fatalf("%s · 读 %s: %v", name, id, err)
			}
			edit(cur)
			must("覆盖保存 "+id, s.SaveTask(*cur))
		}
		resave("p09", func(task *StoredTask) { task.Request.AgentID = "a2" })
		check("排队中的改归属")
		resave("p10", func(task *StoredTask) { task.Status = StatusDispatched })
		check("覆盖保存改成已投出")
		resave("d1", func(task *StoredTask) { task.Status, task.Request.AgentID = StatusPending, "a2" })
		check("覆盖保存改回排队中并换 Agent")
		must("删除 p11", s.DeleteTask("p11"))
		check("删除排队中的")

		// 空归属的(交给池子挑 Agent 的)排队任务:不在任何 Agent 名下
		create("pool-1", "", StatusPending)
		check("空归属")
		samePick(t, s, name, "空归属之后", "")
		if got := pickedIDsPending(t, s, ""); len(got) != 1 || got[0] != "pool-1" {
			t.Fatalf("%s: 空归属的排队任务应在 \"\" 名下: %v", name, got)
		}
	})
}

// TestStoreRebuildsThePendingByAgentIndexOnOpen 每次打开库都把「排队中」的按 Agent 索引重建一遍:索引里少的
// (加索引之前写下的 / 回退过旧版本时旧版本写的)、多的(任务已经不在排队中 / 已经删了),打开之后就对了。
func TestStoreRebuildsThePendingByAgentIndexOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.db")
	open := func() *Store {
		t.Helper()
		s, err := OpenStore(path)
		if err != nil {
			t.Fatalf("打开 bbolt: %v", err)
		}
		return s
	}
	s := open()
	for _, tc := range []struct{ id, agent, status string }{
		{"r1", "a1", StatusPending}, {"r2", "a1", StatusPending}, {"r3", "a2", StatusPending}, {"r4", "a1", StatusDispatched},
	} {
		if err := s.CreateTask(StoredTask{Request: proto.TaskRequest{TaskID: tc.id, Type: proto.TaskPowerShell, AgentID: tc.agent, Timeout: 30},
			Status: tc.status, UpdatedAt: 1}); err != nil {
			t.Fatalf("新建 %s: %v", tc.id, err)
		}
	}
	s.Close()

	// 把索引搞成旧版本可能留下的样子:清空(当成加索引之前写下的),再多两条错的
	s = open()
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketTasksPendingByAgent))
		c := b.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Seek(k) {
			if err := c.Delete(); err != nil {
				return err
			}
		}
		if err := b.Put(pendingAgentKey("a1", "r4"), []byte{}); err != nil {
			return err
		}
		return b.Put(pendingAgentKey("a9", "ghost"), []byte{})
	})
	if err != nil {
		t.Fatalf("弄乱索引: %v", err)
	}
	s.Close()

	s = open()
	t.Cleanup(func() { _ = s.Close() })
	if got := pickedIDsPending(t, s, "a1"); fmt.Sprint(got) != "[r1 r2]" {
		t.Fatalf("重新打开之后 a1 的排队任务应是 [r1 r2],实际 %v", got)
	}
	if got := pickedIDsPending(t, s, "a2"); fmt.Sprint(got) != "[r3]" {
		t.Fatalf("重新打开之后 a2 的排队任务应是 [r3],实际 %v", got)
	}
	var keys []string
	_ = s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket([]byte(bucketTasksPendingByAgent)).Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			keys = append(keys, string(k))
		}
		return nil
	})
	if want := []string{"a1\x00r1", "a1\x00r2", "a2\x00r3"}; fmt.Sprint(keys) != fmt.Sprint(want) {
		t.Fatalf("重新打开之后索引里该正好是 %q,实际 %q", want, keys)
	}
}

// TestStoreSkipsIndexEntriesThatNoLongerMatch 索引里留着一条、记录已经不是「这个 Agent 名下排队中」的了:跳过。
// 三种都摆上——记录已经删了的 / 记录在但已经投出去的(出排队中时漏删一笔) / 记录在但归属是别人的。索引维护有错时,
// 挑任务的这一头也不能把已经投出去的当成排队中的交出去。
func TestStoreSkipsIndexEntriesThatNoLongerMatch(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "pending.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, id := range []string{"g1", "g2"} {
		if err := s.CreateTask(StoredTask{Request: proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30},
			Status: StatusPending, UpdatedAt: 1}); err != nil {
			t.Fatalf("新建 %s: %v", id, err)
		}
	}
	if err := s.CASDispatchToPending("g1"); err != nil {
		t.Fatalf("投出去 g1: %v", err)
	}
	stale := []struct{ agent, task string }{
		{"a1", "g1"},    // 记录在,已经投出去了
		{"a9", "g2"},    // 记录在,归属是 a1
		{"a1", "ghost"}, // 记录不在
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucketTasksPendingByAgent))
		for _, e := range stale {
			if err := b.Put(pendingAgentKey(e.agent, e.task), []byte{}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("往索引里塞陈旧项: %v", err)
	}
	if got := pickedIDsPending(t, s, "a1"); fmt.Sprint(got) != "[g2]" {
		t.Fatalf("a1 名下该只剩还在排队中的 g2(不 panic),实际 %v", got)
	}
	if got := pickedIDsPending(t, s, "a9"); len(got) != 0 {
		t.Fatalf("a9 名下不该挑出别人的任务,实际 %v", got)
	}
}
