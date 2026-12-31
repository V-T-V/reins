package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 这一份接着 task_create_test.go:离线分支的并发同 ID、「ID 生成器坏了也不覆盖」、各个入口确实走了 uniqueNano、
// 随机后缀真的是随机。

// countingNano 把 uniqueNano 换成「记一次调用、仍返回真实值」的版本:确认各个入口生成任务 ID 时真的走了它。
func countingNano(t *testing.T) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	real := uniqueNano
	uniqueNano = func() int64 {
		calls.Add(1)
		return real()
	}
	t.Cleanup(func() { uniqueNano = real })
	return &calls
}

// stuckNano 把 uniqueNano 换成「每次都给同一个值」的坏生成器:ID 必撞——守的是落盘那一层(撞上了如实报错,不覆盖)。
func stuckNano(t *testing.T) {
	t.Helper()
	real := uniqueNano
	uniqueNano = func() int64 { return 1797943000000000000 }
	t.Cleanup(func() { uniqueNano = real })
}

// receivedPrefix 这个 Agent 到目前收到了几个 task_id 以某前缀开头的下发。
func (a *backlogAgent) receivedPrefix(prefix string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, id := range a.got {
		if strings.HasPrefix(id, prefix) {
			n++
		}
	}
	return n
}

// TestPostTaskSameIDConcurrentOnlyOneIsQueuedWhileAgentOffline Agent 离线时的分支同样:同一个 task_id 并发提交,
// 只有一条被缓存。修前这里的「缓存离线任务失败」之外没有第二道闸——全部过查重、互相覆盖、全部 202。
func TestPostTaskSameIDConcurrentOnlyOneIsQueuedWhileAgentOffline(t *testing.T) {
	r, srv, s := newBacklogRelay(t) // 没有 Agent 连入
	const N = 6
	d := &barrierStore{TaskStore: s, want: N, gate: make(chan struct{})}
	r.store = d
	d.armed.Store(true)

	codes := make([]int, N)
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = postJSONCode(srv, "/api/tasks", "", taskBody("dup-off", "offline-agent", "Get-Date"))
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
		t.Fatalf("离线分支同一个 task_id 并发提交 %d 次:应恰好 1 个 202、%d 个 409,实际 %d 个 202、%d 个 409(全部:%v)", N, N-1, ok, conflict, codes)
	}
	if n := countTaskPrefix(s, "dup-off"); n != 1 {
		t.Fatalf("store 里应只缓存一条 dup-off,实际 %d 条", n)
	}
	if got, _ := s.GetTask("dup-off"); got == nil || got.Status != StatusPending {
		t.Fatalf("缓存的任务应是 pending,实际 %+v", got)
	}
}

// TestStreamTaskSameIDConcurrentOnlyOneWins 两条流式请求抢同一个 task_id(Agent 在线):只有一个成功。
// 不看谁先谁后——另一条用例是流式与普通端点互抢,那条里普通端点的新建闸可能先把流式那边挡住,
// 流式端点自己「照旧覆盖」的缺陷要两条流式互抢才一定现形。
func TestStreamTaskSameIDConcurrentOnlyOneWins(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	d := &barrierStore{TaskStore: s, want: 2, gate: make(chan struct{})}
	r.store = d
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "dup-agent", func(id string) { a.result(id) })
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("dup-agent") != nil })
	d.armed.Store(true)

	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			buf, _ := json.Marshal(taskBody("dup-ss", "dup-agent", "Get-Date"))
			resp, err := http.Post(srv.URL+"/api/tasks/stream", "application/json", bytes.NewReader(buf))
			if err != nil {
				codes[i] = -1
				return
			}
			// 把流读完:响应头一到 http.Post 就返回了,处理函数这时还没走到下发
			io.Copy(io.Discard, resp.Body) //nolint:errcheck // 只要状态码和「读到结束」
			resp.Body.Close()
			codes[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	d.armed.Store(false)

	won, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			won++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("意外的状态码 %d", c)
		}
	}
	if won != 1 || conflict != 1 {
		t.Fatalf("两条流式请求抢同一个 task_id:应 1 个 200、1 个 409,实际 %d 个 200、%d 个 409(全部:%v)", won, conflict, codes)
	}
	waitBacklog(t, "赢的那条流式请求没有把任务投出去", 3*time.Second, func() bool { return a.received("dup-ss") >= 1 })
	time.Sleep(200 * time.Millisecond) // 多余的下发会在这之前到
	if n := a.received("dup-ss"); n != 1 {
		t.Fatalf("Agent 应恰好收到一条 dup-ss 的下发,实际 %d 条", n)
	}
	if n := countTaskPrefix(s, "dup-ss"); n != 1 {
		t.Fatalf("store 里应只有一条 dup-ss,实际 %d 条", n)
	}
}

