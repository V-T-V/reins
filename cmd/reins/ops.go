// CLI 运维命令:sysinfo / service / proc / power / monitor。
//
// 即时查询类(sysinfo/service/proc)复用 powershell task 的语义化包装。
// 电源(power)走独立 /api/power 端点(标签白名单)。
// 监测(monitor)走独立 monitor task + SSE 流式。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/V-T-V/reins/proto"
)

// === sysinfo 一次性系统体检 ===

func cmdSysinfo(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	if agentID == "" || len(a.pos) > 0 {
		return fmt.Errorf("用法: reins sysinfo -a <agent>")
	}
	// 平台分派:Linux 走 sh(/proc+df 手拼同构 JSON),其余走 PowerShell(P1-4)。sh 版依赖 /proc,只认 Linux——
	// macOS 的 Agent 没有 /proc,维持原行为(未验证)。
	var res opsResult
	if isLinuxAgent(cfg, agentID) {
		res, err = runOpsScriptFull(cfg, agentID, buildSysinfoScript(true), 15)
	} else {
		res, err = runOpsTaskFull(cfg, agentID, buildSysinfoScript(false), 15)
	}
	if err != nil {
		return err
	}
	stdout := res.Stdout
	// JSON 输出模式:脚本输出本身就是 JSON,原样给出;万一不是(老 Agent / 被截断)就包成任务结果
	if jsonMode {
		outputOpsJSON(res)
		return nil
	}
	// 解析格式化
	var info map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &info); err != nil {
		textln(stdout) // 解析失败直接输出原文
		return nil
	}
	textln("=== 系统体检 ===")
	textf("主机名:    %v\n", info["hostname"])
	textf("操作系统:  %v\n", info["os"])
	textf("CPU 使用率: %.1f%%\n", getFloat(info, "cpu_pct"))
	textf("内存:      %.1f / %.1f GB (%.1f%%)\n",
		getFloat(info, "mem_total_gb")-getFloat(info, "mem_free_gb"),
		getFloat(info, "mem_total_gb"), getFloat(info, "mem_used_pct"))
	textf("运行时长:  %.1f 天\n", getFloat(info, "uptime_days"))
	if disks, ok := info["disks"].([]interface{}); ok {
		textln("\n磁盘:")
		for _, d := range disks {
			if dm, ok := d.(map[string]interface{}); ok {
				textf("  %s  %.1f GB (可用 %.1f GB, 已用 %.1f%%)\n",
					dm["dev"], getFloat(dm, "total_gb"), getFloat(dm, "free_gb"), getFloat(dm, "used_pct"))
			}
		}
	}
	return nil
}

// buildSysinfoScript 构造系统体检脚本(双方言,输出同构 JSON 供统一解析)。
// linux=true: /proc + df 手拼 JSON(无 jq 依赖);false: PowerShell CIM 采集。
func buildSysinfoScript(linux bool) string {
	if linux {
		return `HOST=$(hostname)
OS="$(uname -s) $(uname -r)"
CPU=$(top -bn1 | awk '/^%?Cpu\(s\)/{printf "%.1f", 100-$8; exit}')
MEM_T=$(awk '/^MemTotal/{printf "%.1f", $2/1048576}' /proc/meminfo)
MEM_F=$(awk '/^MemAvailable/{printf "%.1f", $2/1048576}' /proc/meminfo)
MEM_P=$(awk '/^MemTotal/{t=$2}/^MemAvailable/{f=$2}END{if(t>0)printf "%.1f",(t-f)/t*100}' /proc/meminfo)
UP=$(awk '{printf "%.1f", $1/86400}' /proc/uptime)
DISKS=$(df -B1G -x tmpfs -x devtmpfs -x overlay 2>/dev/null | tail -n +2 | awk '{pct=substr($5,1,length($5)-1); printf "{\"dev\":\"%s\",\"total_gb\":%s,\"free_gb\":%s,\"used_pct\":%s},", $1, $2, $4, pct}' | sed 's/,$//')
printf '{"hostname":"%s","os":"%s","cpu_pct":%s,"mem_total_gb":%s,"mem_free_gb":%s,"mem_used_pct":%s,"uptime_days":%s,"disks":[%s]}' \
  "$HOST" "$OS" "${CPU:-0}" "$MEM_T" "$MEM_F" "$MEM_P" "$UP" "$DISKS"`
	}
	return `$ErrorActionPreference='SilentlyContinue';
$cpu=(Get-Counter '\Processor(_Total)\% Processor Time').CounterSamples.CookedValue;
$os=Get-CimInstance Win32_OperatingSystem;
$disks=Get-CimInstance Win32_LogicalDisk -Filter 'DriveType=3';
$ub=(Get-Date)-$os.LastBootUpTime;
$r=@{
  hostname=$env:COMPUTERNAME;
  os=$os.Caption+' '+$os.Version;
  cpu_pct=[math]::Round($cpu,1);
  mem_total_gb=[math]::Round($os.TotalVisibleMemorySize/1MB,1);
  mem_free_gb=[math]::Round($os.FreePhysicalMemory/1MB,1);
  mem_used_pct=[math]::Round(($os.TotalVisibleMemorySize-$os.FreePhysicalMemory)/$os.TotalVisibleMemorySize*100,1);
  uptime_days=[math]::Round($ub.TotalDays,1);
  disks=@($disks|ForEach-Object{@{dev=$_.DeviceID;total_gb=[math]::Round($_.Size/1GB,1);free_gb=[math]::Round($_.FreeSpace/1GB,1);used_pct=[math]::Round(($_.Size-$_.FreeSpace)/$_.Size*100,1)}});
};
$r|ConvertTo-Json -Compress`
}

