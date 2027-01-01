package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// Relay 调度(第五轮第二批):Agent 工作池满 → NACK(pool_full)→ 任务回退 pending 之后的去向,
// 以及投递记账(Attempt / 在途计数)。假 Agent 是真 WS 连入 handleAgentWS 的一端,按测试给的回调回帧。

// backlogAgent 假 Agent:记录收到的每个 task_request(按到达顺序),收到时调一次 onTask。
type backlogAgent struct {
	t    *testing.T
	id   string
	c    *websocket.Conn
	ctx  context.Context
	mu   sync.Mutex
	got  []string
	done bool // 测试已收尾、连接正在关:这之后迟到的回帧不算错
}

func newBacklogRelay(t *testing.T) (*Relay, *httptest.Server, *Store) {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "backlog.db"))
	if err != nil {
		t.Fatalf("打开 store: %v", err)
	}
	r := NewRelay(Config{Dev: true})
	r.WithStore(s)
	t.Cleanup(func() {
		// 等 Relay 这边处理 Agent 帧的 goroutine 都退出再关 store。连接是各个假 Agent 的清理关掉的
		// (后注册的先跑),可 httptest.Server.Close 不等被劫持的 WebSocket 上的处理函数——
		// 迟到的一帧读 s.db 与 Close 写 s.db 并发,竞态检测报的是真的。
		deadline := time.Now().Add(3 * time.Second)
		for len(r.agents.Snapshot()) > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		s.Close()
	})
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	mux.HandleFunc("/agent", r.handleAgentWS)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return r, srv, s
}

func dialBacklogAgent(t *testing.T, srv *httptest.Server, id string, onTask func(taskID string)) *backlogAgent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/agent"
	c, _, err := websocket.Dial(ctx, url, nil) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil,无需关闭
	if err != nil {
		t.Fatalf("Agent %s 连接失败: %v", id, err)
	}
	a := &backlogAgent{t: t, id: id, c: c, ctx: ctx}
	t.Cleanup(func() {
		a.mu.Lock()
		a.done = true
		a.mu.Unlock()
		c.CloseNow()
	})
	a.send(proto.TypeRegister, proto.Register{AgentID: id, Hostname: "fake", OS: "windows/amd64", Capabilities: []string{proto.TaskPowerShell}})
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var env proto.Envelope
			if json.Unmarshal(data, &env) != nil || env.Type != proto.TypeTaskRequest {
				continue
			}
			var task proto.TaskRequest
			if env.Decode(&task) != nil {
				continue
			}
			a.mu.Lock()
			a.got = append(a.got, task.TaskID)
			a.mu.Unlock()
			onTask(task.TaskID)
		}
	}()
	return a
}

func (a *backlogAgent) send(typ string, payload any) {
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
		if done {
			return
		}
		a.t.Errorf("发送 %s 失败: %v", typ, err)
	}
}

func (a *backlogAgent) result(taskID string) {
	a.send(proto.TypeTaskResult, proto.TaskResult{TaskID: taskID, Success: true})
}

func (a *backlogAgent) nackFull(taskID string) {
	a.send(proto.TypeTaskNack, proto.TaskNack{TaskID: taskID, Reason: "pool_full"})
}

// received 这个任务到目前收到了几次下发。
func (a *backlogAgent) received(taskID string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, id := range a.got {
		if id == taskID {
			n++
		}
	}
	return n
}

func waitBacklog(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等了 %v:%s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// useFakeProbes 把补投探测换成不真正起定时器的版本(只由测试触发)。
// 要验证「空位 → 立刻补投」这条快路径的用例用它:否则 1 秒后的探测会把快路径的缺陷盖住。
func useFakeProbes(r *Relay) *fakeTimers {
	ft := &fakeTimers{}
	r.backlog.after = ft.after
	return ft
}

// waitInFlight 等在途计数落到某个值:计数是在状态转换之后才更新的,状态一变就读会读到旧值。
func waitInFlight(t *testing.T, r *Relay, agentID string, want int64, what string) {
	t.Helper()
	waitBacklog(t, fmt.Sprintf("%s(在途应为 %d,实际 %d)", what, want, r.agents.InFlight(agentID)), 2*time.Second, func() bool {
		return r.agents.InFlight(agentID) == want
	})
}

func taskStatus(s *Store, taskID string) (string, int) {
	got, err := s.GetTask(taskID)
	if err != nil || got == nil {
		return "<不存在>", -1
	}
	return got.Status, got.Attempt
}

func countStatus(s *Store, status string) int {
	ts, _ := s.ListTasksByStatus(status)
	return len(ts)
}

// submitBacklogTask 存一条 pending 任务并立刻下发给 Agent(与 POST /api/tasks 在线分支相同的一条路)。
func submitBacklogTask(t *testing.T, r *Relay, s *Store, agentID, taskID string) proto.TaskRequest {
	t.Helper()
	now := time.Now().UnixMilli()
	task := proto.TaskRequest{TaskID: taskID, Type: proto.TaskPowerShell, AgentID: agentID, Timeout: 30}
	if err := s.SaveTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("保存 %s: %v", taskID, err)
	}
	conn := r.agents.Conn(agentID)
	if conn == nil {
		t.Fatalf("Agent %s 没有注册", agentID)
	}
	if _, err := r.dispatcher().Deliver(conn, task); err != nil {
		t.Fatalf("下发 %s: %v", taskID, err)
	}
	return task
}

