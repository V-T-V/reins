// CLI logs 命令 — 远端日志文件实时 tail(类似 kubectl logs -f)。
//
// 用法:
//
//	reins logs tail -a <agent> <file> [--lines 100] [--filter "ERROR"] [--timeout 300]
//	reins logs read -a <agent> <file> [--offset 0] [--limit 1000]
//	reins logs list -a <agent> <dir>      (列出目录下日志文件)
//	reins logs search -a <agent> <file> <pattern> [--max 50]
//
// 场景:排查 Agent 侧应用的实时日志,无需 SSH 登录。
package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/V-T-V/reins/proto"
)

// cmdLogs logs 子命令入口。
func cmdLogs(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins logs <tail|read|list|search> -a <agent> [file]")
	}
	switch args[0] {
	case "tail", "follow", "f":
		return logsTail(cfg, args[1:])
	case "read", "cat":
		return logsRead(cfg, args[1:])
	case "list", "ls":
		return logsList(cfg, args[1:])
	case "search", "grep":
		return logsSearch(cfg, args[1:])
	default:
		return fmt.Errorf("未知 logs 子命令: %s (可用: tail read list search)", args[0])
	}
}

// logsRead 读取日志文件(一次性)。平台感知:Linux 直接 tail,Windows 走
// Get-Content;未知平台保留旧的双发回退。
func logsRead(cfg config, args []string) error {
	agentID := extractArg(args, "-a")
	filePath := posArg(args, 1)
	if agentID == "" || filePath == "" {
		return fmt.Errorf("用法: reins logs read -a <agent> <file> [--limit 1000]")
	}
	limit := 1000
	if l := extractArg(args, "--limit"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}
	var stdout string
	var err error
	switch agentOS(cfg, agentID) {
	case "":
		// 未知平台:旧的先 PS 后 sh 盲发(向后兼容)
		cmd := fmt.Sprintf("Get-Content '%s' -Tail %d -ErrorAction SilentlyContinue", filePath, limit)
		stdout, err = runOpsTask(cfg, agentID, cmd, 15)
		if err != nil {
			cmd = fmt.Sprintf("tail -n %d '%s' 2>/dev/null", limit, filePath)
			stdout, err = runOpsTask(cfg, agentID, cmd, 15)
		}
	default:
		if isLinuxAgent(cfg, agentID) {
			stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("tail -n %d '%s' 2>/dev/null", limit, filePath), 15)
		} else {
			stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("Get-Content '%s' -Tail %d -ErrorAction SilentlyContinue", filePath, limit), 15)
		}
	}
	if err != nil {
		return err
	}
	fmt.Println(stdout)
	return nil
}

// logsTail 实时 tail 日志:流式任务 + stdout 原样打印(行一到就出)。
//
// 此前是「POST /api/tasks 再每秒轮询,结果出来才整段打印」——名为实时,从没实时过;
// 跟到时长上限被 Agent 结束时还按失败静默(退出码 0、什么都不打)。--filter 在本地按行
// 过滤(两个平台同一个正则方言,过滤串不进远端命令)。
func logsTail(cfg config, args []string) error {
	agentID := extractArg(args, "-a")
	filePath := posArg(args, 1)
	if agentID == "" || filePath == "" {
		return fmt.Errorf("用法: reins logs tail -a <agent> <file> [--lines 50] [--filter ERROR] [--timeout 300]")
	}
	lines, err := parseCountArg(args, "--lines", 50, 0, 1_000_000)
	if err != nil {
		return err
	}
	// Relay 的流式端点单条流最长 600 秒(任务超时 + 10);上限压在 590 以内,
	// 否则流先关、任务还在 Agent 上多跑一截。
	timeout, err := parseCountArg(args, "--timeout", 300, 1, 590)
	if err != nil {
		return err
	}
	filter, err := compileLineFilter(extractArg(args, "--filter"))
	if err != nil {
		return err
	}

	banner := fmt.Sprintf("📡 实时 tail: %s (agent=%s, lines=%d, 最长 %ds", filePath, agentID, lines, timeout)
	if filter != nil {
		banner += ", filter=" + filter.String()
	}
	banner += ")\n   Ctrl+C 停止\n"
	_, err = streamTask(cfg, logsTailRequest(agentID, filePath, lines, timeout, isLinuxAgent(cfg, agentID)), streamOptions{
		banner:    banner,
		rawStdout: true,
		lineMatch: filter,
		quiet:     true,
		tailMode:  true,
	})
	return err
}

