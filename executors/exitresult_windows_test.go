//go:build windows

package executors

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// TestPowerShellTimeoutIsReportedAsTimeout 命令跑到时长上限被结束,结果必须说「超时或取消」。
// 修前(本机 12/12):runManaged 用 Job 对象抢先杀掉进程,exec.Wait 于是返回 ExitError,
// 被记成「exit exit status 1」——和命令自己 exit 1 失败分不开。
func TestPowerShellTimeoutIsReportedAsTimeout(t *testing.T) {
	payload, _ := jsonMarshal(proto.PowerShellTask{Command: "Start-Sleep -Seconds 30"})
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	res := NewPowerShell().Exec(ctx, payload, nil)
	if res.Success || res.Error != "超时或取消" {
		t.Fatalf("超时应如实报告: success=%v exit=%d error=%q", res.Success, res.ExitCode, res.Error)
	}
}

// TestPowerShellExitOneIsNotTimeout 对照:命令自己 exit 1(ctx 没到期)仍按失败退出报告。
func TestPowerShellExitOneIsNotTimeout(t *testing.T) {
	payload, _ := jsonMarshal(proto.PowerShellTask{Command: "exit 1"})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res := NewPowerShell().Exec(ctx, payload, nil)
	if res.Success || res.ExitCode != 1 || !strings.HasPrefix(res.Error, "exit") {
		t.Fatalf("exit 1 应按失败退出报告: success=%v exit=%d error=%q", res.Success, res.ExitCode, res.Error)
	}
}