// TestBacklogPoolFullTaskIsRedispatchedWhenASlotFrees 工作池满被拒(pool_full)的任务,
// 在 Agent 有任务完成(空出位置)之后要被补投。
//
// 修前:被拒的任务回退 pending 之后就没人管了——补投只发生在 Agent **重连**的时候。
// 真实 Relay + 真实 Agent 实测:60 个并发下发 52 个一直卡在 pending 直到调用方超时。
func TestBacklogPoolFullTaskIsRedispatchedWhenASlotFrees(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "pool-agent", func(id string) {
		if id == "t5" && a.received(id) == 1 {
			a.nackFull(id) // 池满:第一次拒收
		}
		// 其余的先不回:等测试发话(模拟 4 个长任务占满工作池)
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("pool-agent") != nil })
	useFakeProbes(r) // 只看快路径:探测另有一条用例

	// 4 个任务占满工作池,第 5 个被拒
	for _, id := range []string{"t1", "t2", "t3", "t4"} {
		submitBacklogTask(t, r, s, "pool-agent", id)
	}
	submitBacklogTask(t, r, s, "pool-agent", "t5")
	waitBacklog(t, "被拒的 t5 没有回到 pending", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "t5")
		return st == StatusPending
	})
	if n := a.received("t5"); n != 1 {
		t.Fatalf("t5 在被拒之前不该被重复下发(收到 %d 次)", n)
	}

	// 一个长任务完成 → 空出一个位置 → t5 立刻被补投;补投回来的那一次假 Agent 不再拒,由测试回结果
	a.result("t1")
	deadline := time.Now().Add(3 * time.Second)
	for a.received("t5") < 2 {
		if time.Now().After(deadline) {
			st, _ := taskStatus(s, "t5")
			t.Fatalf("有一个任务完成(池子早有空位)之后,被拒的 t5 没有被补投:状态 %s,收到下发 %d 次", st, a.received("t5"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, _ := taskStatus(s, "t5")
	if st != StatusDispatched {
		t.Fatalf("补投之后 t5 应是 dispatched,实际 %s", st)
	}
	if n := a.received("t5"); n != 2 {
		t.Fatalf("t5 应当恰好被下发两次(第一次被拒、补投一次),实际 %d 次", n)
	}
	a.result("t5")
	waitBacklog(t, "t5 补投后没有完成", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "t5")
		return st == StatusCompleted
	})
}

// TestBacklogPoolFullRetriesOnItsOwnWithoutStorm 被拒之后哪怕一个任务都没完成(没有任何
// 「有空位」的信号),也要自己再试;但连续被拒时间隔要拉长,不能变成风暴。
func TestBacklogPoolFullRetriesOnItsOwnWithoutStorm(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "full-agent", func(id string) { a.nackFull(id) })
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("full-agent") != nil })

	start := time.Now()
	submitBacklogTask(t, r, s, "full-agent", "t1")
	time.Sleep(6 * time.Second)
	n := a.received("t1")
	if n < 2 {
		st, attempt := taskStatus(s, "t1")
		t.Fatalf("被拒之后 %v 内没有再试过(收到下发 %d 次,状态 %s,Attempt %d)", time.Since(start).Round(time.Second), n, st, attempt)
	}
	if n > 5 {
		t.Fatalf("连续被拒却越试越勤:%v 内下发了 %d 次", time.Since(start).Round(time.Second), n)
	}
	st, attempt := taskStatus(s, "t1")
	if st != StatusPending {
		t.Errorf("一直被拒的任务应留在 pending,实际 %s", st)
	}
	if attempt != 0 {
		t.Errorf("拒收是背压不是投递失败,每次都要把这次投递记的次数退回去(这条任务一次都没投成过,应为 0):Attempt=%d", attempt)
	}
	if got := r.agents.InFlight("full-agent"); got != 0 {
		t.Errorf("任务被拒回 pending 之后在途计数应为 0,实际 %d", got)
	}
}

// TestBacklogPoolFullNackDoesNotExhaustAttempts 等空位的任务被拒 6 次(超过 MaxTaskAttempts)
// 之后,Agent 终于收下时它不能已经被判成「达到最大投递次数」。
//
// 每次被拒之后用 OnConnect(修前唯一的补投途径:Agent 重连)再投一次。
func TestBacklogPoolFullNackDoesNotExhaustAttempts(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var round int
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "slow-agent", func(id string) {
		round++
		if round <= MaxTaskAttempts+1 {
			a.nackFull(id)
			return
		}
		a.result(id)
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("slow-agent") != nil })

	submitBacklogTask(t, r, s, "slow-agent", "t1")
	for i := 0; i < MaxTaskAttempts+1; i++ {
		waitBacklog(t, fmt.Sprintf("第 %d 次拒收之后任务没有回到 pending", i+1), 3*time.Second, func() bool {
			st, _ := taskStatus(s, "t1")
			return st == StatusPending
		})
		r.dispatcher().OnConnect("slow-agent")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		st, attempt := taskStatus(s, "t1")
		if st == StatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("被拒 %d 次之后 Agent 收下了,任务却没有完成:状态 %s,Attempt %d,收到下发 %d 次",
				MaxTaskAttempts+1, st, attempt, a.received("t1"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitInFlight(t, r, "slow-agent", 0, "任务全部结束之后")
}

// TestBacklogDispatchCountsOneAttemptPerDelivery 一次投递记一次 Attempt(MaxTaskAttempts 才真是 5 次)。
func TestBacklogDispatchCountsOneAttemptPerDelivery(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := dialBacklogAgent(t, srv, "count-agent", func(string) {}) // 什么都不回
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("count-agent") != nil })

	for i := 1; i <= 3; i++ {
		if i == 1 {
			submitBacklogTask(t, r, s, "count-agent", "t1")
		} else {
			r.dispatcher().OnConnect("count-agent") // reaper 回退 pending 之后的补投
		}
		waitBacklog(t, fmt.Sprintf("第 %d 次投递没到", i), 3*time.Second, func() bool { return a.received("t1") == i })
		st, attempt := taskStatus(s, "t1")
		if st != StatusDispatched {
			t.Fatalf("第 %d 次投递之后状态 %s", i, st)
		}
		if attempt != i {
			t.Fatalf("第 %d 次投递之后 Attempt=%d——一次投递应只记一次", i, attempt)
		}
		if i < 3 {
			if err := s.UpdateTaskStatus("t1", StatusPending); err != nil { // 模拟 reaper 回退
				t.Fatalf("回退 pending: %v", err)
			}
		}
	}
}

