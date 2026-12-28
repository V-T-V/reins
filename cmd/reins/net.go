// CLI net 命令 — 从远端 Agent 视角的网络诊断。
//
// 用途:排查"Agent 能不能访问某服务""DNS 是否正确""路由在哪断"。
// 所有命令在 Agent 所在网络执行(非本地),这是核心价值。
//
// 用法:
//
//	reins net ping -a <agent> <host> [-n 4]
//	reins net dns -a <agent> <domain>
//	reins net trace -a <agent> <host>
//	reins net ports -a <agent> [--state listen|established|timewait|closewait|synsent]
//	reins net check -a <agent> <host:port>   (TCP 连通性检测;IPv6 写成 [地址]:端口)
//
// 目标先校验再下发:主机名只认字母、数字和 . - _ [ ] %,不以 - 开头(会被 ping / tracert
// 当成选项);端口是 1 ~ 65535 的整数;--state 只认表里的几个名字。修前这些值原样拼进远端命令。
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
)

// cmdNet net 子命令入口。
func cmdNet(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins net <ping|dns|trace|ports|check> -a <agent> [target]")
	}
	switch args[0] {
	case "ping":
		return netPing(cfg, args[1:])
	case "dns", "resolve":
		return netDNS(cfg, args[1:])
	case "trace", "traceroute":
		return netTrace(cfg, args[1:])
	case "ports", "connections", "netstat":
		return netPorts(cfg, args[1:])
	case "check", "connect", "tcping":
		return netCheck(cfg, args[1:])
	default:
		return fmt.Errorf("未知 net 子命令: %s (可用: ping dns trace ports check)", args[0])
	}
}

// validHost 主机名 / IP(IPv6 可带方括号与 zone):只认 ASCII 字母、数字和 . - _ [ ] % :,
// 不以 - 开头。校验之后仍然按字面量转义再交给远端命令。
func validHost(host string) error {
	if host == "" {
		return fmt.Errorf("主机名不能为空")
	}
	if len(host) > 253 {
		return fmt.Errorf("主机名太长(%d 个字符,上限 253): %q", len(host), host)
	}
	if host[0] == '-' {
		return fmt.Errorf("主机名不能以 - 开头(会被远端的 ping / tracert 当成选项): %q", host)
	}
	for _, c := range host {
		if !isASCIILetter(c) && (c < '0' || c > '9') && !strings.ContainsRune(".-_[]%:", c) {
			return fmt.Errorf("主机名里有不允许的字符 %q: %q", string(c), host)
		}
	}
	return nil
}

// plainHost 把 [IPv6] 的写法还原成裸地址。方括号是 host:port 里用来隔开端口的,ping / tracert /
// Resolve-DnsName / dig 都不认(修前原样下发,`ping [::1]` 报找不到主机);方括号里不是 IP 的拒掉。
func plainHost(target string) (string, error) {
	if !strings.HasPrefix(target, "[") {
		return target, nil
	}
	if !strings.HasSuffix(target, "]") || net.ParseIP(target[1:len(target)-1]) == nil {
		return "", fmt.Errorf("主机名不合法: %q(带方括号时里面要是一个 IPv6 地址)", target)
	}
	return target[1 : len(target)-1], nil
}

// parsePort 端口必须是 1 ~ 65535 的十进制整数(不带正负号、不带空白)。
func parsePort(s string) (int, error) {
	if !isAllDigit(s) {
		return 0, fmt.Errorf("端口应为 1 ~ 65535 的整数,实际 %q", s)
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("端口应在 1 ~ 65535 之间,实际 %q", s)
	}
	return n, nil
}

// splitHostPort 拆 host:port。IPv6 要写成 [地址]:端口(与 URL 的写法一致);不带方括号的
// IPv6 有多个冒号,按格式错处理并提示怎么写(修前 strings.Split 后只认恰好两段,IPv6 一律被拒)。
func splitHostPort(target string) (string, int, error) {
	var host, portPart string
	if strings.HasPrefix(target, "[") {
		h, p, err := net.SplitHostPort(target)
		if err != nil {
			return "", 0, fmt.Errorf("target 格式应为 host:port,IPv6 写成 [地址]:端口: %q", target)
		}
		host, portPart = h, p
	} else {
		i := strings.LastIndex(target, ":")
		if i < 0 {
			return "", 0, fmt.Errorf("target 格式应为 host:port: %q", target)
		}
		host, portPart = target[:i], target[i+1:]
		if strings.Contains(host, ":") {
			return "", 0, fmt.Errorf("IPv6 地址要写成 [地址]:端口: %q", target)
		}
	}
	port, err := parsePort(portPart)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

// netPortStates 是 --state 认的关键字(不区分大小写)→ [PowerShell 的 -State 枚举名, ss 的状态过滤名]。
// PowerShell 的枚举名没有连字符,ss(5) 的状态名带连字符;listen 在 ss 里是 -l 选项不是状态名。
// 超出这张表的名字直接拒——修前原样拼进命令,写错只会得到一句远端报错。
var netPortStates = map[string][2]string{
	"listen":      {"Listen", ""},
	"established": {"Established", "established"},
	"timewait":    {"TimeWait", "time-wait"},
	"closewait":   {"CloseWait", "close-wait"},
	"synsent":     {"SynSent", "syn-sent"},
}

// netPingPS / netPingSh 从远端 ping 目标。
func netPingPS(host string, count int) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Test-Connection -ComputerName %s -Count %d | Select-Object Address,ResponseTime,StatusCode | Format-Table -AutoSize | Out-String`,
		psQuote(host), count)
}

// ping / traceroute 是 GNU getopt 式的命令行,-- 之后一律当目标,不会被当成选项。
func netPingSh(host string, count int) string {
	return fmt.Sprintf(`ping -c %d -W 5 -- %s`, count, shQuote(host))
}

// netDNSPS / netDNSSh 从远端解析 DNS。
func netDNSPS(domain string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Resolve-DnsName -Name %s | Select-Object Name,Type,IPAddress | Format-Table -AutoSize | Out-String`,
		psQuote(domain))
}

