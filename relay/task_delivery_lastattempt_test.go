package main

// 最后一次投递在路上时,别的路径又递了一次同一条任务(2026-12-31 Relay 架构优化 PR 4;重构前的行为锚里逮到的)。
// 修前投递次数的检查在占坑之前、按一份可能过期的读数直接判失败:第 MaxTaskAttempts 次投递已经占坑成功、帧还没写完,
// 另一条路径(重连补投 / reaper 重投 / 探测)读到「次数用完」,把 Agent 正在执行的任务改成 failed——
// 在途减成 0、存下一条「达到最大投递次数」的假结果;Agent 之后送回的真结果只落库、不再计指标 / 批次 / webhook。

import (
	"context"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// TestADeliveryThatLosesTheRaceOnTheLastAttemptDoesNotFailTheRunningTask
// 输掉竞争的那一次应当和平时一样报「已在路上」(没投出、没出错)、什么都不改。
func TestADeliveryThatLosesTheRaceOnTheLastAttemptDoesNotFailTheRunningTask(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	audit := lcAudit(t, r)
	failedBefore := lcMetric("tasks_failed")
	a := lcOnline(t, srv, r, "dc-last", func(string) {})
	task := proto.TaskRequest{TaskID: "dc-last", Type: proto.TaskPowerShell, AgentID: "dc-last", Timeout: 30}
	dcCreate(t, s, task, StatusPending, MaxTaskAttempts-1, "") // 前几次都被拒 / 回退过(次数不退):这是最后一次

	atWrite := make(chan struct{})
	release := make(chan struct{})
	dispatchWrite = func(conn *wsConn, ctx context.Context, env proto.Envelope) error {
		close(atWrite) // 占坑已经成功:dispatched / 第 MaxTaskAttempts 次
		<-release
		return conn.writeJSON(ctx, env)
	}
	t.Cleanup(func() { dispatchWrite = nil })
	conn := r.agents.Conn("dc-last")
	first := make(chan error, 1)
	go func() {
		_, err := r.dispatcher().Deliver(conn, task)
		first <- err
	}()
	select {
	case <-atWrite:
	case <-time.After(3 * time.Second):
		t.Fatal("第一次投递没有走到写帧")
	}
	if st, attempt := taskStatus(s, task.TaskID); st != StatusDispatched || attempt != MaxTaskAttempts {
		t.Fatalf("占坑之后应是 dispatched / %d 次,实际 %s / %d 次", MaxTaskAttempts, st, attempt)
	}

	delivered, err := r.dispatcher().Deliver(conn, task) // 另一条路径:同一条任务又递了一次
	close(release)
	select {
	case ferr := <-first:
		if ferr != nil {
			t.Fatalf("最后一次投递本身应当成功: %v", ferr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("第一次投递没有返回")
	}
	waitBacklog(t, "Agent 没收到任务帧", 3*time.Second, func() bool { return a.received(task.TaskID) == 1 })

	if delivered || err != nil {
		t.Errorf("输掉竞争的那一次应报「已在路上」(没投出、没出错),实际 投出=%v 错误=%v", delivered, err)
	}
	if st, attempt := taskStatus(s, task.TaskID); st != StatusDispatched || attempt != MaxTaskAttempts {
		t.Errorf("在路上、Agent 正在执行的任务不该被改成 %s(%d 次):应仍是 dispatched / %d 次", st, attempt, MaxTaskAttempts)
	}
	if got := r.agents.InFlight("dc-last"); got != 1 {
		t.Errorf("Agent 正在执行的任务应计在途:应为 1,实际 %d", got)
	}
	if res, _ := s.GetResult(task.TaskID); res != nil {
		t.Errorf("没有结局的任务不该有结果,实际 %+v", res)
	}
	if got := lcMetric("tasks_failed") - failedBefore; got != 0 {
		t.Errorf("没有任务失败,不该记 failed 指标,实际多了 %d", got)
	}
	if n := lcAuditCount(audit(), "task_max_attempts", task.TaskID); n != 0 {
		t.Errorf("没有判「达到最大投递次数」,不该记这条审计,实际 %d 条", n)
	}
}
