package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// captureStderr 同 captureStdout,抓的是 stderr(流式命令的横幅 / 结果摘要 / 取消提示都在这)。
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("创建管道失败: %v", err)
	}
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		b := make([]byte, 64*1024)
		var out strings.Builder
		for {
			n, rerr := r.Read(b)
			out.Write(b[:n])
			if rerr != nil {
				break
			}
		}
		r.Close()
		done <- out.String()
	}()
	fn()
	w.Close()
	os.Stderr = old
	return <-done
}

func sseLine(event string, v any) string {
	b, _ := json.Marshal(v)
	return "event: " + event + "\ndata: " + string(b) + "\n\n"
}

func sseProgress(taskID, step, msg string) string {
	return sseLine("task_progress", map[string]any{"agent_id": "a1", "data": map[string]any{
		"task_id": taskID, "step": step, "message": msg, "percent": 0,
	}})
}

func sseResult(v map[string]any) string {
	data := map[string]any{"task_id": v["task_id"], "success": v["success"], "exit_code": v["exit_code"], "error": v["error"], "stdout": v["stdout"], "stderr": v["stderr"], "duration_ms": v["duration"]}
	return sseLine("task_result", map[string]any{"agent_id": "a1", "data": data})
}

const sseSubmitted = "event: task_submitted\ndata: {\"task_id\":\"s1\"}\n\nevent: task_dispatched\ndata: {\"task_id\":\"s1\"}\n\n"

// TestTaskStreamPrintsStdoutRaw stdout 块原样打印(不加「[进度]」前缀、不另起一行),
// 结果块里不再重复已经完整打印过的 stdout。修前:每一块都被当成进度文案打成
// 「[进度] line-1 (0%)」,行被拆散,结果里再整段重复一遍。
func TestTaskStreamPrintsStdoutRaw(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted,
		sseProgress("s1", "stdout", "line-1\n"),
		sseProgress("s1", "stdout", "par"),
		sseProgress("s1", "stdout", "tial\n"),
		sseProgress("s1", "run", "安装中"),
		sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0, "duration_ms": 5, "stdout": "line-1\npartial\n"}))
	var err error
	out := captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date"}) })
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if strings.Count(out, "line-1\npartial\n") != 1 {
		t.Fatalf("stdout 应恰好包含一次完整的命令输出,实际 %q", out)
	}
	if strings.Contains(out, "[进度] line-1") || strings.Contains(out, "--- stdout ---") {
		t.Fatalf("已完整打印过的 stdout 不该再打成进度行或在结果里重复: %q", out)
	}
	if !strings.Contains(out, "[进度] 安装中 (0%)") || !strings.Contains(out, "成功: true") {
		t.Fatalf("其它 step 的进度行与结果摘要应保留: %q", out)
	}
}

// TestTaskStreamRepeatsStdoutWhenNotFullyStreamed 外送不完整(链路跟不上丢了块)时,
// 结果块照旧完整打印 stdout——只在逐字对得上时才省。
func TestTaskStreamRepeatsStdoutWhenNotFullyStreamed(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted,
		sseProgress("s1", "stdout", "line-1\n"),
		sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0, "stdout": "line-1\nline-2\n"}))
	var err error
	out := captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "x"}) })
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if !strings.Contains(out, "--- stdout ---") || strings.Count(out, "line-2\n") != 1 {
		t.Fatalf("外送不完整时结果块应完整打印 stdout: %q", out)
	}
}

// TestTaskStreamQuietSendsSummaryToStderr -q:stdout 只有命令输出(重定向时不再混进结果块),
// 结果摘要进 stderr。
func TestTaskStreamQuietSendsSummaryToStderr(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted,
		sseProgress("s1", "stdout", "a\n"),
		sseProgress("s1", "stdout", "b\n"),
		sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0, "stdout": "a\nb\n"}))
	var err error
	var out string
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "x", "-q"}) })
	})
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if out != "a\nb\n" {
		t.Fatalf("-q 下 stdout 应只有命令输出,实际 %q", out)
	}
	if !strings.Contains(stderr, "成功: true") {
		t.Fatalf("-q 下结果摘要应在 stderr,实际 %q", stderr)
	}
}

