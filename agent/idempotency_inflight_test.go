package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/executors"
	"github.com/V-T-V/reins/proto"
)

// 幂等缓存只存已完成的结果(2027-01-01 Relay 架构优化·下一轮第四批;复盘 P0 ④)。
//
// 同一条任务的帧在它执行期间又来了一份(Relay 重投:断线重连后的上线补投、超时回收的重投),修前两份都查不到缓存
// (第一份还没执行完、结果没存)→ 各执行一遍:「加用户」这类任务就做了两次,结果也回去两份。
// 修后:执行中的那一份在缓存里占着位,后来的一份等它的结果、回放;等不到(第一份 panic 了 / 超过任务时限还没结束)
// 的按修前的做法自己执行。

// gateExecutor 执行时停在闸门上:放开之后成功返回,ctx 结束就按取消返回。calls 数执行过几次。
type gateExecutor struct {
	calls   atomic.Int64
	release chan struct{}
}

func (*gateExecutor) Type() string { return "gate" }
func (e *gateExecutor) Exec(ctx context.Context, _ []byte, _ executors.ProgressFunc) proto.TaskResult {
	e.calls.Add(1)
	select {
	case <-e.release:
		return proto.TaskResult{Success: true, Stdout: "ran once"}
	case <-ctx.Done():
		return proto.TaskResult{Success: false, Error: "executor: ctx done"}
	}
}

// panicOnceExecutor 第一段执行停在闸门上、放开之后 panic;之后的执行成功。calls 数执行过几次。
type panicOnceExecutor struct {
	calls   atomic.Int64
	release chan struct{}
}

func (*panicOnceExecutor) Type() string { return "panic_once" }
func (e *panicOnceExecutor) Exec(ctx context.Context, _ []byte, _ executors.ProgressFunc) proto.TaskResult {
	if e.calls.Add(1) == 1 {
		select {
		case <-e.release:
		case <-ctx.Done():
		}
		panic("boom: first run")
	}
	return proto.TaskResult{Success: true, Stdout: "second run"}
}

// resultsConn 一条真实 WebSocket 连接上的 wsConn(写端已启动):对端把收到的任务结果报出来。
func resultsConn(t *testing.T) (*wsConn, <-chan proto.TaskResult) {
	t.Helper()
	got := make(chan proto.TaskResult, 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		go func() {
			defer c.CloseNow()
			for {
				// 读循环不能用请求的 context:处理函数一返回它就取消了
				_, data, err := c.Read(context.Background())
				if err != nil {
					return
				}
				var env proto.Envelope
				var res proto.TaskResult
				if json.Unmarshal(data, &env) != nil || env.Type != proto.TypeTaskResult || env.Decode(&res) != nil {
					continue
				}
				got <- res
			}
		}()
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, wsURL(srv), nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil,无需关闭
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { c.CloseNow() })
	wc := newWSConn(c)
	wc.startWriter(ctx)
	return wc, got
}

// inflightAgent 一个只注册了 e 的 Agent 和一条对端收结果的连接。用例结束时把结果队列清掉。
func inflightAgent(t *testing.T, e executors.Executor) (*Agent, *wsConn, <-chan proto.TaskResult) {
	t.Helper()
	wc, got := resultsConn(t)
	disp := executors.New()
	disp.Register(e)
	t.Cleanup(func() { resultQueue.drain() })
	return NewAgent(Config{AgentID: "inflight-agent"}, disp), wc, got
}

// taskEnvelope 一条任务帧。任务 ID 每次都要是新的:结果留在进程级的幂等缓存里(按幂等键取,没带键的按任务 ID 取),
// 固定的 ID 第二遍起命中缓存、任务根本不执行。
func taskEnvelope(t *testing.T, taskType string, timeout int) (proto.Envelope, string) {
	t.Helper()
	taskID := fmt.Sprintf("t-inflight-%s-%d", taskType, time.Now().UnixNano())
	timeoutField := 0
	if timeout > 0 {
		timeoutField = timeout
	}
	return mustEnvelope(t, proto.TypeTaskRequest, proto.TaskRequest{TaskID: taskID, Type: taskType, Timeout: timeoutField}), taskID
}

// runFrame 在另一个协程里让 a 执行这一帧,返回它返回的信号。
func runFrame(a *Agent, wc *wsConn, env proto.Envelope) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.runTask(context.Background(), wc, env)
	}()
	return done
}

// waitFor 等到 cond 成立;限时到了还不成立就让用例失败。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等不到:%s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitRun 等 runTask 返回。
func waitRun(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s的 runTask 没有返回", what)
	}
}

// nextResult 收下一条任务结果。
func nextResult(t *testing.T, got <-chan proto.TaskResult, what string) proto.TaskResult {
	t.Helper()
	select {
	case res := <-got:
		return res
	case <-time.After(3 * time.Second):
		t.Fatalf("没收到%s的结果", what)
		return proto.TaskResult{}
	}
}

