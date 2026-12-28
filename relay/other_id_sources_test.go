package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// Relay 进程内其余「用时钟当 ID」的地方(第五轮第三批收尾):批量作业 / DAG 作业 / shell 会话 / 上传与下载的兜底 transfer_id。
// 它们不是落盘的任务记录,撞号不会互相覆盖,但会在进程内的登记表里顶掉前一个(批量的进度查不到、两个终端会话共用一个 ID、
// 两次传输的分片混在一起)。Windows 上 time.Now 连续调用常拿到同一个值——同时来的两个请求就会撞。全部改走 uniqueNano;
// 这里把序号钉成一个定值起的递增序列,逐个入口验 ID 里的号。

const nanoBase = 1_000_000_000_000

// nanoOf 取 ID 里「前缀 + 数字」的那个数字,并要求它落在钉住的序列附近。
// (留一点余量:别的用例留下的后台 goroutine 可能也取过号)
func nanoOf(t *testing.T, what, prefix, id string) {
	t.Helper()
	rest := strings.TrimPrefix(id, prefix)
	if rest == id {
		t.Fatalf("%s 应以 %s 开头,实际 %q", what, prefix, id)
	}
	n, err := strconv.ParseInt(strings.SplitN(rest, "-", 2)[0], 10, 64)
	if err != nil || n < nanoBase || n >= nanoBase+1000 {
		t.Fatalf("%s 里的号应来自 uniqueNano(钉在 %d 附近的递增序列),实际 %q", what, nanoBase, id)
	}
}

// frameAgent 记录收到的控制帧(传输 init / shell_open)里的 ID;任务一律立刻完成;传输一律拒绝——这里只看 ID,不走完整传输。
type frameAgent struct {
	t        *testing.T
	id       string
	c        *websocket.Conn
	ctx      context.Context
	mu       sync.Mutex
	inits    []string
	sessions []string
	done     bool
}

func dialFrameAgent(t *testing.T, srv *httptest.Server, id string, tags map[string]string) *frameAgent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/agent", nil) //nolint:bodyclose // 成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("Agent %s 连接失败: %v", id, err)
	}
	a := &frameAgent{t: t, id: id, c: c, ctx: ctx}
	t.Cleanup(func() {
		a.mu.Lock()
		a.done = true
		a.mu.Unlock()
		c.CloseNow()
	})
	a.send(proto.TypeRegister, proto.Register{AgentID: id, Hostname: "fake", OS: "windows/amd64",
		Capabilities: []string{proto.TaskPowerShell, "file", proto.CapShell}, Tags: tags})
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var env proto.Envelope
			if json.Unmarshal(data, &env) != nil {
				continue
			}
			switch env.Type {
			case proto.TypeTaskRequest:
				var task proto.TaskRequest
				if env.Decode(&task) != nil {
					continue
				}
				a.send(proto.TypeTaskResult, proto.TaskResult{TaskID: task.TaskID, Success: true})
			case proto.TypeFileTransferInit:
				var init proto.FileTransferInit
				if env.Decode(&init) != nil {
					continue
				}
				a.mu.Lock()
				a.inits = append(a.inits, init.TransferID)
				a.mu.Unlock()
				a.send(proto.TypeFileTransferReady, proto.FileTransferReady{TransferID: init.TransferID, Accepted: false, Reason: "fake"})
			case proto.TypeShellOpen:
				var open proto.ShellOpen
				if env.Decode(&open) != nil {
					continue
				}
				a.mu.Lock()
				a.sessions = append(a.sessions, open.SessionID)
				a.mu.Unlock()
			}
		}
	}()
	return a
}

func (a *frameAgent) send(typ string, payload any) {
	env, err := proto.NewEnvelope(typ, a.id, "relay", payload)
	if err != nil {
		a.t.Errorf("构造 %s 失败: %v", typ, err)
		return
	}
	b, _ := json.Marshal(env)
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.c.Write(wctx, websocket.MessageText, b); err != nil {
		a.mu.Lock()
		done := a.done
		a.mu.Unlock()
		if !done {
			a.t.Errorf("发送 %s 失败: %v", typ, err)
		}
	}
}

