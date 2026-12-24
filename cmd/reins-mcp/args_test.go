package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/V-T-V/reins/client"
)

// MCP 服务器这一批的用例:工具参数先在本地校验(不对就不碰 Relay)、按 Agent 平台选方言、
// 终态没有结果不显示「ok」、工具处理器 panic 不拖垮服务。假 Relay 记录每个请求。

type mcpRelay struct {
	t   *testing.T
	mu  sync.Mutex
	srv *httptest.Server
	// agents:GET /api/agents 回的列表
	agents []map[string]any
	// status / withResult:GET /api/tasks/{id} 回的状态与有没有结果
	status     string
	withResult bool
	// failure 非空时任务回成失败:exit 127 + 这段 stderr
	failure string
	// result 非空时 GET /api/tasks/{id} 直接回它(按用例定制 stdout / stderr / 退出码)
	result map[string]any
	// requests:收到的每个请求 "METHOD PATH?QUERY"
	requests []string
	// tasks:POST /api/tasks 收到的任务体
	tasks []map[string]any
	// power:POST /api/power 收到的请求体
	power map[string]any
}

func newMCPRelay(t *testing.T, agents ...map[string]any) *mcpRelay {
	t.Helper()
	r := &mcpRelay{t: t, agents: agents, status: "completed", withResult: true}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *mcpRelay) serve(w http.ResponseWriter, req *http.Request) {
	var body map[string]any
	if req.Method == "POST" {
		_ = json.NewDecoder(req.Body).Decode(&body)
	}
	r.mu.Lock()
	r.requests = append(r.requests, req.Method+" "+req.URL.RequestURI())
	agents, status, withResult, failure, result := r.agents, r.status, r.withResult, r.failure, r.result
	switch {
	case req.Method == "POST" && req.URL.Path == "/api/tasks":
		r.tasks = append(r.tasks, body)
	case req.Method == "POST" && req.URL.Path == "/api/power":
		r.power = body
	}
	r.mu.Unlock()
	ok := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case req.Method == "GET" && req.URL.Path == "/api/agents":
		ok(map[string]any{"agents": agents, "count": len(agents)})
	case req.Method == "POST" && req.URL.Path == "/api/tasks":
		id, _ := body["task_id"].(string)
		ok(map[string]any{"task_id": id, "status": "dispatched"})
	case req.Method == "GET" && strings.HasPrefix(req.URL.Path, "/api/tasks/"):
		var res any
		if result != nil {
			res = result
		} else if withResult {
			if failure != "" {
				res = map[string]any{"task_id": "t-1", "success": false, "stderr": failure, "exit_code": 127, "duration_ms": 5, "error": "exit exit status 127"}
			} else {
				res = map[string]any{"task_id": "t-1", "success": true, "stdout": "ok", "exit_code": 0, "duration_ms": 5}
			}
		}
		ok(map[string]any{"task": map[string]any{"status": status}, "result": res})
	case req.Method == "GET" && req.URL.Path == "/api/tasks":
		ok(map[string]any{"tasks": []any{}})
	case req.Method == "POST" && req.URL.Path == "/api/power":
		ok(map[string]any{"ok": true})
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "agent 拒绝: 路径不在 allowed_roots 内"})
	}
}

func (r *mcpRelay) reqs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requests...)
}

func (r *mcpRelay) sentTasks() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]map[string]any(nil), r.tasks...)
}

func (r *mcpRelay) sentPower() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.power
}

