package main

// 隧道在 Agent 这头断了要告诉 Relay(Agent 侧,第五轮第二十一批)。
//
// 修前 Agent 只在本机把会话关掉:远端把连接关了、或者写远端失败,Relay 都不知道——它那边的会话还在,
// 轮询流一直挂着(轮询流自己让会话一直算「有人在读」,空闲清扫也不会清),之后往这条隧道 POST 数据照样回 sent:true。

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// closeLog 接住 TunnelManager 发出的 tunnel_close。
type closeLog struct {
	mu  sync.Mutex
	all []proto.TunnelClose
}

func (l *closeLog) snapshot() []proto.TunnelClose {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]proto.TunnelClose(nil), l.all...)
}

func captureCloses(t *testing.T) *closeLog {
	t.Helper()
	l := &closeLog{}
	old := swapTunnelCloseCb(func(c proto.TunnelClose) {
		l.mu.Lock()
		l.all = append(l.all, c)
		l.mu.Unlock()
	})
	t.Cleanup(func() { swapTunnelCloseCb(old) })
	return l
}

// waitCloses 等到 n 个关闭通知。
func waitCloses(t *testing.T, l *closeLog, n int) []proto.TunnelClose {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := l.snapshot()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("应有 %d 个 tunnel_close,实际 %+v", n, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// assertCloses 关闭通知应正好是指定的这些(隧道与原因逐个对上)。
func assertCloses(t *testing.T, l *closeLog, want ...proto.TunnelClose) {
	t.Helper()
	got := l.snapshot()
	if len(got) != len(want) {
		t.Fatalf("tunnel_close 应正好 %d 个,实际 %+v", len(want), got)
	}
	for i := range want {
		if got[i].TunnelID != want[i].TunnelID || got[i].Reason != want[i].Reason {
			t.Fatalf("第 %d 个 tunnel_close 应是 %+v,实际 %+v", i, want[i], got[i])
		}
	}
}

// openReadyTunnel 开一条隧道等到 ready,返回测试这一头的连接。
func openReadyTunnel(t *testing.T, tm *TunnelManager, readies *readyLog, d *scriptedDial, id string) net.Conn {
	t.Helper()
	done := openAsync(tm, tunnelOpen(id, "svc:22"), nil)
	waitDials(t, d, 1)
	d.release("svc:22")
	waitReadies(t, readies, 1)
	r, _ := readies.get(0)
	if !r.Accepted {
		t.Fatalf("隧道应被接受,实际 %+v", r)
	}
	peer := waitPeer(t, d, "开好的隧道")
	waitDone(t, "开隧道的处理", done)
	return peer
}

// failWrite 包在拨出来的连接上:读照常,写一律失败。
type failWrite struct{ net.Conn }

func (c *failWrite) Write(p []byte) (int, error) { return 0, errors.New("write: broken pipe") }

// TestRemoteClosingTheTunnelTellsTheRelay 远端把连接关了:Agent 关掉会话,并告诉 Relay(原因 eof)。
//
// 修前:只关本机的会话,Relay 不知道。
func TestRemoteClosingTheTunnelTellsTheRelay(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	closes := captureCloses(t)
	d := newScriptedDial(t, tm)
	peer := openReadyTunnel(t, tm, readies, d, "t-eof")

	peer.Close()
	got := waitCloses(t, closes, 1)
	if got[0].TunnelID != "t-eof" || got[0].Reason != "eof" {
		t.Fatalf("远端关了:应发 t-eof 的 tunnel_close(原因 eof),实际 %+v", got[0])
	}
	if tm.has("t-eof") {
		t.Error("远端关了之后会话应没了")
	}
	assertCloses(t, closes, proto.TunnelClose{TunnelID: "t-eof", Reason: "eof"})
}

// TestWriteFailureTellsTheRelay 往远端写失败:Agent 关掉会话,并告诉 Relay(原因 error)。
//
// 修前:只关本机的会话,Relay 不知道。
func TestWriteFailureTellsTheRelay(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	closes := captureCloses(t)
	d := newScriptedDial(t, tm)
	d.wrap = func(c net.Conn) net.Conn { return &failWrite{Conn: c} }
	peer := openReadyTunnel(t, tm, readies, d, "t-werr")

	sent := sendData(tm, "t-werr", []byte("x"))
	waitDone(t, "HandleData", sent)
	got := waitCloses(t, closes, 1)
	if got[0].TunnelID != "t-werr" || got[0].Reason != "error" {
		t.Fatalf("写远端失败:应发 t-werr 的 tunnel_close(原因 error),实际 %+v", got[0])
	}
	if tm.has("t-werr") {
		t.Error("写远端失败之后会话应没了")
	}
	assertPeerClosed(t, "写远端失败的隧道", peer)
	assertCloses(t, closes, proto.TunnelClose{TunnelID: "t-werr", Reason: "error"})
}

// TestCloseRequestedByTheRelayIsNotEchoed Relay 让 Agent 关隧道(控制台调了 close / 空闲超时 / Relay 放弃等待):
// Relay 自己已经把会话清了,Agent 不回声;之后上一条的读 goroutine 退出,也不算一次新的关闭。
func TestCloseRequestedByTheRelayIsNotEchoed(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	closes := captureCloses(t)
	d := newScriptedDial(t, tm)
	peer := openReadyTunnel(t, tm, readies, d, "t-remote")

	tm.Close("t-remote", "remote closed: idle")
	assertPeerClosed(t, "Relay 让关的隧道", peer)
	time.Sleep(200 * time.Millisecond)
	assertCloses(t, closes)
}

// TestConnectionLossSendsNoClose 连接断了:会话都关掉,但没有什么可通知的(连接已经没了)。
func TestConnectionLossSendsNoClose(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	closes := captureCloses(t)
	d := newScriptedDial(t, tm)
	peer := openReadyTunnel(t, tm, readies, d, "t-lost")

	tm.CloseAll()
	assertPeerClosed(t, "断线时关掉的隧道", peer)
	time.Sleep(200 * time.Millisecond)
	assertCloses(t, closes)
}

// TestTellingTheRelayDoesNotHoldUpTheCaller 发 tunnel_close 不拖住调用方:写远端失败那一支跑在 recvLoop 里,
// 而「写给 Relay」在 Relay 不读的时候要等到超时才回——同步发的话读循环就跟着卡住。
func TestTellingTheRelayDoesNotHoldUpTheCaller(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	old := swapTunnelCloseCb(func(proto.TunnelClose) { <-gate }) // 模拟一次写不出去的通知:一直等到放行
	t.Cleanup(func() { release(); swapTunnelCloseCb(old) })
	d := newScriptedDial(t, tm)
	d.wrap = func(c net.Conn) net.Conn { return &failWrite{Conn: c} }
	openReadyTunnel(t, tm, readies, d, "t-slow")

	sent := sendData(tm, "t-slow", []byte("x"))
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Fatal("通知 Relay 不该拖住调用方(写远端失败这一支跑在 recvLoop 里)")
	}
	release()
}
