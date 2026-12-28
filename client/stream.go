// Package client — 流式任务执行(F3:实时输出,非轮询)。
//
// StreamExec 下发任务到 POST /api/tasks/stream,SSE 实时接收进度+结果。
// 适合长任务(monitor/build/deploy)或需要实时输出的场景。
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/V-T-V/reins/proto"
)

// StreamHandler 流式事件回调。
type StreamHandler func(event string, data json.RawMessage)

// 流式执行的终态错误。Result 为 nil 时用 errors.Is 区分原因。
var (
	// ErrStreamEnded 流在 task_result 之前结束(连接断开、服务端关闭),没有拿到结果。
	ErrStreamEnded = errors.New("stream 在收到结果前结束")
	// ErrStreamTimeout Relay 侧等待超时(任务可能仍在 Agent 上运行)。
	ErrStreamTimeout = errors.New("stream 等待超时,任务可能仍在运行")
	// ErrTaskQueued Agent 离线,任务已排队,这条流上不会再有输出。
	ErrTaskQueued = errors.New("agent 离线,任务已排队")
)

// StreamError 是 Relay 在流上回的 error 事件(投递失败等)。
type StreamError struct {
	Message string
}

func (e *StreamError) Error() string { return "stream: " + e.Message }

// maxSSELineBytes 单行上限:只防恶意 / 异常的 Relay 用无限长行把内存吃光。
// 截图 / 浏览器任务的结果(base64)有几百 KB 到几 MB,上限必须远大于此。
const maxSSELineBytes = 64 << 20

// StreamExec 流式执行任务(实时 SSE 推送进度+结果)。
//
// 用法:
//
//	c.StreamExec(ctx, taskReq, func(event string, data json.RawMessage) {
//	    var p struct {
//	        Step    string `json:"step"`
//	        Message string `json:"message"`
//	    }
//	    if event == "task_progress" && json.Unmarshal(data, &p) == nil && p.Step == proto.StepStdout {
//	        os.Stdout.WriteString(p.Message) // stdout 的一块原样字节(实时输出)
//	        return
//	    }
//	    if event == "task_progress" {
//	        fmt.Println("进度:", string(data))
//	    }
//	    if event == "task_result" {
//	        var r proto.TaskResult
//	        json.Unmarshal(data, &r)
//	        fmt.Println(r.Stdout)
//	    }
//	})
//
// 流以 task_result 结束时返回结果与 nil;以 error / timeout / task_queued 事件结束、或在
// 结果之前断开时返回 (nil, 具体错误);ctx 取消返回 ctx.Err()。
//
// task_progress 里 step 为 proto.StepStdout 的那一类是 stdout 的一块原样字节(powershell /
// script 任务在执行期间陆续到达,含换行、可能切在行中间),不是人类可读的进度文案——把进度
// 打给人看的调用方要认出它:要么原样输出,要么跳过。链路跟不上时块会丢最旧的,结果里的
// stdout 始终完整。
//
// 2026-12-17 重写读取循环。此前的实现有三个缺陷:
//   - 流在 task_result 之前结束时按字节读把 EOF 当成空行、又对空行无限继续,
//     StreamExec 以 100% CPU 空转永不返回——Agent 离线、投递失败、流超时都会走到这里;
//   - 单行超过 256KB 被硬截断,截断的 JSON 解码失败被吞掉,调用方拿到 stdout 为空的「结果」;
//   - 复用控制面客户端(60 秒整体超时,含读响应体),长任务的流在 60 秒处被自己掐断。
func (c *Client) StreamExec(ctx context.Context, task proto.TaskRequest, handler StreamHandler) (*proto.TaskResult, error) {
	body, err := json.Marshal(task)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/tasks/stream", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, fmt.Errorf("stream 连接失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("stream HTTP %d: %s", resp.StatusCode, string(snippet))
	}

	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	for {
		ev, err := readSSE2(reader)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return nil, ErrStreamEnded
			}
			return nil, fmt.Errorf("stream 读取失败: %w", err)
		}
		if handler != nil {
			handler(ev.event, ev.data)
		}
		switch ev.event {
		case proto.TypeTaskResult:
			var outer struct {
				Data json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(ev.data, &outer); err != nil {
				return nil, fmt.Errorf("stream 结果解码失败: %w", err)
			}
			var r proto.TaskResult
			if err := json.Unmarshal(outer.Data, &r); err != nil {
				return nil, fmt.Errorf("stream 结果解码失败: %w", err)
			}
			return &r, nil
		case "error":
			var e struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.data, &e)
			return nil, &StreamError{Message: e.Message}
		case "timeout":
			return nil, ErrStreamTimeout
		case "task_queued":
			return nil, ErrTaskQueued
		}
	}
}

// StreamCommand 快捷方式:流式执行命令。任务类型按 Agent 的平台选(Windows 与平台未知的走 PowerShell,
// 其余走 sh,同 RunCommand——修前一律 powershell,Linux / macOS 的 Agent 一律被拒)。
func (c *Client) StreamCommand(ctx context.Context, agentID, command string, timeout int, handler StreamHandler) (*proto.TaskResult, error) {
	taskType, payload := c.shellJob(ctx, agentID, command)
	task := proto.TaskRequest{
		TaskID:  newID("sdk-stream"),
		Type:    taskType,
		AgentID: agentID,
		Payload: payload,
		Timeout: timeout,
	}
	return c.StreamExec(ctx, task, handler)
}

// === SSE 解析 ===

type sseEvent2 struct {
	event string
	data  []byte
}

// readSSE2 从流里读出下一个完整事件(空行分隔;多行 data 以 \n 拼接;注释行与
// event / data 之外的字段忽略)。流结束且没有待发事件时返回 io.EOF;
// 流在半个事件上结束(没有收尾的空行)时先把这半个事件交出去。
func readSSE2(r *bufio.Reader) (*sseEvent2, error) {
	var (
		event   string
		dataBuf []byte
		pending bool
	)
	for {
		line, err := readSSELine(r)
		if trimmed := trimRightSpace(line); len(trimmed) == 0 {
			// 空行 = 事件边界
			if pending {
				return &sseEvent2{event: event, data: dataBuf}, nil
			}
		} else if line[0] != ':' { // 注释行(: keep-alive)忽略
			field, value, _ := bytes.Cut(trimmed, []byte(":"))
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:] // 规范:data: 后的一个空格不属于值
			}
			switch string(field) {
			case "event":
				event, pending = string(value), true
			case "data":
				if len(dataBuf) > 0 {
					dataBuf = append(dataBuf, '\n')
				}
				dataBuf = append(dataBuf, value...)
				pending = true
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if pending {
					return &sseEvent2{event: event, data: dataBuf}, nil
				}
				return nil, io.EOF
			}
			return nil, err
		}
	}
}

// readSSELine 读到换行为止(含文件结尾的最后一行),去掉行尾的 \r\n。
func readSSELine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadBytes('\n')
	for len(line) > 0 && (line[len(line)-1] == '\n' || line[len(line)-1] == '\r') {
		line = line[:len(line)-1]
	}
	if len(line) > maxSSELineBytes {
		return nil, fmt.Errorf("SSE 行超过上限 %d 字节", maxSSELineBytes)
	}
	return line, err
}

func trimRightSpace(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	return b
}
