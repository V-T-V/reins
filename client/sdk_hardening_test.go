package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// SDK 加固的用例:假 Relay 记录每个下发的任务与请求体。
// 覆盖:命令按 Agent 平台选方言、Linux 上的系统体检、任务 ID 并发不重复、删除凭据失败要报错、
// 错误带 Relay 的原因、任务被取消不是「超时」、终态没有结果不算成功、上传带大小与校验和且不被
// http 客户端的总超时掐断。

// sdkRelay 记录请求的假 Relay。agent 列表、任务状态与结果可以按用例改。
type sdkRelay struct {
	t *testing.T
	// mu 保护下面所有字段(假 Relay 的处理器跑在服务端的 goroutine 里)
	mu        sync.Mutex
	srv       *httptest.Server
	tasks     []proto.TaskRequest // POST /api/tasks 与 POST /api/tasks/stream 收到的每个任务
	agents    []proto.Register    // GET /api/agents 回的列表
	status    string              // GET /api/tasks/{id} 回的状态
	result    *proto.TaskResult   // 任务结果;nil 就回 null
	uploadQ   string              // POST /api/transfer/upload 收到的 query
	uploadN   int                 // 收到几次上传
	uploadLen int                 // 收到的 body 长度
	// downloadIDs:POST /api/transfer/download 每次收到的 transfer_id
	downloadIDs []string
	// other 在内置路由之前调用;返回 true 表示这个请求已经处理完
	other func(w http.ResponseWriter, req *http.Request) bool
}

func newSDKRelay(t *testing.T, agents []proto.Register) *sdkRelay {
	t.Helper()
	r := &sdkRelay{t: t, agents: agents, status: "completed"}
	r.result = &proto.TaskResult{TaskID: "x", Success: true, Stdout: "ok"}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *sdkRelay) client() *Client { return New(r.srv.URL, "tok") }

func (r *sdkRelay) serve(w http.ResponseWriter, req *http.Request) {
	if r.other != nil && r.other(w, req) {
		return
	}
	switch {
	case req.Method == "GET" && req.URL.Path == "/api/agents":
		r.mu.Lock()
		defer r.mu.Unlock()
		writeJSONOK(w, map[string]any{"agents": r.agents, "count": len(r.agents)})
	case req.Method == "POST" && (req.URL.Path == "/api/tasks" || req.URL.Path == "/api/tasks/stream"):
		var task proto.TaskRequest
		if err := json.NewDecoder(req.Body).Decode(&task); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "bad json")
			return
		}
		r.mu.Lock()
		r.tasks = append(r.tasks, task)
		result := r.result
		r.mu.Unlock()
		if req.URL.Path == "/api/tasks" {
			writeJSONOK(w, map[string]any{"task_id": task.TaskID, "status": "dispatched"})
			return
		}
		// 流式端点:直接推一个结果事件
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		data, _ := json.Marshal(map[string]any{"data": result})
		fmt.Fprintf(w, "event: task_result\ndata: %s\n\n", data)
	case req.Method == "GET" && strings.HasPrefix(req.URL.Path, "/api/tasks/"):
		r.mu.Lock()
		defer r.mu.Unlock()
		var res any
		if r.result != nil {
			res = r.result
		}
		writeJSONOK(w, map[string]any{"task": map[string]any{"status": r.status}, "result": res})
	case req.Method == "POST" && req.URL.Path == "/api/transfer/upload":
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.uploadN++
		r.uploadQ = req.URL.RawQuery
		r.uploadLen = len(body)
		r.mu.Unlock()
		writeJSONOK(w, map[string]any{"ok": true})
	case req.Method == "POST" && req.URL.Path == "/api/transfer/download":
		r.mu.Lock()
		r.downloadIDs = append(r.downloadIDs, req.URL.Query().Get("transfer_id"))
		n := len(r.downloadIDs)
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprintf(w, "payload-%d", n)
	default:
		writeJSONErr(w, http.StatusNotFound, "no route: "+req.Method+" "+req.URL.Path)
	}
}

// downloadIDsSoFar 迄今收到过的下载请求的 transfer_id。
func (r *sdkRelay) downloadIDsSoFar() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.downloadIDs...)
}

func writeJSONOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeJSONErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (r *sdkRelay) received() []proto.TaskRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]proto.TaskRequest(nil), r.tasks...)
}

// sdkAgents "id@os" 列表 → Register 列表。
func sdkAgents(ids ...string) []proto.Register {
	out := make([]proto.Register, 0, len(ids))
	for _, s := range ids {
		id, osName, _ := strings.Cut(s, "@")
		out = append(out, proto.Register{AgentID: id, OS: osName})
	}
	return out
}