func netDNSSh(domain string) string {
	q := shQuote(domain)
	return fmt.Sprintf(`if command -v dig >/dev/null 2>&1; then dig +short %s A; else nslookup %s; fi`, q, q)
}

// netTracePS / netTraceSh 从远端 traceroute。
// tracert 是原生命令,主机名经 validHost 校验(没有空白与引号),不加引号直接传。
func netTracePS(host string) string {
	return fmt.Sprintf(`tracert -d -h 15 %s`, host)
}

func netTraceSh(host string) string {
	return fmt.Sprintf(`if command -v traceroute >/dev/null 2>&1; then traceroute -m 15 -- %s; elif command -v tracepath >/dev/null 2>&1; then tracepath -n %s; else echo "traceroute / tracepath not available" >&2; exit 1; fi`,
		shQuote(host), shQuote(host))
}

// netPortsPS / netPortsSh 查看远端端口/连接。Linux 侧 ssFilter 为空表示列监听端口。
func netPortsPS(state string) string {
	return fmt.Sprintf(`Get-NetTCPConnection -State %s | Select-Object LocalAddress,LocalPort,State,OwningProcess | Sort-Object LocalPort | Format-Table -AutoSize | Out-String`, state)
}

func netPortsSh(ssFilter string) string {
	if ssFilter == "" {
		return `ss -tlnp 2>/dev/null || netstat -tlnp 2>/dev/null || { echo "ss / netstat not available" >&2; exit 1; }`
	}
	return fmt.Sprintf(`ss -tnp state %s 2>/dev/null || netstat -tnp 2>/dev/null || { echo "ss / netstat not available" >&2; exit 1; }`, ssFilter)
}

// netCheckPS / netCheckSh TCP 连通性检测(从 Agent 到目标 host:port)。连不上是有效的答案,不是失败。
// Windows 用 TcpClient(比 Test-NetConnection 更可靠 + 快)。
// TcpClient 的构造函数决定地址族(实测:无参构造只走 IPv4,InterNetworkV6 只走 IPv6,都不是双栈):
// IP 字面量按自己的地址族建套接字——修前 $c.Connect('::1', 端口) 把地址当主机名解析,直接报错;
// 主机名两种地址族各试一次——修前只解析得到 IPv6 地址的主机名一律报 CLOSED。
func netCheckPS(host string, port int) string {
	const newV4 = `New-Object System.Net.Sockets.TcpClient`
	const newV6 = `New-Object System.Net.Sockets.TcpClient([System.Net.Sockets.AddressFamily]::InterNetworkV6)`
	const closed = `'CLOSED: '+$_.Exception.Message`
	q := psQuote(host)
	if ip := net.ParseIP(host); ip != nil {
		ctor := newV4
		if strings.Contains(host, ":") {
			ctor = newV6
		}
		return fmt.Sprintf(`try{$c=%s;$c.Connect([System.Net.IPAddress]::Parse(%s),%d);$c.Close();'OPEN'}catch{%s}`, ctor, q, port, closed)
	}
	return fmt.Sprintf(`try{$c=%s;$c.Connect(%s,%d);$c.Close();'OPEN'}catch{$m=$_.Exception.Message;try{$c=%s;$c.Connect(%s,%d);$c.Close();'OPEN'}catch{'CLOSED: '+$m}}`,
		newV4, q, port, newV6, q, port)
}

