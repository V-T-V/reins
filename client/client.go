// Package client 提供 reins Relay API 的 Go SDK(L3 神级提升)。
//
// 第三方程序(运维平台/CMDB/监控系统)可直接 import 调用,无需手抄 HTTP。
//
// 用法:
//
//	c := client.New("http://relay:7780", "your-token")
//	agents, _ := c.Agents.List()
//	result, _ := c.Tasks.Run("agent-1", "powershell", `{"command":"Get-Date"}`)
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/V-T-V/reins/proto"
)

// Client reins Relay API 客户端。
type Client struct {
	baseURL string
	token   string
	// http 控制面(60 秒整体超时);stream 流式请求(SSE 长连接,只受调用方 ctx 约束)。
	// 两者共用一个连接池。
	http   *http.Client
	stream *http.Client
}

// New 构造客户端。
func New(baseURL, token string) *Client {
	transport := &http.Transport{
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 5,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		baseURL: baseURL,
		token:   token,
		http: &http.Client{
			Timeout:   60 * time.Second,
			Transport: transport,
		},
		stream: &http.Client{Transport: transport},
	}
}

// === Agents API ===

// AgentsService Agent 相关操作。
type AgentsService struct{ c *Client }

// Agents 返回 Agents 服务。
func (c *Client) Agents() *AgentsService { return &AgentsService{c: c} }

// List 列出在线 Agent。
func (s *AgentsService) List() ([]proto.Register, error) {
	return s.listCtx(context.Background())
}

// listCtx 同 List,受 ctx 约束。
func (s *AgentsService) listCtx(ctx context.Context) ([]proto.Register, error) {
	var resp struct {
		Agents []proto.Register `json:"agents"`
		Count  int              `json:"count"`
	}
	if err := s.c.getCtx(ctx, "/api/agents", &resp); err != nil {
		return nil, err
	}
	return resp.Agents, nil
}

// === Tasks API ===

// TasksService 任务相关操作。
type TasksService struct{ c *Client }

// Tasks 返回 Tasks 服务。
func (c *Client) Tasks() *TasksService { return &TasksService{c: c} }

// Run 下发任务并等待结果。
//
// 到了终态就返回:completed / failed 带结果(failed 的结果 Success 为 false,调用方要看 result.Success);
// cancelled 是错误「任务已取消」——修前取消不算终态,要等超时窗口走完才报「任务超时」;
// 终态却没有结果也是错误——修前返回 (nil, nil),调用方拿到的是「成功但没有结果」(MCP 那头显示 null)。
// 任务 ID 带递增序号:修前只用纳秒戳,Windows 上并发下发会撞号(200 个里只有 12 个不同),Relay 回 409。
func (s *TasksService) Run(agentID, taskType string, payload json.RawMessage, timeout int) (*proto.TaskResult, error) {
	taskID := newID("sdk")
	body := proto.TaskRequest{
		TaskID:  taskID,
		Type:    taskType,
		AgentID: agentID,
		Payload: payload,
		Timeout: timeout,
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := s.c.post("/api/tasks", body, &resp); err != nil {
		return nil, err
	}
	// 轮询等结果
	deadline := time.Now().Add(time.Duration(timeout+10) * time.Second)
	for time.Now().Before(deadline) {
		var r struct {
			Task *struct {
				Status string `json:"status"`
			} `json:"task"`
			Result *proto.TaskResult `json:"result"`
		}
		if err := s.c.get("/api/tasks/"+url.PathEscape(taskID), &r); err == nil && r.Task != nil {
			switch r.Task.Status {
			case proto.StatusCompleted:
				if r.Result == nil {
					return nil, fmt.Errorf("任务已结束但没有结果: %s", taskID)
				}
				return r.Result, nil
			case proto.StatusFailed:
				if r.Result == nil {
					return nil, fmt.Errorf("任务失败(Relay 没有返回结果): %s", taskID)
				}
				return r.Result, nil
			case proto.StatusCancelled:
				return nil, fmt.Errorf("任务已取消: %s", taskID)
			}
		}
		time.Sleep(time.Second)
	}
	return nil, fmt.Errorf("任务超时: %s", taskID)
}

// === File API ===

// FileService 文件传输。
type FileService struct{ c *Client }

// Files 返回 Files 服务。
func (c *Client) Files() *FileService { return &FileService{c: c} }

// === 底层 HTTP ===

func (c *Client) get(path string, v any) error {
	return c.getCtx(context.Background(), path, v)
}

func (c *Client) getCtx(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+path, nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { drainBody(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return statusError("GET", path, resp)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func (c *Client) post(path string, body any, v any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", c.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { drainBody(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return statusError("POST", path, resp)
	}
	if v != nil {
		return json.NewDecoder(resp.Body).Decode(v)
	}
	return nil
}

// delete 发 DELETE 请求;Relay 拒绝 / 找不到时返回带原因的错误。
func (c *Client) delete(path string) error {
	return c.deleteJSON(path, nil)
}

// deleteJSON 与 delete 相同,只是不丢掉应答体:v 非空时解进 v
// (2026-12-27 第五轮第四十二批:删定时规则的应答里带着「一并作废了几条排队任务」,只回 error 的话调用方拿不到)。
func (c *Client) deleteJSON(path string, v any) error {
	req, err := http.NewRequest("DELETE", c.baseURL+path, nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { drainBody(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return statusError("DELETE", path, resp)
	}
	if v != nil {
		return json.NewDecoder(resp.Body).Decode(v)
	}
	return nil
}

// === Status ===

// Status Relay 状态摘要。
type Status struct {
	Relay   string `json:"relay"`
	Store   string `json:"store"`
	Agents  int    `json:"agents"`
	UptimeS int    `json:"uptime_s"`
}

// GetStatus 获取 Relay 状态(免 token)。
func (c *Client) GetStatus() (*Status, error) {
	var s Status
	if err := c.get("/healthz", &s); err != nil {
		return nil, err
	}
	return &s, nil
}
