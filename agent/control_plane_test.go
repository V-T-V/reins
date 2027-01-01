package main

// Agent 控制面(第五轮第六批):任务执行协程的 panic 隔离、控制信令里的定长切片、数据面连接的写协程与重连退避、
// 任务取消句柄、shell 会话的登记 / 空闲计时 / 退出顺序。
//
// 「panic 会不会带崩进程」没法在测试进程里直接验——带崩的是整个测试进程。所以那两条用例的场景在子进程里跑
// (runInChild),父进程只看退出码;修前子进程确实带崩(退出码非零、输出里有 panic 与协程栈)。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/executors"
	"github.com/V-T-V/reins/internal/wsx"
	"github.com/V-T-V/reins/proto"
)

// ---- 测试用的执行器 ----

// flakyExecutor 第一次执行 panic,之后成功。
type flakyExecutor struct{ calls atomic.Int64 }

func (*flakyExecutor) Type() string { return "boom" }
func (e *flakyExecutor) Exec(context.Context, []byte, executors.ProgressFunc) proto.TaskResult {
	if e.calls.Add(1) == 1 {
		panic("boom: executor exploded")
	}
	return proto.TaskResult{Success: true, Stdout: "ok"}
}

type okExecutor struct{}

func (okExecutor) Type() string { return "ok_test" }
func (okExecutor) Exec(context.Context, []byte, executors.ProgressFunc) proto.TaskResult {
	return proto.TaskResult{Success: true, Stdout: "ok"}
}

// blockingExecutor 一直等到自己的 ctx 被取消。started / ended 报告第几段执行开始了 / 退出了。
type blockingExecutor struct {
	seq     atomic.Int64
	started chan int64
	ended   chan int64
}

func (e *blockingExecutor) Type() string { return "block" }
func (e *blockingExecutor) Exec(ctx context.Context, _ []byte, _ executors.ProgressFunc) proto.TaskResult {
	id := e.seq.Add(1)
	e.started <- id
	<-ctx.Done()
	e.ended <- id
	return proto.TaskResult{Success: true, Stdout: fmt.Sprintf("run %d ended", id)}
}

// syncBuffer 可并发写的日志缓冲(log 的输出端会被好几条协程同时写)。
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ticketHash 票据 SecretHash 的口径:secret 交付形态字节的 SHA256 十六进制。
func ticketHash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// ---- 测试用的极简 Relay ----

// scriptedRelay 极简 Relay:收 Agent 的主连接,等它注册之后由测试下发信令,Agent 发来的每条信令进 inbox。
type scriptedRelay struct {
	srv        *httptest.Server
	wsURL      string
	registered chan string
	inbox      chan proto.Envelope
	send       chan []byte
	readLimit  int64 // 主连接的读上限;0 = 1 MiB。考结果大小的用例要放到与真 Relay 一样(32 MiB,relay/server.go)

	mu   sync.Mutex
	conn *websocket.Conn
}

func newScriptedRelay(t *testing.T) *scriptedRelay {
	t.Helper()
	sr := &scriptedRelay{
		registered: make(chan string, 4),
		inbox:      make(chan proto.Envelope, 64),
		send:       make(chan []byte, 64),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/agent", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		limit := sr.readLimit
		if limit == 0 {
			limit = 1 << 20
		}
		c.SetReadLimit(limit)
		sr.mu.Lock()
		sr.conn = c
		sr.mu.Unlock()
		done := make(chan struct{})
		defer close(done)
		go func() {
			for {
				select {
				case data := <-sr.send:
					if c.Write(context.Background(), websocket.MessageText, data) != nil {
						return
					}
				case <-done:
					return
				}
			}
		}()
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			var env proto.Envelope
			if json.Unmarshal(data, &env) != nil {
				continue
			}
			if env.Type == proto.TypeRegister {
				sr.registered <- env.From
				continue
			}
			sr.inbox <- env
		}
	})
	sr.srv = httptest.NewServer(mux)
	sr.wsURL = wsURL(sr.srv)
	t.Cleanup(func() {
		sr.mu.Lock()
		c := sr.conn
		sr.mu.Unlock()
		if c != nil {
			c.CloseNow()
		}
		sr.srv.Close()
	})
	return sr
}

