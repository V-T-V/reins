package taskstore

import (
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/V-T-V/reins/proto"
)

// 归属索引(2027-01-01 下一轮 P1 第一项):任务记录里写的归属 Agent 不解码任务体就能查到——回流帧的归属校验用
// (Agent 每送一块 stdout 就回一帧进度,每帧校验一次)。

// TestBothStoresReportTheTasksOwner 新建的、覆盖保存改了归属的、删掉的、没有的、没写归属的——两个实现同一个结论。
func TestBothStoresReportTheTasksOwner(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		request := func(agentID string) proto.TaskRequest {
			return proto.TaskRequest{TaskID: "own-1", Type: proto.TaskPowerShell, AgentID: agentID}
		}
		if err := s.CreateTask(StoredTask{Request: request("a1"), Status: StatusPending, UpdatedAt: 1}); err != nil {
			t.Fatalf("%s: 新建: %v", name, err)
		}
		if owner, ok, err := s.TaskOwner("own-1"); err != nil || !ok || owner != "a1" {
			t.Fatalf("%s: 新建之后归属应是 a1: owner=%q ok=%v err=%v", name, owner, ok, err)
		}
		// 覆盖保存改了归属:索引跟着改
		if err := s.SaveTask(StoredTask{Request: request("a2"), Status: StatusDispatched, Attempt: 1, UpdatedAt: 2}); err != nil {
			t.Fatalf("%s: 覆盖保存: %v", name, err)
		}
		if owner, ok, err := s.TaskOwner("own-1"); err != nil || !ok || owner != "a2" {
			t.Fatalf("%s: 改过归属之后应是 a2: owner=%q ok=%v err=%v", name, owner, ok, err)
		}
		// 没有这条任务
		if _, ok, err := s.TaskOwner("own-nope"); err != nil || ok {
			t.Errorf("%s: 没有这条任务不该查到归属: ok=%v err=%v", name, ok, err)
		}
		// 删掉之后查不到
		if err := s.DeleteTask("own-1"); err != nil {
			t.Fatalf("%s: 删除: %v", name, err)
		}
		if _, ok, err := s.TaskOwner("own-1"); err != nil || ok {
			t.Errorf("%s: 删掉之后不该再查到归属: ok=%v err=%v", name, ok, err)
		}
		// 没写归属的(交给池子挑 Agent 的任务):查得到,归属是空的
		if err := s.CreateTask(StoredTask{Request: request(""), Status: StatusPending, UpdatedAt: 3}); err != nil {
			t.Fatalf("%s: 新建没写归属的: %v", name, err)
		}
		if owner, ok, err := s.TaskOwner("own-1"); err != nil || !ok || owner != "" {
			t.Errorf("%s: 没写归属的应查到空串: owner=%q ok=%v err=%v", name, owner, ok, err)
		}
	})
}

// TestStoreOwnerLookupOfAnIndexedTaskDoesNotReadTheRecord 索引里有的任务(新建 / 覆盖保存时写进去的,或者补过一次的),
// 查归属不走慢路径——慢路径每次整条读一遍任务记录,这一批要去掉的就是它。慢路径走没走用接缝数:它每走一次都调
// afterOwnerExistsView。
//
// 没有这一条的话,「新建时不写索引」的变异体杀不掉:查得到的结论没错(慢路径兜住了),只是每帧又把任务体读了一遍。
func TestStoreOwnerLookupOfAnIndexedTaskDoesNotReadTheRecord(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "owner.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	slow := 0
	afterOwnerExistsView = func() { slow++ }
	t.Cleanup(func() { afterOwnerExistsView = nil })
	newTask := func(id, agentID string) StoredTask {
		t.Helper()
		task := StoredTask{Request: proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: agentID}, Status: StatusPending, UpdatedAt: 1}
		if err := s.CreateTask(task); err != nil {
			t.Fatalf("新建 %s: %v", id, err)
		}
		return task
	}
	lookups := func(id, want string) {
		t.Helper()
		for i := 0; i < 3; i++ {
			if owner, ok, err := s.TaskOwner(id); err != nil || !ok || owner != want {
				t.Fatalf("查 %s 的归属: owner=%q ok=%v err=%v(期望 %s)", id, owner, ok, err, want)
			}
		}
	}

	newTask("idx-1", "a1")
	lookups("idx-1", "a1")
	newTask("idx-none", "") // 没写归属的:值也不能是空的,否则每次都当成索引里没有
	lookups("idx-none", "")
	if slow != 0 {
		t.Fatalf("新建时写过索引的任务,查归属不该走慢路径(整条读任务记录):走了 %d 次", slow)
	}

	// 加索引之前写下的:第一次走慢路径补上,之后不再走
	task := newTask("idx-legacy", "a9")
	if err := s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte(bucketTaskOwner)).Delete([]byte(task.Request.TaskID)) }); err != nil {
		t.Fatalf("抹掉索引: %v", err)
	}
	lookups(task.Request.TaskID, "a9")
	if slow != 1 {
		t.Fatalf("补过一次之后不该再走慢路径:走了 %d 次(期望 1 次)", slow)
	}
}