// TestBacklogInFlightReturnsToZeroWhenTasksFinish 在途计数:下发 +1,完成 / 被拒 −1。
// 修前只有 reaper 回退时减——完成的任务永远算在途。
func TestBacklogInFlightReturnsToZeroWhenTasksFinish(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "inflight-agent", func(id string) {
		// 第一次到的时候先不回(等测试发话);被补投回来的那一次直接再拒
		if id == "t2" && a.received(id) >= 2 {
			a.nackFull(id)
		}
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("inflight-agent") != nil })
	useFakeProbes(r) // 只看快路径:探测另有一条用例

	for _, id := range []string{"t1", "t2", "t3"} {
		submitBacklogTask(t, r, s, "inflight-agent", id)
	}
	waitBacklog(t, "三个任务没有都到 Agent", 3*time.Second, func() bool {
		return a.received("t1") == 1 && a.received("t2") == 1 && a.received("t3") == 1
	})
	if got := r.agents.InFlight("inflight-agent"); got != 3 {
		t.Fatalf("三个任务下发之后在途应为 3,实际 %d", got)
	}

	a.nackFull("t2")
	waitBacklog(t, "被拒的 t2 没有回到 pending", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "t2")
		return st == StatusPending
	})
	waitInFlight(t, r, "inflight-agent", 2, "一个被拒之后")

	a.result("t1")
	a.result("t3")
	// 两个完成 → 被拒的 t2 补投一次 → Agent 还是拒 → 又回到 pending
	waitBacklog(t, "两个没有完成,或被拒的 t2 没有被补投", 5*time.Second, func() bool {
		st, _ := taskStatus(s, "t2")
		return countStatus(s, StatusCompleted) == 2 && a.received("t2") >= 2 && st == StatusPending
	})
	waitInFlight(t, r, "inflight-agent", 0, "两个完成、被拒的那一个补投后又被拒")
}

// TestBacklogSelectBestIgnoresFinishedTasks 「选最闲的 Agent」评分里的在途任务数只该算还在跑的。
//
// 评分 = CPU×0.4 + 内存×0.3 + 在途数×10。修前在途计数只增不减:跑过 10 个任务的 Agent
// 永远背着 100 分,CPU 再低也选不上。
func TestBacklogSelectBestIgnoresFinishedTasks(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var busy, idle *backlogAgent
	busy = dialBacklogAgent(t, srv, "busy-agent", func(id string) { busy.result(id) })
	idle = dialBacklogAgent(t, srv, "idle-agent", func(id string) { idle.result(id) })
	waitBacklog(t, "两个 Agent 没注册上", 3*time.Second, func() bool {
		return r.agents.Conn("busy-agent") != nil && r.agents.Conn("idle-agent") != nil
	})

	for i := 0; i < 10; i++ {
		submitBacklogTask(t, r, s, "busy-agent", fmt.Sprintf("h%d", i))
	}
	waitBacklog(t, "十个任务没有全部完成", 5*time.Second, func() bool { return countStatus(s, StatusCompleted) == 10 })
	// 状态落成 completed 之后在途计数才减(结果处理的收尾):等它减完再评分
	waitBacklog(t, "十个任务都完成了,在途计数却没有回到 0", 3*time.Second, func() bool { return r.agents.InFlight("busy-agent") == 0 })

	// 两台现在都空着;busy-agent 的 CPU / 内存反而更低 → 应当选它
	r.agents.UpdateLoad("busy-agent", 10, 10)
	r.agents.UpdateLoad("idle-agent", 50, 50)
	best, err := r.SelectBestAgent("", proto.TaskPowerShell)
	if err != nil {
		t.Fatalf("SelectBestAgent: %v", err)
	}
	if best != "busy-agent" {
		t.Fatalf("两台都空着、busy-agent 负载更低,却选了 %s(在途计数 busy=%d idle=%d)",
			best, r.agents.InFlight("busy-agent"), r.agents.InFlight("idle-agent"))
	}
}

// TestBacklogReplyThatBeatsTheBookkeepingIsKept Agent 的回帧(ACK / NACK / result)比 Deliver 的
// 收尾先到时,收尾不能把它盖掉。
//
// Deliver 写完 WS 之后曾经还会 SaveTask 一份 dispatched 快照:夹在中间到达的回帧被盖回 dispatched——
// ACK 丢了(执行中的任务显示成「已下发未受理」)、NACK 丢了(被拒的任务要等 reaper 超时才重投)、
// result 丢了(调用方等到 reaper 重投,任务被执行第二次)。这个窗口只有一个读事务那么宽,靠等是撞不上
// 的(300 个任务的压测一次都没碰上);用接缝把收尾挡住,确定性地排出这个先后。
func TestBacklogReplyThatBeatsTheBookkeepingIsKept(t *testing.T) {
	cases := []struct {
		kind  string
		reply func(a *backlogAgent, id string)
		after string // 回帧处理完之后任务应处的状态
	}{
		{"ack", func(a *backlogAgent, id string) {
			a.send(proto.TypeTaskAck, proto.TaskAck{TaskID: id, Status: "received"})
		}, StatusAcknowledged},
		{"nack", func(a *backlogAgent, id string) { a.nackFull(id) }, StatusPending},
		{"result", func(a *backlogAgent, id string) { a.result(id) }, StatusCompleted},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			// 接缝先设好:它的复位登记在 Relay 拆除之前 → 实际执行在 Relay 拆除之后
			written := make(chan string, 1)
			release := make(chan struct{})
			dispatchWritten = func(id string) { written <- id; <-release }
			t.Cleanup(func() { dispatchWritten = nil })

			r, srv, s := newBacklogRelay(t)
			var a *backlogAgent
			a = dialBacklogAgent(t, srv, "quick-agent", func(id string) { tc.reply(a, id) })
			waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("quick-agent") != nil })

			done := make(chan struct{})
			go func() {
				defer close(done)
				now := time.Now().UnixMilli()
				task := proto.TaskRequest{TaskID: "q1", Type: proto.TaskPowerShell, AgentID: "quick-agent", Timeout: 30}
				if err := s.SaveTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
					t.Errorf("保存任务: %v", err)
					return
				}
				if _, err := r.dispatcher().Deliver(r.agents.Conn("quick-agent"), task); err != nil {
					t.Errorf("下发: %v", err)
				}
			}()
			select {
			case id := <-written:
				if id != "q1" {
					t.Fatalf("写进 WS 的是 %s,应为 q1", id)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("任务帧没有写进 WS")
			}

			// 回帧到了、Relay 也处理完了,才放行下发的收尾
			waitBacklog(t, "回帧没有被处理(任务状态没变)", 3*time.Second, func() bool {
				st, _ := taskStatus(s, "q1")
				return st == tc.after
			})
			close(release)
			waitBacklog(t, "Deliver 没有返回", 3*time.Second, func() bool {
				select {
				case <-done:
					return true
				default:
					return false
				}
			})
			if st, attempt := taskStatus(s, "q1"); st != tc.after {
				t.Fatalf("回帧已把任务置为 %s,下发的收尾又把它改成了 %s(Attempt %d)", tc.after, st, attempt)
			}
		})
	}
}