// TestStreamTaskSameIDConcurrentOnlyOneIsQueuedWhileAgentOffline 流式端点的离线分支:同一个 task_id 并发提交两次,
// 一条被缓存(200 + SSE),另一条 409。
func TestStreamTaskSameIDConcurrentOnlyOneIsQueuedWhileAgentOffline(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	d := &barrierStore{TaskStore: s, want: 2, gate: make(chan struct{})}
	r.store = d
	d.armed.Store(true)

	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			buf, _ := json.Marshal(taskBody("dup-stream", "offline-agent", "Get-Date"))
			resp, err := http.Post(srv.URL+"/api/tasks/stream", "application/json", bytes.NewReader(buf))
			if err != nil {
				codes[i] = -1
				return
			}
			resp.Body.Close()
			codes[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	d.armed.Store(false)

	queued, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			queued++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("意外的状态码 %d", c)
		}
	}
	if queued != 1 || conflict != 1 {
		t.Fatalf("流式端点离线分支抢同一个 task_id:应 1 个 200、1 个 409,实际 %d 个 200、%d 个 409(全部:%v)", queued, conflict, codes)
	}
	if n := countTaskPrefix(s, "dup-stream"); n != 1 {
		t.Fatalf("store 里应只缓存一条 dup-stream,实际 %d 条", n)
	}
}

// TestPowerTaskWithACollidingIDDoesNotOverwriteTheFirstOne 就算 ID 生成器坏了(时钟不动),后一个电源操作也不能
// 把前一个的记录覆盖掉:如实报错,第一条的记录原样不动。ID 生成器本身有时钟钉死的用例(internal/uniq);
// 这一条守的是落盘那一层——此前 SaveTask 无条件覆盖。
func TestPowerTaskWithACollidingIDDoesNotOverwriteTheFirstOne(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := dialBacklogAgent(t, srv, "power-agent", func(string) {})
	a.send(proto.TypeRegister, proto.Register{AgentID: "power-agent", Hostname: "fake", OS: "windows/amd64",
		Capabilities: []string{proto.TaskPowerShell, proto.TaskPower}, Tags: map[string]string{PowerTagKey: PowerTagValue}})
	waitBacklog(t, "Agent 没拿到 power_allowed 标签", 3*time.Second, func() bool {
		return r.findAgentByID("power-agent") != nil && r.findAgentByID("power-agent").Tags[PowerTagKey] == PowerTagValue
	})
	stuckNano(t)

	body := map[string]any{"agent_id": "power-agent", "op": "restart"}
	if c := postJSONCode(srv, "/api/power", "", body); c != http.StatusAccepted && c != http.StatusOK {
		t.Fatalf("第一个电源操作应被受理,实际 %d", c)
	}
	if c := postJSONCode(srv, "/api/power", "", body); c != http.StatusInternalServerError {
		t.Fatalf("ID 撞上时第二个应如实报错(500),实际 %d", c)
	}
	if n := countTaskPrefix(s, "power-power-agent-"); n != 1 {
		t.Fatalf("store 里应只有一条,实际 %d 条", n)
	}
	// 电源任务是受理之后异步投递的:先等它到 Agent 再数。此前发完请求立刻数,Agent 还没收到就判了 0 条
	//(第五轮第三十九批的门禁里偶发红;2026-12-27)。
	waitBacklog(t, "Agent 没收到电源任务", 3*time.Second, func() bool { return a.receivedPrefix("power-power-agent-") >= 1 })
	if n := a.receivedPrefix("power-power-agent-"); n != 1 {
		t.Fatalf("Agent 应只收到一条电源任务,实际 %d 条", n)
	}
}

