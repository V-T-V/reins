package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// `task result <task-id> --watch` 跟踪一个已经提交的任务直到终态,退出码要和 `task run` 等结果时一致(2026-12-26 起,第五轮第三十批):
//   - 任务失败 → 2「任务执行失败」;跟踪被中断(Ctrl+C)或超时 → 3(任务可能还在跑);成功 → 0。
//   - 此前一律返回 nil、退出码 0——脚本里 `task result <id> --watch && 下一步` 接不住失败的任务。
// 不带 --watch 的单次查询不评判成败(它只是查询)。

// TestTaskResultWatchReportsAFailedTaskByExitCode 任务失败:--watch 以退出码 2 收尾;修前返回 nil。
func TestTaskResultWatchReportsAFailedTaskByExitCode(t *testing.T) {
	silenceStdout(t)
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks/t-fail", jsonHandler(http.StatusOK,
		`{"task":{"status":"failed","request":{"task_id":"t-fail"}},"result":{"task_id":"t-fail","success":false,"exit_code":3,"stderr":"boom"}}`))
	err := taskResult(fr.cfg(), []string{"t-fail", "--watch"})
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Fatalf("任务失败,--watch 应退出码 2(任务执行失败),实际 %d(%v)", code, err)
	}
}

// TestTaskResultWatchEndsWithZeroWhenTheTaskSucceeded 任务成功:--watch 返回 nil(退出码 0)。
func TestTaskResultWatchEndsWithZeroWhenTheTaskSucceeded(t *testing.T) {
	silenceStdout(t)
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks/t-ok", jsonHandler(http.StatusOK,
		`{"task":{"status":"completed","request":{"task_id":"t-ok"}},"result":{"task_id":"t-ok","success":true,"exit_code":0,"stdout":"hi"}}`))
	if err := taskResult(fr.cfg(), []string{"t-ok", "--watch"}); err != nil {
		t.Fatalf("任务成功,--watch 应返回 nil,实际 %v", err)
	}
}

// TestTaskResultWatchReportsInterruptionByExitCode 跟踪被中断(Ctrl+C 取消了 ctx):退出码 3,不是 0——
// 任务可能还在跑,和 `task run` 等结果被中断时同一个退出码。
func TestTaskResultWatchReportsInterruptionByExitCode(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks/t-run", jsonHandler(http.StatusOK, `{"task":{"status":"running","request":{"task_id":"t-run"}},"result":null}`))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var err error
	captureStdout(t, func() { err = taskResultWatch(fr.cfg(), "t-run", ctx) })
	if code := exitCodeOf(err); code != exitTimeout {
		t.Fatalf("跟踪被中断应退出码 3,实际 %d(%v)", code, err)
	}
}

// TestTaskResultWatchJSONKeepsOneDocumentAndTheExitCode JSON 模式:stdout 仍是一份结果文档(终态),退出码跟着结果走。
func TestTaskResultWatchJSONKeepsOneDocumentAndTheExitCode(t *testing.T) {
	jsonMode = true
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks/t-fail", jsonHandler(http.StatusOK,
		`{"task":{"status":"failed","request":{"task_id":"t-fail"}},"result":{"task_id":"t-fail","success":false,"exit_code":3}}`))
	var err error
	out := captureStdout(t, func() { err = taskResult(fr.cfg(), []string{"t-fail", "--watch"}) })
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Fatalf("JSON 模式下任务失败也应退出码 2,实际 %d(%v)", code, err)
	}
	var doc map[string]any
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); jerr != nil {
		t.Fatalf("stdout 应是一份 JSON 文档,实际解析失败: %v\n%s", jerr, out)
	}
	if doc["status"] != "failed" {
		t.Fatalf("应输出终态那一张,实际 %v", doc)
	}
}

// TestTaskResultOnceIsJustAQuery 不带 --watch:任务失败了也不是命令出错(退出码 0)——它只是一次查询。
func TestTaskResultOnceIsJustAQuery(t *testing.T) {
	silenceStdout(t)
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks/t-fail", jsonHandler(http.StatusOK,
		`{"task":{"status":"failed","request":{"task_id":"t-fail"}},"result":{"task_id":"t-fail","success":false,"exit_code":3}}`))
	if err := taskResult(fr.cfg(), []string{"t-fail"}); err != nil {
		t.Fatalf("不带 --watch 的查询不该因为任务失败而报错,实际 %v", err)
	}
}
