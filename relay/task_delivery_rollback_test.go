package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 「帧其实到了 Agent,Relay 这头才拿到写失败」的两条(2026-12-30 Relay 架构优化 PR 2)。
// 写超时、连接恰好在收尾时断,都会这样:写失败的回报是准确的「不知道写没写出去」,不是「没写出去」。
// 修前回退走 UpdateTaskStatus——它只挡终态,不看任务还在不在 dispatched;在途计数更是不看状态直接减。

// writeForRealThenFail 真的把帧写出去,等 waitBacklog 成立(= Relay 这头已经处理完 Agent 的回帧),再回报写失败。
func writeForRealThenFail(t *testing.T, s *Store, taskID, wantStatus string) {
	t.Helper()
	dispatchWrite = func(conn *wsConn, ctx context.Context, env proto.Envelope) error {
		if err := conn.writeJSON(ctx, env); err != nil {
			return err
		}
		waitBacklog(t, "Relay 没有处理完 Agent 对 "+taskID+" 的回帧", 3*time.Second, func() bool {
			st, _ := taskStatus(s, taskID)
			return st == wantStatus
		})
		return errors.New("写超时:连接在收尾时断了")
	}
	t.Cleanup(func() { dispatchWrite = nil })
}

// TestAWriteFailureReportedAfterTheAgentAckedDoesNotSendTheTaskAgain
// Agent 已经认领(ACK)的任务不能被写失败拖回 pending——拖回去就会再投一次、重复执行;在途也该还在。
func TestAWriteFailureReportedAfterTheAgentAckedDoesNotSendTheTaskAgain(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "rb-ack", func(id string) { a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: id}) })
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("rb-ack") != nil })
	task := proto.TaskRequest{TaskID: "rb-acked", Type: proto.TaskPowerShell, AgentID: "rb-ack", Timeout: 30}
	now := time.Now().UnixMilli()
	if err := s.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("建任务: %v", err)
	}
	writeForRealThenFail(t, s, task.TaskID, StatusAcknowledged)

	if _, err := r.dispatcher().Deliver(r.agents.Conn("rb-ack"), task); err == nil {
		t.Fatalf("写失败应当作投递失败回报给调用方")
	}
	time.Sleep(200 * time.Millisecond)

	if st, attempt := taskStatus(s, task.TaskID); st != StatusAcknowledged || attempt != 1 {
		t.Errorf("已被 Agent 认领的任务不该被写失败拖回 pending:应为 acknowledged / 1 次,实际 %s / %d 次", st, attempt)
	}
	if got := r.agents.InFlight("rb-ack"); got != 1 {
		t.Errorf("任务还在跑,在途应仍为 1,实际 %d", got)
	}
	if n := a.received(task.TaskID); n != 1 {
		t.Errorf("Agent 应只收到 1 次,实际 %d 次", n)
	}
}

// TestAWriteFailureReportedAfterTheTaskFinishedCountsTheInFlightSlotOnce
// 结果先到、写失败后到:结果那次已经把在途减掉了,回退不能再减——否则别的任务的在途被算少。
func TestAWriteFailureReportedAfterTheTaskFinishedCountsTheInFlightSlotOnce(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "rb-done", func(id string) {
		if id == "rb-finished" {
			a.result(id)
		}
	}) // 那一条一收到就回结果;另一条不回
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("rb-done") != nil })
	submitBacklogTask(t, r, s, "rb-done", "rb-still-running") // 另一条,一直在途
	task := proto.TaskRequest{TaskID: "rb-finished", Type: proto.TaskPowerShell, AgentID: "rb-done", Timeout: 30}
	now := time.Now().UnixMilli()
	if err := s.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("建任务: %v", err)
	}
	writeForRealThenFail(t, s, task.TaskID, StatusCompleted)

	if _, err := r.dispatcher().Deliver(r.agents.Conn("rb-done"), task); err == nil {
		t.Fatalf("写失败应当作投递失败回报给调用方")
	}
	time.Sleep(200 * time.Millisecond)

	if got := r.agents.InFlight("rb-done"); got != 1 {
		t.Errorf("另一条任务的在途不该被迟到的写失败带走:应为 1,实际 %d", got)
	}
	if st, _ := taskStatus(s, task.TaskID); st != StatusCompleted {
		t.Errorf("已完成的任务不该被改动:实际 %s", st)
	}
	if n := a.received(task.TaskID); n != 1 {
		t.Errorf("Agent 应只收到 1 次,实际 %d 次", n)
	}
}

// TestAWriteFailureBeforeTheFrameReachedTheAgentRollsTheDeliveryBack 对照:帧没写出去就失败(没人收到),
// 回退照旧——pending、次数不退、在途减回去。
func TestAWriteFailureBeforeTheFrameReachedTheAgentRollsTheDeliveryBack(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "rb-none", func(string) {})
	submitBacklogTask(t, r, s, "rb-none", "rb-unwritten")
	waitInFlight(t, r, "rb-none", 1, "下发之后")
	a.result("rb-unwritten")
	waitBacklog(t, "第一条没有完成", 3*time.Second, func() bool { st, _ := taskStatus(s, "rb-unwritten"); return st == StatusCompleted })
	waitInFlight(t, r, "rb-none", 0, "第一条完成之后")

	second := proto.TaskRequest{TaskID: "rb-fails", Type: proto.TaskPowerShell, AgentID: "rb-none", Timeout: 30}
	now := time.Now().UnixMilli()
	if err := s.CreateTask(StoredTask{Request: second, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("建任务: %v", err)
	}
	dispatchWrite = func(*wsConn, context.Context, proto.Envelope) error { return errors.New("连接已断") }
	t.Cleanup(func() { dispatchWrite = nil })

	if _, err := r.dispatcher().Deliver(r.agents.Conn("rb-none"), second); !errors.Is(err, errTaskNotWritten) {
		t.Fatalf("没写出去应带「没写出去」的标记,实际 %v", err)
	}
	if st, attempt := taskStatus(s, second.TaskID); st != StatusPending || attempt != 1 {
		t.Errorf("没写出去的投递应回退:应为 pending / 1 次(次数不退),实际 %s / %d 次", st, attempt)
	}
	if got := r.agents.InFlight("rb-none"); got != 0 {
		t.Errorf("没写出去的那次不计在途:应为 0,实际 %d", got)
	}
}
