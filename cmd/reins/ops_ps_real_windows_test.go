//go:build windows

package main

// 运维命令的 PowerShell 命令在真实的 Windows PowerShell 里执行:查服务状态(存在 / 不存在 / 名字
// 按字面量匹配)、启动不存在的服务、结束不存在的进程、手动检查(watch check)、读 / 列 / 搜日志、
// 列相对路径。只跑不改变系统状态的命令(启动真实服务的命令不在测试里跑;操作类 cmdlet 的
// 字面量匹配用 -WhatIf 验证)。
//
// 断言不看报错原文——PowerShell 的界面语言随系统(本机是中文「找不到任何服务名称为…」),
// 只要求「失败」并且输出里带上目标名字。

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// mustFailPS 断言命令失败,且输出里提到 target。
func mustFailPS(t *testing.T, what, script, target string) {
	t.Helper()
	out, err := runPS(t, script)
	if err == nil {
		t.Errorf("%s 应失败(此前不带 $ErrorActionPreference = 'Stop' 时退出码是 0),实际 out=%q", what, out)
		return
	}
	if !strings.Contains(out, target) {
		t.Errorf("%s 失败时应说明对象 %s,实际 out=%q", what, target, out)
	}
}

func TestOpsPSCommandsRealExecution(t *testing.T) {
	// 服务:存在的能查到状态,不存在的失败
	if out, err := runPS(t, serviceStatusPS("w32time")); err != nil || (!strings.Contains(out, "Running") && !strings.Contains(out, "Stopped")) {
		t.Errorf("查 w32time 状态应得到 Running / Stopped(状态名不随语言变),实际 err=%v out=%q", err, out)
	}
	mustFailPS(t, "查不存在的服务", serviceStatusPS("no-such-service-xyz"), "no-such-service-xyz")
	mustFailPS(t, "启动不存在的服务", serviceActionPS("Start-Service", "no-such-service-xyz"), "no-such-service-xyz")

	// -Name 认通配符:服务名要按字面量匹配。'[a-z]32time' 被当成模式时取到的是 W32Time。
	if out, err := runPS(t, serviceStatusPS("[a-z]32time")); err == nil {
		t.Errorf("服务名应按字面量匹配:'[a-z]32time' 被当成模式时取到了别的服务,实际 out=%q", out)
	}
	// 操作类 cmdlet 同样认通配符——用 -WhatIf 验证(不会真的停服务 / 结束进程):转义之后按字面量找不到对象
	for _, c := range []struct{ what, script string }{
		{"Stop-Service", `Stop-Service -Name ([WildcardPattern]::Escape('w32*')) -WhatIf`},
		{"Stop-Process", `Stop-Process -Name ([WildcardPattern]::Escape('explo*')) -WhatIf`},
	} {
		if out, err := runPS(t, `$ErrorActionPreference = 'Stop'; `+c.script); err == nil {
			t.Errorf("%s:转义后带通配符的名字应按字面量找不到对象,实际 out=%q", c.what, out)
		}
	}
	// 对照:同一条命令不转义时按模式匹配到了 W32Time(所以必须转义)
	if out, err := runPS(t, `Stop-Service -Name 'w32*' -WhatIf | Out-String`); err != nil || !strings.Contains(out, "W32Time") {
		t.Errorf("对照:不转义的 'w32*' 应按通配符匹配到 W32Time,实际 err=%v out=%q", err, out)
	}

	// 进程:结束不存在的 PID 应失败
	mustFailPS(t, "结束不存在的进程", procKillPS("99999999"), "99999999")

	// watch check:服务不存在按失败报(此前输出一段空、退出码 0);进程不在输出为空;按 PID 查得到自己
	mustFailPS(t, "watch check 查不存在的服务", watchCheckPS("svc", "no-such-service-xyz"), "no-such-service-xyz")
	if out, err := runPS(t, watchCheckPS("svc", "w32time")); err != nil || (!strings.Contains(out, "W32Time") && !strings.Contains(out, "w32time")) {
		t.Errorf("watch check 查 w32time 应列出它,实际 err=%v out=%q", err, out)
	}
	if out, err := runPS(t, watchCheckPS("proc", "no-such-process-xyz")); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("进程不在应成功且输出为空,实际 err=%v out=%q", err, out)
	}
	pid := strconv.Itoa(os.Getpid())
	if out, err := runPS(t, watchCheckPS("proc", pid)); err != nil || !strings.Contains(out, pid) {
		t.Errorf("按 PID 查测试进程自己应列出来,实际 err=%v out=%q", err, out)
	}
	if out, err := runPS(t, watchCheckPS("proc", "99999999")); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("PID 不在应成功且输出为空,实际 err=%v out=%q", err, out)
	}

	// 日志
	dir := t.TempDir()
	log := filepath.Join(dir, "app.log")
	if err := os.WriteFile(log, []byte("line-1\r\nline-2\r\nline-3 ERROR boom\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644)
	if out, err := runPS(t, logsReadPS(log, 2)); err != nil || strings.TrimSpace(out) != "line-2\r\nline-3 ERROR boom" {
		t.Errorf("logsReadPS 应输出最后两行,实际 err=%v out=%q", err, out)
	}
	mustFailPS(t, "读不存在的日志", logsReadPS(filepath.Join(dir, "nope.log"), 2), "nope.log")
	if out, err := runPS(t, logsListPS(dir)); err != nil || !strings.Contains(out, "app.log") || strings.Contains(out, "a.txt") {
		t.Errorf("logsListPS 应只列出 *.log,实际 err=%v out=%q", err, out)
	}
	if out, err := runPS(t, logsSearchPS(log, "line-3", 5)); err != nil || !strings.Contains(out, "line-3 ERROR boom") {
		t.Errorf("logsSearchPS 应输出匹配的行,实际 err=%v out=%q", err, out)
	}
	if out, err := runPS(t, logsSearchPS(log, "zzz-no-match", 5)); err != nil {
		t.Errorf("没有匹配应成功(输出为空),实际 err=%v out=%q", err, out)
	}

	// sync pull 的列目录:相对路径
	out, err := runPS(t, syncListRelPS(dir))
	var got []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#<") && !strings.HasPrefix(l, "<") {
			got = append(got, l)
		}
	}
	sort.Strings(got)
	if err != nil || strings.Join(got, ",") != "a.txt,app.log" {
		t.Errorf("syncListRelPS 应给出相对路径,实际 err=%v out=%q", err, out)
	}
}