func mustEnvelope(t *testing.T, typ string, payload any) proto.Envelope {
	t.Helper()
	env, err := proto.NewEnvelope(typ, "relay", "", payload)
	if err != nil {
		t.Fatalf("构造 %s 信封失败: %v", typ, err)
	}
	return env
}

func (sr *scriptedRelay) sendEnvelope(t *testing.T, env proto.Envelope) {
	t.Helper()
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("序列化 %s 信封失败: %v", env.Type, err)
	}
	sr.send <- raw
}

// wait 等 inbox 里出现指定类型(且载荷里的 task_id 对得上,taskID 非空时)的信封。
func (sr *scriptedRelay) wait(t *testing.T, typ, taskID string, d time.Duration) proto.Envelope {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case env := <-sr.inbox:
			if env.Type != typ {
				continue
			}
			if taskID != "" {
				var id struct {
					TaskID string `json:"task_id"`
				}
				if env.Decode(&id) != nil || id.TaskID != taskID {
					continue
				}
			}
			return env
		case <-deadline:
			t.Fatalf("等 Agent 发来 %s(%s)超时", typ, taskID)
			return proto.Envelope{}
		}
	}
}

// startAgent 起 Agent 连到 scriptedRelay,等它注册。用例结束时主循环一定已经退出(见 startAgentRun)。
func startAgent(t *testing.T, sr *scriptedRelay, agentID string, maxTasks int, disp *executors.Dispatcher) *Agent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	a := NewAgent(Config{AgentID: agentID, RelayURL: sr.wsURL, Heartbeat: 15 * time.Second, MaxConcurrentTasks: maxTasks}, disp)
	startAgentRun(t, ctx, cancel, a.Run)
	select {
	case id := <-sr.registered:
		if id != agentID {
			t.Fatalf("Relay 收到的 agentID 应是 %s,实际 %s", agentID, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Agent 没有注册")
	}
	return a
}

// waitPoolIdle 等工作池的位置全部还回来。任务的结果是在池的位置还回去之前发出的(先发结果、协程退出时才还位置):
// 收到结果立刻再投,位置可能还没还——GitHub 的 runner(2 核、带 -race)上撞到过,第二次投递被 NACK。
// 这同时是「panic 的任务把位置还回去了」的显式断言:位置漏了,这里会等到超时。
func waitPoolIdle(t *testing.T, a *Agent) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(a.pool.slots) != cap(a.pool.slots) {
		if time.Now().After(deadline) {
			t.Fatalf("等工作池的位置还回来超时(空位 %d / %d)", len(a.pool.slots), cap(a.pool.slots))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// runInChild 在子进程里跑场景:考的是「panic 会不会带崩进程」,带崩的是整个测试进程。
func runInChild(t *testing.T, child func(*testing.T)) {
	t.Helper()
	const childEnv = "REINS_AGENT_PANIC_CHILD"
	if os.Getenv(childEnv) == "1" {
		child(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("子进程里 Agent 被 panic 带崩(或场景没走完): %v\n%s", err, out)
	}
}

// TestTaskPanicDoesNotKillTheAgentAndReportsFailure 执行器 panic:Agent 进程要活着,任务要有失败结果,
// 失败结果不进幂等缓存(重投同一个任务有机会成功),池里的位置要还回去。
//
// 修前:任务是在 WorkerPool.TrySubmit 起的协程里跑的,那条协程没有 recover(Submit 有,但实际用的是 TrySubmit)——
// 一个执行器 panic 带崩整个 Agent:这台机器上全部会话 / 传输 / 隧道一起断,任务没有结果,Relay 那头等到超时。
func TestTaskPanicDoesNotKillTheAgentAndReportsFailure(t *testing.T) {
	runInChild(t, func(t *testing.T) {
		sr := newScriptedRelay(t)
		disp := executors.New()
		disp.Register(&flakyExecutor{})
		disp.Register(okExecutor{})
		a := startAgent(t, sr, "panic-agent", 1, disp) // 池只有一个位置:panic 的任务要是不还位置,下一个任务就永远排不上
		boom := func() {
			sr.sendEnvelope(t, mustEnvelope(t, proto.TypeTaskRequest, proto.TaskRequest{TaskID: "t-boom", Type: "boom", AgentID: "panic-agent"}))
		}

		boom()
		got := decodeResult(t, sr.wait(t, proto.TypeTaskResult, "t-boom", 8*time.Second))
		if got.Success || !strings.Contains(got.Error, "panic") {
			t.Fatalf("执行器 panic 的任务应回失败结果并说明原因,实际 %+v", got)
		}
		waitPoolIdle(t, a) // panic 的任务结束后,池里唯一的位置要还回去
		// 同一个任务 ID 重投(调用方没拿到结果时的重试):不该拿缓存的失败顶回去
		boom()
		if got := decodeResult(t, sr.wait(t, proto.TypeTaskResult, "t-boom", 8*time.Second)); !got.Success {
			t.Fatalf("panic 的失败结果不该进幂等缓存——重投同一个任务应再执行一次,实际 %+v", got)
		}
		waitPoolIdle(t, a)
		sr.sendEnvelope(t, mustEnvelope(t, proto.TypeTaskRequest, proto.TaskRequest{TaskID: "t-ok", Type: "ok_test", AgentID: "panic-agent"}))
		if got := decodeResult(t, sr.wait(t, proto.TypeTaskResult, "t-ok", 8*time.Second)); !got.Success {
			t.Fatalf("panic 的任务之后 Agent 应照常执行下一个任务,实际 %+v", got)
		}
	})
}

func decodeResult(t *testing.T, env proto.Envelope) proto.TaskResult {
	t.Helper()
	var got proto.TaskResult
	if len(env.Payload) == 0 || env.Decode(&got) != nil {
		t.Fatalf("task_result 载荷解析失败: %s", string(env.Payload))
	}
	return got
}

// TestMalformedXferTicketDoesNotKillTheAgent Relay 推来畸形 / 不完整的直连票据信令:Agent 不该 panic,
// 不完整的票据不入库,完整的照常能收能用。
//
// 修前:日志里对票据 ID 定长切片(grant.TicketID[:8]),ID 来自 Relay、长度不定——不带载荷的信封 Decode 直接返回,
// 票据 ID 是空串,一切片就 panic;这一支没有 panic 隔离,panic 沿 recvLoop 一路上去,带崩 Agent。
func TestMalformedXferTicketDoesNotKillTheAgent(t *testing.T) {
	runInChild(t, func(t *testing.T) {
		sr := newScriptedRelay(t)
		disp := executors.New()
		disp.Register(okExecutor{})
		startAgent(t, sr, "ticket-agent", 1, disp)

		var logs syncBuffer
		log.SetOutput(&logs)
		defer log.SetOutput(os.Stderr)

		soon := time.Now().Add(time.Minute).Unix()
		complete := proto.XferTicketGrant{SecretHash: ticketHash("s"), Path: "/tmp/x", Direction: "upload", ExpiryUnix: soon}
		// 每种缺一项的票据(缺的那项写在 ID 里),外加一张不带载荷的
		missing := []struct {
			name string
			fix  func(g *proto.XferTicketGrant)
		}{
			{"id", func(g *proto.XferTicketGrant) { g.TicketID = "" }}, // 票据 ID 是空串
			{"hash", func(g *proto.XferTicketGrant) { g.SecretHash = "" }},
			{"path", func(g *proto.XferTicketGrant) { g.Path = "" }},
			{"dir", func(g *proto.XferTicketGrant) { g.Direction = "" }},
			{"exp", func(g *proto.XferTicketGrant) { g.ExpiryUnix = 0 }},
		}
		sr.sendEnvelope(t, proto.Envelope{Version: proto.Version, Type: proto.TypeXferTicket})
		for _, m := range missing {
			g := complete
			g.TicketID = "tk-no-" + m.name
			m.fix(&g)
			sr.sendEnvelope(t, mustEnvelope(t, proto.TypeXferTicket, g))
		}
		// 完整、但 ID 不足 8 个字符(日志里以前定长切片)
		short := complete
		short.TicketID = "abc"
		sr.sendEnvelope(t, mustEnvelope(t, proto.TypeXferTicket, short))
		// 一张正常的票据
		good := complete
		good.TicketID = "tk-ok-00000001"
		sr.sendEnvelope(t, mustEnvelope(t, proto.TypeXferTicket, good))
		// Agent 活着:下一个任务照常执行
		sr.sendEnvelope(t, mustEnvelope(t, proto.TypeTaskRequest, proto.TaskRequest{TaskID: "t-ok", Type: "ok_test", AgentID: "ticket-agent"}))
		if got := decodeResult(t, sr.wait(t, proto.TypeTaskResult, "t-ok", 8*time.Second)); !got.Success {
			t.Fatalf("畸形票据之后 Agent 应照常执行任务,实际 %+v", got)
		}
		text := logs.String()
		if n := strings.Count(text, "票据不完整"); n != len(missing)+1 {
			t.Errorf("字段不全的票据应各记一条「不完整」(共 %d 条),实际 %d 条。日志:\n%s", len(missing)+1, n, text)
		}
		for _, m := range missing {
			if strings.Contains(text, "收到票据 tk-no-"+m.name) {
				t.Errorf("缺 %s 的票据不该当成收到了。日志:\n%s", m.name, text)
			}
		}
		if !strings.Contains(text, "收到票据 abc (") {
			t.Errorf("ID 不足 8 个字符的完整票据应原样记进日志(不 panic)。日志:\n%s", text)
		}
		for _, tk := range []struct{ id, secret, path, dir string }{
			{"tk-ok-00000001", "s", "/tmp/x", "upload"},
			{"abc", "s", "/tmp/x", "upload"},
		} {
			if !xferTickets.verifyConsume(tk.id, tk.secret, tk.path, tk.dir, false) {
				t.Errorf("完整票据 %s 应已入库可用", tk.id)
			}
		}
		if xferTickets.verifyConsume("", "s", "/tmp/x", "upload", false) {
			t.Error("票据 ID 是空串的票据不该入库")
		}
	})
}

// TestTrySubmitSurvivesAPanickingJob 工作池自己的兜底:直接交给 TrySubmit 的任务 panic,协程不带崩进程,池里的位置照常还回去。
// 任务的失败结果由 runTask 回;这条钉的是池那一层(Submit 早就有 recover,TrySubmit 此前没有)。
func TestTrySubmitSurvivesAPanickingJob(t *testing.T) {
	runInChild(t, func(t *testing.T) {
		p := NewWorkerPool(1)
		if !p.TrySubmit(func() { panic("job exploded") }) {
			t.Fatal("池是空的,提交应成功")
		}
		p.Wait()
		ran := make(chan struct{})
		if !p.TrySubmit(func() { close(ran) }) {
			t.Fatal("panic 的任务结束后,池里的位置应还回去")
		}
		p.Wait()
		select {
		case <-ran:
		default:
			t.Fatal("第二个任务没有执行")
		}
		// 阻塞版 Submit 与不限并发的模式走的是同一条路
		p.Submit(context.Background(), func() { panic("job exploded") })
		p.Wait()
		free := NewWorkerPool(0)
		if !free.TrySubmit(func() { panic("job exploded") }) {
			t.Fatal("不限并发时提交应成功")
		}
		free.Wait()
	})
}

// ---- 数据面连接 ----

type dataConnOutcome int

const (
	dataConnDroppedAfterAck dataConnOutcome = iota // 握手完成后立刻被掐断
	dataConnRejected                               // 不握手,直接关
)

// dataConnFakeRelay 假 Relay 的数据面端点。outcome(n) 按连接序号决定第 n 条连接的结局。
func dataConnFakeRelay(outcome func(n int) dataConnOutcome) *httptest.Server {
	var n atomic.Int64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := outcome(int(n.Add(1)) - 1)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		if out == dataConnRejected {
			return
		}
		if _, _, err := c.Read(r.Context()); err != nil { // data_join
			return
		}
		ack, _ := proto.NewEnvelope(proto.TypeDataConnAck, "relay", "", nil)
		raw, _ := json.Marshal(ack)
		_ = c.Write(r.Context(), websocket.MessageText, raw)
	}))
}

// wsxWriterGoroutines 当前活着的 wsx 写协程数(按协程块数:同一个协程的栈里写协程的函数名会出现两次)。
func wsxWriterGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			total := 0
			for _, g := range strings.Split(string(buf[:n]), "\n\n") {
				for _, line := range strings.Split(g, "\n") {
					// 「created by …」那一行说的是谁起的协程,不算
					if !strings.HasPrefix(line, "created by ") && strings.Contains(line, "wsx.(*Writer).Start.func1") {
						total++
						break
					}
				}
			}
			return total
		}
		buf = make([]byte, 2*len(buf))
	}
}

