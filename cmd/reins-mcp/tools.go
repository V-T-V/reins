// Package main — MCP 工具注册表:curated 14 工具,逐个映射到 client SDK 导出方法。
// inputSchema 用 JSON Schema(object)描述,由 AI 客户端自动生成参数表单。
//
// 参数先在这里校验(必填项、数值范围),不对就 isError 并说明是哪个参数,一个请求都不发给 Relay。
// 修前:空串原样下发、负数 / 超范围的数值原样下发、缺必填项报的是一句 JSON 解析错误。
package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/V-T-V/reins/client"
)

type mcpTool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Handler     func(c *client.Client, args json.RawMessage) (any, error)
}

// 数值参数的范围(与 CLI 的同名参数一致)。
const (
	minTimeout, maxTimeout = 1, 86400
	maxListLimit           = 1000
	maxPowerDelay          = 86400
)

// argError 工具参数不对:isError + 说明是哪个参数、怎么不对。
type argError struct{ name, msg string }

func (e argError) Error() string { return "参数 " + e.name + " " + e.msg }

// needRange 数值参数的范围校验。zeroIsDefault 时 0 当作「没写」(JSON 里缺省与 0 分不开)。
func needRange(name string, v, lo, hi int, zeroIsDefault bool) error {
	if v == 0 && zeroIsDefault {
		return nil
	}
	if v < lo || v > hi {
		return argError{name, fmt.Sprintf("取 %d ~ %d", lo, hi)}
	}
	return nil
}

// schema 构造 object 型 JSON Schema 的简写。
// 无必填参数时不写 required 键:MCP 规范里它是 string[],Go 零值 nil slice
// 会序列化成 "required":null — TS SDK 的 zod 校验直接拒(Glama 构建检查实测,
// MCP error -32603 path tools.*.inputSchema.required)。
func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func prop(desc, typ string, def any) map[string]any {
	p := map[string]any{"type": typ, "description": desc}
	if def != nil {
		p["default"] = def
	}
	return p
}

func propEnum(desc string, def string, enum ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": enum, "default": def}
}

func propAny(desc string) map[string]any {
	return map[string]any{"type": "object", "description": desc}
}

// runCommandDesc reins_run_command 的说明:命令要按目标 Agent 的 shell 语法写。
const runCommandDesc = "在指定 Agent 上执行命令并返回 stdout。任务类型按 Agent 的平台自动选:Windows 走 PowerShell -EncodedCommand,Linux / macOS 走 sh——命令要按目标 Agent 的 shell 语法写(平台看 reins_list_agents 返回的 os 字段)。"

