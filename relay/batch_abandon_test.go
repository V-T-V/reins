package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 批量引擎的收尾契约(2027-01-01 下一轮第一批):放弃一个目标(不再重试)时对它调一次 abandonFn,带着最后一次的报错;
// 重试途中的失败不调;投递成功的不调;任务号只由〔批次, Agent〕决定,重试投的是同一条任务。
// 端到端(POST /api/batch → 真 store → 假 Agent)的那两条见 batch_retry_leftover_test.go。

// abandonLog 收尾回调的记录。
type abandonLog struct {
	mu    sync.Mutex
	calls []abandonCall
}

type abandonCall struct {
	taskID string
	agent  string
	reason string
}

func (l *abandonLog) fn(task proto.TaskRequest, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, abandonCall{taskID: task.TaskID, agent: task.AgentID, reason: reason})
}

func (l *abandonLog) snapshot() []abandonCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]abandonCall(nil), l.calls...)
}

// batchEntries 引擎的五个入口(两个不重试、三个带重试 / 进度),每个都要在放弃目标时收尾。
type batchEntry struct {
	name    string
	retries bool // 这个入口会不会重试
	run     func(d *batchDispatcher, ctx context.Context, req BatchRequest) BatchResult
}

func batchEntries() []batchEntry {
	return []batchEntry{
		{"Dispatch", false, func(d *batchDispatcher, ctx context.Context, req BatchRequest) BatchResult {
			return d.Dispatch(ctx, req)
		}},
		{"DispatchWithRetry", true, func(d *batchDispatcher, ctx context.Context, req BatchRequest) BatchResult {
			return d.DispatchWithRetry(ctx, req)
		}},
		{"DispatchTracked", false, func(d *batchDispatcher, ctx context.Context, req BatchRequest) BatchResult {
			br, _ := d.DispatchTracked(ctx, req)
			return br
		}},
		{"DispatchWithRetryTracked", true, func(d *batchDispatcher, ctx context.Context, req BatchRequest) BatchResult {
			br, _ := d.DispatchWithRetryTracked(ctx, req)
			return br
		}},
		{"dispatchWithRetryTracked", true, func(d *batchDispatcher, ctx context.Context, req BatchRequest) BatchResult {
			return d.dispatchWithRetryTracked(ctx, req, newBatchProgress(req.BatchID, len(req.AgentIDs)))
		}},
	}
}

func retryEntryReq() BatchRequest {
	return BatchRequest{BatchID: "ab-1", AgentIDs: []string{"ok", "bad"}, Type: proto.TaskPowerShell, Payload: []byte(`{"command":"Get-Date"}`), Timeout: 10, MaxRetries: 2}
}

// TestTheBatchEngineAbandonsTheTargetsItGivesUpOn 一个目标一直投不出去:引擎不再重试它的时候收尾一次——带着最后一次的报错、
// 它自己的任务号;投出去的那个不收尾。不重试的两个入口首轮之后就收尾;带重试的三个入口重试完才收尾,
// 没开重试(MaxRetries=0)时和前者一样首轮之后就收尾。
func TestTheBatchEngineAbandonsTheTargetsItGivesUpOn(t *testing.T) {
	cases := []struct {
		name      string
		retries   int
		onlyRetry bool // 只对带重试的入口跑
	}{
		{"重试 2 次用尽", 2, false},
		{"没开重试", 0, true},
	}
	for _, c := range cases {
		for _, e := range batchEntries() {
			if c.onlyRetry && !e.retries {
				continue
			}
			t.Run(c.name+"/"+e.name, func(t *testing.T) {
				req := retryEntryReq()
				req.MaxRetries = c.retries
				wantAttempts := 1
				if e.retries {
					wantAttempts += req.MaxRetries
				}
				var badTries, okTries atomic.Int32
				log := &abandonLog{}
				d := newBatchDispatcher(func(_ context.Context, agentID string, task proto.TaskRequest) (string, error) {
					if task.TaskID != batchTaskID(req.BatchID, agentID) {
						return "", fmt.Errorf("任务号不对: %s", task.TaskID)
					}
					if agentID == "bad" {
						return "", fmt.Errorf("第 %d 次没投出去", badTries.Add(1))
					}
					okTries.Add(1)
					return task.TaskID, nil
				})
				d.abandonFn = log.fn

				br := e.run(d, context.Background(), req)
				if badTries.Load() != int32(wantAttempts) || okTries.Load() != 1 {
					t.Fatalf("没投出去的目标应投 %d 次、投出去的 1 次,实际 %d / %d", wantAttempts, badTries.Load(), okTries.Load())
				}
				calls := log.snapshot()
				if len(calls) != 1 || calls[0].agent != "bad" || calls[0].taskID != batchTaskID("ab-1", "bad") {
					t.Fatalf("应只对放弃的那个目标收尾一次,实际 %+v", calls)
				}
				if !strings.Contains(calls[0].reason, fmt.Sprintf("第 %d 次", wantAttempts)) {
					t.Errorf("收尾应带着最后一次的报错(第 %d 次),实际 %q", wantAttempts, calls[0].reason)
				}
				for i, tr := range br.Targets {
					if tr.AgentID == "bad" && (tr.Delivered || tr.Error == "") {
						t.Errorf("没投出去的目标不应记成已投递: %+v", br.Targets[i])
					}
				}
			})
		}
	}
}