// TestDataConnWriterStopsWhenTheDataConnectionDrops 数据连接断开之后,它的写协程要跟着退出。
//
// 修前:写协程绑的是主连接的 ctx——数据连接自己断了(主连接还在)它不退出,卡在等写入队列上,直到主连接断开;
// 数据连接每重连一次多漏一个(连同它攥着的旧连接)。主连接几天不断、网络一抖就攒一堆。
func TestDataConnWriterStopsWhenTheDataConnectionDrops(t *testing.T) {
	srv := dataConnFakeRelay(func(int) dataConnOutcome { return dataConnDroppedAfterAck })
	t.Cleanup(srv.Close)
	a := &Agent{cfg: Config{AgentID: "data-agent", RelayURL: wsURL(srv)}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	before := wsxWriterGoroutines()
	const rounds = 3
	for i := 0; i < rounds; i++ {
		if err := a.runDataConn(ctx, &wsConn{Writer: wsx.New(nil)}, i); err == nil {
			t.Fatal("连接被掐断后 runDataConn 应返回错误")
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for wsxWriterGoroutines() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := wsxWriterGoroutines(); got != before {
		t.Fatalf("数据连接断了 %d 次之后多出 %d 个写协程没退出(%d → %d)", rounds, got-before, before, got)
	}
}

// TestDataConnReconnectBackoffRestartsAfterAStableConnection 数据连接的重连退避:连上并稳定保持过的连接断开,
// 退避从头来;没连上过的断开(拨号失败 / Relay 不握手)照旧翻倍。主连接早就是这个口径(稳定 60s 后复位),
// 数据连接这条循环此前一直翻倍、不复位——长时间运行后每断一次都等满 30s,这期间传输全挤回主连接。
func TestDataConnReconnectBackoffRestartsAfterAStableConnection(t *testing.T) {
	// 第 0、2 条握手后被掐断,其余不握手直接关
	outcome := func(n int) dataConnOutcome {
		if n == 0 || n == 2 {
			return dataConnDroppedAfterAck
		}
		return dataConnRejected
	}
	run := func(t *testing.T, stableFor time.Duration, want []time.Duration) {
		srv := dataConnFakeRelay(outcome)
		t.Cleanup(srv.Close)
		waits := make(chan time.Duration, 32)
		prevStable, prevWait := dataConnStableFor, dataConnWait
		dataConnStableFor, dataConnWait = stableFor, func(ctx context.Context, d time.Duration) bool {
			select {
			case waits <- d:
			default:
			}
			return ctx.Err() == nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
			dataConnStableFor, dataConnWait = prevStable, prevWait // 循环退出了才恢复,免得和它抢
		})
		a := &Agent{cfg: Config{AgentID: "backoff-agent", RelayURL: wsURL(srv)}}
		go func() {
			defer close(done)
			a.dataConnLoop(ctx, &wsConn{Writer: wsx.New(nil)}, 0)
		}()
		var got []time.Duration
		for len(got) < len(want) {
			select {
			case d := <-waits:
				got = append(got, d)
			case <-time.After(10 * time.Second):
				t.Fatalf("重连退避的等待次数不够:等到 %v,应有 %v", got, want)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("重连退避序列应是 %v,实际 %v", want, got)
		}
	}
	t.Run("连上过的连接断开之后从头退避", func(t *testing.T) {
		run(t, 0, []time.Duration{time.Second, 2 * time.Second, time.Second, 2 * time.Second, 4 * time.Second})
	})
	t.Run("没稳定过的断开照旧翻倍", func(t *testing.T) {
		run(t, time.Hour, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second})
	})
}

// ---- 任务取消 ----

// newTestWSConn 一条真实 WebSocket 连接上的 wsConn(写端已启动,对端收下就丢):给直接调方法的用例用。
func newTestWSConn(t *testing.T) *wsConn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		go func() {
			defer c.CloseNow()
			for {
				// 读循环不能用请求的 context:处理函数一返回它就取消了
				if _, _, err := c.Read(context.Background()); err != nil {
					return
				}
			}
		}()
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, srv.URL, nil) //nolint:bodyclose // 成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { c.CloseNow() })
	wc := newWSConn(c)
	wc.startWriter(ctx)
	return wc
}

