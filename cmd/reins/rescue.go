// CLI rescue 命令(M1 主从架构):主从模式下的故障救援。
//
// 用法:
//
//	reins rescue status -a <master-agent-id>       查主监控的从的状态
//	reins rescue restart -a <master-agent-id>      经主重启从服务
//	reins rescue rollback -a <master-agent-id>     经主 .bak 回滚从
//	reins rescue update -a <slave-agent-id> -v V   经 Relay 推指定版本救援
//
// 这些命令实际上都是通过主 Agent 或直接调 Relay API 来操作从 Agent。
// rescue restart/rollback 通过下发 powershell 给主 Agent,主在本地操作从服务。
// rescue update 直接调 Relay 的 /api/updates/apply(复用现有机制)。
package main

import (
	"context"
	"fmt"
	"strings"
)

// cmdRescue rescue 子命令入口。
func cmdRescue(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins rescue <status|restart|rollback|update> -a <agent-id>")
	}
	switch args[0] {
	case "status":
		return rescueStatus(cfg, args[1:])
	case "restart":
		return rescueRestart(cfg, args[1:])
	case "rollback":
		return rescueRollback(cfg, args[1:])
	case "update":
		return rescueUpdate(cfg, args[1:])
	default:
		return fmt.Errorf("未知 rescue 子命令: %s (可用: status/restart/rollback/update)", args[0])
	}
}

// runRescuePS 向主 Agent 下发救援 powershell 并等待结果展示。
// 2026-08-18 修复:原实现手工构造 body 缺 task_id,被 handlePostTask 拒
// ("task_id 不能为空")——rescue 全系命令实际不可用。
func runRescuePS(cfg config, masterID, desc, cmd string, timeout int) error {
	taskID := "rescue-" + desc + "-" + fmt.Sprint(uniqueNano())
	body := map[string]any{
		"task_id":  taskID,
		"agent_id": masterID,
		"type":     "powershell",
		"payload":  map[string]string{"command": cmd},
		"timeout":  timeout,
	}
	var resp struct {
		TaskID  string `json:"task_id"`
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := apiPost(cfg, "/api/tasks", body, &resp); err != nil {
		return err
	}
	if !jsonMode {
		textf("已下发到主 Agent %s(%s),task_id: %s\n", masterID, desc, resp.TaskID)
	}
	if resp.Status == "pending" && resp.Message != "" {
		if jsonMode {
			outputJSON(resp) // 离线缓存:还没有结果,把提交答复给出去(同 task run 的离线分支)
			return nil
		}
		textf("Agent 离线,任务已缓存: %s\n", resp.Message)
		return nil
	}
	done, _ := waitResult(context.Background(), cfg, taskID, timeout)
	if !done {
		// 被中断或等不到终态(结果可能还在路上)——退出码 3,与其余等待超时的命令一致
		if !jsonMode {
			textln("等待超时,可用 task result 查询结果")
		}
		return errWaitTimeout("等待 " + desc + " 的结果超时(任务可能仍在运行)")
	}
	// 修前到这里一律返回 nil:远端脚本失败(服务起不来 / 没有备份)退出码也是 0,脚本里发现不了
	if taskFailed {
		return errTaskFailed("从服务 " + desc + " 失败(远端输出见上)")
	}
	return nil
}

// rescueArgs 解析 rescue 子命令的参数(只有带值的 flag,不接位置参数);-a 必填。
func rescueArgs(cfg config, args []string, usage string, extra ...string) (config, string, error) {
	a, err := parseArgs(&cfg, args, append([]string{"-a"}, extra...)...)
	if err != nil {
		return cfg, "", err
	}
	if len(a.pos) > 0 {
		return cfg, "", fmt.Errorf("%s\n(rescue 不接位置参数,多余的是: %s)", usage, strings.Join(a.pos, " "))
	}
	masterID := a.Get("-a")
	if masterID == "" {
		return cfg, "", fmt.Errorf("%s", usage)
	}
	return cfg, masterID, nil
}

// rescueStatus 查从的看门狗状态(读 slave-state.json)。
func rescueStatus(cfg config, args []string) error {
	cfg, masterID, err := rescueArgs(cfg, args, "用法: reins rescue status -a <master-agent-id>\n  (查主 Agent 监控的从的状态)")
	if err != nil {
		return err
	}
	cmd := `Get-Content (Join-Path $env:ProgramFiles "reins-master\data\slave-state.json") -ErrorAction SilentlyContinue; if (-not $?) { "无状态记录(从可能从未故障)" }`
	return runRescuePS(cfg, masterID, "status", cmd, 30)
}

// rescueRestartPS 是「重启从服务」的脚本:停、起,再核对状态——修前只要最后一句执行了就是成功,
// 起不来也退出码 0。
func rescueRestartPS(service string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$svc = %s
sc.exe stop $svc 2>$null | Out-Null
Start-Sleep 2
sc.exe start $svc 2>$null | Out-Null
Start-Sleep 2
$state = (sc.exe query $svc | Select-String "STATE") -join ' '
if ($state -match 'RUNNING') { Write-Output "restarted: $state"; exit 0 }
Write-Output "RESTART_FAILED: $state"; exit 1
`, psQuote(service))
}

// rescueRollbackPS 是「用 .bak 顶替从服务程序并重启」的脚本:备份不存在、改名失败、起不来都是失败
// (非零退出),不会在程序没换掉的情况下打印「回滚完成」(修前改名带 SilentlyContinue,失败了照样往下走)。
// slaveDirExpr 是从服务安装目录的 PowerShell 表达式——只接本文件里的常量(测试传临时目录),不接用户输入。
func rescueRollbackPS(slaveDirExpr, service string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$exe = Join-Path (%s) 'reins-slave.exe'
$bak = $exe + '.bak'
$svc = %s
if (-not (Test-Path -LiteralPath $bak)) { Write-Output "ROLLBACK_FAILED: no backup at $bak"; exit 1 }
if (-not (Test-Path -LiteralPath $exe)) { Write-Output "ROLLBACK_FAILED: no exe at $exe"; exit 1 }
try {
    sc.exe stop $svc 2>$null | Out-Null
    Start-Sleep 2
    Move-Item -LiteralPath $exe -Destination ($exe + '.bad') -Force
    Move-Item -LiteralPath $bak -Destination $exe
    sc.exe start $svc 2>$null | Out-Null
} catch {
    Write-Output "ROLLBACK_FAILED: $($_.Exception.Message)"; exit 1
}
Start-Sleep 2
$state = (sc.exe query $svc | Select-String "STATE") -join ' '
if ($state -match 'RUNNING') { Write-Output "rolled back: $state"; exit 0 }
Write-Output "ROLLBACK_FAILED: files replaced but service not running: $state"; exit 1
`, slaveDirExpr, psQuote(service))
}

