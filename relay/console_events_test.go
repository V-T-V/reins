package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// captureSSW 把 handleSSE 写出来的字节原样留下、数 Flush 次数的 ResponseWriter(不经网络,拿到的就是线上的帧)。
type captureSSW struct {
	h       http.Header
	mu      sync.Mutex
	buf     bytes.Buffer
	flushes int
}

func newCaptureSSW() *captureSSW { return &captureSSW{h: http.Header{}} }

func (w *captureSSW) Header() http.Header { return w.h }
func (w *captureSSW) WriteHeader(int)     {}
func (w *captureSSW) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
func (w *captureSSW) Flush() {
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
}

func (w *captureSSW) snapshot() (string, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String(), w.flushes
}

// wait 等到写出的字节不少于 minBytes、Flush 不少于 minFlush(或超时),返回当时写出的全部内容与 Flush 次数。
// handler 一帧一次 Write,锁里整帧写完,所以等到的内容不会停在半帧上。
func (w *captureSSW) wait(t *testing.T, minBytes, minFlush int) (string, int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		body, flushes := w.snapshot()
		if len(body) >= minBytes && flushes >= minFlush {
			return body, flushes
		}
		if time.Now().After(deadline) {
			t.Fatalf("等 %d 字节 / %d 次 Flush 超时,只等到 %d 字节 / %d 次: %q", minBytes, minFlush, len(body), flushes, body)
		}
		time.Sleep(time.Millisecond)
	}
}

// helloFrame 等 hello 帧写完并返回它(含 sub_id 的那一帧,后面比对「只多了一帧」要用)。
func (w *captureSSW) hello(t *testing.T) string {
	t.Helper()
	body, _ := w.wait(t, 1, 1)
	if !strings.HasPrefix(body, "event: hello\ndata: {\"sub_id\":\"") || !strings.HasSuffix(body, "\"}\n\n") || strings.Count(body, "event: ") != 1 {
		t.Fatalf("hello 帧不对: %q", body)
	}
	return body
}

// TestConsoleStreamWritesTheExactFrame 一条事件经 /api/events 写出来的字节:event 行 + data 行(信封 agent_id / data / ts)
// + 空行,每帧写完 Flush 一次;载荷里的 < > & 照 JSON 编码器的规矩转义。渲染方式改过之后线上的字节不变——这里钉死。
func TestConsoleStreamWritesTheExactFrame(t *testing.T) {
	r := NewRelay(Config{Dev: true, Addr: ":0"})
	w := newCaptureSSW()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.handleSSE(w, httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx))
	hello := w.hello(t)

	const wantFrame = `event: task_result` + "\n" +
		`data: {"agent_id":"a1","data":{"task_id":"t1","success":true,"stdout":"a\u003cb\u0026c"},"ts":1700000000000}` + "\n\n"
	r.console.Broadcast(Event{Kind: proto.TypeTaskResult, AgentID: "a1",
		Payload: json.RawMessage(`{"task_id":"t1","success":true,"stdout":"a<b&c"}`), TS: 1700000000000})
	body, flushes := w.wait(t, len(hello)+len(wantFrame), 2)
	if body != hello+wantFrame {
		t.Fatalf("帧的字节变了:\n want %q\n  got %q", wantFrame, body[len(hello):])
	}
	if flushes != 2 {
		t.Fatalf("两帧(hello + 一条事件)该 Flush 两次,实际 %d 次", flushes)
	}
}

// TestConsoleStreamSkipsAnEventWhosePayloadIsNotJSON 载荷不是合法 JSON 的事件渲染不出帧:跳过它、连接不断、不算写失败,
// 后面的事件照常(与此前一致)。
func TestConsoleStreamSkipsAnEventWhosePayloadIsNotJSON(t *testing.T) {
	r := NewRelay(Config{Dev: true, Addr: ":0"})
	w := newCaptureSSW()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.handleSSE(w, httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx))
	hello := w.hello(t)

	r.console.Broadcast(Event{Kind: proto.TypeTaskProgress, AgentID: "a1", Payload: json.RawMessage(`{not json`), TS: 1})
	r.console.Broadcast(Event{Kind: proto.TypeAgentOffline, AgentID: "a1", TS: 2})
	const wantFrame = `event: agent_offline` + "\n" + `data: {"agent_id":"a1","data":null,"ts":2}` + "\n\n"
	body, _ := w.wait(t, len(hello)+len(wantFrame), 2)
	if body != hello+wantFrame {
		t.Fatalf("坏载荷之后该只有 agent_offline 这一帧:\n want %q\n  got %q", wantFrame, body[len(hello):])
	}
}

