package main

// 隧道的拨号不占读循环(Agent 侧,第五轮第二十批)。
//
// 修前 HandleOpen 在读循环里同步拨号:目标不通的时候拨号要等满 10 秒,这 10 秒读循环一直卡在这儿——
// 这个 Agent 上别的隧道、任务、文件传输全排在后面(真机上:拨不通的隧道拨号期间,另一条目标可达的隧道
// 等了 8.35 秒才开起来,对照 0.013 秒;一条 echo 任务 9.30 秒,对照 1.01 秒)。

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// closedCh 一个已经关了的通道。
var closedCh = func() chan struct{} { //nolint:gochecknoglobals // 测试用
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// snapshot 到此刻为止收到的 ready(加锁拷贝)。
func (l *readyLog) snapshot() []proto.TunnelReady {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]proto.TunnelReady(nil), l.all...)
}

// scriptedDial 给 TunnelManager 换上一个由测试放行的拨号。每次拨号一直等到自己那个目标的放行信号才返回
// (release / releaseAll)。拨出的连接是一对 net.Pipe 的一头,另一头留给测试(peers)——用来看「这条连接后来有没有被关掉」。
type scriptedDial struct {
	calls       atomic.Int32
	lastTimeout atomic.Int64            // 最近一次拨号拿到的超时(纳秒)
	err         error                   // 设了之后拨号返回这个错误,不给连接(第一次拨号之前设)
	wrap        func(net.Conn) net.Conn // 设了之后拨出的连接(交给 TunnelManager 的那头)包一层(第一次拨号之前设)

	mu       sync.Mutex
	gates    map[string]chan struct{}
	released map[string]bool
	open     bool

	peers chan net.Conn
}

func newScriptedDial(t *testing.T, tm *TunnelManager) *scriptedDial {
	t.Helper()
	d := &scriptedDial{gates: map[string]chan struct{}{}, released: map[string]bool{}, peers: make(chan net.Conn, 16)}
	t.Cleanup(d.releaseAll)
	tm.setDial(d.dial)
	return d
}

func (d *scriptedDial) gate(target string) chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.open {
		return closedCh
	}
	if g, ok := d.gates[target]; ok {
		return g
	}
	g := make(chan struct{})
	d.gates[target] = g
	return g
}

func (d *scriptedDial) dial(_, target string, timeout time.Duration) (net.Conn, error) {
	d.calls.Add(1)
	d.lastTimeout.Store(int64(timeout))
	<-d.gate(target)
	if d.err != nil {
		return nil, d.err
	}
	c, peer := net.Pipe()
	if d.wrap != nil {
		c = d.wrap(c)
	}
	d.peers <- peer
	return c, nil
}

// release 放行某个目标的拨号。
func (d *scriptedDial) release(target string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.released[target] {
		close(d.gates[target])
		d.released[target] = true
	}
}

// releaseAll 放行全部;之后新的拨号也不再等。
func (d *scriptedDial) releaseAll() {
	d.mu.Lock()
	d.open = true
	for target, g := range d.gates {
		if !d.released[target] {
			close(g)
			d.released[target] = true
		}
	}
	d.mu.Unlock()
}

func tunnelOpen(id, target string) proto.TunnelOpen {
	return proto.TunnelOpen{TunnelID: id, Network: "tcp", Target: target}
}

// openAsync 在另一个协程里开隧道,返回它结束的信号——修前 HandleOpen 会一直卡到拨号结束,测试自己不能被它卡住。
func openAsync(tm *TunnelManager, open proto.TunnelOpen, writeBin func([]byte) error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if writeBin == nil {
			writeBin = func([]byte) error { return nil }
		}
		tm.HandleOpen(open, writeBin)
	}()
	return done
}

