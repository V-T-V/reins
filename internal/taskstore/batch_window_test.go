package taskstore

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/V-T-V/reins/proto"
)

// 2027-01-02 下一轮第四批:任务存储写路径的等待与合并。数在 batch_window_bench_test.go;这里钉住窗口的取值与接线,
// 以及并发新建遇到重复任务号时的最终状态。

// TestStoreBatchWindowIsShort bbolt 的合并窗口(MaxBatchDelay)默认 10 ms:走 Batch 的写,头一个调用要等满窗口才开始提交。
// 没有并发可以合并时这 10 ms 是白等的——状态更新 / 投递占位 / 结果落盘都走 Batch,一个任务的生命周期至少三次。
// 修前存储用的是默认值:孤立的一次状态更新约 14 ms,其中 10 ms 是干等。这里把上限钉住:窗口回到毫秒级以上就报。
func TestStoreBatchWindowIsShort(t *testing.T) {
	const maxWindow = time.Millisecond
	s, err := OpenStore(filepath.Join(t.TempDir(), "window.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	defer s.Close()
	if s.db.MaxBatchDelay != batchWindow || batchWindow <= 0 || batchWindow > maxWindow {
		t.Fatalf("合并窗口该是 %v 以内的一个正数(存的是 %v,常量 %v):回到毫秒级以上,孤立的一次写就白等那么久;设成 0,并发的新建就凑不进同一批",
			maxWindow, s.db.MaxBatchDelay, batchWindow)
	}
}

// TestConcurrentCreatesShareOneTransaction 并发新建合并进了同一个事务:窗口临时拉到 2 秒,16 个协程的新建都进了
// 同一批之后才提交——它们的事务函数拿到的是同一个 *bolt.Tx。修前 CreateTask 走 Update:16 个调用 16 个事务、16 次提交。
func TestConcurrentCreatesShareOneTransaction(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "share.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	defer s.Close()
	s.db.MaxBatchDelay = 2 * time.Second // 只在这个测试里:让所有调用都进同一批再提交
	var mu sync.Mutex
	first := map[string]*bolt.Tx{}
	inCreateTaskTx = func(id string, tx *bolt.Tx) {
		mu.Lock()
		defer mu.Unlock()
		if _, seen := first[id]; !seen {
			first[id] = tx // 只记第一次:整批事务退回重跑时事务会换一个
		}
	}
	defer func() { inCreateTaskTx = nil }()
	const n = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if err := s.CreateTask(benchTask(i, "a")); err != nil {
				t.Errorf("新建 bench-%d: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if len(first) != n {
		t.Fatalf("该有 %d 条记录经过事务函数,实际 %d 条", n, len(first))
	}
	distinct := map[*bolt.Tx]bool{}
	for _, tx := range first {
		distinct[tx] = true
	}
	if len(distinct) != 1 {
		t.Fatalf("%d 个协程的新建用了 %d 个事务——走 Batch 该合并成一次提交", n, len(distinct))
	}
}

// TestCreateTaskGoesThroughTheBatchPath 新建任务记录经 bbolt 的 Batch 提交(与其余写路径一样):并发新建才能凑进
// 同一次提交——批量下发是每个目标一个协程,几百个目标同时建记录,各提交一次就是几百次 fsync 排队(修前是 Update,不合并)。
// 读源码钉住接线。
func TestCreateTaskGoesThroughTheBatchPath(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "store.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 store.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, decl := range file.Decls {
		f, ok := decl.(*ast.FuncDecl)
		if !ok || f.Name.Name != "CreateTask" || f.Recv == nil || len(f.Recv.List) != 1 || f.Body == nil {
			continue
		}
		if star, ok := f.Recv.List[0].Type.(*ast.StarExpr); ok {
			if id, ok := star.X.(*ast.Ident); ok && id.Name == "Store" {
				fn = f
			}
		}
	}
	if fn == nil {
		t.Fatal("没找到 (*Store).CreateTask")
	}
	batch, update := 0, 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			switch sel.Sel.Name {
			case "Batch":
				batch++
			case "Update":
				update++
			}
		}
		return true
	})
	if batch != 1 || update != 0 {
		t.Fatalf("CreateTask 该经 s.db.Batch 提交(并发新建才能合并):Batch %d 次、Update %d 次", batch, update)
	}
}

// TestConcurrentCreateTaskWithDuplicateIDsStaysExact 并发新建、任务号有重复(批量重试时同一个目标再来一遍就是重复):
// 走 Batch 时同一个事务里前一条刚写的记录后一条看得见,后来者报「已存在」,整批事务退回、其余的重跑——最终每个任务号
// 恰好一份记录,每次调用的结果不是成功就是 ErrTaskExists。
func TestConcurrentCreateTaskWithDuplicateIDsStaysExact(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "dup.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	defer s.Close()
	const unique, tries = 200, 3
	const total = unique * tries
	results := make([]error, total)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = s.CreateTask(StoredTask{Request: proto.TaskRequest{
				TaskID: fmt.Sprintf("dup-%d", i%unique), Type: proto.TaskPowerShell, AgentID: "a1",
			}, Status: StatusPending})
		}(i)
	}
	close(start)
	wg.Wait()
	created, exists := 0, 0
	for i, err := range results {
		switch {
		case err == nil:
			created++
		case errors.Is(err, ErrTaskExists):
			exists++
		default:
			t.Fatalf("第 %d 次调用(任务号 dup-%d)报了别的错: %v", i, i%unique, err)
		}
	}
	if created != unique || exists != total-unique {
		t.Fatalf("该是 %d 次成功、%d 次「已存在」,实际 %d / %d", unique, total-unique, created, exists)
	}
	got, err := s.ListTasksQuery(TaskQuery{Limit: total + 10})
	if err != nil {
		t.Fatalf("列任务: %v", err)
	}
	if len(got) != unique {
		t.Fatalf("该留下 %d 份记录,实际 %d 份", unique, len(got))
	}
}