// TestTaskStreamBrokenStreamLeavesTaskRunning 断流(Relay 断开 / 网络抖动)不等于用户要中止:
// 命令可能正跑到一半,不能替他取消——退出码 3,提示稍后取结果。
func TestTaskStreamBrokenStreamLeavesTaskRunning(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted)
	var err error
	captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "x"}) })
	if code := exitCodeOf(err); code != exitTimeout {
		t.Fatalf("断流退出码应为 %d,实际 %d (%v)", exitTimeout, code, err)
	}
	if n := len(fr.requests("POST", "/api/tasks/cancel")); n != 0 {
		t.Fatalf("断流不应取消远端任务,实际发了 %d 次取消", n)
	}
}

// TestLogsTailStreamsLinesAndEndsAtTimeLimit `logs tail` 走流式端点、行一到就打印;
// 跟到时长上限被 Agent 结束算正常收尾(退出码 0),不发取消。
// 修前:一次性 POST /api/tasks 再每秒轮询,结果出来才整段打印——名为实时,从没实时过。
func TestLogsTailStreamsLinesAndEndsAtTimeLimit(t *testing.T) {
	withCacheDir(t)
	const log = "2026-12-21 ERROR boom\n2026-12-21 INFO ok\n"
	fr := sseRelay(t, sseLine("task_submitted", map[string]any{"task_id": "logs-1"}),
		sseProgress("logs-1", "stdout", "2026-12-21 ERROR boom\n"),
		sseProgress("logs-1", "stdout", "2026-12-21 INFO ok\n"),
		sseResult(map[string]any{"task_id": "logs-1", "success": false, "exit_code": 1, "error": "超时或取消", "stdout": log}))
	// 旧实现轮询 GET /api/tasks/{id}:也让它拿得到「结果」,好看出差别在哪
	fr.onPrefix("GET", "/api/tasks/", jsonHandler(http.StatusOK, `{"task":{"status":"completed"},"result":{"stdout":"batch-out","success":true}}`))
	var err error
	out := captureStdout(t, func() { err = logsTail(fr.cfg(), []string{"-a", "a1", `C:\logs\app.log`}) })
	if code := exitCodeOf(err); code != exitOK {
		t.Fatalf("跟到时长上限应正常结束(退出码 %d),实际 %d (%v)", exitOK, code, err)
	}
	if out != log {
		t.Fatalf("stdout 应只有日志行本身,实际 %q", out)
	}
	if n := len(fr.requests("POST", "/api/tasks/stream")); n != 1 {
		t.Fatalf("应走流式端点提交 1 次,实际 %d 次", n)
	}
	if n := len(fr.requests("POST", "/api/tasks/cancel")); n != 0 {
		t.Fatalf("正常收尾不应发取消,实际 %d 次", n)
	}
}

// TestLogsTailRequestShape 两种平台的远端命令:路径按各方言转义,--filter 不进远端命令
// (在 CLI 侧按行过滤,两个平台同一个正则方言)。
func TestLogsTailRequestShape(t *testing.T) {
	withCacheDir(t)
	cases := []struct {
		name    string
		os      string
		file    string
		typ     string
		command string // 应包含
	}{
		{"windows", "windows/amd64", `C:\logs\a'b.log`, "powershell", `Get-Content -LiteralPath 'C:\logs\a''b.log' -Tail 7 -Wait`},
		{"linux", "linux/amd64", "/tmp/x y.log", "script", "tail -n 7 -f -- '/tmp/x y.log'"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fr := sseRelay(t, sseSubmitted, sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0}))
			fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, `{"agents":[{"agent_id":"a1","os":"`+c.os+`"}]}`))
			var err error
			captureStdout(t, func() { err = logsTail(fr.cfg(), []string{"-a", "a1", c.file, "--lines", "7", "--filter", "ERROR"}) })
			if err != nil {
				t.Fatalf("logsTail: %v", err)
			}
			reqs := fr.requests("POST", "/api/tasks/stream")
			if len(reqs) != 1 {
				t.Fatalf("应提交 1 次,实际 %d", len(reqs))
			}
			var body struct {
				Type    string `json:"type"`
				AgentID string `json:"agent_id"`
				Timeout int    `json:"timeout"`
				Payload struct {
					Command string `json:"command"`
					Content string `json:"content"`
					Lang    string `json:"lang"`
				} `json:"payload"`
			}
			if err := reqs[0].json(&body); err != nil {
				t.Fatal(err)
			}
			script := body.Payload.Command + body.Payload.Content
			if body.Type != c.typ || body.AgentID != "a1" || body.Timeout != 300 {
				t.Fatalf("任务形状不对: type=%s agent=%s timeout=%d", body.Type, body.AgentID, body.Timeout)
			}
			if !strings.Contains(script, c.command) {
				t.Fatalf("远端命令不符:\n got=%q\nwant 含 %q", script, c.command)
			}
			if strings.Contains(script, "ERROR") || (c.typ == "script" && body.Payload.Lang != "sh") {
				t.Fatalf("过滤不该进远端命令;脚本语言不对: %q lang=%q", script, body.Payload.Lang)
			}
		})
	}
	// --timeout 可调
	fr := sseRelay(t, sseSubmitted, sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0}))
	captureStdout(t, func() { _ = logsTail(fr.cfg(), []string{"-a", "a1", "x.log", "--timeout", "42"}) })
	reqs := fr.requests("POST", "/api/tasks/stream")
	var body struct {
		Timeout int `json:"timeout"`
	}
	if len(reqs) != 1 || reqs[0].json(&body) != nil || body.Timeout != 42 {
		t.Fatalf("--timeout 42 应原样提交,实际 %+v", body)
	}
}

