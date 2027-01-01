package taskstore

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// Store 关闭与并发读写(第五轮第四批)。修前只有写方法与 Close 持锁,其余 20 个方法不加锁读 s.db、Close 加锁写 s.db = nil:
//   - 读与写并发是数据竞争(`-race` 下报;第五轮第三批的测试收尾撞上过一次);
//   - 「检查 s.db 非 nil → Close 把它置成 nil → 调 s.db.View」会空指针 panic;
//   - Close 不等正在跑的读写。
//
// 前两条要在竞态检测下跑(Windows 侧没有 gcc;WSL / CI 上 `go test -race`)才有「修前红」;
// 第三条(关库要等正在进行的读取返回)用接缝确定地验,哪个平台都能跑。

// storeOps 是 Store 的全部公开操作,名字 → 调用一次。参数都取「反复调用不出错」的值。
func storeOps(s *Store) map[string]func() error {
	task := proto.TaskRequest{TaskID: "c1", Type: proto.TaskPowerShell, AgentID: "a", Payload: []byte(`{"command":"Get-Date"}`), Timeout: 30}
	rule := CronRule{ID: "job-1", CronExpr: "@every 1h", TaskType: proto.TaskPowerShell, AgentID: "a", Tenant: "acme"}
	return map[string]func() error{
		"SaveTask":             func() error { return s.SaveTask(StoredTask{Request: task, Status: StatusPending}) },
		"CreateTask":           func() error { return s.CreateTask(StoredTask{Request: task, Status: StatusPending}) },
		"UpdateTaskStatus":     func() error { return s.UpdateTaskStatus("c1", StatusDispatched) },
		"CASDispatchToPending": func() error { return s.CASDispatchToPending("c1") },
		"ReapIfStale":          func() error { _, err := s.ReapIfStale("c1", StatusDispatched, farFuture); return err },
		"NackToPending":        func() error { _, err := s.NackToPending("c1"); return err },
		"CancelIfPending":      func() error { _, err := s.CancelIfPending("c1"); return err },
		"GetTask":              func() error { _, err := s.GetTask("c1"); return err },
		"SaveResult":           func() error { return s.SaveResult("c1", proto.TaskResult{TaskID: "c1", Success: true}) },
		"GetResult":            func() error { _, err := s.GetResult("c1"); return err },
		"ListTasksByStatus":    func() error { _, err := s.ListTasksByStatus(StatusPending); return err },
		"ListTasks":            func() error { _, err := s.ListTasks(10); return err },
		"ListTasksQuery":       func() error { _, err := s.ListTasksQuery(TaskQuery{AgentID: "a"}); return err },
		"DeleteTask":           func() error { return s.DeleteTask("nope") },
		"CreateCronRule":       func() error { return s.CreateCronRule(rule) },
		"SaveCronRule":         func() error { return s.SaveCronRule(rule) },
		"DeleteCronRule":       func() error { return s.DeleteCronRule("nope") },
		"LoadCronRules":        func() error { s.LoadCronRules(); return nil },
		"SaveOrg":              func() error { return s.SaveOrg(StoredOrg{ID: "acme", Name: "Acme", Enabled: true}) },
		"DeleteOrg":            func() error { return s.DeleteOrg("nope") },
		"LoadOrgs":             func() error { s.LoadOrgs(); return nil },
		"AgentTenant":          func() error { s.AgentTenant("a"); return nil },
		"BindAgentTenant":      func() error { _, err := s.BindAgentTenant("a", "acme"); return err },
		"UnbindAgentTenant":    func() error { _, err := s.UnbindAgentTenant("a"); return err },
		"ListAgentTenants":     func() error { _, err := s.ListAgentTenants(); return err },
	}
}

// closedOK 判断「关闭之后调一次」的结果对不对:优雅降级的方法(P2-7)回空值(nil),其余都该报 ErrStoreClosed。
func closedOK(name string, err error) error {
	switch {
	case err == nil && !gracefulClosed[name]:
		return errors.New("应报 ErrStoreClosed,实际成功了")
	case err != nil && !errors.Is(err, ErrStoreClosed):
		return fmt.Errorf("应报 ErrStoreClosed(或优雅降级),实际 %w", err)
	}
	return nil
}

// gracefulClosed 是关闭之后按既有契约「不报错、回空值」的那几个方法(P2-7 优雅降级);其余都该报 ErrStoreClosed。
var gracefulClosed = map[string]bool{
	"GetTask": true, "GetResult": true, "ListTasksByStatus": true, "LoadCronRules": true,
	"LoadOrgs": true, "AgentTenant": true, "ListAgentTenants": true,
}

