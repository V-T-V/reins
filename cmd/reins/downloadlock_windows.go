//go:build windows

package main

import (
	"errors"

	"golang.org/x/sys/windows"
)

// downloadLockPidAlive 这个 PID 的进程还在不在。查不到这个 PID = 不在;别的错误(没权限查)= 当它在;
// 拿得到句柄就看退出码(259 = 还在跑)。PID 复用了(持有者早死了、号码给了别的进程)会误判成「在」——
// 那就退到心跳那一条。
func downloadLockPidAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // 只读句柄,关不上也没有可做的
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return true
	}
	return code == 259 // STILL_ACTIVE
}
