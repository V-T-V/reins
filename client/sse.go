// Package client — SSE 事件流订阅(O4:替代轮询,实时接收事件)。
//
// 让 AI Agent / CLI 实时订阅 Relay 事件(agent 上线/任务进度/结果/输出)。
// 内部用 net/http 长连接 + 手写 SSE 解析,零依赖。
package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/V-T-V/reins/proto"
)

// Event SSE 事件。
type Event struct {
	Type string          // event: 后的值(如 task_progress / task_result / agent_online)
	Data json.RawMessage // data: 后的 JSON
}

// EventHandler 事件回调。
type EventHandler func(event Event)

// SubscribeEvents 订阅 SSE 事件流(阻塞直到 ctx 取消或连接断开)。
//
// 用法:
//
//	c := client.New("http://relay:7780", "token")
//	c.SubscribeEvents(ctx, func(ev client.Event) {
//	    if ev.Type == "task_result" {
//	        var result proto.TaskResult
//	        json.Unmarshal(ev.Data, &result)
//	        fmt.Println(result.Stdout)
//	    }
//	})
//
// 返回值:服务端把流关了返回 nil;ctx 取消返回 ctx 的错误(errors.Is 认得出);别的读取错误原样带上。
// 解析用 StreamExec 同一个解析器(单行上限 64MB)。修前用 bufio.Scanner,默认单行上限 256KB——
// task_result 事件带着整段 stdout,超过就「token too long」,整条流悄悄断掉、事件丢了;
// 取消时返回的也是网络层的读取错误而不是 ctx 的错误。
func (c *Client) SubscribeEvents(ctx context.Context, handler EventHandler) error {
	u := c.baseURL + "/api/events"
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "text/event-stream")
	// 用无超时的 client(流式)
	streamClient := &http.Client{Transport: c.http.Transport}
	resp, err := streamClient.Do(req)
	if err != nil {
		return fmt.Errorf("SSE 连接失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("SSE: %w", statusError("GET", "/api/events", resp))
	}

	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	for {
		ev, err := readSSE2(reader)
		if ev != nil && len(ev.data) > 0 {
			handler(Event{Type: ev.event, Data: json.RawMessage(ev.data)})
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("SSE 读取失败: %w", err)
		}
	}
}

// SubscribeTaskResult 订阅指定 task 的结果(阻塞直到拿到 task_result、事件流结束或超时)。
//
// 用法:
//
//	result, err := c.SubscribeTaskResult(ctx, "task-123", 60*time.Second)
func (c *Client) SubscribeTaskResult(ctx context.Context, taskID string, timeout <-chan time.Time) (*proto.TaskResult, error) {
	resultCh := make(chan *proto.TaskResult, 1)
	errCh := make(chan error, 1)

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		got := false
		err := c.SubscribeEvents(subCtx, func(ev Event) {
			if ev.Type != "task_result" {
				return
			}
			var outer struct {
				Data json.RawMessage `json:"data"`
			}
			if json.Unmarshal(ev.Data, &outer) != nil {
				return
			}
			var tr struct {
				TaskID string `json:"task_id"`
			}
			json.Unmarshal(outer.Data, &tr)
			if tr.TaskID != taskID {
				return
			}
			var result proto.TaskResult
			json.Unmarshal(outer.Data, &result)
			got = true
			resultCh <- &result
			cancel()
		})
		// 订阅一结束(出错、被服务端关掉、ctx 取消)就叫醒等结果的人。修前只有出错才报:流被服务端
		// 正常关掉时什么也不报,调用方干等到超时才发现根本没结果。
		switch {
		case got:
			return
		case err == nil:
			err = fmt.Errorf("事件流结束: 没等到任务 %s 的结果", taskID)
		case errors.Is(err, context.Canceled) && ctx.Err() != nil:
			err = ctx.Err()
		}
		errCh <- err
	}()

	select {
	case result := <-resultCh:
		return result, nil
	case err := <-errCh:
		return nil, err
	case <-timeout:
		return nil, fmt.Errorf("等待 task_result 超时")
	}
}