// TestBacklogDispatchRacingAnotherPathReportsDelivered 别的路径(空位补投 / reaper 重投 / 重连补投)
// 刚好先把这条 pending 任务投出去了,后到的下发要当作「已投递」:返回 nil、不再发第二帧。
//
// 报错的话 POST /api/tasks 会回 502「转发任务失败」——任务其实在跑。
func TestBacklogDispatchRacingAnotherPathReportsDelivered(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := dialBacklogAgent(t, srv, "race-agent", func(string) {})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("race-agent") != nil })

	task := submitBacklogTask(t, r, s, "race-agent", "r1")                               // 抢先的那条路径
	if _, err := r.dispatcher().Deliver(r.agents.Conn("race-agent"), task); err != nil { // 提交路径慢了一步
		t.Fatalf("被别的路径抢先投递之后,后到的下发应返回 nil(任务已在路上),实际 %v", err)
	}
	if n := a.received("r1"); n != 1 {
		t.Fatalf("同一条任务被下发了 %d 次", n)
	}
	if got := r.agents.InFlight("race-agent"); got != 1 {
		t.Fatalf("在途被记了 %d 次", got)
	}
	if st, attempt := taskStatus(s, "r1"); st != StatusDispatched || attempt != 1 {
		t.Fatalf("状态 %s / Attempt %d,应为 dispatched / 1", st, attempt)
	}

	// 已是终态的(比如取消了)不算「在路上」,仍然要报错
	if err := s.UpdateTaskStatus("r1", StatusCancelled); err != nil {
		t.Fatalf("取消: %v", err)
	}
	if _, err := r.dispatcher().Deliver(r.agents.Conn("race-agent"), task); err == nil {
		t.Fatal("已取消的任务不该被当成已投递")
	}
	if n := a.received("r1"); n != 1 {
		t.Fatalf("已取消的任务又被下发了(共 %d 次)", n)
	}
}

// cancelBacklogTask 走 POST /api/tasks/cancel(与控制台 / CLI 同一个处理函数)。
func cancelBacklogTask(t *testing.T, srv *httptest.Server, taskID string) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/api/tasks/cancel", "application/json", strings.NewReader(`{"task_id":"`+taskID+`","reason":"test"}`))
	if err != nil {
		t.Fatalf("取消 %s: %v", taskID, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("取消 %s 应回 202,实际 %d", taskID, resp.StatusCode)
	}
}

// TestBacklogCancelReleasesTheInFlightSlot 在途任务被取消:在途计数减掉;之后 Agent 为它补回的结果
// 不会再减一次(不会减成负数、不会把别的任务算少)。
func TestBacklogCancelReleasesTheInFlightSlot(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := dialBacklogAgent(t, srv, "cancel-agent", func(string) {})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("cancel-agent") != nil })

	submitBacklogTask(t, r, s, "cancel-agent", "c1")
	submitBacklogTask(t, r, s, "cancel-agent", "c2")
	waitBacklog(t, "两个任务没有都到 Agent", 3*time.Second, func() bool {
		return a.received("c1") == 1 && a.received("c2") == 1
	})
	cancelBacklogTask(t, srv, "c1")
	if st, _ := taskStatus(s, "c1"); st != StatusCancelled {
		t.Fatalf("c1 应已取消,实际 %s", st)
	}
	waitInFlight(t, r, "cancel-agent", 1, "取消一个之后")
	a.result("c1") // 执行器收到取消后才收尾:补回一帧结果
	time.Sleep(200 * time.Millisecond)
	if got := r.agents.InFlight("cancel-agent"); got != 1 {
		t.Fatalf("已取消的任务补回结果,在途不该再减(应为 1,实际 %d)——c2 还在跑", got)
	}
	if st, _ := taskStatus(s, "c1"); st != StatusCancelled {
		t.Fatalf("已取消的任务被补回的结果改成了 %s", st)
	}
	a.result("c2")
	waitBacklog(t, "c2 没有完成", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "c2")
		return st == StatusCompleted
	})
	waitInFlight(t, r, "cancel-agent", 0, "全部结束之后")
}

// TestBacklogCancelFreesTheSlotForRefusedTasks 被拒状态下,在途的任务被取消 = Agent 那头空出一个位置:
// 被拒的任务要被补投。
func TestBacklogCancelFreesTheSlotForRefusedTasks(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "cancel2-agent", func(id string) {
		if id == "wait" && a.received(id) == 1 {
			a.nackFull(id)
		}
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("cancel2-agent") != nil })
	useFakeProbes(r) // 只看快路径:探测另有一条用例

	submitBacklogTask(t, r, s, "cancel2-agent", "run")
	submitBacklogTask(t, r, s, "cancel2-agent", "wait")
	waitBacklog(t, "wait 没有被拒回 pending", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "wait")
		return st == StatusPending
	})
	cancelBacklogTask(t, srv, "run")
	waitBacklog(t, "取消在途任务之后被拒的 wait 没有被补投", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "wait")
		return a.received("wait") >= 2 && st == StatusDispatched
	})
}

// TestBacklogReconnectRedispatchesEverything Agent 重连时的补投不受凭据限制(修前唯一的补投途径,保持不变)。
func TestBacklogReconnectRedispatchesEverything(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "reconnect-agent", func(id string) { a.nackFull(id) })
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("reconnect-agent") != nil })

	for _, id := range []string{"t1", "t2", "t3"} {
		submitBacklogTask(t, r, s, "reconnect-agent", id)
	}
	waitBacklog(t, "三个任务没有都被拒", 3*time.Second, func() bool { return countStatus(s, StatusPending) == 3 })

	// serveAgent 在 Agent 注册时调用的就是它
	r.dispatcher().OnConnect("reconnect-agent")
	waitBacklog(t, "重连之后没有全部补投", 3*time.Second, func() bool {
		return a.received("t1") == 2 && a.received("t2") == 2 && a.received("t3") == 2
	})
}

