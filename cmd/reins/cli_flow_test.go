package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// 假 Relay:按「方法 路径」分派到测试注册的处理函数,并记录每一条请求。
// 供 CLI 各命令函数端到端驱动(参数 → 请求形状 → 输出 → 退出码)。

type recordedReq struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
}

func (r recordedReq) json(v any) error { return json.Unmarshal(r.Body, v) }

type fakeRelay struct {
	srv      *httptest.Server
	mu       sync.Mutex
	reqs     []recordedReq
	hooks    map[string]http.HandlerFunc
	prefixes []prefixHook
}

// prefixHook 是按路径前缀匹配的处理函数(给运行时才生成 ID 的路径用,如 /api/tasks/{id})。
type prefixHook struct {
	method, prefix string
	h              http.HandlerFunc
}

const testAgentsJSON = `{"agents":[{"agent_id":"a1","hostname":"host-a1","os":"windows/amd64","version":"5.0.0",` +
	`"capabilities":["powershell","script"],"tags":{"env":"prod","role":"web"},"online_since":1700000000000}],"count":1}`

func newFakeRelay(t *testing.T) *fakeRelay {
	t.Helper()
	fr := &fakeRelay{hooks: map[string]http.HandlerFunc{}}
	fr.on("GET", "/api/agents", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(testAgentsJSON))
	})
	fr.srv = httptest.NewServer(http.HandlerFunc(fr.serve))
	t.Cleanup(fr.srv.Close)
	t.Cleanup(func() {
		jsonMode = false
		taskFailed = false
	})
	return fr
}

// on 注册处理函数(key = "METHOD /path");onPrefix 注册按路径前缀匹配的处理函数,
// 精确匹配优先。
func (fr *fakeRelay) on(method, path string, h http.HandlerFunc) {
	fr.hooks[method+" "+path] = h
}

func (fr *fakeRelay) onPrefix(method, prefix string, h http.HandlerFunc) {
	fr.prefixes = append(fr.prefixes, prefixHook{method, prefix, h})
}

// cfg 返回指向本假 Relay 的 CLI 配置。
func (fr *fakeRelay) cfg() config { return config{relay: fr.srv.URL, token: "tok-1"} }

func (fr *fakeRelay) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	// 记录之后把请求体放回去,让处理函数还能自己解码
	r.Body = io.NopCloser(bytes.NewReader(body))
	fr.mu.Lock()
	fr.reqs = append(fr.reqs, recordedReq{r.Method, r.URL.Path, r.URL.Query(), r.Header.Clone(), body})
	h := fr.hooks[r.Method+" "+r.URL.Path]
	if h == nil {
		for _, p := range fr.prefixes {
			if p.method == r.Method && strings.HasPrefix(r.URL.Path, p.prefix) {
				h = p.h
				break
			}
		}
	}
	fr.mu.Unlock()
	if h == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
		return
	}
	h(w, r)
}

