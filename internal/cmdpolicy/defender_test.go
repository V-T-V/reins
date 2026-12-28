package cmdpolicy

import (
	"strings"
	"testing"
)

// TestDefaultPolicyBlocksDisablingDefender 默认策略拦「关掉 Defender」这类命令。
// 起因:executors 里有一条用例断言 `Stop-Service -Name WinDefend -Force` 会被策略拦下,而策略里从来没有这条规则——
// 那条命令每次测试都真的交给 PowerShell,是机器上的 Defender 把它拦下的(2026-12-23 实测:新调用方式下报
// 「此脚本包含恶意内容,已被你的防病毒软件阻止」,老调用方式下进程根本起不来)。没装 Defender 的机器上它会真的执行。
// 远程运维通道里停安全服务、关实时保护是渗透里常见的一步,和 Format-Volume / vssadmin 同列。
func TestDefaultPolicyBlocksDisablingDefender(t *testing.T) {
	p := Default()
	blocked := []struct{ name, cmd, wantHint string }{
		{"按名字停 Defender 服务", "Stop-Service -Name WinDefend -Force", "Defender"},
		{"不带参数名", "stop-service windefend", "Defender"},
		{"经管道", "Get-Service -Name WinDefend | Stop-Service -Force", "Defender"},
		{"网络检查服务", "Stop-Service -Name WdNisSvc", "Defender"},
		{"Set-Service 停掉", "Set-Service -Name WinDefend -Status Stopped", "Defender"},
		{"关实时保护", "Set-MpPreference -DisableRealtimeMonitoring $true", "Defender"},
		{"关行为监控", "Set-MpPreference -DisableBehaviorMonitoring $True", "Defender"},
	}
	for _, c := range blocked {
		err := p.CheckCommand(c.cmd)
		if err == nil {
			t.Errorf("%s: %q 应被拦截", c.name, c.cmd)
			continue
		}
		if !strings.Contains(err.Error(), "安全策略拦截") || !strings.Contains(err.Error(), c.wantHint) {
			t.Errorf("%s: 拦截信息应说明是策略并提到 %q,实际: %v", c.name, c.wantHint, err)
		}
	}
	allowed := []string{
		"Stop-Service -Name Spooler",                         // 别的服务不在这条规则里
		"Get-Service -Name WinDefend",                        // 只是看
		"Start-Service -Name WinDefend",                      // 起服务不拦
		"Get-MpPreference",                                   // 只是看
		"Set-MpPreference -DisableRealtimeMonitoring $false", // 是打开不是关
	}
	for _, cmd := range allowed {
		if err := p.CheckCommand(cmd); err != nil {
			t.Errorf("%q 不该被这条规则拦下,实际: %v", cmd, err)
		}
	}
}