// TestCronTaskWithACollidingIDDoesNotOverwriteTheEarlierRun 同上,cron:第二次触发落不了盘就不投,前一次的记录不动。
func TestCronTaskWithACollidingIDDoesNotOverwriteTheEarlierRun(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := dialBacklogAgent(t, srv, "cron-agent", func(string) {})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("cron-agent") != nil })
	sched := NewScheduler(s, r)
	rule := CronRule{ID: "every-second", AgentID: "cron-agent", TaskType: proto.TaskPowerShell,
		Payload: json.RawMessage(`{"command":"Get-Date"}`), Timeout: 30, CronExpr: "* * * * *"}
	stuckNano(t)

	// 到点执行会先确认规则还在库里(第五轮第四十批:规则删了就不该再建任务),所以规则要先建
	if err := sched.AddRule(rule); err != nil {
		t.Fatalf("建规则: %v", err)
	}
	sched.executeRule(rule)
	sched.executeRule(rule)

	// 同上:投递是异步的,先等第一条到 Agent 再数
	waitBacklog(t, "Agent 没收到 cron 任务", 3*time.Second, func() bool { return a.receivedPrefix("cron-every-second-") >= 1 })
	if n := a.receivedPrefix("cron-every-second-"); n != 1 {
		t.Fatalf("ID 撞上时第二次触发不该再投:Agent 应只收到 1 条,实际 %d 条", n)
	}
	if n := countTaskPrefix(s, "cron-every-second-"); n != 1 {
		t.Fatalf("store 里应只有 1 条,实际 %d 条", n)
	}
	if got, _ := s.ListTasksByStatus(StatusDispatched); len(countIDs(got, "cron-every-second-")) != 1 {
		t.Fatalf("第一次触发的任务应还是 dispatched(没被第二次覆盖回 pending):%+v", got)
	}
}

func countIDs(ts []StoredTask, prefix string) []string {
	var out []string
	for _, t := range ts {
		if strings.HasPrefix(t.Request.TaskID, prefix) {
			out = append(out, t.Request.TaskID)
		}
	}
	return out
}

// TestScriptRunWithACollidingIDDoesNotOverwriteTheFirstOne 脚本库运行:ID 撞上时第二次如实报错,不覆盖第一条。
func TestScriptRunWithACollidingIDDoesNotOverwriteTheFirstOne(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts", isoAcmeOp, map[string]any{"name": "acme.ps1", "content": "Write-Output acme"}), http.StatusCreated, "上传脚本")
	stuckNano(t)
	isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts/acme.ps1/run", isoAcmeOp, map[string]any{"agent_id": "acme-01"}), http.StatusAccepted, "第一次运行")
	if res := isoRequest(t, srv, "POST", "/api/scripts/acme.ps1/run", isoAcmeOp, map[string]any{"agent_id": "acme-01"}); res.code != http.StatusInternalServerError {
		t.Fatalf("ID 撞上时第二次应如实报错(500),实际 %d:%.200s", res.code, res.raw)
	}
}

