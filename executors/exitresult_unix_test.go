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

// TestScriptTimeoutIsReportedAsTimeout 命令跑到时长上限被结束,结果必须说「超时或取消」。
// 修前:runManaged 的 SIGKILL 与 exec 自己的 Cancel 抢着杀,谁先杀到决定 Wait 报 ExitError
// 还是 ctx 的错——同一个超时两种说法。
func TestScriptTimeoutIsReportedAsTimeout(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("PATH 里没有 sh,跳过")
	}
	payload, _ := jsonMarshal(proto.ScriptTask{Lang: "sh", Content: "sleep 30"})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	res := NewScript().Exec(ctx, payload, nil)
	if res.Success || res.Error != "超时或取消" {
		t.Fatalf("超时应如实报告: success=%v exit=%d error=%q", res.Success, res.ExitCode, res.Error)
	}
}

// TestScriptExitOneIsNotTimeout 对照:脚本自己 exit 1(ctx 没到期)仍按失败退出报告。
func TestScriptExitOneIsNotTimeout(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("PATH 里没有 sh,跳过")
	}
	payload, _ := jsonMarshal(proto.ScriptTask{Lang: "sh", Content: "exit 1"})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res := NewScript().Exec(ctx, payload, nil)
	if res.Success || res.ExitCode != 1 || !strings.HasPrefix(res.Error, "exit") {
		t.Fatalf("exit 1 应按失败退出报告: success=%v exit=%d error=%q", res.Success, res.ExitCode, res.Error)
	}
}
