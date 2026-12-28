package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// -o json 的输出约定普查(2026-12-26 起,第五轮第三十二批):每个子命令在假 Relay 上用 JSON 模式跑一遍。
//
// 两条断言:
//   - TestJSONModeStdoutPurity:`-o json` 下 stdout 要么什么都不写,要么恰好是一份 JSON 文档(outputJSON 的产出),
//     要么是一行一份的 JSON 流(events / monitor);给眼睛看的文字(横幅 / 提示 / 进度 / 表格)一律走 stderr。
//     修前 28 个源文件里的 fmt.Print* 直接写 stdout——`reins -o json exec …` 的 stdout 前面是「🚀 批量执行」
//     「命令: …」,整段交给 jq / ConvertFrom-Json 直接报错;`-o json service list` 原样打出一张表。
//   - TestJSONModeOutputsJSON:命令成功了就得有 JSON。修前 30 多个子命令在 JSON 模式下只打文字——
//     文字挪到 stderr 之后它们什么都不剩,-o json 成了「什么都别输出」。
//
// 没登记的路由由兜底处理器回一个「像成功」的响应,让命令尽量走到输出那一步;任务结果默认带一段
// 不是 JSON 的 stdout(真实 Agent 上的表格 / 文本就是这样的——第一版假 Relay 回的是 "{}",把一批
// 「原样打印脚本输出」的命令全放过了);提交任务后 /api/events 会立刻推一条终态结果回来。
// REINS_SWEEP_SURVEY=1 时逐条打印每个命令的结局(返回值 / stdout 字节数 / 开头),给盘点用。
//
// 不在普查里的:help / usage、completion(往 stdout 打的是补全脚本)、shell open(交互式终端)、tunnel(监听端口)、
// task stream / logs tail(跟到 Ctrl+C,stdout 是命令 / 日志的输出本身)。

// sweepStdout 是假 Agent 对一般任务的 stdout:故意不是 JSON。
const sweepStdout = "sample output line 1\nsample output line 2\n"

// newSweepRelay 带兜底处理器的假 Relay。
func newSweepRelay(t *testing.T) *fakeRelay {
	t.Helper()
	fr := newFakeRelay(t)
	fr.srv.Close()
	fr.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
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
			sweepFallback(w, r, body, fr)
			return
		}
		h(w, r)
	}))
	t.Cleanup(fr.srv.Close)
	return fr
}

// sweepTaskResult 回一个「成功结束、stdout 是 out」的任务结果(查任务 / 推事件共用一个形状)。
func sweepTaskResult(taskID, out string) map[string]any {
	return map[string]any{
		"task":   map[string]any{"status": "completed", "request": map[string]any{"task_id": taskID}},
		"result": map[string]any{"task_id": taskID, "success": true, "exit_code": 0, "stdout": out, "stderr": "", "duration_ms": 1},
	}
}