func getFloat(m map[string]interface{}, k string) float64 {
	if v, ok := m[k].(float64); ok {
		return v
	}
	return 0
}

/// === service 服务管理 ===

func cmdService(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--status")
	if err != nil {
		return err
	}
	if len(a.pos) == 0 {
		return fmt.Errorf("用法: reins service <list|start|stop|restart> -a <agent> [name]")
	}
	agentID := a.Get("-a")
	if agentID == "" {
		return fmt.Errorf("-a <agent_id> 必填")
	}
	switch a.pos[0] {
	case "list", "ls":
		status := a.Get("--status")
		if status != "" && !isServiceStatus(status) {
			return fmt.Errorf("--status 应是 Running / Stopped 这样的状态名,实际 %q", status)
		}
		res, err := runOpsDialectFull(cfg, agentID, serviceListPS(status), serviceListSh(status), 30)
		if err != nil {
			return err
		}
		if jsonMode {
			outputOpsJSON(res)
			return nil
		}
		textln(res.Stdout)
		return nil
	case "start", "stop", "restart":
		if len(a.pos) < 2 {
			return fmt.Errorf("用法: reins service %s -a <agent> <name>", a.pos[0])
		}
		if err := validServiceName(a.pos[1]); err != nil {
			return err
		}
		return runSvcAction(cfg, agentID, a.pos[0], a.pos[1])
	default:
		return fmt.Errorf("未知 service 子命令: %s", a.pos[0])
	}
}

// 服务操作在三处各自的写法:Windows 的 cmdlet、systemctl 的子命令、中文动词。
var serviceCmdlet = map[string]string{"start": "Start-Service", "stop": "Stop-Service", "restart": "Restart-Service"}

var serviceVerb = map[string]string{"start": "启动", "stop": "停止", "restart": "重启"}

// serviceListPS / serviceListSh 列出服务(可按状态过滤;status 已校验只含字母)。
func serviceListPS(status string) string {
	if status == "" {
		return "Get-Service | Select Name,DisplayName,Status,StartType | ConvertTo-Csv -NoTypeInformation"
	}
	return fmt.Sprintf("Get-Service | Where Status -eq '%s' | Select Name,DisplayName,Status,StartType | ConvertTo-Csv -NoTypeInformation", status)
}

func serviceListSh(status string) string {
	if status == "" {
		return "systemctl list-units --type=service --all --no-pager --no-legend | awk '{print $1, $3, $4, $5}'"
	}
	return fmt.Sprintf("systemctl list-units --type=service --state=%s --no-pager --no-legend | awk '{print $1, $3, $4, $5}'", systemctlState(status))
}