// taskOf 取下发给某个 Agent 的第 n 个任务(0 起)。
func taskOf(t *testing.T, tasks []proto.TaskRequest, agentID string, n int) proto.TaskRequest {
	t.Helper()
	var hits []proto.TaskRequest
	for _, task := range tasks {
		if task.AgentID == agentID {
			hits = append(hits, task)
		}
	}
	if len(hits) <= n {
		t.Fatalf("下发给 %s 的任务只有 %d 个,要第 %d 个;收到的全部: %+v", agentID, len(hits), n, tasks)
	}
	return hits[n]
}

func payloadField(t *testing.T, payload json.RawMessage, field string) string {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatalf("payload %s 不是 JSON: %v", payload, err)
	}
	s, _ := p[field].(string)
	return s
}

// RunCommand 按 Agent 的平台选任务类型:Windows 与平台未知的 → powershell,其余 → sh 脚本。
// 修前一律 powershell——Linux / macOS 的 Agent 没有 PowerShell 执行器,一律被拒。
func TestSDKRunCommandPicksTheAgentDialect(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("win1@windows/amd64", "lin1@linux/amd64", "mac1@darwin/arm64"))
	for _, c := range []struct{ agent, wantType, wantLang string }{
		{"win1", "powershell", ""},
		{"lin1", "script", "sh"},
		{"mac1", "script", "sh"},
		{"ghost", "powershell", ""}, // 不在列表里的 Agent 平台未知,维持 powershell
	} {
		if _, err := fr.client().RunCommand(c.agent, "echo hi", 5); err != nil {
			t.Fatalf("%s: RunCommand: %v", c.agent, err)
		}
		task := taskOf(t, fr.received(), c.agent, 0)
		if task.Type != c.wantType {
			t.Errorf("%s: 任务类型 = %s, want %s", c.agent, task.Type, c.wantType)
		}
		if c.wantLang != "" && payloadField(t, task.Payload, "lang") != c.wantLang {
			t.Errorf("%s: 脚本语言 = %q, want %q(payload %s)", c.agent, payloadField(t, task.Payload, "lang"), c.wantLang, task.Payload)
		}
	}
}

func TestSDKStreamCommandPicksTheAgentDialect(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("lin1@linux/amd64", "win1@windows/amd64"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, c := range []struct{ agent, wantType string }{{"lin1", "script"}, {"win1", "powershell"}} {
		if _, err := fr.client().StreamCommand(ctx, c.agent, "echo hi", 5, nil); err != nil {
			t.Fatalf("%s: StreamCommand: %v", c.agent, err)
		}
		if task := taskOf(t, fr.received(), c.agent, 0); task.Type != c.wantType {
			t.Errorf("%s: 任务类型 = %s, want %s", c.agent, task.Type, c.wantType)
		}
	}
}

// 平台查不到(列表接口报错 / Agent 不在列表里)时退回 powershell——不让原本能用的调用因为多出来的这次查询而失败。
func TestSDKDialectFallsBackWhenThePlatformIsUnknown(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("lin1@linux/amd64"))
	fr.other = func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == "GET" && req.URL.Path == "/api/agents" {
			writeJSONErr(w, http.StatusForbidden, "这个凭据不能看 agent 列表")
			return true
		}
		return false
	}
	if _, err := fr.client().RunCommand("lin1", "echo hi", 5); err != nil {
		t.Fatalf("列表查不到时 RunCommand 应照常下发(按未知平台): %v", err)
	}
	if task := taskOf(t, fr.received(), "lin1", 0); task.Type != "powershell" {
		t.Errorf("任务类型 = %s, want powershell(平台未知)", task.Type)
	}
}

// 非 Windows 的 Agent 上,系统体检发的是 sh 脚本,结果字段与 Windows 版相同。
func TestSDKSysinfoOnNonWindowsAgent(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("lin1@linux/amd64", "win1@windows/amd64"))
	fr.result = &proto.TaskResult{Success: true, Stdout: `{"hostname":"l1","os":"Ubuntu 24.04","cpu":3.5,"memTotal":15800,"memFree":9000}`}
	for _, c := range []struct{ agent, wantType string }{{"lin1", "script"}, {"win1", "powershell"}} {
		info, err := fr.client().Sysinfo(c.agent)
		if err != nil {
			t.Fatalf("%s: Sysinfo: %v", c.agent, err)
		}
		if info["hostname"] != "l1" {
			t.Errorf("%s: 体检结果不对: %+v", c.agent, info)
		}
		task := taskOf(t, fr.received(), c.agent, 0)
		if task.Type != c.wantType {
			t.Errorf("%s: 任务类型 = %s, want %s", c.agent, task.Type, c.wantType)
		}
		if c.agent == "lin1" {
			content := payloadField(t, task.Payload, "content")
			if content == "" {
				t.Fatalf("sh 体检脚本的 payload 不对: %s", task.Payload)
			}
			if strings.Contains(content, "Get-CimInstance") || strings.Contains(content, "$env:") {
				t.Errorf("发给 Linux Agent 的体检脚本里还有 PowerShell:%s", content)
			}
		}
	}
}

