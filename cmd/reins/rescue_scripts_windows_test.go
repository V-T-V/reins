//go:build windows

package main

// rescue restart / rollback 下发给主 Agent 的 PowerShell 脚本在本机真的跑一遍:
// sc.exe / Start-Sleep 换成桩(不碰任何服务、不等),用临时目录里的假 exe / .bak 验证文件确实换了。
// 修前的两段脚本作为对照(原文来自 5f2e111,只把服务名和安装目录换成测试用的):同样的桩下,
// 服务起不来也退出码 0、照样打印「回滚完成」。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const rescueTestService = "reins-test-svc"

// rescueStub 在脚本之前定义同名函数——PowerShell 里函数优先于同名外部命令,脚本里的 sc.exe /
// Start-Sleep 都落在桩上:sc.exe 只改 $script:running、按它回答 query,$script:startFails 为真时
// start 无效;Start-Sleep 不等。
const rescueStub = `
function global:Start-Sleep { }
function global:sc.exe {
    if ($args[0] -eq 'query') {
        if ($script:running) { 'STATE : 4 RUNNING' } else { 'STATE : 1 STOPPED' }
        return
    }
    if ($args[0] -eq 'start' -and -not $script:startFails) { $script:running = $true }
    if ($args[0] -eq 'stop') { $script:running = $false }
}
$script:running = $false
$script:startFails = $false
`

// 修前的 restart 脚本(只换了服务名):起不来也退出码 0。
const oldRescueRestart = `sc.exe stop ` + rescueTestService + ` 2>$null; Start-Sleep 2; sc.exe start ` + rescueTestService +
	`; Start-Sleep 2; sc.exe query ` + rescueTestService + ` | Select-String "STATE"`

// 修前的 rollback 脚本(只换了服务名;安装目录由测试填):改名带 SilentlyContinue、起不来照样「回滚完成」。
const oldRescueRollback = `
$exe = Join-Path %s 'reins-slave.exe'
$bak = $exe + ".bak"
if (-not (Test-Path $bak)) { "无 .bak 备份,无法回滚"; exit 1 }
sc.exe stop ` + rescueTestService + ` 2>$null
Start-Sleep 2
Move-Item $exe ($exe + ".bad") -Force -ErrorAction SilentlyContinue
Move-Item $bak $exe -Force
sc.exe start ` + rescueTestService + `
Start-Sleep 2
"回滚完成: " + (sc.exe query ` + rescueTestService + ` | Select-String "STATE")
`

