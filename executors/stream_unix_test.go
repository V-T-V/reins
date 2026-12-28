//go:build !windows

package executors

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// TestScriptExecutorStreamsStdout lang=sh 的脚本在结束之前就把 stdout 按行外送,结果不受影响。
// 修前:Exec 把 ProgressFunc 参数丢掉,一块都不外送。
func TestScriptExecutorStreamsStdout(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("PATH 里没有 sh,跳过 sh 脚本的真实执行")
	}
	payload, _ := jsonMarshal(proto.ScriptTask{Lang: "sh", Content: `for i in 1 2 3 4; do echo "line-$i"; sleep 0.25; done`})
	var got []streamedChunk
	var at []time.Duration
	start := time.Now()
	res := NewScript().Exec(context.Background(), payload, func(step, msg string, pct int) {
		got = append(got, streamedChunk{step, msg, pct})
		at = append(at, time.Since(start))
	})
	total := time.Since(start)
	if !res.Success {
		t.Fatalf("任务应成功: %s (stderr=%s)", res.Error, res.Stderr)
	}
	const want = "line-1\nline-2\nline-3\nline-4\n"
	if res.Stdout != want {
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
	// 块是 stdout 的原样字节(含换行),拼起来就是 stdout
	if joined := strings.Join(msgs(got), ""); joined != want {
		t.Errorf("外送内容拼起来应等于 stdout:\n got=%q\nwant=%q", joined, want)
	}
}
