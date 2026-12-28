// Package wsx 测试——优先级写引擎(P0 control 恒先于 P1 data)。
//
// 用 httptest + coder/websocket 建立真实环回连接(loopback,无外部网络依赖),
// 逐项验证:
//   - 控制帧优先:data 队列先堆满后投 control,control 帧仍先到对端
//   - Done 回传:写成功返回 nil,连接关闭后返回错误
//   - ctx 取消:WriteControl/WriteData 立即返回 ctx.Err
//   - writer 已退出:之后的投递立即回 ErrWriterClosed,不等调用方的 ctx 超时
//   - Start 幂等:重复 Start 不会启动第二个 writer(帧不重复)
package wsx

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// newLoopback 建立一条真实 WS 环回连接,server 侧包成 *Writer。
// 返回 writer(服务侧)、client(客户端直连)、cleanup。
func newLoopback(t *testing.T) (*Writer, *websocket.Conn, func()) {
	t.Helper()
	var srvW *Writer
	ready := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		srvW = New(c)
		close(ready)
		// 阻塞持住 handler 直到测试结束(连接由 cleanup 关闭)。
		<-req.Context().Done()
	})
	srv := httptest.NewServer(mux)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil) //nolint:bodyclose // 成功时 resp.Body 为 nil
	if err != nil {
		srv.Close()
		t.Fatalf("dial: %v", err)
	}
	client.SetReadLimit(1 << 20)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("server side never accepted")
	}
	cleanup := func() {
		cancel()
		// CloseNow 而不是 Close:Close 要等对端回关闭帧,服务侧这时没有谁在读,每条用例收尾都要白等 5 秒
		client.CloseNow()
		srv.Close()
	}
	return srvW, client, cleanup
}

// recvMsg 收一帧并返回 (type, data)。
func recvMsg(t *testing.T, c *websocket.Conn) (websocket.MessageType, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mt, data, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return mt, data
}

// TestControlPriorityOverData —— 核心语义:控制帧不被数据帧饿死。
//
// 构造:writer 阻塞在对端不读的 socket 写上(大帧打满 OS 缓冲),此时
// dataCh 积压若干数据帧,再投一个 control 帧;恢复读取后 control 帧
// 必须先于积压的数据帧到达(writer 每写完一帧回到 select 时,
// 外层非阻塞分支总是先消费 controlCh)。
func TestControlPriorityOverData(t *testing.T) {
	w, client, cleanup := newLoopback(t)
	defer cleanup()

	ctx := context.Background()
	w.Start(ctx)

	// 32×1MB = 32MB:必须远大于任何宿主的 socket 缓冲(CI runner 内核 wmem 可达数 MB,
	// 早期 8×256KB=2MB 版本在缓冲较大的机器上 writer 根本不阻塞,顺序断言必然翻转——
	// 2026-10-26 GitHub Actions 首跑即 flake 的真机制)。
	const frames = 32
	const frameSize = 1024 * 1024
	payload := bytes.Repeat([]byte("D"), frameSize)

	// 生产者:连发 32 个 1MB 数据帧(客户端先不读 → writer 尽快阻塞在写)。
	done := make(chan error, frames)
	go func() {
		for i := 0; i < frames; i++ {
			done <- w.WriteData(ctx, websocket.MessageBinary, payload)
		}
	}()
	// 等 writer 真正阻塞在 socket 写:第一批 WriteData 完成数停滞即说明
	// OS 发送缓冲已满(完成后帧也不再被写出)。32MB ≫ loopback/CI 缓冲。
	time.Sleep(300 * time.Millisecond)

	// 数据积压时投 control 帧(它入 controlCh 缓冲,不被 dataCh 排队阻塞)。
	ctrlErr := make(chan error, 1)
	go func() { ctrlErr <- w.WriteControl(ctx, websocket.MessageText, []byte("CTRL")) }()

	// 恢复读取,记录到达顺序(帧类型序列)。
	order := make(chan websocket.MessageType, frames+1)
	go func() {
		for i := 0; i < frames+1; i++ {
			mt, data, err := client.Read(ctx)
			if err != nil {
				return
			}
			_ = data
			order <- mt
		}
	}()

	// CTRL(text) 的序号必须 < 最后一个数据帧的序号:
	// 即 control 帧在仍有积压数据时被优先写出(P0 抢占 P1 队列)。
	ctrlIdx, lastDataIdx := -1, -1
	for i := 0; i < frames+1; i++ {
		mt := <-order
		if mt == websocket.MessageText {
			ctrlIdx = i
		} else {
			lastDataIdx = i
		}
	}
	if ctrlIdx == -1 {
		t.Fatal("control frame never arrived")
	}
	if ctrlIdx > lastDataIdx {
		t.Fatalf("control frame starved behind data backlog: ctrl idx=%d, last data idx=%d", ctrlIdx, lastDataIdx)
	}
	// 所有 WriteData/WriteControl 都应成功完成。
	if err := <-ctrlErr; err != nil {
		t.Fatalf("WriteControl: %v", err)
	}
	for i := 0; i < frames; i++ {
		if err := <-done; err != nil {
			t.Fatalf("WriteData %d: %v", i, err)
		}
	}
}

