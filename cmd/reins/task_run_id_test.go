package main

import (
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// TestTaskRunTaskIDGoesThroughUniqueNano `task run` 的任务 ID 由 uniqueNano 生成(纳秒戳、进程内严格递增)。
//
// 修前是「cli-<类型>-<毫秒戳>」:第四轮把其余命令都换成了 uniqueNano,这一处漏了——Windows 上系统时间隔一阵才走一格,
// 背靠背跑两条 `task run` 会拿到同一个 ID,Relay 对重复的 task_id 回 409(更早的 Relay 是静默覆盖)。
func TestTaskRunTaskIDGoesThroughUniqueNano(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusOK, `{"task_id":"t-1","status":"dispatched","agent_id":"a1"}`))

	const base = 1_000_000_000_000
	real := uniqueNano
	var n atomic.Int64
	uniqueNano = func() int64 { return base + n.Add(1) - 1 }
	t.Cleanup(func() { uniqueNano = real })

	if err := taskRun(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date", "--no-wait"}); err != nil {
		t.Fatalf("task run: %v", err)
	}
	reqs := fr.requests("POST", "/api/tasks")
	if len(reqs) != 1 {
		t.Fatalf("应提交 1 次,实际 %d 次", len(reqs))
	}
	var body struct {
		TaskID string `json:"task_id"`
	}
	_ = reqs[0].json(&body)
	parts := strings.Split(body.TaskID, "-")
	var num int64 = -1
	if len(parts) == 3 {
		num, _ = strconv.ParseInt(parts[2], 10, 64)
	}
	if len(parts) != 3 || parts[0] != "cli" || num < base || num >= base+10 {
		t.Fatalf("任务 ID 里的号应来自 uniqueNano(钉在 %d 附近的递增序列),实际 %q", base, body.TaskID)
	}
}