// 体检失败时说清原因(退出码与 stderr),不是一句「sysinfo 失败」。
func TestSDKSysinfoFailureSaysWhy(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("lin1@linux/amd64"))
	fr.result = &proto.TaskResult{Success: false, ExitCode: 127, Stderr: "sh: 1: hostname: not found", Error: "exit 127"}
	_, err := fr.client().Sysinfo("lin1")
	if err == nil {
		t.Fatal("体检失败应报错")
	}
	if !strings.Contains(err.Error(), "127") || !strings.Contains(err.Error(), "hostname: not found") {
		t.Errorf("错误里应有退出码与 stderr,实际 %q", err)
	}
}

// 并发下发 200 个任务,任务 ID 不能重复(修前用纳秒戳,Windows 上时钟粒度粗,会撞号——Relay 回 409)。
func TestSDKTaskIDsAreUniqueUnderConcurrency(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("a1@windows/amd64"))
	c := fr.client()
	const n = 200
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Tasks().Run("a1", "powershell", json.RawMessage(`{"command":"echo hi"}`), 5)
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("Run: %v", err)
	}
	seen := map[string]bool{}
	for _, task := range fr.received() {
		if seen[task.TaskID] {
			t.Errorf("任务 ID 重复: %s", task.TaskID)
		}
		seen[task.TaskID] = true
	}
	if len(seen) != n {
		t.Errorf("200 个任务只有 %d 个不同的 ID", len(seen))
	}
}

// 删除凭据被拒 / 不存在时要报错(修前不看 HTTP 状态,一律当成功)。
func TestSDKSecretDeleteReportsFailure(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != "DELETE" || req.URL.Path != "/api/secrets/sec-1" {
				t.Errorf("请求形状不对: %s %s", req.Method, req.URL.Path)
			}
			if req.Header.Get("Authorization") != "Bearer tok" {
				t.Error("应带凭据")
			}
			writeJSONErr(w, code, "没有这个凭据")
		}))
		err := New(srv.URL, "tok").Secrets().Delete("sec-1")
		srv.Close()
		if err == nil {
			t.Errorf("HTTP %d: Delete 应报错", code)
			continue
		}
		if !strings.Contains(err.Error(), fmt.Sprint(code)) || !strings.Contains(err.Error(), "没有这个凭据") {
			t.Errorf("HTTP %d: 错误应带状态码与 Relay 的原因,实际 %q", code, err)
		}
	}
}

// SDK 的错误要带 Relay 返回的原因(修前只有「HTTP 403」)。
func TestSDKErrorsCarryTheRelayReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		writeJSONErr(w, http.StatusForbidden, `agent 拒绝: 路径不在 allowed_roots 内`)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	for _, c2 := range []struct {
		name string
		call func() error
	}{
		{"GET", func() error { _, err := c.Agents().List(); return err }},
		{"POST", func() error { return c.Power().Shutdown("a1", 0) }},
		{"DELETE", func() error { return c.Cron().Delete("r1") }},
		{"上传", func() error { return c.Files().Upload("a1", "/x", bytes.NewReader([]byte("hello"))) }},
	} {
		err := c2.call()
		if err == nil {
			t.Errorf("%s: 应报错", c2.name)
			continue
		}
		if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "不在 allowed_roots 内") {
			t.Errorf("%s: 错误应带状态码与原因,实际 %q", c2.name, err)
		}
	}
}

