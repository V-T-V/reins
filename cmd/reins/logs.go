// CLI logs 命令 — 远端日志查看。四个子命令都按目标 Agent 的平台选方言(P1-4):
// Windows 走 PowerShell,Linux 走 POSIX shell;平台查不到时两种都试。
package main

import (
	"encoding/json"
	"fmt"
	"regexp"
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

// firstPos 第一个位置参数(没有就是空串)。
func firstPos(a cmdArgs) string {
	if len(a.pos) == 0 {
		return ""
	}
	return a.pos[0]
}

// validLogPath 日志路径以单引号字面量拼进远端命令:只拦控制字符(换行会破坏命令结构)。
func validLogPath(p string) error {
	for _, c := range p {
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("路径里有控制字符: %q", p)
		}
	}
	return nil
}

// logsRead 读取日志文件(一次性)。
//
// 修前:Linux Agent 上发的是 powershell 任务(从没工作过);路径直接拼进单引号里;
// `-ErrorAction SilentlyContinue` / `2>/dev/null` 把「文件不存在」吞成一段空输出、退出码 0。
func logsRead(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--limit")
	if err != nil {
		return err
	}
	agentID, filePath := a.Get("-a"), firstPos(a)
	if agentID == "" || filePath == "" {
		return fmt.Errorf("用法: reins logs read -a <agent> <file> [--limit 1000]")
	}
	limit, err := a.posCount("--limit", 1000, 1, 5_000_000)
	if err != nil {
		return err
	}
	if err := validLogPath(filePath); err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, logsReadPS(filePath, limit), logsReadSh(filePath, limit), 15)
	if err != nil {
		return fmt.Errorf("读取日志 %s 失败: %w", filePath, err)
	}
	if jsonMode {
		outputOpsJSON(res) // 日志内容在 stdout 字段里
		return nil
	}
	textln(res.Stdout)
	return nil
}

// logsReadPS 读文件末尾 limit 行。$ErrorActionPreference = 'Stop':文件不存在时任务失败;
// -LiteralPath:路径里的方括号不当通配符。
func logsReadPS(path string, limit int) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Get-Content -LiteralPath %s -Tail %d`, psQuote(path), limit)
}

// logsReadSh 与 logsReadPS 同语义。
func logsReadSh(path string, limit int) string {
	return fmt.Sprintf(`f=%s; [ -f "$f" ] || { echo "log file not found: $f" >&2; exit 1; }; tail -n %d -- "$f"`, shQuote(path), limit)
}

// logsTail 实时 tail 日志:流式任务 + stdout 原样打印(行一到就出)。
//
// 此前是「POST /api/tasks 再每秒轮询,结果出来才整段打印」——名为实时,从没实时过;
// 跟到时长上限被 Agent 结束时还按失败静默(退出码 0、什么都不打)。--filter 在本地按行
// 过滤(两个平台同一个正则方言,过滤串不进远端命令)。
func logsTail(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--lines", "--filter", "--timeout")
	if err != nil {
		return err
	}
	agentID, filePath := a.Get("-a"), firstPos(a)
	if agentID == "" || filePath == "" {
		return fmt.Errorf("用法: reins logs tail -a <agent> <file> [--lines 50] [--filter ERROR] [--timeout 300]")
	}
	if err := validLogPath(filePath); err != nil {
		return err
	}
	lines, err := a.posCount("--lines", 50, 0, 1_000_000)
	if err != nil {
		return err
	}
	// Relay 的流式端点单条流最长 600 秒(任务超时 + 10);上限压在 590 以内,
	// 否则流先关、任务还在 Agent 上多跑一截。
	timeout, err := a.posCount("--timeout", 300, 1, 590)
	if err != nil {
		return err
	}
	filter, err := compileLineFilter(a.Get("--filter"))
	if err != nil {
		return err
	}

	banner := fmt.Sprintf("📡 实时 tail: %s (agent=%s, lines=%d, 最长 %ds", filePath, agentID, lines, timeout)
	if filter != nil {
		banner += ", filter=" + filter.String()
	}
	banner += ")\n   Ctrl+C 停止\n"
	_, err = streamTask(cfg, logsTailRequest(agentID, filePath, lines, timeout, usesShDialect(cfg, agentID)), streamOptions{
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
		TaskID:  "logs-" + fmt.Sprint(uniqueNano()),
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

// logsList 列出目录下的 *.log 文件。目录不存在时任务失败(此前 PowerShell 的非终止错误
// 被忽略、sh 的 stderr 被丢弃,都是打出一段空);没有日志文件时明说。
func logsList(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID, dir := a.Get("-a"), firstPos(a)
	if agentID == "" {
		return fmt.Errorf("用法: reins logs list -a <agent> [dir]")
	}
	if dir == "" {
		dir = "."
	}
	if err := validLogPath(dir); err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, logsListPS(dir), logsListSh(dir), 15)
	if err != nil {
		return fmt.Errorf("列出 %s 下的日志文件失败: %w", dir, err)
	}
	if jsonMode {
		outputOpsJSON(res) // 目录下没有 *.log 时是 {"stdout": "", …}
		return nil
	}
	if strings.TrimSpace(res.Stdout) == "" {
		textf("(目录 %s 下没有 *.log 文件)\n", dir)
		return nil
	}
	textln(res.Stdout)
	return nil
}

func logsListPS(dir string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Get-ChildItem -LiteralPath %s -Filter *.log | Select-Object Name,Length,LastWriteTime | Format-Table -AutoSize | Out-String`, psQuote(dir))
}