// systemctlState 把状态名换成 systemctl 的写法:它只认小写的 active / inactive / failed …,
// `--status Running`(Windows 的状态名)原样传过去是「--state=Running」,一个单元都列不出来。
func systemctlState(status string) string {
	switch strings.ToLower(status) {
	case "running":
		return "active"
	case "stopped":
		return "inactive"
	}
	return strings.ToLower(status)
}

// isASCIILetter c 是否 ASCII 字母。
func isASCIILetter(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// isServiceStatus 状态名只允许字母(Running / stopped / failed …)——它要拼进远端命令。
func isServiceStatus(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !isASCIILetter(c) {
			return false
		}
	}
	return true
}

// validServiceName 服务名以单引号字面量拼进远端命令:不许有控制字符,不许以 - 开头
// (systemctl / PowerShell 会当成选项)。
func validServiceName(name string) error {
	if name == "" {
		return fmt.Errorf("服务名不能为空")
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("服务名不能以 - 开头: %q", name)
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("服务名里有控制字符: %q", name)
		}
	}
	return nil
}

// validServiceNameFor 按目标平台的规则校验服务名。systemctl 把 * ? [ 当模式:`service stop
// -a <agent> '*'` 会停掉所有在运行的单元,所以 Linux 上带这些字符的名字直接拒(单元名里
// 这些字符本来要写成 \x2a 这样的转义形式)。Windows 侧不需要拒:cmdlet 的名字按字面量转义
// (见 psLiteralName)。
func validServiceNameFor(name string, linux bool) error {
	if err := validServiceName(name); err != nil {
		return err
	}
	if linux && strings.ContainsAny(name, "*?[") {
		return fmt.Errorf("服务名 %q 里有通配符字符:systemctl 会把它们当模式,一次操作所有匹配的单元——请写确切的服务名", name)
	}
	return nil
}

// psLiteralName 把服务名 / 进程名按字面量交给 -Name。Get-Service / Start-Service / Stop-Service /
// Restart-Service / Get-Process / Stop-Process 的 -Name 都认通配符:本机实测
// `Get-Service -Name '*'` 匹配 338 个服务、`Get-Process -Name '*'` 匹配 544 个进程,
// `service stop -a <agent> '*'` 会停掉整台机器的服务。
func psLiteralName(name string) string {
	return "([WildcardPattern]::Escape(" + psQuote(name) + "))"
}

// serviceStatusPS 查服务状态。$ErrorActionPreference = 'Stop':服务不存在时任务失败,
// 不再静默返回空。
func serviceStatusPS(name string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; (Get-Service -Name %s).Status.ToString()`, psLiteralName(name))
}

// serviceStatusSh 输出 active / inactive / failed …。单元不存在时说明并 以非零退出。
// is-active 对「没在运行」也返回非零,那是正常答案,所以最后一句不传播退出码。
func serviceStatusSh(name string) string {
	return fmt.Sprintf(`u=%s
if ! command -v systemctl >/dev/null 2>&1; then echo "systemctl not available" >&2; exit 1; fi
load=$(systemctl show -p LoadState --value -- "$u" 2>/dev/null)
if [ "$load" = "not-found" ] || [ -z "$load" ]; then echo "service not found: $u" >&2; exit 1; fi
systemctl is-active -- "$u" || true`, shQuote(name))
}

// serviceActionPS 执行操作。此前没有 $ErrorActionPreference = 'Stop':Start-Service 的
// 非终止错误不改变退出码,后面还跟了一句 Write-Output 'done'——服务不存在也「成功」。
func serviceActionPS(psAction, name string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; %s -Name %s`, psAction, psLiteralName(name))
}

// serviceActionSh 执行操作。此前命令后面跟了 `2>&1; true`——输出被丢掉、退出码被改成 0。
func serviceActionSh(linuxAction, name string) string {
	return fmt.Sprintf(`systemctl %s -- %s`, linuxAction, shQuote(name))
}