// 守护规则的检查命令每分钟跑一次:在运行的服务 / 进程必须退出码 0 且什么都不输出(否则每分钟
// 一条失败);不在运行的拉起;服务没了按失败报。拉起命令换成 Write-Output,测试不动系统状态。
func TestWatchRulePSRealExecution(t *testing.T) {
	const restart = "Write-Output 'would-restart'"
	// 「在运行的服务」不能写死 w32time:它是触发启动的,闲一会儿自己停——2026-12-22 本机上它是 Stopped,
	// 这条测试就红了(规则如实把它「拉起」)。从几个不会自己停的服务里挑一个此刻在运行的。
	running, err := runPS(t, `Get-Service -Name EventLog,RpcSs,Dhcp,Dnscache,LanmanWorkstation,w32time -ErrorAction SilentlyContinue | Where-Object { $_.Status -eq 'Running' } | Select-Object -First 1 -ExpandProperty Name; exit 0`)
	running = strings.TrimSpace(running)
	if err != nil || running == "" {
		t.Skipf("找不到一个在运行的服务,跳过「在运行」这一条: err=%v out=%q", err, running)
	}
	if out, err := runPS(t, watchSvcCheckPS(running, restart)); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("服务 %s 在运行,规则应退出 0 且什么都不输出,实际 err=%v out=%q", running, err, out)
	}
	stopped, err := runPS(t, `Get-Service | Where-Object { $_.Status -eq 'Stopped' -and $_.StartType -ne 'Disabled' } | Select-Object -First 1 -ExpandProperty Name`)
	if err != nil || strings.TrimSpace(stopped) == "" {
		t.Skipf("找不到一个停着的服务,跳过这一条: err=%v out=%q", err, stopped)
	}
	if out, err := runPS(t, watchSvcCheckPS(strings.TrimSpace(stopped), restart)); err != nil || !strings.Contains(out, "would-restart") || !strings.Contains(out, "restarted") {
		t.Errorf("服务 %s 停着,规则应拉起(退出 0),实际 err=%v out=%q", strings.TrimSpace(stopped), err, out)
	}
	if out, err := runPS(t, watchSvcCheckPS("no-such-service-xyz", restart)); err == nil || !strings.Contains(out, "service not found") {
		t.Errorf("服务不存在应失败并说明,实际 err=%v out=%q", err, out)
	}

	self := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if out, err := runPS(t, watchProcCheckPS(self, restart)); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("进程 %s 在运行,规则应退出 0 且什么都不输出,实际 err=%v out=%q", self, err, out)
	}
	if out, err := runPS(t, watchProcCheckPS("no-such-process-xyz", restart)); err != nil || !strings.Contains(out, "restarted") {
		t.Errorf("进程不在,规则应拉起(退出 0),实际 err=%v out=%q", err, out)
	}
}