// TestUpdateTaskWithACollidingIDDoesNotOverwriteTheFirstOne 更新任务:同上。
func TestUpdateTaskWithACollidingIDDoesNotOverwriteTheFirstOne(t *testing.T) {
	relay, srv, repo := newUpdateTestRelay(t)
	s, err := OpenStore(filepath.Join(t.TempDir(), "upd.db"))
	if err != nil {
		t.Fatalf("打开 store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	relay.WithStore(s)
	if _, _, err := repo.Save("v4.7.1", strings.NewReader("new-agent-bin")); err != nil {
		t.Fatal(err)
	}
	startUpdateCapAgent(t, srv, "dl-agent", []string{"update", "update_dl"}, &updatePayloadSink{m: map[string]any{}})
	waitFor(t, func() bool { return len(relay.agents.Snapshot()) > 0 })
	stuckNano(t)

	apply := func() int {
		resp, err := http.Post(srv.URL+"/api/updates/apply", "application/json", strings.NewReader(`{"agent_id":"dl-agent","version":"v4.7.1","mode":"download"}`))
		if err != nil {
			return -1
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := apply(); c != http.StatusAccepted {
		t.Fatalf("第一次 apply 应 202,实际 %d", c)
	}
	if c := apply(); c != http.StatusInternalServerError {
		t.Fatalf("ID 撞上时第二次应如实报错(500),实际 %d", c)
	}
}

// TestRelayTaskIDGeneratorsGoThroughUniqueNano Relay 自己生成任务 ID 的每个入口都走 uniqueNano
// (进程内严格递增),而不是裸的 time.Now().UnixNano()。
func TestRelayTaskIDGeneratorsGoThroughUniqueNano(t *testing.T) {
	calls := countingNano(t)

	t.Run("电源操作", func(t *testing.T) {
		r, srv, _ := newBacklogRelay(t)
		a := dialBacklogAgent(t, srv, "power-agent", func(string) {})
		a.send(proto.TypeRegister, proto.Register{AgentID: "power-agent", Hostname: "fake", OS: "windows/amd64",
			Capabilities: []string{proto.TaskPowerShell, proto.TaskPower}, Tags: map[string]string{PowerTagKey: PowerTagValue}})
		waitBacklog(t, "Agent 没拿到 power_allowed 标签", 3*time.Second, func() bool {
			return r.findAgentByID("power-agent") != nil && r.findAgentByID("power-agent").Tags[PowerTagKey] == PowerTagValue
		})
		before := calls.Load()
		if c := postJSONCode(srv, "/api/power", "", map[string]any{"agent_id": "power-agent", "op": "restart"}); c != http.StatusAccepted && c != http.StatusOK {
			t.Fatalf("电源操作应被受理,实际 %d", c)
		}
		if got := calls.Load() - before; got != 1 {
			t.Fatalf("电源操作的 ID 应由 uniqueNano 生成(调用 1 次),实际 %d 次", got)
		}
	})

	t.Run("cron", func(t *testing.T) {
		r, srv, s := newBacklogRelay(t)
		dialBacklogAgent(t, srv, "cron-agent", func(string) {})
		waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("cron-agent") != nil })
		sched := NewScheduler(s, r)
		rule := CronRule{ID: "r1", AgentID: "cron-agent", TaskType: proto.TaskPowerShell,
			Payload: json.RawMessage(`{"command":"Get-Date"}`), Timeout: 30, CronExpr: "* * * * *"}
		// 到点执行会先确认规则还在库里(第五轮第四十批),所以规则要先建(建规则不生成任务 ID,不计在下面这一次里)
		if err := sched.AddRule(rule); err != nil {
			t.Fatalf("建规则: %v", err)
		}
		before := calls.Load()
		sched.executeRule(rule)
		if got := calls.Load() - before; got != 1 {
			t.Fatalf("cron 的 ID 应由 uniqueNano 生成(调用 1 次),实际 %d 次", got)
		}
	})

	t.Run("脚本库运行", func(t *testing.T) {
		r, srv, _ := newIsoRelay(t)
		isoRegister(t, r, srv)
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts", isoAcmeOp, map[string]any{"name": "acme.ps1", "content": "Write-Output acme"}), http.StatusCreated, "上传脚本")
		before := calls.Load()
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts/acme.ps1/run", isoAcmeOp, map[string]any{"agent_id": "acme-01"}), http.StatusAccepted, "运行脚本")
		if got := calls.Load() - before; got != 1 {
			t.Fatalf("脚本库运行的 ID 应由 uniqueNano 生成(调用 1 次),实际 %d 次", got)
		}
	})

	t.Run("批量下发(同步端点与异步引擎)", func(t *testing.T) {
		r, srv, _ := newIsoRelay(t)
		isoRegister(t, r, srv)
		before := calls.Load()
		res := isoRequest(t, srv, "POST", "/api/tasks/batch", isoAdmin, map[string]any{"tag": "env=prod", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}})
		if res.code != http.StatusAccepted {
			t.Fatalf("批量下发应 202,实际 %d:%.200s", res.code, res.raw)
		}
		if got := calls.Load() - before; got != 3 { // acme-01 / globex-01 / admin-01 都带 env=prod
			t.Fatalf("同步批量端点应给 3 台 Agent 各生成一个 ID(调用 3 次),实际 %d 次", got)
		}

		var dispatched atomic.Int32
		var mu sync.Mutex
		seen := map[string]bool{}
		d := newBatchDispatcher(func(_ context.Context, _ string, task proto.TaskRequest) (string, error) {
			dispatched.Add(1)
			mu.Lock()
			seen[task.TaskID] = true
			mu.Unlock()
			return task.TaskID, nil
		})
		// 异步引擎自己不生成随机号:目标的任务号只由〔批次, Agent〕决定(batchTaskID)——同一个目标重试时任务号不变,
		// 重投的是同一条任务记录(2027-01-01 下一轮第一批)。3 个目标 3 个不同的号,uniqueNano 一次都不调;
		// 不撞号靠的是批次号(下面那一段)。
		before = calls.Load()
		d.Dispatch(context.Background(), BatchRequest{BatchID: "b1", AgentIDs: []string{"a1", "a2", "a3"}, Type: proto.TaskPowerShell, Payload: []byte("{}")})
		if got := calls.Load() - before; got != 0 {
			t.Fatalf("异步批量引擎的任务号由〔批次, Agent〕决定,不该自己生成随机号(uniqueNano 调用 0 次),实际 %d 次", got)
		}
		mu.Lock()
		ids := seen
		mu.Unlock()
		if dispatched.Load() != 3 || len(ids) != 3 {
			t.Fatalf("3 个目标应各有一个不同的任务号,实际投递 %d 次、任务号 %v", dispatched.Load(), ids)
		}
		for _, aid := range []string{"a1", "a2", "a3"} {
			if !ids["batch-b1-"+aid] {
				t.Errorf("目标 %s 的任务号应是 batch-b1-%s,实际 %v", aid, aid, ids)
			}
		}

		// 异步端点每提交一个批次,批次号经 uniqueNano 生成一次(带随机后缀)——引擎里所有目标的任务号都挂在它下面
		before = calls.Load()
		isoWantCode(t, isoRequest(t, srv, "POST", "/api/batch", isoAdmin, map[string]any{"tag": "env=prod", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}}), http.StatusAccepted, "异步批量")
		if got := calls.Load() - before; got != 1 {
			t.Fatalf("异步批量端点的批次号应由 uniqueNano 生成(调用 1 次),实际 %d 次", got)
		}
	})

	t.Run("更新", func(t *testing.T) {
		relay, srv, repo := newUpdateTestRelay(t)
		if _, _, err := repo.Save("v4.7.1", strings.NewReader("new-agent-bin")); err != nil {
			t.Fatal(err)
		}
		startUpdateCapAgent(t, srv, "dl-agent", []string{"update", "update_dl"}, &updatePayloadSink{m: map[string]any{}})
		waitFor(t, func() bool { return len(relay.agents.Snapshot()) > 0 })
		before := calls.Load()
		resp, err := http.Post(srv.URL+"/api/updates/apply", "application/json", strings.NewReader(`{"agent_id":"dl-agent","version":"v4.7.1","mode":"download"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("apply 应 202,实际 %d", resp.StatusCode)
		}
		if got := calls.Load() - before; got != 1 {
			t.Fatalf("更新任务的 ID 应由 uniqueNano 生成(调用 1 次),实际 %d 次", got)
		}
	})
}

// TestRandSuffixIsRandomNotTheClock 「随机后缀」真的是随机的:每个位置上 16 个符号都出现。
//
// 修前是「连续调 n 次 time.Now()、各取 4 个位」——名字叫随机,其实是时钟位:Windows 上连续调用拿到同一个值,
// 后缀每次都一样;Linux 上时钟走得快,这条在修前可能过——它是守卫,修前证据在 Windows 上。
func TestRandSuffixIsRandomNotTheClock(t *testing.T) {
	const samples = 4096
	var freq [4][16]int
	for i := 0; i < samples; i++ {
		s := randSuffix(4)
		if len(s) != 4 {
			t.Fatalf("后缀长度应为 4,实际 %d", len(s))
		}
		for pos := 0; pos < 4; pos++ {
			c := s[pos]
			var v int
			switch {
			case c >= '0' && c <= '9':
				v = int(c - '0')
			case c >= 'a' && c <= 'f':
				v = int(c-'a') + 10
			default:
				t.Fatalf("出现非十六进制字符 %q(后缀 %q)", c, s)
			}
			freq[pos][v]++
		}
	}
	for pos := range freq {
		for v, n := range freq[pos] {
			// 期望每个 256;真随机时低于 128 的概率在 1e-15 量级
			if n < 128 {
				t.Fatalf("第 %d 位上符号 %x 只出现 %d 次(%d 个样本)——不像随机", pos, v, n, samples)
			}
		}
	}
}