// runSvcAction 服务操作:查状态 → 操作 → 再查状态;状态没变成预期就按失败报。
// 此前无论成败都打「✅ 操作完成」。
func runSvcAction(cfg config, agentID, action, svcName string) error {
	linux := isLinuxAgent(cfg, agentID)
	if err := validServiceNameFor(svcName, linux); err != nil {
		return err
	}
	status := func() (string, error) {
		if linux {
			return runOpsScript(cfg, agentID, serviceStatusSh(svcName), 10)
		}
		return runOpsTask(cfg, agentID, serviceStatusPS(svcName), 10)
	}
	before, err := status()
	if err != nil {
		return fmt.Errorf("查询服务 %s 的状态失败: %w", svcName, err)
	}
	textf("服务 %s 当前状态: %s\n", svcName, strings.TrimSpace(before))

	if linux {
		_, err = runOpsScript(cfg, agentID, serviceActionSh(action, svcName), 30)
	} else {
		_, err = runOpsTask(cfg, agentID, serviceActionPS(serviceCmdlet[action], svcName), 30)
	}
	if err != nil {
		return fmt.Errorf("%s服务 %s 失败: %w", serviceVerb[action], svcName, err)
	}
	after, err := status()
	if err != nil {
		return fmt.Errorf("操作已执行,但查询服务 %s 的新状态失败: %w", svcName, err)
	}
	after = strings.TrimSpace(after)
	if !serviceReached(action, after, linux) {
		return errTaskFailed(fmt.Sprintf("%s服务 %s 已执行,但状态是 %s(预期 %s)", serviceVerb[action], svcName, after, serviceExpect(action, linux)))
	}
	if jsonMode {
		outputJSON(map[string]string{"agent_id": agentID, "service": svcName, "action": action, "status": after})
		return nil
	}
	textf("✅ 已%s服务 %s,当前状态: %s\n", serviceVerb[action], svcName, after)
	return nil
}

// serviceExpect 操作之后服务应处的状态(Windows 是 Get-Service 的状态名,Linux 是 is-active 的输出)。
func serviceExpect(action string, linux bool) string {
	if action == "stop" {
		if linux {
			return "inactive"
		}
		return "Stopped"
	}
	if linux {
		return "active"
	}
	return "Running"
}

// serviceReached 报告操作之后的状态是否达到预期。stop 之后 Linux 上停在 failed 也算停下了
// (之前崩溃过的单元停止后可能仍是 failed)。
func serviceReached(action, after string, linux bool) bool {
	if after == serviceExpect(action, linux) {
		return true
	}
	return action == "stop" && linux && after == "failed"
}

// === proc 进程管理 ===

func cmdProc(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--sort", "-n")
	if err != nil {
		return err
	}
	if len(a.pos) == 0 {
		return fmt.Errorf("用法: reins proc <list|kill> -a <agent>")
	}
	agentID := a.Get("-a")
	if agentID == "" {
		return fmt.Errorf("-a <agent_id> 必填")
	}
	switch a.pos[0] {
	case "list", "ls":
		sortBy := a.Get("--sort")
		if sortBy == "" {
			sortBy = "cpu"
		}
		if sortBy != "cpu" && sortBy != "mem" {
			return fmt.Errorf("--sort 应是 cpu 或 mem,实际 %q", sortBy)
		}
		n, err := a.posCount("-n", 20, 1, 1000)
		if err != nil {
			return err
		}
		res, err := runOpsDialectFull(cfg, agentID, procListPS(sortBy, n), procListSh(sortBy, n), 15)
		if err != nil {
			return err
		}
		if jsonMode {
			outputOpsJSON(res)
			return nil
		}
		textln(res.Stdout)
		return nil
	case "kill":
		if len(a.pos) < 2 {
			return fmt.Errorf("用法: reins proc kill -a <agent> <pid|name>")
		}
		target := a.pos[1]
		if err := validProcTarget(target); err != nil {
			return err
		}
		if usesShDialect(cfg, agentID) {
			_, err = runOpsScript(cfg, agentID, procKillSh(target), 10)
		} else {
			_, err = runOpsTask(cfg, agentID, procKillPS(target), 10)
		}
		if err != nil {
			return fmt.Errorf("结束进程 %s 失败: %w", target, err)
		}
		if jsonMode {
			outputJSON(map[string]string{"agent_id": agentID, "target": target, "status": "killed"})
			return nil
		}
		textf("✅ 已结束进程 %s\n", target)
		return nil
	default:
		return fmt.Errorf("未知 proc 子命令: %s", a.pos[0])
	}
}

