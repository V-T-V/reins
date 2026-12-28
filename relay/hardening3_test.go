package main

// 2026-12-17 第三轮复查的回归测试(主会话自审)。
//
// 每个测试对应一处逐行确认过的缺陷,修前红、修后绿。与 tenant_isolation_test.go /
// tenant_hardening2_test.go 共用辅助函数(isoRequest / isoWantCode / h2Dial …)。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// h3SSE 一条流式事件。
type h3SSE struct {
	event, data string
}

// h3StreamTask POST /api/tasks/stream 并把 SSE 读到流结束。Agent 不回结果时流会挂到
// task.timeout+10s(下限 10s),调用方应让 Agent 在另一个 goroutine 里回结果。
func h3StreamTask(t *testing.T, srv *httptest.Server, token string, body any) (int, []h3SSE, string) {
	t.Helper()
	buf, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/tasks/stream", bytes.NewReader(buf))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream 请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw := new(bytes.Buffer)
		_, _ = raw.ReadFrom(resp.Body)
		return resp.StatusCode, nil, raw.String()
	}
	var events []h3SSE
	event, data := "", ""
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if data != "" {
				data += "\n"
			}
			data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		case line == "":
			if event != "" || data != "" {
				events = append(events, h3SSE{event, data})
			}
			event, data = "", ""
		}
	}
	return resp.StatusCode, events, ""
}