// TestFinishingOneRunOfATaskIDKeepsTheCancelHandleOfTheNext 同一个任务 ID 的两段执行重叠:前一段结束时不该把后一段的
// 取消句柄从表里摘掉——否则这条任务从此取消不了。重叠的两段在这里是带着不同幂等键的两份帧(等的那一份等不到、
// 自己执行时也会重叠);同一个幂等键的两份帧不重叠——后来的一份在等,见 idempotency_inflight_test.go。
func TestFinishingOneRunOfATaskIDKeepsTheCancelHandleOfTheNext(t *testing.T) {
	wc := newTestWSConn(t)
	defer resultQueue.drain()
	disp := executors.New()
	block := &blockingExecutor{started: make(chan int64, 4), ended: make(chan int64, 4)}
	disp.Register(block)
	a := NewAgent(Config{AgentID: "overlap-agent"}, disp)
	// 任务 ID 每次都要是新的:上一遍跑完的结果留在进程级的幂等缓存里(按幂等键取,没带键的按任务 ID 取),
	// 用固定的 ID 时 -count=N 的第二遍起命中缓存、任务根本不执行(稳定性重复时撞到过)
	taskID := fmt.Sprintf("t-inflight-overlap-%d", time.Now().UnixNano())
	start := func(key string) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.runTask(context.Background(), wc, mustEnvelope(t, proto.TypeTaskRequest,
				proto.TaskRequest{TaskID: taskID, Type: "block", IdempotencyKey: taskID + key}))
		}()
		return done
	}
	waitRun := func(ch <-chan int64, want int64, what string) {
		t.Helper()
		select {
		case id := <-ch:
			if id != want {
				t.Fatalf("%s:应是第 %d 段,实际第 %d 段", what, want, id)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s:第 %d 段没有动静", what, want)
		}
	}

	done1 := start("first")
	waitRun(block.started, 1, "第一段开始")
	firstCancel, ok := activeTasks.load(taskID)
	if !ok {
		t.Fatal("第一段执行应在取消表里")
	}
	done2 := start("second")
	waitRun(block.started, 2, "第二段开始")

	firstCancel() // 第一段被取消(Relay 的 task_cancel,或者断线):它走完收尾
	waitRun(block.ended, 1, "第一段执行退出")
	select {
	case <-done1: // 走到这里 runTask 已经返回:收尾(含摘取消句柄)做完了
	case <-time.After(3 * time.Second):
		t.Fatal("第一段的 runTask 没有返回")
	}

	// 第二段还在跑:取消它要管用
	a.handleCancel(mustEnvelope(t, proto.TypeTaskCancel, proto.TaskCancel{TaskID: taskID}))
	waitRun(block.ended, 2, "前一段结束之后取消同一个任务 ID 的后一段")
	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		t.Fatal("第二段的 runTask 没有返回")
	}
	if _, ok := activeTasks.load(taskID); ok {
		t.Fatal("两段都结束之后,取消表里不该还留着这个任务 ID")
	}
}

