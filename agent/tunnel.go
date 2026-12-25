// Package main — Agent 隧道(端口转发)管理器。
//
// 阶段 3.1:本地端口转发(`ssh -L` 体验)。
//
// 工作原理:
//   - 收到 TunnelOpen → net.Dial(target) → 回 TunnelReady
//     (2026-12-25 起拨号在自己的协程里跑,不占读循环:见 HandleOpen)
//   - 远端 conn → BuildTunnelFrame → WS 写(经 recvLoop 的 Write)
//   - 收到隧道二进制帧 → 按 tunnelID 排进对应隧道的发送队列,由它的写协程写远端(2026-12-25 起不占读循环:见 HandleData)
//   - 任一方 EOF → 发 TunnelClose + 清理(2026-12-25 起远端关闭 / 写失败时 Agent 真的发 TunnelClose 给 Relay;
//     此前只清本机的会话)
//
// 与文件传输/shell 的差异:隧道是双向无终止字节流,
// 需要两个 goroutine(本地→远端 / 远端→本地)per tunnel。
package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// tunnelDialTimeout 隧道目标一次拨号的上限。
var tunnelDialTimeout = 10 * time.Second //nolint:gochecknoglobals // 测试要调短

// tunnelWriteTimeout 一块数据写给远端的上限:超过就算写失败,关掉这条隧道。
// 只在隧道建立的时候读一次、记到会话上(addLocked);写协程读会话自己的那一份,不读这个变量——
// 测试收尾会把它改回去,那时候上一条用例的写协程可能还没退出(CI 的竞态检测逮到过,PR #47)。
var tunnelWriteTimeout = 10 * time.Second //nolint:gochecknoglobals // 测试要调短

// 一条隧道的发送队列:最多攒这么多块、每块这么大(第五轮第二十二批,见 HandleData)。
const (
	tunnelSendQueue = 256       // 块
	tunnelSendPiece = 32 * 1024 // 字节
)

// TunnelManager 管理所有活跃隧道会话。
type TunnelManager struct {
	mu      sync.Mutex
	tunnels map[string]*tunnelSession
	dial    func(network, target string, timeout time.Duration) (net.Conn, error) // 没设就是 net.DialTimeout(测试换成等放行的)

	// 「正在拨号」的那一段(2026-12-25 起拨号不在读循环里),都归 mu:
	opening   map[string]uint64 // 正在拨号的 tunnel_id → 这一次拨号的号
	abandoned map[string]uint64 // 拨号完成之前就作废的那一次拨号的号:收到了关闭,或者连接断了
	nextDial  uint64
}

// tunnelSession 单条隧道(一对本地 conn + 控制)。
type tunnelSession struct {
	id     string
	conn   net.Conn
	cancel context.CancelFunc
	udp    bool // UDP 隧道:一帧就是一个数据报,排队时不切开

	// 控制台 → 目标 的数据先排队(最多 tunnelSendQueue 块),由这条隧道自己的写协程写出去(第五轮第二十二批)。
	sendq chan []byte
	done  chan struct{} // 这条隧道关了(写协程和在等队列的人靠它退出)
	// 一块数据写出去的上限:隧道建立时从 tunnelWriteTimeout 定下来,之后只读这一份。
	writeTimeout time.Duration
	closeOnce    sync.Once
}

// tunnels 全局实例。
var tunnelMgr = &TunnelManager{tunnels: make(map[string]*tunnelSession)}

// setDial 换一个拨号函数(测试用)。
func (tm *TunnelManager) setDial(dial func(network, target string, timeout time.Duration) (net.Conn, error)) {
	tm.dial = dial
}

func (tm *TunnelManager) dialFunc() func(network, target string, timeout time.Duration) (net.Conn, error) {
	if tm.dial != nil {
		return tm.dial
	}
	return net.DialTimeout
}

