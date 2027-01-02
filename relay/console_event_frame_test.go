package main

import (
	"encoding/json"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 2027-01-02 下一轮第三批:控制台连接的 SSE 帧每条事件只渲染一次、几条连接共用。这里钉住「共用」本身和
// 「没订阅者不建缓存」——帧的字节由 console_events_test.go 经 handleSSE 钉死。

// TestConsoleEventFrameIsRenderedOnceAndShared 同一条事件推给两条连接:两边的帧字节一样,而且是同一份
// (指向同一块内存)——渲染了一次,不是每条连接各来一遍。
func TestConsoleEventFrameIsRenderedOnceAndShared(t *testing.T) {
	bus := NewEventBus()
	id1, ch1 := bus.Subscribe(2)
	id2, ch2 := bus.Subscribe(2)
	defer bus.Unsubscribe(id1)
	defer bus.Unsubscribe(id2)
	bus.Broadcast(Event{Kind: proto.TypeTaskResult, AgentID: "a1", Payload: json.RawMessage(`{"task_id":"t1"}`), TS: 7})

	const want = `event: task_result` + "\n" + `data: {"agent_id":"a1","data":{"task_id":"t1"},"ts":7}` + "\n\n"
	a := <-ch1
	b := <-ch2
	fa, fb := consoleEventFrame(a), consoleEventFrame(b)
	if string(fa) != want || string(fb) != want {
		t.Fatalf("帧不对:\n want %q\n got1 %q\n got2 %q", want, fa, fb)
	}
	if &fa[0] != &fb[0] {
		t.Fatal("同一条事件推给两条连接,帧渲染了两份——应只渲染一次、两条连接共用同一份")
	}
}

// TestConsoleEventFrameWithoutTheBus 不是从总线下来的事件(测试 / 直接调用)没有缓存:照常渲染;同一事件值渲染两次各是各的。
func TestConsoleEventFrameWithoutTheBus(t *testing.T) {
	ev := Event{Kind: proto.TypeAgentOffline, AgentID: "a-1", TS: 3}
	const want = `event: agent_offline` + "\n" + `data: {"agent_id":"a-1","data":null,"ts":3}` + "\n\n"
	fa, fb := consoleEventFrame(ev), consoleEventFrame(ev)
	if string(fa) != want || string(fb) != want {
		t.Fatalf("帧不对:\n want %q\n got1 %q\n got2 %q", want, fa, fb)
	}
	if &fa[0] == &fb[0] {
		t.Fatal("没有缓存时两次渲染该各是各的字节")
	}
	if ev.frame != nil {
		t.Fatal("渲染不该给事件值本身挂缓存")
	}
}

// TestConsoleEventFrameNilForABadPayload 载荷不是合法 JSON:渲染不出帧(返回 nil),不 panic。
func TestConsoleEventFrameNilForABadPayload(t *testing.T) {
	if f := consoleEventFrame(Event{Kind: proto.TypeTaskProgress, AgentID: "a1", Payload: json.RawMessage(`{not json`)}); f != nil {
		t.Fatalf("坏载荷该渲染不出帧,实际 %q", f)
	}
}

// TestBroadcastAllocatesOnlyForConsoleSubscribers 帧缓存只给控制台连接(全量订阅)建:总线上没有订阅者、或只开着
// 按任务订阅的流时,广播一次都不分配;开着控制台连接时每条事件至多分配一次(缓存的外壳)。
func TestBroadcastAllocatesOnlyForConsoleSubscribers(t *testing.T) {
	bus := NewEventBus()
	ev := Event{Kind: proto.TypeTaskProgress, AgentID: "a1", TaskID: "t1", Payload: json.RawMessage(`{"task_id":"t1"}`), TS: 1}
	if n := testing.AllocsPerRun(200, func() { bus.Broadcast(ev) }); n != 0 {
		t.Fatalf("没有订阅者时每条事件分配了 %.0f 次", n)
	}
	// 一条按任务订阅的流(条件不成立、不投)和一条按类型订阅的连接(同上):都不是全量订阅,不建缓存
	id1, _ := bus.SubscribeWhere(1, func(e Event) bool { return e.TaskID == "nope" })
	id2, _ := bus.SubscribeWhere(1, func(e Event) bool { return e.Kind == "nope" })
	defer bus.Unsubscribe(id1)
	defer bus.Unsubscribe(id2)
	if n := testing.AllocsPerRun(200, func() { bus.Broadcast(ev) }); n != 0 {
		t.Fatalf("只开着按任务 / 按类型订阅的流时每条事件分配了 %.0f 次——缓存只该为控制台连接建", n)
	}
	id3, _ := bus.Subscribe(256) // 缓冲够大,200 条都进得去,不丢
	defer bus.Unsubscribe(id3)
	if n := testing.AllocsPerRun(200, func() { bus.Broadcast(ev) }); n > 1 {
		t.Fatalf("开着控制台连接时每条事件至多分配一次(缓存的外壳),实际 %.0f 次", n)
	}
}