// waitDials 等到有 n 次拨号已经开始。
func waitDials(t *testing.T, d *scriptedDial, n int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for d.calls.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("应有 %d 次拨号已经开始,实际 %d", n, d.calls.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitDone(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s:开隧道的处理一直没结束", what)
	}
}

// sendData 控制台发来一帧数据。在另一个协程里发:net.Pipe 的写要等对端来读才返回,同步发会把测试自己卡住。
// 返回的信号在 HandleData 返回时关闭。
func sendData(tm *TunnelManager, id string, data []byte) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		tm.HandleData(id, data)
	}()
	return done
}

// waitReadies 等到 readies 里攒够 n 个。
func waitReadies(t *testing.T, l *readyLog, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := l.get(n - 1); ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("应有 %d 个 ready,实际 %+v", n, l.snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// assertReadies ready 的个数应正好是 n 个、不再增加。
func assertReadies(t *testing.T, l *readyLog, n int) {
	t.Helper()
	if got := l.snapshot(); len(got) != n {
		t.Fatalf("ready 应正好 %d 个,实际 %d 个: %+v", n, len(got), got)
	}
}

// waitPeer 等一条拨出来的连接(测试这一头)。
func waitPeer(t *testing.T, d *scriptedDial, what string) net.Conn {
	t.Helper()
	select {
	case p := <-d.peers:
		return p
	case <-time.After(5 * time.Second):
		t.Fatalf("%s:没等到拨出来的连接", what)
		return nil
	}
}

// assertPeerClosed 这头读到 EOF,才算对端把连接关了(net.Pipe:对端关了之后读到的就是 EOF)。
// 只判「出错」不行:读超时也算出错,那样写这条断言对任何一条没关的连接都成立(变异体「作废的拨号不关连接」因此存活过)。
func assertPeerClosed(t *testing.T, what string, peer net.Conn) {
	t.Helper()
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 1)
	n, err := peer.Read(buf)
	if n != 0 || err != io.EOF {
		t.Fatalf("%s:这条连接应已经被对端关掉(读到 EOF),实际 %d 字节,err=%v", what, n, err)
	}
}

// assertReads 这头应读到 want。
func assertReads(t *testing.T, what string, peer net.Conn, want string) {
	t.Helper()
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, len(want))
	if _, err := io.ReadFull(peer, buf); err != nil || string(buf) != want {
		t.Fatalf("%s:应读到 %q,实际 %q (err=%v)", what, want, buf, err)
	}
}

// TestTunnelOpenReturnsBeforeTheDialFinishes 目标不通、拨号在等超时:开隧道的处理必须立刻返回——它跑在读循环里,
// 不返回这个 Agent 就收不了别的包。拨号结果出来之后再回 ready,失败的原因原样带给 Relay。
//
// 修前:处理一直卡到拨号结束(最长 10 秒)。
func TestTunnelOpenReturnsBeforeTheDialFinishes(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	d.err = errors.New("dial tcp 10.255.255.1:9: i/o timeout")
	done := openAsync(tm, tunnelOpen("t-dead", "10.255.255.1:9"), nil)
	waitDials(t, d, 1)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("拨号还没结束,开隧道的处理应该已经返回——它占着读循环,这期间 Agent 收不了任何消息")
	}
	assertReadies(t, readies, 0)

	d.release("10.255.255.1:9")
	waitReadies(t, readies, 1)
	r, _ := readies.get(0)
	if r.Accepted || !strings.Contains(r.Reason, "dial 失败") || !strings.Contains(r.Reason, "i/o timeout") {
		t.Fatalf("拨号失败的原因应原样告诉 Relay,实际 %+v", r)
	}
	if tm.has("t-dead") {
		t.Error("拨号失败的隧道不该有会话")
	}
}

