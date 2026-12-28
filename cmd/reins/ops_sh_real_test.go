package main

// 运维命令的 sh 脚本在真实的 sh 里执行(调用方式与 Agent 的 script 执行器一致:写临时文件、
// `sh <文件>`——Linux 上那是 dash):读 / 列 / 搜日志、列目录、结束进程、查服务状态、手动检查
// (watch check)与守护规则的检查命令,以及各自的失败路径(文件不存在、目录不存在、进程不存在)。
// Windows 上是 Git Bash(没有 systemctl / pgrep,那几条按「查不到」处理),Linux 门禁的 WSL 上
// 是真实的 systemd 与 procps。

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestOpsShScriptsRealExecution(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "app.log")
	lines := []string{"line-1", "line-2", "line-3 ERROR boom", "line-4", "line-5"}
	if err := os.WriteFile(log, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("b"), 0o644)
	if _, err := runShell(t, "printf a > "+shellPath(filepath.Join(dir, "a.txt"))); err != nil {
		t.Skipf("bash 不可用,跳过 sh 脚本的真实执行: %v", err)
	}
	missing := shellPath(filepath.Join(dir, "nope.log"))
	p := shellPath(log)

	// 读日志:只要末尾 N 行
	out, err := runShell(t, logsReadSh(p, 2))
	if err != nil || strings.TrimSpace(out) != "line-4\nline-5" {
		t.Errorf("logsReadSh 应输出最后两行,实际 err=%v out=%q", err, out)
	}
	out, err = runShell(t, logsReadSh(missing, 2))
	if err == nil || !strings.Contains(out, "log file not found") {
		t.Errorf("文件不存在应失败并说明,实际 err=%v out=%q", err, out)
	}

	// 列日志文件
	out, err = runShell(t, logsListSh(shellPath(dir)))
	if err != nil || !strings.Contains(out, "app.log") || strings.Contains(out, "a.txt") {
		t.Errorf("logsListSh 应只列出 *.log,实际 err=%v out=%q", err, out)
	}
	empty := t.TempDir()
	if out, err = runShell(t, logsListSh(shellPath(empty))); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("没有日志文件应成功且输出为空,实际 err=%v out=%q", err, out)
	}
	out, err = runShell(t, logsListSh(missing))
	if err == nil || !strings.Contains(out, "log directory not found") {
		t.Errorf("目录不存在应失败并说明,实际 err=%v out=%q", err, out)
	}

	// 搜日志:没匹配不算错误
	out, err = runShell(t, logsSearchSh(p, "line-3", 5))
	if err != nil || !strings.Contains(out, "line-3 ERROR boom") {
		t.Errorf("logsSearchSh 应输出匹配的行,实际 err=%v out=%q", err, out)
	}
	if out, err = runShell(t, logsSearchSh(p, "zzz-no-match", 5)); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("没有匹配应成功且输出为空(grep 退出码 1 不是错误),实际 err=%v out=%q", err, out)
	}
	if out, err = runShell(t, logsSearchSh(missing, "x", 5)); err == nil || !strings.Contains(out, "log file not found") {
		t.Errorf("文件不存在应失败,实际 err=%v out=%q", err, out)
	}

	// sync pull 的列目录:相对路径
	out, err = runShell(t, syncListRelSh(shellPath(dir)))
	got := []string{}
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			got = append(got, l)
		}
	}
	sort.Strings(got)
	if err != nil || strings.Join(got, ",") != "a.txt,app.log,sub/b.txt" {
		t.Errorf("syncListRelSh 应给出相对路径,实际 err=%v out=%q", err, out)
	}
	if out, err = runShell(t, syncListRelSh(missing)); err == nil || !strings.Contains(out, "remote directory not found") {
		t.Errorf("目录不存在应失败,实际 err=%v out=%q", err, out)
	}

	// 结束不存在的进程:失败
	if out, err = runShell(t, procKillSh("99999999")); err == nil {
		t.Errorf("结束不存在的进程应失败,实际 out=%q", out)
	}
	if _, pkillErr := runShell(t, "command -v pkill"); pkillErr == nil { // Git Bash 没有 pkill
		if out, err = runShell(t, procKillSh("no-such-process-xyz")); err == nil || !strings.Contains(out, "no process named") {
			t.Errorf("按名字结束不存在的进程应失败并说明,实际 err=%v out=%q", err, out)
		}
	}

	// 查不存在的服务:失败并说明(systemctl 不可用时也算查不到)
	out, err = runShell(t, serviceStatusSh("no-such-unit-xyz.service"))
	if err == nil || (!strings.Contains(out, "not found") && !strings.Contains(out, "systemctl not available")) {
		t.Errorf("服务不存在应失败并说明,实际 err=%v out=%q", err, out)
	}
}