// TestBacklogResultsDoNotGrabFreshSubmissions 没在被拒状态的 Agent,结果不触发补投——
// 提交者刚存下、还没来得及下发的一条任务,要留给提交它的那条路径。
//
// 否则两条路径会抢同一条任务:补投先投出去,提交那边的 CAS 失败。
func TestBacklogResultsDoNotGrabFreshSubmissions(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "idle-agent", func(id string) {
		if id != "wait" {
			return
		}
		if a.received(id) == 1 {
			a.nackFull(id) // 第一次到:池满;补投回来的那一次收下
			return
		}
		a.result(id)
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("idle-agent") != nil })
	useFakeProbes(r) // 只看快路径:探测另有一条用例

	submitBacklogTask(t, r, s, "idle-agent", "run1")
	// 提交者刚存下、还没下发的一条
	now := time.Now().UnixMilli()
	fresh := proto.TaskRequest{TaskID: "fresh", Type: proto.TaskPowerShell, AgentID: "idle-agent", Timeout: 30}
	if err := s.SaveTask(StoredTask{Request: fresh, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("保存: %v", err)
	}
	a.result("run1")
	// 等这条结果处理完(状态 → 完成、在途 → 0)再断言「没替提交者把 fresh 投出去」:只睡固定时间的话,
	// 机器一慢,结果还没处理完就到了断言,投了也看不出来。补投在减在途之后,所以还要留一点送达的时间。
	waitBacklog(t, "run1 没有完成", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "run1")
		return st == StatusCompleted
	})
	waitInFlight(t, r, "idle-agent", 0, "run1 的结果处理完之后")
	time.Sleep(100 * time.Millisecond)
	if n := a.received("fresh"); n != 0 {
		t.Fatalf("没被拒过的 Agent,结果不该替提交者把 fresh 投出去(收到 %d 次)", n)
	}
	if st, _ := taskStatus(s, "fresh"); st != StatusPending {
		t.Fatalf("fresh 应还是 pending,实际 %s", st)
	}
	// 第一段的 fresh 留着会排在 wait 前面被补投:清掉
	if err := s.DeleteTask("fresh"); err != nil {
		t.Fatalf("删除 fresh: %v", err)
	}

	// 第二段:被拒过一轮、待补的都补完之后,也要回到「不在被拒状态」——否则之后每个结果都会去翻
	// pending,又开始抢提交者刚存下的任务
	submitBacklogTask(t, r, s, "idle-agent", "run2")
	submitBacklogTask(t, r, s, "idle-agent", "wait")
	waitBacklog(t, "wait 没有被拒回 pending", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "wait")
		return st == StatusPending
	})
	// 任务回到 pending 与「登记被拒」是同一段处理里前后两步:等后者
	waitBacklog(t, "被拒之后没有进入被拒状态", 2*time.Second, func() bool { return r.backlog.isRefused("idle-agent") })
	a.result("run2")
	waitBacklog(t, "空出位置之后被拒的 wait 没有补投并完成", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "wait")
		return st == StatusCompleted
	})
	waitBacklog(t, "待补的都补完了,却没有退出被拒状态", 2*time.Second, func() bool { return !r.backlog.isRefused("idle-agent") })
	waitInFlight(t, r, "idle-agent", 0, "wait 补完之后")

	// 退出之后再来的结果,一样不替提交者代劳
	submitBacklogTask(t, r, s, "idle-agent", "run3")
	now2 := time.Now().UnixMilli()
	fresh2 := proto.TaskRequest{TaskID: "fresh2", Type: proto.TaskPowerShell, AgentID: "idle-agent", Timeout: 30}
	if err := s.SaveTask(StoredTask{Request: fresh2, Status: StatusPending, CreatedAt: now2, UpdatedAt: now2}); err != nil {
		t.Fatalf("保存: %v", err)
	}
	a.result("run3")
	// 同上:先等结果处理完,再留送达的时间
	waitBacklog(t, "run3 没有完成", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "run3")
		return st == StatusCompleted
	})
	waitInFlight(t, r, "idle-agent", 0, "run3 的结果处理完之后")
	time.Sleep(100 * time.Millisecond)
	if n := a.received("fresh2"); n != 0 {
		t.Fatalf("已退出被拒状态,结果不该替提交者把 fresh2 投出去(收到 %d 次)", n)
	}
}

// TestBacklogProbeRetriesExactlyOneTask 探测到点:恰好补投一个(没凭据的时候不一口气全投过去)。
func TestBacklogProbeRetriesExactlyOneTask(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	ft := &fakeTimers{}
	r.backlog.after = ft.after
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "probe-agent", func(id string) { a.nackFull(id) })
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("probe-agent") != nil })

	for _, id := range []string{"t1", "t2", "t3"} {
		submitBacklogTask(t, r, s, "probe-agent", id)
	}
	waitBacklog(t, "三个任务没有都被拒", 3*time.Second, func() bool { return countStatus(s, StatusPending) == 3 })
	// 回到 pending 与「登记被拒、武装探测」是同一段处理里前后两步,要等后者:第三次连续被拒的退避是 4 秒。
	// 不等的话,探测给的凭据会被还没跑完的那一段 poolFull 清掉(credits 归零),一次都补投不出去。
	// ★这条用例此前在 -race 下偶发红(「之前 3 次、之后 3 次」——不是慢,是一次都没投出去);2026-12-31 在
	// PR 2 顶点 d476b96 上同样(30 遍红 2 遍),与被测的改动无关。等退避也顺带让下面读 ft.armed 有了先后关系
	// (after 是在表锁里调的)。
	waitBacklog(t, "第三次被拒之后退避没有到 4 秒(被拒登记 / 探测还没武装完)", 3*time.Second, func() bool { return lcBackoff(r, "probe-agent") == 4*time.Second })
	if len(ft.armed) == 0 {
		t.Fatal("被拒之后应武装探测")
	}
	before := a.received("t1") + a.received("t2") + a.received("t3")
	ft.fireLast()
	// 探测的那一次补投:等到它到了再数(received 自己有锁),之后留一段时间看有没有多投的
	received := func() int { return a.received("t1") + a.received("t2") + a.received("t3") }
	waitBacklog(t, "探测之后没有补投", 3*time.Second, func() bool { return received()-before >= 1 })
	time.Sleep(300 * time.Millisecond)
	after := received()
	if after-before != 1 {
		t.Fatalf("探测一次应恰好补投一个任务(之前共 %d 次,之后 %d 次)", before, after)
	}
}

