package taskstore

import (
	"fmt"
	"strings"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 读任务 / 结果时「指向 bbolt 内存映射的切片在事务结束之后失效」(第五轮第三批收尾时 Linux 门禁撞出的段错误)。
//
// bbolt 的 Bucket.Get 返回的字节直接指向库文件的内存映射,只在这次读事务期间有效(读事务持有 mmap 读锁,重新映射要等它结束)。
// 修前 GetTask / GetResult 在 View 返回之后才解析——并发写入让库扩容(重新映射、旧地址解除映射)时进程段错误退出:
// 2026-12-23 Linux 门禁上被「同时提交 40 个电源操作」的用例撞出来一次(fatal error: fault,调用栈
// json.Unmarshal ← GetTask ← deliverTask ← handlePower),普通跑和 -race 跑都挂。
//
// 复现的前提:tasks / results 桶必须大到不能内联(超过 1/4 页)。太小的桶被 bbolt 内联在父节点里,
// 只读事务打开它时会拷一份到堆上——那种情况下 Get 给的字节是堆上的副本,事务结束之后照样能读(仓库外的探针实测)。

// newFilledStore 开一个 tasks / results 两个桶都不能内联的 store。
func newFilledStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(t.TempDir() + "/tasks.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	big := strings.Repeat("x", 600)
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("fill-%d", i)
		if err := s.SaveTask(StoredTask{Request: proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a", Payload: []byte(`{"command":"` + big + `"}`), Timeout: 30}, Status: StatusPending}); err != nil {
			t.Fatalf("填充任务: %v", err)
		}
		if err := s.SaveResult(id, proto.TaskResult{TaskID: id, Success: true, Stdout: big}); err != nil {
			t.Fatalf("填充结果: %v", err)
		}
	}
	return s
}

// TestGetTaskAndResultSurviveRemapAfterReadView 读任务 / 结果时,库恰好在「读事务结束之后」扩容(重新映射):
// 读到的内容完好、进程不崩。接缝 afterReadView 让「事务刚结束」这一刻确定地撞上扩容。
// (扩容之后新映射可能盖回旧地址,所以这一条单独未必撞得上;确定性的那两条在下面。)
func TestGetTaskAndResultSurviveRemapAfterReadView(t *testing.T) {
	s := newFilledStore(t)
	task := proto.TaskRequest{TaskID: "c1", Type: proto.TaskPowerShell, AgentID: "a", Payload: []byte(`{"command":"Get-Date"}`), Timeout: 30}
	if err := s.SaveTask(StoredTask{Request: task, Status: StatusDispatched, Tenant: "acme"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResult("c1", proto.TaskResult{TaskID: "c1", Success: true, Stdout: "ok"}); err != nil {
		t.Fatal(err)
	}

	// 接缝:读事务一结束就把库写大(约 640KB)——bbolt 每次翻倍并重新映射(旧地址解除映射)。
	// 写成少量大块:每一次写入都要落盘一次。
	calls := 0
	big := strings.Repeat("x", 32*1024)
	afterReadView = func() {
		calls++
		for i := 0; i < 20; i++ {
			grow := task
			grow.TaskID = fmt.Sprintf("grow-%d-%d", calls, i)
			grow.Payload = []byte(`{"command":"` + big + `"}`)
			if err := s.SaveTask(StoredTask{Request: grow, Status: StatusPending}); err != nil {
				t.Errorf("扩容写入失败: %v", err)
				return
			}
		}
	}
	t.Cleanup(func() { afterReadView = nil })

	got, err := s.GetTask("c1")
	if err != nil || got == nil || got.Request.TaskID != "c1" || got.Status != StatusDispatched || got.Tenant != "acme" {
		t.Fatalf("扩容之后 GetTask 应照常读出 c1,实际 %+v (err=%v)", got, err)
	}
	res, err := s.GetResult("c1")
	if err != nil || res == nil || !res.Success || res.Stdout != "ok" {
		t.Fatalf("扩容之后 GetResult 应照常读出结果,实际 %+v (err=%v)", res, err)
	}
	if calls != 2 {
		t.Fatalf("接缝应在两次读取里各触发一次,实际 %d 次", calls)
	}
	if got, _ := s.GetTask("nope"); got != nil {
		t.Fatalf("不存在的任务应回 nil,实际 %+v", got)
	}
	if res, _ := s.GetResult("nope"); res != nil {
		t.Fatalf("不存在的结果应回 nil,实际 %+v", res)
	}
}

// closeUnderlyingDB 关掉底层的 bbolt 库(映射被解除),不动 s.db、不经 Store 的锁。
func closeUnderlyingDB(s *Store) { _ = s.db.Close() }

// TestGetTaskFinishesParsingBeforeCloseUnmaps 读事务结束之后底层的库被关闭(映射被解除):解析已经做完,进程不崩。
//
// 与上一条同一个缺陷的确定性版本:关库一定把映射解除——修前接缝里一关,随后去解析那块已解除映射的内存就是段错误。
// 这里关的是底层的 bbolt 库、不走 Store.Close:第五轮第四批起 Store.Close 要等正在进行的读写返回(它们持读锁),
// 而接缝正是在读方法里被调用的——走 Store.Close 会自己等自己。
func TestGetTaskFinishesParsingBeforeCloseUnmaps(t *testing.T) {
	s := newFilledStore(t)
	if err := s.SaveTask(StoredTask{Request: proto.TaskRequest{TaskID: "c1", Type: proto.TaskPowerShell, AgentID: "a", Payload: []byte(`{"command":"Get-Date"}`), Timeout: 30}, Status: StatusDispatched, Tenant: "acme"}); err != nil {
		t.Fatal(err)
	}
	closed := 0
	afterReadView = func() {
		closed++
		closeUnderlyingDB(s)
	}
	t.Cleanup(func() { afterReadView = nil })

	got, err := s.GetTask("c1")
	if closed != 1 {
		t.Fatalf("接缝应触发 1 次,实际 %d 次", closed)
	}
	if err != nil || got == nil || got.Request.TaskID != "c1" || got.Status != StatusDispatched || got.Tenant != "acme" {
		t.Fatalf("读事务结束之后 底层的库被关:这一次读取应照常返回 c1,实际 %+v (err=%v)", got, err)
	}
	// 库已经关了(Store 不知道:s.db 还指着它):之后再读不崩——如实报错
	if got, err := s.GetTask("c1"); err == nil {
		t.Fatalf("底层库关了之后再读应报错,实际 %+v", got)
	}
}

// TestGetResultFinishesParsingBeforeCloseUnmaps 同上,读的是任务结果。
func TestGetResultFinishesParsingBeforeCloseUnmaps(t *testing.T) {
	s := newFilledStore(t)
	if err := s.SaveResult("c1", proto.TaskResult{TaskID: "c1", Success: true, Stdout: "ok"}); err != nil {
		t.Fatal(err)
	}
	closed := 0
	afterReadView = func() {
		closed++
		closeUnderlyingDB(s)
	}
	t.Cleanup(func() { afterReadView = nil })

	res, err := s.GetResult("c1")
	if closed != 1 {
		t.Fatalf("接缝应触发 1 次,实际 %d 次", closed)
	}
	if err != nil || res == nil || !res.Success || res.Stdout != "ok" {
		t.Fatalf("读事务结束之后 底层的库被关:这一次读取应照常返回结果,实际 %+v (err=%v)", res, err)
	}
	if res, err := s.GetResult("c1"); err == nil {
		t.Fatalf("底层库关了之后再读应报错,实际 %+v", res)
	}
}
