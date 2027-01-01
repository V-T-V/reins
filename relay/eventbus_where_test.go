package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 事件总线按条件订阅(2027-01-01 下一轮 P1 第三项):单任务实时流靠它只收自己任务的事件。

// TestSubscribeWhereDeliversOnlyMatchingEvents 按条件订阅的只收到条件回 true 的事件;全量订阅的照收全部。
func TestSubscribeWhereDeliversOnlyMatchingEvents(t *testing.T) {
	bus := NewEventBus()
	_, all := bus.Subscribe(8)
	id, mine := bus.SubscribeWhere(8, func(ev Event) bool { return ev.TaskID == "t1" })
	defer bus.Unsubscribe(id)

	bus.Broadcast(Event{Kind: proto.TypeTaskProgress, TaskID: "t2", TS: 1})
	bus.Broadcast(Event{Kind: proto.TypeTaskProgress, TaskID: "t1", TS: 2})
	bus.Broadcast(Event{Kind: proto.TypeAgentOnline, AgentID: "a1", TS: 3})

	if n := len(drainEvents(t, all)); n != 3 {
		t.Fatalf("全量订阅应收到 3 帧,实际 %d", n)
	}
	got := drainEvents(t, mine)
	if len(got) != 1 || got[0].TaskID != "t1" || got[0].TS != 2 {
		t.Fatalf("按条件订阅应只收到 t1 的那一帧,实际 %+v", got)
	}
}

// TestSubscribeWhereDoesNotCountSkippedEventsAsDropped 不要的事件不进 channel,也不算「慢消费者丢弃」:
// 通道满了之后,不要的事件来多少丢弃计数都不动;来一个要的才 +1。
// (全量订阅时别的任务的事件会把通道灌满——单任务流自己的结果可能就是这么被挤掉的。)
func TestSubscribeWhereDoesNotCountSkippedEventsAsDropped(t *testing.T) {
	bus := NewEventBus()
	id, mine := bus.SubscribeWhere(1, func(ev Event) bool { return ev.TaskID == "t1" })
	defer bus.Unsubscribe(id)

	for i := 0; i < 5; i++ {
		bus.Broadcast(Event{Kind: proto.TypeTaskProgress, TaskID: "t1", TS: int64(i)})
	}
	if got := bus.Dropped(); got != 4 {
		t.Fatalf("缓冲 1 的订阅连收 5 帧要的事件应丢 4 帧,实际 %d", got)
	}
	for i := 0; i < 100; i++ {
		bus.Broadcast(Event{Kind: proto.TypeTaskProgress, TaskID: "other", TS: int64(i)})
	}
	if got := bus.Dropped(); got != 4 {
		t.Fatalf("不要的事件不该算丢弃:应仍是 4,实际 %d", got)
	}
	select {
	case ev := <-mine:
		if ev.TaskID != "t1" || ev.TS != 0 {
			t.Fatalf("通道里该是第一帧要的事件,实际 %+v", ev)
		}
	default:
		t.Fatal("要的事件应留在通道里")
	}
}

// TestSubscribeWhereStopsAfterUnsubscribe 退订之后不再投,返回的 channel 关上。
func TestSubscribeWhereStopsAfterUnsubscribe(t *testing.T) {
	bus := NewEventBus()
	id, mine := bus.SubscribeWhere(8, func(ev Event) bool { return true })
	bus.Unsubscribe(id)
	bus.Broadcast(Event{Kind: proto.TypeTaskProgress, TaskID: "t1", TS: 1})
	select {
	case ev, ok := <-mine:
		if ok {
			t.Fatalf("退订之后不该再收到事件,实际 %+v", ev)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("退订之后 channel 应当已关闭")
	}
}

// drainEvents 把 channel 里现有的事件都取出来(不等待)。
func drainEvents(t *testing.T, ch <-chan Event) []Event {
	t.Helper()
	var out []Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

// TestATaskStreamIgnoresAForgedEventCarryingItsTaskID 任务号对、上报者却不是这条任务的目标 Agent 的事件(别人冒充
// 这条任务号回的),以及根本不是任务事件的(Agent 上下线),都不进这条流——订阅条件两条都要对上。
func TestATaskStreamIgnoresAForgedEventCarryingItsTaskID(t *testing.T) {
	r := NewRelay(Config{Dev: true})
	subID, ch := r.subscribeTaskStream("ts-mine", rcOwner)
	defer r.console.Unsubscribe(subID)

	payload := json.RawMessage(`{"task_id":"ts-mine","step":"stdout","message":"forged"}`)
	r.console.Broadcast(Event{Kind: proto.TypeTaskProgress, AgentID: rcOther, TaskID: "ts-mine", Payload: payload, TS: 1})
	r.console.Broadcast(Event{Kind: proto.TypeTaskResult, AgentID: rcOther, TaskID: "ts-mine", Payload: payload, TS: 2})
	r.console.Broadcast(Event{Kind: proto.TypeAgentOnline, AgentID: rcOwner, TS: 3})
	r.console.Broadcast(Event{Kind: proto.TypeAgentOffline, AgentID: rcOwner, TS: 4})

	select {
	case ev := <-ch:
		t.Fatalf("冒充这条任务号的 / 不是任务的事件不该进这条流: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}
