package main

// 子命令参数解析:flag 的值不算位置参数。
//
// 此前各命令手写 extractArg + posArg。posArg 只跳过 "-" 开头的 token,flag 的值被数成位置参数:
// 子命令名还在 args[0] 的命令(service / proc / snapshot)按文档写法
// `service start -a <agent> <name>` 取到的服务名是 agent id;数值 flag 写在路径前面时
// `logs read --limit 5 -a agent file` 的路径是 "5"。各命令「碰巧能用」的写法互不相同。
//
// 现在:带值的 flag 由每个命令自己声明(-a、--limit…),值不进位置参数;不认识的参数报错,
// 不悄悄当成位置参数。

import (
	"fmt"
	"strconv"
	"strings"
)

// trailingGlobalValueFlags 是全局 flag 里带值的那些。全局 flag 写在子命令后面时(run 里的
// flag 包遇到第一个位置参数就停了),它们会原样留在子命令的 args 里——要认得,值才不会被
// 当成位置参数。--output / -o 只认不用:输出格式在分派之前就定了。
var trailingGlobalValueFlags = []string{"-s", "--relay", "-t", "--token", "-o", "--output", "--cacert"}

// cmdArgs 是一个子命令的参数。
type cmdArgs struct {
	pos   []string
	flags map[string]string
}

// Get 返回 flag 的值(几个写法取第一个非空的;没给或是布尔 flag 时为空)。
func (a cmdArgs) Get(names ...string) string {
	for _, n := range names {
		if v := a.flags[n]; v != "" {
			return v
		}
	}
	return ""
}

// Has 报告 flag 是否出现(带值的 flag 给了空值也算出现)。
func (a cmdArgs) Has(name string) bool {
	_, ok := a.flags[name]
	return ok
}

// parseArgs 把 args 拆成位置参数与 flag。valueFlags 里的 flag 带一个值(-a agent 或 -a=agent);
// 全局 flag 一律认得,连接相关的(-s / --relay、-t / --token、--insecure、--cacert)写回 cfg;
// 其余 "-" 开头的参数不认识就报错。单独的 "-" 是位置参数(stdin / stdout)。
func parseArgs(cfg *config, args []string, valueFlags ...string) (cmdArgs, error) {
	out := cmdArgs{flags: map[string]string{}}
	value := map[string]bool{}
	for _, f := range trailingGlobalValueFlags {
		value[f] = true
	}
	for _, f := range valueFlags {
		value[f] = true
	}
	pending := "" // 正在等值的 flag
	for _, tok := range args {
		if pending != "" {
			out.flags[pending] = tok
			pending = ""
			continue
		}
		if tok == "-" || !strings.HasPrefix(tok, "-") {
			out.pos = append(out.pos, tok)
			continue
		}
		name, v, hasValue := strings.Cut(tok, "=")
		switch {
		case value[name]:
			if hasValue {
				out.flags[name] = v
			} else {
				pending = name
			}
		case name == "--insecure":
			out.flags[name] = "true"
		default:
			return out, fmt.Errorf("未知参数: %s", tok)
		}
	}
	if pending != "" {
		return out, fmt.Errorf("参数 %s 需要一个值", pending)
	}
	applyTrailingGlobals(cfg, out.flags)
	return out, nil
}

// applyTrailingGlobals 把写在子命令后面的连接参数写回 cfg(输出格式不动)。
func applyTrailingGlobals(cfg *config, flags map[string]string) {
	if cfg == nil {
		return
	}
	if v := firstFlag(flags, "-s", "--relay"); v != "" {
		cfg.relay = v
	}
	if v := firstFlag(flags, "-t", "--token"); v != "" {
		cfg.token = v
	}
	if v := flags["--cacert"]; v != "" {
		cfg.cacert = v
	}
	if flags["--insecure"] == "true" {
		cfg.insecure = true
	}
}

func firstFlag(flags map[string]string, names ...string) string {
	for _, n := range names {
		if v := flags[n]; v != "" {
			return v
		}
	}
	return ""
}

// posCount 取严格解析的非负整数 flag(没给用 def;给了就必须是 min ~ max 之间的整数——
// 显式给空值 `-n=` 也算给错)。此前各处 fmt.Sscanf 静默吞掉解析错误,`-n abc` 悄悄用默认值、
// 负数一路拼进远端命令。
func (a cmdArgs) posCount(name string, def, min, max int) (int, error) {
	if !a.Has(name) {
		return def, nil
	}
	s := strings.TrimSpace(a.Get(name))
	n, err := strconv.Atoi(s)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s 应为 %d ~ %d 的整数,实际 %q", name, min, max, s)
	}
	return n, nil
}