func sweepFallback(w http.ResponseWriter, r *http.Request, body []byte, fr *fakeRelay) {
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	switch {
	case p == "/healthz":
		_, _ = w.Write([]byte(`{"relay":"ok","store":"ok","uptime_s":5}`))
	case p == "/api/events":
		sweepResultEvent(w, fr, sweepStdout)
	case p == "/api/tasks" && r.Method == http.MethodPost:
		var req struct {
			TaskID string `json:"task_id"`
		}
		_ = json.Unmarshal(body, &req)
		_, _ = fmt.Fprintf(w, `{"task_id":%q,"status":"dispatched","agent_id":"a1"}`, req.TaskID)
	case p == "/api/tasks" && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(`{"tasks":[],"total":0}`))
	case strings.HasPrefix(p, "/api/tasks/"):
		id := strings.TrimPrefix(p, "/api/tasks/")
		_ = json.NewEncoder(w).Encode(sweepTaskResult(id, sweepStdout))
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

// sweepResultEvent 把最近一条提交的任务的终态结果(stdout 是 out)当作 SSE 事件推回去,然后关流。
func sweepResultEvent(w http.ResponseWriter, fr *fakeRelay, out string) {
	id := sweepLastTaskID(fr)
	if id == "" {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	data, _ := json.Marshal(map[string]any{"agent_id": "a1", "data": sweepTaskResult(id, out)["result"]})
	fmt.Fprintf(w, "event: task_result\ndata: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// pureJSON 判断 stdout 是不是「空的,或恰好一份 JSON 文档,或一行一份的 JSON 流」;不纯时说明是哪一种。
func pureJSON(out string) (string, bool) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return "", true
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	var v any
	if err := dec.Decode(&v); err != nil {
		return "开头就不是 JSON", false
	}
	if dec.More() && !sweepJSONLines(trimmed) {
		return "JSON 之后还有内容", false
	}
	return "", true
}

// sweepJSONLines 每一个非空行各自是一份完整的 JSON(events / monitor 在 JSON 模式下就是这样的流)。
func sweepJSONLines(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var v any
		if json.Unmarshal([]byte(line), &v) != nil {
			return false
		}
	}
	return true
}

func sweepHead(out string) string {
	s := strings.TrimSpace(out)
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

type sweepCase struct {
	name  string
	args  []string
	setup func(t *testing.T, fr *fakeRelay) []string // 可选:登记路由、准备文件;返回最终的 args
	// taskStdout:这个命令在 Agent 上跑的脚本输出(默认是 sweepStdout 那段不是 JSON 的文本;
	// 脚本自己出 JSON 的命令——sysinfo / diagnose / snapshot take / compare——在这里给)
	taskStdout string
	// noJSON:这个命令成功时本来就不一定有输出,只查 stdout 纯净度
	noJSON bool
	// noSSE:/api/events 回 404——让等结果的命令走轮询那条路(waitResult 的轮询分支和 SSE 分支各有一处
	// 把结果交给 resultSink 的代码,默认走不到轮询那一处)
	noSSE bool
	// banner:JSON 模式下这个横幅应当在 stderr 上(TestJSONModeTextGoesToStderr 正着查一遍)
	banner string
}

// sweepSurvey:设了 REINS_SWEEP_SURVEY 就把每个命令的结局(返回值 / stdout 字节数 / 开头)打出来,
// 给「哪些命令在 JSON 模式下还没有 JSON」做盘点用。
var sweepSurvey = os.Getenv("REINS_SWEEP_SURVEY") != ""

// sweepOutcome 一个命令跑完后的样子。
type sweepOutcome struct {
	err    error
	out    string // stdout
	errOut string // stderr(JSON 模式下给人看的文字走这里)
	dead   bool   // 20 秒没跑完
}

// runSweepCase 跑一条普查用例,返回命令的结局。
// stderr 也要接住:JSON 模式下给人看的文字(power 的「确认? 输入 yes 继续: 」、横幅)是往 stderr 写的,
// 不接就混进 go test 自己的输出——不带换行的那几行会把后面的「=== RUN / --- PASS」粘走,按行首数结果的脚本就少数一条。
func runSweepCase(t *testing.T, c sweepCase) sweepOutcome {
	t.Helper()
	fr := newSweepRelay(t)
	args := c.args
	if c.setup != nil {
		if a := c.setup(t, fr); a != nil {
			args = a
		}
	}
	if c.taskStdout != "" {
		fr.onPrefix("GET", "/api/tasks/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			id := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
			_ = json.NewEncoder(w).Encode(sweepTaskResult(id, c.taskStdout))
		})
		// 等结果走 SSE 那条路时,推回来的结果也是同一段输出
		fr.on("GET", "/api/events", func(w http.ResponseWriter, _ *http.Request) { sweepResultEvent(w, fr, c.taskStdout) })
	}
	if c.noSSE {
		fr.on("GET", "/api/events", jsonHandler(http.StatusNotFound, `{"error":"no events"}`))
	}
	jsonMode = true
	taskFailed = false
	lastXfer = xferOutcome{}
	resultSink = nil
	// 走真实的 run(全局 flag 解析在这里),Relay 地址经环境变量给
	t.Setenv("REINS_RELAY", fr.srv.URL)
	t.Setenv("REINS_TOKEN", "tok-1")
	t.Setenv("REINS_NO_DIRECT", "1")
	// 快照 / 规则回执落在本机用户缓存目录里:指到用例自己的临时目录
	withCacheDir(t)
	done := make(chan struct{})
	var oc sweepOutcome
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				oc.err = fmt.Errorf("PANIC: %v", p)
			}
		}()
		oc.out = captureStdout(t, func() {
			oc.errOut = captureStderr(t, func() { oc.err = run(append([]string{"-o", "json"}, args...)) })
		})
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		oc.dead = true
	}
	if sweepSurvey {
		status := "ok"
		if oc.err != nil {
			status = "err"
		}
		if oc.dead {
			status = "DEAD"
		}
		fmt.Fprintf(os.Stderr, "SURVEY\t%s\t%s\t%v\tstdout=%d\t%q\n", c.name, status, oc.err, len(oc.out), sweepHead(oc.out))
	}
	return oc
}