// ---- shell 会话 ----

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

// TestShellSessionLastInputAccessIsSynchronized 写 stdin(更新空闲时间)与空闲回收(读空闲时间)并发:
// 两边在同一把锁下。这条要在竞态检测下才看得出(Linux 的 CI 与门禁带 -race)。
func TestShellSessionLastInputAccessIsSynchronized(t *testing.T) {
	sm := NewSessionManager()
	sm.sessions["racy"] = &ShellSession{ID: "racy", stdin: nopWriteCloser{}, lastInput: time.Now()}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_ = sm.WriteInput("racy", []byte("x"))
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				sm.ReapIdle(time.Hour)
			}
		}()
	}
	wg.Wait()
}

// testInteractiveShell 本机上又快又好找的、读 stdin 不退出的程序(只当「起一个会话进程」用)。
func testInteractiveShell() string {
	if runtime.GOOS == "windows" {
		return "cmd.exe"
	}
	return "sh"
}

// openTestSession 开一条测试会话,并登记收尾(进程一定要被收掉:被拒绝的用例不该留下没人管的进程)。
func openTestSession(t *testing.T, sm *SessionManager, id, shell string, cb func(proto.ShellOutput)) (*ShellSession, error) {
	t.Helper()
	err := sm.OpenSession(id, 80, 24, shell, cb)
	sm.mu.Lock()
	sess := sm.sessions[id]
	sm.mu.Unlock()
	if sess != nil {
		t.Cleanup(func() {
			sess.cancel()
			_ = sess.stdin.Close()
		})
	}
	return sess, err
}