// 任务被取消:应当很快就返回「已取消」,而不是等到超时才说「任务超时」。
func TestSDKRunReturnsWhenTheTaskIsCancelled(t *testing.T) {
	fr := newSDKRelay(t, nil)
	fr.status, fr.result = "cancelled", nil
	start := time.Now()
	_, err := fr.client().Tasks().Run("a1", "powershell", json.RawMessage(`{"command":"echo hi"}`), 5)
	if err == nil {
		t.Fatal("被取消的任务应报错")
	}
	if !strings.Contains(err.Error(), "取消") {
		t.Errorf("应说明任务被取消,实际 %q", err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Errorf("被取消的任务 %v 才返回(超时窗口是 15 秒)", el)
	}
}

// 终态却没有结果:不算成功(修前返回 (nil, nil),MCP 那头会显示「ok」)。
func TestSDKRunDoesNotReturnNilWithoutAnError(t *testing.T) {
	for _, status := range []string{"failed", "completed"} {
		fr := newSDKRelay(t, nil)
		fr.status, fr.result = status, nil
		res, err := fr.client().Tasks().Run("a1", "powershell", json.RawMessage(`{"command":"echo hi"}`), 5)
		if err == nil || res != nil {
			t.Errorf("状态 %s 且没有结果: 应报错,实际 res=%+v err=%v", status, res, err)
		}
	}
}

// 上传要带文件大小与 SHA256(Agent 据此校验;修前两样都不带,传坏了也不知道)。
func TestSDKUploadSendsSizeAndChecksum(t *testing.T) {
	data := bytes.Repeat([]byte("reins-upload-payload\n"), 50_000) // 1.1MB
	sum := sha256.Sum256(data)
	for _, c := range []struct {
		name string
		r    func() io.Reader
	}{
		{"bytes.Reader", func() io.Reader { return bytes.NewReader(data) }},
		{"*os.File", func() io.Reader { return mustOpenTemp(t, data) }},
	} {
		fr := newSDKRelay(t, nil)
		if err := fr.client().Files().Upload("a1", "C:/ws/in.bin", c.r()); err != nil {
			t.Fatalf("%s: Upload: %v", c.name, err)
		}
		q, err := url.ParseQuery(fr.uploadQ)
		if err != nil {
			t.Fatalf("%s: query 不是合法的: %q", c.name, fr.uploadQ)
		}
		if q.Get("size") != fmt.Sprint(len(data)) {
			t.Errorf("%s: size = %q, want %d", c.name, q.Get("size"), len(data))
		}
		if q.Get("sha256") != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: sha256 = %q, want %s", c.name, q.Get("sha256"), hex.EncodeToString(sum[:]))
		}
		if fr.uploadLen != len(data) {
			t.Errorf("%s: 收到 %d 字节,发出去的是 %d", c.name, fr.uploadLen, len(data))
		}
	}
}

// 上传走流式那条连接,不受 http 客户端 60 秒总超时的约束(大文件在慢链路上 60 秒传不完;
// Relay 那头的上传上限是 30 分钟)。白盒:把带总超时的那个客户端的 Timeout 调到 200ms,
// 假 Relay 收完 body 后等 600ms 再回。
func TestSDKUploadIsNotBoundByTheShortClientTimeout(t *testing.T) {
	fr := newSDKRelay(t, nil)
	fr.other = func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != "POST" || req.URL.Path != "/api/transfer/upload" {
			return false
		}
		io.Copy(io.Discard, req.Body)
		time.Sleep(600 * time.Millisecond)
		writeJSONOK(w, map[string]any{"ok": true})
		return true
	}
	c := fr.client()
	c.http.Timeout = 200 * time.Millisecond
	if err := c.Files().Upload("a1", "/ws/in.bin", bytes.NewReader(bytes.Repeat([]byte("x"), 64*1024))); err != nil {
		t.Errorf("600ms 的上传不该被 200ms 的总超时掐断: %v", err)
	}
}

func mustOpenTemp(t *testing.T, data []byte) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "in-*.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// RunCommand 失败时错误带上远端 stderr 的第一行。修前只有「exit 127: exit exit status 127」——
// 不说明出了什么事(真实 Linux Agent 上 `Get-Date` 的报错在 stderr 里:sh: 1: Get-Date: not found)。
func TestSDKRunCommandFailureIncludesStderr(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("lin1@linux/amd64"))
	fr.result = &proto.TaskResult{Success: false, ExitCode: 127, Stderr: "sh: 1: Get-Date: not found", Error: "exit exit status 127"}
	out, err := fr.client().RunCommand("lin1", "Get-Date", 5)
	if err == nil || !strings.Contains(err.Error(), "127") || !strings.Contains(err.Error(), "Get-Date: not found") {
		t.Errorf("错误应带退出码与 stderr,实际 %v", err)
	}
	if out != "sh: 1: Get-Date: not found" {
		t.Errorf("失败时交回去的应是远端 stderr 原样,实际 %q", out)
	}
}