// TestBacklogInFlightIsCountedBeforeTheFrameGoesOut 在途的 +1 必须发生在任务帧写出去之前。
//
// Agent 拒收可以快到赶在下发的收尾之前:先减(被钳在 0)后加,任务结束了在途却还多 1。
// 窗口只有一个读事务那么宽,靠等是碰运气——用接缝把收尾挡住,确定性地排出这个先后。
func TestBacklogInFlightIsCountedBeforeTheFrameGoesOut(t *testing.T) {
	written := make(chan string, 1)
	release := make(chan struct{})
	dispatchWritten = func(id string) { written <- id; <-release }
	t.Cleanup(func() { dispatchWritten = nil })

	r, srv, s := newBacklogRelay(t)
	// 拒收处理走完之后再放行:减在途在改状态**之后**——只等到「状态回到 pending」就放行的话,
	// 减的那一下可能还没落,要排的先后就排不出来(变异体时好时坏杀不掉:Windows 上杀、WSL 上漏)。
	// 拒收处理的最后一步是补投(会列一次 pending),等到那一步就在减在途之后。
	// 装饰器要在 Agent 连入**之前**换上:处理 Agent 帧的 goroutine 读 r.store,连上之后再换就是数据竞争。
	pumped := make(chan struct{}, 1)
	r.store = &pumpSignalStore{TaskStore: s, ch: pumped}
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "quick-nack-agent", func(id string) { a.nackFull(id) })
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("quick-nack-agent") != nil })

	done := make(chan struct{})
	go func() {
		defer close(done)
		submitBacklogTask(t, r, s, "quick-nack-agent", "q1")
	}()
	select {
	case id := <-written:
		if id != "q1" {
			t.Fatalf("写进 WS 的是 %s,应为 q1", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("任务帧没有写进 WS")
	}
	waitBacklog(t, "拒收没有被处理完", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "q1")
		select {
		case <-pumped:
			return st == StatusPending
		default:
			return false
		}
	})
	close(release)
	waitBacklog(t, "Deliver 没有返回", 3*time.Second, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	waitInFlight(t, r, "quick-nack-agent", 0, "帧刚写出去就被拒的任务")
}

// pumpSignalStore 补投挑任务(PendingTasksForAgent)的时候发个信号——拒收处理里这一步在减在途之后。
// (挑任务 2027-01-01 起走 PendingTasksForAgent、不再 ListTasksByStatus(pending),接缝跟着挪。)
type pumpSignalStore struct {
	TaskStore
	ch chan struct{}
}

func (d *pumpSignalStore) PendingTasksForAgent(agentID string) ([]StoredTask, error) {
	out, err := d.TaskStore.PendingTasksForAgent(agentID)
	select {
	case d.ch <- struct{}{}:
	default:
	}
	return out, err
}

// cancelRacingStore 包一层存储:指定任务的结果提交落下去之前,先让一次取消落下去——
// 结果与取消同时到达的窗口靠等是排不出来的。
type cancelRacingStore struct {
	TaskStore
	relay  *Relay
	taskID string
	armed  atomic.Bool
}

// RecordResult 结果与取消的先后在这里排:取消先落(走 Relay 取消处理的同一条路——不在终态就改成
// cancelled、在途的减在途),结果随后才提交——落在已经是终态的任务上。
func (s *cancelRacingStore) RecordResult(taskID string, r proto.TaskResult, status string) (taskstore.ResultCommit, error) {
	if taskID == s.taskID && s.armed.CompareAndSwap(true, false) {
		if cur, _ := s.GetTask(taskID); cur != nil {
			if tr, err := s.relay.lifecycle().Cancel(cur); err == nil {
				s.relay.applyInFlight(tr)
			}
		}
	}
	return s.TaskStore.RecordResult(taskID, r, status)
}

// TestBacklogResultRacingCancelCountsTheSlotOnce 结果与取消同时到达:在途只减一次。
// 取消先把状态改成了 cancelled;结果那一头的提交落在终态上——状态不动、它不能再减一次在途,输出照留。
func TestBacklogResultRacingCancelCountsTheSlotOnce(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	rs := &cancelRacingStore{TaskStore: s, relay: r, taskID: "c1"}
	r.store = rs
	readAudit := lcAudit(t, r)
	events, unsub := rcSubscribe(t, r)
	defer unsub()
	a := dialBacklogAgent(t, srv, "rc-agent", func(string) {})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("rc-agent") != nil })

	submitBacklogTask(t, r, s, "rc-agent", "c1")
	submitBacklogTask(t, r, s, "rc-agent", "c2")
	rs.armed.Store(true)
	a.result("c1") // 结果处理读到 c1 还在途;提交结果的时候取消先落了下去
	waitBacklog(t, "c1 没有被取消", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "c1")
		return st == StatusCancelled
	})
	time.Sleep(300 * time.Millisecond) // 结果那一头的收尾跑完
	if got := r.agents.InFlight("rc-agent"); got != 1 {
		t.Fatalf("取消已经减过一次在途,结果那一头不该再减:应为 1(c2 还在跑),实际 %d", got)
	}
	if res, _ := s.GetResult("c1"); res == nil {
		t.Errorf("取消之后才提交的结果留得住:c1 应该有结果")
	}
	if !rcHasEvent(rcDrain(events), proto.TypeTaskResult, "c1") {
		t.Errorf("留下来的结果该照常给控制台看:没有广播 c1 的 task_result")
	}
	var said bool
	for _, e := range readAudit() {
		if e.Event == "task_result" && e.TaskID == "c1" && strings.Contains(e.Detail, "任务已是 cancelled") && strings.Contains(e.Detail, "已留存") {
			said = true
		}
	}
	if !said {
		t.Errorf("结果的审计该写明「任务已是 cancelled、结果已留存」:%+v", readAudit())
	}
	a.result("c2")
	waitInFlight(t, r, "rc-agent", 0, "c2 完成之后")
}

// ---- 补投遇到「过不了的任务」 / 并发补投 / 帧没写出去 ----

