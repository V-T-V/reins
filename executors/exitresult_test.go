package executors

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

// someExitErr 拿一个真实的 *exec.ExitError(退出码 3)。
func someExitErr(t *testing.T) *exec.ExitError {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exit 3")
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "exit 3")
	}
	var ee *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &ee) {
		t.Fatalf("构造 ExitError 失败: %v", err)
	}
	return ee
}

// TestExitResult 把 runManaged 的返回值变成结果的口径。关键是中间那行:进程被 ctx 杀掉时
// Wait 报的可能是 ExitError(Windows 上 Job 对象先杀到就是它),不能因此把超时记成命令失败。
func TestExitResult(t *testing.T) {
	live, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()
	expired, cancelExpired := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelExpired()
	<-expired.Done()

	exitErr := someExitErr(t)
	otherErr := errors.New("fork/exec: no such file")

	cases := []struct {
		name    string
		err     error
		ctx     context.Context
		success bool
		code    int
		msg     string
	}{
		{"成功", nil, live, true, 0, ""},
		{"成功之后 ctx 才到期,仍算成功", nil, expired, true, 0, ""},
		{"命令自己失败退出", exitErr, live, false, 3, "exit " + exitErr.Error()},
		{"被 ctx 杀掉、Wait 报 ExitError", exitErr, expired, false, 3, "超时或取消"},
		{"被 ctx 杀掉、Wait 报 ctx 的错", context.DeadlineExceeded, expired, false, 0, "超时或取消"},
		{"启动失败", otherErr, live, false, 0, "fork/exec: no such file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := exitResult(c.ctx, "out", "err", c.err)
			if got.Success != c.success || got.ExitCode != c.code || got.Error != c.msg {
				t.Fatalf("got success=%v exit=%d error=%q, want success=%v exit=%d error=%q",
					got.Success, got.ExitCode, got.Error, c.success, c.code, c.msg)
			}
			if got.Stdout != "out" || got.Stderr != "err" {
				t.Fatalf("stdout/stderr 应原样带回: %+q / %+q", got.Stdout, got.Stderr)
			}
		})
	}
}
