package main

import (
	"bytes"
	"io"
	"log"
	"strings"
	"testing"
)

// TestEventBusDropLogThrottled 「订阅者队列满,丢弃事件」此前每个被丢的事件各记一行日志。
// stdout 实时块上线后 task_progress 每秒数帧:一个休眠标签页(队列已满)就能让 Relay 日志
// 以同样频率刷屏。丢弃仍逐个计数,日志限速。
func TestEventBusDropLogThrottled(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(io.Discard)
	lastDropLog.Store(0) // 包级限速状态:别的测试可能刚记过一行
	bus := NewEventBus()
	_, _ = bus.Subscribe(1)
	bus.Broadcast(Event{Kind: "task_progress"}) // 占住队列里唯一的位置
	for i := 0; i < 100; i++ {
		bus.Broadcast(Event{Kind: "task_progress"})
	}
	if d := bus.Dropped(); d != 100 {
		t.Fatalf("每个被丢的事件都要计数:期望 100,实际 %d", d)
	}
	if n := strings.Count(logs.String(), "[eventbus]"); n != 1 {
		t.Fatalf("连续 100 次丢弃应只记 1 行日志,实际 %d 行", n)
	}
}

// TestEventBusDropLogStillVisible 限速归限速,第一次丢弃必须记出来(不然丢事件无声无息)。
func TestEventBusDropLogStillVisible(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(io.Discard)
	lastDropLog.Store(0)
	bus := NewEventBus()
	_, _ = bus.Subscribe(1)
	bus.Broadcast(Event{Kind: "task_progress"})
	bus.Broadcast(Event{Kind: "task_result"})
	if n := strings.Count(logs.String(), "[eventbus]"); n != 1 {
		t.Fatalf("第一次丢弃应记 1 行日志,实际 %d 行", n)
	}
	if !strings.Contains(logs.String(), "task_result") {
		t.Fatalf("日志应写明被丢的事件类型: %s", logs.String())
	}
}