// savePendingTask 只往 store 里存一条 pending 任务(不下发)。
func savePendingTask(t *testing.T, s *Store, agentID, taskID string, attempt int) {
	t.Helper()
	now := time.Now().UnixMilli()
	task := proto.TaskRequest{TaskID: taskID, Type: proto.TaskPowerShell, AgentID: agentID, Timeout: 30}
	if err := s.SaveTask(StoredTask{Request: task, Status: StatusPending, Attempt: attempt, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("保存 %s: %v", taskID, err)
	}
}

// TestBacklogTaskThatCannotPassTheGateDoesNotBlockTheRest 补投遇到一条永远过不了这条连接的任务
// (租户中央闸:Agent 被改绑到别的租户之后,旧租户留下来的 pending),它不能挡住后面的任务。
//
// 本批第一版:补投一出错、只要任务还是 pending 就停下——这样的任务每次都排在队首,
// 后面的永远补不出去:等于换一种形式把「卡在 pending」带了回来。
func TestBacklogTaskThatCannotPassTheGateDoesNotBlockTheRest(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "gate-agent", func(id string) {
		if id == "t5" && a.received(id) == 1 {
			a.nackFull(id)
		}
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("gate-agent") != nil })
	useFakeProbes(r)

	for _, id := range []string{"t1", "t2", "t3", "t4"} {
		submitBacklogTask(t, r, s, "gate-agent", id)
	}
	submitBacklogTask(t, r, s, "gate-agent", "t5")
	waitBacklog(t, "被拒的 t5 没有回到 pending", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "t5")
		return st == StatusPending
	})

	// 一条过不了中央闸的任务排在 t5 前面(清单按 task_id 排序)
	old := time.Now().Add(-time.Hour).UnixMilli()
	poison := proto.TaskRequest{TaskID: "a-poison", Type: proto.TaskPowerShell, AgentID: "gate-agent", Timeout: 30}
	if err := s.SaveTask(StoredTask{Request: poison, Status: StatusPending, CreatedAt: old, UpdatedAt: old, Tenant: "other-tenant"}); err != nil {
		t.Fatalf("保存 a-poison: %v", err)
	}

	// 一个长任务完成:空出的位置要给 t5,不能被 a-poison 挡住
	a.result("t1")
	waitBacklog(t, "a-poison 挡在队首:t5 没有被补投", 3*time.Second, func() bool { return a.received("t5") >= 2 })
	if n := a.received("a-poison"); n != 0 {
		t.Fatalf("租户不符的 a-poison 不该被下发给 Agent(收到 %d 次)", n)
	}
	waitInFlight(t, r, "gate-agent", 4, "t1 完成、t5 补投之后") // t2 t3 t4 + t5

	// 再完成几个:a-poison 原样留在 pending(等所有者处置),不被反复拿去试
	a.result("t2")
	a.result("t5")
	waitBacklog(t, "t5 补投后没有完成", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "t5")
		return st == StatusCompleted
	})
	// 只剩过不了的那一条:没有要补的了,退出被拒状态
	waitBacklog(t, "只剩 a-poison 时应退出被拒状态", 3*time.Second, func() bool { return !r.backlog.isRefused("gate-agent") })
	if st, att := taskStatus(s, "a-poison"); st != StatusPending || att != 0 {
		t.Fatalf("a-poison 应原样留在 pending(Attempt 0),实际 %s / %d", st, att)
	}
	waitInFlight(t, r, "gate-agent", 2, "t2 t5 完成之后") // t3 t4
}

// racingListStore 让两个并发的补投同时拿到挑出来的排队任务(都还没来得及 CAS),
// 确定性地排出「两条补投抢同一条任务」。(挑任务走 PendingTasksForAgent,接缝挂在它上面。)
type racingListStore struct {
	TaskStore
	armed atomic.Bool
	calls atomic.Int32
	gate  chan struct{}
}

func (d *racingListStore) PendingTasksForAgent(agentID string) ([]StoredTask, error) {
	out, err := d.TaskStore.PendingTasksForAgent(agentID)
	if d.armed.Load() {
		if d.calls.Add(1) == 2 {
			close(d.gate)
		}
		<-d.gate
	}
	return out, err
}

// creditsOf 某 Agent 现在有几个凭据(用例自己核对前提)。
func creditsOf(b *backlogTable, agentID string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.agents[agentID].credits
}

// TestBacklogLostRaceKeepsTheCredit 两条补投(结果触发的 / 探测的 / 取消处理的)抢同一条任务:
// 输掉的那个凭据没花出去,要还回去接着投下一条——否则空着的位置要等下一个任务结束才有信号。
func TestBacklogLostRaceKeepsTheCredit(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	// 装饰器在 Agent 连入**之前**换上(处理 Agent 帧的 goroutine 读 r.store,连上之后再换是数据竞争);
	// 不恢复——收尾关的是原始 store,装饰器只是包在它外面。
	d := &racingListStore{TaskStore: s, gate: make(chan struct{})}
	r.store = d
	a := dialBacklogAgent(t, srv, "race-agent", func(string) {}) // 有位置:收到也不回,由测试看收到了什么
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("race-agent") != nil })
	useFakeProbes(r)

	// 被拒状态,两条待补,两个空位(空出一个位置记一个凭据;probe 只是「至少一个」,调两次也是一个)
	r.backlog.poolFull("race-agent", func() {})
	savePendingTask(t, s, "race-agent", "t5", 0)
	savePendingTask(t, s, "race-agent", "t6", 0)
	r.backlog.slotFreed("race-agent")
	r.backlog.slotFreed("race-agent")
	if got := creditsOf(r.backlog, "race-agent"); got != 2 {
		t.Fatalf("前提:两个空位应有两个凭据,实际 %d", got)
	}

	d.armed.Store(true)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.dispatcher().Pump("race-agent")
		}()
	}
	wg.Wait()
	d.armed.Store(false)
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("两条补投都该走到挑任务那一步(接缝是通的),实际 %d 次", got)
	}

	waitBacklog(t, "两条待补的任务没有都投出去", 2*time.Second, func() bool {
		return a.received("t5") == 1 && a.received("t6") == 1
	})
	time.Sleep(200 * time.Millisecond) // 有多余的下发会在这之前到
	for _, id := range []string{"t5", "t6"} {
		if n := a.received(id); n != 1 {
			t.Fatalf("%s 应恰好被下发一次,实际 %d 次", id, n)
		}
		if st, _ := taskStatus(s, id); st != StatusDispatched {
			t.Fatalf("%s 投出去之后应是 dispatched,实际 %s", id, st)
		}
	}
	waitInFlight(t, r, "race-agent", 2, "两条都投出去之后")
}

