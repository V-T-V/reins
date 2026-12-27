// Package client — 扩展 API(AI Agent 接入所需的全部操作)。
//
// 让外部 AI Agent 通过此 SDK 完整控制 reins 平台的所有能力。
// 覆盖:任务/文件/Shell/电源/Cron/Secret/系统信息/工具发现。
package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/V-T-V/reins/internal/clixml"
	"github.com/V-T-V/reins/proto"
)

// === 批量任务 ===

// BatchService 批量任务操作。
type BatchService struct{ c *Client }

// Batch 返回批量任务服务。
func (c *Client) Batch() *BatchService { return &BatchService{c: c} }

// RunByTag 按标签批量下发任务,返回命中的 Agent 列表。
func (s *BatchService) RunByTag(tag, taskType string, payload json.RawMessage, timeout int) ([]string, error) {
	body := map[string]any{"tag": tag, "type": taskType, "payload": payload, "timeout": timeout}
	var resp struct {
		Dispatched []string `json:"dispatched"`
		Count      int      `json:"count"`
	}
	if err := s.c.post("/api/tasks/batch", body, &resp); err != nil {
		return nil, err
	}
	return resp.Dispatched, nil
}

// === 任务取消/查询/列表 ===

// Cancel 取消指定任务。
func (s *TasksService) Cancel(taskID, agentID string) error {
	body := map[string]string{"task_id": taskID, "agent_id": agentID}
	return s.c.post("/api/tasks/cancel", body, nil)
}

// Get 查询单个任务详情 + 结果。
func (s *TasksService) Get(taskID string) (*proto.TaskResult, string, error) {
	var resp struct {
		Task *struct {
			Status string `json:"status"`
		} `json:"task"`
		Result *proto.TaskResult `json:"result"`
	}
	if err := s.c.get("/api/tasks/"+url.PathEscape(taskID), &resp); err != nil {
		return nil, "", err
	}
	status := ""
	if resp.Task != nil {
		status = resp.Task.Status
	}
	return resp.Result, status, nil
}

// List 列出任务历史。
func (s *TasksService) List(limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 20
	}
	var resp struct {
		Tasks []map[string]any `json:"tasks"`
	}
	if err := s.c.get(fmt.Sprintf("/api/tasks?limit=%d", limit), &resp); err != nil {
		return nil, err
	}
	return resp.Tasks, nil
}

// === Shell 会话 ===

// ShellService 交互式终端。
type ShellService struct{ c *Client }

// Shell 返回 Shell 服务。
func (c *Client) Shell() *ShellService { return &ShellService{c: c} }

// ShellSession 表示一个打开的 shell 会话。
type ShellSession struct {
	SessionID string
	AgentID   string
	client    *Client
}

// Open 打开 shell 会话,返回会话句柄。
func (s *ShellService) Open(agentID string, cols, rows int) (*ShellSession, error) {
	body := map[string]any{"agent_id": agentID, "cols": cols, "rows": rows}
	var resp struct {
		SessionID string `json:"session_id"`
	}
	if err := s.c.post("/api/shell/open", body, &resp); err != nil {
		return nil, err
	}
	return &ShellSession{SessionID: resp.SessionID, AgentID: agentID, client: s.c}, nil
}

// Send 发送输入到 shell 会话。
func (s *ShellSession) Send(data string) error {
	body := map[string]string{
		"session_id": s.SessionID,
		"agent_id":   s.AgentID,
		"data_b64":   base64.StdEncoding.EncodeToString([]byte(data)),
	}
	return s.client.post("/api/shell/input", body, nil)
}

// Close 关闭 shell 会话。
func (s *ShellSession) Close() error {
	body := map[string]string{"session_id": s.SessionID, "agent_id": s.AgentID}
	return s.client.post("/api/shell/close", body, nil)
}

// === 电源操作 ===

// PowerService 电源管理。
type PowerService struct{ c *Client }

// Power 返回电源服务。
func (c *Client) Power() *PowerService { return &PowerService{c: c} }

// Shutdown 关机(Agent 需带 power_allowed=true 标签)。
func (s *PowerService) Shutdown(agentID string, delay int) error {
	return s.exec(agentID, "shutdown", delay)
}

// Restart 重启。
func (s *PowerService) Restart(agentID string, delay int) error {
	return s.exec(agentID, "restart", delay)
}

