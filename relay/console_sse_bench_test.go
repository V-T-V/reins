package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 控制台事件流(GET /api/events)的扇出基线(2027-01-02 下一轮第三批的「先量」):
//
//   - 每个开着控制台页面的浏览器都是一条 /api/events 连接、全量订阅;Agent 的每一帧进度 / 终端输出都广播到
//     总线上,每条连接各渲染一次 SSE 帧(JSON 编码 + 拼帧)再写给客户端。开着的页面越多、输出越密、块越大,
//     同一条事件被重复渲染的次数越多。
//   - BenchmarkConsoleSSEFanout:一条事件推给 N 个控制台连接,从广播到全部 N 条连接写完的平均耗时
//     (handleSSE 真实的循环:收事件 → 渲染 → 写)。每条事件都等全部连接写完才发下一条。
//   - 写入落进只数字节的 ResponseWriter:这里量的是服务端的功夫,不含内核往 socket 写的那一步。
//
// 数记在 CHANGELOG 对应那一节;改了渲染方式之后拿同一组基准对照。

// benchSSW 只数字节的 ResponseWriter(实现 Flush):handler 每写完一帧计数就涨,基准靠它等所有连接处理完上一条。
type benchSSW struct {
	h http.Header
	n atomic.Int64
}

func (w *benchSSW) Header() http.Header         { return w.h }
func (w *benchSSW) WriteHeader(int)             {}
func (w *benchSSW) Write(p []byte) (int, error) { w.n.Add(int64(len(p))); return len(p), nil }
func (w *benchSSW) Flush()                      {}

func BenchmarkConsoleSSEFanout(b *testing.B) {
	for _, conns := range []int{1, 4, 16} {
		for _, size := range []int{512, 4096, 32768} {
			b.Run(fmt.Sprintf("%dx%dB", conns, size), func(b *testing.B) {
				benchmarkConsoleFanout(b, conns, size)
			})
		}
	}
}

func benchmarkConsoleFanout(b *testing.B, conns, size int) {
	b.Helper()
	r := NewRelay(Config{Dev: true, Addr: ":0"})
	payload := json.RawMessage(strconv.Quote(strings.Repeat("x", size-2))) // 合法 JSON,本身 size 字节
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ws := make([]*benchSSW, conns)
	for i := range ws {
		ws[i] = &benchSSW{h: http.Header{}}
		req := httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx)
		go r.handleSSE(ws[i], req)
	}
	seen := make([]int64, conns)
	wait := func(what string) {
		deadline := time.Now().Add(10 * time.Second)
		for i := range ws {
			for ws[i].n.Load() <= seen[i] {
				if time.Now().After(deadline) {
					b.Fatalf("%s:第 %d 条连接没写完(dropped=%d)", what, i, r.console.Dropped())
				}
				runtime.Gosched()
			}
			seen[i] = ws[i].n.Load()
		}
	}
	wait("hello")
	ev := Event{Kind: proto.TypeShellOutput, AgentID: "a1", Payload: payload, TS: 1}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.console.Broadcast(ev)
		wait("event")
	}
	b.StopTimer()
	if d := r.console.Dropped(); d != 0 {
		b.Fatalf("基准期间丢了 %d 条事件(数不对)", d)
	}
}