// HandleOpen 处理 TunnelOpen 消息:占住 tunnel_id、起协程拨远端,到这里就返回;拨完之后由 dialTunnel 回 ready、启动双向转发。
// writeBin 是发送二进制帧到 Relay 的回调(由 recvLoop 注入,串行化 WS 写)。
//
// 拨号不在这个函数里做(2026-12-25 起):它跑在读循环里。目标不通的时候一次拨号要等满 tunnelDialTimeout(10 秒),
// 以前这 10 秒读循环一直卡在这儿——这个 Agent 上别的隧道、任务、文件传输全排在后面
// (真机上:拨不通的隧道拨号期间,另一条目标可达的隧道等了 8.43 秒才开起来,一条 echo 任务 9.13 秒)。
func (tm *TunnelManager) HandleOpen(open proto.TunnelOpen, writeBin func([]byte) error) {
	log.Printf("[tunnel] 开启隧道 %s → %s", open.TunnelID, open.Target)

	ready := proto.TunnelReady{TunnelID: open.TunnelID}
	// 同一个 tunnel_id 已有会话、或者另一次拨号还没完:直接拒绝,连连接都不拨(拨完再关白连一次)。
	// 2026-12-23 起:此前照常接受并顶掉原来那条——原来的连接从此没人管,两个连接共用一个 ID 收数据,
	// 原来那条的读 goroutine 结束时还会把新的这条删掉。
	dialNo := tm.beginDial(open.TunnelID)
	if dialNo == 0 {
		ready.Accepted = false
		ready.Reason = "tunnel_id 已在使用"
		log.Printf("[tunnel] tunnel_id %s 已在使用,拒绝再开 → %s", open.TunnelID, open.Target)
		tm.sendReady(ready, false)
		return
	}
	network := open.Network
	if network == "" {
		network = "tcp"
	}
	go safeCall("tunnel_dial", func() { tm.dialTunnel(open, network, dialNo, writeBin) })
}

// dialTunnel 拨号并收尾,在自己的协程里跑(见 HandleOpen)。dialNo 是这一次拨号的号:拨号期间收到关闭、
// 或者连接断了,这个号就被记成作废——拨出来的连接直接关,不登记会话、不回 ready(没有人等它了)。
func (tm *TunnelManager) dialTunnel(open proto.TunnelOpen, network string, dialNo uint64, writeBin func([]byte) error) {
	start := time.Now()
	ready := proto.TunnelReady{TunnelID: open.TunnelID}
	conn, err := tm.dialFunc()(network, open.Target, tunnelDialTimeout)
	// 先登记会话、再回 ready(2026-12-23 起顺序反过来):控制台拿到 ready 就可能发来数据,
	// 会话还没登记的话这些帧按「隧道不存在」丢弃——对「客户端先说话」的协议,第一个请求就这么没了。
	// 登记和「作废」的判定在同一把锁里:关闭要是赶在拨号完成之后、登记之前到,也不会漏成一条没人管的隧道。
	sess, wanted := tm.settleDial(open.TunnelID, dialNo, conn, network)
	if !wanted {
		if conn != nil {
			_ = conn.Close()
		}
		log.Printf("[tunnel] 隧道 %s 拨号完成之前已经关了,这次的结果不作数(拨出来的连接一并丢掉) → %s", open.TunnelID, open.Target)
		return
	}
	if err != nil {
		ready.Accepted = false
		ready.Reason = "dial 失败: " + err.Error()
		log.Printf("[tunnel] dial 失败 %s: %v", open.Target, err)
		// 通过 Envelope 回 ready(失败)
		tm.sendReady(ready, false)
		return
	}
	ready.Accepted = true
	ready.Latency = time.Since(start).Milliseconds()
	tm.sendReady(ready, true)
	log.Printf("[tunnel] 隧道 %s 就绪 → %s (latency=%dms)",
		open.TunnelID, open.Target, ready.Latency)

	// goroutine: 远端 → WS(读 conn,发隧道帧)
	go func() {
		defer tm.closeSession(sess, "eof")
		buf := Get32K() // H1:pool
		defer Put32K(buf)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				frame := proto.BuildTunnelFrame(proto.ChanTypeTunnelData, open.TunnelID, 0, buf[:n])
				if werr := writeBin(frame); werr != nil {
					log.Printf("[tunnel] WS 写失败 %s: %v", open.TunnelID, werr)
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					log.Printf("[tunnel] 远端读结束 %s: %v", open.TunnelID, err)
				}
				return
			}
		}
	}()
}