// Sleep 休眠。
func (s *PowerService) Sleep(agentID string) error {
	return s.exec(agentID, "sleep", 0)
}

func (s *PowerService) exec(agentID, op string, delay int) error {
	body := map[string]any{"agent_id": agentID, "op": op, "delay": delay}
	return s.c.post("/api/power", body, nil)
}

// === 定时任务 ===

// CronService 定时任务管理。
type CronService struct{ c *Client }

// Cron 返回定时任务服务。
func (c *Client) Cron() *CronService { return &CronService{c: c} }

// CronRule 定时规则(与 REST 的应答同形)。
//
// 2026-12-27 第五轮第四十二批:此前只有前六个字段——规则建没建成启用、上次 / 下次什么时候跑,SDK 的调用方都看不到。
// 后六个字段只用来解应答,**不要**拿这个结构体当请求体发:enabled 是普通 bool,零值 false 进了请求体就是「显式 enabled:false」,
// Relay 会把规则建成禁用(请求体见 cronAddRequest)。
type CronRule struct {
	ID        string            `json:"id"`
	CronExpr  string            `json:"cron_expr"`
	TaskType  string            `json:"task_type"`
	AgentID   string            `json:"agent_id"`
	Payload   json.RawMessage   `json:"payload"`
	Timeout   int               `json:"timeout"`
	Enabled   bool              `json:"enabled"`
	CreatedAt int64             `json:"created_at"`
	LastRun   int64             `json:"last_run"`
	NextRun   int64             `json:"next_run"`
	Tags      map[string]string `json:"tags,omitempty"`
	Tenant    string            `json:"tenant,omitempty"`
}

// cronAddRequest 新建规则的请求体:只带规则本身的字段。Enabled 不给就是启用(与 REST 一致);AddDisabled 显式带 false。
type cronAddRequest struct {
	CronExpr string          `json:"cron_expr"`
	TaskType string          `json:"task_type"`
	AgentID  string          `json:"agent_id"`
	Payload  json.RawMessage `json:"payload"`
	Timeout  int             `json:"timeout"`
	Enabled  *bool           `json:"enabled,omitempty"`
}

// List 列出定时规则。
func (s *CronService) List() ([]CronRule, error) {
	var resp struct {
		Crons []CronRule `json:"crons"`
	}
	if err := s.c.get("/api/crons", &resp); err != nil {
		return nil, err
	}
	return resp.Crons, nil
}

// Add 添加定时规则(建成即启用)。
func (s *CronService) Add(agentID, cronExpr, taskType string, payload json.RawMessage, timeout int) (*CronRule, error) {
	return s.add(agentID, cronExpr, taskType, payload, timeout, nil)
}

// AddDisabled 添加定时规则,建成禁用(之后用 Enable 启用;启用前 Relay 会再过一遍归属、角色、命令策略与任务体大小)。
func (s *CronService) AddDisabled(agentID, cronExpr, taskType string, payload json.RawMessage, timeout int) (*CronRule, error) {
	no := false
	return s.add(agentID, cronExpr, taskType, payload, timeout, &no)
}

func (s *CronService) add(agentID, cronExpr, taskType string, payload json.RawMessage, timeout int, enabled *bool) (*CronRule, error) {
	// 修前直接把 CronRule 当请求体发——那时它还没有 enabled 字段,所以没出事;补上字段之后零值 false 就是「显式禁用」
	var created CronRule
	if err := s.c.post("/api/crons", cronAddRequest{CronExpr: cronExpr, TaskType: taskType, AgentID: agentID, Payload: payload, Timeout: timeout, Enabled: enabled}, &created); err != nil {
		return nil, err
	}
	return &created, nil
}

// Enable 启用定时规则(POST /api/crons/{id}/enable,2026-12-27 第四十批加的端点)。规则不存在时错误里带 Relay 的原因。
func (s *CronService) Enable(ruleID string) error { return s.setEnabled(ruleID, true) }

// Disable 禁用定时规则(POST /api/crons/{id}/disable):规则留在库里、不再排程。
func (s *CronService) Disable(ruleID string) error { return s.setEnabled(ruleID, false) }

func (s *CronService) setEnabled(ruleID string, enabled bool) error {
	path := "/api/crons/" + url.PathEscape(ruleID) + "/disable"
	if enabled {
		path = "/api/crons/" + url.PathEscape(ruleID) + "/enable"
	}
	return s.c.post(path, nil, nil)
}