var registry = []mcpTool{
	{
		Name:        "reins_list_agents",
		Description: "列出所有在线 Agent(id/主机名/系统/能力)。其他工具的 agent_id 参数从这里取。",
		InputSchema: schema(map[string]any{}),
		Handler: func(c *client.Client, _ json.RawMessage) (any, error) {
			return c.Agents().List()
		},
	},
	{
		Name:        "reins_status",
		Description: "Relay 健康状态(版本/存储后端/在线 Agent 数/uptime)。",
		InputSchema: schema(map[string]any{}),
		Handler: func(c *client.Client, _ json.RawMessage) (any, error) {
			return c.GetStatus()
		},
	},
	{
		Name:        "reins_run_command",
		Description: runCommandDesc,
		InputSchema: schema(map[string]any{
			"agent_id": prop("目标 Agent ID(先 reins_list_agents 查)", "string", nil),
			"command":  prop("要执行的命令(按目标 Agent 的 shell 语法写)", "string", nil),
			"timeout":  prop("超时秒数,1 ~ 86400;不写是 30", "integer", 30),
		}, "agent_id", "command"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				AgentID string `json:"agent_id"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			if err := needRange("timeout", a.Timeout, minTimeout, maxTimeout, true); err != nil {
				return nil, err
			}
			if a.Timeout == 0 {
				a.Timeout = 30
			}
			out, err := c.RunCommand(a.AgentID, a.Command, a.Timeout)
			if err != nil {
				// 失败时 out 是远端 stderr:给 AI 看的错误里带上,不然只有一句「exit 127: exit exit status 127」
				if strings.TrimSpace(out) != "" {
					err = fmt.Errorf("%w\n远端 stderr:\n%s", err, clipRunes(out, 4000))
				}
				return nil, err
			}
			return map[string]any{"stdout": out}, nil
		},
	},
	{
		Name:        "reins_task_run",
		Description: "下发任意类型任务(9 类执行器:powershell/script/file/screenshot/browse/guiclick/update/power/monitor)并等待结果。",
		InputSchema: schema(map[string]any{
			"agent_id":  prop("目标 Agent ID", "string", nil),
			"task_type": prop("任务类型", "string", nil),
			"payload":   propAny("任务载荷(如 {\"command\":\"Get-Date\"} 或 {\"url\":\"...\"})"),
			"timeout":   prop("超时秒数,1 ~ 86400;不写是 60", "integer", 60),
		}, "agent_id", "task_type", "payload"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				AgentID  string          `json:"agent_id"`
				TaskType string          `json:"task_type"`
				Payload  json.RawMessage `json:"payload"`
				Timeout  int             `json:"timeout"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			if err := needRange("timeout", a.Timeout, minTimeout, maxTimeout, true); err != nil {
				return nil, err
			}
			if a.Timeout == 0 {
				a.Timeout = 60
			}
			return c.Tasks().Run(a.AgentID, a.TaskType, a.Payload, a.Timeout)
		},
	},
	{
		Name:        "reins_task_get",
		Description: "查询单个任务的状态与结果。",
		InputSchema: schema(map[string]any{
			"task_id": prop("任务 ID", "string", nil),
		}, "task_id"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				TaskID string `json:"task_id"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			res, status, err := c.Tasks().Get(a.TaskID)
			return map[string]any{"status": status, "result": res}, err
		},
	},
	{
		Name:        "reins_task_list",
		Description: "列出最近的任务历史。",
		InputSchema: schema(map[string]any{
			"limit": prop("返回条数,1 ~ 1000;不写是 20", "integer", 20),
		}),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			limit := 20
			var a struct {
				Limit *int `json:"limit"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			if a.Limit != nil {
				if err := needRange("limit", *a.Limit, 1, maxListLimit, false); err != nil {
					return nil, err
				}
				limit = *a.Limit
			}
			return c.Tasks().List(limit)
		},
	},
	{
		Name:        "reins_batch_run",
		Description: "按标签批量下发任务(一对多,并行投递),返回各目标 task_id。",
		InputSchema: schema(map[string]any{
			"tag":       prop("标签选择器(如 env=prod)", "string", nil),
			"task_type": prop("任务类型", "string", nil),
			"payload":   propAny("任务载荷"),
			"timeout":   prop("超时秒数,1 ~ 86400;不写是 60", "integer", 60),
		}, "tag", "task_type", "payload"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				Tag      string          `json:"tag"`
				TaskType string          `json:"task_type"`
				Payload  json.RawMessage `json:"payload"`
				Timeout  int             `json:"timeout"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			if err := needRange("timeout", a.Timeout, minTimeout, maxTimeout, true); err != nil {
				return nil, err
			}
			if a.Timeout == 0 {
				a.Timeout = 60
			}
			ids, err := c.Batch().RunByTag(a.Tag, a.TaskType, a.Payload, a.Timeout)
			return map[string]any{"task_ids": ids, "dispatched": len(ids)}, err
		},
	},
	{
		Name:        "reins_sysinfo",
		Description: "远端系统体检:主机名/OS/CPU 占用/内存总量与空闲(各平台字段相同)。",
		InputSchema: schema(map[string]any{
			"agent_id": prop("目标 Agent ID", "string", nil),
		}, "agent_id"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				AgentID string `json:"agent_id"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			return c.Sysinfo(a.AgentID)
		},
	},
	{
		Name:        "reins_power",
		Description: "电源操作:关机/重启/休眠(受标签白名单与审计约束)。",
		InputSchema: schema(map[string]any{
			"action":   propEnum("电源动作", "restart", "shutdown", "restart", "sleep"),
			"agent_id": prop("目标 Agent ID", "string", nil),
			"delay":    prop("延迟秒数,0 ~ 86400", "integer", 0),
		}, "action", "agent_id"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				Action  string `json:"action"`
				AgentID string `json:"agent_id"`
				Delay   int    `json:"delay"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			if err := needRange("delay", a.Delay, 0, maxPowerDelay, false); err != nil {
				return nil, err
			}
			switch a.Action {
			case "shutdown":
				return "ok", c.Power().Shutdown(a.AgentID, a.Delay)
			case "restart":
				return "ok", c.Power().Restart(a.AgentID, a.Delay)
			case "sleep":
				return "ok", c.Power().Sleep(a.AgentID)
			default:
				return nil, argError{"action", "只认 shutdown / restart / sleep"}
			}
		},
	},
	{
		Name:        "reins_cron_list",
		Description: "列出定时任务规则。",
		InputSchema: schema(map[string]any{}),
		Handler: func(c *client.Client, _ json.RawMessage) (any, error) {
			return c.Cron().List()
		},
	},
	{
		Name:        "reins_cron_add",
		Description: "添加定时任务规则(cron 表达式驱动)。",
		InputSchema: schema(map[string]any{
			"agent_id":  prop("目标 Agent ID", "string", nil),
			"cron":      prop("cron 表达式(5 段)", "string", nil),
			"task_type": prop("任务类型", "string", nil),
			"payload":   propAny("任务载荷"),
			"timeout":   prop("超时秒数,1 ~ 86400;不写是 60", "integer", 60),
		}, "agent_id", "cron", "task_type", "payload"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				AgentID  string          `json:"agent_id"`
				Cron     string          `json:"cron"`
				TaskType string          `json:"task_type"`
				Payload  json.RawMessage `json:"payload"`
				Timeout  int             `json:"timeout"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			if err := needRange("timeout", a.Timeout, minTimeout, maxTimeout, true); err != nil {
				return nil, err
			}
			if a.Timeout == 0 {
				a.Timeout = 60
			}
			return c.Cron().Add(a.AgentID, a.Cron, a.TaskType, a.Payload, a.Timeout)
		},
	},
	{
		Name:        "reins_cron_delete",
		Description: "删除定时任务规则。",
		InputSchema: schema(map[string]any{
			"rule_id": prop("规则 ID", "string", nil),
		}, "rule_id"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				RuleID string `json:"rule_id"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			return "ok", c.Cron().Delete(a.RuleID)
		},
	},
	{
		Name:        "reins_enroll_token",
		Description: "为目标 Agent 生成一次性注册令牌(轮换/重装场景)。",
		InputSchema: schema(map[string]any{
			"agent_id": prop("目标 Agent ID", "string", nil),
		}, "agent_id"),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			var a struct {
				AgentID string `json:"agent_id"`
			}
			if err := decodeArgs(args, &a); err != nil {
				return nil, err
			}
			tok, err := c.Agents().EnrollToken(a.AgentID)
			return map[string]any{"enroll_token": tok}, err
		},
	},
	{
		Name:        "reins_list_relay_tools",
		Description: "列出 Relay 侧全部 REST 工具清单(33+,含 MCP 未直连的隧道/文件传输等端点),供进一步编排。",
		InputSchema: schema(map[string]any{}),
		Handler: func(c *client.Client, _ json.RawMessage) (any, error) {
			return c.ListTools()
		},
	},
}

// decodeArgs 解析工具参数;arguments 缺失时当空对象(没有必填参数的工具照样能调)。
func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("参数不是这个工具要的形状: %w", err)
	}
	return nil
}

// clipRunes 按字符截断(远端 stderr 可能很长;不在多字节字符中间截)。
func clipRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "\n…(已截断)"
	}
	return s
}

// checkRequired 按 inputSchema 的 required 逐个核对:缺了、是 null、是空白串都报错并点名。
func checkRequired(t *mcpTool, raw json.RawMessage) error {
	var required []string
	if r, ok := t.InputSchema["required"].([]string); ok {
		required = r
	}
	if len(required) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("参数不是 JSON 对象: %w", err)
		}
	}
	for _, k := range required {
		v, ok := m[k]
		if !ok || string(v) == "null" {
			return argError{k, "缺少(必填)"}
		}
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) == "" {
			return argError{k, "不能为空"}
		}
	}
	return nil
}

func findTool(name string) *mcpTool {
	for i := range registry {
		if registry[i].Name == name {
			return &registry[i]
		}
	}
	return nil
}

// toolDefs 输出 MCP tools/list 格式。
func toolDefs() []map[string]any {
	defs := make([]map[string]any, 0, len(registry))
	for _, t := range registry {
		defs = append(defs, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": t.InputSchema,
		})
	}
	return defs
}