// requests 返回匹配「方法 + 路径前缀」的请求记录。
func (fr *fakeRelay) requests(method, prefix string) []recordedReq {
	fr.mu.Lock()
	defer fr.mu.Unlock()
	var out []recordedReq
	for _, r := range fr.reqs {
		if r.Method == method && strings.HasPrefix(r.Path, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func jsonHandler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// exitCodeOf 把命令返回的 error 映射成进程退出码(与 main 的判定同口径)。
func exitCodeOf(err error) int {
	if err == nil {
		return exitOK
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	return exitGeneric
}

func TestRunDispatchBasics(t *testing.T) {
	fr := newFakeRelay(t)

	out := captureStdout(t, func() {
		if err := run([]string{"version"}); err != nil {
			t.Errorf("version: %v", err)
		}
	})
	if strings.TrimSpace(out) != "reins "+version {
		t.Errorf("version 输出 = %q", out)
	}

	for _, args := range [][]string{{}, {"help"}} {
		out = captureStdout(t, func() {
			if err := run(args); err != nil {
				t.Errorf("run(%q): %v", args, err)
			}
		})
		if !strings.Contains(out, "用法") || !strings.Contains(out, "退出码") {
			t.Errorf("run(%q) 应打印用法,实际 %q", args, out[:min(len(out), 80)])
		}
	}

	out = captureStdout(t, func() {
		err := run([]string{"nope"})
		if err == nil || !strings.Contains(err.Error(), "未知命令: nope") {
			t.Errorf("未知命令应报错,实际 %v", err)
		}
	})
	if !strings.Contains(out, "用法") {
		t.Error("未知命令应先打印用法")
	}

	if err := run([]string{"--relay", fr.srv.URL, "task"}); exitCodeOf(err) != exitGeneric {
		t.Errorf("缺子命令应退出码 1,实际 %d (%v)", exitCodeOf(err), err)
	}
	if err := run([]string{"--no-such-flag"}); err == nil {
		t.Error("未知 flag 应返回解析错误")
	}

	// -o json 只影响本次调用;下一次 run 恢复 text
	_ = captureStdout(t, func() { _ = run([]string{"-o", "json", "version"}) })
	if !jsonMode {
		t.Error("-o json 应置位 jsonMode")
	}
	_ = captureStdout(t, func() { _ = run([]string{"version"}) })
	if jsonMode {
		t.Error("未带 -o json 的调用应把 jsonMode 复位")
	}
}

// TestEventsArgsAndJSON 实证两处 `reins events` 的缺陷(修前红):
//  1. 文件头用法写的 `--filter task_result`(空格分隔)此前被静默忽略——只认 `--filter=`;
//  2. `--json` 用 Printf 把原始 data 拼进模板,空 data 拼出 `"data":,` 的坏 JSON,
//     事件名里的引号也不转义。
func TestEventsArgsAndJSON(t *testing.T) {
	cases := []struct {
		args    []string
		filter  string
		jsonOut bool
		wantErr bool
	}{
		{[]string{"--filter", "task_result"}, "task_result", false, false},
		{[]string{"--filter=agent_online"}, "agent_online", false, false},
		{[]string{"--json"}, "", true, false},
		{[]string{"-j", "--filter", "task_blocked"}, "task_blocked", true, false},
		{[]string{}, "", false, false},
		{[]string{"--filter"}, "", false, true},
	}
	for _, c := range cases {
		filter, jsonOut, err := parseEventsArgs(c.args)
		if (err != nil) != c.wantErr || filter != c.filter || jsonOut != c.jsonOut {
			t.Errorf("parseEventsArgs(%q) = (%q,%v,%v), want (%q,%v,err=%v)", c.args, filter, jsonOut, err, c.filter, c.jsonOut, c.wantErr)
		}
	}

	line := string(marshalEvent(&sseEvent{event: "task_result", data: []byte(`{"agent_id":"a1","data":{"task_id":"x"}}`)}, "2026-12-17T00:00:00Z"))
	var rec struct {
		Event string `json:"event"`
		Data  struct {
			AgentID string `json:"agent_id"`
		} `json:"data"`
		TS string `json:"ts"`
	}
	if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Event != "task_result" || rec.Data.AgentID != "a1" || rec.TS != "2026-12-17T00:00:00Z" {
		t.Errorf("正常事件的 JSON 行 = %s (%v)", line, err)
	}
	for _, ev := range []*sseEvent{{event: "x"}, {event: "x", data: []byte(`plain text`)}, {event: `we"ird`, data: []byte(`{}`)}} {
		line := marshalEvent(ev, "t")
		var generic map[string]json.RawMessage
		if err := json.Unmarshal(line, &generic); err != nil || string(generic["event"]) == "" || string(generic["data"]) == "" || string(generic["ts"]) != `"t"` {
			t.Errorf("事件 %+v 的 JSON 行应可解析且三个字段齐全: %s (%v)", ev, line, err)
		}
	}
	var text struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(marshalEvent(&sseEvent{event: "x", data: []byte("plain")}, "t"), &text); err != nil || text.Data != "plain" {
		t.Errorf("非 JSON data 应按字符串输出,实际 %+v (%v)", text, err)
	}
}

func TestShortenAndPreview(t *testing.T) {
	if shorten("abc", 12) != "abc" || shorten("abcdefghijklmnop", 12) != "abcdefghijkl" || shorten("", 12) != "" {
		t.Error("shorten 对短串应原样返回")
	}
	if preview("中文输出很长很长很长很长", 3) != "中文输..." {
		t.Errorf("preview 应按字符截断,实际 %q", preview("中文输出很长很长很长很长", 3))
	}
	if preview("短", 3) != "短" {
		t.Error("不超长的串不应加省略号")
	}
}

// TestRunHelpFlagExitOK 实证:`reins -h` / `reins --help` 此前把 flag 包的 ErrHelp 当成
// 普通解析错误原样返回 → main 打印「reins: flag: help requested」并以退出码 1 结束
// (`reins help` 是 0)。脚本里 `reins --help && …` 因此走不下去。修后:打印用法、返回 nil。
func TestRunHelpFlagExitOK(t *testing.T) {
	fr := newFakeRelay(t)
	for _, args := range [][]string{{"-h"}, {"--help"}, {"--relay", fr.srv.URL, "--help"}, {"-o", "json", "-h"}} {
		var err error
		out := captureStdout(t, func() {
			err = run(args)
		})
		if err != nil {
			t.Errorf("run(%q) = %v, want nil", args, err)
		}
		if exitCodeOf(err) != exitOK {
			t.Errorf("run(%q) 退出码应为 0,实际 %d", args, exitCodeOf(err))
		}
		if !strings.Contains(out, "用法") {
			t.Errorf("run(%q) 应打印用法,实际 %q", args, out[:min(len(out), 80)])
		}
	}
}

func TestTaskRunValidation(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"-c", "x"}, "-a <agent_id> 必填"},
		{[]string{"-a", "a1", "-t", "bogus"}, "未知任务类型: bogus"},
		{[]string{"-a", "a1", "-t", "30"}, "-t 是任务类型"},
		{[]string{"-a", "a1", "-t", "powershell"}, "powershell 任务需要 -c"},
		{[]string{"-a", "a1", "-t", "screenshot"}, "需要 -f"},
	}
	for _, c := range cases {
		err := taskRun(fr.cfg(), c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("taskRun(%q) = %v, want 含 %q", c.args, err, c.want)
		}
		if exitCodeOf(err) != exitGeneric {
			t.Errorf("参数错误应退出码 1,实际 %d", exitCodeOf(err))
		}
	}
	if n := len(fr.requests("POST", "/api/tasks")); n != 0 {
		t.Errorf("参数校验失败不应提交任务,实际提交 %d 次", n)
	}
}

func TestTaskRunNoWaitAndOfflineQueued(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusOK,
		`{"task_id":"t-nowait","status":"dispatched","agent_id":"a1"}`))
	out := captureStdout(t, func() {
		if err := taskRun(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date", "--no-wait"}); err != nil {
			t.Fatalf("no-wait: %v", err)
		}
	})
	for _, want := range []string{"task_id:  t-nowait", "status:   dispatched", "idem_key: cli-"} {
		if !strings.Contains(out, want) {
			t.Errorf("no-wait 输出应含 %q,实际 %q", want, out)
		}
	}
	if n := len(fr.requests("GET", "/api/tasks/")); n != 0 {
		t.Errorf("--no-wait 不应轮询任务,实际 %d 次", n)
	}

	// 离线缓存:status=pending 且带 message → 提示后直接返回,退出码 0
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusAccepted,
		`{"task_id":"t-off","status":"pending","agent_id":"a1","message":"agent offline, queued"}`))
	var err error
	out = captureStdout(t, func() {
		err = taskRun(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date"})
	})
	if err != nil || exitCodeOf(err) != exitOK {
		t.Errorf("离线缓存应成功返回,实际 %v (%d)", err, exitCodeOf(err))
	}
	if !strings.Contains(out, "任务已缓存") || !strings.Contains(out, "message:  agent offline, queued") {
		t.Errorf("离线缓存应提示,实际 %q", out)
	}
	if strings.Contains(out, "等待结果") {
		t.Error("离线缓存不应进入等待")
	}

	// -o json 下离线缓存输出单条纯 JSON
	withJSONMode(t)
	out = captureStdout(t, func() {
		_ = taskRun(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date"})
	})
	var v map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &v); err != nil {
		t.Fatalf("离线缓存 JSON 输出应可解析,实际 %q (%v)", out, err)
	}
	if v["status"] != "pending" || v["message"] != "agent offline, queued" {
		t.Errorf("离线缓存 JSON = %v", v)
	}
}

