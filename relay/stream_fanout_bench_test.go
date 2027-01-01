package main

import (
	"encoding/json"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 单任务实时流的扇出基线(2027-01-01 下一轮 P1 第三项的「先量」;只量不改——要不要做、怎么做看数):
//
//   - POST /api/tasks/stream 给每个任务开一条 SSE,订阅事件总线之后照 handleStreamTask 的循环收事件——
//     不是自己任务的丢掉。总线是全量广播:别的任务的每一块 stdout 进度也会送到每一条流上,每条流为它
//     解码一次载荷(取 task_id)。同时开着的流越多、输出越密、块越大,白解码越多。
//   - BenchmarkTaskStreamDiscard:一条流为一个「不是自己的」事件花的功夫(解码载荷 + 比对 + 丢掉)。
//   - BenchmarkTaskStreamFanout:同时开着 N 条流,往总线广播一帧别的任务的进度,所有流处理完的平均耗时。
//
// 数记在 CHANGELOG 对应那一节;改了订阅方式之后拿同一组基准对照(B/op 与 allocs/op 最直白)。

// progressPayload 一帧 task_progress 的载荷(与 agent 发的同形):message 里放 chunkBytes 个字符。
func progressPayload(b *testing.B, taskID string, chunkBytes int) json.RawMessage {
	b.Helper()
	raw, err := json.Marshal(proto.TaskProgress{TaskID: taskID, Step: "stdout", Message: strings.Repeat("x", chunkBytes), Percent: 50})
	if err != nil {
		b.Fatal(err)
	}
	return raw
}

// benchmarkTaskStreamDiscard 一条流为一个「别的任务的」事件花的功夫:载荷是 chunkBytes。
func benchmarkTaskStreamDiscard(b *testing.B, chunkBytes int) {
	ev := Event{Kind: proto.TypeTaskProgress, AgentID: "other-agent", Payload: progressPayload(b, "other-task", chunkBytes), TS: 1}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if taskStreamWants(ev, "mine", "a1") {
			b.Fatal("别的任务的事件不该要")
		}
	}
}

// BenchmarkTaskStreamDiscard4k 常见的 stdout 块(4 KiB)。
func BenchmarkTaskStreamDiscard4k(b *testing.B) { benchmarkTaskStreamDiscard(b, 4<<10) }

// BenchmarkTaskStreamDiscard64k 大块(64 KiB)。
func BenchmarkTaskStreamDiscard64k(b *testing.B) { benchmarkTaskStreamDiscard(b, 64<<10) }

// benchmarkTaskStreamFanout streams 条任务流同时开着,各自照 handleStreamTask 的循环收事件(不是自己任务的丢掉、
// 是自己的计数);每轮往总线广播一帧别的任务的 stdout 进度(message 长 chunkBytes)。量「一帧事件、所有流处理完」
// 的平均耗时(含等各条流的协程把事件取走)。每帧被各条流处理掉几次作为 handled/frame 一并报出。
func benchmarkTaskStreamFanout(b *testing.B, streams, chunkBytes int) {
	r := NewRelay(Config{Dev: true})
	foreign := Event{Kind: proto.TypeTaskProgress, AgentID: "other-agent", Payload: progressPayload(b, "other-task", chunkBytes), TS: 1}
	var handled, mine atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < streams; i++ {
		subID, ch := r.subscribeTaskStream("mine-"+strconv.Itoa(i), "a1")
		defer r.console.Unsubscribe(subID)
		taskID := "mine-" + strconv.Itoa(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case ev, ok := <-ch:
					if !ok {
						return
					}
					if taskStreamWants(ev, taskID, "a1") {
						mine.Add(1)
					}
					handled.Add(1)
				}
			}
		}()
	}
	// 等各条流的协程都起来并阻塞在收事件上
	time.Sleep(50 * time.Millisecond)

	// 校准:一帧事件每条流处理几次(全量订阅是 1;按任务订阅是 0)——广播一帧,等到 handled 不再涨
	droppedBefore := r.console.Dropped()
	r.console.Broadcast(foreign)
	perStream := int64(-1)
	for still := 0; ; {
		time.Sleep(10 * time.Millisecond)
		now := handled.Load()
		if now == perStream {
			still++
			if still == 5 {
				perStream = now / int64(streams)
				break
			}
		} else {
			perStream, still = now, 0
		}
	}
	if r.console.Dropped() != droppedBefore {
		b.Fatalf("校准那一帧有流没收到(被当成慢消费者丢了 %d 次):基准量不准", r.console.Dropped()-droppedBefore)
	}
	if mine.Load() != 0 {
		b.Fatalf("别的任务的事件不该被任何一条流当成自己的: %d 次", mine.Load())
	}
	perFrame := perStream * int64(streams)

	// 每一帧都等所有流处理完再发下一帧:流解码一帧比总线广播一帧慢得多,连着发会把流的通道灌满、
	// 总线把后面的事件当慢消费者丢掉(那是 D7 的行为,不是这里要量的)。
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		before := handled.Load()
		r.console.Broadcast(foreign)
		for handled.Load() < before+perFrame {
			runtime.Gosched()
		}
	}
	b.StopTimer()

	close(stop)
	wg.Wait()
	if r.console.Dropped() != droppedBefore {
		b.Fatalf("计时期间有事件被当成慢消费者丢了 %d 次", r.console.Dropped()-droppedBefore)
	}
	b.ReportMetric(float64(perStream), "handled/stream")
	if mine.Load() != 0 {
		b.Fatalf("别的任务的事件不该被任何一条流当成自己的: %d 次", mine.Load())
	}
}

// BenchmarkTaskStreamFanout8x4k 8 条流,4 KiB 的块。
func BenchmarkTaskStreamFanout8x4k(b *testing.B) { benchmarkTaskStreamFanout(b, 8, 4<<10) }

// BenchmarkTaskStreamFanout32x4k 32 条流,4 KiB 的块。
func BenchmarkTaskStreamFanout32x4k(b *testing.B) { benchmarkTaskStreamFanout(b, 32, 4<<10) }

// BenchmarkTaskStreamFanout32x64k 32 条流,64 KiB 的块。
func BenchmarkTaskStreamFanout32x64k(b *testing.B) { benchmarkTaskStreamFanout(b, 32, 64<<10) }
