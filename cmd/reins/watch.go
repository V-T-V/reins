// CLI watch 命令 — 进程/服务守护(F4 扩展)。
//
// 用途:监控远端关键进程或服务,不在运行就拉起。
// 通过 cron 实现:定期检查进程/服务状态,不运行则执行拉起命令。规则按目标 Agent 的平台
// 选方言(Windows 是 PowerShell,Linux 是 sh 脚本)。
//
// 用法:
//
//	reins watch add -a <agent> --proc <name> [--restart "<启动命令>"]
//	reins watch add -a <agent> --svc <service-name> [--restart "<启动命令>"] [--interval "*/1 * * * *"]
//	reins watch list                         (列出所有 watch 规则)
//	reins watch remove <rule-id>
//	reins watch check -a <agent> [--svc <name> | --proc <name|pid>]   (手动检查一次)
//
// --restart 是「不在运行时执行什么」:Windows 上是一段 PowerShell,默认是 Start-Service /
// Start-Process;Linux 上是一条 shell 命令,服务默认 systemctl start,进程必须自己给。
package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// cmdWatch watch 子命令入口。
func cmdWatch(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins watch <add|list|remove|check> [args]")
	}
	switch args[0] {
	case "add", "create":
		return watchAdd(cfg, args[1:])
	case "list", "ls":
		return watchList(cfg, args[1:])
	case "remove", "rm", "delete":
		return watchRemove(cfg, args[1:])
	case "check", "status":
		return watchCheck(cfg, args[1:])
	default:
		return fmt.Errorf("未知 watch 子命令: %s (可用: add list remove check)", args[0])
	}
}

// watchAdd 添加守护规则(转换为 cron + 条件命令)。
func watchAdd(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--proc", "--svc", "--interval", "--restart")
	if err != nil {
		return err
	}
	agentID, procName, svcName := a.Get("-a"), a.Get("--proc"), a.Get("--svc")
	interval, restart := a.Get("--interval"), a.Get("--restart")
	if interval == "" {
		interval = "*/1 * * * *" // 每分钟检查
	}
	if agentID == "" {
		return fmt.Errorf("-a <agent> 必填")
	}
	if (procName == "") == (svcName == "") {
		return fmt.Errorf("需要 --proc <进程名> 或 --svc <服务名>(一次守护一个)")
	}
	if strings.ContainsAny(interval+restart, "\x00") || strings.ContainsAny(interval, "\r\n") {
		return fmt.Errorf("--interval / --restart 里不能有换行或空字符")
	}
	linux := isLinuxAgent(cfg, agentID)

	var checkPS, checkSh, desc string
	if svcName != "" {
		if err := validServiceNameFor(svcName, linux); err != nil {
			return err
		}
		// 服务不存在就别建规则——否则这条规则每分钟失败一次
		if err := serviceExists(cfg, agentID, svcName, linux); err != nil {
			return err
		}
		if restart == "" {
			if linux {
				restart = "systemctl start -- " + shQuote(svcName)
			} else {
				restart = "Start-Service -Name " + psLiteralName(svcName)
			}
		}
		checkPS = watchSvcCheckPS(svcName, restart)
		checkSh = fmt.Sprintf(`# reins-watch
if ! systemctl is-active --quiet -- %s; then %s; echo restarted; fi`, shQuote(svcName), restart)
		desc = "守护服务 " + svcName
	} else {
		if err := validProcTarget(procName); err != nil {
			return err
		}
		if isAllDigit(procName) {
			return fmt.Errorf("--proc 要给进程名,不是 PID(进程重启后 PID 会变,按 PID 写的规则每次检查都会拉起): %s", procName)
		}
		if linux {
			if len(procName) > linuxProcNameLimit {
				return fmt.Errorf("进程名 %s 有 %d 个字符:Linux 上进程名最长 %d 个字符,按名字查不到更长的名字(可以改成守护它的 systemd 服务)", procName, len(procName), linuxProcNameLimit)
			}
			// 没有 pgrep 的机器上这条规则每次检查都失败:先确认,不建跑不了的规则
			if _, err := runOpsScript(cfg, agentID, "command -v pgrep >/dev/null 2>&1", 10); err != nil {
				return fmt.Errorf("目标 Agent %s 上没有 pgrep,进程守护的规则没法检查进程(可以改成守护它的 systemd 服务): %w", agentID, err)
			}
		}
		if restart == "" {
			if linux {
				return fmt.Errorf("守护进程在 Linux 上需要用 --restart 给出启动命令,例如 --restart 'systemctl start myapp'")
			}
			restart = "Start-Process -FilePath " + psQuote(procName)
		}
		checkPS = watchProcCheckPS(procName, restart)
		checkSh = watchProcCheckSh(procName, restart)
		desc = "守护进程 " + procName
	}

	// 创建 cron 规则(定期检查 + 不在运行就拉起)。按目标 Agent 的平台选任务类型——
	// 此前一律 powershell,Linux Agent 上每分钟失败一次。
	rule := cronRuleCLI{CronExpr: interval, TaskType: "powershell", AgentID: agentID, Timeout: 30}
	if linux {
		rule.TaskType = "script"
		rule.Payload, _ = json.Marshal(struct {
			Content string `json:"content"`
			Lang    string `json:"lang"`
		}{Content: checkSh, Lang: "sh"})
	} else {
		rule.Payload, _ = json.Marshal(struct {
			Command string `json:"command"`
		}{Command: checkPS})
	}

	var created cronRuleCLI
	if err := apiPost(cfg, "/api/crons", rule, &created); err != nil {
		return err
	}

	if jsonMode {
		outputJSON(map[string]string{"cron_id": created.ID, "agent_id": agentID, "desc": desc, "interval": interval})
		return nil
	}
	textf("✅ 守护规则已创建\n")
	textf("   %s (agent=%s)\n", desc, agentID)
	textf("   检查间隔: %s\n", interval)
	check := checkPS
	if linux {
		check = checkSh
	}
	textf("   检查 / 拉起命令: %s\n", strings.TrimSpace(check))
	textf("   cron ID: %s\n", created.ID)
	return nil
}

