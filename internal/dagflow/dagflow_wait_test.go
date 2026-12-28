package dagflow

import (
	"bytes"
	"context"
	"fmt"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

// 调度循环「等」的方式(2026-12-26 起):有节点在跑、又没有能启动的,就睡到下一个节点到终态再被叫醒。
// 此前是按 50µs 定时轮询——编排里只要有一个节点在跑,每秒醒几千遍把整张图扫一遍(Windows 实测:1.5 秒八千次堆分配、
// 占一个核的 3% ~ 7%,图越大越贵);取消收尾更糟:select 的两个分支都就绪,一半的次数不等就走,
// 在跑的节点收尾多久它就空转多久(实测一个核的 118%)。
// 下面两条用例数「调度循环扫了几遍图」(schedulePasses:包级计数器;包里的用例顺序跑,每条读的是自己这一段里的增量)。

// runInBackground 起一个 Run。等结果一律用 waitResult:调度循环要是丢了终态通知,Run 就永远不回来——
// 用例要报「没回来」,不是挂到 go test 超时。
func runInBackground(ctx context.Context, g *Graph) <-chan *Result {
	done := make(chan *Result, 1)
	go func() { done <- g.Run(ctx) }()
	return done
}

func waitResult(t *testing.T, done <-chan *Result) *Result {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("Run 10 秒没回来(节点的终态没叫醒调度循环?)")
		return nil
	}
}

// TestTheSchedulerDoesNotRescanWhileANodeIsRunning 图里没有任何变化的 400ms 里,调度循环一遍都不该扫。
// 修前:这段时间里扫了几千遍(定时轮询)。
func TestTheSchedulerDoesNotRescanWhileANodeIsRunning(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	g := &Graph{MaxConcurrency: 1, Nodes: []Node{
		{ID: "slow", Action: func(context.Context) error {
			close(started)
			<-release
			return nil
		}},
		{ID: "after", Deps: []string{"slow"}, Action: ok()},
	}}
	done := runInBackground(context.Background(), g)
	<-started
	time.Sleep(100 * time.Millisecond) // 启动 slow 之后那一遍落定
	before := schedulePasses.Load()
	time.Sleep(400 * time.Millisecond) // 这段时间里没有任何节点到终态
	during := schedulePasses.Load() - before
	close(release)
	res := waitResult(t, done)
	if !res.Success() {
		t.Fatalf("应全部成功: %+v", res)
	}
	assertSeq(t, res.StartOrder, []string{"slow", "after"})
	if during > 1 {
		t.Fatalf("没有节点到终态的 400ms 里,调度循环扫了 %d 遍图(应当一遍都不扫)", during)
	}
}

// TestCancellingDoesNotSpinWhileRunningNodesWindDown 取消之后在跑的节点要慢慢收尾(500ms):
// 这段时间里调度循环只能等。修前:select 里「已取消」和「50µs 到了」都就绪,随机挑一个,一半的次数立刻回来再扫一遍。
func TestCancellingDoesNotSpinWhileRunningNodesWindDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	g := &Graph{MaxConcurrency: 1, Nodes: []Node{
		{ID: "slow", Action: func(c context.Context) error {
			close(started)
			<-c.Done()
			time.Sleep(500 * time.Millisecond) // 感知到取消之后收尾还要 500ms
			return c.Err()
		}},
		{ID: "after", Deps: []string{"slow"}, Action: func(context.Context) error {
			t.Error("取消之后 after 不该启动")
			return nil
		}},
	}}
	done := runInBackground(ctx, g)
	<-started
	time.Sleep(100 * time.Millisecond)
	before := schedulePasses.Load()
	cancel()
	res := waitResult(t, done)
	during := schedulePasses.Load() - before
	if res.Nodes[findRes(t, res, "slow")].Status != StatusFailed {
		t.Fatalf("slow 感知取消后以失败收尾: %+v", res.Nodes)
	}
	if res.Nodes[findRes(t, res, "after")].Status != StatusSkipped {
		t.Fatalf("取消后未启动的 after 应 skipped: %+v", res.Nodes)
	}
	if during > 3 {
		t.Fatalf("取消后在跑的节点收尾的 500ms 里,调度循环扫了 %d 遍图(只该有「发现取消」「节点收尾」两遍)", during)
	}
}