// beginDial 占住 tunnel_id,给这一次拨号一个号;ID 上已有会话、或者另一次拨号还没完,返回 0。
func (tm *TunnelManager) beginDial(tunnelID string) uint64 {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if _, exists := tm.tunnels[tunnelID]; exists {
		return 0
	}
	if _, dialing := tm.opening[tunnelID]; dialing {
		return 0
	}
	if tm.opening == nil {
		tm.opening = make(map[string]uint64)
	}
	tm.nextDial++
	tm.opening[tunnelID] = tm.nextDial
	return tm.nextDial
}

// settleDial 拨号到此结束,一把锁里做完(和 Close / CloseAll 互斥):
//   - 这一次拨号已经作废,或者 ID 上已经有会话:返回 false——连接不要(调用方关)、ready 不回;
//   - 没作废:返回 true。拨号成功(conn 非 nil)时会话已登记,conn 是 nil 表示拨号失败(调用方回拒绝的 ready)。
func (tm *TunnelManager) settleDial(tunnelID string, dialNo uint64, conn net.Conn, network string) (*tunnelSession, bool) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.opening[tunnelID] == dialNo {
		delete(tm.opening, tunnelID)
	}
	if tm.abandoned[tunnelID] == dialNo {
		delete(tm.abandoned, tunnelID)
		return nil, false
	}
	if conn == nil {
		return nil, true
	}
	sess := &tunnelSession{id: tunnelID, conn: conn, udp: network == "udp"}
	if !tm.addLocked(sess) {
		return nil, false
	}
	return sess, true
}

// add 登记会话;tunnel_id 已在用返回 false(不顶掉原来那条)。
func (tm *TunnelManager) add(sess *tunnelSession) bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.addLocked(sess)
}

func (tm *TunnelManager) addLocked(sess *tunnelSession) bool {
	if tm.tunnels == nil {
		tm.tunnels = make(map[string]*tunnelSession)
	}
	if _, exists := tm.tunnels[sess.id]; exists {
		return false
	}
	_, cancel := context.WithCancel(context.Background())
	sess.cancel = cancel
	if sess.sendq == nil {
		sess.sendq = make(chan []byte, tunnelSendQueue)
	}
	if sess.done == nil {
		sess.done = make(chan struct{})
	}
	sess.writeTimeout = tunnelWriteTimeout // 这一刻定下来;起写协程之前写,写协程那头看得到
	tm.tunnels[sess.id] = sess
	// 写远端在这条隧道自己的协程里做(见 HandleData)
	go safeCall("tunnel_write", func() { tm.writeLoop(sess) })
	return true
}

// has 这个 tunnel_id 上有会话。
func (tm *TunnelManager) has(tunnelID string) bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	_, exists := tm.tunnels[tunnelID]
	return exists
}

// HandleData 处理收到的隧道数据帧(WS → 远端 conn):数据排进这条隧道的发送队列就返回,写远端由写协程做
// (2026-12-25 起;此前在这里同步写——目标暂时不读的时候,这一写要等到写超时才回,读循环跟着卡住,最长 10 秒:
// 真机上往不读数据的目标灌 16MB,期间一条 echo 任务等了 10 秒多,对照 1 秒上下)。
//
// 队列(最多 tunnelSendQueue 块)满了才在这儿等:等的时候读循环是卡住的——没有流控时这就是背压,不然再多的数据
// 只会把 Agent 的内存吃光。写协程那一头一块数据写超时就关掉隧道,这里的等待跟着结束。
// 要做到队列不满也不卡,得让 Relay 暂停发数据(要新增一条控制消息,没做)。
func (tm *TunnelManager) HandleData(tunnelID string, data []byte) {
	tm.mu.Lock()
	sess, ok := tm.tunnels[tunnelID]
	tm.mu.Unlock()
	if !ok {
		return // 隧道已关闭或不存在,丢弃
	}
	for _, piece := range piecesForSend(sess, data) {
		select {
		case sess.sendq <- piece:
		case <-sess.done:
			return
		}
	}
}

