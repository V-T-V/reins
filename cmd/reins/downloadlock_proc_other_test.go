//go:build !windows

package main

import "os/exec"

// hideChild 只有 Windows 有窗口可藏。
func hideChild(*exec.Cmd) {}