func TestTaskRunPollsUntilCompleted(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	var posted taskSubmitBody
	fr.on("POST", "/api/tasks", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &posted); err != nil {
			t.Errorf("请求体不是合法 JSON: %v", err)
		}
		_, _ = w.Write([]byte(`{"task_id":"` + posted.TaskID + `","status":"dispatched","agent_id":"a1"}`))
	})
	polls := 0
	fr.onPrefix("GET", "/api/tasks/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tasks/"+posted.TaskID {
			t.Errorf("轮询了别的任务: %s (提交的是 %s)", r.URL.Path, posted.TaskID)
		}
		polls++
		if polls < 2 {
			_, _ = w.Write([]byte(`{"task":{"status":"running"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"task":{"status":"completed"},"result":{"task_id":"` + posted.TaskID + `","success":true,"exit_code":0,"stdout":"2026-12-17","duration_ms":12}}`))
	})

	var err error
	out := captureStdout(t, func() {
		err = taskRun(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date", "--timeout", "30"})
	})
	if err != nil || exitCodeOf(err) != exitOK {
		t.Fatalf("任务完成应退出码 0,实际 %v (%d)", err, exitCodeOf(err))
	}
	for _, want := range []string{"等待结果", "=== 任务结果 ===", "成功:      true", "退出码:    0", "--- stdout ---", "2026-12-17"} {
		if !strings.Contains(out, want) {
			t.Errorf("输出应含 %q,实际 %q", want, out)
		}
	}
	if polls < 2 {
		t.Errorf("应先看到 running 再到终态,实际轮询 %d 次", polls)
	}
	if posted.Type != "powershell" || posted.AgentID != "a1" || posted.Timeout != 30 {
		t.Errorf("提交体字段不符: %+v", posted)
	}
	if !strings.Contains(string(posted.Payload), `"command":"Get-Date"`) {
		t.Errorf("payload 应是 PowerShellTask JSON,实际 %s", posted.Payload)
	}
	if posted.IdempotencyKey == "" || !strings.HasPrefix(posted.IdempotencyKey, "cli-") {
		t.Errorf("应自动生成幂等键,实际 %q", posted.IdempotencyKey)
	}
	if auth := fr.requests("POST", "/api/tasks")[0].Header.Get("Authorization"); auth != "Bearer tok-1" {
		t.Errorf("提交应带 Bearer 头,实际 %q", auth)
	}
	if !strings.HasPrefix(posted.TaskID, "cli-powershell-") {
		t.Errorf("task_id 形态不符: %q", posted.TaskID)
	}
}