// TestStoreBackfillsTheOwnerIndexForRecordsWrittenBeforeIt 加索引之前写下的记录(索引里没有它):查一次就补上;
// 记录不在的不补;看完「记录在不在」、补索引之前记录被删了就不补(补进去就是一条错的归属);关闭之后照其余读方法回「没有」。
func TestStoreBackfillsTheOwnerIndexForRecordsWrittenBeforeIt(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "owner.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateTask(StoredTask{Request: proto.TaskRequest{TaskID: "legacy-1", Type: proto.TaskPowerShell, AgentID: "a1"},
		Status: StatusDispatched, Attempt: 1, UpdatedAt: 1}); err != nil {
		t.Fatalf("新建: %v", err)
	}
	wipeOwner := func(id string) {
		t.Helper()
		if err := s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte(bucketTaskOwner)).Delete([]byte(id)) }); err != nil {
			t.Fatalf("抹掉 %s 的索引: %v", id, err)
		}
	}
	indexedOwner := func(id string) (string, bool) {
		var raw []byte
		_ = s.db.View(func(tx *bolt.Tx) error { raw = tx.Bucket([]byte(bucketTaskOwner)).Get([]byte(id)); return nil })
		if raw == nil {
			return "", false
		}
		return string(raw[1:]), true
	}

	wipeOwner("legacy-1") // 当成加索引之前写下的
	if owner, ok, err := s.TaskOwner("legacy-1"); err != nil || !ok || owner != "a1" {
		t.Fatalf("加索引之前写下的记录也该查到归属: owner=%q ok=%v err=%v", owner, ok, err)
	}
	if owner, ok := indexedOwner("legacy-1"); !ok || owner != "a1" {
		t.Fatalf("查过一次之后索引里该有它: owner=%q ok=%v", owner, ok)
	}

	// 记录不在的:不补
	if _, ok, err := s.TaskOwner("legacy-nope"); err != nil || ok {
		t.Errorf("没有这条任务: ok=%v err=%v", ok, err)
	}
	if _, ok := indexedOwner("legacy-nope"); ok {
		t.Error("没有这条任务,不该在索引里留下它")
	}

	// 看完记录在不在、补索引之前,记录被删了:不补
	wipeOwner("legacy-1")
	afterOwnerExistsView = func() {
		if err := s.DeleteTask("legacy-1"); err != nil {
			t.Errorf("删 legacy-1: %v", err)
		}
	}
	_, ok, err := s.TaskOwner("legacy-1")
	afterOwnerExistsView = nil
	if err != nil || ok {
		t.Errorf("补之前记录被删了:该回没有: ok=%v err=%v", ok, err)
	}
	if _, ok := indexedOwner("legacy-1"); ok {
		t.Error("记录都删了,索引里不该留下它的归属")
	}

	// 关闭之后:照其余读方法,回「没有」不报错
	s.Close()
	if _, ok, err := s.TaskOwner("legacy-1"); err != nil || ok {
		t.Errorf("关闭之后: ok=%v err=%v", ok, err)
	}
}
