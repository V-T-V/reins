package main

// 隧道写远端不占读循环(Agent 侧,第五轮第二十二批)。
//
// 修前 HandleData 在读循环里同步往远端写:目标暂时不读的时候(内核发送缓冲满了),这一写要等到写超时才回——
// 最长 10 秒读循环一直卡在这儿,这个 Agent 上别的隧道、任务、文件传输全排在后面
// (真机上:往不读数据的目标灌 16MB,期间一条 echo 任务等了 10 秒多,对照 1 秒上下)。
//
// 现在:数据排进这条隧道自己的发送队列就返回,写远端由这条隧道的写协程做。队列按块数封顶、每块不超过 32KiB
// (8MiB),满了才在读循环里等——没有流控的时候这就是背压;写协程那一头一块数据写超时就关掉隧道,这里的等待跟着结束。

import (
	"bytes"
	"io"
	"net"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// closesFor 记录里属于这条隧道的关闭通知(别的用例的隧道晚一步发来的通知不算在内)。
func closesFor(l *closeLog, id string) []proto.TunnelClose {
	var out []proto.TunnelClose
	for _, c := range l.snapshot() {
		if c.TunnelID == id {
			out = append(out, c)
		}
	}
	return out
}

// waitClosesFor 等到属于这条隧道的关闭通知有 n 个。
func waitClosesFor(t *testing.T, l *closeLog, id string, n int) []proto.TunnelClose {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := closesFor(l, id)
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("应有 %d 个 %s 的 tunnel_close,实际 %+v", n, id, l.snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// shortenWriteTimeout 把「一块数据写多久算失败」调短,测试结束时换回去。
func shortenWriteTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := tunnelWriteTimeout
	tunnelWriteTimeout = d
	t.Cleanup(func() { tunnelWriteTimeout = old })
}

// returnedWithin 信号在 d 之内来了没有。
func returnedWithin(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// openUDPTunnel 开一条 UDP 隧道等到 ready,返回测试这一头的连接。
func openUDPTunnel(t *testing.T, tm *TunnelManager, readies *readyLog, d *scriptedDial, id string) net.Conn {
	t.Helper()
	done := openAsync(tm, proto.TunnelOpen{TunnelID: id, Network: "udp", Target: "svc:53"}, nil)
	waitDials(t, d, 1)
	d.release("svc:53")
	waitReadies(t, readies, 1)
	r, _ := readies.get(0)
	if !r.Accepted {
		t.Fatalf("隧道应被接受,实际 %+v", r)
	}
	peer := waitPeer(t, d, "开好的 UDP 隧道")
	waitDone(t, "开隧道的处理", done)
	return peer
}

// TestStalledTargetDoesNotHoldUpTheReader 远端不读数据:发来的数据排进队列就返回,调用方(读循环)不被拖住;
// 隧道先留着——远端只是暂时没读。修前第一帧就卡在写远端上,直到写超时。
func TestStalledTargetDoesNotHoldUpTheReader(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	closes := captureCloses(t)
	d := newScriptedDial(t, tm)
	shortenWriteTimeout(t, 5*time.Second) // 比这一批发完要久得多:这期间隧道不该被关
	peer := openReadyTunnel(t, tm, readies, d, "t-stall")
	defer peer.Close()
	chunk := bytes.Repeat([]byte("x"), tunnelSendPiece)
	for i := 1; i <= tunnelSendQueue-2; i++ {
		done := sendData(tm, "t-stall", chunk)
		if !returnedWithin(done, 2*time.Second) {
			t.Fatalf("第 %d 帧:远端没读,数据也该排进队列马上返回(队列 %d 块还没满),实际卡住——读循环被拖住了", i, tunnelSendQueue)
		}
	}
	if !tm.has("t-stall") {
		t.Fatal("远端只是暂时没读,隧道不该被关")
	}
	if got := closesFor(closes, "t-stall"); len(got) != 0 {
		t.Fatalf("这会儿还不该告诉 Relay 隧道关了,实际 %+v", got)
	}
}

// TestDataReachesTheTargetInOrderAndWhole 排队之后远端收到的字节流和发来的一模一样(顺序、内容都不变);
// 一帧 100KiB 超过一块,切开排队也不改变字节流。
func TestDataReachesTheTargetInOrderAndWhole(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	peer := openReadyTunnel(t, tm, readies, d, "t-order")

	var frames [][]byte
	var want bytes.Buffer
	for i := 0; i < 400; i++ {
		n := 1000 + i*3 // 大小不一
		if i == 200 {
			n = 100 * 1024
		}
		frame := bytes.Repeat([]byte{byte(i)}, n)
		frames = append(frames, frame)
		want.Write(frame)
	}
	// 远端一直读,读到发来的那么多字节为止(读到 == 写协程已经把队列排空)
	var got bytes.Buffer
	readDone := make(chan error, 1)
	go func() {
		_, err := io.CopyN(&got, peer, int64(want.Len()))
		readDone <- err
	}()
	for i, frame := range frames {
		done := sendData(tm, "t-order", frame)
		if !returnedWithin(done, 10*time.Second) {
			t.Fatalf("第 %d 帧一直没排进队列(远端在读,队列不该满)", i+1)
		}
	}
	_ = peer.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := <-readDone; err != nil {
		t.Fatalf("远端读取出错: %v", err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("远端收到的字节流和发来的不一样:长度 %d / %d", got.Len(), want.Len())
	}
}

// TestFullQueueWaitsForTheTargetToRead 队列满了,HandleData 才等——等远端读走一块。没有流控的时候这就是背压:
// 不然再多的数据只会把 Agent 的内存吃光。等的过程中隧道被关(Relay 让关 / 远端出事),等待立刻结束。
func TestFullQueueWaitsForTheTargetToRead(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	closes := captureCloses(t)
	d := newScriptedDial(t, tm)
	shortenWriteTimeout(t, time.Minute) // 这条用例里写超时不该抢在前面
	peer := openReadyTunnel(t, tm, readies, d, "t-full")
	defer peer.Close()
	chunk := bytes.Repeat([]byte("x"), tunnelSendPiece)
	// 写协程手里始终拿着一块(正卡在写上),所以攒到第 tunnelSendQueue+1 块队列才满
	for i := 1; i <= tunnelSendQueue+1; i++ {
		done := sendData(tm, "t-full", chunk)
		if !returnedWithin(done, 2*time.Second) {
			t.Fatalf("第 %d 帧(队列还没满)不该等", i)
		}
	}
	extra := sendData(tm, "t-full", chunk)
	if returnedWithin(extra, 300*time.Millisecond) {
		t.Fatal("队列满了,再来的数据应该等:不该悄悄丢,也不该越攒越多")
	}
	// 远端读走一块:队列腾出位置,等着的那帧排进去、返回
	buf := make([]byte, tunnelSendPiece)
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(peer, buf); err != nil {
		t.Fatalf("远端读一块: %v", err)
	}
	if !returnedWithin(extra, 2*time.Second) {
		t.Fatal("远端读走一块之后,等着的那帧应排进队列")
	}
	// 队列又满了;Relay 让关隧道——卡在「等队列」上的那一帧要立刻放出来,而且不回声
	third := sendData(tm, "t-full", chunk)
	if returnedWithin(third, 300*time.Millisecond) {
		t.Fatal("队列又满了,第三帧应该等")
	}
	tm.Close("t-full", "remote closed: idle")
	if !returnedWithin(third, 2*time.Second) {
		t.Fatal("隧道关了,卡在等队列上的那一帧应立刻返回")
	}
	if got := closesFor(closes, "t-full"); len(got) != 0 {
		t.Fatalf("Relay 让关的不回声,实际给 t-full 发了 %+v", got)
	}
	if tm.has("t-full") {
		t.Fatal("关了之后会话应没了")
	}
}

// TestQueuedDataIsCopiedBeforeHandleDataReturns 排队的是数据的拷贝:HandleData 返回之后,调用方(读循环)会拿同一块缓冲
// 去读下一帧——排着队的数据不能跟着变。
func TestQueuedDataIsCopiedBeforeHandleDataReturns(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	shortenWriteTimeout(t, time.Minute)
	peer := openReadyTunnel(t, tm, readies, d, "t-copy")
	frame := bytes.Repeat([]byte("a"), 40*1024) // 比一块大:排成两块
	orig := bytes.Clone(frame)
	if done := sendData(tm, "t-copy", frame); !returnedWithin(done, 2*time.Second) {
		t.Fatal("这一帧该排进队列")
	}
	for i := range frame {
		frame[i] = 'z' // 调用方复用这块缓冲
	}
	got := make([]byte, len(orig))
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(peer, got); err != nil {
		t.Fatalf("远端读取出错: %v", err)
	}
	if !bytes.Equal(got, orig) {
		t.Fatal("远端收到的和 HandleData 返回之前的数据不一样:排队的数据跟着调用方的缓冲变了")
	}
}

// TestClosingAnIdleTunnelStopsItsWriter 隧道关了,它的写协程要跟着退出——空等在队列上的写协程没人叫就不走,
// 每条隧道漏一个。
func TestClosingAnIdleTunnelStopsItsWriter(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	before := runtime.NumGoroutine()
	ids := make([]string, 5)
	for i := range ids {
		ids[i] = "t-idle-" + strconv.Itoa(i)
		peer := openReadyTunnel(t, tm, readies, d, ids[i])
		defer peer.Close()
	}
	// open 返回时会话可能还没登记上(拨号在自己的协程里):等五条都登记了再数协程
	deadline := time.Now().Add(5 * time.Second)
	for _, id := range ids {
		for !tm.has(id) {
			if time.Now().After(deadline) {
				t.Fatalf("隧道 %s 一直没登记上", id)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if n := runtime.NumGoroutine() - before; n < 5 {
		t.Fatalf("每条隧道应有一个写协程在等,实际只多了 %d 个协程", n)
	}
	tm.CloseAll()
	deadline = time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+1 { // 收尾有先有后,留 1 个的余量
		if time.Now().After(deadline) {
			t.Fatalf("隧道全关之后写协程应退出:之前 %d 个协程,现在 %d 个", before, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// countingConn 数写了几次。
type countingConn struct {
	net.Conn
	writes atomic.Int32
}

func (c *countingConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

// TestLargeFramesAreQueuedInPieces 一帧最多 32MiB(WS 读上限),队列却按块数封顶——大帧要按 32KiB 切开排队,
// 「最多攒这么多块」才真是「最多攒这么多字节」。切开只影响怎么写,不改变字节流(TCP 是字节流)。
func TestLargeFramesAreQueuedInPieces(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	var counter *countingConn
	d.wrap = func(c net.Conn) net.Conn {
		counter = &countingConn{Conn: c}
		return counter
	}
	peer := openReadyTunnel(t, tm, readies, d, "t-big")
	frame := bytes.Repeat([]byte("q"), 100*1024)
	readDone := make(chan error, 1)
	go func() {
		_, err := io.CopyN(io.Discard, peer, int64(len(frame)))
		readDone <- err
	}()
	if done := sendData(tm, "t-big", frame); !returnedWithin(done, 5*time.Second) {
		t.Fatal("一帧 100KiB 该排进队列")
	}
	if err := <-readDone; err != nil {
		t.Fatalf("远端读取出错: %v", err)
	}
	want := (len(frame) + tunnelSendPiece - 1) / tunnelSendPiece
	if got := int(counter.writes.Load()); got != want {
		t.Fatalf("100KiB 的一帧应分成 %d 块写(每块 ≤ %d 字节),实际写了 %d 次", want, tunnelSendPiece, got)
	}
}

// TestUdpFramesAreNotSplit UDP 隧道一帧就是一个数据报,不能切开。
func TestUdpFramesAreNotSplit(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	var counter *countingConn
	d.wrap = func(c net.Conn) net.Conn {
		counter = &countingConn{Conn: c}
		return counter
	}
	peer := openUDPTunnel(t, tm, readies, d, "t-udp")
	frame := bytes.Repeat([]byte("u"), 100*1024)
	readDone := make(chan error, 1)
	go func() {
		_, err := io.CopyN(io.Discard, peer, int64(len(frame)))
		readDone <- err
	}()
	if done := sendData(tm, "t-udp", frame); !returnedWithin(done, 5*time.Second) {
		t.Fatal("数据报该排进队列")
	}
	if err := <-readDone; err != nil {
		t.Fatalf("远端读取出错: %v", err)
	}
	if got := int(counter.writes.Load()); got != 1 {
		t.Fatalf("UDP 隧道一帧就是一个数据报,应写 1 次,实际 %d 次", got)
	}
}

// TestTargetStalledPastTheWriteTimeoutClosesTheTunnel 远端一直不读:一块数据写超时之后隧道关掉、告诉 Relay(原因 error)——
// 写远端搬到写协程里之后,这条规矩不变;关了之后再来数据,丢弃、不卡、不再通知。
func TestTargetStalledPastTheWriteTimeoutClosesTheTunnel(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	closes := captureCloses(t)
	d := newScriptedDial(t, tm)
	shortenWriteTimeout(t, 300*time.Millisecond)
	peer := openReadyTunnel(t, tm, readies, d, "t-dead")
	chunk := bytes.Repeat([]byte("x"), 100)
	for i := 1; i <= 3; i++ {
		done := sendData(tm, "t-dead", chunk)
		if !returnedWithin(done, 2*time.Second) {
			t.Fatalf("第 %d 帧该排进队列", i)
		}
	}
	got := waitClosesFor(t, closes, "t-dead", 1)
	if got[0].Reason != "error" {
		t.Fatalf("写超时应发 t-dead 的 tunnel_close(原因 error),实际 %+v", got[0])
	}
	if tm.has("t-dead") {
		t.Error("写超时之后会话应没了")
	}
	assertPeerClosed(t, "写超时之后", peer)
	if done := sendData(tm, "t-dead", chunk); !returnedWithin(done, time.Second) {
		t.Fatal("隧道关了之后来的数据应直接丢弃")
	}
	if got := closesFor(closes, "t-dead"); len(got) != 1 {
		t.Fatalf("t-dead 的 tunnel_close 应正好 1 个,实际 %+v", got)
	}
}

// swapWriteTimeout 直接换掉全局写超时,返回还原函数。只影响这之后建立的隧道(见下一条用例)。
func swapWriteTimeout(d time.Duration) (restore func()) {
	old := tunnelWriteTimeout
	tunnelWriteTimeout = d
	return func() { tunnelWriteTimeout = old }
}

// TestWriteTimeoutIsFixedWhenTheTunnelOpens 写超时在隧道建立时就定下来,写协程只读会话自己的那一份、不读全局变量。
// 修前写协程每写一块都读全局变量:用例收尾把它改回去的时候,上一条隧道的写协程可能还没退出——CI 的竞态检测
// 逮到过一次(PR #47)。这条用例从行为上盯着:隧道建立之后全局被改短,这条隧道不该跟着变。
func TestWriteTimeoutIsFixedWhenTheTunnelOpens(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	closes := captureCloses(t)
	d := newScriptedDial(t, tm)
	shortenWriteTimeout(t, time.Minute)
	peer := openReadyTunnel(t, tm, readies, d, "t-snap")
	defer peer.Close()
	// 隧道已经建立:这时候全局被改得很短(别的用例收尾时就会发生这样的事)
	t.Cleanup(swapWriteTimeout(time.Millisecond))

	chunk := bytes.Repeat([]byte("x"), tunnelSendPiece)
	for i := 1; i <= tunnelSendQueue+1; i++ {
		done := sendData(tm, "t-snap", chunk)
		if !returnedWithin(done, 2*time.Second) {
			t.Fatalf("第 %d 帧(队列还没满)不该等", i)
		}
	}
	// 写协程卡在写上(对端不读)。这条隧道自己的写超时是建立时的 1 分钟,不该被关掉
	time.Sleep(300 * time.Millisecond)
	if got := closesFor(closes, "t-snap"); len(got) != 0 {
		t.Fatalf("隧道建立之后改全局写超时,不该影响这条隧道(它自己的是 1 分钟),实际被关了: %+v", got)
	}
	if !tm.has("t-snap") {
		t.Fatal("隧道不该因为后来改短的全局写超时被关掉")
	}
}
