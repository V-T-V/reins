package main

import (
	"net"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/V-T-V/reins/proto"
)

// Agent 自报展示字段的长度上限(按字符计)。
const (
	maxHostnameRunes = 128
	maxOSRunes       = 64
	maxVersionRunes  = 64
	maxTagKeyRunes   = 64
	maxTagValueRunes = 256
	maxTags          = 64
	maxXferAddrRunes = 128
)

// sanitizeRegister 收敛 Agent 自报的展示字段。
//
// 这些字段原样进 /api/agents、agent_online 事件、控制台的 DOM 与 CLI 的终端输出。此前注册
// 只校验 agent ID:capabilities / hostname / version / tags 里塞 HTML 或终端转义序列照单全收——
// 控制台把 capabilities 不加转义地拼进 innerHTML,任何能注册 Agent 的凭据(未鉴权的
// /install.ps1 里烘焙的部署 Token 就能)都能在全局管理员打开控制台时执行脚本。
//
// 规则(宁可收敛也不拒绝:真 Agent 的值都在范围内,冒充者的坏部分被剥掉):
//   - capabilities 只认已知的能力名(任务类型 + proto 里登记的能力标记),去重;
//   - 字符串字段去掉控制字符与格式字符(ESC 序列、双向覆盖符等)、限长;
//   - tags 的空键丢弃,数量上限 64;
//   - XferAddrs(下发给 CLI 去直连的地址)必须是 host:port 形态、端口在范围内。
func sanitizeRegister(reg *proto.Register) {
	caps := reg.Capabilities[:0]
	for _, c := range reg.Capabilities {
		if proto.IsKnownCapability(c) && !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	reg.Capabilities = caps
	reg.Hostname = displayString(reg.Hostname, maxHostnameRunes)
	reg.OS = displayString(reg.OS, maxOSRunes)
	reg.Version = displayString(reg.Version, maxVersionRunes)

	if len(reg.Tags) > 0 {
		tags := make(map[string]string, min(len(reg.Tags), maxTags))
		for k, v := range reg.Tags {
			k, v = displayString(k, maxTagKeyRunes), displayString(v, maxTagValueRunes)
			if k != "" && len(tags) < maxTags {
				tags[k] = v
			}
		}
		reg.Tags = tags
	}

	addrs := reg.XferAddrs[:0]
	for _, a := range reg.XferAddrs {
		a = displayString(a, maxXferAddrRunes)
		if validXferAddr(a) {
			addrs = append(addrs, a)
		}
	}
	reg.XferAddrs = addrs
}

// displayString 去掉控制字符(C0 / C1 / DEL)与格式字符(零宽、双向覆盖等),再按字符截断。
func displayString(s string, maxRunes int) string {
	if s == "" {
		return ""
	}
	out := make([]rune, 0, utf8.RuneCountInString(s))
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if len(out) == maxRunes {
			break
		}
		out = append(out, r)
	}
	return string(out)
}

// validXferAddr 直连地址必须是 host:port。CLI 拿到后原样拼成 https://<addr>/xfer/…,
// 所以主机名只认字母数字与 . _ -,IPv6 必须带方括号,端口是 1~65535 的十进制数。
func validXferAddr(a string) bool {
	for i := 0; i < len(a); i++ {
		if a[i] <= ' ' || a[i] >= 0x7f {
			return false
		}
	}
	host, port, err := net.SplitHostPort(a)
	if err != nil {
		return false
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return false
	}
	if strings.HasPrefix(a, "[") {
		return net.ParseIP(host) != nil // 带方括号的只能是 IPv6 字面量
	}
	if strings.Contains(host, ":") {
		return false // 不带括号的 IPv6(CLI 拼不出合法 URL)
	}
	for i := 0; i < len(host); i++ {
		if !hostnameChar(host[i]) {
			return false
		}
	}
	return host != ""
}

func hostnameChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
}