// TestWriteErrorPropagation —— 连接关闭后写必须报错(Done 语义:错误不吞)。
func TestWriteErrorPropagation(t *testing.T) {
	w, client, cleanup := newLoopback(t)
	defer cleanup()

	ctx := context.Background()
	w.Start(ctx)
	if err := w.WriteControl(ctx, websocket.MessageText, []byte("ok")); err != nil {
		t.Fatalf("first write should succeed: %v", err)
	}

	// 关闭客户端读侧 → 服务端写失败。coder/websocket 在对端关闭后
	// 后续 Write 返回错误;等待传播完成后断言非 nil。
	client.Close(websocket.StatusGoingAway, "")
	if err := w.WriteData(ctx, websocket.MessageText, []byte("boom")); err == nil {
		// 可能存在写缓冲尚未 flush 的窗口,重试一次确保传播。
		time.Sleep(100 * time.Millisecond)
		if err = w.WriteData(ctx, websocket.MessageText, []byte("boom2")); err == nil {
			t.Fatal("write after peer close must return error, got nil")
		}
	}
}

// TestContextCancel —— ctx 契约(2026-09-14 修订断言:原版 flaky)。
//
// 设计语义见 wsx.go 包注释:"ctx 取消即退出 writer;生产者在 ctx 超时后
// 放弃等待,帧仍会随队列消费被写出(可能迟到但不会丢)"。
//
// 两段确定性/非确定性分层:
//  1. [确定性] 调用方 ctx 已取消:WriteControl/WriteData 必返回 ctx.Err()——
//     投递 select(入队 vs ctx.Done)两分支殊途同归:入队后 waitDone 必选
//     ctx.Done(无 writer 回填 done),或投递时直接选 ctx.Done。
//  2. [契约] writer ctx 取消(Start 后 cancel):帧允许被 writer 迟到消费并
//     成功写出(返回 nil——"不会丢"),也允许 writer 已退出而由调用方超时
//     兜底(返回 err)。唯一保证:调用不挂死。
//
// 原断言"取消后必须返回错误"过强:cancel 与 writer 消费 controlCh 竞态
// (两处 select 多 ready case 随机选择)+ loopback 写 fast path 必成功,
// 在调度偏置下稳定返回 nil 而翻车——nil 本就是设计允许的行为。
func TestContextCancel(t *testing.T) {
	// --- 段 1:调用方 ctx 已取消(未 Start,无 writer)——确定性返回 ctx.Err ---
	w1, _, cleanup1 := newLoopback(t)
	defer cleanup1()
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if err := w1.WriteControl(cctx, websocket.MessageText, []byte("x")); err != context.Canceled {
		t.Fatalf("WriteControl with cancelled caller ctx: want context.Canceled, got %v", err)
	}
	if err := w1.WriteData(cctx, websocket.MessageText, []byte("x")); err != context.Canceled {
		t.Fatalf("WriteData with cancelled caller ctx: want context.Canceled, got %v", err)
	}

	// --- 段 2:writer ctx 取消——只锚定"不挂死"契约(nil/err 均合法) ---
	w2, _, cleanup2 := newLoopback(t)
	defer cleanup2()
	ctx, cancel := context.WithCancel(context.Background())
	w2.Start(ctx)
	cancel()

	wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wcancel()
	done := make(chan error, 2)
	go func() { done <- w2.WriteControl(wctx, websocket.MessageText, []byte("x")) }()
	go func() { done <- w2.WriteData(wctx, websocket.MessageText, []byte("x")) }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			// nil(迟到消费成功)/err(writer 已退出,调用方兜底)均为设计允许,不判值。
			_ = err
		case <-time.After(3 * time.Second):
			t.Fatal("Write after writer ctx cancelled must not block (deadlock)")
		}
	}
}