// validProcTarget 目标是 PID(全数字)或进程名(不含控制字符、不以 - 开头)。
func validProcTarget(target string) error {
	if target == "" {
		return fmt.Errorf("进程 PID 或名字不能为空")
	}
	if isAllDigit(target) {
		return nil
	}
	if strings.HasPrefix(target, "-") {
		return fmt.Errorf("进程名不能以 - 开头: %q", target)
	}
	for _, c := range target {
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("进程名里有控制字符: %q", target)
		}
	}
	return nil
}

// procListPS / procListSh 列出占 CPU 或内存最多的 n 个进程。
func procListPS(sortBy string, n int) string {
	sortField := "CPU"
	if sortBy == "mem" {
		sortField = "WS"
	}
	return fmt.Sprintf("Get-Process | Sort-Object %s -Descending | Select-Object -First %d Name,Id,CPU,@{n='Mem(MB)';e={[int]($_.WS/1MB)}} | Format-Table -AutoSize | Out-String", sortField, n)
}

func procListSh(sortBy string, n int) string {
	sortKey := "-pcpu"
	if sortBy == "mem" {
		sortKey = "-rss"
	}
	return fmt.Sprintf("ps -eo pid,comm,pcpu,pmem,rss --sort=%s | head -n %d", sortKey, n+1)
}

// procKillPS / procKillSh 结束进程。出错即非零退出——此前命令后面自己 echo 了一句
// 「killed …」,进程不存在时也照打。
func procKillPS(target string) string {
	if isAllDigit(target) {
		return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Stop-Process -Id %s -Force`, target)
	}
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Stop-Process -Name %s -Force`, psLiteralName(target))
}

func procKillSh(target string) string {
	if isAllDigit(target) {
		return fmt.Sprintf(`kill -9 %s`, target)
	}
	// pkill -x 按正则匹配:'a.b' 不转义会连 axb 一起结束。名字放进单引号字面量交给 echo
	// (放双引号里的话,$ 与反引号会被 shell 展开)。pkill 没匹配到进程时退出码 1 且什么也不说:补一句说明
	return fmt.Sprintf(`pkill -9 -x -- %s || { echo "no process named:" %s >&2; exit 1; }`, shQuote(regexp.QuoteMeta(target)), shQuote(target))
}

// === power 电源操作 ===

// cmdPower 电源操作。--delay 修前只认 --delay=N 一种写法:`--delay 60` 被整个忽略——本机实测请求体里
// delay=0,「延迟 60 秒关机」成了立刻关机;写错的值(--delay abc / -5)也照样下发。
func cmdPower(cfg config, args []string) error {
	a, err := parseArgsSpec(&cfg, args, argSpec{value: []string{"-a", "--delay"}, bool: []string{"--force", "--yes", "-y"}})
	if err != nil {
		return err
	}
	if len(a.pos) == 0 {
		return fmt.Errorf("用法: reins power <shutdown|restart|sleep|lock> -a <agent> [--delay 秒] [--force] [--yes]")
	}
	if len(a.pos) > 1 {
		return fmt.Errorf("power 只接一个位置参数(操作),多余的是: %s", strings.Join(a.pos[1:], " "))
	}
	agentID := a.Get("-a")
	if agentID == "" {
		return fmt.Errorf("-a <agent_id> 必填")
	}
	force := a.Has("--force")
	yes := a.Has("--yes") || a.Has("-y")
	delay, err := a.posCount("--delay", 0, 0, 86400)
	if err != nil {
		return err
	}
	op := a.pos[0]
	switch op {
	case "shutdown", "restart", "sleep", "lock":
	default:
		return fmt.Errorf("未知 power 操作: %s (可用: shutdown restart sleep lock)", op)
	}

	// 二次确认(--yes 跳过)
	if !yes {
		textf("⚠️  即将对 Agent %s 执行 [%s] 操作", agentID, op)
		if delay > 0 {
			textf("(延迟 %ds)", delay)
		}
		textln()
		textp("确认? 输入 yes 继续: ")
		var input string
		fmt.Scanln(&input)
		if input != "yes" {
			if jsonMode {
				outputJSON(map[string]any{"agent_id": agentID, "op": op, "cancelled": true})
				return nil
			}
			textln("已取消")
			return nil
		}
	}

	// 调 /api/power(标签校验)
	q := url.Values{}
	body := map[string]any{
		"agent_id": agentID,
		"op":       op,
		"force":    force,
		"delay":    delay,
	}
	var resp struct {
		AgentID string `json:"agent_id"`
		TaskID  string `json:"task_id"`
		Op      string `json:"op"`
		Message string `json:"message"`
	}
	if err := apiPost(cfg, "/api/power?"+q.Encode(), body, &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp)
		return nil
	}
	textf("✅ %s (agent=%s, task=%s)\n", resp.Message, resp.AgentID, resp.TaskID)
	return nil
}