// logsListSh 目录不存在时说明并以非零退出;没有 *.log 时输出空。
func logsListSh(dir string) string {
	return fmt.Sprintf(`d=%s; [ -d "$d" ] || { echo "log directory not found: $d" >&2; exit 1; }
set -- "$d"/*.log; [ -e "$1" ] || exit 0
ls -lh -- "$@"`, shQuote(dir))
}

// logsSearch 在日志文件里搜索(Windows 是 .NET 正则,Linux 是 grep 的基本正则)。
// 文件不存在时任务失败;没有匹配的行时明说。
func logsSearch(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--max")
	if err != nil {
		return err
	}
	agentID, filePath, pattern := a.Get("-a"), firstPos(a), secondPos(a)
	if agentID == "" || filePath == "" || pattern == "" {
		return fmt.Errorf("用法: reins logs search -a <agent> <file> <pattern> [--max 50]")
	}
	max, err := a.posCount("--max", 50, 1, 1_000_000)
	if err != nil {
		return err
	}
	if err := validLogPath(filePath); err != nil {
		return err
	}
	if strings.ContainsAny(pattern, "\r\n\x00") {
		return fmt.Errorf("搜索模式里不能有换行: %q", pattern)
	}
	res, err := runOpsDialectFull(cfg, agentID, logsSearchPS(filePath, pattern, max), logsSearchSh(filePath, pattern, max), 30)
	if err != nil {
		return fmt.Errorf("搜索 %s 失败: %w", filePath, err)
	}
	if jsonMode {
		outputOpsJSON(res) // 没有匹配的行时是 {"stdout": "", …}
		return nil
	}
	if strings.TrimSpace(res.Stdout) == "" {
		textf("(%s 里没有匹配 %q 的行)\n", filePath, pattern)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// secondPos 第二个位置参数(没有就是空串)。
func secondPos(a cmdArgs) string {
	if len(a.pos) < 2 {
		return ""
	}
	return a.pos[1]
}

func logsSearchPS(path, pattern string, max int) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Select-String -LiteralPath %s -Pattern %s | Select-Object -First %d | ForEach-Object { $_.Line }`,
		psQuote(path), psQuote(pattern), max)
}

// logsSearchSh 与 logsSearchPS 同语义。grep 退出码 1 是「没有匹配」不是错误,只有 ≥ 2 才算失败。
func logsSearchSh(path, pattern string, max int) string {
	return fmt.Sprintf(`f=%s; [ -f "$f" ] || { echo "log file not found: $f" >&2; exit 1; }
grep -m %d -e %s -- "$f"; rc=$?; [ "$rc" -le 1 ] || exit "$rc"`, shQuote(path), max, shQuote(pattern))
}

// sleepDuration 辅助。
func sleepDuration(secs int) { time.Sleep(time.Duration(secs) * time.Second) }