// TestBacklogStopsPumpingWhenTheFrameIsNotWritten 补投时帧写不出去(连接不行了):停下,不接着往下写;
// 这一条回到 pending、在途减回去;之后按退避再探——连接没断干净、也不重连的时候也有人重试。
func TestBacklogStopsPumpingWhenTheFrameIsNotWritten(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "write-agent", func(id string) {
		if id == "t5" && a.received(id) == 1 {
			a.nackFull(id)
		}
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("write-agent") != nil })
	ft := useFakeProbes(r)

	for _, id := range []string{"t1", "t2", "t3", "t4"} {
		submitBacklogTask(t, r, s, "write-agent", id)
	}
	submitBacklogTask(t, r, s, "write-agent", "t5")
	waitBacklog(t, "被拒的 t5 没有回到 pending", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "t5")
		return st == StatusPending
	})
	savePendingTask(t, s, "write-agent", "t6", 0) // 排在 t5 后面的另一条待补
	r.backlog.probe("write-agent")                // 一个空位
	armedBefore := len(ft.armed)

	// 之后的写全部失败
	var writes atomic.Int32
	dispatchWrite = func(_ *wsConn, _ context.Context, _ proto.Envelope) error {
		writes.Add(1)
		return fmt.Errorf("连接已断")
	}
	t.Cleanup(func() { dispatchWrite = nil })

	r.dispatcher().Pump("write-agent")
	if n := writes.Load(); n != 1 {
		t.Fatalf("帧没写出去之后不该接着往下写(试了 %d 次)", n)
	}
	if st, _ := taskStatus(s, "t5"); st != StatusPending {
		t.Fatalf("没写出去的 t5 应回到 pending,实际 %s", st)
	}
	if got := r.agents.InFlight("write-agent"); got != 4 {
		t.Fatalf("没写出去的那次不计在途:应为 4(t1 t2 t3 t4),实际 %d", got)
	}
	if n := a.received("t5"); n != 1 {
		t.Fatalf("写失败的那一帧到不了 Agent:t5 应只收到被拒前的那一次,实际 %d 次", n)
	}
	if got := len(ft.armed); got != armedBefore+1 {
		t.Fatalf("写失败之后应按退避再探一次(武装一次探测),武装次数 %d → %d", armedBefore, got)
	}

	// 探测到点,连接好了(恢复真的写):只补投一个
	dispatchWrite = nil
	ft.fireLast()
	waitBacklog(t, "探测之后 t5 没有被补投", 3*time.Second, func() bool { return a.received("t5") == 2 })
	time.Sleep(200 * time.Millisecond)
	if n := a.received("t6"); n != 0 {
		t.Fatalf("探测只按一个凭据补投一个:t6 不该跟着被投(收到 %d 次)", n)
	}
	if st, _ := taskStatus(s, "t5"); st != StatusDispatched {
		t.Fatalf("探测补投之后 t5 应是 dispatched,实际 %s", st)
	}
}

// TestBacklogMaxAttemptsTaskDoesNotBlockTheRest 补投时遇到一条超过最大投递次数的任务(被判成 failed):
// 它不挡后面的——凭据还回去,接着投下一个。
func TestBacklogMaxAttemptsTaskDoesNotBlockTheRest(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	var a *backlogAgent
	a = dialBacklogAgent(t, srv, "max-agent", func(id string) {
		if id == "t5" && a.received(id) == 1 {
			a.nackFull(id)
		}
	})
	waitBacklog(t, "Agent 没注册上", 3*time.Second, func() bool { return r.agents.Conn("max-agent") != nil })
	useFakeProbes(r)

	for _, id := range []string{"t1", "t2", "t3", "t4"} {
		submitBacklogTask(t, r, s, "max-agent", id)
	}
	submitBacklogTask(t, r, s, "max-agent", "t5")
	waitBacklog(t, "被拒的 t5 没有回到 pending", 3*time.Second, func() bool {
		st, _ := taskStatus(s, "t5")
		return st == StatusPending
	})

	// 一条投够了次数的任务排在 t5 前面;一个空位
	now := time.Now().UnixMilli()
	old := now - int64(time.Hour/time.Millisecond)
	burned := proto.TaskRequest{TaskID: "a-burned", Type: proto.TaskPowerShell, AgentID: "max-agent", Timeout: 30}
	if err := s.SaveTask(StoredTask{Request: burned, Status: StatusPending, Attempt: MaxTaskAttempts, CreatedAt: old, UpdatedAt: old}); err != nil {
		t.Fatalf("保存 a-burned: %v", err)
	}
	r.backlog.probe("max-agent")

	r.dispatcher().Pump("max-agent")
	if st, _ := taskStatus(s, "a-burned"); st != StatusFailed {
		t.Fatalf("投够次数的 a-burned 应被判成 failed,实际 %s", st)
	}
	if res, err := s.GetResult("a-burned"); err != nil || res == nil || !strings.Contains(res.Error, "最大投递次数") {
		t.Fatalf("a-burned 应带着「达到最大投递次数」的结果,实际 %+v(err %v)", res, err)
	}
	waitBacklog(t, "a-burned 不该挡住 t5", 3*time.Second, func() bool { return a.received("t5") >= 2 })
	time.Sleep(200 * time.Millisecond)
	if n := a.received("t5"); n != 2 {
		t.Fatalf("t5 应恰好被下发两次(第一次被拒、补投一次),实际 %d 次", n)
	}
	waitInFlight(t, r, "max-agent", 5, "a-burned 判 failed、t5 补投之后") // t1 t2 t3 t4 + t5
}

// TestBacklogTaskPassesGate 租户中央闸的判据只有一份:下发前的检查与补投挑任务共用。
func TestBacklogTaskPassesGate(t *testing.T) {
	adminConn := &wsConn{tenant: ""}
	acmeConn := &wsConn{tenant: "acme"}
	cases := []struct {
		name, taskTenant string
		conn             *wsConn
		want             bool
	}{
		{"租户任务经同租户连接", "acme", acmeConn, true},
		{"租户任务经别的租户的连接", "acme", &wsConn{tenant: "other"}, false},
		{"租户任务经没有租户的连接", "acme", adminConn, false},
		{"租户任务、没有连接", "acme", nil, false},
		{"admin 域的任务经租户连接", "", acmeConn, true},
		{"admin 域的任务经 admin 连接", "", adminConn, true},
		{"admin 域的任务、没有连接", "", nil, true},
	}
	for _, c := range cases {
		if got := taskPassesGate(StoredTask{Tenant: c.taskTenant}, c.conn); got != c.want {
			t.Errorf("%s: 应为 %v,实际 %v", c.name, c.want, got)
		}
	}
}
