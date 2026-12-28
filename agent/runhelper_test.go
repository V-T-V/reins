package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/executors"
)

// startAgentRun 在自己的协程里跑 Agent 的主循环,并登记收尾:用例结束的时候取消它,等它真的退出了才算完。
//
// 不等它退出的话,连接收尾的那几步(换回隧道回调、CloseAll 全局的 shell / 传输会话)会晚一步落在后面的用例身上。
// 门禁的全量测试里撞到过一次(2026-12-26):上一条用例的收尾把 TestRemoteClosingTheTunnelTellsTheRelay 刚装上的
// ready 回调冲掉了,它等 ready 等满 5 秒;把这个场景单独摆出来(上一条取消就走、这一条 2 毫秒后开隧道),8 次里 8 次都丢。
// 起主循环的用例一律走这里;要临时改全局变量的,把还原登记在调用它之前(t.Cleanup 后登记的先跑:先等主循环退出,再还原)。
func startAgentRun(t *testing.T, ctx context.Context, cancel context.CancelFunc, run func(context.Context) error) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("用例都结束了,它起的 Agent 主循环 10 秒后还没退出(上下文已经取消)")
		}
	})
}

// TestStartedAgentRunHasExitedWhenTheTestEnds 用了 startAgentRun 的用例返回时,它起的主循环已经退出——
// 收尾先取消、再等到它退出。(主循环在取消之后故意再磨蹭 30 毫秒:不等的写法这时一定还没退。)
func TestStartedAgentRunHasExitedWhenTheTestEnds(t *testing.T) {
	var exited atomic.Bool
	t.Run("起了主循环的用例", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		startAgentRun(t, ctx, cancel, func(ctx context.Context) error {
			<-ctx.Done()
			time.Sleep(30 * time.Millisecond)
			exited.Store(true)
			return ctx.Err()
		})
	})
	if !exited.Load() {
		t.Fatal("子用例都返回了,它起的主循环还没退出——startAgentRun 的收尾没等到它退出(或者没取消)")
	}
}

// TestATunnelOpenedRightAfterAnAgentTestGetsItsReady 上一条用例跑过真的 Agent 主循环;它一结束,这一条装上自己的回调开隧道,
// ready 要收得到。修前(起主循环的用例取消之后不等它退出)连接收尾「换回隧道回调」落在这一条身上:8 次里 8 次丢。
func TestATunnelOpenedRightAfterAnAgentTestGetsItsReady(t *testing.T) {
	var cancel context.CancelFunc
	t.Run("起了主循环的用例", func(t *testing.T) {
		fr := newFakeRelay(t)
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		cancel = c
		a := NewAgent(Config{AgentID: "run-helper-agent", RelayURL: fr.wsURL, Heartbeat: 15 * time.Second}, executors.New())
		startAgentRun(t, ctx, c, a.Run) // 修前是 go func() { _ = a.Run(ctx) }() + 用例收尾才取消、不等它退出
		if id := fr.waitRegister(t, 5*time.Second); id != "run-helper-agent" {
			t.Fatalf("Relay 收到的 agentID 不符: %s", id)
		}
	})

	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	// 「上一条用例到这里才结束」:它的收尾(取消主循环、连接收尾换回回调)最晚这时候到——
	// 子用例返回时主循环早已退出(startAgentRun 等过),这一次取消什么都不做
	cancel()
	d := newScriptedDial(t, tm)
	_ = openAsync(tm, tunnelOpen("t-after", "svc:22"), nil)
	time.Sleep(2 * time.Millisecond) // 残留的收尾要落,就落在这 2 毫秒里
	d.release("svc:22")
	waitReadies(t, readies, 1)
	r, _ := readies.get(0)
	if r.TunnelID != "t-after" || !r.Accepted {
		t.Fatalf("应收到 t-after 的 ready(已接受),实际 %+v", r)
	}
}