// TestLogsTailFilterIsClientSide `--filter` 在 CLI 侧按行过滤:块切在行中间也不漏不重。
func TestLogsTailFilterIsClientSide(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted,
		sseProgress("s1", "stdout", "2026 ERROR a\n"),
		sseProgress("s1", "stdout", "2026 IN"),
		sseProgress("s1", "stdout", "FO b\nx ER"),
		sseProgress("s1", "stdout", "ROR\n"),
		sseResult(map[string]any{"task_id": "s1", "success": false, "exit_code": 1, "error": "超时或取消"}))
	var err error
	out := captureStdout(t, func() { err = logsTail(fr.cfg(), []string{"-a", "a1", "app.log", "--filter", "ERROR"}) })
	if err != nil {
		t.Fatalf("logsTail: %v", err)
	}
	if out != "2026 ERROR a\nx ERROR\n" {
		t.Fatalf("应只打印匹配的完整行,实际 %q", out)
	}
}

// TestLogsTailRejectsBadArgs 数值参数与正则不对就报错,不带着默认值往下跑。
// 修前:--lines abc 被 Sscanf 静默吞掉按 50 执行;--filter 的正则错误到了远端才炸
// (或者更糟:不炸,只是一行都不出)。
func TestLogsTailRejectsBadArgs(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted, sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0}))
	for _, args := range [][]string{
		{"-a", "a1", "app.log", "--lines", "abc"},
		{"-a", "a1", "app.log", "--lines", "-5"},
		{"-a", "a1", "app.log", "--filter", "["},
		{"-a", "a1", "app.log", "--timeout", "0"},
		{"-a", "a1", "app.log", "--timeout", "x"},
		{"-a", "a1"},
	} {
		if err := logsTail(fr.cfg(), args); err == nil {
			t.Errorf("logsTail(%q) 应报错", args)
		}
	}
	if n := len(fr.requests("POST", "/api/tasks/stream")); n != 0 {
		t.Fatalf("参数不对就不该提交任务,实际提交 %d 次", n)
	}
}

// TestLogsTailFailureIsVisibleAndNonZero 文件不存在这类远端失败:stderr 的说明要让人看到,
// 退出码 2。修前:只打印 stdout,失败也退出码 0。
func TestLogsTailFailureIsVisibleAndNonZero(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted,
		sseResult(map[string]any{"task_id": "s1", "success": false, "exit_code": 1, "error": "exit status 1",
			"stderr": "Get-Content : Cannot find path 'C:\\nope.log' because it does not exist."}))
	var err error
	var stderr string
	captureStdout(t, func() {
		stderr = captureStderr(t, func() { err = logsTail(fr.cfg(), []string{"-a", "a1", `C:\nope.log`}) })
	})
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Fatalf("远端失败退出码应为 %d,实际 %d (%v)", exitTaskFail, code, err)
	}
	if !strings.Contains(stderr, "Cannot find path") {
		t.Fatalf("远端 stderr 应让人看到,实际 %q", stderr)
	}
}