// liveSystemdUnit 返回一个存在且在运行的 systemd 单元;systemd 不可用(Git Bash)时返回空。
// Linux 门禁的 WSL(Ubuntu 24.04)与 GitHub 的 ubuntu runner 上 systemd 都是真在跑的。
func liveSystemdUnit(t *testing.T) string {
	t.Helper()
	if out, err := runShell(t, "command -v systemctl >/dev/null 2>&1 && systemctl show -p LoadState --value -- systemd-journald.service"); err != nil || strings.TrimSpace(out) != "loaded" {
		return ""
	}
	for _, u := range []string{"systemd-journald.service", "dbus.service", "cron.service", "systemd-logind.service"} {
		if out, err := runShell(t, "systemctl is-active -- "+shQuote(u)); err == nil && strings.TrimSpace(out) == "active" {
			return u
		}
	}
	return ""
}

// watch check 与守护规则的 sh 脚本在真实的 sh 里执行。Windows 上是 Git Bash 的 sh(没有
// systemctl / pgrep,验的是「查不到就明说」);Linux 门禁的 WSL 上有真实的 systemd 与 pgrep。
func TestWatchShRealExecution(t *testing.T) {
	if _, err := runShell(t, "true"); err != nil {
		t.Skipf("sh 不可用,跳过 sh 脚本的真实执行: %v", err)
	}

	// 服务:单元不存在 / systemctl 不可用 → 失败并说明
	out, err := runShell(t, watchCheckSh("svc", "no-such-unit-xyz.service"))
	if err == nil || (!strings.Contains(out, "not found") && !strings.Contains(out, "systemctl not available")) {
		t.Errorf("服务不存在应失败并说明,实际 err=%v out=%q", err, out)
	}
	if unit := liveSystemdUnit(t); unit != "" {
		if out, err := runShell(t, serviceStatusSh(unit)); err != nil || strings.TrimSpace(out) != "active" {
			t.Errorf("真实 systemd 上查 %s 应得到 active,实际 err=%v out=%q", unit, err, out)
		}
		if out, err := runShell(t, watchCheckSh("svc", unit)); err != nil || !strings.Contains(out, "enabled:") {
			t.Errorf("真实 systemd 上查 %s 应成功并带 enabled: 行,实际 err=%v out=%q", unit, err, out)
		}
	}

	// 进程:PID 不存在 → 成功、输出为空;名字超过 15 个字符 → 明说查不了(不是「未运行」)
	if out, err := runShell(t, watchCheckSh("proc", "99999999")); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("PID 不存在应成功且输出为空,实际 err=%v out=%q", err, out)
	}
	if out, err := runShell(t, watchCheckSh("proc", "a-very-long-process-name")); err == nil || !strings.Contains(out, "longer than 15") {
		t.Errorf("名字超过 15 个字符应失败并说明,实际 err=%v out=%q", err, out)
	}
	if _, pgrepErr := runShell(t, "command -v pgrep"); pgrepErr != nil {
		// 没有 pgrep:明说,而不是报「未运行」
		if out, err := runShell(t, watchCheckSh("proc", "nosuchproc")); err == nil || !strings.Contains(out, "pgrep not available") {
			t.Errorf("没有 pgrep 应失败并说明,实际 err=%v out=%q", err, out)
		}
		return
	}

	// 真实的 pgrep:名字不在是正常答案;正则元字符按字面量匹配('system.' 不会匹配到 systemd)
	if out, err := runShell(t, watchCheckSh("proc", "nosuchproc")); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("进程不在应成功且输出为空,实际 err=%v out=%q", err, out)
	}
	if out, err := runShell(t, watchCheckSh("proc", "system.")); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("'system.' 应按字面量匹配(匹配不到任何进程),实际 err=%v out=%q", err, out)
	}
	// 守护规则的检查命令:在运行的进程不拉起;'system.' 匹配不到 → 拉起
	if out, err := runShell(t, watchProcCheckSh("systemd", "echo restarted")); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("systemd 在运行,规则不应拉起,实际 err=%v out=%q", err, out)
	}
	if out, err := runShell(t, watchProcCheckSh("system.", "echo restarted")); err != nil || !strings.Contains(out, "restarted") {
		t.Errorf("'system.' 按字面量匹配不到进程,规则应拉起,实际 err=%v out=%q", err, out)
	}
}
