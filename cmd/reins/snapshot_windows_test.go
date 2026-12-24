//go:build windows

package main

// snapshot 的 PowerShell 采集脚本在真实的 Windows PowerShell 里执行:合法 JSON、八个字段都在、
// 已安装软件真的采到了(修前这个字段根本不存在,展示时却报「0 个」)。

import "testing"

func TestSnapshotPSRealExecution(t *testing.T) {
	out, err := runPS(t, snapshotTakePS())
	if err != nil {
		t.Fatalf("PowerShell 脚本执行失败: %v\n%s", err, out)
	}
	snap := parseSnapshotOutput(t, out)
	for field, label := range map[string]string{"installed": "已安装软件", "services": "自动启动服务", "processes": "运行进程"} {
		if n := countItems(snap[field]); n == 0 {
			t.Errorf("%s 采集结果为空: %v", label, snap)
		}
	}
}
