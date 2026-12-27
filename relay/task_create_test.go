package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 任务 ID 的唯一性与「创建不覆盖」(第五轮第三批):调用方指定的 task_id 并发重复提交只能有一个成功;
// Relay 自己生成的任务 ID(power / cron …)不能撞。

// barrierStore 让并发的 N 个请求全部过完「查重」(GetTask)再往下走——查重与保存之间的窗口靠等是排不出来的。
// 在 Agent 连入**之前**换上(处理 Agent 帧的 goroutine 读 r.store);不恢复——收尾关的是原始 store。
type barrierStore struct {
	TaskStore
	armed atomic.Bool
	want  int32
	hits  atomic.Int32
	gate  chan struct{}
}

func (d *barrierStore) GetTask(taskID string) (*StoredTask, error) {
	out, err := d.TaskStore.GetTask(taskID)
	if d.armed.Load() {
		if d.hits.Add(1) == d.want {
			close(d.gate)
		}
		<-d.gate
	}
	return out, err
}

// postJSONCode 发一次 JSON POST,只回状态码(传输出错回 -1)。
func postJSONCode(srv *httptest.Server, path, token string, body any) int {
	buf, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", srv.URL+path, bytes.NewReader(buf))
	if err != nil {
		return -1
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return -1
	}
	resp.Body.Close()
	return resp.StatusCode
}

func taskBody(taskID, agentID, payload string) map[string]any {
	return map[string]any{"task_id": taskID, "type": proto.TaskPowerShell, "agent_id": agentID,
		"payload": map[string]any{"command": payload}, "timeout": 30}
}

// countTaskPrefix store 里 task_id 以某个前缀开头的记录数(按 ID 去重)。
func countTaskPrefix(s TaskStore, prefix string) int {
	seen := map[string]bool{}
	for _, st := range []string{StatusPending, StatusDispatched, StatusAcknowledged, StatusCompleted, StatusFailed, StatusCancelled} {
		ts, _ := s.ListTasksByStatus(st)
		for _, t := range ts {
			if strings.HasPrefix(t.Request.TaskID, prefix) {
				seen[t.Request.TaskID] = true
			}
		}
	}
	return len(seen)
}

// TestPostTaskSameIDConcurrentOnlyOneWins 同一个 task_id 并发提交 N 次:只能有一个成功,其余 409。
//
// 修前:查重是「先 GetTask、再 SaveTask」,两步之间没有互斥——N 个请求全部过查重、互相覆盖(SaveTask 无条件覆盖),
// 全部回 202;任务列表里只剩最后写入的那一份,别的提交者的命令没了却以为自己提交成功了。
func TestPostTaskSameIDConcurrentOnlyOneWins(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	const N = 8
	d := &barrierStore{TaskStore: s, want: N, gate: make(chan struct{})}
	r.store = d
	a := dialBacklogAgent(t, srv, "dup-agent", func(string) {})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("dup-agent") != nil })
	d.armed.Store(true)

	codes := make([]int, N)
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = postJSONCode(srv, "/api/tasks", "", taskBody("dup-1", "dup-agent", fmt.Sprintf("Write-Output %d", i)))
		}(i)
	}
	wg.Wait()
	d.armed.Store(false)

	ok, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusAccepted:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("意外的状态码 %d", c)
		}
	}
	if ok != 1 || conflict != N-1 {
		t.Fatalf("同一个 task_id 并发提交 %d 次:应恰好 1 个 202、%d 个 409,实际 %d 个 202、%d 个 409(全部:%v)", N, N-1, ok, conflict, codes)
	}
	// POST 返回时帧可能还在路上(响应写在 WS 写入返回之后、假 Agent 的读循环是另一个 goroutine):等它真收到再数
	waitBacklog(t, "Agent 没收到 dup-1 的下发", 3*time.Second, func() bool { return a.received("dup-1") >= 1 })
	if n := a.received("dup-1"); n != 1 {
		t.Fatalf("Agent 应恰好收到一条 dup-1 的下发,实际 %d 条", n)
	}
	if n := countTaskPrefix(s, "dup-1"); n != 1 {
		t.Fatalf("store 里应只有一条 dup-1,实际 %d 条", n)
	}
	got, _ := s.GetTask("dup-1")
	if got == nil || !strings.Contains(string(got.Request.Payload), "Write-Output ") {
		t.Fatalf("留下的应是其中一份提交,实际 %+v", got)
	}
}