// TestOpeningAShellSessionWithAnIDInUseIsRefused 同一个会话 ID 开第二次:拒绝,第一条会话原样留着;关掉之后这个 ID 可以再用。
//
// 修前:直接覆盖——旧 shell 进程成了没人管的孤儿(表里已经没有它,断线时的 CloseAll、空闲回收都够不着),
// 旧会话的 stdout 还会录进新会话的录屏文件,它退出时按 ID 把新会话关掉。
func TestOpeningAShellSessionWithAnIDInUseIsRefused(t *testing.T) {
	sm := NewSessionManager()
	t.Cleanup(sm.CloseAll)
	cb := func(proto.ShellOutput) {}
	shell := testInteractiveShell()

	first, err := openTestSession(t, sm, "dup-1", shell, cb)
	if err != nil {
		t.Fatalf("第一次开会话应成功: %v", err)
	}
	if second, err := openTestSession(t, sm, "dup-1", shell, cb); err == nil {
		t.Fatalf("同一个会话 ID 开第二次应被拒绝(此前直接覆盖,旧 shell 进程成了没人管的孤儿),实际开出了 %q", second.ID)
	}
	sm.mu.Lock()
	cur, n := sm.sessions["dup-1"], len(sm.sessions)
	sm.mu.Unlock()
	if cur != first || n != 1 {
		t.Fatalf("表里应还是第一条会话,实际 %d 条、还是第一条=%v", n, cur == first)
	}
	sm.CloseSession("dup-1", "test")
	if _, err := openTestSession(t, sm, "dup-1", shell, cb); err != nil {
		t.Fatalf("关掉之后同一个会话 ID 应可再用: %v", err)
	}
}