// CronDeleteResult 删除定时规则的应答。规则攒下的、还没投递的任务会一并作废,CancelledPending 是作废的条数
// (已经投递出去与已经结束的不动——那些是规则还在的时候开始的)。
type CronDeleteResult struct {
	ID               string `json:"id"`
	Deleted          bool   `json:"deleted"`
	CancelledPending int    `json:"cancelled_pending"`
}

// Delete 删除定时规则(只要错误;行为不变)。
func (s *CronService) Delete(ruleID string) error {
	return s.c.delete("/api/crons/" + url.PathEscape(ruleID))
}

// DeleteWithResult 删除定时规则,连同应答(作废了几条排队任务在里面)。
func (s *CronService) DeleteWithResult(ruleID string) (*CronDeleteResult, error) {
	var res CronDeleteResult
	if err := s.c.deleteJSON("/api/crons/"+url.PathEscape(ruleID), &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// === Secret 管理 ===

// SecretService 凭据管理。
type SecretService struct{ c *Client }

// Secrets 返回 Secret 服务。
func (c *Client) Secrets() *SecretService { return &SecretService{c: c} }

// Put 存储凭据(TTL+一次性),返回 ref。
func (s *SecretService) Put(value string, ttlSec int, oneTime bool) (string, error) {
	body := map[string]any{"value": value, "ttl": ttlSec, "one_time": oneTime}
	var resp struct {
		Ref string `json:"ref"`
	}
	if err := s.c.post("/api/secrets", body, &resp); err != nil {
		return "", err
	}
	return resp.Ref, nil
}

// Get 拉取凭据值。
func (s *SecretService) Get(ref string) (string, error) {
	var resp struct {
		Value string `json:"value"`
	}
	if err := s.c.get("/api/secrets/"+url.PathEscape(ref), &resp); err != nil {
		return "", err
	}
	return resp.Value, nil
}

// Delete 删除凭据。
// 修前不看 HTTP 状态:被拒(403)、凭据不存在(404)都当成功返回。
func (s *SecretService) Delete(ref string) error {
	return s.c.delete("/api/secrets/" + url.PathEscape(ref))
}

// === 系统信息(AI Agent 最常用)===

// Sysinfo 获取远端系统体检(结构化 JSON:hostname / os / cpu / memTotal / memFree,各平台字段相同)。
// Windows 与平台未知的 Agent 走 PowerShell,其余走 sh——修前一律 PowerShell,Linux / macOS 的 Agent 直接被拒。
// 体检失败时错误带退出码与 stderr(修前只有一句「sysinfo 失败」)。
func (c *Client) Sysinfo(agentID string) (map[string]any, error) {
	taskType, payload := "powershell", taskPayload(map[string]string{"command": sysinfoPSCommand})
	if osName, ok := c.agentPlatform(context.Background(), agentID); ok && !strings.HasPrefix(osName, "windows") {
		taskType, payload = "script", taskPayload(map[string]string{"lang": "sh", "content": sysinfoShScript})
	}
	result, err := c.Tasks().Run(agentID, taskType, payload, 15)
	if err != nil {
		return nil, fmt.Errorf("sysinfo 失败: %w", err)
	}
	if result == nil {
		return nil, fmt.Errorf("sysinfo 失败: 没有结果")
	}
	if !result.Success {
		return nil, fmt.Errorf("sysinfo 失败: exit %d%s", result.ExitCode, remoteDetail(result))
	}
	if strings.TrimSpace(result.Stdout) == "" {
		return nil, fmt.Errorf("sysinfo 失败: 没有输出%s", remoteDetail(result))
	}
	var info map[string]any
	if json.Unmarshal([]byte(result.Stdout), &info) != nil || info == nil {
		return map[string]any{"raw": result.Stdout}, nil
	}
	return info, nil
}

// taskPayload 把任务载荷序列化成 JSON。这里的载荷都是普通的结构体 / map,不会失败;真失败了给个空对象,
// 让 Relay / Agent 去报错,而不是在这里 panic。
func taskPayload(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

// firstLine 取第一行(去掉首尾空白),超过 max 个字符截断加省略号;没有内容返回空串。
func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// remoteDetail 把远端的 stderr(没有就取 error)的第一行接在错误后面,给排错的人看;没有就返回空串。
func remoteDetail(r *proto.TaskResult) string {
	msg := firstLine(r.Stderr, 200)
	if msg == "" {
		msg = firstLine(r.Error, 200)
	}
	if msg == "" {
		return ""
	}
	return "; " + msg
}

// RunCommand 在指定 Agent 上执行命令并返回 stdout(快捷方式)。
// 任务类型按 Agent 的平台选:Windows 与平台未知的走 PowerShell,其余走 sh——命令要按目标 Agent 的
// shell 语法写。修前一律 powershell,Linux / macOS 的 Agent 没有 PowerShell 执行器,一律被拒。
// 失败时返回远端 stderr,错误里带上退出码与 stderr 的第一行(修前只有「exit 127: exit exit status 127」)。
func (c *Client) RunCommand(agentID, command string, timeout int) (string, error) {
	result, err := c.RunCommandFull(agentID, command, timeout)
	if err != nil {
		return "", err
	}
	if !result.Success {
		return result.Stderr, CommandFailureError(result)
	}
	return result.Stdout, nil
}

// CommandFailureError 把失败的任务结果变成错误:「exit <退出码>: <error>; <stderr 的第一句报错>」。
// stderr 先解掉 CLIXML 再取第一行:没升级的 Agent 回的 stderr 第一行是「#< CLIXML」,报错在后面的
// XML 里——照原样取,错误里只有这一行标记。交回去的结果本身不改(RunCommand 失败时返回的 stderr 还是原样)。
func CommandFailureError(result *proto.TaskResult) error {
	if result == nil {
		return fmt.Errorf("无结果")
	}
	msg := strings.TrimSpace(result.Error)
	if genericExitError.MatchString(msg) {
		msg = "" // Agent 对非零退出码的通用说明(「exit exit status 1」):和开头的「exit 1:」说的是同一件事
	}
	if line := firstLine(clixml.Filter(result.Stderr), 200); line != "" {
		if msg != "" {
			msg += "; "
		}
		msg += line
	}
	if msg == "" {
		msg = "远端没有输出"
	}
	return fmt.Errorf("exit %d: %s", result.ExitCode, msg)
}

// genericExitError 「exit exit status 1」这种只说了退出码的 error。
var genericExitError = regexp.MustCompile(`^exit (exit status )?-?\d+$`)

// RunCommandFull 和 RunCommand 是同一次调用,把整份任务结果交回去。
//
// RunCommand 成功时只回 stdout,stderr 整个丢掉——而 PowerShell 的非终止错误(写错的命令、找不到的
// 路径)不改变退出码,这类任务在它那里只剩后面的输出。要看 stderr 与退出码的调用方(MCP)用这个。
// err 只表示没拿到结果(投递失败、没等到);任务本身成不成看 result.Success。
func (c *Client) RunCommandFull(agentID, command string, timeout int) (*proto.TaskResult, error) {
	taskType, payload := c.shellJob(context.Background(), agentID, command)
	result, err := c.Tasks().Run(agentID, taskType, payload, timeout)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("无结果")
	}
	return result, nil
}

// === 工具发现(供 AI Agent 自动生成 tool 定义)===

// ToolInfo 工具描述(AI Agent 可读)。
type ToolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	Category    string `json:"category"`
}

// ListTools 获取可用工具清单(GET /api/tools)。
// AI Agent 用此发现 reins 的全部能力并生成 function calling tool 定义。
func (c *Client) ListTools() ([]ToolInfo, error) {
	var resp struct {
		Tools []ToolInfo `json:"tools"`
		Count int        `json:"count"`
	}
	if err := c.get("/api/tools", &resp); err != nil {
		return nil, err
	}
	return resp.Tools, nil
}

// === Agent 管理 ===

// RevokeAgent 撤销 Agent 证书。
func (s *AgentsService) Revoke(agentID string) error {
	body := map[string]string{"agent_id": agentID}
	return s.c.post("/api/agents/revoke", body, nil)
}

// EnrollToken 生成一次性注册令牌。
func (s *AgentsService) EnrollToken(agentID string) (string, error) {
	body := map[string]string{"agent_id": agentID}
	var resp struct {
		Token string `json:"token"`
	}
	if err := s.c.post("/api/enroll-token", body, &resp); err != nil {
		return "", err
	}
	return resp.Token, nil
}