func TestTaskRunFailedExitCodeAndJSON(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusOK, `{"task_id":"t-fail","status":"dispatched","agent_id":"a1"}`))
	fr.onPrefix("GET", "/api/tasks/", func(w http.ResponseWriter, _ *http.Request) {
		if jsonMode {
			_, _ = w.Write([]byte(`{"task":{"status":"failed"},"result":{"task_id":"t-fail","success":false,"exit_code":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"task":{"status":"failed"},"result":{"task_id":"t-fail","success":false,"exit_code":1,"stderr":"ParserError: bad","error":"exit 1"}}`))
	})
	var err error
	out := captureStdout(t, func() {
		err = taskRun(fr.cfg(), []string{"-a", "a1", "-c", "x"})
	})
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Errorf("任务失败应退出码 2,实际 %d (%v)", code, err)
	}
	if !strings.Contains(out, "成功:      false") || !strings.Contains(out, "--- 建议 ---") {
		t.Errorf("失败输出应含结果块与建议,实际 %q", out)
	}

	// 同一结果在 -o json 下是单条纯 JSON,status=failed
	withJSONMode(t)
	taskFailed = false
	out = captureStdout(t, func() {
		err = taskRun(fr.cfg(), []string{"-a", "a1", "-c", "x"})
	})
	var v struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
		Result struct {
			Success bool `json:"success"`
		} `json:"result"`
	}
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &v); jerr != nil {
		t.Fatalf("json 模式输出应可解析,实际 %q (%v)", out, jerr)
	}
	if v.Status != "failed" || v.Result.Success || !strings.HasPrefix(v.TaskID, "cli-powershell-") {
		t.Errorf("JSON = %+v", v)
	}
	if exitCodeOf(err) != exitTaskFail {
		t.Errorf("json 模式下任务失败同样应退出码 2,实际 %d", exitCodeOf(err))
	}
}

