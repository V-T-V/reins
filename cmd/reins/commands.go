// CLI 扩展命令:status / cron / agent revoke / agent enroll / task batch。
//
// 集中放扩展命令实现,main.go 只负责路由分发。
// 每个命令对接 Relay 对应的 HTTP API,见 relay/router.go。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/V-T-V/reins/proto"
)

// === status 命令 ===

// cmdStatus 一键查看 Relay 状态:healthz + agents + metrics。
// healthz 和 metrics 都不需要鉴权(even if token set),agents 需要。
func cmdStatus(cfg config, args []string) error {
	// 1. healthz
	var health struct {
		Relay   string `json:"relay"`
		Store   string `json:"store"`
		Agents  int    `json:"agents"`
		UptimeS int    `json:"uptime_s"`
	}
	if err := apiGetNoAuth(cfg, "/healthz", &health); err != nil {
		// healthz 失败说明 Relay 不可达,直接返回
		return fmt.Errorf("relay 不可达: %w", err)
	}

	// 2. metrics(无需鉴权)
	var metrics struct {
		AgentsOnline    int64 `json:"agents_online"`
		TasksSubmitted  int64 `json:"tasks_submitted"`
		TasksDispatched int64 `json:"tasks_dispatched"`
		TasksCompleted  int64 `json:"tasks_completed"`
		TasksFailed     int64 `json:"tasks_failed"`
		TasksBlocked    int64 `json:"tasks_blocked"`
		TasksCancelled  int64 `json:"tasks_cancelled"`
		TasksReaped     int64 `json:"tasks_reaped"`
		EventsDropped   int64 `json:"events_dropped"`
		UptimeSeconds   int64 `json:"uptime_seconds"`
		Goroutines      int64 `json:"goroutines"`
	}
	_ = apiGetNoAuth(cfg, "/api/metrics", &metrics) // 失败不致命

	// 3. agents(需鉴权)
	var agentsResp struct {
		Count int `json:"count"`
	}
	_ = apiGet(cfg, "/api/agents", &agentsResp) // 失败不致命

	if jsonMode {
		outputJSON(map[string]any{"relay": cfg.relay, "health": health, "metrics": metrics, "agents_online": agentsResp.Count})
		return nil
	}
	textln("=== reins Relay 状态 ===")
	textf("Relay:    %s\n", cfg.relay)
	textf("健康:     %s\n", health.Relay)
	textf("存储:     %s\n", health.Store)
	textf("运行时长: %s\n", formatDuration(int64(health.UptimeS)))
	textf("Goroutine数: %d\n", metrics.Goroutines)
	textln()
	textln("--- 任务统计 ---")
	textf("  提交: %d  分发: %d  完成: %d  失败: %d  取消: %d\n",
		metrics.TasksSubmitted, metrics.TasksDispatched,
		metrics.TasksCompleted, metrics.TasksFailed, metrics.TasksCancelled)
	textf("  拦截(策略): %d  回收(超时): %d  事件丢弃: %d\n",
		metrics.TasksBlocked, metrics.TasksReaped, metrics.EventsDropped)
	textln()
	textf("--- Agent: %d 在线 ---\n", agentsResp.Count)
	return nil
}

func formatDuration(secs int64) string {
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm%ds", secs/60, secs%60)
	}
	if secs < 86400 {
		return fmt.Sprintf("%dh%dm", secs/3600, (secs%3600)/60)
	}
	return fmt.Sprintf("%dd%dh", secs/86400, (secs%86400)/3600)
}