// Linux 用 bash 内建 /dev/tcp(零依赖)。
// IPv6 地址在 /dev/tcp 里写原样(不带方括号)——实测 Ubuntu 24.04 的 bash 5.2:
// `/dev/tcp/[::1]/端口` 报「Name or service not known / Invalid argument」,`/dev/tcp/::1/端口` 才通。
// 结果只有一行结论:bash 自己的报错(随系统语言变)丢掉,按退出码区分——0 通、124 是 timeout 到点
// (有去无回 = FILTERED)、其余是连接被拒等(CLOSED)。修前把 bash 的报错混在输出里。
func netCheckSh(host string, port int) string {
	return fmt.Sprintf(`command -v bash >/dev/null 2>&1 || { echo "bash not available" >&2; exit 1; }
command -v timeout >/dev/null 2>&1 || { echo "timeout not available" >&2; exit 1; }
timeout 3 bash -c 'echo > /dev/tcp/%s/%d' 2>/dev/null; rc=$?
case "$rc" in
  0) echo 'OPEN' ;;
  124) echo 'FILTERED (3 秒内没有响应)' ;;
  *) echo 'CLOSED (连接被拒绝)' ;;
esac`, host, port)
}

// netPing 从远端 ping 目标。
func netPing(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "-n")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	target := firstPos(a)
	if agentID == "" || target == "" {
		return fmt.Errorf("用法: reins net ping -a <agent> <host> [-n 4]")
	}
	count, err := a.posCount("-n", 4, 1, 100)
	if err != nil {
		return err
	}
	if err := validHost(target); err != nil {
		return err
	}
	host, err := plainHost(target)
	if err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, netPingPS(host, count), netPingSh(host, count), 30)
	if err != nil {
		return fmt.Errorf("ping %s 失败: %w", target, err)
	}
	if jsonMode {
		outputOpsJSON(res)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// netDNS 从远端解析 DNS。
func netDNS(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	domain := firstPos(a)
	if agentID == "" || domain == "" {
		return fmt.Errorf("用法: reins net dns -a <agent> <domain>")
	}
	if err := validHost(domain); err != nil {
		return err
	}
	host, err := plainHost(domain)
	if err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, netDNSPS(host), netDNSSh(host), 15)
	if err != nil {
		return fmt.Errorf("解析 %s 失败: %w", domain, err)
	}
	if jsonMode {
		outputOpsJSON(res) // 没有解析到记录时是 {"stdout": "", …}
		return nil
	}
	if strings.TrimSpace(res.Stdout) == "" {
		textf("(%s 没有解析到 A 记录)\n", domain)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// netTrace 从远端 traceroute。
func netTrace(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	target := firstPos(a)
	if agentID == "" || target == "" {
		return fmt.Errorf("用法: reins net trace -a <agent> <host>")
	}
	if err := validHost(target); err != nil {
		return err
	}
	host, err := plainHost(target)
	if err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, netTracePS(host), netTraceSh(host), 60)
	if err != nil {
		return fmt.Errorf("traceroute %s 失败: %w", target, err)
	}
	if jsonMode {
		outputOpsJSON(res)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// netPorts 查看远端端口/连接。
func netPorts(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--state")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	if agentID == "" {
		return fmt.Errorf("用法: reins net ports -a <agent> [--state listen]")
	}
	state := strings.ToLower(a.Get("--state"))
	if state == "" {
		state = "listen"
	}
	names, ok := netPortStates[state]
	if !ok {
		known := make([]string, 0, len(netPortStates))
		for k := range netPortStates {
			known = append(known, k)
		}
		sort.Strings(known)
		return fmt.Errorf("--state 只认 %s,实际 %q", strings.Join(known, " | "), a.Get("--state"))
	}
	res, err := runOpsDialectFull(cfg, agentID, netPortsPS(names[0]), netPortsSh(names[1]), 15)
	if err != nil {
		return fmt.Errorf("查看端口失败: %w", err)
	}
	if jsonMode {
		outputOpsJSON(res) // 没有这种状态的连接时是 {"stdout": "", …}
		return nil
	}
	if strings.TrimSpace(res.Stdout) == "" {
		textf("(没有状态为 %s 的连接)\n", state)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// netCheck TCP 连通性检测(从 Agent 到目标 host:port)。
func netCheck(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	target := firstPos(a)
	if agentID == "" || target == "" {
		return fmt.Errorf("用法: reins net check -a <agent> <host:port>")
	}
	host, port, err := splitHostPort(target)
	if err != nil {
		return err
	}
	if err := validHost(host); err != nil {
		return err
	}
	stdout, err := runOpsDialect(cfg, agentID, netCheckPS(host, port), netCheckSh(host, port), 10)
	if err != nil {
		return fmt.Errorf("检测 %s 失败: %w", target, err)
	}
	if jsonMode {
		result := map[string]string{"target": target, "result": strings.TrimSpace(stdout)}
		data, _ := json.Marshal(result)
		fmt.Println(string(data))
		return nil
	}
	textf("TCP 连通性检测: Agent → %s\n", target)
	textln(stdout)
	return nil
}
