//go:build !windows

package main

import (
	"errors"
	"testing"
)

// makeJunction 目录联接是 Windows 才有的东西;别的平台建不了,调用方跳过依赖它的用例。
func makeJunction(*testing.T, string, string) error {
	return errors.New("这台机器上没有目录联接")
}
