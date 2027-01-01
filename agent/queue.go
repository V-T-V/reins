package main

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// resultQueue 缓存待发送的任务结果。
//
// 修复 R3(P1)：任务结果回流失败时，原实现仅记日志，结果永久丢失。
// 现在结果先进队列，发送成功才出队；连接断开重连后补发队列中的结果。
//
// 实现为内存队列（Agent 单进程，崩溃即重启，配合 Relay 的重投机制兜底）。
// 不落盘的原因：Agent 侧结果丢失的代价 < Relay 侧重投的开销，
// 且 Agent 重启后 Relay 会因心跳超时标记离线，pending 任务由 Relay 补投。
var resultQueue = &rQueue{}

type rQueue struct {
	mu      sync.Mutex
	results []pendingResult
	// flushMu 串行化 flushTo 调用(P2 修复)。
	// 防止 sendResult 和 connectAndServe 补发并发 flush 时,两者 peek 到同一 head 重复发送。
	flushMu sync.Mutex
}

type pendingResult struct {
	env     proto.Envelope
	addedAt time.Time
	attempt int
}

// maxQueueSize 结果队列硬上限(A4:弱网长断线防 OOM)。
const maxQueueSize = 1000

// maxFlushAttempts 同一条结果当队首时连续发送失败多少次就放弃,给后面的结果让路。
const maxFlushAttempts = 10

// enqueue 把结果入队。
func (q *rQueue) enqueue(env proto.Envelope) {
	q.mu.Lock()
	if len(q.results) >= maxQueueSize {
		q.results = q.results[1:]
		log.Printf("[queue] 结果队列满(>%d),丢弃最旧(依赖 Relay 重投兜底)", maxQueueSize)
	}
	q.results = append(q.results, pendingResult{env: env, addedAt: time.Now()})
	q.mu.Unlock()
}

// len 返回待发送结果数。
func (q *rQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.results)
}

// resultWriter 结果帧往哪儿写:flushTo 只用到连接的这一个方法。*wsConn 满足它;用例给一个可控的假连接
// (写帧卡住 / 按次成败),确定性地排出「写一条的期间队列被别人动了」这类先后。
type resultWriter interface {
	writeBytes(ctx context.Context, data []byte) error
}

// flushTo 把队列中结果尝试发送到 w。
//
// P1-4 修复:改为"逐条发送成功才出队"(peek+commit),不再先 drain 再 requeue。
// 原实现先 drain(取出全部),若 wc 在半开连接上 writeBytes 未立即报错,
// 已 drain 的结果会永久丢失。现在逐条发送,失败立即停止,结果留在队列等下次重连补发。
//
// P2 修复:整个 flush 用 flushMu 串行化,防止 sendResult 和 connectAndServe
// 并发调用时两者 peek 到同一 head 重复发送(SSE 收到重复 result)。
func (q *rQueue) flushTo(w resultWriter) {
	q.flushMu.Lock()
	defer q.flushMu.Unlock()
	for {
		item, ok := q.peekHead()
		if !ok {
			return
		}
		ctx, cancel := contextWithTimeout(10 * time.Second)
		data, err := marshalEnvelopeBytes(item.env)
		if err != nil {
			cancel()
			q.popHead() // 序列化失败的无可救药,丢弃
			continue
		}
		writeErr := w.writeBytes(ctx, data)
		cancel()
		if writeErr != nil {
			// 发送失败:留在队列,停止本次 flush(连接可能已断);累计到上限才丢掉队首
			q.noteWriteFailure()
			return
		}
		// 发送成功:出队
		q.popHead()
	}
}

// noteWriteFailure 记一次「队首发送失败」:失败次数记在队列里存的那一份上。
// 累计到 maxFlushAttempts 就丢掉它,给后面的结果让路。
//
// 此前是 `item.attempt++`——item 是 peekHead 给的副本,队列里存的那份从来是 0,
// 「超 10 次放弃」从来没生效过:一条发不出去的结果(单条太大、慢链路上 10 秒发不完)会把后面全部堵死。
// 每条结果的失败次数只在它自己当队首时累计,各算各的。
func (q *rQueue) noteWriteFailure() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.results) == 0 {
		return
	}
	q.results[0].attempt++
	if q.results[0].attempt < maxFlushAttempts {
		return
	}
	log.Printf("[queue] 结果 %s 连续 %d 次发不出去,放弃(给后面的结果让路;Relay 超时后会重投)",
		q.results[0].env.ID, maxFlushAttempts)
	q.results = q.results[1:]
}

// peekHead 查看队首但不移除。
func (q *rQueue) peekHead() (pendingResult, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.results) == 0 {
		return pendingResult{}, false
	}
	return q.results[0], true
}

// popHead 移除并返回队首。
func (q *rQueue) popHead() pendingResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.results) == 0 {
		return pendingResult{}
	}
	item := q.results[0]
	q.results = q.results[1:]
	return item
}