// === monitor 流式监测 ===

// cmdMonitor 流式监测。--interval / --duration 修前是 fmt.Sscanf:写错了(--interval abc)悄悄用默认值,
// 0 和负数原样交给 Agent。
func cmdMonitor(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--interval", "--duration")
	if err != nil {
		return err
	}
	if len(a.pos) == 0 {
		return fmt.Errorf("用法: reins monitor <top|cpu|mem|disk|net|gpu|svc> -a <agent> [--interval 3] [--duration 60]")
	}
	if len(a.pos) > 1 {
		return fmt.Errorf("monitor 只接一个位置参数(子命令),多余的是: %s", strings.Join(a.pos[1:], " "))
	}
	subCmd := a.pos[0]
	agentID := a.Get("-a")
	if agentID == "" {
		return fmt.Errorf("-a <agent_id> 必填")
	}
	interval, err := a.posCount("--interval", 3, 1, 3600)
	if err != nil {
		return err
	}
	duration, err := a.posCount("--duration", 60, 1, 86400)
	if err != nil {
		return err
	}

	// 子命令映射到采集 metrics
	// 注:单次 PowerShell 脚本输出过长会触发 CLIXML 编码导致解析失败,
	// 因此 top 只采集基础(cpu/mem/disk/proc),扩展指标用 monitor disk/net/gpu 单独查
	var metrics []string
	switch subCmd {
	case "top", "full":
		metrics = []string{"cpu", "mem", "disk", "proc"} // 基础四项(稳定)
	case "cpu":
		metrics = []string{"cpu", "proc"}
	case "mem":
		metrics = []string{"mem"}
	case "disk":
		metrics = []string{"disk", "diskio"}
	case "net":
		metrics = []string{"netio", "net"}
	case "gpu":
		metrics = []string{"gpu"}
	case "svc", "service":
		metrics = []string{"svc"}
	default:
		return fmt.Errorf("未知 monitor 子命令: %s (可用: top cpu mem disk net gpu svc)", subCmd)
	}

	// 下发 monitor 任务(--no-wait,不等终态)
	taskID := "monitor-" + fmt.Sprint(uniqueNano())
	payload, _ := json.Marshal(proto.MonitorTask{
		Interval: interval,
		Duration: duration,
		Metrics:  metrics,
	})
	body := struct {
		TaskID  string          `json:"task_id"`
		Type    string          `json:"type"`
		AgentID string          `json:"agent_id"`
		Payload json.RawMessage `json:"payload"`
		Timeout int             `json:"timeout"`
	}{
		TaskID: taskID, Type: proto.TaskMonitor, AgentID: agentID,
		Payload: payload, Timeout: duration + 10,
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := apiPost(cfg, "/api/tasks", body, &resp); err != nil {
		return err
	}
	textf("🔍 监测中 (agent=%s, mode=%s, interval=%ds, duration=%ds)\n", agentID, subCmd, interval, duration)
	textf("   Ctrl+C 停止\n\n")

	// 订阅 SSE 接收 task_progress
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sseMonitorSubscribe(ctx, cfg, taskID, agentID)
	return nil
}

// sseMonitorSubscribe 订阅 SSE,过滤出 monitor 的 task_progress,实时打印。
func sseMonitorSubscribe(ctx context.Context, cfg config, taskID, agentID string) {
	u := cfg.relay + "/api/events"
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return
	}
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := streamingClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "SSE 连接失败: %v\n", err)
		return
	}
	defer resp.Body.Close()
	scanner := newSSEScanner(resp.Body)
	for {
		ev, err := scanner.Next()
		if err != nil {
			return
		}
		if ctx.Err() != nil {
			return
		}
		if ev.event != "task_progress" {
			continue
		}
		var outer struct {
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(ev.data, &outer) != nil {
			continue
		}
		var prog proto.TaskProgress
		if json.Unmarshal(outer.Data, &prog) != nil {
			continue
		}
		if prog.TaskID != taskID {
			continue
		}
		// prog.Message 格式: "采样 #N | <json sample>"
		idx := strings.Index(prog.Message, "{")
		if idx < 0 {
			continue
		}
		var sample proto.MonitorSample
		if json.Unmarshal([]byte(prog.Message[idx:]), &sample) == nil {
			printMonitorSample(sample)
		}
	}
}

