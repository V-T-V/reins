package main

// 投递一条任务的契约(taskDispatcher.Deliver)——Relay 架构优化 PR 4(2026-12-31)。
// 这张表先在重构之前写好、按当时的投递原语跑绿(行为锚),投递收进模块之后原样绿;
// 其中「超过单帧上限、但已被别的路径投出去」一行是同一批里修掉的(修前会被判成失败,见 task_delivery_lastattempt_test.go)。
// 每一行 = 投递之前任务的一种处境 → 这次调用的结果、任务之后的样子、Agent 收到几帧。改了其中任何一格都得是有意的。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// deliverErrKind 把投递回报的错误归类(契约按类说,不按整句文案)。
func deliverErrKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errTaskNotWritten):
		return "没写出去"
	case errors.Is(err, errTaskTooLarge):
		return "超过单帧上限"
	case errors.Is(err, errTaskAlreadyDispatched):
		return "已被别的路径投递"
	case strings.Contains(err.Error(), "最大投递次数"):
		return "最大投递次数"
	case strings.Contains(err.Error(), "归属租户"):
		return "租户闸拒绝"
	case strings.Contains(err.Error(), "已被投递或终态"):
		return "不是排队中"
	default:
		return "其它:" + err.Error()
	}
}

// dcOnline 起一个假 Agent 并等它注册上;onTask 可以用 a 回帧。
func dcOnline(t *testing.T, srv *httptest.Server, r *Relay, onTask func(a *backlogAgent, id string)) *backlogAgent {
	t.Helper()
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "dc-agent", func(id string) {
		if onTask != nil {
			onTask(a, id)
		}
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("dc-agent") != nil })
	return a
}

// dcTask 一条普通任务。
func dcTask() proto.TaskRequest {
	return proto.TaskRequest{TaskID: "dc-1", Type: proto.TaskPowerShell, AgentID: "dc-agent", Timeout: 30}
}