// waitInits 等到 Agent 收满 n 个传输 init,返回它们的 transfer_id。
func (a *frameAgent) waitInits(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		got := append([]string{}, a.inits...)
		a.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("Agent 应收到 %d 个传输 init,实际 %d 个", n, len(got))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// postJSONBody 发一次 JSON POST,回状态码与响应体。
func postJSONBody(t *testing.T, srv *httptest.Server, path string, body any) (int, map[string]any) {
	t.Helper()
	buf, _ := json.Marshal(body)
	resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(buf))
	if err != nil {
		t.Fatalf("POST %s 失败: %v", path, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// newIDRelay 起一台带持久化的 Relay 和一台带 env=prod 标签的假 Agent。
func newIDRelay(t *testing.T) (*Relay, *httptest.Server, *frameAgent) {
	t.Helper()
	r, srv, _ := newBacklogRelay(t)
	a := dialFrameAgent(t, srv, "job-agent", map[string]string{"env": "prod"})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("job-agent") != nil })
	return r, srv, a
}

// waitDone 等一个后台作业(批量 / DAG)跑完——别让它的 goroutine 活到 store 关闭之后。
func waitDone(t *testing.T, what string, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s 没在 10 秒内结束", what)
	}
}

func TestOtherRelayIDsGoThroughUniqueNano(t *testing.T) {
	t.Run("批量作业", func(t *testing.T) {
		r, srv, _ := newIDRelay(t)
		pinNanoSeries(t, nanoBase)
		code, body := postJSONBody(t, srv, "/api/batch", map[string]any{
			"tag": "env=prod", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}})
		if code != http.StatusAccepted {
			t.Fatalf("批量下发应 202,实际 %d: %v", code, body)
		}
		id, _ := body["batch_id"].(string)
		nanoOf(t, "批量作业 ID", "b-", id)
		if tb, ok := r.batches.Load(id); ok {
			waitDone(t, "批量", tb.(*trackedBatch).done)
		}
	})

	t.Run("DAG 作业", func(t *testing.T) {
		r, srv, _ := newIDRelay(t)
		pinNanoSeries(t, nanoBase)
		code, body := postJSONBody(t, srv, "/api/dag", map[string]any{"name": "flow", "nodes": []map[string]any{
			{"id": "n1", "tag": "env=prod", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}, "timeout": 5},
		}})
		if code != http.StatusAccepted {
			t.Fatalf("DAG 提交应 202,实际 %d: %v", code, body)
		}
		id, _ := body["dag_id"].(string)
		nanoOf(t, "DAG 作业 ID", "dag-", id)
		if td, ok := r.dags.Load(id); ok {
			waitDone(t, "DAG", td.(*trackedDAG).done)
		}
	})

	t.Run("shell 会话", func(t *testing.T) {
		_, srv, a := newIDRelay(t)
		pinNanoSeries(t, nanoBase)
		code, body := postJSONBody(t, srv, "/api/shell/open", map[string]any{"agent_id": "job-agent", "cols": 120, "rows": 30})
		if code != http.StatusOK {
			t.Fatalf("打开会话应 200,实际 %d: %v", code, body)
		}
		id, _ := body["session_id"].(string)
		nanoOf(t, "shell 会话 ID", "shell-", id)
		// 下发给 Agent 的是同一个 ID
		deadline := time.Now().Add(3 * time.Second)
		for {
			a.mu.Lock()
			n := len(a.sessions)
			a.mu.Unlock()
			if n >= 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("Agent 没收到 shell_open")
			}
			time.Sleep(5 * time.Millisecond)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.sessions[0] != id {
			t.Fatalf("下发给 Agent 的会话 ID 是 %q,回给调用方的是 %q", a.sessions[0], id)
		}
	})

	t.Run("上传没带 transfer_id", func(t *testing.T) {
		_, srv, a := newIDRelay(t)
		pinNanoSeries(t, nanoBase)
		content := "abc"
		resp, err := http.Post(srv.URL+"/api/transfer/upload?agent_id=job-agent&path=ws%2Fblob.bin&size=3&sha256="+
			strings.Repeat("0", 64), "application/octet-stream", strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		// 假 Agent 的拒绝原因是一句「fake」,不是策略拦截:2026-12-24 起状态码按拒绝的种类来,这种记 500。
		// 这里只关心请求被拒、init 带着 Relay 生成的 ID 到了 Agent。
		if resp.StatusCode < 400 {
			t.Fatalf("假 Agent 拒绝后应回一个拒绝状态码,实际 %d", resp.StatusCode)
		}
		nanoOf(t, "上传的 transfer_id", "xfer-", a.waitInits(t, 1)[0])
	})

	t.Run("下载没带 transfer_id", func(t *testing.T) {
		_, srv, a := newIDRelay(t)
		pinNanoSeries(t, nanoBase)
		resp, err := http.Post(srv.URL+"/api/transfer/download?agent_id=job-agent&path=ws%2Fblob.bin", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode < 400 { // 同上:原因不是策略拦截,状态码不再是 403
			t.Fatalf("假 Agent 拒绝后应回一个拒绝状态码,实际 %d", resp.StatusCode)
		}
		nanoOf(t, "下载的 transfer_id", "xfer-", a.waitInits(t, 1)[0])
	})
}