// h3WaitAudit 轮询审计查询,直到 substr 出现(审计是异步落盘)。
func h3WaitAudit(t *testing.T, srv *httptest.Server, substr string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		q := isoRequest(t, srv, "GET", "/api/audit/query", isoAdmin, nil)
		if strings.Contains(q.raw, substr) {
			return q.raw
		}
		if time.Now().After(deadline) {
			return q.raw
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// h3Events 把事件序列压成 "a,b,c" 便于断言。
func h3Events(events []h3SSE) string {
	names := make([]string, 0, len(events))
	for _, e := range events {
		names = append(names, e.event)
	}
	return strings.Join(names, ",")
}

// TestStreamTaskAuditsSubmitAndBlock 流式端点与 POST /api/tasks 审计口径一致:
// 提交记 task_submitted(带提交者),策略拦截记 task_blocked。
// 修前:整条链路一条审计都没有——经流式端点执行的任务查不到是谁提交的,
// 拦截事件也不进审计与「拦截」计数。
func TestStreamTaskAuditsSubmitAndBlock(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	tp := h2Dial(t, srv, isoAcmeOp, "acme-s1", map[string]string{"env": "prod"})
	isoWaitOnline(t, r, "acme-s1", true)

	type out struct {
		code int
		ev   []h3SSE
		raw  string
	}
	done := make(chan out, 1)
	go func() {
		code, ev, raw := h3StreamTask(t, srv, isoAcmeOp, isoTaskBody("h3-stream-ok", "acme-s1"))
		done <- out{code, ev, raw}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !func() bool {
		log, _ := tp.snapshot()
		return h2HasPrefix(log, "TASK_REQUEST id=h3-stream-ok")
	}() {
		if time.Now().After(deadline) {
			t.Fatal("Agent 没收到流式任务")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if raw := h3WaitAudit(t, srv, "h3-stream-ok"); !strings.Contains(raw, "task_submitted") {
		t.Errorf("流式提交应记 task_submitted: %.300s", raw)
	}
	tp.result("acme-s1", "h3-stream-ok", "done")
	got := <-done
	if got.code != http.StatusOK || !strings.Contains(h3Events(got.ev), "task_submitted") || !strings.Contains(h3Events(got.ev), "task_result") {
		t.Errorf("流式响应异常: code=%d events=%s raw=%.200s", got.code, h3Events(got.ev), got.raw)
	}

	// 策略拦截:403 + task_blocked 审计(与 POST /api/tasks 同)
	bad := isoTaskBody("h3-stream-bad", "acme-s1")
	bad["payload"] = map[string]any{"command": "Format-Volume -DriveLetter C"}
	code, _, raw := h3StreamTask(t, srv, isoAcmeOp, bad)
	if code != http.StatusForbidden {
		t.Errorf("高危命令应 403,实际 %d (%.200s)", code, raw)
	}
	if q := h3WaitAudit(t, srv, "h3-stream-bad"); !strings.Contains(q, "task_blocked") {
		t.Errorf("流式端点的策略拦截应记 task_blocked: %.300s", q)
	}
}

// TestStreamTaskOfflineQueuesInsteadOfError Agent 离线时,流式端点把任务落盘排队(与
// POST /api/tasks 的 202 语义一致),并明确告知调用方「已排队」。修前:任务已落盘,
// 却回 `error: agent 离线`——客户端以为失败了,任务却会在 Agent 上线后执行。
func TestStreamTaskOfflineQueuesInsteadOfError(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	conns := isoRegister(t, r, srv) // acme-01 / acme-02 / globex-01 / admin-01
	conns["admin-01"].CloseNow()
	conns["globex-01"].CloseNow()
	isoWaitOnline(t, r, "admin-01", false)
	isoWaitOnline(t, r, "globex-01", false)

	code, ev, raw := h3StreamTask(t, srv, isoAdmin, isoTaskBody("h3-stream-off", "admin-01"))
	_ = code
	if strings.Contains(h3Events(ev), "error") || strings.Contains(raw, "error") {
		t.Errorf("离线不应再回 error 事件: events=%s raw=%.200s", h3Events(ev), raw)
	}
	if !strings.Contains(h3Events(ev), "task_queued") {
		t.Errorf("离线应回 task_queued: events=%s raw=%.200s", h3Events(ev), raw)
	}
	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/tasks/h3-stream-off", isoAdmin, nil), http.StatusOK, "排队任务应可查到")
	if st := h2TaskField(t, res, "status"); st != StatusPending {
		t.Errorf("排队任务状态应为 pending,实际 %v", st)
	}
	if q := h3WaitAudit(t, srv, "h3-stream-off"); !strings.Contains(q, "queued(offline)") {
		t.Errorf("离线排队应记审计 task_submitted queued(offline): %.300s", q)
	}
}

// TestStreamTaskViewerAlwaysRefused viewer 对流式端点一律 403:不因目标 Agent 属于别的租户 /
// 不存在而变成 404(不向 viewer 泄漏 Agent 是否存在,与 POST /api/tasks 同)。既有的角色中间件
// 已经拒绝(默认拒绝清单里就有它);handler 里另有一道同样的检查,直接挂载时不依赖中间件。
func TestStreamTaskViewerAlwaysRefused(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	V := isoGlobView
	for _, c := range []struct{ id, agent, what string }{
		{"h3-view-1", "acme-01", "viewer 流式下发到别家 Agent"},
		{"h3-view-2", "agent-nope-00", "viewer 流式下发到不存在的 Agent"},
		{"h3-view-3", "globex-01", "viewer 流式下发到本租户 Agent"},
	} {
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/stream", V, isoTaskBody(c.id, c.agent)), http.StatusForbidden, c.what)
	}
}

// TestStreamTaskFastResultIsNotMissed Agent 在收到任务的瞬间就回结果时,流式端点必须把
// task_result 推给客户端(订阅必须发生在投递之前)。
func TestStreamTaskFastResultIsNotMissed(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	// 不用 h2Dial:它自带常驻读协程,而这里要由测试自己读帧并立刻回结果(一条连接同时只能有一个读者)
	c := isoDial(t, srv, isoAcmeOp, "acme-fast", map[string]string{"env": "prod"})
	isoWaitOnline(t, r, "acme-fast", true)
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, data, err := c.Read(ctx)
			cancel()
			if err != nil {
				return
			}
			var f struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			}
			if json.Unmarshal(data, &f) != nil || f.Type != proto.TypeTaskRequest {
				continue
			}
			var tk struct {
				TaskID string `json:"task_id"`
			}
			_ = json.Unmarshal(f.Payload, &tk)
			env, _ := proto.NewEnvelope(proto.TypeTaskResult, "h3", "relay", proto.TaskResult{TaskID: tk.TaskID, Success: true, Stdout: "fast", ExitCode: 0})
			wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = c.Write(wctx, websocket.MessageText, mustJSON(env))
			wcancel()
		}
	}()
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("h3-fast-%d", i)
		body := isoTaskBody(id, "acme-fast")
		body["timeout"] = 0 // 流式端点最少等 10s;漏掉结果就会拖到超时
		start := time.Now()
		done := make(chan []h3SSE, 1)
		go func() {
			_, ev, _ := h3StreamTask(t, srv, isoAcmeOp, body)
			done <- ev
		}()
		var ev []h3SSE
		select {
		case ev = <-done:
		case <-time.After(8 * time.Second):
			t.Fatalf("第 %d 个任务: 8 秒内流没结束", i)
		}
		if !strings.Contains(h3Events(ev), "task_result") {
			t.Fatalf("第 %d 个任务: 流结束了却没收到 task_result: %s", i, h3Events(ev))
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("第 %d 个任务: 耗时 %v,疑似漏掉结果后等到超时", i, time.Since(start).Round(time.Millisecond))
		}
	}
}

// h3WaitTaskPrefix 在超时内读帧,直到看到 task_id 带给定前缀的 task_request。
func h3WaitTaskPrefix(c *websocket.Conn, timeout time.Duration, prefix string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return false
		}
		var f struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(data, &f) == nil && f.Type == proto.TypeTaskRequest {
			var task struct {
				TaskID string `json:"task_id"`
			}
			if json.Unmarshal(f.Payload, &task) == nil && strings.HasPrefix(task.TaskID, prefix) {
				return true
			}
		}
	}
}