// 工具参数不对就在本地拦下:isError + 说明是哪个参数,一个请求都不发给 Relay。
// 修前:空串原样下发、负数 / 超范围的数值原样下发、缺必填项报的是 JSON 解析错误。
func TestMCPRejectsBadArgumentsBeforeCallingTheRelay(t *testing.T) {
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"reins_run_command", map[string]any{"agent_id": "", "command": "hostname"}, "agent_id"},
		{"reins_run_command", map[string]any{"agent_id": "a1", "command": " "}, "command"},
		{"reins_run_command", map[string]any{"agent_id": "a1", "command": "hostname", "timeout": -1}, "timeout"},
		{"reins_run_command", map[string]any{"agent_id": "a1", "command": "hostname", "timeout": 86401}, "timeout"},
		{"reins_task_run", map[string]any{"agent_id": "a1", "task_type": "powershell"}, "payload"},
		{"reins_task_run", map[string]any{"agent_id": "a1", "payload": map[string]any{"command": "x"}}, "task_type"},
		{"reins_task_list", map[string]any{"limit": 100000}, "limit"},
		{"reins_task_list", map[string]any{"limit": -5}, "limit"},
		{"reins_batch_run", map[string]any{"task_type": "powershell", "payload": map[string]any{}}, "tag"},
		{"reins_power", map[string]any{"action": "shutdown", "agent_id": "a1", "delay": -1}, "delay"},
		{"reins_power", map[string]any{"action": "hibernate", "agent_id": "a1"}, "action"},
		{"reins_sysinfo", map[string]any{}, "agent_id"},
		{"reins_cron_add", map[string]any{"agent_id": "a1", "task_type": "powershell", "payload": map[string]any{}}, "cron"},
		{"reins_cron_delete", map[string]any{}, "rule_id"},
	} {
		fr := newMCPRelay(t)
		m, content := toolsCall(t, client.New(fr.srv.URL, ""), c.tool, c.args)
		if m["isError"] != true {
			t.Errorf("%s %v: 应 isError,实际 %v", c.tool, c.args, content["text"])
			continue
		}
		if !strings.Contains(fmt.Sprint(content["text"]), c.want) {
			t.Errorf("%s %v: 错误应提到「%s」,实际 %v", c.tool, c.args, c.want, content["text"])
		}
		if n := len(fr.reqs()); n != 0 {
			t.Errorf("%s %v: 参数不对就不该发任何请求,实际发了 %d 个: %v", c.tool, c.args, n, fr.reqs())
		}
	}
}

// 合法参数照常下发,缺省值与边界值都对。
func TestMCPAcceptsGoodArgumentsAndPassesThemThrough(t *testing.T) {
	fr := newMCPRelay(t)
	c := client.New(fr.srv.URL, "")
	for _, c2 := range []struct {
		tool string
		args map[string]any
	}{
		{"reins_run_command", map[string]any{"agent_id": "a1", "command": "hostname"}},
		{"reins_run_command", map[string]any{"agent_id": "a1", "command": "hostname", "timeout": 86400}},
		{"reins_task_list", map[string]any{}},
		{"reins_task_list", map[string]any{"limit": 1000}},
	} {
		if m, content := toolsCall(t, c, c2.tool, c2.args); m["isError"] == true {
			t.Errorf("%s %v: 不该 isError: %v", c2.tool, c2.args, content["text"])
		}
	}
	tasks := fr.sentTasks()
	if len(tasks) != 2 {
		t.Fatalf("应下发 2 个任务,实际 %d 个: %+v", len(tasks), tasks)
	}
	if tasks[0]["timeout"] != float64(30) || tasks[1]["timeout"] != float64(86400) {
		t.Errorf("timeout 缺省 30、边界 86400 应原样下发,实际 %v / %v", tasks[0]["timeout"], tasks[1]["timeout"])
	}
	reqs := fr.reqs()
	if !strings.Contains(reqs[len(reqs)-1], "/api/tasks?limit=1000") {
		t.Errorf("task_list 应带 limit=1000,实际 %v", reqs)
	}

	fr2 := newMCPRelay(t)
	if m, _ := toolsCall(t, client.New(fr2.srv.URL, ""), "reins_power", map[string]any{"action": "shutdown", "agent_id": "a1", "delay": 60}); m["isError"] == true {
		t.Fatalf("power 不该 isError")
	}
	if p := fr2.sentPower(); p["delay"] != float64(60) || p["agent_id"] != "a1" || p["op"] != "shutdown" {
		t.Errorf("power 请求体不对: %+v", p)
	}
}

