//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// hideChild 测试里起的子进程不弹控制台窗口。
func hideChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