// renderDashboard 渲染多面板 TUI(glances 风格)。
// 用 ANSI 转义实现多行刷新:每次计算行数 → 回首行 → 逐行重绘。
// 首次调用打印面板,后续调用刷新(靠全局 prevDashLines 记录行数)。
var prevDashLines int

func printMonitorSample(s proto.MonitorSample) {
	// JSON 模式直接 dump
	if jsonMode {
		data, _ := json.Marshal(s)
		fmt.Println(string(data))
		return
	}

	// 渲染面板
	lines := renderDashboardLines(s)

	// 回到面板首行(首次 prevDashLines=0 不回退)
	if prevDashLines > 0 {
		textf("\033[%dA", prevDashLines) // 光标上移
	}
	for _, line := range lines {
		textf("\033[2K\r%s\n", line) // 清行 + 打印
	}
	prevDashLines = len(lines)
}

// renderDashboardLines 渲染所有面板行,返回行数组。
func renderDashboardLines(s proto.MonitorSample) []string {
	var lines []string
	w := 40 // 面板宽度

	// 时间戳行
	lines = append(lines, fmt.Sprintf(" reins monitor  %s  up %dd%dh%dm",
		time.Unix(s.Timestamp, 0).Format("15:04:05"),
		s.Uptime/86400, (s.Uptime%86400)/3600, (s.Uptime%3600)/60))
	lines = append(lines, "")

	// CPU 面板
	lines = append(lines, panelHeader("CPU", w))
	lines = append(lines, fmt.Sprintf(" Total %5.1f%% %s", s.CPUUsage, progressBar(s.CPUUsage, 28)))
	// 每核(最多显示 8 核)
	cores := s.CPUPerCore
	if len(cores) > 8 {
		cores = cores[:8]
	}
	if len(cores) > 0 {
		coreLine := " "
		for i, c := range cores {
			coreLine += fmt.Sprintf("C%d:%3.0f%% ", i, c)
		}
		lines = append(lines, coreLine)
	}
	if s.CPUQueueLen > 0 || s.CPUCtxSwitch > 0 {
		lines = append(lines, fmt.Sprintf(" Queue:%.0f  CtxSwitch:%s/s", s.CPUQueueLen, formatInt(s.CPUCtxSwitch)))
	}
	lines = append(lines, panelFooter(w))

	// MEM 面板
	lines = append(lines, panelHeader("MEMORY", w))
	memUsed := float64(s.MemTotalMB-s.MemFreeMB) / 1024
	memTotal := float64(s.MemTotalMB) / 1024
	lines = append(lines, fmt.Sprintf(" %.1f/%.1fGB %5.1f%% %s", memUsed, memTotal, s.MemUsedPct, progressBar(s.MemUsedPct, 24)))
	if s.MemCommittedMB > 0 {
		lines = append(lines, fmt.Sprintf(" Committed: %.1fGB  Cache: %.1fGB", float64(s.MemCommittedMB)/1024, float64(s.MemCacheMB)/1024))
	}
	lines = append(lines, panelFooter(w))

	// 磁盘容量 + IO
	if len(s.Disks) > 0 || len(s.DiskIO) > 0 {
		lines = append(lines, panelHeader("DISK", w))
		for _, d := range s.Disks {
			lines = append(lines, fmt.Sprintf(" %s %5.1f/%5.1fGB %5.1f%% %s", d.Device, d.TotalGB-d.FreeGB, d.TotalGB, d.UsedPct, progressBar(d.UsedPct, 16)))
		}
		for _, d := range s.DiskIO {
			lines = append(lines, fmt.Sprintf(" %s R:%5.1fMB/s W:%5.1fMB/s Q:%.0f", truncate(d.Device, 8), d.ReadMBps, d.WriteMBps, d.QueueLength))
		}
		lines = append(lines, panelFooter(w))
	}

	// 网络
	if len(s.NetIO) > 0 || s.TCPEstablished > 0 {
		lines = append(lines, panelHeader("NETWORK", w))
		for _, n := range s.NetIO {
			lines = append(lines, fmt.Sprintf(" %-16s ↓%5.0fKB/s ↑%5.0fKB/s", truncate(n.Interface, 16), n.RxKBps, n.TxKBps))
		}
		if s.TCPEstablished > 0 || s.TCPListen > 0 {
			lines = append(lines, fmt.Sprintf(" TCP  ESTAB:%d  LISTEN:%d", s.TCPEstablished, s.TCPListen))
		}
		lines = append(lines, panelFooter(w))
	}

	// GPU
	if len(s.GPUs) > 0 {
		lines = append(lines, panelHeader("GPU", w))
		for _, g := range s.GPUs {
			line := fmt.Sprintf(" %s", truncate(g.Name, 28))
			if g.UsagePct > 0 {
				line += fmt.Sprintf(" %4.0f%%", g.UsagePct)
			}
			if g.TempC > 0 {
				line += fmt.Sprintf(" %2.0f°C", g.TempC)
			}
			lines = append(lines, line)
		}
		lines = append(lines, panelFooter(w))
	}

	// Top 进程
	if len(s.TopProcesses) > 0 {
		lines = append(lines, panelHeader("TOP PROCESSES", w))
		n := 5
		if len(s.TopProcesses) < n {
			n = len(s.TopProcesses)
		}
		for i := 0; i < n; i++ {
			p := s.TopProcesses[i]
			lines = append(lines, fmt.Sprintf(" %-16s %6d  %5.1f%%  %4.0fMB", truncate(p.Name, 16), p.PID, p.CPU, p.MemMB))
		}
		lines = append(lines, panelFooter(w))
	}

	// 异常服务
	if len(s.UnhealthyServices) > 0 {
		lines = append(lines, panelHeader("UNHEALTHY SERVICES", w))
		for _, sv := range s.UnhealthyServices {
			lines = append(lines, fmt.Sprintf(" ⚠ %-24s %s", truncate(sv.Name, 24), sv.Status))
		}
		lines = append(lines, panelFooter(w))
	}

	return lines
}