// TestOpeningAShellSessionWithAnUnsafeIDIsRefused 会话 ID 来自 Relay,又被直接拼成录屏文件名(<ID>.cast):
// 空的、带路径分隔符 / 「..」 / 控制字符 / 空格的、过长的 ID 都拒绝,进程都不起。
func TestOpeningAShellSessionWithAnUnsafeIDIsRefused(t *testing.T) {
	sm := NewSessionManager()
	t.Cleanup(sm.CloseAll)
	cb := func(proto.ShellOutput) {}
	for _, id := range []string{
		"", "..", "../escape", `..\escape`, "a/b", `a\b`, "with\x00nul", "with\nnewline", "with space", strings.Repeat("x", 200),
	} {
		if sess, err := openTestSession(t, sm, id, testInteractiveShell(), cb); err == nil {
			t.Errorf("会话 ID %q 应被拒绝,实际开出了会话 %q", id, sess.ID)
		}
	}
	if n := len(sm.sessions); n != 0 {
		t.Errorf("被拒绝的 ID 不该在会话表里留下东西,实际 %d 条", n)
	}
	// Relay 生成的形态(「shell-」加数字与字母)照常能开
	if _, err := openTestSession(t, sm, "shell-1734600000123456700ab", testInteractiveShell(), cb); err != nil {
		t.Errorf("正常的会话 ID 应能开会话: %v", err)
	}
}

func TestSessionRegistryKeepsTheFirstSessionForAnID(t *testing.T) {
	sm := NewSessionManager()
	newSess := func() *ShellSession {
		return &ShellSession{ID: "dup-add", stdin: nopWriteCloser{}, cancel: func() {}}
	}
	first := newSess()
	if !sm.add(first) {
		t.Fatal("第一次登记应成功")
	}
	if sm.add(newSess()) {
		t.Fatal("同一个会话 ID 登记第二次应被拒绝")
	}
	if sm.sessions["dup-add"] != first {
		t.Fatal("被拒绝的登记不该顶掉先登记的那条")
	}
	// 按会话收尾时只动自己登记的那条:表里已经是别的会话了就不动它
	other := newSess()
	sm.sessions["dup-add"] = other
	sm.closeIf(first, "test")
	if sm.sessions["dup-add"] != other {
		t.Fatal("表里已经是别的会话时,旧会话的收尾不该把它摘掉")
	}
	sm.closeIf(other, "test")
	if _, ok := sm.sessions["dup-add"]; ok {
		t.Fatal("按会话收尾之后表里不该还留着它")
	}
}