// rescueRestart 下发重启从服务的命令(经主 Agent 本地 sc.exe)。
func rescueRestart(cfg config, args []string) error {
	cfg, masterID, err := rescueArgs(cfg, args, "用法: reins rescue restart -a <master-agent-id>")
	if err != nil {
		return err
	}
	return runRescuePS(cfg, masterID, "restart", rescueRestartPS("reins-slave"), 60)
}

// rescueRollback 下发 .bak 回滚命令(经主 Agent 本地 rename)。
func rescueRollback(cfg config, args []string) error {
	cfg, masterID, err := rescueArgs(cfg, args, "用法: reins rescue rollback -a <master-agent-id>")
	if err != nil {
		return err
	}
	return runRescuePS(cfg, masterID, "rollback", rescueRollbackPS(`Join-Path $env:ProgramFiles 'reins-slave'`, "reins-slave"), 90)
}

// rescueUpdate 经 Relay 直接给从推版本(复用 update push 机制)。
// 这是最强的救援:推一个已知好的版本覆盖故障的从。
func rescueUpdate(cfg config, args []string) error {
	usage := "用法: reins rescue update -a <slave-agent-id> -v <version>\n  (直接给从推指定版本,复用 update 机制)"
	a, err := parseArgs(&cfg, args, "-a", "-v")
	if err != nil {
		return err
	}
	if len(a.pos) > 0 || a.Get("-a") == "" || a.Get("-v") == "" {
		return fmt.Errorf("%s", usage)
	}
	slaveID, version := a.Get("-a"), a.Get("-v")
	// 复用 update push 逻辑(直接调 apply API)
	body := map[string]any{
		"agent_id": slaveID,
		"version":  version,
		"force":    true, // 救援场景强制更新
	}
	var resp map[string]any
	if err := apiPost(cfg, "/api/updates/apply", body, &resp); err != nil {
		return err
	}
	if jsonMode {
		resp["slave_agent_id"] = slaveID
		outputJSON(resp)
		return nil
	}
	textf("✅ 救援更新已下发:从 %s → 版本 %s (force=true)\n", slaveID, version)
	textf("   task_id: %v\n", resp["task_id"])
	textf("   从将走 rename+copy+SCM 重启,用 agent list 查版本变化\n")
	return nil
}