func TestRescueScriptsRealExecution(t *testing.T) {
	// 桩先自证:sc.exe 没被函数接住的话(真去启动一个不存在的服务,无害),后面绝不能跑
	out, err := runPS(t, rescueStub+`sc.exe start nowhere; if ($script:running) { 'STUB_OK' } else { 'STUB_MISSING' }`)
	if err != nil || !strings.Contains(out, "STUB_OK") {
		t.Fatalf("sc.exe 桩没有生效,不往下跑: %v %s", err, out)
	}

	t.Run("restart: 起来了", func(t *testing.T) {
		out, err := runPS(t, rescueStub+rescueRestartPS(rescueTestService))
		if err != nil {
			t.Fatalf("不该失败: %v %s", err, out)
		}
		if !strings.Contains(out, "restarted: STATE : 4 RUNNING") {
			t.Errorf("应打印 restarted 与服务状态,实际 %q", strings.TrimSpace(out))
		}
	})

	t.Run("restart: 起不来 → RESTART_FAILED + 非零退出", func(t *testing.T) {
		out, err := runPS(t, rescueStub+"$script:running = $true; $script:startFails = $true\n"+rescueRestartPS(rescueTestService))
		if err == nil {
			t.Errorf("服务起不来应非零退出,实际退出码 0: %q", strings.TrimSpace(out))
		}
		if !strings.Contains(out, "RESTART_FAILED") || !strings.Contains(out, "STOPPED") {
			t.Errorf("应打印 RESTART_FAILED 与实际状态,实际 %q", strings.TrimSpace(out))
		}
	})

	t.Run("对照: 修前的 restart 脚本起不来也是退出码 0", func(t *testing.T) {
		out, err := runPS(t, rescueStub+"$script:running = $true; $script:startFails = $true\n"+oldRescueRestart)
		if err != nil {
			t.Fatalf("修前的脚本在这里应当「成功」(这正是问题): %v %s", err, out)
		}
		if !strings.Contains(out, "STOPPED") {
			t.Errorf("对照没成立:服务应是 STOPPED,实际 %q", strings.TrimSpace(out))
		}
	})

	t.Run("rollback: 成功", func(t *testing.T) {
		dir, exe := writeSlaveFiles(t, "new-build", "last-good")
		out, err := runPS(t, rescueStub+rescueRollbackPS(psQuote(dir), rescueTestService))
		if err != nil {
			t.Fatalf("不该失败: %v %s", err, out)
		}
		if !strings.Contains(out, "rolled back: STATE : 4 RUNNING") {
			t.Errorf("应打印 rolled back 与服务状态,实际 %q", strings.TrimSpace(out))
		}
		if got := readFileT(t, exe); got != "last-good" {
			t.Errorf("exe 应换成 .bak 的内容,实际 %q", got)
		}
		if got := readFileT(t, exe+".bad"); got != "new-build" {
			t.Errorf("换下来的程序应在 .bad 里,实际 %q", got)
		}
		if _, err := os.Stat(exe + ".bak"); !os.IsNotExist(err) {
			t.Errorf(".bak 应当已经不在原处(被移到 exe),stat err = %v", err)
		}
	})

	t.Run("rollback: 没有 .bak → ROLLBACK_FAILED,文件不动", func(t *testing.T) {
		dir, exe := writeSlaveFiles(t, "new-build", "")
		out, err := runPS(t, rescueStub+rescueRollbackPS(psQuote(dir), rescueTestService))
		if err == nil {
			t.Errorf("没有备份应非零退出,实际退出码 0: %q", strings.TrimSpace(out))
		}
		if !strings.Contains(out, "ROLLBACK_FAILED: no backup") {
			t.Errorf("应说明没有备份,实际 %q", strings.TrimSpace(out))
		}
		if got := readFileT(t, exe); got != "new-build" {
			t.Errorf("exe 不该被动过,实际 %q", got)
		}
	})

	t.Run("rollback: 文件换了但服务起不来 → ROLLBACK_FAILED(如实说文件已替换)", func(t *testing.T) {
		dir, exe := writeSlaveFiles(t, "new-build", "last-good")
		out, err := runPS(t, rescueStub+"$script:startFails = $true\n"+rescueRollbackPS(psQuote(dir), rescueTestService))
		if err == nil {
			t.Errorf("服务起不来应非零退出,实际退出码 0: %q", strings.TrimSpace(out))
		}
		if !strings.Contains(out, "ROLLBACK_FAILED: files replaced but service not running") {
			t.Errorf("应说明文件已换、服务没起来,实际 %q", strings.TrimSpace(out))
		}
		if got := readFileT(t, exe); got != "last-good" {
			t.Errorf("文件此时应已换成 .bak 的内容,实际 %q", got)
		}
	})

	t.Run("对照: 修前的 rollback 脚本起不来也打印「回滚完成」+ 退出码 0", func(t *testing.T) {
		dir, exe := writeSlaveFiles(t, "new-build", "last-good")
		out, err := runPS(t, rescueStub+"$script:startFails = $true\n"+strings.Replace(oldRescueRollback, "%s", psQuote(dir), 1))
		if err != nil {
			t.Fatalf("修前的脚本在这里应当「成功」(这正是问题): %v %s", err, out)
		}
		if !strings.Contains(out, "回滚完成") || !strings.Contains(out, "STOPPED") {
			t.Errorf("对照没成立:应打印「回滚完成」且状态是 STOPPED,实际 %q", strings.TrimSpace(out))
		}
		if got := readFileT(t, exe); got != "last-good" {
			t.Errorf("对照没成立:文件应已被换成 .bak 的内容,实际 %q", got)
		}
	})
}

// writeSlaveFiles 在临时目录里放一个假 reins-slave.exe(newBuild)和可选的 .bak(bak)。
func writeSlaveFiles(t *testing.T, newBuild, bak string) (dir, exe string) {
	t.Helper()
	dir = t.TempDir()
	exe = filepath.Join(dir, "reins-slave.exe")
	if err := os.WriteFile(exe, []byte(newBuild), 0o644); err != nil {
		t.Fatal(err)
	}
	if bak != "" {
		if err := os.WriteFile(exe+".bak", []byte(bak), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, exe
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<读不到: " + err.Error() + ">"
	}
	return string(b)
}