// apiGetNoAuth 不带鉴权 header 的 GET(用于 healthz/metrics 公开端点)。
func apiGetNoAuth(cfg config, path string, v any) error {
	u := cfg.relay + path
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return err
	}
	resp, err := controlClient.Do(req)
	if err != nil {
		return fmt.Errorf("请求 %s 失败: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("%s: HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// === cron 子命令 ===

// 对接 Relay 的 CronRule(relay/scheduler.go):
//   ID / CronExpr / TaskType / AgentID / Payload / Timeout / Enabled / LastRun / NextRun

// cron list 里运行时刻的写法:本地时间;不是今年写的加上年份。
const (
	cronRunLayout         = "01-02 15:04:05"
	cronRunLayoutWithYear = "2006-01-02 15:04:05"
	// cronNeverRun 没有运行时刻可显示(没跑过;禁用的规则没有下一次)
	cronNeverRun = "—"
)

// formatCronRun 毫秒时间戳 → cron list 里的写法;0 或负数是「没有」。
func formatCronRun(ms int64) string {
	if ms <= 0 {
		return cronNeverRun
	}
	t := time.UnixMilli(ms)
	layout := cronRunLayout
	if t.Year() != time.Now().Year() {
		layout = cronRunLayoutWithYear
	}
	return t.Format(layout)
}

type cronRuleCLI struct {
	ID        string          `json:"id"`
	CronExpr  string          `json:"cron_expr"`
	TaskType  string          `json:"task_type"`
	AgentID   string          `json:"agent_id"`
	Payload   json.RawMessage `json:"payload"`
	Timeout   int             `json:"timeout"`
	Enabled   *bool           `json:"enabled,omitempty"`
	CreatedAt int64           `json:"created_at,omitempty"`
	// Relay 给的:上次触发 / 下次触发(毫秒;0 = 没有)。带 omitempty——cron add 拿这个结构体当请求体,不带这两个字段。
	LastRun int64 `json:"last_run,omitempty"`
	NextRun int64 `json:"next_run,omitempty"`
}

func cmdCron(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins cron <list|add|delete|enable|disable> [args]")
	}
	switch args[0] {
	case "list", "ls":
		return cronList(cfg, args[1:])
	case "add", "new":
		return cronAdd(cfg, args[1:])
	case "delete", "rm", "del":
		return cronDelete(cfg, args[1:])
	case "enable", "disable":
		return cronSetEnabled(cfg, args[1:], args[0] == "enable")
	default:
		return fmt.Errorf("未知 cron 子命令: %s (可用: list add delete enable disable)", args[0])
	}
}

func cronList(cfg config, args []string) error {
	var resp struct {
		Crons   []cronRuleCLI `json:"crons"`
		Count   int           `json:"count"`
		Enabled bool          `json:"enabled"`
	}
	if err := apiGet(cfg, "/api/crons", &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp) // 调度器没启用 / 没有规则也照样给(enabled / count 说明了原因)
		return nil
	}
	if !resp.Enabled {
		textln("调度器未启用(Relay 未配置 scheduler)")
		return nil
	}
	if resp.Count == 0 {
		textln("暂无定时任务")
		return nil
	}
	// 时间列定宽:下一列才能对齐(不定宽的 %s 会让 LAST RUN 长短不一时 NEXT RUN 歪掉)
	textf("%-26s %-18s %-14s %-24s %-8s %-19s %s\n", "ID", "CRON", "TYPE", "AGENT", "ENABLED", "LAST RUN", "NEXT RUN")
	textln(strings.Repeat("-", 26+1+18+1+14+1+24+1+8+1+19+1+8))
	for _, c := range resp.Crons {
		enabled := "true"
		if c.Enabled != nil && !*c.Enabled {
			enabled = "false"
		}
		textf("%-26s %-18s %-14s %-24s %-8s %-19s %s\n", c.ID, c.CronExpr, c.TaskType, c.AgentID, enabled,
			formatCronRun(c.LastRun), formatCronRun(c.NextRun))
	}
	textf("\n共 %d 条规则\n", resp.Count)
	return nil
}

func cronAdd(cfg config, args []string) error {
	fs := flag.NewFlagSet("cron add", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	agentID := fs.String("a", "", "目标 Agent ID(必填)")
	taskType := fs.String("t", "powershell", "任务类型")
	cronExpr := fs.String("expr", "", "cron 表达式(必填,5 字段「分 时 日 月 周」,如 '*/5 * * * *' 每5分钟;或 '@every 30s')")
	command := fs.String("c", "", "PowerShell 命令(快捷方式)")
	payloadFile := fs.String("f", "", "从 JSON 文件读取 payload(高级)")
	timeout := fs.Int("timeout", 60, "任务超时秒数")
	disabled := fs.Bool("disabled", false, "创建为禁用状态")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *agentID == "" {
		return errors.New("-a <agent_id> 必填")
	}
	if *cronExpr == "" {
		return errors.New("-expr <cron表达式> 必填,如 '-expr \"@every 30s\"' 或 '-expr \"*/5 * * * *\"'(5 字段:分 时 日 月 周)")
	}
	if !proto.IsValidTaskType(*taskType) {
		return fmt.Errorf("未知任务类型: %s", *taskType)
	}
	payload, err := buildPayload(*taskType, *command, "", *payloadFile, "")
	if err != nil {
		return err
	}

	rule := cronRuleCLI{
		CronExpr: *cronExpr,
		TaskType: *taskType,
		AgentID:  *agentID,
		Payload:  payload,
		Timeout:  *timeout,
	}
	if *disabled {
		// 显式写 enabled:false;不写这个字段 = 默认启用(Relay 侧区分「省略」与「false」)
		f := false
		rule.Enabled = &f
	}
	var created cronRuleCLI
	if err := apiPost(cfg, "/api/crons", rule, &created); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(created)
		return nil
	}
	textf("✅ 已创建定时任务\n")
	textf("   ID: %s\n", created.ID)
	textf("   Cron: %s\n", created.CronExpr)
	textf("   Agent: %s  Type: %s\n", created.AgentID, created.TaskType)
	return nil
}