// logsTailRequest 生成 tail 任务。平台感知选方言(P1-4):Linux 走 script lang=sh 的
// tail -f,Windows 走 powershell 的 Get-Content -Wait——原实现把 PS 与 sh 语法混拼进
// 同一条命令,两个平台都不成立。两边都让「打不开文件」以非零退出结束:
// 管道的退出码取的是 tail 自己的、PowerShell 的找不到路径是非终止错误,不处理的话
// 都会空等到时长上限。
func logsTailRequest(agentID, filePath string, lines, timeout int, linux bool) proto.TaskRequest {
	body := proto.TaskRequest{
		TaskID:  "logs-" + fmt.Sprint(time.Now().UnixNano()),
		AgentID: agentID,
		Timeout: timeout,
	}
	if linux {
		body.Type = proto.TaskScript
		body.Payload, _ = json.Marshal(proto.ScriptTask{Lang: "sh", Content: fmt.Sprintf(
			`[ -e %[1]s ] || { echo "日志文件不存在: %[2]s" >&2; exit 1; }; tail -n %[3]d -f -- %[1]s`,
			shQuote(filePath), filePath, lines)})
	} else {
		body.Type = proto.TaskPowerShell
		body.Payload, _ = json.Marshal(proto.PowerShellTask{Command: fmt.Sprintf(
			`$ErrorActionPreference = 'Stop'; Get-Content -LiteralPath %s -Tail %d -Wait`, psQuote(filePath), lines)})
	}
	return body
}

// parseCountArg 取整数选项;缺省用 def,超出 [min,max] 或不是整数就报错。
func parseCountArg(args []string, name string, def, min, max int) (int, error) {
	s := extractArg(args, name)
	if s == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s 应为 %d ~ %d 的整数,实际 %q", name, min, max, s)
	}
	return n, nil
}

// compileLineFilter 把 --filter 编译成正则(空串 = 不过滤)。
func compileLineFilter(s string) (*regexp.Regexp, error) {
	if s == "" {
		return nil, nil
	}
	re, err := regexp.Compile(s)
	if err != nil {
		return nil, fmt.Errorf("--filter 不是合法的正则: %w", err)
	}
	return re, nil
}

// logsList 列出目录下的日志文件。
func logsList(cfg config, args []string) error {
	agentID := extractArg(args, "-a")
	dir := posArg(args, 1)
	if agentID == "" {
		return fmt.Errorf("用法: reins logs list -a <agent> [dir]")
	}
	if dir == "" {
		dir = "."
	}
	var stdout string
	var err error
	if isLinuxAgent(cfg, agentID) {
		stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("ls -lh %s/*.log 2>/dev/null", dir), 15)
	} else {
		stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("Get-ChildItem '%s' -Filter *.log | Select Name,Length,LastWriteTime | Format-Table -AutoSize | Out-String", dir), 15)
		if err != nil { // 未知平台(查询失败返回 false)回退 sh
			stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("ls -lh %s/*.log 2>/dev/null", dir), 15)
		}
	}
	if err != nil {
		return err
	}
	fmt.Println(stdout)
	return nil
}

// logsSearch 在日志文件中搜索模式。
func logsSearch(cfg config, args []string) error {
	agentID := extractArg(args, "-a")
	filePath := posArg(args, 1)
	pattern := posArg(args, 2)
	if agentID == "" || filePath == "" || pattern == "" {
		return fmt.Errorf("用法: reins logs search -a <agent> <file> <pattern> [--max 50]")
	}
	max := 50
	if m := extractArg(args, "--max"); m != "" {
		fmt.Sscanf(m, "%d", &max)
	}
	var stdout string
	var err error
	if isLinuxAgent(cfg, agentID) {
		stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("grep -m %d '%s' '%s' 2>/dev/null", max, pattern, filePath), 30)
	} else {
		stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("Select-String -Path '%s' -Pattern '%s' | Select -First %d | ForEach-Object { $_.Line }", filePath, pattern, max), 30)
		if err != nil { // 未知平台回退
			stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("grep -m %d '%s' '%s' 2>/dev/null", max, pattern, filePath), 30)
		}
	}
	if err != nil {
		return err
	}
	fmt.Println(stdout)
	return nil
}

// sleepDuration 辅助。
func sleepDuration(secs int) { time.Sleep(time.Duration(secs) * time.Second) }