// linuxProcNameLimit Linux 的进程名(comm)在内核里最长 15 个字符:pgrep -x 按它匹配,
// 更长的名字永远匹配不到(规则会每分钟把进程拉起一次)。
const linuxProcNameLimit = 15

// watchSvcCheckPS 服务守护的检查命令(PowerShell):服务不在 Running 才拉起;服务不存在按失败报
// (建规则前已确认过存在,被卸载了就该让人看到)。在运行时最后一句是不执行的 if,退出码 0。
func watchSvcCheckPS(svcName, restart string) string {
	return fmt.Sprintf(`# reins-watch
$s = Get-Service -Name %s -ErrorAction SilentlyContinue
if (-not $s) { Write-Error ('service not found: ' + %s); exit 1 }
if ($s.Status -ne 'Running') { %s; Write-Output 'restarted' }`, psLiteralName(svcName), psQuote(svcName), restart)
}

// watchProcCheckPS 进程守护的检查命令(PowerShell):进程不在才拉起。
func watchProcCheckPS(procName, restart string) string {
	return fmt.Sprintf(`# reins-watch
$p = Get-Process -Name %s -ErrorAction SilentlyContinue
if (-not $p) { %s; Write-Output 'restarted' }`, psLiteralName(procName), restart)
}

// watchProcCheckSh 进程守护的检查命令(sh):进程不在才拉起。pgrep 的退出码 0 是找到、1 是
// 没找到,其余是真错误——查不了就不拉起,按失败报。名字按正则转义(pgrep -x 用正则匹配,
// 'a.b' 不转义会连 axb 一起算在运行)。
func watchProcCheckSh(procName, restart string) string {
	return fmt.Sprintf(`# reins-watch
command -v pgrep >/dev/null 2>&1 || { echo "pgrep not available" >&2; exit 1; }
pgrep -x -- %s >/dev/null; rc=$?
[ "$rc" -eq 0 ] && exit 0
[ "$rc" -eq 1 ] || exit "$rc"
%s; echo restarted`, shQuote(regexp.QuoteMeta(procName)), restart)
}

// watchMarker 是守护规则的检查命令里带的标记:watch list 靠它认规则(两种方言都认得)。
const watchMarker = "reins-watch"

// serviceExists 确认服务在目标 Agent 上存在(查不到状态就报错)。
func serviceExists(cfg config, agentID, name string, linux bool) error {
	var err error
	if linux {
		_, err = runOpsScript(cfg, agentID, serviceStatusSh(name), 10)
	} else {
		_, err = runOpsTask(cfg, agentID, serviceStatusPS(name), 10)
	}
	if err != nil {
		return fmt.Errorf("服务 %s 在 Agent %s 上不存在或查不到: %w", name, agentID, err)
	}
	return nil
}

// watchList 列出守护规则:检查命令里带 reins-watch 标记的,或(旧规则)含 Get-Service /
// Get-Process 的 cron。
func watchList(cfg config, args []string) error {
	var resp struct {
		Crons   []cronRuleCLI `json:"crons"`
		Count   int           `json:"count"`
		Enabled bool          `json:"enabled"`
	}
	if err := apiGet(cfg, "/api/crons", &resp); err != nil {
		return err
	}

	watchRules := []cronRuleCLI{}
	if resp.Enabled && resp.Count > 0 {
		for _, c := range resp.Crons {
			payloadStr := string(c.Payload)
			if strings.Contains(payloadStr, watchMarker) ||
				strings.Contains(payloadStr, "Get-Service") || strings.Contains(payloadStr, "Get-Process") ||
				strings.Contains(payloadStr, "Start-Service") || strings.Contains(payloadStr, "Start-Process") {
				watchRules = append(watchRules, c)
			}
		}
	}

	if jsonMode {
		outputJSON(map[string]any{"rules": watchRules, "count": len(watchRules), "enabled": resp.Enabled})
		return nil
	}
	if !resp.Enabled || resp.Count == 0 {
		textln("无定时规则")
		return nil
	}

	if len(watchRules) == 0 {
		textln("无守护规则(用 watch add 创建)")
		return nil
	}

	textf("守护规则 (%d):\n", len(watchRules))
	for _, r := range watchRules {
		enabled := "true"
		if r.Enabled != nil && !*r.Enabled {
			enabled = "false"
		}
		textf("  %s  cron=%s  type=%s  agent=%s  enabled=%s\n", r.ID, r.CronExpr, r.TaskType, r.AgentID, enabled)
	}
	return nil
}

