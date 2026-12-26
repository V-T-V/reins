// CLI task stream 命令 — 流式任务输出(F2)。
//
// 下发任务并通过 SSE 实时接收 stdout / 进度 / 结果,无需轮询。类似 kubectl logs -f。
//
// 用法:
//
//	reins task stream -a <agent> -c "Get-Process | Sort CPU -Desc | Select -First 10"
//	reins task stream -a <agent> -c "ping -t 8.8.8.8" --timeout 60
//	reins task stream -a <agent> -c "..." -q > out.txt    (stdout 只有命令输出)
//
// stdout 之所以实时,是执行器把收到的字节按块外送(task_progress, step=stdout,见 proto.StepStdout);
// 其它 step 的进度帧照旧打成「[进度] …」。`logs tail` 也走 streamTask。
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
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/V-T-V/reins/internal/clixml"
	"github.com/V-T-V/reins/proto"
)

// streamOptions streamTask 的打印与收尾方式(零值 = 原来的样子:进度行 + 结果块)。
type streamOptions struct {
	banner    string         // 开始前打到 stderr 的说明(空则不打)
	rawStdout bool           // step=stdout 的块原样写到 stdout;结果块里不再重复已完整打印过的 stdout
	lineMatch *regexp.Regexp // 非 nil 时只打印匹配的行(rawStdout 下按行过滤)
	quiet     bool           // 结果摘要打到 stderr(重定向 stdout 时只拿到命令输出)
	tailMode  bool           // 跟随类任务:到时长上限被结束算正常收尾;流在终态之前断开就取消远端任务
}