// TestCallerCtxExpiry —— 调用方 ctx 到期时投递等待立即放弃并返回 DeadlineExceeded。
// 构造:不 Start writer(无人消费,Done 永不回填),WriteControl 应由调用方
// 超时兜底返回,而不是永久阻塞。这是对"生产者必须传可取消 ctx"契约的锚定。
func TestCallerCtxExpiry(t *testing.T) {
	w, _, cleanup := newLoopback(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := w.WriteControl(ctx, websocket.MessageText, []byte("never-written"))
	if err == nil {
		t.Fatal("WriteControl without started writer should time out, got nil")
	}
	if err != context.DeadlineExceeded {
		t.Fatalf("want context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("caller ctx expiry should return promptly, took %v", elapsed)
	}
}

// TestStartIdempotent —— Start 调两次不产生双 writer(帧不重复)。
func TestStartIdempotent(t *testing.T) {
	w, client, cleanup := newLoopback(t)
	defer cleanup()

	ctx := context.Background()
	w.Start(ctx)
	w.Start(ctx) // 第二次必须是 no-op

	if err := w.WriteControl(ctx, websocket.MessageText, []byte("once")); err != nil {
		t.Fatalf("write: %v", err)
	}

	rctx, rcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer rcancel()
	mt, data, err := client.Read(rctx)
	if err != nil {
		t.Fatalf("read first frame: %v", err)
	}
	if mt != websocket.MessageText || string(data) != "once" {
		t.Fatalf("frame corrupted: type=%v data=%q", mt, data)
	}
	// 若 Start 不幂等(双 writer 各自从队列消费同一 Item?不可能重复消费,
	// 但双 writer 并发写会触发 coder/websocket 的并发写断言/帧交错)。
	// 此处再写一批帧验证顺序完好。
	for i := 0; i < 4; i++ {
		if err := w.WriteData(ctx, websocket.MessageBinary, []byte{byte(i)}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	for i := 0; i < 4; i++ {
		_, data := recvMsg(t, client)
		if len(data) != 1 || data[0] != byte(i) {
			t.Fatalf("frame %d corrupted: %v", i, data)
		}
	}
}

// waitWriterExit 等 writer goroutine 真的退出(连接的 ctx 取消之后)。
func waitWriterExit(t *testing.T, w *Writer) {
	t.Helper()
	select {
	case <-w.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("writer 没有在 ctx 取消之后退出")
	}
}

// bothWrites 两种投递各一次(控制队列 / 数据队列)。
var bothWrites = []struct {
	name string
	call func(w *Writer, ctx context.Context) error
}{
	{"WriteControl", func(w *Writer, ctx context.Context) error {
		return w.WriteControl(ctx, websocket.MessageText, []byte("late"))
	}},
	{"WriteData", func(w *Writer, ctx context.Context) error {
		return w.WriteData(ctx, websocket.MessageText, []byte("late"))
	}},
}

// TestWriteAfterWriterExitFailsFast writer 退出之后再投递:消息进得了队列,却没有谁会写出它、也没有谁回值。
// 修前只能等到调用方自己的 ctx 超时——Relay 在 Agent 断线后给下载 / 上传的处理函数发「取消传输」用的是 5 秒的 ctx,
// 请求有几率在断线之后多挂 5 秒(relay 的 TestDownloadEndsWhenTheAgentGoesAway 本地 6000 次里撞上 3 次,
// PR 的 CI 上也红过一次;栈显示处理函数卡在等 writer 回值)。
func TestWriteAfterWriterExitFailsFast(t *testing.T) {
	w, _, cleanup := newLoopback(t)
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	cancel()
	waitWriterExit(t, w)

	for _, c := range bothWrites {
		t.Run(c.name, func(t *testing.T) {
			cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer ccancel()
			start := time.Now()
			err := c.call(w, cctx)
			if !errors.Is(err, ErrWriterClosed) {
				t.Fatalf("writer 已经退出,应立即报 ErrWriterClosed;实际等了 %v 得到 %v(调用方的超时是 3 秒)", time.Since(start), err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("不该等调用方的 ctx 超时,耗时 %v", elapsed)
			}
		})
	}
}

// TestEnqueueIntoAFullQueueOfAnExitedWriterFailsFast 队列满了、writer 也退出了:投递这一步就该立即失败。
func TestEnqueueIntoAFullQueueOfAnExitedWriterFailsFast(t *testing.T) {
	w, _, cleanup := newLoopback(t)
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	cancel()
	waitWriterExit(t, w)
	// 直接把两个队列塞满(不走 Write*:writer 退了,那样投进去的不会有回值,测试收不干净)
	stuck := Item{MsgType: websocket.MessageText, Data: []byte("stuck")}
	for len(w.controlCh) < cap(w.controlCh) {
		w.controlCh <- stuck
	}
	for len(w.dataCh) < cap(w.dataCh) {
		w.dataCh <- stuck
	}

	for _, c := range bothWrites {
		t.Run(c.name, func(t *testing.T) {
			cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer ccancel()
			start := time.Now()
			err := c.call(w, cctx)
			if !errors.Is(err, ErrWriterClosed) {
				t.Fatalf("队列满、writer 已退出,应立即报 ErrWriterClosed;实际等了 %v 得到 %v(调用方的超时是 3 秒)", time.Since(start), err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("不该等调用方的 ctx 超时,耗时 %v", elapsed)
			}
		})
	}
}

// TestEnqueueIntoAFullQueueWithoutAWriterWaitsForTheCaller 对照:队列满、writer 没启动(也就没退出)——
// 这时没有别的办法,只能等调用方的 ctx,到期回的是 ctx.Err(),不是 ErrWriterClosed。
func TestEnqueueIntoAFullQueueWithoutAWriterWaitsForTheCaller(t *testing.T) {
	w, _, cleanup := newLoopback(t)
	defer cleanup()
	stuck := Item{MsgType: websocket.MessageText, Data: []byte("stuck")}
	for len(w.controlCh) < cap(w.controlCh) {
		w.controlCh <- stuck
	}
	for len(w.dataCh) < cap(w.dataCh) {
		w.dataCh <- stuck
	}

	for _, c := range bothWrites {
		t.Run(c.name, func(t *testing.T) {
			cctx, ccancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer ccancel()
			if err := c.call(w, cctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("writer 没退出、队列又满:应等调用方的 ctx 到期、回 DeadlineExceeded,实际 %v", err)
			}
		})
	}
}

// TestWaitReportsWhatActuallyHappened writer 退出那一刻,这一条的回值在就是写的结果(写成功了不能报成失败——
// 调用方会当成没发出去),不在就是 ErrWriterClosed;两种都不等调用方的 ctx。
func TestWaitReportsWhatActuallyHappened(t *testing.T) {
	w, _, cleanup := newLoopback(t)
	defer cleanup()
	close(w.finished) // 模拟 writer 已退出(不经 Start)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	done := acquireDone()
	done <- nil // writer 写成功了才退出
	if err := w.wait(ctx, done); err != nil {
		t.Fatalf("写成功了、writer 随后退出:应按回值算(成功),实际 %v", err)
	}
	done = acquireDone()
	writeErr := errors.New("write: connection reset")
	done <- writeErr
	if err := w.wait(ctx, done); !errors.Is(err, writeErr) {
		t.Fatalf("回值是写的错,应原样返回,实际 %v", err)
	}
	// 上面两种里「回值」和「writer 已退出」同时就绪,select 选哪个是随机的——各重复 40 遍,
	// 保证「走了已退出那个分支时也按回值算」这条路径真的被跑到过(概率上漏掉的可能是 2 的 −80 次方)
	for i := 0; i < 40; i++ {
		done = acquireDone()
		done <- nil
		if err := w.wait(ctx, done); err != nil {
			t.Fatalf("第 %d 遍:写成功了、writer 随后退出,应按回值算(成功),实际 %v", i, err)
		}
		done = acquireDone()
		done <- writeErr
		if err := w.wait(ctx, done); !errors.Is(err, writeErr) {
			t.Fatalf("第 %d 遍:回值是写的错,应原样返回,实际 %v", i, err)
		}
	}
	done = acquireDone()
	start := time.Now()
	if err := w.wait(ctx, done); !errors.Is(err, ErrWriterClosed) {
		t.Fatalf("没有回值、writer 已退出:应立即报 ErrWriterClosed,实际等了 %v 得到 %v(调用方的超时是 3 秒)", time.Since(start), err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("不该等调用方的 ctx 超时,耗时 %v", elapsed)
	}
}
