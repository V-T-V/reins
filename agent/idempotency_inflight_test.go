package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
// 修后:执行中的那一份在缓存里占着位,后来的一份等它的结果、回放。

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
	wc, got := resultsConn(t)
	defer resultQueue.drain()
	gate := &gateExecutor{release: make(chan struct{})}
	disp := executors.New()
	disp.Register(gate)
	a := NewAgent(Config{AgentID: "inflight-agent"}, disp)
	// 任务 ID 每次都要是新的:结果留在进程级的幂等缓存里(按任务 ID 取),固定的 ID 第二遍起命中缓存、任务根本不执行
	taskID := fmt.Sprintf("t-inflight-%d", time.Now().UnixNano())
	env := mustEnvelope(t, proto.TypeTaskRequest, proto.TaskRequest{TaskID: taskID, Type: "gate"})
	run := func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.runTask(context.Background(), wc, env)
		}()
		return done
	}

	done1 := run()
	waitFor(t, "第一份开始执行", func() bool { return gate.calls.Load() == 1 })
	done2 := run() // 同一条任务的第二份帧:第一份还停在闸门上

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