// TestPostTaskSameIDAcrossTenantsConcurrentOnlyOneWins 两个租户各给自己的 Agent 提交同一个 task_id:
// 只有一个成功。修前两个都过查重、后写的把先写的覆盖掉——记录的归属租户跟着翻,
// 这正是查重(「用他人任务的 task_id 提交一次,对方记录就划进了自己租户」)要防的事,只是多了一个并发的窗口。
func TestPostTaskSameIDAcrossTenantsConcurrentOnlyOneWins(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	d := &barrierStore{TaskStore: r.store, want: 2, gate: make(chan struct{})}
	r.store = d
	isoRegister(t, r, srv)
	d.armed.Store(true)

	codes := make([]int, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		codes[0] = postJSONCode(srv, "/api/tasks", isoAcmeOp, taskBody("dup-x", "acme-01", "Get-Date"))
	}()
	go func() {
		defer wg.Done()
		codes[1] = postJSONCode(srv, "/api/tasks", isoGlobOp, taskBody("dup-x", "globex-01", "Get-Date"))
	}()
	wg.Wait()
	d.armed.Store(false)

	tokens := []string{isoAcmeOp, isoGlobOp}
	win := -1
	for i, c := range codes {
		switch c {
		case http.StatusAccepted:
			if win >= 0 {
				t.Fatalf("两个租户都提交成功了(状态码 %v)——记录只可能属于其中一个", codes)
			}
			win = i
		case http.StatusConflict:
		default:
			t.Fatalf("租户 %d 的提交回了 %d", i, c)
		}
	}
	if win < 0 {
		t.Fatalf("没有人成功(状态码 %v)", codes)
	}
	lose := 1 - win
	// 赢家的记录还是赢家自己的:赢家读得到,另一个租户读不到
	isoWantCode(t, isoRequest(t, srv, "GET", "/api/tasks/dup-x", tokens[win], nil), http.StatusOK, "赢家读自己的任务")
	if res := isoRequest(t, srv, "GET", "/api/tasks/dup-x", tokens[lose], nil); res.code == http.StatusOK {
		t.Fatalf("另一个租户读到了不属于它的任务: %.200s", res.raw)
	}
	agents := map[int]string{0: "acme-01", 1: "globex-01"}
	tenants := map[int]string{0: "acme", 1: "globex"}
	got, _ := d.TaskStore.GetTask("dup-x")
	if got == nil || got.Request.AgentID != agents[win] || got.Tenant != tenants[win] {
		t.Fatalf("记录应是赢家的(agent %s / 租户 %s),实际 agent %q / 租户 %q", agents[win], tenants[win], got.Request.AgentID, got.Tenant)
	}
}

// TestStreamTaskAndPostTaskWithSameIDOnlyOneWins 流式端点与普通端点抢同一个 task_id:同样只有一个成功。
func TestStreamTaskAndPostTaskWithSameIDOnlyOneWins(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	d := &barrierStore{TaskStore: s, want: 2, gate: make(chan struct{})}
	r.store = d
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "dup-agent", func(id string) { a.result(id) }) // 收到就完成:流式那条正常收尾
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("dup-agent") != nil })
	d.armed.Store(true)

	streamCode, postCode := 0, 0
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		postCode = postJSONCode(srv, "/api/tasks", "", taskBody("dup-s", "dup-agent", "Get-Date"))
	}()
	go func() {
		defer wg.Done()
		buf, _ := json.Marshal(taskBody("dup-s", "dup-agent", "Get-Date"))
		resp, err := http.Post(srv.URL+"/api/tasks/stream", "application/json", bytes.NewReader(buf))
		if err != nil {
			streamCode = -1
			return
		}
		io.Copy(io.Discard, resp.Body) //nolint:errcheck // 只要状态码
		resp.Body.Close()
		streamCode = resp.StatusCode
	}()
	wg.Wait()
	d.armed.Store(false)

	streamWon := streamCode == http.StatusOK && postCode == http.StatusConflict
	postWon := postCode == http.StatusAccepted && streamCode == http.StatusConflict
	if !streamWon && !postWon {
		t.Fatalf("流式(%d)与普通(%d)抢同一个 task_id:应一个成功、一个 409", streamCode, postCode)
	}
	// 两个请求都返回时帧可能还在路上:等假 Agent 真收到再数
	waitBacklog(t, "Agent 没收到 dup-s 的下发", 3*time.Second, func() bool { return a.received("dup-s") >= 1 })
	if n := a.received("dup-s"); n != 1 {
		t.Fatalf("Agent 应恰好收到一条 dup-s 的下发,实际 %d 条", n)
	}
	if n := countTaskPrefix(s, "dup-s"); n != 1 {
		t.Fatalf("store 里应只有一条 dup-s,实际 %d 条", n)
	}
}