func TestTaskRunSSEResultFastPath(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	posted := make(chan string, 1)
	fr.on("POST", "/api/tasks", func(w http.ResponseWriter, r *http.Request) {
		var body taskSubmitBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		posted <- body.TaskID
		_, _ = w.Write([]byte(`{"task_id":"` + body.TaskID + `","status":"dispatched","agent_id":"a1"}`))
	})
	fr.on("GET", "/api/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("SSE 订阅应带 Accept 头,实际 %q", r.Header.Get("Accept"))
		}
		taskID := <-posted
		fmt.Fprintf(w, ": keep-alive\n\nevent: task_result\ndata: {\"agent_id\":\"a1\",\"data\":{\"task_id\":%q,\"success\":true,\"exit_code\":0,\"stdout\":\"via-sse\"}}\n\n", taskID)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	start := time.Now()
	var err error
	out := captureStdout(t, func() {
		err = taskRun(fr.cfg(), []string{"-a", "a1", "-c", "Get-Date"})
	})
	if err != nil || exitCodeOf(err) != exitOK {
		t.Fatalf("SSE 路径应成功,实际 %v (%d)", err, exitCodeOf(err))
	}
	if !strings.Contains(out, "via-sse") {
		t.Errorf("应打印 SSE 推送的结果,实际 %q", out)
	}
	if time.Since(start) > 900*time.Millisecond {
		t.Error("SSE 结果应在第一个轮询周期(1s)之前返回")
	}
	if n := len(fr.requests("GET", "/api/tasks/")); n != 0 {
		t.Errorf("SSE 命中后不应再轮询,实际 %d 次", n)
	}
}

func TestWaitResultCancelledAndInterrupted(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks/t-cancel", jsonHandler(http.StatusOK,
		`{"task":{"status":"cancelled"},"result":null}`))
	var done bool
	out := captureStdout(t, func() {
		done, _ = waitResult(context.Background(), fr.cfg(), "t-cancel", 5)
	})
	if !done || !strings.Contains(out, "任务已取消") {
		t.Errorf("取消应视为终态并提示,实际 done=%v out=%q", done, out)
	}
	if taskFailed {
		t.Error("取消不是任务失败,不应置 taskFailed")
	}

	// Ctrl+C 等价:ctx 取消 → (false, nil),不算任务失败
	taskFailed = false
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	done, err := waitResult(ctx, fr.cfg(), "t-cancel", 5)
	if done || err != nil || taskFailed {
		t.Errorf("中断应返回 (false, nil) 且不置 taskFailed,实际 done=%v err=%v taskFailed=%v", done, err, taskFailed)
	}
}

func TestAgentListTextJSONAndTagFilter(t *testing.T) {
	fr := newFakeRelay(t)

	out := captureStdout(t, func() {
		if err := agentList(fr.cfg(), nil); err != nil {
			t.Fatalf("agentList: %v", err)
		}
	})
	for _, want := range []string{"a1", "host-a1", "windows/amd64", "powershell,script", "env=prod", "共 1 个在线"} {
		if !strings.Contains(out, want) {
			t.Errorf("列表应含 %q,实际 %q", want, out)
		}
	}

	withJSONMode(t)
	out = captureStdout(t, func() {
		if err := agentList(fr.cfg(), nil); err != nil {
			t.Fatalf("agentList json: %v", err)
		}
	})
	var v struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &v); err != nil || v.Count != 1 {
		t.Errorf("JSON 输出应可解析且 count=1,实际 %q (%v)", out, err)
	}
	jsonMode = false

	for _, tag := range []string{"env=prod", "prod", "web"} {
		out = captureStdout(t, func() {
			if err := agentList(fr.cfg(), []string{tag}); err != nil {
				t.Fatalf("agentList(%s): %v", tag, err)
			}
		})
		if !strings.Contains(out, "a1") || !strings.Contains(out, "共 1 个在线") {
			t.Errorf("tag 过滤 %q 应命中 a1,实际 %q", tag, out)
		}
	}
	err := agentList(fr.cfg(), []string{"env=dev"})
	if exitCodeOf(err) != exitNotFound {
		t.Errorf("tag 无匹配应退出码 4,实际 %d (%v)", exitCodeOf(err), err)
	}

	// 空清单
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, `{"agents":[],"count":0}`))
	out = captureStdout(t, func() {
		if err := agentList(fr.cfg(), nil); err != nil {
			t.Fatalf("空清单: %v", err)
		}
	})
	if !strings.Contains(out, "暂无在线 Agent") {
		t.Errorf("空清单应提示,实际 %q", out)
	}
}