// dcCreate 按给定的处境建记录(状态 / 次数 / 租户)。
func dcCreate(t *testing.T, s *Store, task proto.TaskRequest, status string, attempt int, tenant string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := s.CreateTask(StoredTask{Request: task, Status: status, Attempt: attempt, Tenant: tenant, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("建任务(%s / %d 次): %v", status, attempt, err)
	}
}

func TestDeliverContract(t *testing.T) {
	big, err := json.Marshal(b41BigPayload(17 << 20))
	if err != nil {
		t.Fatal(err)
	}
	acks := func(a *backlogAgent, id string) { a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: id}) }
	bigTask := func() proto.TaskRequest { // 任务体 17 MiB:超过单帧上限
		task := dcTask()
		task.Type = proto.TaskScript
		task.Payload = big
		return task
	}
	rows := []struct {
		name          string
		task          func() proto.TaskRequest
		onTask        func(a *backlogAgent, id string) // Agent 收到任务帧之后做什么(nil = 什么都不做)
		before        func(t *testing.T, s *Store, task proto.TaskRequest)
		calls         int    // 连着递几次(默认 1;第二次起每一条都已是「在路上」)
		wantDelivered bool   // 这次调用是不是真的把它投出去了
		wantErr       string // deliverErrKind
		wantStatus    string // 之后的状态
		wantAttempt   int    // 之后的投递次数
		wantInFlight  int64  // 之后的在途计数
		wantFrames    int    // Agent 收到几帧
		wantResult    string // 存下来的结果里应当含这句话("" = 不该有结果)
		wantFailed    int64  // failed 指标多了几(真判成失败才记)
	}{
		{
			name: "排队中的任务:投出去", task: dcTask,
			before:        func(t *testing.T, s *Store, task proto.TaskRequest) { dcCreate(t, s, task, StatusPending, 0, "") },
			wantDelivered: true, wantStatus: StatusDispatched, wantAttempt: 1, wantInFlight: 1, wantFrames: 1,
		},
		{
			name: "已在路上(连着递两次):第二次不算失败、不再发帧", task: dcTask, calls: 2,
			before:        func(t *testing.T, s *Store, task proto.TaskRequest) { dcCreate(t, s, task, StatusPending, 0, "") },
			wantDelivered: false, wantStatus: StatusDispatched, wantAttempt: 1, wantInFlight: 1, wantFrames: 1,
		},
		{
			name: "租户闸:acme 的任务经 admin 域连接", task: dcTask,
			before:  func(t *testing.T, s *Store, task proto.TaskRequest) { dcCreate(t, s, task, StatusPending, 0, "acme") },
			wantErr: "租户闸拒绝", wantStatus: StatusPending, wantAttempt: 0, wantInFlight: 0, wantFrames: 0,
		},
		{
			name: "超过单帧上限:不发帧,转 failed 并写明原因", task: bigTask,
			before:  func(t *testing.T, s *Store, task proto.TaskRequest) { dcCreate(t, s, task, StatusPending, 0, "") },
			wantErr: "超过单帧上限", wantStatus: StatusFailed, wantAttempt: 0, wantInFlight: 0, wantFrames: 0,
			wantResult: "任务体过大", wantFailed: 1,
		},
		{
			name: "超过单帧上限、但已被别的路径投出去:不碰,按「在路上」的说", task: bigTask,
			before:        func(t *testing.T, s *Store, task proto.TaskRequest) { dcCreate(t, s, task, StatusDispatched, 1, "") },
			wantDelivered: false, wantStatus: StatusDispatched, wantAttempt: 1, wantInFlight: 0, wantFrames: 0,
		},
		{
			name: "投递次数已用完(任务还在排队):不发帧,转 failed", task: dcTask,
			before: func(t *testing.T, s *Store, task proto.TaskRequest) {
				dcCreate(t, s, task, StatusPending, MaxTaskAttempts, "")
			},
			wantErr: "最大投递次数", wantStatus: StatusFailed, wantAttempt: MaxTaskAttempts, wantInFlight: 0, wantFrames: 0,
			wantResult: "达到最大投递次数", wantFailed: 1,
		},
		{
			name: "已是终态(已完成):报错、不改状态",
			task: dcTask,
			before: func(t *testing.T, s *Store, task proto.TaskRequest) {
				dcCreate(t, s, task, StatusCompleted, 1, "")
			},
			wantErr: "不是排队中", wantStatus: StatusCompleted, wantAttempt: 1, wantInFlight: 0, wantFrames: 0,
		},
		{
			name: "帧没写出去:回退成排队中,次数不退,不计在途",
			task: dcTask,
			before: func(t *testing.T, s *Store, task proto.TaskRequest) {
				dcCreate(t, s, task, StatusPending, 0, "")
				dispatchWrite = func(*wsConn, context.Context, proto.Envelope) error { return errors.New("连接已断") }
				t.Cleanup(func() { dispatchWrite = nil })
			},
			wantErr: "没写出去", wantStatus: StatusPending, wantAttempt: 1, wantInFlight: 0, wantFrames: 0,
		},
		{
			name: "帧其实到了、Agent 已认领,Relay 这头才拿到写失败:不拖回排队中",
			task: dcTask, onTask: acks,
			before: func(t *testing.T, s *Store, task proto.TaskRequest) {
				dcCreate(t, s, task, StatusPending, 0, "")
				writeForRealThenFail(t, s, task.TaskID, StatusAcknowledged)
			},
			wantErr: "没写出去", wantStatus: StatusAcknowledged, wantAttempt: 1, wantInFlight: 1, wantFrames: 1,
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			r, srv, s := newBacklogRelay(t)
			a := dcOnline(t, srv, r, row.onTask)
			task := row.task()
			row.before(t, s, task)
			calls := row.calls
			if calls == 0 {
				calls = 1
			}
			conn := r.agents.Conn("dc-agent")
			failedBefore := lcMetric("tasks_failed")
			var delivered bool
			var derr error
			for i := 1; i <= calls; i++ {
				delivered, derr = r.dispatcher().Deliver(conn, task)
				if i < calls && (!delivered || derr != nil) {
					t.Fatalf("第 %d 次应当投出去,实际 投出=%v 错误=%v", i, delivered, derr)
				}
			}
			// 帧是 Agent 那头的读循环记的:应当收到的等到为止,不应当收到的等一会儿再数
			if row.wantFrames > 0 {
				waitBacklog(t, "Agent 没收到任务帧", 3*time.Second, func() bool { return a.received(task.TaskID) >= row.wantFrames })
				time.Sleep(100 * time.Millisecond)
			} else {
				time.Sleep(200 * time.Millisecond)
			}
			st, attempt := taskStatus(s, task.TaskID)
			got := fmt.Sprintf("投出=%t 错误=%q 状态=%s/%d 次 在途=%d 帧=%d failed+%d",
				delivered, deliverErrKind(derr), st, attempt, r.agents.InFlight("dc-agent"), a.received(task.TaskID), lcMetric("tasks_failed")-failedBefore)
			want := fmt.Sprintf("投出=%t 错误=%q 状态=%s/%d 次 在途=%d 帧=%d failed+%d",
				row.wantDelivered, row.wantErr, row.wantStatus, row.wantAttempt, row.wantInFlight, row.wantFrames, row.wantFailed)
			if got != want {
				t.Errorf("投递的结果与契约不符\n应 %s\n实 %s", want, got)
			}
			res, err := s.GetResult(task.TaskID)
			if row.wantResult == "" {
				if err != nil || res != nil {
					t.Errorf("没有被判失败的任务不该有结果,实际 %+v(err %v)", res, err)
				}
			} else if err != nil || res == nil || !strings.Contains(res.Error, row.wantResult) {
				t.Errorf("结果里应写明「%s」,实际 %+v(err %v)", row.wantResult, res, err)
			}
		})
	}
}
