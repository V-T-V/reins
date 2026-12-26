package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// `batch watch <batch_id>` 跟踪批次到终态:退出码和 task run / dag status -w 一致(2026-12-26 起,第五轮第三十批)——
//   - 批次终态里有目标失败(Relay 快照的 failed > 0)→ 2「任务执行失败」;跟踪被中断(Ctrl+C)→ 3(批次可能还在跑);否则 0。
//   - 此前一律返回 nil、退出码 0——失败了大半也是 0,脚本里 `batch watch <id> && 下一步` 接不住。
//   - 「失败」是任务的执行结果(第五轮第三十一批:Relay 等每个目标都有了结局才 finished;此前只数投递,
//     命令在目标上跑失败了这里也是「成功 100%」)。见 batchWatchCtx 的注释。
// batch status(单次快照)不评判。

// batchSnapshot 拼一张批次快照(字段同 GET /api/batch/{id});「在跑」= 总数 − 已出结局 − 待投。
func batchSnapshot(status string, total, ok, fail, pending int) map[string]any {
	pct := 0.0
	if total > 0 {
		pct = float64(ok+fail) / float64(total) * 100
	}
	return map[string]any{
		"batch_id": "b1", "status": status, "total": total, "succeeded": ok, "failed": fail,
		"executing": total - ok - fail - pending, "pending": pending,
		"percent": pct, "eta_ms": 0, "success_rate": float64(ok) / float64(total),
	}
}

// serveBatch 假 Relay 的 GET /api/batch/b1:按次序回这几张快照,回完之后一直回最后一张。
func serveBatch(t *testing.T, fr *fakeRelay, snaps ...map[string]any) {
	t.Helper()
	var n int
	fr.on("GET", "/api/batch/b1", func(w http.ResponseWriter, _ *http.Request) {
		i := n
		n++
		if i >= len(snaps) {
			i = len(snaps) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snaps[i])
	})
}

// fastBatchPoll 把 watch 的轮询间隔调短(用例里别真睡 1 秒)。
func fastBatchPoll(t *testing.T) {
	t.Helper()
	old := batchWatchPollInterval
	batchWatchPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { batchWatchPollInterval = old })
}

// TestBatchWatchReportsFailedTasksByExitCode 批次里有目标失败:watch 以退出码 2 收尾。修前返回 nil。
func TestBatchWatchReportsFailedTasksByExitCode(t *testing.T) {
	fastBatchPoll(t)
	silenceStdout(t)
	fr := newFakeRelay(t)
	serveBatch(t, fr, batchSnapshot("finished", 3, 1, 2, 0))
	err := batchWatch(fr.cfg(), []string{"b1"})
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Fatalf("批次里有目标失败,watch 应退出码 2(任务执行失败),实际 %d(%v)", code, err)
	}
	for _, want := range []string{"b1", "2"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应含 %q,实际 %v", want, err)
		}
	}
}

// TestBatchWatchEndsWithZeroWhenAllSucceeded 全部成功:watch 返回 nil(退出码 0),终态那一行打印出来;
// 中途那一行写着「在跑」几个(已投递、还没出结果的目标)。
func TestBatchWatchEndsWithZeroWhenAllSucceeded(t *testing.T) {
	fastBatchPoll(t)
	fr := newFakeRelay(t)
	serveBatch(t, fr,
		batchSnapshot("running", 3, 0, 0, 3),
		batchSnapshot("running", 3, 0, 0, 1), // 两个投出去了,结果还没回
		batchSnapshot("finished", 3, 3, 0, 0))
	var err error
	out := captureStdout(t, func() { err = batchWatch(fr.cfg(), []string{"b1"}) })
	if err != nil {
		t.Fatalf("全部成功的批次 watch 应返回 nil,实际 %v", err)
	}
	for _, want := range []string{"在跑 2", "待投 1", "成功率 100%"} {
		if !strings.Contains(out, want) {
			t.Fatalf("进度行应含 %q,实际:\n%s", want, out)
		}
	}
}

// TestBatchProgressLineShowsExecuting 进度行把已出结局 / 在跑 / 待投分开写;没到终态不打成功率。
func TestBatchProgressLineShowsExecuting(t *testing.T) {
	out := captureStdout(t, func() {
		printBatchProgress(map[string]any{
			"status": "running", "total": float64(10), "succeeded": float64(2), "failed": float64(1),
			"executing": float64(5), "pending": float64(2), "percent": float64(30), "eta_ms": float64(0),
			"success_rate": float64(0), // Relay 只在终态附这个字段;带着它是为了让「没到终态就打成功率」的改法露出来
		})
	})
	for _, want := range []string{"已出结果 3/10", "成功 2", "失败 1", "在跑 5", "待投 2", "30%"} {
		if !strings.Contains(out, want) {
			t.Fatalf("进度行应含 %q,实际 %q", want, out)
		}
	}
	if strings.Contains(out, "成功率") || strings.Contains(out, "完成") {
		t.Fatalf("没到终态不该打成功率 / 完成,实际 %q", out)
	}
}

// TestBatchWatchReportsInterruptionByExitCode 跟踪被中断(Ctrl+C 取消了 ctx):退出码 3,批次可能还在跑。
func TestBatchWatchReportsInterruptionByExitCode(t *testing.T) {
	fr := newFakeRelay(t)
	serveBatch(t, fr, batchSnapshot("running", 3, 0, 0, 3))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var err error
	captureStdout(t, func() { err = batchWatchCtx(fr.cfg(), "b1", ctx) })
	if code := exitCodeOf(err); code != exitTimeout {
		t.Fatalf("跟踪被中断应退出码 3,实际 %d(%v)", code, err)
	}
}

// TestBatchWatchJSONKeepsOneDocumentAndTheExitCode JSON 模式:stdout 是一份终态快照,退出码跟着结局走。
func TestBatchWatchJSONKeepsOneDocumentAndTheExitCode(t *testing.T) {
	fastBatchPoll(t)
	jsonMode = true
	fr := newFakeRelay(t)
	serveBatch(t, fr,
		batchSnapshot("running", 3, 0, 0, 3),
		batchSnapshot("finished", 3, 1, 2, 0))
	var err error
	out := captureStdout(t, func() { err = batchWatch(fr.cfg(), []string{"b1"}) })
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Fatalf("JSON 模式下批次里有失败也应退出码 2,实际 %d(%v)", code, err)
	}
	var doc map[string]any
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); jerr != nil {
		t.Fatalf("stdout 应是一份 JSON 文档,实际解析失败: %v\n%s", jerr, out)
	}
	if doc["status"] != "finished" || doc["failed"] != float64(2) {
		t.Fatalf("应输出终态那一张,实际 %v", doc)
	}
}

// TestBatchStatusOnceIsJustAQuery batch status 是单次快照:批次里有失败也不是命令出错(退出码 0)。
func TestBatchStatusOnceIsJustAQuery(t *testing.T) {
	silenceStdout(t)
	fr := newFakeRelay(t)
	serveBatch(t, fr, batchSnapshot("finished", 3, 1, 2, 0))
	if err := batchStatus(fr.cfg(), []string{"b1"}); err != nil {
		t.Fatalf("单次快照不该因为批次里有失败而报错,实际 %v", err)
	}
}
