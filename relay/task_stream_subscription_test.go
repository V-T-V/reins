package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 单任务实时流按任务订阅(2027-01-01 下一轮 P1 第三项;基线见 stream_fanout_bench_test.go)。
//
// POST /api/tasks/stream 的每条流此前订阅总线的全部事件:别的任务的每一块 stdout 进度也送到它这里,解码一次载荷、
// 发现不是自己的、丢掉——同时开着的流越多、输出越密、块越大,白解码越多。

// tsFrame 一帧 task_progress(step=stdout)或 task_result,from 这个 Agent 发给 Relay 的。
func tsFrame(t *testing.T, kind, from, id, text string) *proto.Envelope {
	t.Helper()
	var payload any
	if kind == proto.TypeTaskResult {
		payload = proto.TaskResult{TaskID: id, Success: true, Stdout: text}
	} else {
		payload = proto.TaskProgress{TaskID: id, Step: "stdout", Message: text}
	}
	env, err := proto.NewEnvelope(kind, from, "relay", payload)
	if err != nil {
		t.Fatalf("构造 %s 帧: %v", kind, err)
	}
	return &env
}

// TestATaskStreamIsOnlySentItsOwnTasksEvents 一条任务流的总线订阅只收到「这条任务、且上报者是它的目标 Agent」的事件:
// 别的任务的进度(同一个 Agent 的 / 别的 Agent 的)不送到它这里;自己的进度和结果照常到、按序。
// 事件都从真正的回流入口进(OnProgress / OnResult),广播那两头给事件盖任务号的动作也在被测之内。
func TestATaskStreamIsOnlySentItsOwnTasksEvents(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "stream.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := lcRelay(s, rcOwner)
	r.agents.Register(proto.Register{AgentID: rcOther}, nil)
	rcDispatched(t, r, rcOwner, "ts-mine")
	rcDispatched(t, r, rcOwner, "ts-sibling")
	rcDispatched(t, r, rcOther, "ts-foreign")
	subID, ch := r.subscribeTaskStream("ts-mine", rcOwner)
	defer r.console.Unsubscribe(subID)

	// 别的任务在往外送 stdout(同一个 Agent 的 / 别的 Agent 的),各 20 帧
	for i := 0; i < 20; i++ {
		r.results().OnProgress(rcOwner, tsFrame(t, proto.TypeTaskProgress, rcOwner, "ts-sibling", "chunk"))
		r.results().OnProgress(rcOther, tsFrame(t, proto.TypeTaskProgress, rcOther, "ts-foreign", "chunk"))
	}
	select {
	case ev := <-ch:
		t.Fatalf("不是这条任务的事件(%s)不该送到它的流上——修前总线全量广播,每来一个事件这条流都要解码一次载荷再丢掉", ev.Kind)
	case <-time.After(100 * time.Millisecond):
	}

	// 自己的:进度 2 帧、结果 1 帧,按序到
	for _, text := range []string{"line-1", "line-2"} {
		r.results().OnProgress(rcOwner, tsFrame(t, proto.TypeTaskProgress, rcOwner, "ts-mine", text))
	}
	r.results().OnResult(rcOwner, tsFrame(t, proto.TypeTaskResult, rcOwner, "ts-mine", "done"))
	want := []string{proto.TypeTaskProgress, proto.TypeTaskProgress, proto.TypeTaskResult}
	for i, kind := range want {
		select {
		case ev := <-ch:
			if ev.Kind != kind {
				t.Fatalf("第 %d 个事件应是 %s,实际 %s", i+1, kind, ev.Kind)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("自己任务的事件没送到流上(第 %d 个,应是 %s)", i+1, kind)
		}
	}
}