// TestASecondFrameOfARunningTaskWaitsForItsResultInsteadOfRunningAgain 第一份还在执行的时候同一条任务的帧又来了一份:
// 后来的一份不执行,等第一份的结果出来原样回放——执行器只被调用一次,两份拿到同一个结果。
//
// 修前:两份都查不到缓存,各执行一遍(执行器被调用两次)。
func TestASecondFrameOfARunningTaskWaitsForItsResultInsteadOfRunningAgain(t *testing.T) {
	gate := &gateExecutor{release: make(chan struct{})}
	a, wc, got := inflightAgent(t, gate)
	env, taskID := taskEnvelope(t, "gate", 0)

	done1 := runFrame(a, wc, env)
	waitFor(t, "第一份开始执行", func() bool { return gate.calls.Load() == 1 })
	done2 := runFrame(a, wc, env) // 同一条任务的第二份帧:第一份还停在闸门上

	// 闸门没放开,第一份没执行完:第二份不该执行
	time.Sleep(300 * time.Millisecond)
	if n := gate.calls.Load(); n != 1 {
		t.Fatalf("第一份还在执行,第二份帧不该再执行一遍:执行器被调用了 %d 次", n)
	}

	close(gate.release)
	waitRun(t, done1, "第一份")
	waitRun(t, done2, "第二份")
	if n := gate.calls.Load(); n != 1 {
		t.Fatalf("两份帧只该执行一次,实际 %d 次", n)
	}
	for i := 1; i <= 2; i++ {
		res := nextResult(t, got, fmt.Sprintf("第 %d 份帧", i))
		if res.TaskID != taskID || !res.Success || res.Stdout != "ran once" {
			t.Fatalf("第 %d 份帧拿到的结果不对(应是第一份执行出来的那一个): %+v", i, res)
		}
	}
}

// TestASecondFrameRunsItselfWhenTheFirstRunPanics 第一份 panic 了(失败不存):等它的那一份轮到自己执行。
// 两份的结果各是各的:一份是 panic 的失败,一份是第二遍的成功。
func TestASecondFrameRunsItselfWhenTheFirstRunPanics(t *testing.T) {
	first := &panicOnceExecutor{release: make(chan struct{})}
	a, wc, got := inflightAgent(t, first)
	env, taskID := taskEnvelope(t, "panic_once", 0)

	done1 := runFrame(a, wc, env)
	waitFor(t, "第一份开始执行", func() bool { return first.calls.Load() == 1 })
	done2 := runFrame(a, wc, env)
	// 第二份先走到「等」上再放开闸门:它回过 ACK 之后认领(300 毫秒足够)。不等的活第一份可能在第二份认领之前就 panic 完了,
	// 第二份拿到的就是「没有这一条」、自己执行——走的不是「等的那份被叫醒」这条路。
	time.Sleep(300 * time.Millisecond)
	if n := first.calls.Load(); n != 1 {
		t.Fatalf("第一份还在执行,第二份帧不该执行:执行器被调用了 %d 次", n)
	}
	close(first.release)
	waitRun(t, done1, "第一份")
	waitRun(t, done2, "第二份")
	if n := first.calls.Load(); n != 2 {
		t.Fatalf("第一份 panic 之后第二份该自己执行:执行器被调用 %d 次,期望 2", n)
	}
	// 两份结果谁先回去不定(第一份让出位子在它发结果之前),只看这两份里各有一个
	var sawPanic, sawSuccess bool
	for i := 1; i <= 2; i++ {
		res := nextResult(t, got, fmt.Sprintf("第 %d 份帧", i))
		if res.TaskID != taskID {
			t.Fatalf("第 %d 份帧的结果任务号不对: %+v", i, res)
		}
		switch {
		case res.Success && res.Stdout == "second run":
			sawSuccess = true
		case !res.Success && strings.Contains(res.Error, "panic"):
			sawPanic = true
		default:
			t.Fatalf("第 %d 份帧的结果不认识: %+v", i, res)
		}
	}
	if !sawPanic || !sawSuccess {
		t.Fatalf("该收到一份 panic 失败和一份成功,实际 panic=%v success=%v", sawPanic, sawSuccess)
	}
}

// TestASecondFrameRunsItselfWhenTheFirstRunOutlivesTheTaskTimeout 第一份超过任务时限还没结束(执行器不理会 ctx):
// 等的那一份按修前的做法自己执行,不比修前差。第二份帧的任务时限是 1 秒(两份帧的时限可以不一样——这里第一份给 3 秒,
// 让它活得比第二份的等待久)。
func TestASecondFrameRunsItselfWhenTheFirstRunOutlivesTheTaskTimeout(t *testing.T) {
	gate := &gateExecutor{release: make(chan struct{})}
	a, wc, got := inflightAgent(t, gate)
	env, taskID := taskEnvelope(t, "gate", 3)
	impatient := mustEnvelope(t, proto.TypeTaskRequest, proto.TaskRequest{TaskID: taskID, Type: "gate", Timeout: 1})

	done1 := runFrame(a, wc, env)
	waitFor(t, "第一份开始执行", func() bool { return gate.calls.Load() == 1 })
	started := time.Now()
	done2 := runFrame(a, wc, impatient)
	waitFor(t, "第二份等不到、自己执行", func() bool { return gate.calls.Load() == 2 })
	if waited := time.Since(started); waited < 900*time.Millisecond {
		t.Fatalf("第二份该等满任务时限(1 秒)才自己执行,实际 %.2f 秒", waited.Seconds())
	}
	close(gate.release)
	waitRun(t, done1, "第一份")
	waitRun(t, done2, "第二份")
	for i := 1; i <= 2; i++ {
		if res := nextResult(t, got, fmt.Sprintf("第 %d 份帧", i)); res.TaskID != taskID || !res.Success || res.Stdout != "ran once" {
			t.Fatalf("第 %d 份帧的结果不对: %+v", i, res)
		}
	}
}