func h3CronBody(agentID string, extra map[string]any) map[string]any {
	body := map[string]any{"cron_expr": "@every 1s", "task_type": proto.TaskPowerShell, "agent_id": agentID,
		"payload": map[string]any{"command": "Get-Date"}, "timeout": 5}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// TestCronNewRuleIsEnabledByDefault 实证(修前红):AddRule 先把 CreatedAt 覆盖成当前时间,再用
// 「CreatedAt == 0」判断是不是新规则——判断永远不成立。请求体不带 enabled(CLI 的 cron add 就
// 不带)的规则落库是禁用态,永不触发,而 CLI 照样打印「已创建定时任务」。
func TestCronNewRuleIsEnabledByDefault(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	conns := isoRegister(t, r, srv)
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", nil)), http.StatusCreated, "新建 cron 规则(不带 enabled)")
	if en, _ := res.body["enabled"].(bool); !en {
		t.Errorf("新规则应默认启用,响应: %.200s", res.raw)
	}
	if !h3WaitTaskPrefix(conns["acme-01"], 3*time.Second, "cron-") {
		t.Error("3 秒内 Agent 没收到 cron 派生的任务(规则没有触发)")
	}

	// 显式禁用:不触发
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-02", map[string]any{"enabled": false})), http.StatusCreated, "新建禁用规则")
	if h3WaitTaskPrefix(conns["acme-02"], 2500*time.Millisecond, "cron-") {
		t.Error("禁用的规则不得触发")
	}
}

// TestCronRuleIDDuplicateRejected 实证(修前红):规则 ID 重复不查、直接按 ID 覆盖——
// 别的租户用同一个 ID 提交,就把人家的定时任务换成了自己的命令;旧 cron 条目不摘、
// 新的再加一条,同一规则每次到点触发两遍。
func TestCronRuleIDDuplicateRejected(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	conns := isoRegister(t, r, srv)
	mine := h3CronBody("acme-01", map[string]any{"id": "h3-shared", "payload": map[string]any{"command": "Write-Output acme"}})
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, mine), http.StatusCreated, "acme 建规则")

	// 别的租户用同一 ID:拒绝
	theirs := h3CronBody("globex-01", map[string]any{"id": "h3-shared", "payload": map[string]any{"command": "Write-Output globex"}})
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoGlobOp, theirs), http.StatusConflict, "globex 用 acme 的规则 ID 提交")
	// 本租户重复 / 全局 admin 重复:同样拒绝
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, mine), http.StatusConflict, "同租户重复 ID")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAdmin, mine), http.StatusConflict, "全局 admin 重复 ID")

	// 原规则没被改动:仍是 acme 的、目标与命令都是原来的
	q := isoRequest(t, srv, "GET", "/api/crons", isoAcmeOp, nil)
	raw, _ := json.Marshal(q.body["crons"])
	if !strings.Contains(string(raw), `"agent_id":"acme-01"`) || !strings.Contains(string(raw), "Write-Output acme") || strings.Contains(string(raw), "globex") {
		t.Errorf("acme 的规则被改动了: %s", raw)
	}
	// 原规则照常触发,而且每秒只派生一条任务(旧实现重复添加同一 ID 会在 cron 引擎里
	// 留下两条条目,同一规则每次到点各触发一遍)
	if !h3WaitTaskPrefix(conns["acme-01"], 3*time.Second, "cron-h3-shared-") {
		t.Fatal("原规则应照常触发")
	}
	seen := map[string]bool{}
	ctx, cancel := context.WithTimeout(context.Background(), 1600*time.Millisecond)
	defer cancel()
	for {
		_, data, err := conns["acme-01"].Read(ctx)
		if err != nil {
			break // 读超时:这段时间内的帧都看完了
		}
		var f struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(data, &f) != nil || f.Type != proto.TypeTaskRequest {
			continue
		}
		var task struct {
			TaskID string `json:"task_id"`
		}
		_ = json.Unmarshal(f.Payload, &task)
		if seen[task.TaskID] {
			t.Errorf("任务 %s 在同一秒内被派生了两次:cron 条目重复", task.TaskID)
			break
		}
		seen[task.TaskID] = true
	}
}