func cronDelete(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins cron delete <rule-id>")
	}
	ruleID := args[0]
	req, err := http.NewRequest("DELETE", cfg.relay+"/api/crons/"+ruleID, nil)
	if err != nil {
		return err
	}
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	resp, err := controlClient.Do(req)
	if err != nil {
		return fmt.Errorf("删除失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("删除失败: %s", readError(resp.Body))
	}
	// Relay 的应答原样带出来(删规则会把这条规则攒下的、还没投递的任务一并作废,cancelled_pending 是条数)
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if jsonMode {
		out := map[string]any{"id": ruleID, "status": "deleted"}
		if n, ok := body["cancelled_pending"]; ok {
			out["cancelled_pending"] = n
		}
		outputJSON(out)
		return nil
	}
	textf("✅ 已删除: %s\n", ruleID)
	if n, _ := body["cancelled_pending"].(float64); n > 0 {
		textf("   一并作废了 %d 条还在排队的任务\n", int64(n))
	}
	return nil
}

// cronSetEnabled 启用 / 禁用一条规则(2026-12-27 第五轮第四十批)。
// 此前 `cron add -disabled` 建出来的规则只能删了重建——没有启用入口。
func cronSetEnabled(cfg config, args []string, enabled bool) error {
	if len(args) == 0 {
		if enabled {
			return errors.New("用法: reins cron enable <rule-id>")
		}
		return errors.New("用法: reins cron disable <rule-id>")
	}
	ruleID := args[0]
	path := "/api/crons/" + url.PathEscape(ruleID) + "/disable"
	if enabled {
		path = "/api/crons/" + url.PathEscape(ruleID) + "/enable"
	}
	var resp struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := apiPost(cfg, path, nil, &resp); err != nil {
		return err
	}
	if jsonMode {
		// 以 Relay 的应答为准(不是本地的意图)
		out := map[string]any{"id": ruleID, "enabled": resp.Enabled}
		if resp.ID != "" {
			out["id"] = resp.ID
		}
		outputJSON(out)
		return nil
	}
	if enabled {
		textf("✅ 已启用: %s\n", ruleID)
	} else {
		textf("⏸  已禁用: %s\n", ruleID)
	}
	return nil
}

// === agent revoke / enroll ===

func agentRevoke(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins agent revoke <agent-id>")
	}
	agentID := args[0]
	body := map[string]string{"agent_id": agentID}
	var resp struct {
		AgentID string `json:"agent_id"`
		Status  string `json:"status"`
	}
	if err := apiPost(cfg, "/api/agents/revoke", body, &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp)
		return nil
	}
	textf("✅ 已撤销 %s 的证书(status=%s)\n", resp.AgentID, resp.Status)
	textf("   该 Agent 的 mTLS 连接会被立即断开,重连被拒绝(CRL)\n")
	return nil
}

func agentEnroll(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins agent enroll-token <agent-id>")
	}
	agentID := args[0]
	body := map[string]string{"agent_id": agentID}
	var resp struct {
		AgentID   string `json:"agent_id"`
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := apiPost(cfg, "/api/enroll-token", body, &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp)
		return nil
	}
	textf("✅ 已生成一次性注册令牌\n")
	textf("   Agent ID: %s\n", resp.AgentID)
	textf("   Token:    %s\n", resp.Token)
	textf("   有效期:   %d 秒\n", resp.ExpiresIn)
	textf("\n使用方法(在目标 Agent 上):\n")
	textf("   reins-agent enroll -relay wss://relay-host/agent -token %s -id %s\n", resp.Token, resp.AgentID)
	return nil
}

// === task batch ===

func taskBatch(cfg config, args []string) error {
	fs := flag.NewFlagSet("task batch", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	tag := fs.String("tag", "", "目标 Agent 标签(必填,如 'env=prod')")
	taskType := fs.String("t", "powershell", "任务类型")
	command := fs.String("c", "", "PowerShell 命令")
	payloadFile := fs.String("f", "", "从 JSON 文件读取 payload")
	timeout := fs.Int("timeout", 60, "任务超时秒数")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tag == "" {
		return errors.New("-tag <标签> 必填,如 -tag env=prod")
	}
	if !proto.IsValidTaskType(*taskType) {
		return fmt.Errorf("未知任务类型: %s", *taskType)
	}
	payload, err := buildPayload(*taskType, *command, "", *payloadFile, "")
	if err != nil {
		return err
	}
	body := map[string]any{
		"tag":     *tag,
		"type":    *taskType,
		"payload": payload,
		"timeout": *timeout,
	}
	var resp struct {
		Tag        string            `json:"tag"`
		Dispatched []string          `json:"dispatched"`
		Count      int               `json:"count"`
		TaskIDs    map[string]string `json:"task_ids"`
	}
	if err := apiPost(cfg, "/api/tasks/batch", body, &resp); err != nil {
		// Relay 对 403(策略拦截)/404(无匹配 agent)有明确语义
		return err
	}
	if jsonMode {
		outputJSON(resp)
		return nil
	}
	textf("✅ 批量下发完成\n")
	textf("   标签: %s\n", resp.Tag)
	textf("   命中 Agent: %d 个\n", resp.Count)
	for _, aid := range resp.Dispatched {
		textf("   • %s (task=%s)\n", aid, resp.TaskIDs[aid])
	}
	return nil
}