// TestTunnelIsUsableOnceTheDialCompletes 拨号放行之后:会话先登记、再回 ready(接受),两个方向的数据都通;
// 关掉之后连接跟着关、会话没了。
func TestTunnelIsUsableOnceTheDialCompletes(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)

	var mu sync.Mutex
	var frames [][]byte
	done := openAsync(tm, tunnelOpen("t-ok", "db:5432"), func(frame []byte) error {
		mu.Lock()
		frames = append(frames, append([]byte(nil), frame...))
		mu.Unlock()
		return nil
	})
	waitDials(t, d, 1)
	// Relay 等 ready 的上限按这个数定(要比它长):它变了那边得跟着变
	if got := time.Duration(d.lastTimeout.Load()); got != 10*time.Second {
		t.Errorf("拨号的超时应是 10 秒,实际 %s", got)
	}
	assertReadies(t, readies, 0)
	d.release("db:5432")

	waitReadies(t, readies, 1)
	r, _ := readies.get(0)
	if !r.Accepted {
		t.Fatalf("拨号成功应接受,实际 %+v", r)
	}
	peer := waitPeer(t, d, "接受的隧道")
	// ready 发出去之后控制台立刻发数据(第一次 open 返回到第一帧之间没有任何等待):要写到远端
	sent := sendData(tm, "t-ok", []byte("query"))
	assertReads(t, "控制台 → 远端", peer, "query")
	waitDone(t, "HandleData", sent)

	// 远端 → Relay:读 goroutine 把远端发来的转成隧道帧
	if _, err := peer.Write([]byte("rows")); err != nil {
		t.Fatalf("往隧道里写: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := len(frames)
		mu.Unlock()
		if got > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("远端发来的数据应转成隧道帧发给 Relay,一直没等到")
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	id, _, _, payload, err := proto.ParseTunnelFrame(frames[0])
	mu.Unlock()
	if err != nil || id != "t-ok" || string(payload) != "rows" {
		t.Fatalf("隧道帧应是 t-ok 的 rows,实际 id=%q payload=%q err=%v", id, payload, err)
	}

	tm.Close("t-ok", "test")
	assertPeerClosed(t, "关掉的隧道", peer)
	if tm.has("t-ok") {
		t.Error("关掉之后会话应没了")
	}
	waitDone(t, "开隧道的处理", done)
}

// TestTunnelClosedWhileStillDialingIsDiscarded 拨号还没结束,Relay 就让这条隧道关了(客户端等不及走了 / Relay 不再等 ready):
// 之后拨出来的连接直接关掉,不登记会话、不回 ready——没有人等它了。
//
// 修前:关闭到达时没有会话,什么都没做;拨完之后会话照样登记、ready 照样发。
func TestTunnelClosedWhileStillDialingIsDiscarded(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	done := openAsync(tm, tunnelOpen("t-late", "slow:443"), nil)
	waitDials(t, d, 1)
	tm.Close("t-late", "remote closed: client left before ready")
	d.release("slow:443")

	peer := waitPeer(t, d, "拨出来的连接")
	assertPeerClosed(t, "拨号完成之前就关了的隧道", peer)
	if tm.has("t-late") {
		t.Error("关掉了的隧道不该登记会话")
	}
	assertReadies(t, readies, 0)
	waitDone(t, "开隧道的处理", done)
}

// TestConnectionLostWhileStillDialingDiscardsTheConnection 拨号期间连接断了(之后会重连):旧连接上起的这次拨号,完成后不能变成会话——
// 它的 ready 回调、writeBin 都是旧连接的。
func TestConnectionLostWhileStillDialingDiscardsTheConnection(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	done := openAsync(tm, tunnelOpen("t-lost", "slow:443"), nil)
	waitDials(t, d, 1)
	tm.CloseAll()
	d.release("slow:443")

	peer := waitPeer(t, d, "拨出来的连接")
	assertPeerClosed(t, "断线之前起的拨号", peer)
	if tm.has("t-lost") {
		t.Error("断线之前起的拨号完成后不该登记会话")
	}
	assertReadies(t, readies, 0)
	waitDone(t, "开隧道的处理", done)
}

// TestTunnelIDIsFreeAgainRightAfterTheConnectionIsLost 断线之后,新连接上用同一个 tunnel_id 再开:立刻开始拨号,不用等旧连接上
// 那次没拨完的;两次拨号都完成之后,留下的是新的那条。
//
// 按「新的先完成、旧的后完成」放行:「作废」若只按 tunnel_id 记,先完成的新隧道会被当成作废的那个丢掉,
// 旧连接上那条反倒留下来——所以作废记的是那一次拨号的号。
func TestTunnelIDIsFreeAgainRightAfterTheConnectionIsLost(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	old := openAsync(tm, tunnelOpen("t-reuse", "old:1"), nil)
	waitDials(t, d, 1)
	tm.CloseAll()

	fresh := openAsync(tm, tunnelOpen("t-reuse", "new:2"), nil)
	waitDials(t, d, 2) // 旧的那次还卡在拨号里,新的这次不用等它
	d.release("new:2")
	waitReadies(t, readies, 1)
	r, _ := readies.get(0)
	if !r.Accepted {
		t.Fatalf("新连接上的 open 应被接受,实际 %+v", r)
	}
	freshPeer := waitPeer(t, d, "新连接上的隧道")

	d.release("old:1")
	oldPeer := waitPeer(t, d, "旧连接上的拨号")
	assertPeerClosed(t, "旧连接上起的拨号", oldPeer)

	// 会话还是新的那条:数据发到新的连接上
	sent := sendData(tm, "t-reuse", []byte("ping"))
	assertReads(t, "新连接上的隧道", freshPeer, "ping")
	waitDone(t, "HandleData", sent)
	assertReadies(t, readies, 1)
	waitDone(t, "旧的 open", old)
	waitDone(t, "新的 open", fresh)
	if n := len(d.peers); n != 0 {
		t.Errorf("只该拨两条连接(一旧一新),实际多拨了 %d 条", n)
	}
}

// TestSecondOpenWithTheSameIDIsRefusedWhileTheFirstIsStillDialing 第一次还在拨号,同一个 tunnel_id 的第二次 open:立刻拒绝,不拨连接。
//
// 修前拨号占着读循环,两次 open 不可能同时到;现在可能了。Relay 那头同一个 ID 回 409,这里是不经过 Relay 直接发到 Agent 的兜底。
func TestSecondOpenWithTheSameIDIsRefusedWhileTheFirstIsStillDialing(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	first := openAsync(tm, tunnelOpen("t-dup", "a:1"), nil)
	waitDials(t, d, 1)

	second := openAsync(tm, tunnelOpen("t-dup", "b:2"), nil)
	waitReadies(t, readies, 1)
	r, _ := readies.get(0)
	if r.Accepted || !strings.Contains(r.Reason, "已在使用") {
		t.Fatalf("第一次还在拨号:第二次 open 应被拒绝,实际 %+v", r)
	}

	d.releaseAll()
	waitReadies(t, readies, 2)
	accepted, _ := readies.get(1)
	if !accepted.Accepted {
		t.Fatalf("放行之后第一次 open 应被接受,实际 %+v", accepted)
	}
	waitPeer(t, d, "第一次 open")
	if n := len(d.peers); n != 0 {
		t.Errorf("被拒绝的第二次 open 不该再拨连接,实际拨了 %d 条", n+1)
	}
	waitDone(t, "第一次 open", first)
	waitDone(t, "第二次 open", second)
	assertReadies(t, readies, 2)
}

// TestDialThatOutlivedItsConnectionDoesNotFreeTheIDAgain 旧连接上的一次拨号比连接活得久,并且在新连接上同一个 tunnel_id
// 的下一次拨号还没完的时候才结束:它的收尾只作废它自己——不能把新那次拨号的「正在拨号」登记也摘掉
// (摘掉的话,这个 ID 上的第三次 open 就不会被当场拒绝,白拨一条连接)。
func TestDialThatOutlivedItsConnectionDoesNotFreeTheIDAgain(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	old := openAsync(tm, tunnelOpen("t-reuse", "old:1"), nil)
	waitDials(t, d, 1)
	tm.CloseAll()

	fresh := openAsync(tm, tunnelOpen("t-reuse", "new:2"), nil)
	waitDials(t, d, 2)
	d.release("old:1") // 旧的先完成,新的还在拨
	assertPeerClosed(t, "旧连接上起的拨号", waitPeer(t, d, "旧连接上的拨号"))
	waitDone(t, "旧的 open", old)

	third := openAsync(tm, tunnelOpen("t-reuse", "third:3"), nil)
	waitReadies(t, readies, 1)
	r, _ := readies.get(0)
	if r.Accepted || !strings.Contains(r.Reason, "已在使用") {
		t.Fatalf("同一个 ID 上还有一次拨号没完:第三次 open 应被拒绝,实际 %+v", r)
	}
	if n := d.calls.Load(); n != 2 {
		t.Errorf("被拒绝的第三次 open 不该拨连接,实际拨了 %d 次", n)
	}
	waitDone(t, "第三次 open", third)

	d.release("new:2")
	waitReadies(t, readies, 2)
	accepted, _ := readies.get(1)
	if !accepted.Accepted {
		t.Fatalf("新的那次拨号应被接受,实际 %+v", accepted)
	}
	waitPeer(t, d, "新连接上的隧道")
	if n := len(d.peers); n != 0 {
		t.Errorf("只该拨两条连接,实际多拨了 %d 条", n)
	}
	waitDone(t, "新的 open", fresh)
	assertReadies(t, readies, 2)
}

// readErrSignal 包在拨出来的连接上:读 goroutine 读到错误(连接已关)那一刻发个信号。
type readErrSignal struct {
	net.Conn
	once sync.Once
	err  chan struct{}
}

func (c *readErrSignal) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.once.Do(func() { close(c.err) })
	}
	return n, err
}

