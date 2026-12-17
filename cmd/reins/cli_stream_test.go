package main

import (
	"net/http"
	"strings"
	"testing"
)

// sseRelay 起一个对 POST /api/tasks/stream 回给定 SSE 行后关闭的假 Relay。
func sseRelay(t *testing.T, lines ...string) *fakeRelay {
	t.Helper()
	fr := newFakeRelay(t)
	fr.on("POST", "/api/tasks/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, l := range lines {
			_, _ = w.Write([]byte(l))
		}
		w.(http.Flusher).Flush()
	})
	return fr
}

// TestTaskStreamExitCodes `reins task stream` 的退出码与 `task run` 同一套约定:
// 2 = 任务失败,3 = 等待未完成(超时 / 流中断,任务可能仍在运行),排队(离线)按 task run 的
// 口径算成功提交。修前:任务失败也退出码 0;error 事件原样打印 JSON;流被掐断静默退出码 0。
func TestTaskStreamExitCodes(t *testing.T) {
	withCacheDir(t)
	submitted := "event: task_submitted\ndata: {\"task_id\":\"s1\",\"type\":\"powershell\"}\n\n" +
		"event: task_dispatched\ndata: {\"task_id\":\"s1\"}\n\n"
	result := func(ok bool) string {
		s := "false"
		if ok {
			s = "true"
		}
		return "event: task_result\ndata: {\"agent_id\":\"a1\",\"data\":{\"task_id\":\"s1\",\"success\":" + s + ",\"exit_code\":0,\"stdout\":\"stream-out\"}}\n\n"
	}
	cases := []struct {
		name  string
		lines []string
		code  int
		out   string // stdout 必含
	}{
		{"成功", []string{submitted, "event: task_progress\ndata: {\"agent_id\":\"a1\",\"data\":{\"task_id\":\"s1\",\"step\":\"s\",\"message\":\"half\",\"percent\":50}}\n\n", result(true)}, exitOK, "stream-out"},
		{"任务失败", []string{submitted, result(false)}, exitTaskFail, "成功: false"},
		{"离线排队", []string{"event: task_submitted\ndata: {}\n\n", "event: task_queued\ndata: {\"task_id\":\"s1\",\"message\":\"agent 离线,任务已缓存待投递\"}\n\n"}, exitOK, ""},
		{"Relay 流超时", []string{submitted, "event: timeout\ndata: {\"task_id\":\"s1\"}\n\n"}, exitTimeout, ""},
		{"投递失败", []string{submitted, "event: error\ndata: {\"task_id\":\"s1\",\"message\":\"投递失败: 写入超时\"}\n\n"}, exitGeneric, ""},
		{"流在结果前被掐断", []string{submitted}, exitTimeout, ""},
		{"空流", nil, exitTimeout, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fr := sseRelay(t, c.lines...)
			var err error
			var out string
			out = captureStdout(t, func() {
				err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date"})
			})
			reqs := fr.requests("POST", "/api/tasks/stream")
			if len(reqs) != 1 {
				t.Fatalf("应恰好提交 1 次,实际 %d", len(reqs))
			}
			posted := string(reqs[0].Body)
			if code := exitCodeOf(err); code != c.code {
				t.Errorf("退出码应为 %d,实际 %d (%v)", c.code, code, err)
			}
			if c.out != "" && !strings.Contains(out, c.out) {
				t.Errorf("stdout 应含 %q,实际 %q", c.out, out)
			}
			if !strings.Contains(posted, `"type":"powershell"`) || !strings.Contains(posted, `"command":"Get-Date"`) || !strings.Contains(posted, `"timeout":60`) {
				t.Errorf("提交体不符: %s", posted)
			}
		})
	}
}

func TestTaskStreamProgressAndMessages(t *testing.T) {
	withCacheDir(t)
	fr := sseRelay(t,
		"event: task_submitted\ndata: {}\n\n",
		"event: task_dispatched\ndata: {}\n\n",
		"event: task_progress\ndata: {\"agent_id\":\"a1\",\"data\":{\"task_id\":\"s1\",\"step\":\"run\",\"message\":\"安装中\",\"percent\":50}}\n\n",
		"event: task_progress\ndata: {\"agent_id\":\"a1\",\"data\":{\"task_id\":\"s1\",\"step\":\"run\",\"percent\":80}}\n\n",
		"event: task_result\ndata: {\"agent_id\":\"a1\",\"data\":{\"task_id\":\"s1\",\"success\":true,\"exit_code\":0,\"duration_ms\":7,\"stdout\":\"ok\"}}\n\n")
	var err error
	out := captureStdout(t, func() {
		err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date"})
	})
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if !strings.Contains(out, "[进度] 安装中 (50%)") || strings.Contains(out, "[进度]  (80%)") {
		t.Errorf("应只打印带 message 的进度行,实际 %q", out)
	}
	if !strings.Contains(out, "成功: true  退出码: 0  耗时: 7ms") || !strings.Contains(out, "ok") {
		t.Errorf("结果块不符: %q", out)
	}
}

func TestTaskStreamHTTPErrors(t *testing.T) {
	withCacheDir(t)
	fr := newFakeRelay(t)
	fr.on("POST", "/api/tasks/stream", jsonHandler(http.StatusForbidden, `{"error":"策略拦截: Format-Volume"}`))
	err := taskStream(fr.cfg(), []string{"-a", "a1", "-c", "Format-Volume"})
	if exitCodeOf(err) != exitGeneric || !strings.Contains(err.Error(), "策略拦截: Format-Volume") {
		t.Errorf("HTTP 403 应带 Relay 错误体,实际 %d (%v)", exitCodeOf(err), err)
	}
	for _, args := range [][]string{{"-c", "x"}, {"-a", "a1"}} {
		if err := taskStream(fr.cfg(), args); err == nil {
			t.Errorf("taskStream(%q) 缺必填参数应报错", args)
		}
	}
	// Relay 不可达:连接错误应带出原因,而不是卡住
	bad := config{relay: "http://127.0.0.1:1"}
	if err := taskStream(bad, []string{"-a", "a1", "-c", "x"}); err == nil || !strings.Contains(err.Error(), "连接失败") {
		t.Errorf("不可达应报连接失败,实际 %v", err)
	}
}
