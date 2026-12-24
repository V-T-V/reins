//go:build windows

package executors

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// TestPowerShellExecutorStreamsStdout 执行器在命令结束之前就把 stdout 按行外送,结果里的
// stdout 不受影响。修前:Exec 把 ProgressFunc 参数丢掉,一块都不外送——POST /api/tasks/stream
// 与 `reins logs tail` 只能等命令结束。
func TestPowerShellExecutorStreamsStdout(t *testing.T) {
	payload, _ := jsonMarshal(proto.PowerShellTask{Command: `1..4 | ForEach-Object { Write-Output "line-$_"; Start-Sleep -Milliseconds 250 }`})
	var mu sync.Mutex
	var got []streamedChunk
	var at []time.Duration
	start := time.Now()
	res := NewPowerShell().Exec(context.Background(), payload, func(step, msg string, pct int) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, streamedChunk{step, msg, pct})
		at = append(at, time.Since(start))
	})
	total := time.Since(start)
	if !res.Success {
		t.Fatalf("任务应成功: %s (stderr=%s)", res.Error, res.Stderr)
	}
	norm := func(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }
	const want = "line-1\nline-2\nline-3\nline-4\n"
	if norm(res.Stdout) != want {
		t.Fatalf("结果 stdout 被改动了:\n got=%q\nwant=%q", res.Stdout, want)
	}
	if len(got) == 0 {
		t.Fatalf("stdout 一块都没有外送(修前:执行器把 ProgressFunc 丢掉)")
	}
	if at[0] > total-200*time.Millisecond {
		t.Errorf("第一块应在命令结束前就到:第一块 %v,命令总耗时 %v", at[0], total)
	}
	if len(got) < 2 {
		t.Errorf("四行隔 250ms 输出,应分成多块陆续到达,实际 %d 块", len(got))
	}
	for _, c := range got {
		if c.step != proto.StepStdout {
			t.Errorf("块的 step 应为 %s,实际 %q", proto.StepStdout, c.step)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	// 块是 stdout 的原样字节(含换行),拼起来就是 stdout
	if joined := norm(strings.Join(msgs(got), "")); joined != want {
		t.Errorf("外送内容拼起来应等于 stdout:\n got=%q\nwant=%q", joined, want)
	}
}
