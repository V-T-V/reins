// CLI tag 命令 — Agent 标签查看(F12 扩展)。
//
// 标签存在 Agent 侧 config.json 的 Tags map,注册时上报到 Relay,用于批量下发的目标筛选
// (reins batch / dag 的 -tag)与展示。CLI 改不了它。
//
// 用法:
//
//	reins tag list -a <agent>
//	reins tag list --tag env=prod       (按标签过滤 Agent)
//
// tag add / tag remove 目前是空实现:标签在 Agent 自己的配置里,要由 Relay 侧维护标签才能
// 远程修改(未实现)。这两个子命令如实报错,不再假装成功。

package main

import (
	"fmt"
	"sort"
	"strings"
)

// cmdTag tag 子命令入口。
func cmdTag(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins tag <list> -a <agent>(add / remove 尚未实现,见 reins tag add 的说明)")
	}
	switch args[0] {
	case "add", "set":
		return tagAdd(cfg, args[1:])
	case "remove", "rm", "delete":
		return tagRemove(cfg, args[1:])
	case "list", "ls":
		return tagList(cfg, args[1:])
	default:
		return fmt.Errorf("未知 tag 子命令: %s (可用: list)", args[0])
	}
}

// errTagNotImplemented 是 tag add / remove 的如实答复。此前的版本让 Agent 回显一句
// 「标签已更新: …」并提示「需重启 Agent 生效」——远端什么都没改,却显示成功。
var errTagNotImplemented = fmt.Errorf("标签存在 Agent 自己的配置里(config.json 的 tags 字段,注册时上报),reins 目前改不了它——此前版本只是让 Agent 回显一句「标签已更新」,实际没有修改任何东西。" +
	"要改标签:在 Agent 上修改 config.json 的 tags 后重启 Agent;要由 Relay 侧统一维护标签,目前尚未实现")

// tagArgs 校验 add / remove 的参数(-a 与至少一个 key[=value]),返回 agent 与键列表。
// 修前是 extractArg + extractPosAll:不认识的参数悄悄丢掉。
func tagArgs(args []string, wantValue bool) (string, []string, error) {
	a, err := parseArgs(nil, args, "-a")
	if err != nil {
		return "", nil, err
	}
	agentID := a.Get("-a")
	if agentID == "" {
		return "", nil, fmt.Errorf("-a <agent> 必填")
	}
	var keys []string
	for _, kv := range a.pos {
		if wantValue {
			if !strings.Contains(kv, "=") {
				return "", nil, fmt.Errorf("标签格式错误(需 key=value): %s", kv)
			}
			keys = append(keys, strings.SplitN(kv, "=", 2)[0])
			continue
		}
		if strings.ContainsAny(kv, "=\x00\r\n") {
			return "", nil, fmt.Errorf("标签名里不能有 = 或换行: %q", kv)
		}
		keys = append(keys, kv)
	}
	if len(keys) == 0 {
		if wantValue {
			return "", nil, fmt.Errorf("需要至少一个 key=value")
		}
		return "", nil, fmt.Errorf("需要至少一个 key")
	}
	return agentID, keys, nil
}

// tagAdd 尚未实现:如实报错(不发任务)。
func tagAdd(cfg config, args []string) error {
	if _, _, err := tagArgs(args, true); err != nil {
		return err
	}
	return errTagNotImplemented
}

// tagRemove 尚未实现:如实报错(不发任务)。
func tagRemove(cfg config, args []string) error {
	if _, _, err := tagArgs(args, false); err != nil {
		return err
	}
	return errTagNotImplemented
}

// tagList 列出标签(按标签名排序,输出稳定)。-a 只看一个 Agent;--tag k=v(或直接给一个
// key=value)按标签过滤。
func tagList(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--tag")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	tagFilter := a.Get("--tag")
	for _, p := range a.pos {
		if !strings.Contains(p, "=") {
			return fmt.Errorf("tag list 不接位置参数(要按标签过滤写成 --tag key=value): %s", p)
		}
		if tagFilter == "" {
			tagFilter = p
		}
	}
	type tagAgent struct {
		AgentID string            `json:"agent_id"`
		Tags    map[string]string `json:"tags"`
	}
	var resp struct {
		Agents []tagAgent `json:"agents"`
	}
	if err := apiGet(cfg, "/api/agents", &resp); err != nil {
		return err
	}
	if jsonMode {
		// 和 agent list 的 JSON 同形:{agents, count};过滤条件和下面文本模式的一致
		filtered := make([]tagAgent, 0, len(resp.Agents))
		for _, a := range resp.Agents {
			if agentID != "" && a.AgentID != agentID {
				continue
			}
			if tagFilter != "" && !matchTag(a.Tags, tagFilter) {
				continue
			}
			filtered = append(filtered, a)
		}
		outputJSON(map[string]any{"agents": filtered, "count": len(filtered)})
		return nil
	}

	if tagFilter != "" {
		textf("匹配 tag=%s 的 Agent:\n", tagFilter)
		for _, a := range resp.Agents {
			if matchTag(a.Tags, tagFilter) {
				textf("  %s  [%s]\n", a.AgentID, formatTags(a.Tags))
			}
		}
		return nil
	}
	textf("%-30s %s\n", "AGENT ID", "TAGS")
	textln(strings.Repeat("-", 70))
	for _, a := range resp.Agents {
		if agentID != "" && a.AgentID != agentID {
			continue
		}
		tagsStr := formatTags(a.Tags)
		if tagsStr == "" {
			tagsStr = "(无)"
		}
		textf("%-30s %s\n", a.AgentID, tagsStr)
	}
	return nil
}

// formatTags 把标签按名字排序拼成 k=v,k=v(agent list / tag list 文本模式共用)。
func formatTags(tags map[string]string) string { return strings.Join(sortedTagPairs(tags), ",") }

// sortedTagPairs 把标签按名字排序,每个拼成 k=v。
// inventory 的 csv 也从这里取:各处标签不再各自按 map 的遍历序拼(第五轮第三十三批)。
func sortedTagPairs(tags map[string]string) []string {
	keys := sortedKeys(tags)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+tags[k])
	}
	return parts
}

// sortedKeys map 的键按名字排序——按 map 的遍历序出清单 / 拼输出的地方都经它(遍历序每次都不同)。
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
