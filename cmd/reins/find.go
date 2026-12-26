// CLI find 命令 — 远端文件查找/搜索(F6 扩展)。
//
// 用途:在远端 Agent 上查找文件、搜索文件内容、检查文件属性。
//
// 用法:
//
//	reins find name -a <agent> <pattern> [--dir C:\] [--max 50]
//	reins find grep -a <agent> <pattern> [--dir C:\logs] [--ext .log]
//	reins find stat -a <agent> <file>              (文件属性)
//	reins find du -a <agent> <dir>                  (目录大小)
//
// 路径 / 模式按字面量交给远端:PowerShell 用 -LiteralPath(修前是 -Path,路径里的方括号被当
// 通配符),单引号写两个;sh 用单引号字面量,文件名型的参数放在 -- 之后。要查的目录 / 文件不存在
// 是错误,不再是空输出;扫描过程中读不了的子目录照旧跳过。
package main

import (
	"fmt"
	"strings"
)

// cmdFind find 子命令入口。
func cmdFind(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins find <name|grep|stat|du> -a <agent> [args]")
	}
	switch args[0] {
	case "name", "search":
		return findName(cfg, args[1:])
	case "grep", "content":
		return findGrep(cfg, args[1:])
	case "stat", "info":
		return findStat(cfg, args[1:])
	case "du", "size":
		return findDu(cfg, args[1:])
	default:
		return fmt.Errorf("未知 find 子命令: %s (可用: name grep stat du)", args[0])
	}
}

// validNoControl 要拼进远端命令的字符串里不能有控制字符(换行会把命令截断成两条,NUL 根本传不过去)。
func validNoControl(kind, s string) error {
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("%s里有控制字符: %q", kind, s)
		}
	}
	return nil
}

// findExtFilter --ext 的值 → 文件过滤:.log 与 log 都成 *.log,* 表示不限;没给时默认 *.log。
func findExtFilter(ext string) string {
	if ext == "" {
		return "*.log"
	}
	if ext == "*" {
		return "*"
	}
	return "*." + strings.TrimPrefix(ext, ".")
}

// findDirs --dir 的值;没给时两种方言各用各的默认根(平台查不到时两份命令都会发出去,
// 所以不能先定一个再给两边用)。
func findDirs(dir string) (psDir, shDir string) {
	if dir == "" {
		return "C:\\", "/"
	}
	return dir, dir
}

// psDirCheck 要扫的目录不存在(或不是目录)就失败。存在与否只能用 Test-Path -LiteralPath 判断:
// Windows PowerShell 5.1 里路径带方括号时,Get-Item / Resolve-Path 对不存在的路径不报错
// (退出码 0、$? 为真),靠它们失败会漏。目录存在之后 Get-Item 是可靠的。
func psDirCheck(dir string) string {
	return fmt.Sprintf(`if (-not (Test-Path -LiteralPath %s)) { Write-Error ('directory not found: ' + %s); exit 1 }
if (-not (Get-Item -LiteralPath %s).PSIsContainer) { Write-Error ('not a directory: ' + %s); exit 1 }`,
		psQuote(dir), psQuote(dir), psQuote(dir), psQuote(dir))
}

// findNamePS / findNameSh 按文件名查找(子串匹配,不分大小写),最多 max 条。
// 每行「大小  修改时间  路径」——修前是 Format-Table,路径超出一行宽度就被截成「…」。
// 结尾的 exit 0:扫描时读不了的子目录会记下错误记录,PowerShell 按最后一条语句的 $? 给退出码,
// 不写的话「找到了但某些子目录没读」会整条任务判失败。
func findNamePS(dir, pattern string, max int) string {
	return fmt.Sprintf(`%s
Get-ChildItem -LiteralPath %s -Recurse -File -Filter %s -ErrorAction SilentlyContinue | Select-Object -First %d | ForEach-Object { '{0,12}  {1:yyyy-MM-dd HH:mm}  {2}' -f $_.Length, $_.LastWriteTime, $_.FullName }
exit 0`, psDirCheck(dir), psQuote(dir), psQuote("*"+pattern+"*"), max)
}

func findNameSh(dir, pattern string, max int) string {
	return fmt.Sprintf(`d=%s
[ -d "$d" ] || { echo "directory not found: $d" >&2; exit 1; }
find "$d" -iname %s -type f 2>/dev/null | head -n %d | while IFS= read -r f; do ls -ldh -- "$f" 2>/dev/null || ls -ld -- "$f"; done
exit 0`, shQuote(dir), shQuote("*"+pattern+"*"), max)
}

// findGrepPS / findGrepSh 在文件内容里搜索(正则),最多 200 行,输出「文件:行号: 内容」。
func findGrepPS(dir, ext, pattern string) string {
	return fmt.Sprintf(`%s
try { $null = New-Object System.Text.RegularExpressions.Regex %s } catch { Write-Error ('invalid search pattern: ' + $_.Exception.Message); exit 1 }
Get-ChildItem -LiteralPath %s -Recurse -File -Filter %s -ErrorAction SilentlyContinue | Select-String -Pattern %s | Select-Object -First 200 | ForEach-Object { '{0}:{1}: {2}' -f $_.Path, $_.LineNumber, $_.Line }
exit 0`, psDirCheck(dir), psQuote(pattern), psQuote(dir), psQuote(ext), psQuote(pattern))
}

