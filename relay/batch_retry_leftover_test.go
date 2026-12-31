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

// retryRelay 真 Relay + 真 store + 一个带 tag env=retry 的假 Agent(等它注册上)。
func retryRelay(t *testing.T, agentID string) (*Relay, *httptest.Server, *wireAgent) {
	t.Helper()
	r, srv, _ := newBacklogRelay(t)
	a := dialTaggedAgent(t, srv, agentID, map[string]string{"env": "retry"})
	waitBacklog(t, "Agent "+agentID+" 没注册上", 3*time.Second, func() bool { return r.agents.Conn(agentID) != nil })
	return r, srv, a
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
	r, srv, a := retryRelay(t, "w-retry")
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

// TestABatchTargetGivenUpLeavesNothingQueued 重试用尽(每次都没写出去):批次报这个目标失败,队列里也不该留着它的任务——
// 修前重试 2 次留下 3 条排队中的记录,Agent 一上线就被执行 3 遍。
func TestABatchTargetGivenUpLeavesNothingQueued(t *testing.T) {
	r, srv, a := retryRelay(t, "w-giveup")
	var allow atomic.Bool
	dispatchWrite = func(conn *wsConn, ctx context.Context, env proto.Envelope) error {
		if !allow.Load() {
			return errors.New("连接已断")
		}
		return conn.writeJSON(ctx, env)
	}
	t.Cleanup(func() { dispatchWrite = nil })

	id := postRetryBatch(t, srv, 2)
	snap := batchFinished(t, srv, id)
	if numOf(snap, "succeeded") != 0 || numOf(snap, "failed") != 1 || snap["success_rate"] != 0.0 {
		t.Fatalf("一次都没投出去:应失败 1 / 成功 0,实际 %v", snap)
	}
	if e := stateError(snap, "w-giveup"); !strings.Contains(e, "连接已断") {
		t.Fatalf("目标应写明最后一次的报错,实际 %q", e)
	}
	// 没投出去的那条记录:有始有终——转失败,原因留得住(任务列表里查得到为什么不执行)
	recs := b40TasksWithPrefix(t, r, "batch-"+id+"-")
	if len(recs) != 1 || recs[0].Status != StatusFailed {
		statuses := make([]string, 0, len(recs))
		for _, x := range recs {
			statuses = append(statuses, x.Request.TaskID+":"+x.Status)
		}
		t.Errorf("批次放弃的目标该只留一条已失败的任务记录,实际 %d 条:%v", len(recs), statuses)
	}
	if len(recs) == 1 {
		res, _ := r.store.GetResult(recs[0].Request.TaskID)
		if res == nil || res.Success || !strings.Contains(res.Error, "连接已断") {
			t.Errorf("放弃的那条任务的结果应写明原因,实际 %+v", res)
		}
	}
	allow.Store(true) // 连接恢复了:修前留下的那几条此刻会被上线补投全部投出去
	assertNothingLeftQueued(t, r, a, "重试用尽之后")
}
