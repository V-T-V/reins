package executors

import (
	"bytes"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// stdout 实时外送的几个参数。
//
// interval 是两拍之间的最小间隔(帧率上限),也是稀疏输出的「最后一行」最多等多久:
// 只在 Write 里判断的话,一行之后隔五秒才来下一行,前一行得等到后一行到了才送得出去。
//
// maxChunk 是单帧上限:攒得再多也按块切,一条刷屏命令不会让 Relay 广播与 SSE 事件变成巨帧。
//
// maxPending 是还没送出去的最多攒多少,超出丢最旧的。链路比输出慢(或断了)时实时输出
// 跟不上是难免的,但不能跟着输出量无限涨;完整输出在结果里(结果自己也有上限,见 maxCaptureBytes)。
//
// sendBudget 是一轮外送的时间预算:progress 是同步网络写,链路卡住时一帧最多等 5 秒;
// Close 要把残片送完才返回结果,不设预算的话结果会被慢链路拖住。
const (
	streamFlushInterval = 150 * time.Millisecond
	streamMaxChunk      = 8 * 1024
	streamMaxPending    = 64 * 1024
	streamSendBudget    = 2 * time.Second
)

// stdoutTee 一边把子进程 stdout 原样攒进 buf(结果用),一边把收到的字节分块经 progress
// 外送(step=proto.StepStdout,实时输出用)。
//
// 此前 PowerShell / script 两个执行器都把 ProgressFunc 参数丢掉:stdout 全部攒到命令结束才随
// 结果返回,POST /api/tasks/stream 与 `reins logs tail` 因此只能等命令结束才看得到东西。
//
// 约定:
//   - 结果里的字节与不接 tee 时逐字节相同——外送是旁路,不改写、不过滤;
//   - Write 从不调用 progress(那是同步网络写,在 stdout 拷贝 goroutine 里调会拖住子进程),
//     外送只在 pump goroutine 与 Close 里进行;
//   - 块与块之间按顺序到达;没送出去的最多 streamMaxPending,超出丢最旧的;
//   - progress 为 nil 时就是普通缓冲(不起 goroutine);
//   - Close 把残片送完并停掉 pump;幂等;
//   - keep > 0 时写进 buf 的最多 keep 字节,之后只计数(结果帧有上限;外送不受影响)——
//     2026-12-27 第五轮第四十一批,见 capped.go。
type stdoutTee struct {
	buf      *bytes.Buffer
	progress ProgressFunc
	keep     int   // 写进 buf 的上限(字节);≤ 0 = 不设上限
	dropped  int64 // 超过 keep 之后丢掉的字节数(受 mu 保护)

	mu      sync.Mutex // 保护 pending / closed
	pending []byte
	closed  bool

	sendMu sync.Mutex // 串行化 progress 调用(pump 与 Close);持有期间不持 mu

	interval time.Duration
	budget   time.Duration
	wake     chan struct{} // Write 攒够一块时催一拍
	done     chan struct{} // Close 通知 pump 退出
	stopped  chan struct{} // pump 已退出
}

func newStdoutTee(buf *bytes.Buffer, progress ProgressFunc) *stdoutTee {
	return newStdoutTeeEvery(buf, progress, streamFlushInterval)
}

// newStdoutTeeKeeping 同 newStdoutTee,但写进 buf 的最多 keep 字节(之后只计数;旁路外送不受影响)。
func newStdoutTeeKeeping(buf *bytes.Buffer, progress ProgressFunc, keep int) *stdoutTee {
	t := newStdoutTee(buf, progress)
	t.keep = keep
	return t
}

// Dropped 超过 keep 之后丢掉的字节数。
func (t *stdoutTee) Dropped() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dropped
}

// keepWrite 写进 buf(不超过 keep)。调用方持有 mu。
func (t *stdoutTee) keepWrite(p []byte) {
	if t.keep <= 0 {
		t.buf.Write(p)
		return
	}
	room := t.keep - t.buf.Len()
	switch {
	case room <= 0:
		t.dropped += int64(len(p))
	case len(p) > room:
		t.buf.Write(p[:room])
		t.dropped += int64(len(p) - room)
	default:
		t.buf.Write(p)
	}
}

