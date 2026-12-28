package main

// 隧道会话的登记(Agent 侧,第五轮第五批)。

import (
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// listenOnce 起一个本地监听当隧道的目标,返回它的地址和「已接受的连接」。
func listenOnce(t *testing.T) (string, <-chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	return ln.Addr().String(), accepted
}

// readyLog 接住 TunnelManager 发出的 ready;hook 在每次发 ready 时被调(测试在这里制造「ready 刚发出去就……」的时刻)。
type readyLog struct {
	mu  sync.Mutex
	all []proto.TunnelReady
}

func (l *readyLog) get(i int) (proto.TunnelReady, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i >= len(l.all) {
		return proto.TunnelReady{}, false
	}
	return l.all[i], true
}

func captureReadies(t *testing.T, hook func(proto.TunnelReady)) *readyLog {
	t.Helper()
	l := &readyLog{}
	old := swapTunnelReadyCb(func(r proto.TunnelReady) {
		l.mu.Lock()
		l.all = append(l.all, r)
		l.mu.Unlock()
		if hook != nil {
			hook(r)
		}
	})
	t.Cleanup(func() { swapTunnelReadyCb(old) })
	return l
}

func newTunnelManager(t *testing.T) *TunnelManager {
	t.Helper()
	tm := &TunnelManager{tunnels: map[string]*tunnelSession{}}
	t.Cleanup(tm.CloseAll)
	return tm
}

// TestTunnelManagerRefusesATunnelIDAlreadyInUse 同一个 tunnel_id 开第二次:拒绝(Accepted=false),不再拨连接、不顶掉第一条会话。
//
// 修前:第二次照常拨号、回 Accepted=true,并把第一条会话从表里顶掉——第一条连接从此没人管(泄漏),两个连接共用一个 ID 收数据。
//
// 第二次 open 当场被拒;第一次的 ready 要等拨号完成(拨号在自己的协程里,见 tunnel_dial_test.go)。
// 等第一次拨完、会话登记上之后才开第二次:这时候挡住第二次的是「ID 上已有会话」这条检查
// (第一次还在拨号时挡住它的是另一条,见 TestSecondOpenWithTheSameIDIsRefusedWhileTheFirstIsStillDialing)。
func TestTunnelManagerRefusesATunnelIDAlreadyInUse(t *testing.T) {
	addr, accepted := listenOnce(t)
	readies := captureReadies(t, nil)
	tm := newTunnelManager(t)
	open := proto.TunnelOpen{TunnelID: "t-dup", Network: "tcp", Target: addr}
	tm.HandleOpen(open, func([]byte) error { return nil })
	waitReadies(t, readies, 1)
	first, _ := readies.get(0)
	if !first.Accepted {
		t.Fatalf("第一次 open 应被接受,实际 %+v", first)
	}
	tm.HandleOpen(open, func([]byte) error { return nil })
	second, ok := readies.get(1)
	if !ok {
		t.Fatalf("ID 上已有会话:第二次 open 应当场被拒,实际只收到 %+v", readies.snapshot())
	}
	if second.Accepted {
		t.Fatalf("tunnel_id 已在使用:第二次 open 应被拒绝,实际 %+v", second)
	}
	if !strings.Contains(second.Reason, "已在使用") {
		t.Errorf("拒绝的原因应说明 ID 已在使用,实际 %q", second.Reason)
	}
	tm.mu.Lock()
	n := len(tm.tunnels)
	tm.mu.Unlock()
	if n != 1 {
		t.Errorf("会话表里应只有一条,实际 %d 条", n)
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("第一次 open 应拨一条连接")
	}
	select {
	case c := <-accepted:
		_ = c.Close()
		t.Fatal("被拒绝的第二次 open 不该再拨连接")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestTunnelDataArrivingRightAfterReadyIsDelivered ready 刚发出去、数据帧就到了(控制台在 open 返回之后立刻发数据):
// 数据要写到远端。
//
// 修前:会话是在发 ready 之后才登记的——这个窗口里到的帧按「隧道不存在」丢弃;对「客户端先说话」的协议,
// 第一个请求就这么没了。
func TestTunnelDataArrivingRightAfterReadyIsDelivered(t *testing.T) {
	addr, accepted := listenOnce(t)
	tm := newTunnelManager(t)
	captureReadies(t, func(proto.TunnelReady) {
		// ready 发出去的那一刻同步投一帧——就是控制台「一拿到 ready 就发数据」最早可能的时刻
		tm.HandleData("t-early", []byte("right-after-ready"))
	})
	tm.HandleOpen(proto.TunnelOpen{TunnelID: "t-early", Network: "tcp", Target: addr}, func([]byte) error { return nil })

	var remote net.Conn
	select {
	case remote = <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("open 之后应拨一条连接")
	}
	_ = remote.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, len("right-after-ready"))
	if _, err := io.ReadFull(remote, buf); err != nil || string(buf) != "right-after-ready" {
		t.Fatalf("ready 之后立刻到的数据应写到远端,实际 %q (err=%v)", buf, err)
	}

	// 关掉远端,等这条隧道自己的收尾(会话清掉、eof 的通知发出去)。不等的话,通知会落进下一条用例的记录里——
	// 它是在读协程里发的,比这条用例结束晚一步(稳定性 30 遍里抓到 3 次)。
	closes := captureCloses(t)
	remote.Close()
	got := waitCloses(t, closes, 1)
	if len(got) != 1 || got[0].TunnelID != "t-early" || got[0].Reason != "eof" {
		t.Fatalf("远端关了应发 t-early 的 tunnel_close(原因 eof),实际 %+v", got)
	}
	if tm.has("t-early") {
		t.Fatal("远端关了之后会话应没了")
	}
}

// TestTunnelManagerAddRefusesASecondSessionWithTheSameID add 是「并发两次 open 都过了拨号前检查」时的兜底:
// 同一个 tunnel_id 的第二个会话被拒绝,原来那条不被顶掉;登记时给它配好 cancel。
//
// 直接调 add:这个窗口夹在「拨号前的检查」和「登记」之间,中间是一次真拨号,从 HandleOpen 外面没法确定地卡住它
// (变异实验:去掉 add 里的检查,只走 HandleOpen 的用例照样绿)。
func TestTunnelManagerAddRefusesASecondSessionWithTheSameID(t *testing.T) {
	tm := newTunnelManager(t)
	a, aPeer := net.Pipe()
	b, bPeer := net.Pipe()
	t.Cleanup(func() { a.Close(); aPeer.Close(); b.Close(); bPeer.Close() })
	first := &tunnelSession{id: "t-race", conn: a}
	second := &tunnelSession{id: "t-race", conn: b}
	if !tm.add(first) {
		t.Fatal("第一个会话应登记成功")
	}
	if tm.add(second) {
		t.Error("同一个 tunnel_id 的第二个会话应被拒绝")
	}
	tm.mu.Lock()
	got := tm.tunnels["t-race"]
	tm.mu.Unlock()
	if got != first {
		t.Errorf("表里的会话应还是第一个,实际 %p", got)
	}
	if first.cancel == nil {
		t.Error("登记时应给会话配上 cancel")
	}
}