// panelHeader 面板头。
func panelHeader(title string, w int) string {
	return fmt.Sprintf("┌─ %s %s", title, strings.Repeat("─", w-len(title)-4))
}

// panelFooter 面板尾。
func panelFooter(w int) string {
	return "└" + strings.Repeat("─", w-1)
}

// progressBar 文本进度条 [████░░░░]。
func progressBar(pct float64, width int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int(pct / 100 * float64(width))
	bar := strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
	return "[" + bar + "]"
}

// truncate 截断字符串到 maxLen。
func truncate(s string, maxLen int) string {
	// 简单按 rune 截断(中文占 2 宽度,这里简化)
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

// formatInt 格式化大数字(k/M)。
func formatInt(n int64) string {
	if n > 1000000 {
		return fmt.Sprintf("%.1fM", float64(n)/1000000)
	}
	if n > 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

// === 辅助 ===
// (runOpsTask / runOpsScript / runOpsDialect 在 agentplat.go)

// posArg 取位置参数(args[n],跳过 - 开头的)。旧口径:flag 的值也算位置参数——只剩还没迁到
// parseArgs 的命令在用,新代码别用。
func posArg(args []string, n int) string {
	count := 0
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if count == n {
			return a
		}
		count++
	}
	return ""
}

// isAllDigit 判断字符串是否全数字。
func isAllDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