// TestStreamInterruptCancelsRemoteTask Ctrl+C:任务还在 Agent 上跑,替用户取消(此前直接返回,
// 远端命令一直跑到超时);Ctrl+C 本身不算错误(退出码 0)。
func TestStreamInterruptCancelsRemoteTask(t *testing.T) {
	withCacheDir(t)
	fr := newFakeRelay(t)
	fr.on("POST", "/api/tasks/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: task_submitted\ndata: {}\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done() // 流一直开着,直到客户端断开
	})
	fr.on("POST", "/api/tasks/cancel", jsonHandler(http.StatusOK, `{"task_id":"s-int","status":"cancelled"}`))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	var err error
	stderr := captureStderr(t, func() {
		_, err = streamTaskCtx(ctx, fr.cfg(), proto.TaskRequest{TaskID: "s-int", AgentID: "a1", Type: "powershell", Timeout: 60}, streamOptions{rawStdout: true})
	})
	if err != nil {
		t.Fatalf("Ctrl+C 不应返回错误: %v", err)
	}
	if !strings.Contains(stderr, "已中止") {
		t.Errorf("应提示已中止,实际 stderr %q", stderr)
	}
	cancels := fr.requests("POST", "/api/tasks/cancel")
	var body struct {
		TaskID  string `json:"task_id"`
		AgentID string `json:"agent_id"`
		Reason  string `json:"reason"`
	}
	if len(cancels) != 1 || cancels[0].json(&body) != nil || body.TaskID != "s-int" || body.AgentID != "a1" {
		t.Fatalf("应取消刚才提交的任务,实际 %d 次取消 (%+v)", len(cancels), body)
	}
}

// TestStreamInterruptCancelFailureIsReported 取消请求失败(Relay 回 500)也照常退出,
// 但要说清楚任务可能还在跑、以及怎么手动取消。
func TestStreamInterruptCancelFailureIsReported(t *testing.T) {
	withCacheDir(t)
	fr := newFakeRelay(t)
	fr.on("POST", "/api/tasks/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: task_submitted\ndata: {}\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	fr.on("POST", "/api/tasks/cancel", jsonHandler(http.StatusInternalServerError, `{"error":"store 写入失败"}`))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	var err error
	stderr := captureStderr(t, func() {
		_, err = streamTaskCtx(ctx, fr.cfg(), proto.TaskRequest{TaskID: "s-int", AgentID: "a1", Type: "powershell", Timeout: 60}, streamOptions{})
	})
	if err != nil {
		t.Fatalf("Ctrl+C 不应返回错误: %v", err)
	}
	if !strings.Contains(stderr, "取消远端任务失败") || !strings.Contains(stderr, "store 写入失败") ||
		!strings.Contains(stderr, "reins task cancel s-int -a a1") {
		t.Fatalf("取消失败应说明原因与手动取消的办法,实际 stderr %q", stderr)
	}
}

// TestTaskStreamPartialLineThenSummary 最后一块 stdout 没有换行(提示符 / 进度条式输出):
// 结果块另起一行,不接在半行后面;外送完整时结果里仍不重复 stdout。
func TestTaskStreamPartialLineThenSummary(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted,
		sseProgress("s1", "stdout", "line\n"),
		sseProgress("s1", "stdout", "par"),
		sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0, "stdout": "line\npar"}))
	var err error
	out := captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "x"}) })
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if out != "line\npar\n\n=== 结果 ===\n成功: true  退出码: 0  耗时: 0ms\n" {
		t.Fatalf("半行之后应先换行再出结果块,且不重复 stdout,实际 %q", out)
	}
}

// TestTaskStreamCleansCLIXMLInLiveOutput PowerShell 把进度 / 报错序列化成 CLIXML 块放在 stdout,
// 块会切在几块里:实时打印不能打出半截 XML;进度对象丢掉,报错行还原(与结果里的清理同一套规则)。
func TestTaskStreamCleansCLIXMLInLiveOutput(t *testing.T) {
	withCacheDir(t)
	chunks := []string{"line-1\n", "#< CLIXML\r\n<Objs><Obj S=\"pro", "gress\" /></Obj><S S=\"Error\">something failed</S", "></Objs>\nafter\n"}
	lines := make([]string, 0, len(chunks)+2)
	lines = append(lines, sseSubmitted)
	for _, c := range chunks {
		lines = append(lines, sseProgress("s1", "stdout", c))
	}
	lines = append(lines, sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0, "stdout": strings.Join(chunks, "")}))
	fr := sseRelay(t, lines...)
	var err error
	out := captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "x"}) })
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if want := "line-1\nsomething failed\nafter\n\n=== 结果 ===\n成功: true  退出码: 0  耗时: 0ms\n"; out != want {
		t.Fatalf("实时输出里的 CLIXML 块应清理而不是原样打出:\n got=%q\nwant=%q", out, want)
	}
}