// TestConsoleStreamWithAKindFilterOnlyWritesTheKindsAskedFor ?events= 列了类型的连接:别的类型的事件不写;
// 要的类型照常写。
func TestConsoleStreamWithAKindFilterOnlyWritesTheKindsAskedFor(t *testing.T) {
	r := NewRelay(Config{Dev: true, Addr: ":0"})
	w := newCaptureSSW()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.handleSSE(w, httptest.NewRequest(http.MethodGet, "/api/events?events=task_result,agent_offline", nil).WithContext(ctx))
	hello := w.hello(t)

	for i := 0; i < 300; i++ {
		r.console.Broadcast(Event{Kind: proto.TypeShellOutput, AgentID: "a1", Payload: json.RawMessage(`{"o":"x"}`), TS: int64(i)})
	}
	r.console.Broadcast(Event{Kind: proto.TypeAgentOnline, AgentID: "a1", Payload: json.RawMessage(`{"agent_id":"a1"}`), TS: 301})
	const wantFrame = `event: task_result` + "\n" + `data: {"agent_id":"a1","data":{"task_id":"t1","success":true},"ts":302}` + "\n\n"
	r.console.Broadcast(Event{Kind: proto.TypeTaskResult, AgentID: "a1", Payload: json.RawMessage(`{"task_id":"t1","success":true}`), TS: 302})
	w.wait(t, len(hello)+len(wantFrame), 2)
	time.Sleep(50 * time.Millisecond) // 没订的类型若只是还没写出来(修前要经一个过滤协程),这点时间里也到了
	body, flushes := w.snapshot()
	if body != hello+wantFrame {
		t.Fatalf("只订 task_result / agent_offline 的连接写出了别的事件:\n got %q", body[len(hello):])
	}
	if flushes != 2 {
		t.Fatalf("两帧(hello + 一条 task_result)该 Flush 两次,实际 %d 次", flushes)
	}
}

// TestAKindFilteredConsoleSubscriptionIsNotStarvedByEventsItDidNotAskFor 只订 task_result 的控制台连接:别的类型的事件
// 再密也不该占它的通道、不该记成「它丢了事件」。修前(2027-01-02 下一轮第三批):带过滤的订阅是一条 64 格的原始通道 +
// 一个过滤协程——不要的事件先挤进通道再被协程丢掉;一阵别的类型的事件密集到来,通道被挤满,想要的那条反而投不进去,
// 而且记在 dropped 里(看起来像这个订阅者太慢)。
func TestAKindFilteredConsoleSubscriptionIsNotStarvedByEventsItDidNotAskFor(t *testing.T) {
	old := runtime.GOMAXPROCS(1) // 单 P:连发的 1000 条之间过滤协程插不进来,「通道被挤满」稳定复现
	defer runtime.GOMAXPROCS(old)
	r := NewRelay(Config{Dev: true, Addr: ":0"})
	subID, ch := r.consoleSubscription("task_result")
	defer r.console.Unsubscribe(subID)
	before := r.console.Dropped()
	for i := 0; i < 1000; i++ {
		r.console.Broadcast(Event{Kind: proto.TypeShellOutput, AgentID: "a1", Payload: json.RawMessage(`{"o":1}`), TS: int64(i)})
	}
	if grew := r.console.Dropped() - before; grew != 0 {
		t.Fatalf("没订 shell_output 的连接被记了 %d 条「丢弃」——它不要的事件不该进它的通道", grew)
	}
	r.console.Broadcast(Event{Kind: proto.TypeTaskResult, AgentID: "a1", Payload: json.RawMessage(`{"task_id":"t1"}`), TS: 1})
	select {
	case ev := <-ch:
		if ev.Kind != proto.TypeTaskResult {
			t.Fatalf("收到的该是 task_result,实际 %s", ev.Kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("想要的事件没送到(通道被它不要的事件挤满了)")
	}
}

// TestAKindFilteredConsoleSubscriptionStartsNoGoroutine 每条带过滤的控制台连接原先各起一个过滤协程(加两条通道);
// 现在条件在总线那一头判(SubscribeWhere),连接这边不再多协程。
func TestAKindFilteredConsoleSubscriptionStartsNoGoroutine(t *testing.T) {
	r := NewRelay(Config{Dev: true, Addr: ":0"})
	runtime.GC()
	before := runtime.NumGoroutine()
	ids := make([]string, 0, 16)
	for i := 0; i < 16; i++ {
		id, _ := r.consoleSubscription("task_result")
		ids = append(ids, id)
	}
	after := runtime.NumGoroutine()
	for _, id := range ids {
		r.console.Unsubscribe(id)
	}
	if grew := after - before; grew > 4 {
		t.Fatalf("16 条带过滤的订阅让协程数涨了 %d(每条连接不该再各起一个过滤协程)", grew)
	}
}