func runSweep(t *testing.T, cases []sweepCase, check func(t *testing.T, c sweepCase, oc sweepOutcome)) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			oc := runSweepCase(t, c)
			if oc.dead {
				t.Errorf("20 秒没跑完(卡住了)")
				return
			}
			check(t, c, oc)
		})
	}
}

// checkPurity stdout 是空的,或恰好一份 JSON 文档,或一行一份的 JSON 流。
func checkPurity(t *testing.T, _ sweepCase, oc sweepOutcome) {
	t.Helper()
	if why, ok := pureJSON(oc.out); !ok {
		t.Errorf("-o json 下 stdout 不纯(%s):%q\n(命令返回: %v)", why, sweepHead(oc.out), oc.err)
	}
}

// checkJSONOut 命令成功就得在 stdout 上给出 JSON(-o json 是「输出 JSON」,不是「别输出表格」);
// 失败时只看纯净度(错误照旧在 stderr + 退出码)。
func checkJSONOut(t *testing.T, c sweepCase, oc sweepOutcome) {
	t.Helper()
	checkPurity(t, c, oc)
	if oc.err != nil || c.noJSON {
		return
	}
	if strings.TrimSpace(oc.out) == "" {
		t.Errorf("命令成功了,但 -o json 下 stdout 是空的(没有 JSON 输出)")
	}
}

func sweepFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// sweepJSON 登记路由用:回 200 和一段 JSON。
func sweepJSON(v any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
}

// sweepSSE 登记 /api/events 用:推一段 SSE 然后关流。
func sweepSSE(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}
}

// sweepLastTaskID 最近一条 POST /api/tasks 的 task_id(最多等 2 秒)。
func sweepLastTaskID(fr *fakeRelay) string {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fr.mu.Lock()
		for i := len(fr.reqs) - 1; i >= 0; i-- {
			if fr.reqs[i].Method == http.MethodPost && fr.reqs[i].Path == "/api/tasks" {
				var req struct {
					TaskID string `json:"task_id"`
				}
				_ = json.Unmarshal(fr.reqs[i].Body, &req)
				if req.TaskID != "" {
					fr.mu.Unlock()
					return req.TaskID
				}
				break
			}
		}
		fr.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	return ""
}