// TestTaskStreamFlushesUnclosedCLIXML 块没有收尾(进程被杀 / 输出被截断):已收到的报错行照样打出来。
func TestTaskStreamFlushesUnclosedCLIXML(t *testing.T) {
	withCacheDir(t)
	tail := "#< CLIXML\r\n<Objs><S S=\"Error\">tail-err"
	fr := sseRelay(t, sseSubmitted,
		sseProgress("s1", "stdout", "a\n"),
		sseProgress("s1", "stdout", tail),
		sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0, "stdout": "a\n" + tail}))
	var err error
	out := captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "x"}) })
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if want := "a\ntail-err\n\n=== 结果 ===\n成功: true  退出码: 0  耗时: 0ms\n"; out != want {
		t.Fatalf("没收尾的 CLIXML 块在结束时应还原出已收到的报错行:\n got=%q\nwant=%q", out, want)
	}
}

// TestTaskStreamNoEmptyStderrSection stderr 只有空白时不打「--- stderr ---」空段落。
func TestTaskStreamNoEmptyStderrSection(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted, sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0, "stdout": "ok", "stderr": "\r\n"}))
	var err error
	out := captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "x"}) })
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if strings.Contains(out, "--- stderr ---") || !strings.Contains(out, "ok") {
		t.Fatalf("空白 stderr 不该打出空段落: %q", out)
	}
}

// TestEndedByTimeLimit 「到时长上限被结束」的判定:新 Agent 如实报超时文案;旧版 Windows Agent
// 把超时记成 exit 1,只能按时间认——结果在时长上限前后才回来的失败才算。
func TestEndedByTimeLimit(t *testing.T) {
	ok := &proto.TaskResult{Success: true, ExitCode: 0}
	honest := &proto.TaskResult{Error: "超时或取消"}
	oldAgent := &proto.TaskResult{Error: "exit exit status 1", ExitCode: 1}
	cases := []struct {
		name    string
		r       *proto.TaskResult
		elapsed time.Duration
		want    bool
	}{
		{"成功不算", ok, time.Hour, false},
		{"如实报的超时", honest, time.Second, true},
		{"旧 Agent、刚好到上限", oldAgent, 299 * time.Second, true},
		{"旧 Agent、到上限", oldAgent, 300 * time.Second, true},
		{"旧 Agent、刚提交就失败(文件不存在)", oldAgent, 2 * time.Second, false},
		{"旧 Agent、中途自己失败", oldAgent, 100 * time.Second, false},
	}
	for _, c := range cases {
		if got := endedByTimeLimit(c.r, c.elapsed, 300); got != c.want {
			t.Errorf("%s: endedByTimeLimit = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestLogsTailBrokenStreamCancelsRemoteTask 跟随类任务没人看了就收掉:流在终态之前断开 → 发取消。
func TestLogsTailBrokenStreamCancelsRemoteTask(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t, sseSubmitted)
	fr.on("POST", "/api/tasks/cancel", jsonHandler(http.StatusOK, `{"task_id":"logs-x","status":"cancelled"}`))
	var err error
	captureStdout(t, func() { err = logsTail(fr.cfg(), []string{"-a", "a1", "app.log"}) })
	if code := exitCodeOf(err); code != exitTimeout {
		t.Fatalf("断流退出码应为 %d,实际 %d (%v)", exitTimeout, code, err)
	}
	cancels := fr.requests("POST", "/api/tasks/cancel")
	if len(cancels) != 1 {
		t.Fatalf("断流后应发 1 次取消,实际 %d", len(cancels))
	}
	var body struct {
		TaskID  string `json:"task_id"`
		AgentID string `json:"agent_id"`
	}
	if err := cancels[0].json(&body); err != nil || !strings.HasPrefix(body.TaskID, "logs-") || body.AgentID != "a1" {
		t.Fatalf("取消请求应指向刚才那个任务: %+v (%v)", body, err)
	}
}