// TestLateCleanupOfAClosedTunnelLeavesTheNextOneWithTheSameIDAlone 一条隧道关了之后同一个 tunnel_id 马上被下一条用上,
// 而上一条的收尾这时候才到(读 goroutine 卡在一次慢写上,回来才看到连接已关):收尾只收拾它自己那一条,
// 不能按 ID 把新的那条关掉。
//
// 关掉之后 ID 可以立刻复用是 2026-12-25 起更常见的情形:Relay 等不到 ready、客户端先走都会通知 Agent 关隧道,断线当场腾出 ID。
func TestLateCleanupOfAClosedTunnelLeavesTheNextOneWithTheSameIDAlone(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	readFailed := make(chan struct{})
	var wrapped atomic.Int32
	d.wrap = func(c net.Conn) net.Conn {
		if wrapped.Add(1) != 1 { // 只包上一条(第一次拨号);下一条的连接原样
			return c
		}
		return &readErrSignal{Conn: c, err: readFailed}
	}

	// 上一条:写回调卡住(模拟 WS 写慢),读 goroutine 停在「把远端数据发给 Relay」这一步
	writeGate := make(chan struct{})
	var blocked atomic.Int32
	old := openAsync(tm, tunnelOpen("t-reuse", "first:1"), func([]byte) error {
		blocked.Add(1)
		<-writeGate
		return nil
	})
	waitDials(t, d, 1)
	d.release("first:1")
	waitReadies(t, readies, 1)
	oldPeer := waitPeer(t, d, "上一条")
	if _, err := oldPeer.Write([]byte("x")); err != nil {
		t.Fatalf("往上一条隧道里写: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for blocked.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("上一条的读 goroutine 没有走到写回调")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 上一条关了(Relay 让它关的),下一条马上用同一个 ID 开起来
	tm.Close("t-reuse", "remote closed")
	next := openAsync(tm, tunnelOpen("t-reuse", "second:2"), nil)
	waitDials(t, d, 2)
	d.release("second:2")
	waitReadies(t, readies, 2)
	nextReady, _ := readies.get(1)
	if !nextReady.Accepted {
		t.Fatalf("下一条应被接受,实际 %+v", nextReady)
	}
	nextPeer := waitPeer(t, d, "下一条")

	// 上一条的读 goroutine 这才回来:连接已关,它退出并收尾——下一条必须原样还在
	close(writeGate)
	select {
	case <-readFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("上一条的读 goroutine 没有回来")
	}
	deadline = time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !tm.has("t-reuse") {
			t.Fatal("上一条的收尾把下一条(同一个 tunnel_id)关掉了")
		}
		time.Sleep(2 * time.Millisecond)
	}
	sent := sendData(tm, "t-reuse", []byte("ping"))
	assertReads(t, "下一条隧道", nextPeer, "ping")
	waitDone(t, "HandleData", sent)
	waitDone(t, "上一条的 open", old)
	waitDone(t, "下一条的 open", next)
	assertReadies(t, readies, 2)
}

// gatedWrite 包在拨出来的连接上:第一次写一直等到放行才真的写(模拟一次慢写);进入写的时候关掉 entered。
type gatedWrite struct {
	net.Conn
	gate    chan struct{}
	entered chan struct{}
}

func (c *gatedWrite) Write(p []byte) (int, error) {
	close(c.entered)
	<-c.gate
	return c.Conn.Write(p)
}

// TestLateWriteFailureOfAClosedTunnelLeavesTheNextOneWithTheSameIDAlone 上一条隧道的一次写远端很慢,写到一半隧道关了、
// 同一个 tunnel_id 马上被下一条用上;这次写这才失败回来:写失败的收尾也只收拾它自己那一条,不能按 ID 把下一条关掉。
func TestLateWriteFailureOfAClosedTunnelLeavesTheNextOneWithTheSameIDAlone(t *testing.T) {
	tm := newTunnelManager(t)
	readies := captureReadies(t, nil)
	d := newScriptedDial(t, tm)
	writeGate := make(chan struct{})
	writeEntered := make(chan struct{})
	var wrapped atomic.Int32
	d.wrap = func(c net.Conn) net.Conn {
		if wrapped.Add(1) != 1 { // 只包上一条(第一次拨号);下一条的连接原样
			return c
		}
		return &gatedWrite{Conn: c, gate: writeGate, entered: writeEntered}
	}
	old := openAsync(tm, tunnelOpen("t-reuse", "first:1"), nil)
	waitDials(t, d, 1)
	d.release("first:1")
	waitReadies(t, readies, 1)
	_ = waitPeer(t, d, "上一条") // 先取走上一条的那头,下面 waitPeer 拿到的才是下一条的
	// 控制台往上一条发数据:写远端卡住
	sent := sendData(tm, "t-reuse", []byte("x"))
	select {
	case <-writeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("数据帧没有走到写远端这一步")
	}
	// 上一条关了,下一条马上用同一个 ID 开起来
	tm.Close("t-reuse", "remote closed")
	next := openAsync(tm, tunnelOpen("t-reuse", "second:2"), nil)
	waitDials(t, d, 2)
	d.release("second:2")
	waitReadies(t, readies, 2)
	nextReady, _ := readies.get(1)
	if !nextReady.Accepted {
		t.Fatalf("下一条应被接受,实际 %+v", nextReady)
	}
	nextPeer := waitPeer(t, d, "下一条")

	// 上一条那次写这才回来:连接已关,写失败——下一条必须原样还在
	close(writeGate)
	waitDone(t, "上一条上的 HandleData", sent)
	if !tm.has("t-reuse") {
		t.Fatal("上一条写失败的收尾把下一条(同一个 tunnel_id)关掉了")
	}
	sent = sendData(tm, "t-reuse", []byte("ping"))
	assertReads(t, "下一条隧道", nextPeer, "ping")
	waitDone(t, "HandleData", sent)
	waitDone(t, "上一条的 open", old)
	waitDone(t, "下一条的 open", next)
	assertReadies(t, readies, 2)
}
