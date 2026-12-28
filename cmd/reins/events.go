// CLI events 命令 — 实时事件流订阅(F1)。
//
// 订阅 Relay SSE 事件流,实时显示 agent 上线/离线、任务进度/结果、shell 输出。
// 类似 kubectl get events -f / docker events。
//
// 用法:
//
//	reins events                          # 订阅所有事件
//	reins events --filter task_result     # 只看任务结果
//	reins events --filter agent_online    # 只看 Agent 上线
//	reins events --json                   # JSON 输出(管道友好)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// parseEventsArgs 解析 events 的参数:--json / -j,--filter <类型> 或 --filter=<类型>。
// 文件头的用法写的是空格分隔的 `--filter task_result`;此前只认 `--filter=`,空格写法
// 被静默忽略——过滤不生效、全部事件照打(2026-12-17 复查发现)。
func parseEventsArgs(args []string) (filter string, jsonOut bool, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--json" || a == "-j":
			jsonOut = true
		case a == "--filter":
			if i+1 >= len(args) {
				return "", false, errors.New("--filter 需要一个事件类型,如 --filter task_result")
			}
			i++
			filter = args[i]
		case strings.HasPrefix(a, "--filter="):
			filter = strings.TrimPrefix(a, "--filter=")
		}
	}
	return filter, jsonOut, nil
}

// eventRecord 是 `events --json` 每行的形状(字段顺序即输出顺序)。
type eventRecord struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
	TS    string          `json:"ts"`
}

// marshalEvent 把一条事件编成一行 JSON。data 不是合法 JSON(空 / 纯文本)时按字符串输出——
// 此前用 Printf 把原始 data 直接拼进模板,空 data 会拼出 `"data":,ts` 这种坏 JSON。
func marshalEvent(ev *sseEvent, ts string) []byte {
	data := json.RawMessage(ev.data)
	if !json.Valid(data) {
		data, _ = json.Marshal(string(ev.data))
	}
	b, err := json.Marshal(eventRecord{ev.event, data, ts})
	if err != nil {
		// RawMessage 已保证合法,这里只是兜底
		b, _ = json.Marshal(eventRecord{ev.event, nil, ts})
	}
	return b
}

// shorten 返回 s 的前 n 个字节(不足 n 则原样)。只用于 ASCII 标识符(task_id 等):
// 任务 ID 由客户端自选,长度没有下限——此前直接切 [:12],短 ID 让 `reins events` panic。
func shorten(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// preview 返回 s 的前 n 个字符(按 rune 截断,不切断多字节字符),超长加省略号。
func preview(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// cmdEvents events 子命令入口。
func cmdEvents(cfg config, args []string) error {
	filter, jsonOut, err := parseEventsArgs(args)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	u := cfg.relay + "/api/events"
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	req.Header.Set("Accept", "text/event-stream")

	fmt.Fprintf(os.Stderr, "📡 实时事件流 (filter=%s, Ctrl+C 退出)\n\n", filter)

	resp, err := streamingClient.Do(req)
	if err != nil {
		return fmt.Errorf("SSE 连接失败: %w", err)
	}
	defer resp.Body.Close()

	scanner := newSSEScanner(resp.Body)
	for {
		ev, err := scanner.Next()
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
		// hello 事件跳过
		if ev.event == "hello" {
			continue
		}
		// 过滤
		if filter != "" && ev.event != filter {
			continue
		}
		// 输出。全局的 -o json 和这里的 --json 同义:修前 `-o json events` 照打彩色文字(在 stdout 上),
		// 2026-12-26 起文字走 stderr、每条事件一行 JSON。
		if jsonOut || jsonMode {
			fmt.Println(string(marshalEvent(ev, time.Now().Format(time.RFC3339))))
		} else {
			printEvent(ev.event, ev.data)
		}
	}
}

// printEvent 彩色打印事件。
func printEvent(event string, data []byte) {
	ts := time.Now().Format("15:04:05")
	// 解析外层结构
	var outer struct {
		AgentID string          `json:"agent_id"`
		Data    json.RawMessage `json:"data"`
	}
	json.Unmarshal(data, &outer)

	switch event {
	case "agent_online":
		var reg struct {
			Hostname string   `json:"hostname"`
			Caps     []string `json:"capabilities"`
		}
		json.Unmarshal(outer.Data, &reg)
		textf("%s 🟢 %s 上线 (%s)\n", ts, outer.AgentID, reg.Hostname)

	case "agent_offline":
		textf("%s 🔴 %s 离线\n", ts, outer.AgentID)

	case "task_progress":
		var p struct {
			TaskID  string `json:"task_id"`
			Step    string `json:"step"`
			Message string `json:"message"`
			Percent int    `json:"percent"`
		}
		json.Unmarshal(outer.Data, &p)
		textf("%s ⏳ [%s] %s %d%%\n", ts, shorten(p.TaskID, 12), p.Message, p.Percent)

	case "task_result":
		var r struct {
			TaskID  string `json:"task_id"`
			Success bool   `json:"success"`
			Stdout  string `json:"stdout"`
		}
		json.Unmarshal(outer.Data, &r)
		status := "✅"
		if !r.Success {
			status = "❌"
		}
		stdout := preview(r.Stdout, 200)
		textf("%s %s [%s] %s\n", ts, status, shorten(r.TaskID, 12), stdout)

	case "shell_output":
		textf("%s 💬 %s: shell 输出\n", ts, outer.AgentID)

	case "task_blocked":
		textf("%s 🚫 策略拦截: %s\n", ts, string(outer.Data))

	default:
		// 其他事件类型
		textf("%s 📋 %s: %s\n", ts, event, preview(string(data), 120))
	}
}