// piecesForSend 把一帧拷成排队用的块:数据是 WS 读缓冲里的,HandleData 返回之后下一次读可能就把它覆盖了,所以要拷。
// 大于 tunnelSendPiece 的按块切开——队列按块数封顶,只有每块都不大,「最多攒这么多块」才真是「最多攒这么多字节」
// (WS 单帧上限是 32MiB)。TCP 是字节流,切开只影响怎么写。UDP 隧道一帧就是一个数据报:整帧拷、不切。
// 空的 TCP 帧没有块可排(写一个空字节流什么也不发生)。
func piecesForSend(sess *tunnelSession, data []byte) [][]byte {
	if sess.udp {
		return [][]byte{bytes.Clone(data)}
	}
	var pieces [][]byte
	for len(data) > 0 {
		n := min(len(data), tunnelSendPiece)
		piece := Get32K()[:n]
		copy(piece, data[:n])
		pieces = append(pieces, piece)
		data = data[n:]
	}
	return pieces
}

// writeLoop 把发送队列里的数据一块块写给远端,跑在这条隧道自己的协程里。
// 一块数据写超时(隧道建立时定下的 sess.writeTimeout)写不出去、或者写出错,就关掉这条隧道——会话清掉、
// 连接关掉、告诉 Relay,排着队还没写出去的数据随之作废。
func (tm *TunnelManager) writeLoop(sess *tunnelSession) {
	for {
		select {
		case data := <-sess.sendq:
			_ = sess.conn.SetWriteDeadline(time.Now().Add(sess.writeTimeout)) // W4:写远端 deadline
			_, err := sess.conn.Write(data)
			if !sess.udp {
				Put32K(data)
			}
			if err != nil {
				log.Printf("[tunnel] 远端写失败 %s: %v", sess.id, err)
				tm.closeSession(sess, "write error")
				return
			}
		case <-sess.done:
			return
		}
	}
}

// Close 关闭指定隧道。隧道还在拨号:记下「这一次拨号作废」——拨完之后连接直接关,不登记、不回 ready
// (Relay 等不及 ready 回了 504、客户端先走了,之后都会通知过来)。
func (tm *TunnelManager) Close(tunnelID, reason string) {
	tm.mu.Lock()
	sess, ok := tm.tunnels[tunnelID]
	if ok {
		delete(tm.tunnels, tunnelID)
	} else if dialNo, dialing := tm.opening[tunnelID]; dialing {
		if tm.abandoned == nil {
			tm.abandoned = make(map[string]uint64)
		}
		tm.abandoned[tunnelID] = dialNo
		tm.mu.Unlock()
		log.Printf("[tunnel] %s 还在拨号就收到关闭(%s):拨出来的连接会直接关掉", tunnelID, reason)
		return
	}
	tm.mu.Unlock()
	if !ok {
		return
	}
	tm.shutdown(sess, reason)
}

// closeSession 关掉这一条会话:按会话本身,不按 ID——同一个 ID 可能已经被下一条隧道用上了
// (上一条的读 goroutine 退出时来收尾,不能把新那条关掉,也不能把正在拨的那一次作废)。
//
// 走到这里的两种情形(远端把连接关了、写远端失败)都是隧道在 Agent 这头断的,要告诉 Relay(2026-12-25 起):
// Relay 收到 tunnel_close 会把会话清掉——轮询流立刻结束,再来的数据请求回 404。此前只关本机的会话,
// Relay 那边的会话还在:轮询流一直挂着(它让会话一直算「有人在读」,空闲清扫也不会清),之后的数据请求照样回 sent:true。
func (tm *TunnelManager) closeSession(sess *tunnelSession, reason string) {
	tm.mu.Lock()
	if tm.tunnels[sess.id] != sess {
		tm.mu.Unlock()
		return
	}
	delete(tm.tunnels, sess.id)
	tm.mu.Unlock()
	tm.shutdown(sess, reason)
	tm.tellRelayClosed(sess.id, wireReason(reason))
}

