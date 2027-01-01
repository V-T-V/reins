package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 异步批量的重试与任务记录(2027-01-01 Relay 架构优化·下一轮第一批;复盘 P0 ①)。
//
// 修前:同一个目标每次重试都新建一条任务记录(任务号带尝试序号和纳秒戳)。上一次尝试没写出去的那条回退成排队中之后没人管——
// Agent 下次上线补投时被再投一次:批次已经报了结局的目标,命令又执行一遍;重试 N 次就留 N 条。
//
// 用例走真实链路:POST /api/batch(带重试)→ 批量引擎 → dispatchForBatch → Deliver;「把任务帧写进 WS」用 dispatchWrite
// 接缝按次失败(真把连接弄断的话,断开与重试谁先谁后要看调度)。

// retryRelay 真 Relay + 真 store(wrap 可以再包一层;要在 Agent 连上来之前换好——连接一建立,服务端那头就开始经 r.store 读)
// + 一个带 tag env=retry 的假 Agent(等它注册上)。
func retryRelay(t *testing.T, agentID string, wrap func(TaskStore) TaskStore) (*Relay, *httptest.Server, *Store, *wireAgent) {
	t.Helper()
	r, srv, s := newBacklogRelay(t)
	if wrap != nil {
		r.WithStore(wrap(s))
	}
	a := dialTaggedAgent(t, srv, agentID, map[string]string{"env": "retry"})
	waitBacklog(t, "Agent "+agentID+" 没注册上", 3*time.Second, func() bool { return r.agents.Conn(agentID) != nil })
	return r, srv, s, a
}

