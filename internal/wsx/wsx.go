// Package wsx WebSocket 优先级写引擎(单一真相源)。
//
// 架构短3:原 agent/wsconn.go 与 relay/server.go 各持一份逐字节相同的实现
// (writeItem/startWriter/writeControl/writeData),且已开始漂移。写路径的下一轮
// 修复必须记得改两处,漏一处就是只在某一端复现的幽灵 bug。现收敛为本包一份。
//
// 设计(弱网 A1/A2):
//   - P0(controlCh:心跳/ack)总先于 P1(dataCh:文件/隧道/结果)被消费 → 控制帧不被数据饿死
//   - 单 writer goroutine 写 → 无并发帧交错
//   - done channel 同步返回 Write error(保留"写失败检测"语义)
//   - ctx 取消即退出 writer;生产者在 ctx 超时后放弃等待,帧仍会随队列消费被写出
//     ("可能迟到但不会丢")
//   - writer 退出之后再投的没人写出、也没人回值:不等调用方的 ctx,立即回 ErrWriterClosed
//     (2026-12-24;见 Writer.wait)
package wsx

import (
	"context"
	"errors"
	"sync"

	"github.com/coder/websocket"
)

// donePool 复用 WriteControl/WriteData 每消息的同步 done channel
// (性能轮 2026-11-14:心跳/任务分发高频路径上 make(chan error,1) 是稳定分配)。
//
// 池化纪律(防迟到写污染):
//   - 调用方 取→投递→收→还;只有真正收到 writer 回值才还池
//   - ctx 先到期未收到则不还——writer goroutine 仍持有该 channel 引用,
//     还池后迟到的 err 写入会污染下一个使用者(假错误),宁可整只丢给 GC
//   - 投递失败(ctx 抢先)也还池:writer 从未见过它,安全
var donePool = sync.Pool{New: func() any { ch := make(chan error, 1); return &ch }}

func acquireDone() chan error   { return *donePool.Get().(*chan error) }
func releaseDone(ch chan error) { donePool.Put(&ch) }

// Item 一次写请求。
type Item struct {
	MsgType websocket.MessageType
	Data    []byte
	Done    chan error // 同步:writer goroutine 写完后回传 error
}

// ErrWriterClosed writer goroutine 已经退出(连接的 ctx 取消了):之后投进来的消息不会被写出。
var ErrWriterClosed = errors.New("wsx: writer 已退出,这条消息不会被写出")

// Writer 优先级写引擎(P0 控制 / P1 数据)。
type Writer struct {
	conn      *websocket.Conn
	controlCh chan Item
	dataCh    chan Item
	once      sync.Once
	finished  chan struct{} // writer goroutine 退出时关闭
}

// New 构造写引擎(control 缓冲 8 / data 缓冲 64)。必须在首次写之前 Start。
func New(conn *websocket.Conn) *Writer {
	return &Writer{
		conn:      conn,
		controlCh: make(chan Item, 8),
		dataCh:    make(chan Item, 64),
		finished:  make(chan struct{}),
	}
}

// Conn 返回底层连接(调用方 read/close 用;写必须经 WriteControl/WriteData)。
func (w *Writer) Conn() *websocket.Conn { return w.conn }

// Start 启动单 writer goroutine(P0 优先;幂等)。
func (w *Writer) Start(ctx context.Context) {
	w.once.Do(func() {
		go func() {
			defer close(w.finished)
			doWrite := func(item Item) {
				err := w.conn.Write(ctx, item.MsgType, item.Data)
				if item.Done != nil {
					item.Done <- err
				}
			}
			for {
				select {
				case item := <-w.controlCh:
					doWrite(item)
				case <-ctx.Done():
					return
				default:
					select {
					case item := <-w.controlCh:
						doWrite(item)
					case item := <-w.dataCh:
						doWrite(item)
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	})
}

// WriteControl 投 P0(高优先:心跳/ack)+ 同步等 Write 结果。
func (w *Writer) WriteControl(ctx context.Context, msgType websocket.MessageType, data []byte) error {
	done := acquireDone()
	select {
	case w.controlCh <- Item{msgType, data, done}:
	case <-w.finished:
		releaseDone(done) // 没投进去:writer 已经退出,它不会被写出、也不会被触碰,安全还池
		return ErrWriterClosed
	case <-ctx.Done():
		releaseDone(done) // 未投递,writer 不会触碰,安全还池
		return ctx.Err()
	}
	return w.wait(ctx, done)
}

// WriteData 投 P1(低优先:数据帧)+ 同步等 Write 结果。
func (w *Writer) WriteData(ctx context.Context, msgType websocket.MessageType, data []byte) error {
	done := acquireDone()
	select {
	case w.dataCh <- Item{msgType, data, done}:
	case <-w.finished:
		releaseDone(done) // 同上
		return ErrWriterClosed
	case <-ctx.Done():
		releaseDone(done) // 未投递,安全还池
		return ctx.Err()
	}
	return w.wait(ctx, done)
}

// wait 等这一条的回值:写完了回写的结果;writer 没写它就退出了回 ErrWriterClosed;调用方先到期回 ctx.Err()。
//
// writer 退出这一条不能少(2026-12-24):连接的 ctx 一取消 writer 就退了,可队列里、正要进队列的消息没人写出、
// 也没人回值——以前只能等到调用方自己的 ctx 超时。Relay 在 Agent 断线后给下载 / 上传的处理函数发「取消传输」
// 用的是 5 秒的 ctx,请求就有几率在断线之后多挂 5 秒(处理函数不返回,响应就不结束)。
func (w *Writer) wait(ctx context.Context, done chan error) error {
	select {
	case err := <-done:
		releaseDone(done)
		return err
	case <-w.finished:
		// writer 写完手头那一条才退出,所以回值要是在,它一定已经在了:按回值算——
		// 写成功了不能报成失败(调用方会当成没发出去,重发就重复了)
		select {
		case err := <-done:
			releaseDone(done)
			return err
		default:
		}
		releaseDone(done) // 它没被取走,writer 也退出了:没有谁还会往里写
		return ErrWriterClosed
	case <-ctx.Done():
		return ctx.Err() // 未收到不还池(writer 可能还在写,迟到的回值会污染下一个使用者,见 donePool)
	}
}
