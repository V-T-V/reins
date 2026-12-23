package main

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// newQueue 构造一个独立 rQueue(不复用全局 resultQueue)。
func newQueue() *rQueue { return &rQueue{} }

func mkEnv(id string) proto.Envelope {
	env, _ := proto.NewEnvelope(proto.TypeTaskResult, "agent", "relay",
		proto.TaskResult{TaskID: id, Success: true})
	return env
}

// drain 取出全部待发送结果。只有用例用(用例之间清场);生产代码里发送走 flushTo,从来不整体取出——
// 整体取出再放回,半开连接上写不报错的话取出来的那批就永久丢了(P1-4)。
func (q *rQueue) drain() []pendingResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.results
	q.results = nil
	return out
}

// taskIDs 按顺序列出队列里各条结果对应的任务 ID(只读)。
func (q *rQueue) taskIDs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]string, 0, len(q.results))
	for _, it := range q.results {
		var tr proto.TaskResult
		if err := it.env.Decode(&tr); err == nil {
			out = append(out, tr.TaskID)
		}
	}
	return out
}

// deadConn 返回一条已经关掉的连接:往它上面写必失败。
func deadConn(t *testing.T) *wsConn {
	t.Helper()
	srv := startWSServer(t, func(env proto.Envelope) proto.Envelope {
		return proto.Envelope{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(srv), nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil,无需关闭
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	wc := newWSConn(c)
	wc.startWriter(context.Background())
	c.CloseNow()
	return wc
}

// liveConn 返回一条通的连接,收到的每条结果经 ch 报出来(带缓冲,慢了也不挡服务端)。
func liveConn(t *testing.T) (*wsConn, <-chan string) {
	t.Helper()
	got := make(chan string, 64)
	srv := startWSServer(t, func(env proto.Envelope) proto.Envelope {
		if env.Type == proto.TypeTaskResult {
			var tr proto.TaskResult
			if err := env.Decode(&tr); err == nil {
				got <- tr.TaskID
			}
		}
		return proto.Envelope{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(srv), nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil,无需关闭
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	wc := newWSConn(c)
	wc.startWriter(context.Background())
	return wc, got
}

// TestQueuePopHeadEmptyNoPanic 空队 popHead 不 panic,返回零值。
func TestQueuePopHeadEmptyNoPanic(t *testing.T) {
	q := newQueue()
	item := q.popHead()
	if item.env.ID != "" {
		t.Fatalf("空队 popHead 应返回零值, got ID=%q", item.env.ID)
	}
}

// TestQueuePeekHeadEmptyFalse 空队 peekHead 返回 false。
func TestQueuePeekHeadEmptyFalse(t *testing.T) {
	q := newQueue()
	if _, ok := q.peekHead(); ok {
		t.Fatal("空队 peekHead 应 false")
	}
}

// TestQueuePopHeadOrder popHead 维持 FIFO。
func TestQueuePopHeadOrder(t *testing.T) {
	q := newQueue()
	for _, id := range []string{"h1", "h2"} {
		q.enqueue(mkEnv(id))
	}
	first := q.popHead()
	second := q.popHead()
	var tr1, tr2 proto.TaskResult
	if first.env.Decode(&tr1) != nil || tr1.TaskID != "h1" {
		t.Errorf("first TaskID=%q 期望 h1", tr1.TaskID)
	}
	if second.env.Decode(&tr2) != nil || tr2.TaskID != "h2" {
		t.Errorf("second TaskID=%q 期望 h2", tr2.TaskID)
	}
	if q.len() != 0 {
		t.Errorf("len=%d 期望 0", q.len())
	}
}

// TestQueueFlushToDrainsOnSuccess flushTo 在 WS 可用时逐条发送成功后出队。
func TestQueueFlushToDrainsOnSuccess(t *testing.T) {
	var received int64
	srv := startWSServer(t, func(env proto.Envelope) proto.Envelope {
		if env.Type == proto.TypeTaskResult {
			atomic.AddInt64(&received, 1)
		}
		return proto.Envelope{}
	})
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(srv), nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil,无需关闭
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()
	wc := newWSConn(c)
	wc.startWriter(context.Background())

	q := newQueue()
	for i := 0; i < 5; i++ {
		q.enqueue(mkEnv("flush-" + strconv.Itoa(i)))
	}
	q.flushTo(wc)

	// 等服务器收到全部
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt64(&received) == 5 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := atomic.LoadInt64(&received); got != 5 {
		t.Fatalf("服务器应收到 5 条, 得到 %d", got)
	}
	if q.len() != 0 {
		t.Fatalf("flush 成功后队应空, len=%d", q.len())
	}
}

// TestQueueFlushToRetainsOnWriteFailure 写失败时结果留在队列(可靠交付核心不变量)。
func TestQueueFlushToRetainsOnWriteFailure(t *testing.T) {
	// 用一个立即关闭的 WS,使 writeBytes 失败
	srv := startWSServer(t, func(env proto.Envelope) proto.Envelope {
		return proto.Envelope{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(srv), nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil,无需关闭
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	wc := newWSConn(c)
	wc.startWriter(context.Background())
	c.CloseNow() // 立即关闭,后续写必失败

	q := newQueue()
	q.enqueue(mkEnv("will-stay"))
	q.flushTo(wc)

	// 写失败 → 结果应仍在队列(最多 attempt 变化)
	if q.len() == 0 {
		t.Fatal("写失败后结果不应出队(可靠交付要求保留)")
	}
}

// TestQueueGivesUpOnTheHeadAfterTenFailedAttempts 「失败 10 次放弃」要真的生效:一条结果连着发不出去
// (多半是单条太大、慢链路上 10 秒发不完),不能把后面的结果全堵死。没到上限时照旧留着。
// 此前给队首副本上的计数器加一,队列里存的那份从来是 0——「放弃」是死代码,队首一条发不出去就永久堵住后面全部。
func TestQueueGivesUpOnTheHeadAfterTenFailedAttempts(t *testing.T) {
	wc := deadConn(t)
	q := newQueue()
	for _, id := range []string{"stuck", "next", "last"} {
		q.enqueue(mkEnv(id))
	}
	for i := 1; i < maxFlushAttempts; i++ {
		q.flushTo(wc)
		if got := strings.Join(q.taskIDs(), ","); got != "stuck,next,last" {
			t.Fatalf("第 %d 次失败后队列变成 [%s]:没到上限不该丢", i, got)
		}
	}
	q.flushTo(wc) // 第 maxFlushAttempts 次
	if got := strings.Join(q.taskIDs(), ","); got != "next,last" {
		t.Fatalf("连着 %d 次发不出去之后队列是 [%s],期望丢掉队首、给后面的让路", maxFlushAttempts, got)
	}

	// 连接恢复后,后面的照常按序送到
	live, got := liveConn(t)
	q.flushTo(live)
	for _, want := range []string{"next", "last"} {
		select {
		case id := <-got:
			if id != want {
				t.Errorf("收到 %s,期望 %s", id, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("没收到 %s", want)
		}
	}
	if q.len() != 0 {
		t.Fatalf("都送到之后队应空, len=%d [%s]", q.len(), strings.Join(q.taskIDs(), ","))
	}
}

// TestQueueSurvivesLongOutages 断线期间反复尝试、中间夹着新结果:每一条的失败次数各算各的,
// 一条结果只在「它自己当队首时」累计失败——不掉队、不串号。
func TestQueueSurvivesLongOutages(t *testing.T) {
	wc := deadConn(t)
	q := newQueue()
	q.enqueue(mkEnv("a"))
	for i := 0; i < maxFlushAttempts-1; i++ { // a 累计到上限前一次
		q.flushTo(wc)
	}
	q.enqueue(mkEnv("b"))
	q.flushTo(wc) // a 的第 maxFlushAttempts 次:丢;本次 flush 到此为止
	if got := strings.Join(q.taskIDs(), ","); got != "b" {
		t.Fatalf("队列是 [%s],期望只剩 b", got)
	}
	for i := 1; i < maxFlushAttempts; i++ { // b 自己的失败次数从 0 起算
		q.flushTo(wc)
	}
	if got := strings.Join(q.taskIDs(), ","); got != "b" {
		t.Fatalf("b 的失败次数不该接着 a 的算:队列是 [%s]", got)
	}
	q.flushTo(wc)
	if q.len() != 0 {
		t.Fatalf("b 到了上限也该被丢掉, len=%d", q.len())
	}
}