// retryEntries 带重试的三个入口。
func retryEntries() []batchEntry {
	var out []batchEntry
	for _, e := range batchEntries() {
		if e.retries {
			out = append(out, e)
		}
	}
	return out
}

// TestTheBatchEngineDoesNotAbandonATargetItRetriesSuccessfully 第一次没投出去、重试投成了:不收尾;两次投的是同一条任务
// (任务号不变),最后记的是已投递。
func TestTheBatchEngineDoesNotAbandonATargetItRetriesSuccessfully(t *testing.T) {
	for _, e := range retryEntries() {
		t.Run(e.name, func(t *testing.T) {
			req := retryEntryReq()
			var ids []string
			var mu sync.Mutex
			log := &abandonLog{}
			d := newBatchDispatcher(func(_ context.Context, _ string, task proto.TaskRequest) (string, error) {
				mu.Lock()
				ids = append(ids, task.TaskID)
				n := len(ids)
				mu.Unlock()
				if n == 1 {
					return "", fmt.Errorf("第一次没投出去")
				}
				return task.TaskID, nil
			})
			d.abandonFn = log.fn
			br := e.run(d, context.Background(), req)
			if calls := log.snapshot(); len(calls) != 0 {
				t.Errorf("两个目标最后都投出去了,不该收尾任何目标,实际 %+v", calls)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(ids) != 3 || ids[0] != ids[2] {
				t.Errorf("两个目标共投 3 次,重试那次的任务号应与第一次相同,实际 %v", ids)
			}
			if br.Targets[0].AgentID != "ok" || !br.Targets[0].Delivered || !br.Targets[1].Delivered || br.Targets[1].Error != "" {
				t.Errorf("两个目标都应是已投递、没有报错,实际 %+v", br.Targets)
			}
		})
	}
}

// TestTheBatchEngineAbandonsWhenTheCallerStopsWaiting 等重试的间隙调用方不等了(上下文取消):没投出去的目标同样收尾——
// 它的任务记录不该因此留在队列里。
func TestTheBatchEngineAbandonsWhenTheCallerStopsWaiting(t *testing.T) {
	for _, e := range retryEntries() {
		t.Run(e.name, func(t *testing.T) {
			req := retryEntryReq()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			log := &abandonLog{}
			d := newBatchDispatcher(func(_ context.Context, agentID string, task proto.TaskRequest) (string, error) {
				if agentID == "bad" {
					cancel() // 首轮刚失败调用方就不等了:下一轮重试前的退避(100 毫秒起)走不完
					return "", fmt.Errorf("没投出去")
				}
				return task.TaskID, nil
			})
			d.abandonFn = log.fn
			e.run(d, ctx, req)
			calls := log.snapshot()
			if len(calls) != 1 || calls[0].agent != "bad" {
				t.Errorf("应只对没投出去的那个目标收尾一次,实际 %+v", calls)
			}
		})
	}
}

// TestABatchTargetThatIsOfflineIsResolvedWhenTheBatchGivesUp 目标投递时已经离线(引擎 + 生产的投递函数 dispatchForBatch):
// 记录建好了、没投出去——批次放弃它时转失败并写明「离线」,队列里不留东西;在线的那个目标照常投递。
func TestABatchTargetThatIsOfflineIsResolvedWhenTheBatchGivesUp(t *testing.T) {
	r, _, _, _ := retryRelay(t, "w-online", nil) // 假 Agent 是 admin 域的连接:任务也记在 admin 域,过得了租户中央闸
	d := newBatchDispatcher(func(ctx context.Context, agentID string, task proto.TaskRequest) (string, error) {
		return r.dispatchForBatch(ctx, agentID, task, "", "op")
	})
	d.abandonFn = r.abandonBatchTarget
	req := BatchRequest{BatchID: "ab-off", AgentIDs: []string{"w-online", "w-never"}, Type: proto.TaskPowerShell,
		Payload: []byte(`{"command":"Get-Date"}`), Timeout: 10, MaxRetries: 1}
	br := d.dispatchWithRetryTracked(context.Background(), req, newBatchProgress(req.BatchID, 2))

	if len(br.Targets) != 2 || !br.Targets[0].Delivered || br.Targets[1].Delivered || !strings.Contains(br.Targets[1].Error, "离线") {
		t.Fatalf("在线的应投递、离线的应报「离线」,实际 %+v", br.Targets)
	}
	id := batchTaskID("ab-off", "w-never")
	cur, _ := r.store.GetTask(id)
	if cur == nil || cur.Status != StatusFailed || cur.Tenant != "" || cur.Submitted != "op" {
		t.Fatalf("离线目标的记录应转 failed、带着提交者,实际 %+v", cur)
	}
	if res, _ := r.store.GetResult(id); res == nil || res.Success || !strings.Contains(res.Error, "离线") {
		t.Errorf("应写明「离线」这个原因,实际 %+v", res)
	}
	if pending := r.dispatcher().pendingTasksFor("w-never"); len(pending) != 0 {
		t.Errorf("离线目标名下不该留着排队中的任务,实际 %d 条", len(pending))
	}
	if cur, _ := r.store.GetTask(batchTaskID("ab-off", "w-online")); cur == nil || cur.Status != StatusDispatched {
		t.Errorf("在线目标照常投递(记录 dispatched),实际 %+v", cur)
	}
}