// Relay 拒绝时,给 AI 看的错误文本要带 Relay 的原因(修前只有「POST /api/power: HTTP 403」)。
func TestMCPErrorTextCarriesTheRelayReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "agent 拒绝: 路径不在 allowed_roots 内"})
	}))
	defer srv.Close()
	m, content := toolsCall(t, client.New(srv.URL, ""), "reins_power", map[string]any{"action": "shutdown", "agent_id": "a1"})
	if m["isError"] != true || !strings.Contains(fmt.Sprint(content["text"]), "不在 allowed_roots 内") {
		t.Errorf("应 isError 且带 Relay 的原因,实际 isError=%v text=%v", m["isError"], content["text"])
	}
}

// reins_run_command 在 Linux 的 Agent 上发的是 sh 脚本任务(说明里写着「Linux 走 sh」;修前一律 powershell)。
func TestMCPRunCommandPicksTheAgentDialect(t *testing.T) {
	fr := newMCPRelay(t, map[string]any{"agent_id": "lin1", "os": "linux/amd64"})
	if m, _ := toolsCall(t, client.New(fr.srv.URL, ""), "reins_run_command", map[string]any{"agent_id": "lin1", "command": "uname -s"}); m["isError"] == true {
		t.Fatalf("run_command 不该 isError")
	}
	tasks := fr.sentTasks()
	if len(tasks) != 1 || tasks[0]["type"] != "script" {
		t.Errorf("应下发 1 个 script 任务,实际 %+v", tasks)
	}
}

// 任务到了终态却没有结果:不能显示「ok」。
func TestMCPTaskWithNoResultIsNotOk(t *testing.T) {
	for _, status := range []string{"failed", "completed"} {
		fr := newMCPRelay(t)
		fr.status, fr.withResult = status, false
		m, content := toolsCall(t, client.New(fr.srv.URL, ""), "reins_task_run",
			map[string]any{"agent_id": "a1", "task_type": "powershell", "payload": map[string]any{"command": "x"}})
		if m["isError"] != true || strings.TrimSpace(fmt.Sprint(content["text"])) == "ok" {
			t.Errorf("状态 %s 且没有结果: 应 isError 且不说 ok,实际 isError=%v text=%q", status, m["isError"], content["text"])
		}
	}
}

// 工具处理器 panic:回 isError,服务照常处理下一条请求(修前 panic 直接拖垮整个 stdio 循环)。
func TestMCPToolPanicBecomesIsError(t *testing.T) {
	registry = append(registry, mcpTool{
		Name:        "reins_test_panic",
		Description: "测试用",
		InputSchema: schema(map[string]any{}),
		Handler: func(c *client.Client, args json.RawMessage) (any, error) {
			panic("boom from handler")
		},
	})
	defer func() { registry = registry[:len(registry)-1] }()

	c := client.New("http://127.0.0.1:1", "")
	panicked := true
	var m, next map[string]any
	var content, nextContent map[string]any
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("工具处理器的 panic 逃到了协议循环: %v", r)
			}
		}()
		m, content = toolsCall(t, c, "reins_test_panic", map[string]any{})
		panicked = false
		next, nextContent = toolsCall(t, c, "reins_status", map[string]any{})
	}()
	if panicked {
		return
	}
	if m["isError"] != true || !strings.Contains(fmt.Sprint(content["text"]), "boom from handler") {
		t.Errorf("panic 应变成 isError 且带上原因,实际 isError=%v text=%v", m["isError"], content["text"])
	}
	if next == nil || next["isError"] == nil || nextContent == nil {
		t.Errorf("panic 之后服务应照常处理下一条请求: %v %v", next, nextContent)
	}
}

// reins_run_command 远端失败时,给 AI 看的错误里要有远端 stderr 的全文(SDK 的错误只带第一行)。
// 修前只有「exit 127: exit exit status 127」;关键信息常常不在第一行。
func TestMCPRunCommandFailureShowsStderr(t *testing.T) {
	fr := newMCPRelay(t)
	fr.failure = "some preamble from a profile script\nsh: 1: Get-Date: not found"
	m, content := toolsCall(t, client.New(fr.srv.URL, ""), "reins_run_command",
		map[string]any{"agent_id": "a1", "command": "Get-Date", "timeout": 30})
	if m["isError"] != true || !strings.Contains(fmt.Sprint(content["text"]), "Get-Date: not found") {
		t.Errorf("应 isError 且带远端 stderr,实际 isError=%v text=%v", m["isError"], content["text"])
	}
}