// TestCronTaskIDsDoNotRepeatWithinTheSameSecond 同一条规则在同一秒里触发两次,是两条不同的任务。
//
// 修前 cron 的任务 ID 是「cron-<规则>-<时分秒>」:同一秒里两次触发 ID 相同,后一次 SaveTask 把前一次的记录
// 覆盖掉(前一次还在执行,记录却回到了 pending、再被投一次)。间隔型规则跑久了必然撞上。
func TestCronTaskIDsDoNotRepeatWithinTheSameSecond(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	dialBacklogAgent(t, srv, "cron-agent", func(string) {})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("cron-agent") != nil })
	sched := NewScheduler(s, r)
	rule := CronRule{ID: "every-second", AgentID: "cron-agent", TaskType: proto.TaskPowerShell,
		Payload: json.RawMessage(`{"command":"Get-Date"}`), Timeout: 30, CronExpr: "* * * * *"}
	// 到点执行会先确认规则还在库里(第五轮第四十批:规则删了就不该再建任务),所以规则要先建
	if err := sched.AddRule(rule); err != nil {
		t.Fatalf("建规则: %v", err)
	}

	sched.executeRule(rule)
	sched.executeRule(rule)

	if n := countTaskPrefix(s, "cron-every-second-"); n != 2 {
		t.Fatalf("同一秒里两次触发应是两条任务,store 里只有 %d 条", n)
	}
}

// TestPowerTaskIDsDoNotCollideWhenSubmittedTogether 同时提交 N 个电源操作:N 个不同的任务 ID。
//
// 修前 ID 是「power-<agent>-<纳秒戳>」:Windows 上 time.Now 连续调用常拿到同一个值(第四轮在 CLI 上实测
// 200 个里 56 个撞),同一时刻提交的几个操作 ID 相同、互相覆盖。Linux 上纳秒戳基本不撞——这条在 Linux 上是守卫。
func TestPowerTaskIDsDoNotCollideWhenSubmittedTogether(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := dialBacklogAgent(t, srv, "power-agent", func(string) {})
	// 电源操作只发给带 power_allowed 标签的 Agent(假 Agent 不会真的执行任何东西)
	a.send(proto.TypeRegister, proto.Register{AgentID: "power-agent", Hostname: "fake", OS: "windows/amd64",
		Capabilities: []string{proto.TaskPowerShell, proto.TaskPower}, Tags: map[string]string{PowerTagKey: PowerTagValue}})
	waitBacklog(t, "Agent 没拿到 power_allowed 标签", 3*time.Second, func() bool {
		return r.findAgentByID("power-agent") != nil && r.findAgentByID("power-agent").Tags[PowerTagKey] == PowerTagValue
	})

	const N = 40
	codes := make([]int, N)
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = postJSONCode(srv, "/api/power", "", map[string]any{"agent_id": "power-agent", "op": "restart"})
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusAccepted && c != http.StatusOK {
			t.Fatalf("第 %d 个电源操作提交回了 %d", i, c)
		}
	}
	if n := countTaskPrefix(s, "power-power-agent-"); n != N {
		t.Fatalf("同时提交 %d 个电源操作应有 %d 个不同的任务,store 里只有 %d 条", N, N, n)
	}
}