// taskStream 下发流式任务(POST /api/tasks/stream + SSE 实时输出)。
func taskStream(cfg config, args []string) error {
	fs := flag.NewFlagSet("task stream", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	agentID := fs.String("a", "", "目标 Agent ID(必填)")
	command := fs.String("c", "", "PowerShell 命令")
	timeout := fs.Int("timeout", 60, "超时秒数")
	quiet := fs.Bool("q", false, "结果摘要打到 stderr(stdout 只有命令输出)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *agentID == "" || *command == "" {
		return fmt.Errorf("用法: reins task stream -a <agent> -c <command>")
	}

	taskID := "stream-" + fmt.Sprint(uniqueNano())
	payload, _ := json.Marshal(proto.PowerShellTask{Command: *command})

	// POST /api/tasks/stream(SSE 响应)。单目标变更命令:加载项目规则
	// (本地打印/缓存 ack)后携带 rules_ack(Agent 门禁校验)。
	body := proto.TaskRequest{
		TaskID:   taskID,
		Type:     proto.TaskPowerShell,
		AgentID:  *agentID,
		Payload:  payload,
		Timeout:  *timeout,
		RulesAck: resolveRulesAck(*agentID, "", true),
	}
	_, err := streamTask(cfg, body, streamOptions{
		banner:    fmt.Sprintf("📡 流式任务 (task=%s, Ctrl+C 中止)\n", taskID),
		rawStdout: true,
		quiet:     *quiet,
	})
	return err
}

// streamTask 提交一个任务并消费它的 SSE 流,按 opt 打印。返回最终结果(没有拿到结果时为 nil)。
//
// 退出码与 `task run` 同一套约定:任务失败 = 2;流在 task_result 之前结束 = 3(任务可能仍在运行,
// 稍后可用 `reins task result <id>` 查询);排队(离线)按成功提交算。
//
// Ctrl+C 中止:任务还在 Agent 上跑,替用户取消。
// 流自己断了(Relay 重启、网络抖动)不算用户要中止——命令可能正跑到一半,不取消;
// 只有 tailMode(没人看了就没有意义的跟随类任务)例外,收掉。
func streamTask(cfg config, body proto.TaskRequest, opt streamOptions) (*proto.TaskResult, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return streamTaskCtx(ctx, cfg, body, opt)
}

func streamTaskCtx(ctx context.Context, cfg config, body proto.TaskRequest, opt streamOptions) (*proto.TaskResult, error) {
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", cfg.relay+"/api/tasks/stream", bytes.NewReader(bodyJSON))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := streamingClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil // 还没提交出去就 Ctrl+C
		}
		return nil, fmt.Errorf("连接失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, readError(resp.Body))
	}
	started := time.Now()

	p := &streamPrinter{summary: os.Stdout, match: opt.lineMatch}
	if opt.quiet || jsonMode {
		// JSON 模式同 -q:stdout 只有命令的输出本身,结果摘要走 stderr(第五轮第三十二批——
		// 修前 `-o json` 下摘要块接在命令输出后面,混在同一个流里)
		p.summary = os.Stderr
	}
	if opt.banner != "" {
		fmt.Fprint(os.Stderr, opt.banner)
	}
	hint := fmt.Sprintf("可用 `reins task result %s` 稍后查询", body.TaskID)

	scanner := newSSEScanner(resp.Body)
	for {
		ev, readErr := scanner.Next()
		if readErr == nil && ctx.Err() != nil {
			readErr = ctx.Err() // Ctrl+C 与断流走同一个出口
		}
		if readErr != nil {
			if ctx.Err() != nil {
				p.note("🛑 已中止")
				if cerr := cancelRemoteTask(cfg, body, "cli interrupted"); cerr != nil {
					p.note("⚠ 取消远端任务失败: %v(任务可能仍在运行,可用 `reins task cancel %s -a %s`)", cerr, body.TaskID, body.AgentID)
				}
				return nil, nil
			}
			if opt.tailMode {
				if cerr := cancelRemoteTask(cfg, body, "stream closed"); cerr != nil {
					p.note("⚠ 取消远端任务失败: %v", cerr)
				}
			}
			return nil, errWaitTimeout("流在收到结果前结束,任务可能仍在运行," + hint)
		}
		switch ev.event {
		case "task_submitted":
			if !opt.quiet {
				fmt.Fprintln(os.Stderr, "✅ 任务已提交")
			}
		case "task_dispatched":
			if !opt.quiet {
				fmt.Fprintf(os.Stderr, "📤 已投递到 Agent\n\n")
			}
		case "task_progress":
			var outer struct {
				Data json.RawMessage `json:"data"`
			}
			if json.Unmarshal(ev.data, &outer) != nil {
				continue
			}
			var prog proto.TaskProgress
			if json.Unmarshal(outer.Data, &prog) != nil {
				continue // Relay 只推本任务的事件(按 task_id + 上报 Agent 过滤),这里不再比对
			}
			if opt.rawStdout && prog.Step == proto.StepStdout {
				p.stdoutChunk(prog.Message)
			} else if prog.Message != "" {
				p.stdoutLine(fmt.Sprintf("[进度] %s (%d%%)\n", prog.Message, prog.Percent))
			}
		case "task_result":
			var r proto.TaskResult
			if err := decodeStreamResult(ev.data, &r); err != nil {
				return nil, err
			}
			if opt.tailMode && !r.Success && endedByTimeLimit(&r, time.Since(started), body.Timeout) {
				p.note("⏱ 已跟踪 %d 秒(时长上限,--timeout 可调),停止跟踪", body.Timeout)
				return &r, nil // 跟到时长上限被 Agent 结束:这就是正常收尾
			}
			p.result(&r, opt.rawStdout && p.streamed.String() == r.Stdout)
			if !r.Success {
				return &r, errTaskFailed("任务执行失败")
			}
			return &r, nil
		case "task_queued":
			// Agent 离线:任务已落盘排队,上线后执行。口径同 `task run` 的离线缓存分支。
			var q struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.data, &q)
			p.note("%s", q.Message)
			p.note("上线后自动投递,可用 `reins task result %s` 查询结果", body.TaskID)
			return nil, nil
		case "error":
			var e struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.data, &e)
			msg := e.Message
			if msg == "" {
				msg = string(ev.data)
			}
			return nil, fmt.Errorf("错误: %s", msg)
		case "timeout":
			if opt.tailMode {
				p.note("⏱ 已跟踪 %d 秒(时长上限,--timeout 可调),停止跟踪", body.Timeout)
				return nil, nil
			}
			return nil, errWaitTimeout("任务超时,可能仍在运行," + hint)
		}
	}
}

// decodeStreamResult 解 task_result 事件({data: {...}})。
func decodeStreamResult(raw []byte, r *proto.TaskResult) error {
	var outer struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return fmt.Errorf("结果事件解码失败: %w", err)
	}
	if err := json.Unmarshal(outer.Data, r); err != nil {
		return fmt.Errorf("结果事件解码失败: %w", err)
	}
	return nil
}

// endedByTimeLimit 结果是不是「跑到了时长上限被 Agent 结束」:看结果里的超时文案,或者
// 结果恰好在时长上限前后才回来。后者是给旧版 Agent 留的——它们在 Windows 上把超时记成
// 「exit exit status 1」(本版 Agent 起才如实报告)。
func endedByTimeLimit(r *proto.TaskResult, elapsed time.Duration, timeoutSec int) bool {
	if r.Success {
		return false
	}
	return r.Error == "超时或取消" || elapsed >= time.Duration(timeoutSec)*time.Second-2*time.Second
}

