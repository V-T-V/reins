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

// rQueue 待发送的结果:排队中的 results,加上「正在写的那一条」。
//
// 正在写的那一条单独放在 sending 里,不在 results 里(2027-01-01 下一轮第三批)。修前它留在队首,flushTo 是
// 「看一眼队首 → 写(不持锁)→ 弹出此刻的队首」——写帧的期间(慢链路上一帧能写好几秒)结果还在往队列里进:
// 队列满了,上限丢掉「最旧的一条」正是正在写的那条;这一帧随后写失败,失败次数记到「此刻的队首」头上——是后面那条,
// 它自己一次都没发过,却替别人背了一次,之后自己只失败 9 次就会被放弃。
type rQueue struct {
	mu      sync.Mutex
	sending *pendingResult // 正在写的那一条:写成功 / 放弃了才清掉。入队、上限丢弃都碰不到它
	results []pendingResult
	// flushMu 串行化 flushTo 调用(P2 修复)。
	// 防止 sendResult 和 connectAndServe 补发并发 flush 时,两者取到同一条重复发送。
	flushMu sync.Mutex
}

type pendingResult struct {
	env     proto.Envelope
	addedAt time.Time
	// attempt 自己当「正在写的那一条」时连续写失败的次数,各算各的。
	// 正在写的那一条只有调用 flushTo 的 goroutine 拿得到(flushMu 串行),这个数不用加锁。
	attempt int
}

// maxQueueSize 结果队列硬上限(A4:弱网长断线防 OOM)——数的是排队中的,正在写的那一条不算。
const maxQueueSize = 1000

// maxFlushAttempts 同一条结果连续写失败多少次就放弃,给后面的结果让路。
const maxFlushAttempts = 10

// enqueue 把结果入队。
func (q *rQueue) enqueue(env proto.Envelope) {
	q.mu.Lock()
	if len(q.results) >= maxQueueSize {
		q.results = q.results[1:] // 只丢排队中的;正在写的那一条不在 results 里
		log.Printf("[queue] 结果队列满(>%d),丢弃排队中最旧的一条(正在写的那一条不动;依赖 Relay 重投兜底)", maxQueueSize)
	}
	q.results = append(q.results, pendingResult{env: env, addedAt: time.Now()})
	q.mu.Unlock()
}

// len 返回还没发完的结果数(排队中的 + 正在写的)。
func (q *rQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.sending != nil {
		return len(q.results) + 1
	}
	return len(q.results)
}

// resultWriter 结果帧往哪儿写:flushTo 只用到连接的这一个方法。*wsConn 满足它;用例给一个可控的假连接
// (写帧卡住 / 按次成败),确定性地排出「写一条的期间队列被别人动了」这类先后。
type resultWriter interface {
	writeBytes(ctx context.Context, data []byte) error
}

// flushTo 把队列中结果尝试发送到 w。
//
// P1-4 修复:改为"逐条发送成功才算完",不再先 drain 再 requeue。
// 原实现先 drain(取出全部),若 wc 在半开连接上 writeBytes 未立即报错,
// 已 drain 的结果会永久丢失。现在逐条发送,失败立即停止,结果留着等下次重连补发。
//
// P2 修复:整个 flush 用 flushMu 串行化,防止 sendResult 和 connectAndServe
// 并发调用时两者取到同一条重复发送(SSE 收到重复 result)。
//
// 每一条先放进「正在写」的位置(takeHead)再写:写成功才算完;写失败记它自己的次数,累计到上限放弃的也是它——
// 出队与记账都认这一条,不看「此刻队首是谁」。
func (q *rQueue) flushTo(w resultWriter) {
	q.flushMu.Lock()
	defer q.flushMu.Unlock()
	for {
		item := q.takeHead()
		if item == nil {
			return
		}
		ctx, cancel := contextWithTimeout(10 * time.Second)
		data, err := marshalEnvelopeBytes(item.env)
		if err != nil {
			cancel()
			q.release() // 序列化失败的无可救药,丢弃
			continue
		}
		writeErr := w.writeBytes(ctx, data)
		cancel()
		if writeErr == nil {
			q.release() // 发送成功:这一条到此为止
			continue
		}
		// 发送失败:留在「正在写」的位置,停止本次 flush(连接可能已断);
		// 一条结果连着发不出去(多半是单条太大、慢链路上 10 秒发不完)不能把后面的全堵死——累计到上限就放弃它,给后面的让路
		item.attempt++
		if item.attempt >= maxFlushAttempts {
			log.Printf("[queue] 结果 %s 连续 %d 次发不出去,放弃(给后面的结果让路;Relay 超时后会重投)",
				item.env.ID, maxFlushAttempts)
			q.release()
		}
		return
	}
}

// takeHead 取下一条来写:放进「正在写」的位置、从排队中的里拿掉。没有要发的返回 nil。
// 上一条写失败了还没放弃的,还是它(接着写它,失败次数才记在它身上)。
func (q *rQueue) takeHead() *pendingResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.sending != nil {
		return q.sending
	}
	if len(q.results) == 0 {
		return nil
	}
	item := q.results[0] // 复制一份:正在写的那一条不指着 results 的底层数组,队列怎么丢、怎么追加都碰不到它
	q.sending = &item
	q.results = q.results[1:]
	return q.sending
}

// release 「正在写的那一条」到此为止(写成功 / 放弃 / 只能丢弃),下一条才可以开始写。
func (q *rQueue) release() {
	q.mu.Lock()
	q.sending = nil
	q.mu.Unlock()
}
