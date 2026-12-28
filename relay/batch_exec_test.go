package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 批次进度按任务的执行结果计数(2026-12-26 起,第五轮第三十一批)。
// 修前:投递函数不报错就把目标记成 succeeded——命令在 Agent 上跑失败了,批次照样「成功率 100%」、
// 在下发完的那一刻就 finished(真机:Start-Sleep 2; exit 3 → 批次报成功 1 / 失败 0)。

// newExecRelay 真 Relay + 路由 + 若干带 tag env=prod 的假 Agent(conn 非空;dispatchWrite 接缝让「把任务帧写进 WS」
// 恒成功):投递一定成功,任务的执行结果由用例经 onTaskResult 送回来。
func newExecRelay(t *testing.T, agentIDs ...string) (*Relay, *httptest.Server) {
	t.Helper()
	relay := NewRelay(Config{Token: "t"})
	for _, id := range agentIDs {
		relay.agents.Register(proto.Register{AgentID: id, Tags: map[string]string{"env": "prod"}}, &wsConn{})
	}
	dispatchWrite = func(_ *wsConn, _ context.Context, _ proto.Envelope) error { return nil }
	t.Cleanup(func() { dispatchWrite = nil })
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/batch", relay.handleBatchStart)
	mux.HandleFunc("GET /api/batch/{id}", relay.handleBatchStatus)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return relay, srv
}

// startBatch 提交一个批次(timeout 秒、不重试),返回 batch_id。
func startBatch(t *testing.T, srv *httptest.Server, timeoutSec int) string {
	t.Helper()
	body := `{"tag":"env=prod","type":"powershell","payload":{"command":"Get-Date"},"timeout":` + strconv.Itoa(timeoutSec) + `,"max_retries":0}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/batch", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer t")
	resp, err := srv.Client().Do(req)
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

// batchSnap 取一张进度快照。
func batchSnap(t *testing.T, srv *httptest.Server, batchID string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/batch/"+batchID, nil)
	req.Header.Set("Authorization", "Bearer t")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("取快照失败: %v", err)
	}
	defer resp.Body.Close()
	var snap map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("解析快照失败: %v", err)
	}
	return snap
}

// waitBatch 轮询到条件成立(上限 5 秒),返回那一张快照。
func waitBatch(t *testing.T, srv *httptest.Server, batchID string, cond func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var snap map[string]any
	for {
		snap = batchSnap(t, srv, batchID)
		if cond(snap) {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("等不到要的快照,最后一张: %v", snap)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stateOf 快照里某个 Agent 的那一项。
func stateOf(snap map[string]any, agentID string) map[string]any {
	items, _ := snap["states"].([]any)
	for _, it := range items {
		if st, ok := it.(map[string]any); ok && st["AgentID"] == agentID {
			return st
		}
	}
	return nil
}

func numOf(snap map[string]any, key string) float64 {
	v, _ := snap[key].(float64)
	return v
}

// deliverResult Agent 把一条任务的结局送回 Relay(走真实的 onTaskResult)。
func deliverResult(relay *Relay, agentID, taskID string, success bool, exitCode int) {
	res := proto.TaskResult{TaskID: taskID, Success: success, ExitCode: exitCode}
	if !success {
		res.Error = "exit status 3"
	}
	env, err := proto.NewEnvelope(proto.TypeTaskResult, agentID, "relay", res)
	if err != nil {
		return
	}
	relay.onTaskResult(agentID, &env)
}

// TestBatchWaitsForExecutionResults 投递成功不等于执行完:两个目标都投出去了,批次还在 running(succeeded 0);
// 一条失败一条成功之后才 finished,成功 1 / 失败 1 / 成功率 0.5。修前:投递完就 finished、succeeded=2。
func TestBatchWaitsForExecutionResults(t *testing.T) {
	relay, srv := newExecRelay(t, "a-1", "a-2")
	id := startBatch(t, srv, 10)
	snap := waitBatch(t, srv, id, func(s map[string]any) bool { return numOf(s, "dispatched") == 2 })
	if snap["status"] != "running" || numOf(snap, "succeeded") != 0 {
		t.Fatalf("命令还没出结果:批次应在 running、succeeded 0(修前:投递完就 finished、succeeded=2),实际 %v", snap)
	}
	t1, _ := stateOf(snap, "a-1")["TaskID"].(string)
	t2, _ := stateOf(snap, "a-2")["TaskID"].(string)
	deliverResult(relay, "a-1", t1, false, 3)
	snap = batchSnap(t, srv, id)
	if snap["status"] != "running" || numOf(snap, "failed") != 1 {
		t.Fatalf("一条失败之后批次还在等另一条:应 running、failed 1,实际 %v", snap)
	}
	deliverResult(relay, "a-2", t2, true, 0)
	snap = waitBatch(t, srv, id, func(s map[string]any) bool { return s["status"] == "finished" })
	if numOf(snap, "succeeded") != 1 || numOf(snap, "failed") != 1 || numOf(snap, "success_rate") != 0.5 {
		t.Fatalf("终态应成功 1 / 失败 1 / 成功率 0.5,实际 %v", snap)
	}
	st := stateOf(snap, "a-1")
	if st["Status"] != "failed" || !strings.Contains(st["Error"].(string), "3") {
		t.Fatalf("失败的目标应写明原因(退出码 3),实际 %v", st)
	}
}

// TestBatchFailedCommandIsNotSuccess 真机那一条:批次里唯一的命令失败了,批次是失败 1 / 成功率 0。修前成功 1 / 100%。
func TestBatchFailedCommandIsNotSuccess(t *testing.T) {
	relay, srv := newExecRelay(t, "a-1")
	id := startBatch(t, srv, 10)
	snap := waitBatch(t, srv, id, func(s map[string]any) bool { return numOf(s, "dispatched") == 1 })
	taskID, _ := stateOf(snap, "a-1")["TaskID"].(string)
	deliverResult(relay, "a-1", taskID, false, 3)
	snap = waitBatch(t, srv, id, func(s map[string]any) bool { return s["status"] == "finished" })
	if numOf(snap, "succeeded") != 0 || numOf(snap, "failed") != 1 || numOf(snap, "success_rate") != 0 {
		t.Fatalf("命令失败:应成功 0 / 失败 1 / 成功率 0,实际 %v", snap)
	}
}

// TestBatchCountsAResultThatBeatsTheDispatchReturn 结果比投递函数返回还早(Agent 几毫秒就回结果):只计一次、不漏。
func TestBatchCountsAResultThatBeatsTheDispatchReturn(t *testing.T) {
	relay, srv := newExecRelay(t, "a-1")
	var written atomic.Int32
	dispatchWritten = func(taskID string) {
		written.Add(1)
		deliverResult(relay, "a-1", taskID, true, 0)
	}
	t.Cleanup(func() { dispatchWritten = nil })
	id := startBatch(t, srv, 10)
	snap := waitBatch(t, srv, id, func(s map[string]any) bool { return s["status"] == "finished" })
	if written.Load() != 1 {
		t.Fatalf("应只投递一次,实际 %d", written.Load())
	}
	if numOf(snap, "succeeded") != 1 || numOf(snap, "failed") != 0 {
		t.Fatalf("抢在投递返回之前到的结果也要计上:应成功 1 / 失败 0,实际 %v", snap)
	}
}
