// Package main — Agent 隧道(端口转发)管理器。
//
// 阶段 3.1:本地端口转发(`ssh -L` 体验)。
//
// 工作原理:
//   - 收到 TunnelOpen → net.Dial(target) → 回 TunnelReady
//   - 远端 conn → BuildTunnelFrame → WS 写(经 recvLoop 的 Write)
//   - 收到隧道二进制帧 → 按 tunnelID 路由到对应 conn
//   - 任一方 EOF → 发 TunnelClose + 清理
//
// 与文件传输/shell 的差异:隧道是双向无终止字节流,
// 需要两个 goroutine(本地→远端 / 远端→本地)per tunnel。
package main

import (
	"context"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// TunnelManager 管理所有活跃隧道会话。
type TunnelManager struct {
	mu      sync.Mutex
	tunnels map[string]*tunnelSession
}

// tunnelSession 单条隧道(一对本地 conn + 控制)。
type tunnelSession struct {
	id     string
	conn   net.Conn
	cancel context.CancelFunc
}

// tunnels 全局实例。
var tunnelMgr = &TunnelManager{tunnels: make(map[string]*tunnelSession)}

// HandleOpen 处理 TunnelOpen 消息:net.Dial 远端 + 启动双向转发。
// writeBin 是发送二进制帧到 Relay 的回调(由 recvLoop 注入,串行化 WS 写)。
func (tm *TunnelManager) HandleOpen(open proto.TunnelOpen, writeBin func([]byte) error) {
	log.Printf("[tunnel] 开启隧道 %s → %s", open.TunnelID, open.Target)

	ready := proto.TunnelReady{TunnelID: open.TunnelID}
	// 同一个 tunnel_id 已在用:直接拒绝,连连接都不拨(拨完再关白连一次;并发的两次 open 由下面 add 那一步兜底)。
	// 2026-12-23 起:此前照常接受并顶掉原来那条——原来的连接从此没人管,两个连接共用一个 ID 收数据,
	// 原来那条的读 goroutine 结束时还会把新的这条删掉。
	if tm.has(open.TunnelID) {
		ready.Accepted = false
		ready.Reason = "tunnel_id 已在使用"
		log.Printf("[tunnel] tunnel_id %s 已在使用,拒绝再开 → %s", open.TunnelID, open.Target)
		tm.sendReady(ready, false)
		return
	}
	// dial 远端(带超时)
	network := open.Network
	if network == "" {
		network = "tcp"
	}
	start := time.Now()
	conn, err := net.DialTimeout(network, open.Target, 10*time.Second)
	if err != nil {
		ready.Accepted = false
		ready.Reason = "dial 失败: " + err.Error()
		log.Printf("[tunnel] dial 失败 %s: %v", open.Target, err)
		// 通过 Envelope 回 ready(失败)
		tm.sendReady(ready, false)
		return
	}
	// 先登记会话、再回 ready(2026-12-23 起顺序反过来):控制台拿到 ready 就可能发来数据,
	// 会话还没登记的话这些帧按「隧道不存在」丢弃——对「客户端先说话」的协议,第一个请求就这么没了。
	sess := &tunnelSession{
		id:   open.TunnelID,
		conn: conn,
	}
	if !tm.add(sess) {
		// 拨号期间另一个同 ID 的 open 抢先登记了:同上,拒绝
		ready.Accepted = false
		ready.Reason = "tunnel_id 已在使用"
		_ = conn.Close()
		log.Printf("[tunnel] tunnel_id %s 已在使用,拒绝再开 → %s", open.TunnelID, open.Target)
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
		defer tm.Close(open.TunnelID, "eof")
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

// add 登记会话;tunnel_id 已在用返回 false(不顶掉原来那条)。
func (tm *TunnelManager) add(sess *tunnelSession) bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.tunnels == nil {
		tm.tunnels = make(map[string]*tunnelSession)
	}
	if _, exists := tm.tunnels[sess.id]; exists {
		return false
	}
	_, cancel := context.WithCancel(context.Background())
	sess.cancel = cancel
	tm.tunnels[sess.id] = sess
	return true
}

// has 这个 tunnel_id 上有会话(HandleOpen 拨号前的快速检查;并发的两次 open 由 add 兜底)。
func (tm *TunnelManager) has(tunnelID string) bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	_, exists := tm.tunnels[tunnelID]
	return exists
}

// HandleData 处理收到的隧道数据帧(WS → 远端 conn)。
func (tm *TunnelManager) HandleData(tunnelID string, data []byte) {
	tm.mu.Lock()
	sess, ok := tm.tunnels[tunnelID]
	tm.mu.Unlock()
	if !ok {
		return // 隧道已关闭或不存在,丢弃
	}
	sess.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)) // W4:写远端 deadline
	if _, err := sess.conn.Write(data); err != nil {
		log.Printf("[tunnel] 远端写失败 %s: %v", tunnelID, err)
		tm.Close(tunnelID, "write error")
	}
}

// Close 关闭指定隧道。
func (tm *TunnelManager) Close(tunnelID, reason string) {
	tm.mu.Lock()
	sess, ok := tm.tunnels[tunnelID]
	if ok {
		delete(tm.tunnels, tunnelID)
	}
	tm.mu.Unlock()
	if !ok {
		return
	}
	sess.cancel()
	sess.conn.Close()
	log.Printf("[tunnel] 关闭 %s: %s", tunnelID, reason)
}

// CloseAll 关闭所有隧道(连接断开时调用)。
func (tm *TunnelManager) CloseAll() {
	tm.mu.Lock()
	ids := make([]string, 0, len(tm.tunnels))
	for id := range tm.tunnels {
		ids = append(ids, id)
	}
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

// available 隧道功能是否可用(始终可用,纯标准库)。
func (tm *TunnelManager) available() bool { return true }

// 辅助:占位避免 websocket 未用 import(实际 Write 经 writeBin 回调)。