// watchRemove 删除守护规则(复用 cron delete)。
func watchRemove(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins watch remove <rule-id>")
	}
	ruleID := args[0]
	return cronDelete(cfg, []string{ruleID})
}

// watchCheck 手动检查一次(不发 cron,直接执行检查命令)。此前服务名 / 进程名原样拼进
// 远端命令、不校验,平台查不到时只试 PowerShell。
func watchCheck(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--proc", "--svc")
	if err != nil {
		return err
	}
	agentID, procName, svcName := a.Get("-a"), a.Get("--proc"), a.Get("--svc")
	if agentID == "" {
		return fmt.Errorf("-a <agent> 必填")
	}
	kind, name, label := "", "", ""
	switch {
	case svcName != "" && procName != "":
		return fmt.Errorf("--proc 与 --svc 只能指定一个")
	case svcName != "":
		kind, name, label = "svc", svcName, "服务"
	case procName != "":
		kind, name, label = "proc", procName, "进程"
	default:
		return fmt.Errorf("需要 --proc 或 --svc 指定检查目标")
	}
	osName := agentOS(cfg, agentID)
	if kind == "svc" {
		// 平台查不到时两种方言都会试,按较严的那一边校验(Linux 上 systemctl 把通配符当模式)
		if err := validServiceNameFor(name, osName == "" || strings.HasPrefix(osName, "linux")); err != nil {
			return err
		}
	} else if err := validProcTarget(name); err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, watchCheckPS(kind, name), watchCheckSh(kind, name), 10)
	if err != nil {
		return fmt.Errorf("查询%s %s 失败: %w", label, name, err)
	}
	if jsonMode {
		outputOpsJSON(res) // 进程没在运行时是 {"stdout": "", …}
		return nil
	}
	if kind == "proc" && strings.TrimSpace(res.Stdout) == "" {
		textf("⚠️ 进程 %s 未运行\n", name)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// watchCheckPS 手动检查服务或进程。服务不存在时任务失败($ErrorActionPreference = 'Stop',
// 此前输出一段空、退出码 0);进程不在时输出为空,不算错误——末尾要显式 exit 0:Get-Process
// 找不到进程即使 -ErrorAction SilentlyContinue,$? 也是假,PowerShell 按它给进程退出码 1,
// Agent 就把这次检查记成失败了(真实 PowerShell 里实测)。
func watchCheckPS(kind, name string) string {
	if kind == "svc" {
		return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Get-Service -Name %s | Select-Object Name,Status,StartType | Format-Table -AutoSize | Out-String`, psLiteralName(name))
	}
	if isAllDigit(name) {
		return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Get-Process -Id %s -ErrorAction SilentlyContinue | Select-Object Name,Id,CPU,WS | Format-Table -AutoSize | Out-String; exit 0`, name)
	}
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Get-Process -Name %s -ErrorAction SilentlyContinue | Select-Object Name,Id,CPU,WS | Format-Table -AutoSize | Out-String; exit 0`, psLiteralName(name))
}

// watchCheckSh 与 watchCheckPS 同语义:服务不存在(或没有 systemctl)时失败;进程不在时成功且
// 输出为空。按名字查进程要 pgrep(退出码 1 是没找到,不算错误)。
func watchCheckSh(kind, name string) string {
	if kind == "svc" {
		return fmt.Sprintf(`u=%s
if ! command -v systemctl >/dev/null 2>&1; then echo "systemctl not available" >&2; exit 1; fi
load=$(systemctl show -p LoadState --value -- "$u" 2>/dev/null)
if [ "$load" = "not-found" ] || [ -z "$load" ]; then echo "service not found: $u" >&2; exit 1; fi
systemctl status --no-pager -- "$u" 2>&1 | head -5
echo "enabled:$(systemctl is-enabled -- "$u" 2>/dev/null || true)"`, shQuote(name))
	}
	if isAllDigit(name) {
		return fmt.Sprintf(`ps -p %s -o pid=,user=,etime=,args= 2>/dev/null || true`, name)
	}
	return fmt.Sprintf(`n=%s
if [ ${#n} -gt %d ]; then echo "process name is longer than %d characters: Linux process names are cut at %d, cannot match by name" >&2; exit 1; fi
command -v pgrep >/dev/null 2>&1 || { echo "pgrep not available" >&2; exit 1; }
pgrep -a -x -- %s; rc=$?; [ "$rc" -eq 1 ] && exit 0; exit "$rc"`, shQuote(name), linuxProcNameLimit, linuxProcNameLimit, linuxProcNameLimit, shQuote(regexp.QuoteMeta(name)))
}