func TestTaskResultSingleAndWatch(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks/t-ok", jsonHandler(http.StatusOK,
		`{"task":{"status":"completed","request":{"task_id":"t-ok"}},"result":{"task_id":"t-ok","success":true,"exit_code":0,"stdout":"hi"}}`))
	out := captureStdout(t, func() {
		if err := taskResult(fr.cfg(), []string{"t-ok"}); err != nil {
			t.Fatalf("task result: %v", err)
		}
	})
	if !strings.Contains(out, "状态: completed") || !strings.Contains(out, "hi") {
		t.Errorf("单次查询输出 = %q", out)
	}

	withJSONMode(t)
	out = captureStdout(t, func() {
		if err := taskResult(fr.cfg(), []string{"t-ok"}); err != nil {
			t.Fatalf("task result json: %v", err)
		}
	})
	var v struct {
		Task struct {
			Status string `json:"status"`
		} `json:"task"`
		Result struct {
			Stdout string `json:"stdout"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &v); err != nil || v.Task.Status != "completed" || v.Result.Stdout != "hi" {
		t.Errorf("JSON 查询 = %q (%v)", out, err)
	}
	jsonMode = false

	// 任务不存在:404 错误体 → apiGet 报错;task 为空 → 退出码 4
	fr.on("GET", "/api/tasks/t-none", jsonHandler(http.StatusOK, `{"task":null,"result":null}`))
	err := taskResult(fr.cfg(), []string{"t-none"})
	if exitCodeOf(err) != exitNotFound {
		t.Errorf("task 为空应退出码 4,实际 %d (%v)", exitCodeOf(err), err)
	}

	// --watch:首查即终态,不等满 1 小时
	if err := taskResult(fr.cfg(), []string{"t-ok", "--watch"}); err != nil {
		t.Errorf("watch: %v", err)
	}
}

func TestTaskCancelRequestShape(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("POST", "/api/tasks/cancel", jsonHandler(http.StatusOK, `{"task_id":"t-1","status":"cancelled"}`))
	out := captureStdout(t, func() {
		if err := taskCancel(fr.cfg(), []string{"t-1", "-a", "a1"}); err != nil {
			t.Fatalf("task cancel: %v", err)
		}
	})
	if !strings.Contains(out, "已取消: t-1") {
		t.Errorf("输出 = %q", out)
	}
	reqs := fr.requests("POST", "/api/tasks/cancel")
	if len(reqs) != 1 {
		t.Fatalf("应发 1 次取消请求,实际 %d", len(reqs))
	}
	var body map[string]string
	_ = reqs[0].json(&body)
	if body["task_id"] != "t-1" || body["agent_id"] != "a1" || body["reason"] == "" {
		t.Errorf("取消请求体 = %v", body)
	}
	if exitCodeOf(taskCancel(fr.cfg(), nil)) != exitGeneric {
		t.Error("缺 task-id 应报用法错误")
	}
}

func TestCronListAddDelete(t *testing.T) {
	fr := newFakeRelay(t)

	fr.on("GET", "/api/crons", jsonHandler(http.StatusOK, `{"crons":[],"count":0,"enabled":false}`))
	out := captureStdout(t, func() {
		if err := cronList(fr.cfg(), nil); err != nil {
			t.Fatalf("cron list: %v", err)
		}
	})
	if !strings.Contains(out, "调度器未启用") {
		t.Errorf("未启用应提示,实际 %q", out)
	}
	fr.on("GET", "/api/crons", jsonHandler(http.StatusOK,
		`{"crons":[{"id":"r1","cron_expr":"@every 30s","task_type":"powershell","agent_id":"a1","enabled":false},{"id":"r2","cron_expr":"0 1 * * *","task_type":"script","agent_id":"a2"}],"count":2,"enabled":true}`))
	out = captureStdout(t, func() {
		if err := cronList(fr.cfg(), nil); err != nil {
			t.Fatalf("cron list: %v", err)
		}
	})
	if !strings.Contains(out, "r1") || !strings.Contains(out, "@every 30s") || !strings.Contains(out, "false") || !strings.Contains(out, "共 2 条规则") {
		t.Errorf("列表输出 = %q", out)
	}

	var added cronRuleCLI
	fr.on("POST", "/api/crons", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&added)
		added.ID = "r-new"
		_ = json.NewEncoder(w).Encode(added)
	})
	out = captureStdout(t, func() {
		if err := cronAdd(fr.cfg(), []string{"-a", "a1", "-expr", "@every 30s", "-c", "Get-Date", "-disabled"}); err != nil {
			t.Fatalf("cron add: %v", err)
		}
	})
	if !strings.Contains(out, "ID: r-new") || !strings.Contains(out, "Cron: @every 30s") {
		t.Errorf("add 输出 = %q", out)
	}
	// --disabled:显式 enabled:false,不再靠 CreatedAt=-1 哨兵(Relay 侧区分「省略」与「false」)
	if added.CronExpr != "@every 30s" || added.TaskType != "powershell" || added.Timeout != 60 || added.CreatedAt != 0 || added.Enabled == nil || *added.Enabled {
		t.Errorf("add 请求体(禁用态)= %+v", added)
	}
	if !strings.Contains(string(added.Payload), `"command":"Get-Date"`) {
		t.Errorf("payload = %s", added.Payload)
	}
	// 不带 --disabled:请求体里不出现 enabled 字段(= 默认启用)
	out = captureStdout(t, func() {
		if err := cronAdd(fr.cfg(), []string{"-a", "a1", "-expr", "*/5 * * * *", "-c", "Get-Date"}); err != nil {
			t.Fatalf("cron add: %v", err)
		}
	})
	if !strings.Contains(out, "ID: r-new") {
		t.Errorf("默认启用的 add 输出 = %q", out)
	}
	if body := string(fr.requests("POST", "/api/crons")[1].Body); strings.Contains(body, "enabled") || strings.Contains(body, "created_at") {
		t.Errorf("默认启用的规则不应带 enabled / created_at: %s", body)
	}

	for _, args := range [][]string{{"-expr", "x"}, {"-a", "a1"}, {"-a", "a1", "-t", "bogus", "-expr", "x"}} {
		if err := cronAdd(fr.cfg(), args); err == nil {
			t.Errorf("cronAdd(%q) 应报错", args)
		}
	}

	fr.on("DELETE", "/api/crons/r-new", jsonHandler(http.StatusOK, `{}`))
	out = captureStdout(t, func() {
		if err := cronDelete(fr.cfg(), []string{"r-new"}); err != nil {
			t.Fatalf("cron delete: %v", err)
		}
	})
	if !strings.Contains(out, "已删除: r-new") {
		t.Errorf("delete 输出 = %q", out)
	}
	fr.on("DELETE", "/api/crons/r-404", jsonHandler(http.StatusNotFound, `{"error":"rule not found"}`))
	if err := cronDelete(fr.cfg(), []string{"r-404"}); err == nil || !strings.Contains(err.Error(), "rule not found") {
		t.Errorf("删除不存在的规则应带 Relay 错误体,实际 %v", err)
	}
}

func TestAgentRevokeAndEnroll(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("POST", "/api/agents/revoke", jsonHandler(http.StatusOK, `{"agent_id":"a1","status":"revoked"}`))
	out := captureStdout(t, func() {
		if err := agentRevoke(fr.cfg(), []string{"a1"}); err != nil {
			t.Fatalf("revoke: %v", err)
		}
	})
	if !strings.Contains(out, "已撤销 a1") || !strings.Contains(out, "status=revoked") {
		t.Errorf("revoke 输出 = %q", out)
	}
	if body := fr.requests("POST", "/api/agents/revoke")[0].Body; strings.TrimSpace(string(body)) != `{"agent_id":"a1"}` {
		t.Errorf("revoke 请求体 = %s", body)
	}

	fr.on("POST", "/api/enroll-token", jsonHandler(http.StatusOK, `{"agent_id":"a2","token":"tok-xyz","expires_in":600}`))
	out = captureStdout(t, func() {
		if err := agentEnroll(fr.cfg(), []string{"a2"}); err != nil {
			t.Fatalf("enroll: %v", err)
		}
	})
	if !strings.Contains(out, "Token:    tok-xyz") || !strings.Contains(out, "有效期:   600 秒") {
		t.Errorf("enroll 输出 = %q", out)
	}
	if err := agentRevoke(fr.cfg(), nil); err == nil {
		t.Error("revoke 缺 agent-id 应报用法错误")
	}
}

func TestTaskBatchRequestAndOutput(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("POST", "/api/tasks/batch", jsonHandler(http.StatusOK,
		`{"tag":"env=prod","dispatched":["a1","a2"],"count":2,"task_ids":{"a1":"b1","a2":"b2"}}`))
	out := captureStdout(t, func() {
		if err := taskBatch(fr.cfg(), []string{"-tag", "env=prod", "-c", "Get-Service"}); err != nil {
			t.Fatalf("task batch: %v", err)
		}
	})
	if !strings.Contains(out, "命中 Agent: 2 个") || !strings.Contains(out, "a1 (task=b1)") {
		t.Errorf("batch 输出 = %q", out)
	}
	var body struct {
		Tag     string          `json:"tag"`
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
		Timeout int             `json:"timeout"`
	}
	_ = fr.requests("POST", "/api/tasks/batch")[0].json(&body)
	if body.Tag != "env=prod" || body.Type != "powershell" || body.Timeout != 60 || !strings.Contains(string(body.Payload), "Get-Service") {
		t.Errorf("batch 请求体 = %+v", body)
	}
	if err := taskBatch(fr.cfg(), []string{"-c", "x"}); err == nil || !strings.Contains(err.Error(), "-tag") {
		t.Errorf("缺 -tag 应报错,实际 %v", err)
	}
}

func TestStatusCommand(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/healthz", jsonHandler(http.StatusOK, `{"relay":"ok","store":"bbolt","agents":1,"uptime_s":90061}`))
	fr.on("GET", "/api/metrics", jsonHandler(http.StatusOK,
		`{"agents_online":1,"tasks_submitted":10,"tasks_dispatched":9,"tasks_completed":8,"tasks_failed":1,"tasks_cancelled":0,"tasks_blocked":2,"tasks_reaped":0,"events_dropped":0,"uptime_seconds":90061,"goroutines":42}`))
	out := captureStdout(t, func() {
		if err := cmdStatus(fr.cfg(), nil); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	for _, want := range []string{"健康:     ok", "存储:     bbolt", "运行时长: 1d1h", "Goroutine数: 42", "提交: 10  分发: 9  完成: 8  失败: 1  取消: 0", "拦截(策略): 2", "Agent: 1 在线"} {
		if !strings.Contains(out, want) {
			t.Errorf("status 输出应含 %q,实际 %q", want, out)
		}
	}
	if auth := fr.requests("GET", "/healthz")[0].Header.Get("Authorization"); auth != "" {
		t.Errorf("healthz 是公开端点,不应带鉴权头,实际 %q", auth)
	}

	// Relay 不可达 → 明确报错
	bad := config{relay: "http://127.0.0.1:1"}
	err := cmdStatus(bad, nil)
	if err == nil || !strings.Contains(err.Error(), "relay 不可达") {
		t.Errorf("不可达应报 relay 不可达,实际 %v", err)
	}
}

// safePrintEvent 调 printEvent 并把 panic 转成字符串(让「崩了」表现为一条可读的断言失败,
// 而不是整个测试二进制一起退出)。
func safePrintEvent(event string, data []byte) (panicMsg string) {
	defer func() {
		if r := recover(); r != nil {
			panicMsg = fmt.Sprint(r)
		}
	}()
	printEvent(event, data)
	return ""
}

// TestPrintEventShortTaskID 实证:task_progress / task_result 事件的 task_id 不足 12 字节时
// printEvent 直接切 [:12] 会 panic——任务 ID 由客户端自选,任何同租户用户都能触发,
// 之后每个开着 `reins events` 的终端一起崩。修前:panic;修后:原样打印短 ID。
func TestPrintEventShortTaskID(t *testing.T) {
	cases := []struct{ event, data string }{
		{"task_result", `{"agent_id":"a1","data":{"task_id":"x","success":true,"stdout":"ok"}}`},
		{"task_result", `{"agent_id":"a1","data":{"success":true}}`},
		{"task_progress", `{"agent_id":"a1","data":{"task_id":"abc","step":"s","message":"m","percent":10}}`},
		{"task_progress", `{"agent_id":"a1","data":{}}`},
		{"task_result", `not json`},
		{"task_blocked", `agent-1: powershell blocked by policy`},
	}
	for _, c := range cases {
		var out, panicMsg string
		out = captureStdout(t, func() {
			panicMsg = safePrintEvent(c.event, []byte(c.data))
		})
		if panicMsg != "" {
			t.Errorf("printEvent(%s, %s) panic: %s", c.event, c.data, panicMsg)
			continue
		}
		if strings.TrimSpace(out) == "" {
			t.Errorf("printEvent(%s, %s) 没有任何输出", c.event, c.data)
		}
	}
	out := captureStdout(t, func() {
		if msg := safePrintEvent("task_result", []byte(`{"agent_id":"a1","data":{"task_id":"task-1234567890","success":false,"stdout":"x"}}`)); msg != "" {
			t.Errorf("正常长度 ID 不应 panic: %s", msg)
		}
	})
	if !strings.Contains(out, "❌ [task-1234567] x") {
		t.Errorf("task_result 输出 = %q", out)
	}
	out = captureStdout(t, func() {
		if msg := safePrintEvent("agent_online", []byte(`{"agent_id":"a1","data":{"hostname":"h","capabilities":["powershell"]}}`)); msg != "" {
			t.Errorf("agent_online 不应 panic: %s", msg)
		}
	})
	if !strings.Contains(out, "a1 上线 (h)") {
		t.Errorf("agent_online 输出 = %q", out)
	}
}
