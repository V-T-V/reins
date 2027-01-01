package main

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 进度帧的归属校验不整条读任务记录(2027-01-01 下一轮 P1 第一项;基线见 task_scale_bench_test.go)。
//
// Agent 每送一块 stdout 就回一帧进度,每帧校验一次「这条任务是不是本连接的 Agent 的」。修前校验 = 整条读一次任务记录
// (bbolt 上一次整条 JSON 解码),解码出来的东西只用到 request.agent_id:任务体 1 MiB 时每帧约 6 毫秒 / 1 MB 分配。

// readCountingStore 数一数整条读任务记录(GetTask)被调了几次——包在真存储外面,别的照旧。
type readCountingStore struct {
	TaskStore
	gets atomic.Int64
}

func (c *readCountingStore) GetTask(taskID string) (*StoredTask, error) {
	c.gets.Add(1)
	return c.TaskStore.GetTask(taskID)
}

// progressBroadcasts 等一小会儿,数控制台收到的进度帧(别的帧不算)。
func progressBroadcasts(events <-chan Event, wait time.Duration) int {
	deadline := time.After(wait)
	n := 0
	for {
		select {
		case ev := <-events:
			if ev.Kind == proto.TypeTaskProgress {
				n++
			}
		case <-deadline:
			return n
		}
	}
}

// TestAProgressFramePassesWhenNothingIsPersisted 没开持久化时没有记录可查:进度帧照旧放行——归属校验只在开着持久化时做。
func TestAProgressFramePassesWhenNothingIsPersisted(t *testing.T) {
	r := NewRelay(Config{Dev: true})
	events, unsubscribe := rcSubscribe(t, r)
	defer unsubscribe()
	env, err := proto.NewEnvelope(proto.TypeTaskProgress, rcOwner, "relay", proto.TaskProgress{TaskID: "nostore-1", Step: "run"})
	if err != nil {
		t.Fatalf("构造进度帧: %v", err)
	}
	r.results().OnProgress(rcOwner, &env)
	if n := progressBroadcasts(events, 300*time.Millisecond); n != 1 {
		t.Fatalf("没开持久化时进度帧该照旧广播 1 次,实际 %d 次", n)
	}
}

// TestAProgressFrameChecksOwnershipWithoutReadingTheWholeTaskRecord 自己的任务回一帧进度:归属校验通过、控制台收到这一帧,
// 过程中不整条读任务记录;别的 Agent 拿同一个任务号回进度照旧丢弃。
func TestAProgressFrameChecksOwnershipWithoutReadingTheWholeTaskRecord(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "owner.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	counting := &readCountingStore{TaskStore: s}
	r := lcRelay(counting, rcOwner)
	r.agents.Register(proto.Register{AgentID: rcOther}, nil)
	events, unsubscribe := rcSubscribe(t, r)
	defer unsubscribe()

	id := "progress-owner-1"
	rcDispatched(t, r, rcOwner, id)
	env, err := proto.NewEnvelope(proto.TypeTaskProgress, rcOwner, "relay",
		proto.TaskProgress{TaskID: id, Step: "run", Message: "working", Percent: 10})
	if err != nil {
		t.Fatalf("构造进度帧: %v", err)
	}

	rcDrain(events)
	counting.gets.Store(0)
	r.results().OnProgress(rcOwner, &env)
	if n := counting.gets.Load(); n != 0 {
		t.Fatalf("自己任务的进度帧不该整条读任务记录(读任务体只为了拿一个 agent_id):GetTask 被调了 %d 次", n)
	}
	if n := progressBroadcasts(events, 300*time.Millisecond); n != 1 {
		t.Fatalf("自己任务的进度帧该广播给控制台 1 次,实际 %d 次", n)
	}

	rcDrain(events)
	r.results().OnProgress(rcOther, &env)
	if n := progressBroadcasts(events, 300*time.Millisecond); n != 0 {
		t.Fatalf("别的 Agent 拿同一个任务号回的进度帧该丢弃,实际广播了 %d 次", n)
	}
}
