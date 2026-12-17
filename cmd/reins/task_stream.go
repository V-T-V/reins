// CLI task stream 命令 — 流式任务输出(F2)。
//
// 下发任务并通过 SSE 实时接收 stdout/进度/结果,无需轮询。
// 类似 kubectl logs -f。
//
// 用法:
//
//	reins task stream -a <agent> -c "Get-Process | Sort CPU -Desc | Select -First 10"
//	reins task stream -a <agent> -c "ping -t 8.8.8.8" --timeout 60
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/V-T-V/reins/proto"
)

// taskStream 下发流式任务(POST /api/tasks/stream + SSE 实时输出)。
func taskStream(cfg config, args []string) error {
	fs := flag.NewFlagSet("task stream", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	agentID := fs.String("a", "", "目标 Agent ID(必填)")
	command := fs.String("c", "", "PowerShell 命令")
	timeout := fs.Int("timeout", 60, "超时秒数")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *agentID == "" || *command == "" {
		return fmt.Errorf("用法: reins task stream -a <agent> -c <command>")
	}

	taskID := "stream-" + fmt.Sprint(time.Now().UnixNano())
	payload, _ := json.Marshal(proto.PowerShellTask{Command: *command})

	// POST /api/tasks/stream(SSE 响应)。单目标变更命令:加载项目规则
	// (本地打印/缓存 ack)后携带 rules_ack(Agent 门禁校验)。
	body := proto.TaskRequest{
		TaskID:   taskID,
		Type:     "powershell",
		AgentID:  *agentID,
		Payload:  payload,
		Timeout:  *timeout,
		RulesAck: resolveRulesAck(*agentID, "", true),
	}
	bodyJSON, _ := json.Marshal(body)

	u := cfg.relay + "/api/tasks/stream"
	req, err := http.NewRequest("POST", u, bytes.NewReader(bodyJSON))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	req.Header.Set("Accept", "text/event-stream")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	req = req.WithContext(ctx)

	resp, err := streamingClient.Do(req)
	if err != nil {
		return fmt.Errorf("连接失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, readError(resp.Body))
	}

	fmt.Fprintf(os.Stderr, "📡 流式任务 (task=%s, Ctrl+C 中止)\n\n", taskID)

	scanner := newSSEScanner(resp.Body)
	for {
		ev, err := scanner.Next()
		if err != nil {
			// 流在 task_result 之前结束:此前静默按成功退出(退出码 0)。
			// Ctrl+C 中止不算错误;其它原因(Relay 断开 / 中途出错)任务可能仍在运行 → 退出码 3。
			if ctx.Err() != nil {
				return nil
			}
			return errWaitTimeout("流在收到结果前结束,任务可能仍在运行,可用 `reins task result " + taskID + "` 稍后查询")
		}
		if ctx.Err() != nil {
			return nil
		}
		switch ev.event {
		case "task_submitted":
			fmt.Fprintf(os.Stderr, "✅ 任务已提交\n")
		case "task_dispatched":
			fmt.Fprintf(os.Stderr, "📤 已投递到 Agent\n\n")
		case "task_progress":
			var outer struct {
				Data json.RawMessage `json:"data"`
			}
			json.Unmarshal(ev.data, &outer)
			var p proto.TaskProgress
			json.Unmarshal(outer.Data, &p)
			if p.Message != "" {
				fmt.Printf("[进度] %s (%d%%)\n", p.Message, p.Percent)
			}
		case "task_result":
			var outer struct {
				Data json.RawMessage `json:"data"`
			}
			json.Unmarshal(ev.data, &outer)
			var r proto.TaskResult
			json.Unmarshal(outer.Data, &r)
			fmt.Printf("\n=== 结果 ===\n")
			fmt.Printf("成功: %v  退出码: %d  耗时: %dms\n", r.Success, r.ExitCode, r.Duration)
			if r.Stdout != "" {
				fmt.Printf("--- stdout ---\n%s\n", filterCLIXML(r.Stdout))
			}
			if r.Stderr != "" {
				fmt.Printf("--- stderr ---\n%s\n", filterCLIXML(r.Stderr))
			}
			if r.Error != "" {
				fmt.Printf("错误: %s\n", r.Error)
			}
			// 退出码与 `task run` 同一套约定:任务失败 = 2(此前失败也退出码 0,脚本无从判断)
			if !r.Success {
				return errTaskFailed("任务执行失败")
			}
			return nil
		case "task_queued":
			// Agent 离线:任务已落盘排队,上线后执行。口径同 `task run` 的离线缓存分支。
			var q struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.data, &q)
			fmt.Fprintf(os.Stderr, "\n%s\n", q.Message)
			fmt.Fprintf(os.Stderr, "上线后自动投递,可用 `reins task result %s` 查询结果\n", taskID)
			return nil
		case "error":
			var e struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.data, &e)
			msg := e.Message
			if msg == "" {
				msg = string(ev.data)
			}
			return fmt.Errorf("错误: %s", msg)
		case "timeout":
			return errWaitTimeout("任务超时,可能仍在运行,可用 `reins task result " + taskID + "` 稍后查询")
		}
	}
}