// cancelRemoteTask best-effort 取消远端任务。5 秒上限:这是收尾动作,不该让 Ctrl+C 之后
// 再等控制面默认的 60 秒。
func cancelRemoteTask(cfg config, body proto.TaskRequest, reason string) error {
	payload, _ := json.Marshal(map[string]string{"task_id": body.TaskID, "agent_id": body.AgentID, "reason": reason})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", cfg.relay+"/api/tasks/cancel", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	resp, err := controlClient.Do(req)
	if err != nil {
		return fmt.Errorf("POST /api/tasks/cancel 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("/api/tasks/cancel: %s", readError(resp.Body))
	}
	return nil
}

// streamPrinter 把流上的内容打到终端。
//
// stdout 的最后一块没以换行结尾时(残片 / 进度条式的输出),下一次往 stdout 或 stderr 写
// 东西之前先补一个换行——横幅、结果块不至于接在半行后面。
type streamPrinter struct {
	summary  *os.File       // 结果摘要的去处
	match    *regexp.Regexp // 非 nil:只打印匹配的行
	line     strings.Builder
	clixml   strings.Builder // 收到一半的 PowerShell CLIXML 块(攒到收尾再清理)
	midLine  bool
	streamed strings.Builder // 收到的 stdout 块原样记下(与结果比对,决定结果里还要不要重复)
}

// stdoutChunk 处理一块 stdout(step=proto.StepStdout):原样写,或按行过滤后写。
func (p *streamPrinter) stdoutChunk(chunk string) {
	p.streamed.WriteString(chunk)
	if p.match == nil {
		p.raw(chunk)
		return
	}
	text := p.line.String() + chunk
	p.line.Reset()
	for {
		i := strings.IndexByte(text, '\n')
		if i < 0 {
			break
		}
		if line := text[:i+1]; p.match.MatchString(line) {
			p.raw(line)
		}
		text = text[i+1:]
	}
	p.line.WriteString(text)
}

// raw 原样写到 stdout。PowerShell 的 CLIXML 块(进度 / 报错的序列化,结果里由 filterCLIXML
// 清理)攒到块收尾再写:块会切在几块 stdout 中间,边到边打会打出半截 XML。
func (p *streamPrinter) raw(s string) {
	if s == "" {
		return
	}
	if p.clixml.Len() > 0 {
		p.clixml.WriteString(s)
		if !strings.Contains(s, "</Objs>") {
			return
		}
		s = filterCLIXML(p.clixml.String())
		p.clixml.Reset()
	}
	for {
		i := strings.Index(s, clixml.Header)
		if i < 0 {
			break
		}
		p.write(s[:i])
		p.clixml.WriteString(s[i:])
		if !strings.Contains(s[i:], "</Objs>") {
			return
		}
		s = filterCLIXML(s[i:])
		p.clixml.Reset()
	}
	p.write(s)
}

// write 真正往 stdout 写,并记下最后一块有没有以换行结尾。
func (p *streamPrinter) write(s string) {
	if s == "" {
		return
	}
	_, _ = os.Stdout.WriteString(s)
	p.midLine = !strings.HasSuffix(s, "\n")
}

// stdoutLine 往 stdout 写一整行(进度行):先把上一块留下的半行收掉。JSON 模式下进度行走 stderr。
func (p *streamPrinter) stdoutLine(s string) {
	if jsonMode {
		p.endPartial()
		fmt.Fprint(os.Stderr, s)
		return
	}
	p.endPartial()
	_, _ = os.Stdout.WriteString(s)
}

// note 提示信息打到 stderr:同样先收掉 stdout 的半行。
func (p *streamPrinter) note(format string, a ...any) {
	p.endPartial()
	fmt.Fprintf(os.Stderr, format+"\n", a...)
}

// endPartial 先把没收到一半的 CLIXML 块清理掉(进程结束 / 输出被截断时块没有收尾,已收到的
// 报错行照样还原);过滤模式下把最后一行(没有换行结尾的)也过一遍;再把 stdout 的半行收掉。
func (p *streamPrinter) endPartial() {
	if p.clixml.Len() > 0 {
		text := filterCLIXML(p.clixml.String())
		p.clixml.Reset()
		p.write(text)
	}
	if p.match != nil && p.line.Len() > 0 {
		tail := p.line.String()
		p.line.Reset()
		if p.match.MatchString(tail) {
			p.raw(tail)
		}
	}
	if p.midLine {
		_, _ = os.Stdout.WriteString("\n")
		p.midLine = false
	}
}

// result 打印结果块。fullyStreamed:stdout 已经一块不落地原样打印过,不再重复。
func (p *streamPrinter) result(r *proto.TaskResult, fullyStreamed bool) {
	p.endPartial()
	w := p.summary
	fmt.Fprintf(w, "\n=== 结果 ===\n")
	fmt.Fprintf(w, "成功: %v  退出码: %d  耗时: %dms\n", r.Success, r.ExitCode, r.Duration)
	if !fullyStreamed && r.Stdout != "" {
		fmt.Fprintf(w, "--- stdout ---\n%s\n", filterCLIXML(r.Stdout))
	}
	if stderr := filterCLIXML(r.Stderr); stderr != "" {
		fmt.Fprintf(w, "--- stderr ---\n%s\n", stderr)
	}
	if r.Error != "" {
		fmt.Fprintf(w, "错误: %s\n", r.Error)
	}
}
