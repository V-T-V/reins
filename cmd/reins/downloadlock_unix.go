//go:build unix

package main

import (
	"errors"
	"syscall"
)

// downloadLockPidAlive 这个 PID 的进程还在不在(给一个不存在的进程发 0 号信号:进程不在了报 ESRCH,
// 存在但不归自己管报 EPERM)。PID 复用了会误判成「在」——那就退到心跳那一条。
func downloadLockPidAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	err := syscall.Kill(pid, 0)
	switch {
	case err == nil, errors.Is(err, syscall.EPERM):
		return true
	case errors.Is(err, syscall.ESRCH):
		return false
	default:
		return true
	}
}