// sweepCases 是普查面:每个子命令至少一条(参数给全,让它尽量走到输出那一步)。
func sweepCases() []sweepCase {
	const (
		diagJSON    = `{"hostname":"host-a1","cpu":12.5,"memTotal":8192,"memFree":4096,"diskC":33.3}`
		compareJSON = `{"hostname":"host-a1","os":"Windows 10 Pro","memTotal":8192,"cpu":12.5,"services":"Spooler,W32Time,Winmgmt"}`
		snapJSON    = `{"hostname":"host-a1","os":"Windows 10 Pro","ts":"2026-12-26 10:00:00","installed":"AppA\nAppB","services":"Spooler","ports":"135,445","processes":"explorer.exe","users":"Administrator"}`
		playbook    = `{"name":"sweep","target":"a1","steps":[{"name":"s","action":"exec","cmd":"hi"}]}`
		wflow       = `{"name":"sweep","target":"a1","steps":[{"name":"s","command":"hi","timeout":5}]}`
	)
	// 编排的终态快照:-w 跟一轮就结束(不给的话它会一直轮询)
	dagDone := sweepJSON(map[string]any{"dag_id": "d1", "name": "sweep", "status": "finished", "succeeded": 1, "failed": 0, "skipped": 0,
		"nodes": []map[string]any{{"id": "a", "status": "succeeded"}}})
	return []sweepCase{
		// agent
		{name: "agent list", args: []string{"agent", "list"}},
		{name: "agent list <tag>", args: []string{"agent", "list", "env=prod"}},
		{name: "agent enroll-token", args: []string{"agent", "enroll-token", "a1"}},
		{name: "agent revoke", args: []string{"agent", "revoke", "a1"}},
		// task
		{name: "task run", args: []string{"task", "run", "-a", "a1", "-c", "hi"}},
		{name: "task run --no-wait", args: []string{"task", "run", "-a", "a1", "-c", "hi", "--no-wait"}},
		{name: "task list", args: []string{"task", "list"}},
		{name: "task result", args: []string{"task", "result", "t1"}},
		{name: "task result --watch", args: []string{"task", "result", "t1", "--watch"}},
		{name: "task cancel", args: []string{"task", "cancel", "t1", "-a", "a1"}},
		{name: "task batch", args: []string{"task", "batch", "--tag", "env=prod", "-c", "hi"}},
		// rules / batch / dag
		{name: "rules read", args: []string{"rules", "read", "-a", "a1"}},
		{name: "batch start", args: []string{"batch", "start", "--tag", "env=prod", "-c", "hi"}},
		{name: "batch status", args: []string{"batch", "status", "b1"}},
		{name: "batch watch", setup: func(_ *testing.T, fr *fakeRelay) []string {
			// 终态快照:跟踪一轮就结束(不给的话它会一直轮询)
			fr.on("GET", "/api/batch/b1", sweepJSON(map[string]any{
				"batch_id": "b1", "status": "finished", "total": 1, "succeeded": 1, "failed": 0,
				"pending": 0, "executing": 0, "percent": 100, "success_rate": 1,
			}))
			return []string{"batch", "watch", "b1"}
		}},
		{name: "dag apply", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"dag", "apply", "-f", sweepFile(t, "dag.json", `{"name":"sweep","nodes":[{"id":"a","tag":"env=prod","type":"powershell","payload":{"command":"hi"}}]}`)}
		}},
		{name: "dag list", args: []string{"dag", "list"}},
		{name: "dag status", args: []string{"dag", "status", "d1"}},
		{name: "dag status -w", setup: func(_ *testing.T, fr *fakeRelay) []string {
			fr.on("GET", "/api/dag/d1", dagDone)
			return []string{"dag", "status", "d1", "-w"}
		}},
		// file
		{name: "file upload", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"file", "upload", "-a", "a1", sweepFile(t, "x.txt", "hello\n"), "C:/remote/x.txt"}
		}},
		{name: "file download", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"file", "download", "-a", "a1", "C:/remote/x.txt", filepath.Join(t.TempDir(), "x.txt")}
		}},
		// cron
		{name: "cron list", args: []string{"cron", "list"}},
		{name: "cron add", args: []string{"cron", "add", "-a", "a1", "-expr", "*/5 * * * *", "-c", "hi"}},
		{name: "cron delete", args: []string{"cron", "delete", "c1"}},
		// deploy
		{name: "deploy validate", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"deploy", "validate", sweepFile(t, "p.json", playbook)}
		}},
		{name: "deploy run --dry-run", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"deploy", "run", sweepFile(t, "p.json", playbook), "--dry-run"}
		}},
		{name: "deploy run", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"deploy", "run", sweepFile(t, "p.json", playbook)}
		}},
		{name: "deploy init", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"deploy", "init", "sweep", "--force", "-o", filepath.Join(t.TempDir(), "playbook.json")}
		}},
		// update
		{name: "update list", args: []string{"update", "list"}},
		{name: "update upload", setup: func(t *testing.T, fr *fakeRelay) []string {
			fr.on("POST", "/api/updates/upload", sweepJSON(map[string]string{"version": "v1.2.3", "sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "message": "已上传"}))
			return []string{"update", "upload", "-f", sweepFile(t, "agent.exe", "bin"), "--version", "v1.2.3"}
		}},
		{name: "update push", args: []string{"update", "push", "-a", "a1", "--version", "v1.2.3"}},
		// sysinfo / service / proc / power / monitor
		{name: "sysinfo", args: []string{"sysinfo", "-a", "a1"}, taskStdout: `{"hostname":"host-a1","os":"Windows 10","cpu_pct":3.5,"mem_total_gb":15.8,"mem_free_gb":8.2,"mem_used_pct":48.1,"uptime_days":1.5,"disks":[{"dev":"C:","total_gb":237.6,"free_gb":120.5,"used_pct":49.3}]}`},
		{name: "service list", args: []string{"service", "list", "-a", "a1"}},
		{name: "service start", args: []string{"service", "start", "-a", "a1", "Spooler"}, taskStdout: "Running"},
		{name: "service stop", args: []string{"service", "stop", "-a", "a1", "Spooler"}, taskStdout: "Stopped"},
		{name: "service restart", args: []string{"service", "restart", "-a", "a1", "Spooler"}, taskStdout: "Running"},
		{name: "proc list", args: []string{"proc", "list", "-a", "a1"}},
		{name: "proc kill", args: []string{"proc", "kill", "-a", "a1", "1234"}},
		{name: "power restart --yes", args: []string{"power", "restart", "-a", "a1", "--yes"}},
		{name: "power lock (确认被拒)", args: []string{"power", "lock", "-a", "a1"}}, // 测试进程的 stdin 是空的:读不到 yes → 已取消
		{name: "monitor top", args: []string{"monitor", "top", "-a", "a1", "--interval", "1", "--duration", "1"},
			setup: func(_ *testing.T, fr *fakeRelay) []string {
				// 推两帧样本就关流:JSON 模式下每个样本一行 JSON(一行一份的流,不是一份文档)
				fr.on("GET", "/api/events", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					id := sweepLastTaskID(fr)
					for n := 1; n <= 2; n++ {
						sample, _ := json.Marshal(map[string]any{"ts": 1700000000 + int64(n), "cpu_usage": 5.5, "mem_used_pct": 40.2, "uptime": 3600})
						prog, _ := json.Marshal(map[string]any{"agent_id": "a1", "data": map[string]any{
							"task_id": id, "percent": 0, "message": fmt.Sprintf("采样 #%d | %s", n, sample),
						}})
						fmt.Fprintf(w, "event: task_progress\ndata: %s\n\n", prog)
					}
				})
				return nil
			}},
		// net
		{name: "net ping", args: []string{"net", "ping", "-a", "a1", "example.com"}},
		{name: "net dns", args: []string{"net", "dns", "-a", "a1", "example.com"}},
		{name: "net trace", args: []string{"net", "trace", "-a", "a1", "example.com"}},
		{name: "net ports", args: []string{"net", "ports", "-a", "a1"}},
		{name: "net check", args: []string{"net", "check", "-a", "a1", "example.com:443"}},
		// watch
		{name: "watch add --svc", args: []string{"watch", "add", "-a", "a1", "--svc", "Spooler"}},
		{name: "watch list", args: []string{"watch", "list"}},
		{name: "watch remove", args: []string{"watch", "remove", "r1"}},
		{name: "watch check --svc", args: []string{"watch", "check", "-a", "a1", "--svc", "Spooler"}},
		{name: "watch check --proc", args: []string{"watch", "check", "-a", "a1", "--proc", "explorer"}},
		// exec / tag / events
		{name: "exec -a", args: []string{"exec", "-a", "a1", "-c", "hi"}},
		{name: "exec --tag", args: []string{"exec", "--tag", "env=prod", "-c", "hi"}},
		{name: "exec -s", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"exec", "-a", "a1", "-s", sweepFile(t, "s.ps1", "Write-Output hi\n")}
		}},
		{name: "tag list", args: []string{"tag", "list", "-a", "a1"}},
		{name: "tag list --tag", args: []string{"tag", "list", "--tag", "role=web"}},
		{name: "events", args: []string{"events"}, setup: func(_ *testing.T, fr *fakeRelay) []string {
			fr.on("GET", "/api/events", sweepSSE("event: hello\ndata: {}\n\nevent: agent_online\ndata: {\"agent_id\":\"a1\",\"data\":{\"hostname\":\"host-a1\"}}\n\n"))
			return nil
		}},
		// topology / diagnose / compare / group
		{name: "topology", args: []string{"topology"}},
		{name: "diagnose", args: []string{"diagnose", "-a", "a1"}, taskStdout: diagJSON},
		{name: "compare", args: []string{"compare", "a1", "a1"}, taskStdout: compareJSON},
		{name: "group list", args: []string{"group", "list"}},
		{name: "group run", args: []string{"group", "run", "--tag", "env=prod", "-c", "hi"}},
		// inventory / history / health-check
		{name: "inventory", args: []string{"inventory"}},
		{name: "history", args: []string{"history"}},
		{name: "health-check", args: []string{"health-check", "--tag", "env=prod"}, taskStdout: diagJSON},
		{name: "health-check --schedule", args: []string{"health-check", "--schedule", "*/5 * * * *", "--tag", "env=prod"}},
		// workflow / alert
		{name: "workflow validate", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"workflow", "validate", sweepFile(t, "w.json", wflow)}
		}},
		{name: "workflow run", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"workflow", "run", sweepFile(t, "w.json", wflow)}
		}},
		{name: "alert add", args: []string{"alert", "add", "--agent", "a1", "--metric", "cpu", "--gt", "90"}},
		{name: "alert list", args: []string{"alert", "list"}},
		{name: "alert delete", args: []string{"alert", "delete", "r1"}},
		// find / config
		{name: "find name", args: []string{"find", "name", "-a", "a1", "x"}},
		{name: "find grep", args: []string{"find", "grep", "-a", "a1", "ERROR"}},
		{name: "find stat", args: []string{"find", "stat", "-a", "a1", `C:\a.conf`}},
		{name: "find du", args: []string{"find", "du", "-a", "a1", `C:\`}},
		{name: "config get", args: []string{"config", "get", "-a", "a1", `C:\a.conf`}},
		{name: "config set", args: []string{"config", "set", "-a", "a1", `C:\a.conf`, "k=v"}, taskStdout: "updated"},
		{name: "config backup", args: []string{"config", "backup", "-a", "a1", `C:\a.conf`}},
		{name: "config diff", args: []string{"config", "diff", "-a", "a1", `C:\a.conf`, `C:\b.conf`}},
		// snapshot / sync
		{name: "snapshot take", args: []string{"snapshot", "take", "-a", "a1", "--name", "baseline"}, taskStdout: snapJSON},
		{name: "snapshot list", args: []string{"snapshot", "list", "-a", "a1"}},
		{name: "snapshot diff", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"snapshot", "diff", sweepFile(t, "s1.json", snapJSON), sweepFile(t, "s2.json", snapJSON)}
		}},
		{name: "sync push", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"sync", "push", "-a", "a1", filepath.Dir(sweepFile(t, "a.txt", "hello\n")), `C:\remote\dir`}
		}},
		{name: "sync pull", setup: func(t *testing.T, _ *fakeRelay) []string {
			return []string{"sync", "pull", "-a", "a1", `C:\remote\dir`, t.TempDir()}
		}},
		// status / bootstrap / version
		{name: "status", args: []string{"status"}},
		{name: "bootstrap", args: []string{"bootstrap"}},
		{name: "version", args: []string{"version"}},
		// rescue
		{name: "rescue status", args: []string{"rescue", "status", "-a", "a1"}},
		{name: "rescue restart", args: []string{"rescue", "restart", "-a", "a1"}},
		{name: "rescue rollback", args: []string{"rescue", "rollback", "-a", "a1"}},
		{name: "rescue update", args: []string{"rescue", "update", "-a", "a1", "-v", "1.2.3"}},
	}
}

// TestJSONModeStdoutPurity 每个子命令在 JSON 模式下的 stdout 都得是纯的:空的、恰好一份 JSON 文档,或一行一份的 JSON 流。
func TestJSONModeStdoutPurity(t *testing.T) {
	runSweep(t, sweepCases(), checkPurity)
}

// TestJSONModeOutputsJSON 成功的命令在 JSON 模式下都得给出 JSON(否则 -o json 成了「什么都别输出」)。
func TestJSONModeOutputsJSON(t *testing.T) {
	runSweep(t, sweepCases(), checkJSONOut)
}

// TestJSONModeTextGoesToStderr JSON 模式下给人看的文字在 stderr 上、stdout 上没有——挑三个修前把横幅和
// JSON 拼在同一个流里的命令。两头都查:stdout 上没有横幅,可能只是因为它根本没打出来——所以还要在 stderr 上找到它。
func TestJSONModeTextGoesToStderr(t *testing.T) {
	for _, c := range []sweepCase{
		{name: "exec", args: []string{"exec", "-a", "a1", "-c", "hi"}, banner: "批量执行: 1 个 Agent"},
		{name: "diagnose", args: []string{"diagnose", "-a", "a1"}, taskStdout: `{"hostname":"h","cpu":1,"memTotal":1,"memFree":1,"diskC":1}`, banner: "批量诊断: 1 个 Agent"},
		{name: "task run", args: []string{"task", "run", "-a", "a1", "-c", "hi"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			oc := runSweepCase(t, c)
			if oc.err != nil {
				t.Fatalf("命令应成功: %v", oc.err)
			}
			// 约定:stdout 上只有 outputJSON 的产出——缩进两格的 pretty JSON,第一个字节是 { 或 [
			if out := strings.TrimLeft(oc.out, " \t\r\n"); out == "" || (out[0] != '{' && out[0] != '[') {
				t.Errorf("stdout 应以 JSON 文档开头,实际: %q", sweepHead(oc.out))
			}
			for _, banner := range []string{"批量执行", "批量诊断", "等待结果", "task_id:"} {
				if strings.Contains(oc.out, banner) {
					t.Errorf("横幅 / 提示 %q 出现在 stdout 上(应在 stderr): %q", banner, sweepHead(oc.out))
				}
			}
			if c.banner != "" && !strings.Contains(oc.errOut, c.banner) {
				t.Errorf("横幅 %q 应在 stderr 上,实际 stderr: %q", c.banner, sweepHead(oc.errOut))
			}
			if strings.Contains(oc.errOut, "\n{") || strings.HasPrefix(oc.errOut, "{") {
				t.Errorf("JSON 文档不该出现在 stderr 上: %q", sweepHead(oc.errOut))
			}
		})
	}
}