// postRetryBatch 经完整路由提交一个带重试的批次,返回 batch_id。
func postRetryBatch(t *testing.T, srv *httptest.Server, retries int) string {
	t.Helper()
	body := `{"tag":"env=retry","type":"powershell","payload":{"command":"Get-Date"},"timeout":10,"max_retries":` + strconv.Itoa(retries) + `}`
	resp, err := http.Post(srv.URL+"/api/batch", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("提交批次失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("提交批次应 202,实际 %d", resp.StatusCode)
	}
	var started struct {
		BatchID string `json:"batch_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&started); err != nil || started.BatchID == "" {
		t.Fatalf("拿不到 batch_id: %v %+v", err, started)
	}
	return started.BatchID
}

// batchFinished 等批次结束,返回终态快照。
func batchFinished(t *testing.T, srv *httptest.Server, batchID string) map[string]any {
	t.Helper()
	return waitWireBatch(t, srv, batchID, func(s map[string]any) bool { return s["status"] == "finished" })
}

// assertNothingLeftQueued 批次结束之后这个目标名下不该再有排队中的任务——模拟 Agent 上线补投(OnConnect 把它名下
// 排队中的任务全部投出去):在途计数不变、Agent 也收不到新的任务帧。
func assertNothingLeftQueued(t *testing.T, r *Relay, a *wireAgent, what string) {
	t.Helper()
	if pending := r.dispatcher().pendingTasksFor(a.id); len(pending) != 0 {
		ids := make([]string, 0, len(pending))
		for _, p := range pending {
			ids = append(ids, p.Request.TaskID)
		}
		t.Errorf("%s:这个 Agent 名下还留着 %d 条排队中的任务,一上线就会被执行:%v", what, len(pending), ids)
	}
	before := r.agents.InFlight(a.id)
	r.dispatcher().OnConnect(a.id)
	if after := r.agents.InFlight(a.id); after != before {
		t.Errorf("%s:上线补投又投出去 %d 条(在途 %d → %d)", what, after-before, before, after)
	}
	select {
	case extra := <-a.got:
		t.Errorf("%s:Agent 又收到了一条任务 %s——批次里那个目标的命令会再执行一遍", what, extra)
	case <-time.After(400 * time.Millisecond):
	}
}

// TestABatchRetryDeliversTheSameTaskRecord 重试成功:第一次没写出去(连接断了),重试那次投成了——这个目标名下只有一条
// 任务记录(重试投的就是它),批次结束之后队列里没有它。
func TestABatchRetryDeliversTheSameTaskRecord(t *testing.T) {
	r, srv, _, a := retryRelay(t, "w-retry", nil)
	var writes atomic.Int32
	dispatchWrite = func(conn *wsConn, ctx context.Context, env proto.Envelope) error {
		if writes.Add(1) == 1 {
			return errors.New("连接已断") // 第一次没写出去
		}
		return conn.writeJSON(ctx, env)
	}
	t.Cleanup(func() { dispatchWrite = nil })

	id := postRetryBatch(t, srv, 1)
	got := a.waitTask(t)
	a.result(got, true, 0, "")
	snap := batchFinished(t, srv, id)
	if numOf(snap, "succeeded") != 1 || numOf(snap, "failed") != 0 || snap["success_rate"] != 1.0 {
		t.Fatalf("重试之后目标应成功 1 / 失败 0,实际 %v", snap)
	}
	if st := stateOf(snap, "w-retry"); st == nil || st["TaskID"] != got || st["Attempt"] != float64(2) {
		t.Fatalf("目标应记着重试那次的任务号与 2 次投递,实际 %v", st)
	}
	recs := b40TasksWithPrefix(t, r, "batch-"+id+"-")
	if len(recs) != 1 {
		statuses := make([]string, 0, len(recs))
		for _, x := range recs {
			statuses = append(statuses, x.Request.TaskID+":"+x.Status)
		}
		t.Errorf("重试成功之后,这个目标名下该只有一条任务记录,实际 %d 条:%v", len(recs), statuses)
	}
	if len(recs) == 1 && (recs[0].Request.TaskID != got || recs[0].Status != StatusCompleted || recs[0].Attempt != 2) {
		t.Errorf("重试投的应是同一条任务(两次投递都记在它身上,结果落盘 completed),实际 ID=%s 状态=%s 次数=%d;Agent 收到的是 %s",
			recs[0].Request.TaskID, recs[0].Status, recs[0].Attempt, got)
	}
	assertNothingLeftQueued(t, r, a, "重试成功之后")
}

// TestABatchTargetGivenUpLeavesNothingQueued 批次放弃一个目标(没开重试 / 重试用尽,每次都没写出去):批次报它失败,
// 它的任务记录转失败、写明原因、计入失败指标与审计,队列里不留东西——修前留下「重试次数 + 1」条排队中的记录,
// Agent 一上线就被执行那么多遍。
func TestABatchTargetGivenUpLeavesNothingQueued(t *testing.T) {
	for _, retries := range []int{0, 2} {
		t.Run(strconv.Itoa(retries)+" 次重试", func(t *testing.T) {
			r, srv, s, a := retryRelay(t, "w-giveup", nil)
			readAudit := lcAudit(t, r)
			failedBefore := lcMetric("tasks_failed")
			var allow atomic.Bool
			dispatchWrite = func(conn *wsConn, ctx context.Context, env proto.Envelope) error {
				if !allow.Load() {
					return errors.New("连接已断")
				}
				return conn.writeJSON(ctx, env)
			}
			t.Cleanup(func() { dispatchWrite = nil })

			id := postRetryBatch(t, srv, retries)
			snap := batchFinished(t, srv, id)
			if numOf(snap, "succeeded") != 0 || numOf(snap, "failed") != 1 || snap["success_rate"] != 0.0 {
				t.Fatalf("一次都没投出去:应失败 1 / 成功 0,实际 %v", snap)
			}
			if e := stateError(snap, "w-giveup"); !strings.Contains(e, "连接已断") {
				t.Fatalf("目标应写明最后一次的报错,实际 %q", e)
			}
			// 没投出去的那条记录:有始有终——只留一条,转失败,原因留得住(任务列表里查得到为什么不执行)
			taskID := batchTaskID(id, "w-giveup")
			if recs := b40TasksWithPrefix(t, r, "batch-"+id+"-"); len(recs) != 1 {
				t.Errorf("批次放弃的目标该只留一条任务记录,实际 %d 条", len(recs))
			}
			if st, n := taskStatus(s, taskID); st != StatusFailed || n != retries+1 {
				t.Errorf("放弃的记录应已失败、投递次数 %d(每次尝试记一次),实际 状态=%s 次数=%d", retries+1, st, n)
			}
			if res, _ := s.GetResult(taskID); res == nil || res.Success || !strings.Contains(res.Error, "连接已断") {
				t.Errorf("放弃的那条任务的结果应写明原因,实际 %+v", res)
			}
			// Relay 自己判的失败,和别的路径(超大 / 次数用尽)一样计指标、记审计
			if got := lcMetric("tasks_failed") - failedBefore; got != 1 {
				t.Errorf("放弃一个目标应计 1 次失败指标,实际 %d", got)
			}
			waitBacklog(t, "放弃的审计没落盘", 3*time.Second, func() bool {
				return lcAuditCount(readAudit(), "task_abandoned", taskID) == 1
			})
			allow.Store(true) // 连接恢复了:修前留下的那几条此刻会被上线补投全部投出去
			assertNothingLeftQueued(t, r, a, "批次放弃之后")
		})
	}
}

// TestABatchTargetWhoseRecordCannotBeStoredIsNotDispatched 建不出任务记录(磁盘满 / 库被锁):不投,重试也一样;
// 批次放弃它时没有记录可作废——不报错、不留东西、不计失败。
func TestABatchTargetWhoseRecordCannotBeStoredIsNotDispatched(t *testing.T) {
	fs := &failingCreateStore{failAgent: "w-nostore"}
	r, srv, _, a := retryRelay(t, "w-nostore", func(s TaskStore) TaskStore { fs.TaskStore = s; return fs })
	failedBefore := lcMetric("tasks_failed")

	id := postRetryBatch(t, srv, 1)
	snap := batchFinished(t, srv, id)
	if numOf(snap, "failed") != 1 || !strings.Contains(stateError(snap, "w-nostore"), "落盘失败") {
		t.Fatalf("记录写不进去:应失败 1、写明落盘失败,实际 %v", snap)
	}
	select {
	case extra := <-a.got:
		t.Errorf("没有记录的任务不该投给 Agent,收到了 %s", extra)
	case <-time.After(300 * time.Millisecond):
	}
	if n := len(b40TasksWithPrefix(t, r, "batch-"+id+"-")); n != 0 {
		t.Errorf("写不进去的记录不该留下,实际 %d 条", n)
	}
	if got := lcMetric("tasks_failed") - failedBefore; got != 0 {
		t.Errorf("没有记录可判失败,失败指标该不动,实际 +%d", got)
	}

	// 对照:存储恢复,同一个 Agent 的批次照常投递、照常完成
	fs.failAgent = ""
	id = postRetryBatch(t, srv, 0)
	got := a.waitTask(t)
	a.result(got, true, 0, "")
	if snap := batchFinished(t, srv, id); numOf(snap, "succeeded") != 1 {
		t.Fatalf("对照:存储恢复后应成功 1,实际 %v", snap)
	}
}

// TestAGivenUpBatchTargetWhoseFrameActuallyArrivedIsNotFailedAsPending 「没写出去」报错了,帧其实到了、Agent 也认领了:
// 批次放弃这个目标时它的记录已经在路上——不能当排队中的判失败(在跑的任务被标成失败、落一条假结果)。
// 批次这边不知道帧到了,按投递失败收尾;任务照常跑完。
func TestAGivenUpBatchTargetWhoseFrameActuallyArrivedIsNotFailedAsPending(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "w-arrived", func(id string) { a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: id}) })
	a.send(proto.TypeRegister, proto.Register{AgentID: "w-arrived", Hostname: "fake", OS: "windows/amd64",
		Capabilities: []string{proto.TaskPowerShell}, Tags: map[string]string{"env": "retry"}})
	waitBacklog(t, "Agent 没拿到标签", 3*time.Second, func() bool {
		info := r.findAgentByID("w-arrived")
		return info != nil && info.Tags["env"] == "retry"
	})
	readAudit := lcAudit(t, r)
	failedBefore := lcMetric("tasks_failed")
	dispatchWrite = func(conn *wsConn, ctx context.Context, env proto.Envelope) error {
		if err := conn.writeJSON(ctx, env); err != nil {
			return err
		}
		// 帧到了:等 Agent 的认领落盘,再向 Deliver 报「没写出去」(不在用例的 goroutine 上,超时只能回错误)
		var task proto.TaskRequest
		_ = env.Decode(&task)
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if st, _ := taskStatus(s, task.TaskID); st == StatusAcknowledged {
				break
			}
			if time.Now().After(deadline) {
				return errors.New("测试:Agent 一直没认领")
			}
		}
		return errors.New("写状态不明")
	}
	t.Cleanup(func() { dispatchWrite = nil })

	id := postRetryBatch(t, srv, 0) // 不重试:首轮失败就放弃
	snap := batchFinished(t, srv, id)
	if numOf(snap, "failed") != 1 {
		t.Fatalf("Relay 这头报了写失败,批次按投递失败收尾:应失败 1,实际 %v", snap)
	}
	taskID := batchTaskID(id, "w-arrived")
	if st, _ := taskStatus(s, taskID); st != StatusAcknowledged {
		t.Errorf("帧到了、Agent 认领了:记录应在路上(acknowledged),放弃不该把它改成 %s", st)
	}
	if n := r.agents.InFlight("w-arrived"); n != 1 {
		t.Errorf("在跑的任务占一个在途名额,实际 %d", n)
	}
	if res, _ := s.GetResult(taskID); res != nil {
		t.Errorf("在跑的任务不该被落一条失败结果,实际 %+v", res)
	}
	time.Sleep(300 * time.Millisecond) // 审计是异步落盘的
	if n := lcAuditCount(readAudit(), "task_abandoned", taskID); n != 0 {
		t.Errorf("没作废成(记录不在排队中)不该记放弃审计,实际 %d 条", n)
	}
	if got := lcMetric("tasks_failed") - failedBefore; got != 0 {
		t.Errorf("在跑的任务不该计失败指标,实际 +%d", got)
	}
	if n := a.received(taskID); n != 1 {
		t.Errorf("任务只该交给 Agent 一次,实际 %d 次", n)
	}

	// Agent 跑完:照常完成
	a.result(taskID)
	waitBacklog(t, "结果之后没有完成", 3*time.Second, func() bool { st, _ := taskStatus(s, taskID); return st == StatusCompleted })
}