// TestShellExitComesAfterTheLastOutput 会话进程退出前的最后一段输出要先送到,Exit 帧排在全部输出之后;
// 送出去的 stdout 原样进录屏文件。
//
// 修前:cmd.Wait() 一返回就发 Exit,不等两个读协程把管道里的输出送完——CLI 的 reins shell 收到 Exit 就退出,
// 最后一段输出在 CLI 里直接丢(录屏也在 Exit 之后被关掉);Wait 还会顺手关掉管道,读协程没来得及读的尾部一起丢。
func TestShellExitComesAfterTheLastOutput(t *testing.T) {
	sm := NewSessionManager()
	t.Cleanup(sm.CloseAll)
	var mu sync.Mutex
	var order []string
	var stdout []byte
	release := make(chan struct{})
	exited := make(chan struct{})
	cb := func(out proto.ShellOutput) {
		if out.Exit {
			mu.Lock()
			order = append(order, "exit")
			mu.Unlock()
			close(exited)
			return
		}
		// 输出帧还压在回调里(回调里是网络写):进程这时已经退出了
		<-release
		data, err := base64.StdEncoding.DecodeString(out.DataB64)
		if err != nil {
			t.Errorf("输出帧不是合法的 base64: %v", err)
		}
		mu.Lock()
		order = append(order, "data:"+out.Stream)
		if out.Stream == "stdout" {
			stdout = append(stdout, data...)
		}
		mu.Unlock()
	}
	if err := sm.OpenSession("tail-1", 80, 24, "whoami", cb); err != nil { // whoami:打一行就退出
		t.Fatalf("开会话应成功: %v", err)
	}
	recPath := filepath.Join(recordingDir(), "tail-1.cast")
	t.Cleanup(func() { _ = os.Remove(recPath) })

	premature := false
	select {
	case <-exited:
		premature = true
	case <-time.After(1500 * time.Millisecond):
	}
	close(release)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("没有发出 Exit 帧")
	}
	mu.Lock()
	got := append([]string(nil), order...)
	delivered := string(stdout)
	mu.Unlock()
	if premature || len(got) < 2 || got[len(got)-1] != "exit" {
		t.Fatalf("Exit 帧应排在全部输出之后:输出还压着时 Exit 已发出=%v,顺序 %v", premature, got)
	}
	for _, s := range got[:len(got)-1] {
		if !strings.HasPrefix(s, "data:") {
			t.Fatalf("Exit 之后还有输出帧: %v", got)
		}
	}
	// 录屏:送出去的 stdout 要原样在里面
	rec, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("读录屏文件失败: %v", err)
	}
	if recorded := recordedOutput(t, rec); recorded != delivered || delivered == "" {
		t.Fatalf("录屏里的输出应与送出去的 stdout 相同。录屏 %q,送出 %q", recorded, delivered)
	}
}

// recordedOutput 从 asciinema v2 格式的录屏里取出全部输出(第一行是头,之后每行 [相对秒, "o", 内容])。
func recordedOutput(t *testing.T, rec []byte) string {
	t.Helper()
	var out strings.Builder
	for _, line := range bytes.Split(rec, []byte("\n"))[1:] {
		if len(line) == 0 {
			continue
		}
		var entry []json.RawMessage
		if json.Unmarshal(line, &entry) != nil || len(entry) != 3 {
			t.Fatalf("录屏的某一行不是 [相对秒, 类型, 内容]: %q", line)
		}
		var kind, text string
		if json.Unmarshal(entry[1], &kind) != nil || json.Unmarshal(entry[2], &text) != nil {
			t.Fatalf("录屏的某一行解析不了: %q", line)
		}
		if kind == "o" {
			out.WriteString(text)
		}
	}
	return out.String()
}
