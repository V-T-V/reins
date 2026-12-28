//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

// makeJunction 建一个目录联接(mklink /J),用完自动摘掉(只摘联接本身,不动它指向的目录)。
// 进程不弹窗口。建不了返回错误——调用方跳过依赖它的用例。
func makeJunction(t *testing.T, link, target string) error {
	t.Helper()
	if _, err := os.Lstat(link); err == nil {
		return fmt.Errorf("链接位置已经有东西: %s", link)
	}
	cmd := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	if _, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mklink /J: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	return nil
}
