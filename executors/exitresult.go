package executors

import (
	"context"
	"errors"
	"os/exec"

	"github.com/V-T-V/reins/proto"
)

// exitResult 把 runManaged 的返回值变成任务结果。PowerShell / script 两个执行器共用。
//
// ctx 到期或被取消、且进程没有成功退出 → 「超时或取消」。不看 Wait 报的是哪种错:进程是被
// ctx 杀掉的——runManaged(Job 对象 / 进程组 SIGKILL)和 exec 自己的 Cancel 抢着杀,谁先杀到
// 决定 Wait 报 ExitError 还是 ctx 的错。此前只认后者:Windows 上 Job 对象总是先杀到,超时
// 一律被记成「exit exit status 1」,和命令自己 exit 1 失败分不开。
func exitResult(ctx context.Context, stdout, stderr string, err error) proto.TaskResult {
	result := proto.TaskResult{Stdout: stdout, Stderr: stderr}
	if err == nil {
		result.ExitCode = 0
		result.Success = true
		return result
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
	}
	if ctx.Err() != nil {
		result.Error = "超时或取消"
		return result
	}
	if exitErr != nil {
		result.Error = "exit " + exitErr.Error()
	} else {
		result.Error = err.Error()
	}
	return result
}