// callSafely 调一次操作,把 panic 变成错误(修前「检查完就被置 nil」会空指针 panic)。
func callSafely(fn func() error) (err error, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			err, panicked = fmt.Errorf("panic: %v", r), true
		}
	}()
	return fn(), false
}

// opNames 是 storeOps 的全部操作名,按字典序——新加一个公开方法时要记得登记到这里(下面有一条用例守着)。
func opNames() []string {
	names := make([]string, 0, 32)
	for name := range storeOps(nil) {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestStoreCloseRacingWithEveryOperation 每个公开操作单独一轮:几个协程不停地只调它,另一个协程把 Store 关掉——
// 不 panic;关闭之后这个操作如实说「关了」。一轮一轮分开做,是为了让「某一个方法没持锁」在竞态检测下确定地报出来
// (所有操作混在一起轮着调时,没持锁的那一个读 s.db 的那次访问很容易被别的访问挤出检测窗口——变异守护里 4 个存活)。
// 关闭之前的业务错误(任务已在途、ID 已存在之类)不算——这里的调用只是为了制造并发读写。
func TestStoreCloseRacingWithEveryOperation(t *testing.T) {
	for _, name := range opNames() {
		t.Run(name, func(t *testing.T) {
			s, err := OpenStore(filepath.Join(t.TempDir(), "tasks.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			op := storeOps(s)[name]

			const workers = 8
			var wg sync.WaitGroup
			stop := make(chan struct{})
			problems := make(chan error, workers)
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-stop:
							return
						default:
						}
						if err, panicked := callSafely(op); panicked {
							problems <- err
							return
						}
					}
				}()
			}
			time.Sleep(30 * time.Millisecond) // 让它先跑起来
			s.Close()
			close(stop)
			wg.Wait()
			close(problems)
			for p := range problems {
				t.Errorf("关闭的那一刻 %s panic 了: %v", name, p)
			}

			err, panicked := callSafely(op)
			if panicked {
				t.Fatalf("关闭之后 %s panic 了: %v", name, err)
			}
			if problem := closedOK(name, err); problem != nil {
				t.Fatalf("关闭之后 %s %v", name, problem)
			}
		})
	}
}

// TestCloseWaitsForInFlightRead 关库要等正在进行的读取返回,而不是读到一半就把库关了。
// 接缝 afterReadView 把一次 GetTask 卡在「读事务已结束、还没返回」上:这期间 Close 不该返回;读取一返回,Close 才返回。
func TestCloseWaitsForInFlightRead(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.SaveTask(StoredTask{Request: proto.TaskRequest{TaskID: "c1", Type: proto.TaskPowerShell, AgentID: "a", Payload: []byte(`{"command":"Get-Date"}`), Timeout: 30}, Status: StatusPending}); err != nil {
		t.Fatal(err)
	}
	inRead, release := make(chan struct{}), make(chan struct{})
	afterReadView = func() {
		close(inRead)
		<-release
	}
	t.Cleanup(func() { afterReadView = nil })

	readDone := make(chan error, 1)
	go func() {
		_, err := s.GetTask("c1")
		readDone <- err
	}()
	<-inRead

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("读取还没返回,Close 不该先返回(实际返回了: %v)——库在读到一半时被关掉", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	if err := <-readDone; err != nil {
		t.Fatalf("关库等着的时候这一次读取应照常完成,实际 %v", err)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("读取返回之后 Close 应正常返回,实际 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("读取返回之后 Close 应随之返回,实际一直不返回")
	}
	// 库关了:之后的读取优雅回空
	if got, err := s.GetTask("c1"); got != nil || err != nil {
		t.Fatalf("关闭之后再读应优雅回空,实际 %+v (err=%v)", got, err)
	}
}

// TestStoreOperationsAfterCloseReportClosed 不带并发的行为锁定:关闭之后哪些方法报错、哪些回空值。
func TestStoreOperationsAfterCloseReportClosed(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for name, fn := range storeOps(s) {
		if problem := closedOK(name, fn()); problem != nil {
			t.Errorf("%s 关闭后%v", name, problem)
		}
	}
	if err := s.Close(); err != nil {
		t.Errorf("重复关闭应无事,实际 %v", err)
	}
	if got := opNames(); len(got) < 24 {
		t.Errorf("Store 的公开操作应在 24 个以上,实际登记了 %d 个——新加的方法要登记到 storeOps", len(got))
	}
}
