package client

import (
	"context"
	"encoding/json"
	"strings"
)

// 按 Agent 的平台选方言。Agent 的 os 字段是 runtime.GOOS/runtime.GOARCH(如 windows/amd64、linux/amd64)。
// Windows 与平台未知的(列表查不到、或这个凭据看不了列表)走 powershell——修前的行为,原本能用的调用
// 不因为多出来的这次查询而失败;其余平台走 sh 脚本(Linux / macOS 的 Agent 没有 PowerShell 执行器,
// 修前 `RunCommand` 在这些 Agent 上一律被拒)。

// agentPlatform 查 Agent 的平台;查不到返回 ok=false。查询受 ctx 约束——流式接口取消的时候不被它卡住。
func (c *Client) agentPlatform(ctx context.Context, agentID string) (osName string, ok bool) {
	agents, err := c.Agents().listCtx(ctx)
	if err != nil {
		return "", false
	}
	for _, a := range agents {
		if a.AgentID == agentID {
			return a.OS, true
		}
	}
	return "", false
}

// shellJob 「在这个 Agent 上执行一段 shell 命令」的任务类型与 payload。命令要按目标 Agent 的 shell
// 语法写(Windows 是 PowerShell,其余是 sh)。
func (c *Client) shellJob(ctx context.Context, agentID, command string) (taskType string, payload json.RawMessage) {
	if osName, ok := c.agentPlatform(ctx, agentID); ok && !strings.HasPrefix(osName, "windows") {
		return "script", taskPayload(struct {
			Lang    string `json:"lang"`
			Content string `json:"content"`
		}{Lang: "sh", Content: command})
	}
	return "powershell", taskPayload(struct {
		Command string `json:"command"`
	}{Command: command})
}

// sysinfoPSCommand Windows 上的系统体检(PowerShell):主机名 / OS / CPU 占用 / 内存总量与空闲(MB)。
const sysinfoPSCommand = `$ErrorActionPreference='SilentlyContinue';$r=@{hostname=$env:COMPUTERNAME;os=(Get-CimInstance Win32_OperatingSystem).Caption;cpu=[math]::Round((Get-Counter '\Processor(_Total)\% Processor Time').CounterSamples.CookedValue,1);memTotal=[int]((Get-CimInstance Win32_OperatingSystem).TotalVisibleMemorySize/1024);memFree=[int]((Get-CimInstance Win32_OperatingSystem).FreePhysicalMemory/1024)};$r|ConvertTo-Json -Compress`

// sysinfoShScript 非 Windows 的 Agent 上的系统体检:输出与 Windows 版同字段的 JSON。
// 只用 POSIX sh 的东西(Agent 用 sh 跑脚本,Linux 门禁上是 dash);cpu 是 1 秒内 /proc/stat 的
// 忙时间占比(%),没有 /proc 的平台就没有这项(null);内存单位与 Windows 版一致(MB)。
const sysinfoShScript = `os=$( ( [ -r /etc/os-release ] && . /etc/os-release && printf '%s' "${PRETTY_NAME:-$NAME}" ) 2>/dev/null )
[ -n "$os" ] || os=$(uname -s 2>/dev/null)
host=$(hostname 2>/dev/null || cat /proc/sys/kernel/hostname 2>/dev/null || uname -n 2>/dev/null)
cpu=''
if [ "$(head -n 1 /proc/stat 2>/dev/null | cut -d' ' -f1)" = cpu ]; then
	set -- $(head -n 1 /proc/stat)
	shift
	if [ $# -ge 8 ]; then
		t1=$(($1 + $2 + $3 + $4 + $5 + $6 + $7 + $8)); idle1=$(($4 + $5))
		sleep 1
		set -- $(head -n 1 /proc/stat)
		shift
		t2=$(($1 + $2 + $3 + $4 + $5 + $6 + $7 + $8)); idle2=$(($4 + $5))
		dt=$((t2 - t1))
		[ "$dt" -gt 0 ] && cpu=$((100 * (dt - idle2 + idle1) / dt))
	fi
fi
mi=/proc/meminfo
memTotal=$(awk '/^MemTotal:/{print int($2/1024)}' $mi 2>/dev/null)
memFree=$(awk '/^MemAvailable:/{print int($2/1024)}' $mi 2>/dev/null)
[ -n "$memFree" ] || memFree=$(awk '/^MemFree:/{print int($2/1024)}' $mi 2>/dev/null)
jstr() { printf '"%s"' "$(printf '%s' "$1" | tr -d '\000-\037\177' | sed 's/\\/\\\\/g; s/"/\\"/g')"; }
printf '{"hostname":%s,"os":%s,"cpu":%s,"memTotal":%s,"memFree":%s}\n' "$(jstr "$host")" "$(jstr "$os")" "${cpu:-null}" "${memTotal:-null}" "${memFree:-null}"`