// newStdoutTeeEvery 同 newStdoutTee,外送间隔可指定(测试用;≤0 按 streamFlushInterval)。
// progress 为 nil 时就是普通缓冲。
func newStdoutTeeEvery(buf *bytes.Buffer, progress ProgressFunc, interval time.Duration) *stdoutTee {
	if interval <= 0 {
		interval = streamFlushInterval
	}
	t := &stdoutTee{buf: buf, progress: progress, interval: interval, budget: streamSendBudget}
	if progress == nil {
		return t
	}
	t.wake = make(chan struct{}, 1)
	t.done = make(chan struct{})
	t.stopped = make(chan struct{})
	go t.pump()
	return t
}

func (t *stdoutTee) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.keepWrite(p)
	if t.progress == nil || t.closed {
		return len(p), nil
	}
	t.pending = append(t.pending, p...)
	t.trimLocked()
	if len(t.pending) >= streamMaxChunk {
		select {
		case t.wake <- struct{}{}:
		default: // 已经有催过的那一拍没处理,不重复催
		}
	}
	return len(p), nil
}

// Close 补送残片并停掉 pump。在 Wait 返回之后、发送结果之前调用;幂等。
func (t *stdoutTee) Close() {
	if t.progress == nil {
		return
	}
	t.mu.Lock()
	already := t.closed
	t.closed = true
	t.mu.Unlock()
	if already {
		return
	}
	// 等在途的那一拍结束;pump 此后看到 closed 不再取新块,残片一定排在最后
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	t.sendPending(true)
	if t.done != nil { // 测试里直接构造的 tee 没有 pump
		close(t.done)
	}
}

func (t *stdoutTee) pump() {
	defer close(t.stopped)
	tick := time.NewTicker(t.interval)
	defer tick.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-t.wake:
		case <-tick.C:
		}
		t.sendPending(false)
	}
}

// sendPending 一块块外送直到 pending 见底或用完时间预算。final=false 是 pump 的一拍
// (已 Close 就不送);final=true 是 Close 的收尾。调用方持有 sendMu。
func (t *stdoutTee) sendPending(final bool) {
	start := time.Now()
	for {
		t.mu.Lock()
		if t.closed && !final {
			t.mu.Unlock()
			return
		}
		chunk := t.takeLocked()
		t.mu.Unlock()
		if chunk == "" {
			return
		}
		t.progress(proto.StepStdout, chunk, 0)
		if time.Since(start) > t.budget {
			return
		}
	}
}

// takeLocked 从 pending 头上取下一块:不超过 streamMaxChunk,要切时尽量切在换行处
// (单行超过上限时硬切)。调用方持有 mu。
func (t *stdoutTee) takeLocked() string {
	if len(t.pending) == 0 {
		return ""
	}
	end := len(t.pending)
	if end > streamMaxChunk {
		end = streamMaxChunk
		if nl := bytes.LastIndexByte(t.pending[:end], '\n'); nl >= 0 {
			end = nl + 1
		}
	}
	chunk := string(t.pending[:end]) // 复制出来:下面的搬运会覆盖同一块底层数组
	copy(t.pending, t.pending[end:])
	t.pending = t.pending[:len(t.pending)-end]
	return chunk
}

// trimLocked pending 超过 streamMaxPending 时丢最旧的,尽量丢到换行处(留下的从整行开始)。
func (t *stdoutTee) trimLocked() {
	drop := len(t.pending) - streamMaxPending
	if drop <= 0 {
		return
	}
	if nl := bytes.IndexByte(t.pending[drop:], '\n'); nl >= 0 && nl < streamMaxChunk {
		drop += nl + 1
	}
	copy(t.pending, t.pending[drop:])
	t.pending = t.pending[:len(t.pending)-drop]
}