// wireReason tunnel_close 的原因按协议里约定的写:远端关了是 eof,其余(写远端失败)是 error。
func wireReason(reason string) string {
	if reason == "eof" {
		return "eof"
	}
	return "error"
}

func (tm *TunnelManager) shutdown(sess *tunnelSession, reason string) {
	sess.cancel()
	sess.closeOnce.Do(func() { close(sess.done) })
	sess.conn.Close()
	log.Printf("[tunnel] 关闭 %s: %s", sess.id, reason)
}

// CloseAll 关闭所有隧道(连接断开时调用)。还在拨号的一并作废,ID 当场腾出来——重连之后新连接上可以马上用同一个
// tunnel_id 再开,不用等旧连接上那次拨完(它完成后自己把连接关掉)。
func (tm *TunnelManager) CloseAll() {
	tm.mu.Lock()
	ids := make([]string, 0, len(tm.tunnels))
	for id := range tm.tunnels {
		ids = append(ids, id)
	}
	for id, dialNo := range tm.opening {
		if tm.abandoned == nil {
			tm.abandoned = make(map[string]uint64)
		}
		tm.abandoned[id] = dialNo
	}
	clear(tm.opening)
	tm.mu.Unlock()
	for _, id := range ids {
		tm.Close(id, "connection lost")
	}
}

// sendReady 发送 TunnelReady 消息(经 connectAndServe 注入的回调回传 Relay)。
func (tm *TunnelManager) sendReady(ready proto.TunnelReady, success bool) {
	tunnelReadyMu.Lock()
	cb := tunnelReadyCb
	tunnelReadyMu.Unlock()
	if cb != nil {
		cb(ready)
	}
}

// tunnelReadyCb 由 connectAndServe 在每次(重)连接时注入的回调,用于回传 TunnelReady。
// 换掉它的(重连)和读它的(任务协程发 TunnelReady)不在同一个协程:读写都过 tunnelReadyMu。
// 此前是个裸的全局变量——无锁读写一个 func 值,竞态检测器下是数据竞态。
var (
	tunnelReadyMu sync.Mutex
	tunnelReadyCb func(proto.TunnelReady)
)

// swapTunnelReadyCb 换上新的回调,交回旧的。
func swapTunnelReadyCb(cb func(proto.TunnelReady)) (old func(proto.TunnelReady)) {
	tunnelReadyMu.Lock()
	defer tunnelReadyMu.Unlock()
	old, tunnelReadyCb = tunnelReadyCb, cb
	return old
}

// tunnelCloseCb 由 connectAndServe 在每次(重)连接时注入的回调:隧道在 Agent 这头断掉时用它告诉 Relay。
// 换掉它的(重连)和读它的(读 goroutine / recvLoop)不在同一个协程:读写都过 tunnelCloseMu。
var (
	tunnelCloseMu sync.Mutex
	tunnelCloseCb func(proto.TunnelClose)
)

// swapTunnelCloseCb 换上新的回调,交回旧的。
func swapTunnelCloseCb(cb func(proto.TunnelClose)) (old func(proto.TunnelClose)) {
	tunnelCloseMu.Lock()
	defer tunnelCloseMu.Unlock()
	old, tunnelCloseCb = tunnelCloseCb, cb
	return old
}

// tellRelayClosed 隧道在 Agent 这头断了:经注入的回调发 TunnelClose 给 Relay。
// 在自己的协程里发:调用方是这条隧道的读 / 写协程,而写 WS 可能等到超时才回,别拖住它们。
func (tm *TunnelManager) tellRelayClosed(tunnelID, reason string) {
	tunnelCloseMu.Lock()
	cb := tunnelCloseCb
	tunnelCloseMu.Unlock()
	if cb == nil {
		return
	}
	go safeCall("tunnel_close_notify", func() { cb(proto.TunnelClose{TunnelID: tunnelID, Reason: reason}) })
}

// available 隧道功能是否可用(始终可用,纯标准库)。
func (tm *TunnelManager) available() bool { return true }

// 辅助:占位避免 websocket 未用 import(实际 Write 经 writeBin 回调)。