// TestEveryFinishWakesTheScheduler 每一步都靠上一个节点的终态把调度循环叫醒:
// 300 个节点的串行链、60 个节点扇入(并发 8)。
func TestEveryFinishWakesTheScheduler(t *testing.T) {
	chain := make([]Node, 0, 300)
	want := make([]string, 0, 300)
	for i := 0; i < 300; i++ {
		id := fmt.Sprintf("n%03d", i)
		n := Node{ID: id, Action: ok()}
		if i > 0 {
			n.Deps = []string{fmt.Sprintf("n%03d", i-1)}
		}
		chain = append(chain, n)
		want = append(want, id)
	}
	res := waitResult(t, runInBackground(context.Background(), &Graph{Nodes: chain}))
	if !res.Success() {
		t.Fatalf("300 节点串行链应全部成功: %+v", res)
	}
	assertSeq(t, res.StartOrder, want)

	fan := make([]Node, 0, 61)
	leaves := make([]string, 0, 60)
	for i := 0; i < 60; i++ {
		id := fmt.Sprintf("leaf%02d", i)
		leaves = append(leaves, id)
		fan = append(fan, Node{ID: id, Action: func(context.Context) error {
			time.Sleep(time.Millisecond)
			return nil
		}})
	}
	fan = append(fan, Node{ID: "join", Deps: leaves, Action: ok()})
	res = waitResult(t, runInBackground(context.Background(), &Graph{MaxConcurrency: 8, Nodes: fan}))
	if !res.Success() {
		t.Fatalf("扇入应全部成功: %+v", res)
	}
	if got := res.StartOrder; got[0] == "join" || got[len(got)-1] != "join" || len(got) != 61 {
		t.Fatalf("汇聚点必须最后启动: %v", got)
	}
}

// runGoroutines 现在有多少个 goroutine 还在 Run 起的 Action 里(按栈里有没有 Run 的闭包认;不看全进程的 goroutine 数——
// 那个数会跟着运行时自己起的后台 goroutine 涨落)。
func runGoroutines() int {
	var buf bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&buf, 1) // debug=1:每个 goroutine 一整段栈
	return strings.Count(buf.String(), "dagflow.(*Graph).Run.func")
}

// TestNotifyingDoesNotKeepAFinishedActionAround 终态通知不许阻塞:最后一拨节点几乎同时到终态时,
// Run 返回之后不能还留着卡在「发通知」上的 Action goroutine。
func TestNotifyingDoesNotKeepAFinishedActionAround(t *testing.T) {
	chain := func(n int) []Node {
		ns := make([]Node, 0, n)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("c%03d", i)
			node := Node{ID: id, Action: ok()}
			if i > 0 {
				node.Deps = []string{fmt.Sprintf("c%03d", i-1)}
			}
			ns = append(ns, node)
		}
		return ns
	}
	settled := func() bool {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if runGoroutines() == 0 {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return false
	}
	waitResult(t, runInBackground(context.Background(), &Graph{Nodes: chain(50)}))
	if !settled() {
		t.Fatalf("Run 结束 3 秒后还剩 %d 个 Action 的 goroutine 没退出", runGoroutines())
	}
	for round := 0; round < 5; round++ {
		burst := make([]Node, 0, 16)
		for i := 0; i < 16; i++ {
			burst = append(burst, Node{ID: fmt.Sprintf("b%02d", i), Action: func(context.Context) error {
				time.Sleep(5 * time.Millisecond) // 16 个几乎同时到终态
				return nil
			}})
		}
		res := waitResult(t, runInBackground(context.Background(), &Graph{MaxConcurrency: 16, Nodes: burst}))
		if !res.Success() {
			t.Fatalf("第 %d 轮应全部成功: %+v", round, res)
		}
		if !settled() {
			t.Fatalf("第 %d 轮:Run 结束 3 秒后还剩 %d 个 Action 的 goroutine 没退出(终态通知把 Action 卡住了?)", round, runGoroutines())
		}
	}
}