// grep 对空输入跑一遍只为验模式:合法的模式什么都不打印,不合法的会把原因打到 stderr
// (GNU grep 退出码 2,busybox 是 1,所以按「有没有报错文字」判断而不是只看退出码)。
func findGrepSh(dir, ext, pattern string) string {
	return fmt.Sprintf(`d=%s
[ -d "$d" ] || { echo "directory not found: $d" >&2; exit 1; }
msg=$(printf '' | grep -e %s 2>&1 >/dev/null); rc=$?
if [ -n "$msg" ] || [ "$rc" -ge 2 ]; then echo "invalid search pattern: $msg" >&2; exit 1; fi
grep -rnI --include=%s -e %s -- "$d" 2>/dev/null | head -n 200
exit 0`, shQuote(dir), shQuote(pattern), shQuote(ext), shQuote(pattern))
}

// findStatPS / findStatSh 文件属性;文件不存在就失败。
// PowerShell 侧先 Test-Path:带方括号的路径下 Get-Item 对不存在的文件不报错(见 psDirCheck)。
func findStatPS(path string) string {
	return fmt.Sprintf(`if (-not (Test-Path -LiteralPath %s)) { Write-Error ('file not found: ' + %s); exit 1 }
Get-Item -LiteralPath %s | Select-Object Name,FullName,Length,CreationTime,LastWriteTime,Attributes | Format-List | Out-String`,
		psQuote(path), psQuote(path), psQuote(path))
}

func findStatSh(path string) string {
	return fmt.Sprintf(`if command -v stat >/dev/null 2>&1; then stat -- %s; else ls -ld -- %s; fi`, shQuote(path), shQuote(path))
}

// findDuPS / findDuSh 目录大小;目录不存在就失败。
func findDuPS(dir string) string {
	return fmt.Sprintf(`%s
$sum = (Get-ChildItem -LiteralPath %s -Recurse -File -ErrorAction SilentlyContinue | Measure-Object Length -Sum).Sum
if (-not $sum) { $sum = 0 }
'{0}  {1:N1} MB' -f %s, ($sum / 1MB)
exit 0`, psDirCheck(dir), psQuote(dir), psQuote(dir))
}

func findDuSh(dir string) string {
	return fmt.Sprintf(`d=%s
[ -d "$d" ] || { echo "directory not found: $d" >&2; exit 1; }
du -sh -- "$d"`, shQuote(dir))
}

// findName 按文件名查找。
func findName(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--dir", "--max")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	pattern := firstPos(a)
	if agentID == "" || pattern == "" {
		return fmt.Errorf("用法: reins find name -a <agent> <pattern> [--dir C:\\] [--max 50]")
	}
	dir := a.Get("--dir")
	max, err := a.posCount("--max", 50, 1, 10000)
	if err != nil {
		return err
	}
	if err := validNoControl("文件名模式", pattern); err != nil {
		return err
	}
	if dir != "" {
		if err := validNoControl("目录", dir); err != nil {
			return err
		}
	}
	psDir, shDir := findDirs(dir)
	res, err := runOpsDialectFull(cfg, agentID, findNamePS(psDir, pattern, max), findNameSh(shDir, pattern, max), 30)
	if err != nil {
		return fmt.Errorf("查找失败: %w", err)
	}
	if jsonMode {
		outputOpsJSON(res) // 没找到时是 {"stdout": "", …}
		return nil
	}
	if strings.TrimSpace(res.Stdout) == "" {
		shown := dir
		if shown == "" {
			shown = "默认根目录"
		}
		textf("（%s 下没有文件名含 %q 的文件）\n", shown, pattern)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// findGrep 在文件内容中搜索。
func findGrep(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--dir", "--ext")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	pattern := firstPos(a)
	if agentID == "" || pattern == "" {
		return fmt.Errorf("用法: reins find grep -a <agent> <pattern> [--dir C:\\logs] [--ext .log]")
	}
	dir := a.Get("--dir")
	if dir == "" {
		dir = "."
	}
	if err := validNoControl("搜索模式", pattern); err != nil {
		return err
	}
	if err := validNoControl("目录", dir); err != nil {
		return err
	}
	filter := findExtFilter(a.Get("--ext"))
	res, err := runOpsDialectFull(cfg, agentID, findGrepPS(dir, filter, pattern), findGrepSh(dir, filter, pattern), 60)
	if err != nil {
		return fmt.Errorf("搜索失败: %w", err)
	}
	if jsonMode {
		outputOpsJSON(res) // 没有匹配的行时是 {"stdout": "", …}
		return nil
	}
	if strings.TrimSpace(res.Stdout) == "" {
		textf("（%s 下的 %s 文件里没有匹配 %q 的行）\n", dir, filter, pattern)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// findStat 文件属性。
func findStat(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	filePath := firstPos(a)
	if agentID == "" || filePath == "" {
		return fmt.Errorf("用法: reins find stat -a <agent> <file>")
	}
	if err := validNoControl("路径", filePath); err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, findStatPS(filePath), findStatSh(filePath), 10)
	if err != nil {
		return fmt.Errorf("读取 %s 的属性失败: %w", filePath, err)
	}
	if jsonMode {
		outputOpsJSON(res)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// findDu 目录大小。
func findDu(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	dir := firstPos(a)
	if agentID == "" || dir == "" {
		return fmt.Errorf("用法: reins find du -a <agent> <dir>")
	}
	if err := validNoControl("目录", dir); err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, findDuPS(dir), findDuSh(dir), 30)
	if err != nil {
		return fmt.Errorf("统计 %s 的大小失败: %w", dir, err)
	}
	if jsonMode {
		outputOpsJSON(res)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// containsStr 辅助:检查字符串是否在切片中。
func containsStr(slice []string, s string) bool {
	for _, x := range slice {
		if x == s {
			return true
		}
	}
	return false
}