// TestCronRuleIDAndExprValidated 规则 ID 只允许字母数字 . _ -(它进 URL 路径与 bbolt 键);
// cron 表达式在落库之前校验——此前表达式非法时规则照样 201,只是永不触发。
func TestCronRuleIDAndExprValidated(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	for _, bad := range []string{"a/b", "a b", ".", "..", "...", "x\ny", "中文", strings.Repeat("x", 65)} {
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": bad})), http.StatusBadRequest, "非法规则 ID "+fmt.Sprintf("%q", bad))
	}
	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"id": "job.1_v2-x"})), http.StatusCreated, "合法规则 ID")
	if res.body["id"] != "job.1_v2-x" {
		t.Errorf("ID 应原样保留: %v", res.body["id"])
	}
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"cron_expr": "every tuesday lunch"})), http.StatusBadRequest, "非法 cron 表达式")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"cron_expr": "61 * * * *"})), http.StatusBadRequest, "分字段越界")
	// 引擎是标准 5 字段解析器。CLI 此前的帮助文案举的是 6 字段的例子('0 */5 * * * *'),
	// 照着填会被引擎拒绝——而旧实现对非法表达式照样落库返回 201,只是永不触发。
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"cron_expr": "0 */5 * * * *"})), http.StatusBadRequest, "6 字段表达式(CLI 旧帮助文案的例子)")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"cron_expr": "*/5 * * * *"})), http.StatusCreated, "每 5 分钟(5 字段)")
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp, h3CronBody("acme-01", map[string]any{"cron_expr": "*/30 * * * *"})), http.StatusCreated, "每 30 分钟")
	// 非法表达式没有落库
	if q := isoRequest(t, srv, "GET", "/api/crons", isoAcmeOp, nil); strings.Contains(q.raw, "every tuesday") || strings.Contains(q.raw, "0 */5 * * * *") {
		t.Errorf("非法表达式不应落库: %.200s", q.raw)
	}
}
