package main

// 回流帧的契约表(2026-12-31 Relay 架构优化 PR 5):Agent 回来的四种任务帧(task_result / task_ack / task_nack /
// task_progress)在各种处境下做什么、不做什么——状态与次数、结果落没落、四个累计指标、审计、webhook、控制台广播、
// 在途计数、被拒状态,一行一个处境(19 行)。收进结果处理模块之前先按现在的入口(results().OnResult 等)写好、跑绿,收进去之后原样绿。
//
// 每一行直接调处理函数(不走 WS):帧的归属只看 agent_id,处理本身不依赖连接;在途计数记在注册表的 Agent 条目上,
// 所以两个 Agent 先登记上(lcRelay / Register,不开连接)。异步的只有审计落盘与 webhook 投递:等到期望的条数,
// 再等一小会儿断言没有多的。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

const (
	rcOwner  = "rc-owner" // 任务自己的 Agent
	rcOther  = "rc-other" // 别的 Agent
	rcTenant = "acme"
)

// rcSeen 一帧处理完之后看到的全部效果。
type rcSeen struct {
	status       string
	attempt      int
	saved        bool // 存储里有没有这条任务的结果(不管是不是这一帧落的)
	completed    int64
	failed       int64
	acked        int64
	nacked       int64
	auditResult  int    // 审计 task_result 的条数(这个任务)
	auditDetail  string // task_result 审计的说明(多条时接起来)
	auditTenant  string // task_result 记在哪个租户名下
	auditReject  int    // 审计 task_frame_rejected 的条数(这个任务)
	rejectTenant string // task_frame_rejected 记在哪个租户名下
	webhooks     int    // 失败告警 webhook 的条数
	broadcast    int    // 控制台收到的这一种帧(这个任务)的条数
	inFlight     int64  // 任务自己的 Agent 的在途计数
	refused      bool   // 任务自己的 Agent 是不是在被拒状态
}

func (x rcSeen) line() string {
	return fmt.Sprintf("状态=%s/%d 结果=%t 完成+%d 失败+%d 认领+%d 拒收+%d 审计:结果 %d〔租户 %q〕丢弃 %d〔租户 %q〕 webhook %d 广播 %d 在途 %d 被拒=%t",
		x.status, x.attempt, x.saved, x.completed, x.failed, x.acked, x.nacked,
		x.auditResult, x.auditTenant, x.auditReject, x.rejectTenant, x.webhooks, x.broadcast, x.inFlight, x.refused)
}

// same 期望里写了的项都要对上(审计说明只按「要有这句」查;两个租户是期望里写了才比)。
func (x rcSeen) same(w rcSeen) bool {
	x.auditDetail, w.auditDetail = "", ""
	if w.auditTenant == "" {
		x.auditTenant = ""
	}
	if w.rejectTenant == "" {
		x.rejectTenant = ""
	}
	x.auditTenant, w.auditTenant = "", ""
	x.rejectTenant, w.rejectTenant = "", ""
	return x == w
}

// rcRow 一行:处境、回哪一帧、期望。
type rcRow struct {
	name     string
	scene    func(t *testing.T, r *Relay, owner, id string) // 把任务摆到这一行的处境里
	owner    string                                         // 任务属于谁(空 = rcOwner)
	frame    string                                         // 回帧的类型;"raw" = 解不开的结果帧
	success  bool                                           // 结果帧成没成功
	from     string                                         // 回帧的 Agent(空 = 任务自己的 Agent)
	twice    bool                                           // 同一帧连回两次
	failSave bool                                           // 结果提交报错(磁盘满 / 库被锁)
	want     rcSeen
	auditHas string        // task_result 审计的说明里要有这句
	backoff  time.Duration // > 0:被拒状态下下一次探测要等多久
}

// —— 处境 ——

func rcSubmit(t *testing.T, r *Relay, owner, id string) proto.TaskRequest {
	t.Helper()
	task := proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: owner, Timeout: 30}
	tr, err := r.lifecycle().Create(Submission{Request: task, Tenant: rcTenant, Operator: "op", Source: "single"})
	if err != nil || !tr.Changed {
		t.Fatalf("建 %s: changed=%t err=%v", id, tr.Changed, err)
	}
	return task
}

func rcAcquire(t *testing.T, r *Relay, task proto.TaskRequest) {
	t.Helper()
	tr, err := r.lifecycle().AcquireDispatch(lcGet(t, r, task.TaskID), task)
	if err != nil || !tr.Changed {
		t.Fatalf("占坑 %s: changed=%t err=%v", task.TaskID, tr.Changed, err)
	}
	r.applyInFlight(tr)
}

func rcTransition(t *testing.T, r *Relay, what string, tr Transition, err error) {
	t.Helper()
	if err != nil || !tr.Changed {
		t.Fatalf("摆处境(%s): changed=%t err=%v", what, tr.Changed, err)
	}
	r.applyInFlight(tr)
}

// 已投出去、Agent 手上在跑。
func rcDispatched(t *testing.T, r *Relay, owner, id string) {
	task := rcSubmit(t, r, owner, id)
	rcAcquire(t, r, task)
}

// 已经跑完:落了一条成功的结果。
func rcCompleted(t *testing.T, r *Relay, owner, id string) {
	rcDispatched(t, r, owner, id)
	tr, err := r.lifecycle().Complete(owner, lcGet(t, r, id), proto.TaskResult{TaskID: id, Success: true, Stdout: "first"})
	rcTransition(t, r, "完成", tr, err)
}

// 投出去之后被取消。
func rcCancelled(t *testing.T, r *Relay, owner, id string) {
	rcDispatched(t, r, owner, id)
	tr, err := r.lifecycle().Cancel(lcGet(t, r, id))
	rcTransition(t, r, "取消", tr, err)
}

// 投出去之后被 reaper 超时回收回排队中(在途已经减掉)。
func rcReaped(t *testing.T, r *Relay, owner, id string) {
	rcDispatched(t, r, owner, id)
	tr, err := r.lifecycle().Reap(*lcGet(t, r, id))
	rcTransition(t, r, "回收", tr, err)
}

// 存储里没有这条任务。
func rcMissing(*testing.T, *Relay, string, string) {}

// —— 回帧 ——

func rcEnvelope(t *testing.T, row rcRow, from, id string) *proto.Envelope {
	t.Helper()
	if row.frame == "raw" {
		return &proto.Envelope{Version: proto.Version, Type: proto.TypeTaskResult, From: from, To: "relay", ID: "rc-raw",
			Payload: json.RawMessage(`{"task_id": 123, "success": true}`), TS: time.Now().UnixMilli()} // task_id 不是字符串
	}
	var payload any
	switch row.frame {
	case proto.TypeTaskResult:
		payload = rcResult(id, row.success)
	case proto.TypeTaskAck:
		payload = proto.TaskAck{TaskID: id, Status: "received"}
	case proto.TypeTaskNack:
		payload = proto.TaskNack{TaskID: id, Reason: "pool_full"}
	case proto.TypeTaskProgress:
		payload = proto.TaskProgress{TaskID: id, Step: "run", Message: "working", Percent: 10}
	default:
		t.Fatalf("不认识的帧类型 %q", row.frame)
	}
	env, err := proto.NewEnvelope(row.frame, from, "relay", payload)
	if err != nil {
		t.Fatalf("构造 %s 帧: %v", row.frame, err)
	}
	return &env
}

func rcResult(id string, success bool) proto.TaskResult {
	if success {
		return proto.TaskResult{TaskID: id, Success: true, Stdout: "ok"}
	}
	return proto.TaskResult{TaskID: id, Success: false, Error: "exit status 1", ExitCode: 1, Stderr: "boom"}
}

// rcDeliver 把一帧交给处理函数(模块收进去之后只改这里)。
func rcDeliver(r *Relay, from string, env *proto.Envelope) {
	switch env.Type {
	case proto.TypeTaskResult:
		r.results().OnResult(from, env)
	case proto.TypeTaskAck:
		r.results().OnAck(from, env)
	case proto.TypeTaskNack:
		r.results().OnNack(from, env)
	case proto.TypeTaskProgress:
		r.results().OnProgress(from, env)
	default:
		panic("rcDeliver: 不认识的帧 " + env.Type)
	}
}

// rcMetrics 四个累计计数(看一帧前后的差)。
type rcMetrics struct{ completed, failed, acked, nacked int64 }

func rcMetricsNow() rcMetrics {
	return rcMetrics{lcMetric("tasks_completed"), lcMetric("tasks_failed"), lcMetric("tasks_acked"), lcMetric("tasks_nacked")}
}

// rcLook 收集一帧处理完之后能看到的效果。
func rcLook(r *Relay, owner, id, kind string, before rcMetrics, entries []auditRecord, rec *b43Recorder, events <-chan Event) rcSeen {
	x := rcSeen{status: "<不存在>", attempt: -1}
	if cur, err := r.store.GetTask(id); err == nil && cur != nil {
		x.status, x.attempt = cur.Status, cur.Attempt
	}
	if res, _ := r.store.GetResult(id); res != nil {
		x.saved = true
	}
	after := rcMetricsNow()
	x.completed, x.failed, x.acked, x.nacked = after.completed-before.completed, after.failed-before.failed, after.acked-before.acked, after.nacked-before.nacked
	for _, e := range entries {
		switch {
		case e.Event == "task_result" && e.TaskID == id:
			x.auditResult++
			x.auditDetail += e.Detail + " | "
			x.auditTenant = e.Tenant
		case e.Event == "task_frame_rejected" && e.TaskID == id:
			x.auditReject++
			x.rejectTenant = e.Tenant
		}
	}
	x.webhooks = len(rec.byPath("/hook"))
	x.broadcast = rcCountEvent(rcDrain(events), kind, id)
	x.inFlight = r.agents.InFlight(owner)
	x.refused = r.backlog.isRefused(owner)
	return x
}

func TestResultContract(t *testing.T) {
	// 期望:状态 / 次数 / 有没有结果是每一行都写的,别的效果按行补
	want := func(status string, attempt int, saved bool) rcSeen {
		return rcSeen{status: status, attempt: attempt, saved: saved}
	}
	and := func(base rcSeen, set func(*rcSeen)) rcSeen { set(&base); return base }
	rows := []rcRow{
		// —— task_result ——
		{name: "成功的结果", scene: rcDispatched, frame: proto.TypeTaskResult, success: true,
			want: and(want(StatusCompleted, 1, true), func(x *rcSeen) { x.completed, x.auditResult, x.broadcast, x.auditTenant = 1, 1, 1, rcTenant })},
		{name: "失败的结果:记失败、告警一次", scene: rcDispatched, frame: proto.TypeTaskResult,
			want: and(want(StatusFailed, 1, true), func(x *rcSeen) {
				x.failed, x.auditResult, x.webhooks, x.broadcast, x.auditTenant = 1, 1, 1, 1, rcTenant
			})},
		{name: "取消之后才到的结果:状态不动,结果留下并照常给控制台看", scene: rcCancelled, frame: proto.TypeTaskResult, success: true,
			want:     and(want(StatusCancelled, 1, true), func(x *rcSeen) { x.auditResult, x.broadcast, x.auditTenant = 1, 1, rcTenant }),
			auditHas: "不改状态"},
		{name: "完成之后的第二个结果:不覆盖、不再广播、不再告警", scene: rcCompleted, frame: proto.TypeTaskResult,
			want:     and(want(StatusCompleted, 1, true), func(x *rcSeen) { x.auditResult, x.auditTenant = 1, rcTenant }),
			auditHas: "没有覆盖已存的"},
		{name: "结果写不进存储:什么都不算,任务留在原状态等回收重投", scene: rcDispatched, frame: proto.TypeTaskResult, success: true, failSave: true,
			want:     and(want(StatusDispatched, 1, false), func(x *rcSeen) { x.auditResult, x.inFlight, x.auditTenant = 1, 1, rcTenant }),
			auditHas: "没写进存储"},
		{name: "回收回排队中之后迟到的结果:照常记成终态,在途不动", scene: rcReaped, frame: proto.TypeTaskResult, success: true,
			want: and(want(StatusCompleted, 1, true), func(x *rcSeen) { x.completed, x.auditResult, x.broadcast, x.auditTenant = 1, 1, 1, rcTenant })},
		{name: "别的 Agent 的任务的结果:丢弃,审计记到受害任务的租户名下", scene: rcDispatched, owner: rcOther, from: rcOwner, frame: proto.TypeTaskResult, success: true,
			want: and(want(StatusDispatched, 1, false), func(x *rcSeen) { x.auditReject, x.rejectTenant, x.inFlight = 1, rcTenant, 1 })},
		{name: "存储里没有的任务的结果:同样丢弃", scene: rcMissing, frame: proto.TypeTaskResult, success: true,
			want: and(want("<不存在>", -1, false), func(x *rcSeen) { x.auditReject = 1 })},
		{name: "解不开的结果帧:整帧丢弃,连审计都不记", scene: rcDispatched, frame: "raw",
			want: and(want(StatusDispatched, 1, false), func(x *rcSeen) { x.inFlight = 1 })},
		// —— task_ack ——
		{name: "认领", scene: rcDispatched, frame: proto.TypeTaskAck,
			want: and(want(StatusAcknowledged, 1, false), func(x *rcSeen) { x.acked, x.inFlight = 1, 1 })},
		{name: "回退之后迟到的认领:它其实在跑,把在途补回来", scene: rcReaped, frame: proto.TypeTaskAck,
			want: and(want(StatusAcknowledged, 1, false), func(x *rcSeen) { x.acked, x.inFlight = 1, 1 })},
		{name: "结束之后才到的认领:不动", scene: rcCompleted, frame: proto.TypeTaskAck,
			want: want(StatusCompleted, 1, true)},
		{name: "别的 Agent 的任务的认领:丢弃,不改状态", scene: rcDispatched, owner: rcOther, from: rcOwner, frame: proto.TypeTaskAck,
			want: and(want(StatusDispatched, 1, false), func(x *rcSeen) { x.auditReject, x.rejectTenant, x.inFlight = 1, rcTenant, 1 })},
		// —— task_nack ——
		{name: "拒收(池满):退回排队中、次数退回去、进入被拒状态", scene: rcDispatched, frame: proto.TypeTaskNack,
			want:    and(want(StatusPending, 0, false), func(x *rcSeen) { x.nacked, x.refused = 1, true }),
			backoff: backlogFirstRetry},
		{name: "重复的拒收:只退一次,不再按一次池满处理", scene: rcDispatched, frame: proto.TypeTaskNack, twice: true,
			want:    and(want(StatusPending, 0, false), func(x *rcSeen) { x.nacked, x.refused = 2, true }),
			backoff: backlogFirstRetry},
		{name: "结束之后才到的拒收:任务不动(计数照记——它数的是收到的帧)", scene: rcCompleted, frame: proto.TypeTaskNack,
			want: and(want(StatusCompleted, 1, true), func(x *rcSeen) { x.nacked = 1 })},
		{name: "别的 Agent 的任务的拒收:丢弃,不回退、不进被拒状态(帧也没被收下,不计数)", scene: rcDispatched, owner: rcOther, from: rcOwner, frame: proto.TypeTaskNack,
			want: and(want(StatusDispatched, 1, false), func(x *rcSeen) { x.auditReject, x.rejectTenant, x.inFlight = 1, rcTenant, 1 })},
		// —— task_progress ——
		{name: "进度帧:原样广播", scene: rcDispatched, frame: proto.TypeTaskProgress,
			want: and(want(StatusDispatched, 1, false), func(x *rcSeen) { x.broadcast, x.inFlight = 1, 1 })},
		{name: "别的 Agent 的任务的进度帧:丢弃,不广播", scene: rcDispatched, owner: rcOther, from: rcOwner, frame: proto.TypeTaskProgress,
			want: and(want(StatusDispatched, 1, false), func(x *rcSeen) { x.auditReject, x.rejectTenant, x.inFlight = 1, rcTenant, 1 })},
	}
	for i, row := range rows {
		row := row
		t.Run(fmt.Sprintf("%02d %s", i+1, row.name), func(t *testing.T) {
			s, err := OpenStore(filepath.Join(t.TempDir(), "rc.db"))
			if err != nil {
				t.Fatalf("打开 bbolt: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			r := lcRelay(s, rcOwner)
			r.agents.Register(proto.Register{AgentID: rcOther}, nil)
			useFakeProbes(r)
			readAudit := lcAudit(t, r)
			rec := newB43Recorder(t)
			setWebhookURLs([]string{rec.baseURL + "/hook"})
			t.Cleanup(func() { setWebhookURLs(nil) })
			events, unsubscribe := rcSubscribe(t, r)
			defer unsubscribe()

			owner, from := row.owner, row.from
			if owner == "" {
				owner = rcOwner
			}
			if from == "" {
				from = owner
			}
			id := "rc-" + strconv.Itoa(i+1)
			var flaky *flakyResultStore
			if row.failSave {
				flaky = &flakyResultStore{TaskStore: r.store}
				r.WithStore(flaky)
			}
			row.scene(t, r, owner, id)
			if flaky != nil {
				flaky.failResult.Store(true)
			}

			before := rcMetricsNow()
			rcDeliver(r, from, rcEnvelope(t, row, from, id))
			if row.twice {
				rcDeliver(r, from, rcEnvelope(t, row, from, id))
			}

			// 异步的两样(审计落盘、webhook 投递)等到期望的条数;之后再等一小会儿,断言没有多的
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				entries := readAudit()
				enough := lcAuditCount(entries, "task_result", id) >= row.want.auditResult &&
					lcAuditCount(entries, "task_frame_rejected", id) >= row.want.auditReject &&
					len(rec.byPath("/hook")) >= row.want.webhooks
				if enough {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(250 * time.Millisecond)

			got := rcLook(r, owner, id, row.frame, before, readAudit(), rec, events)
			if !got.same(row.want) {
				t.Errorf("这一行的效果与表不符\n  期望 %s\n  实际 %s", row.want.line(), got.line())
			}
			if row.auditHas != "" && !strings.Contains(got.auditDetail, row.auditHas) {
				t.Errorf("task_result 审计的说明里应有「%s」,实际:%s", row.auditHas, got.auditDetail)
			}
			if row.backoff > 0 {
				if b := lcBackoff(r, owner); b != row.backoff {
					t.Errorf("被拒状态下下一次探测应等 %v,实际 %v", row.backoff, b)
				}
			}
		})
	}
}

// rcJSONCounter /api/metrics 的 JSON 里某个计数器的当前值(没有这一项按 0)。
func rcJSONCounter(t *testing.T, srv *httptest.Server, key string) int64 {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/metrics")
	if err != nil {
		t.Fatalf("GET /api/metrics: %v", err)
	}
	defer resp.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("读 /api/metrics: %v", err)
	}
	f, _ := m[key].(float64)
	return int64(f)
}

// rcPromCounter /metrics 文本里某个计数器的当前值(没有这一行按 0)。
func rcPromCounter(t *testing.T, srv *httptest.Server, name string) int64 {
	t.Helper()
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	var v int64
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), name+" ") {
			_, _ = fmt.Sscanf(sc.Text(), name+" %d", &v)
		}
	}
	return v
}

// TestAckAndNackCountersReachBothMetricsEndpoints 认领 / 拒收的计数要能从两个指标端点上读到。
// 契约表逮到的(2026-12-31 PR 5):Inc("acked") / Inc("nacked") 在加,Snapshot 的映射里却没有这两个键——
// /api/metrics 里没有这两项,/metrics 里两条恒为 0。差值从端点的输出本身量:读映射里不存在的键只会得到 0,
// 拿它做「前后差多少」的断言是恒真的。
func TestAckAndNackCountersReachBothMetricsEndpoints(t *testing.T) {
	// 不用 newBacklogRelay:它的收尾要等注册表清空才关库,而这里登记的 Agent 不开连接、不会自己下线(白等 3 秒)
	s, err := OpenStore(filepath.Join(t.TempDir(), "rc-metrics.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := lcRelay(s, rcOwner)
	useFakeProbes(r)
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	type reading struct{ jsonAck, jsonNack, promAck, promNack int64 }
	read := func() reading {
		return reading{
			jsonAck: rcJSONCounter(t, srv, "tasks_acked"), jsonNack: rcJSONCounter(t, srv, "tasks_nacked"),
			promAck: rcPromCounter(t, srv, "reins_tasks_acked_total"), promNack: rcPromCounter(t, srv, "reins_tasks_nacked_total"),
		}
	}
	before := read()

	// 一帧认领;两条不同的任务各拒一次
	ack := rcSubmit(t, r, rcOwner, "rc-metrics-ack")
	rcAcquire(t, r, ack)
	rcDeliver(r, rcOwner, rcEnvelope(t, rcRow{frame: proto.TypeTaskAck}, rcOwner, ack.TaskID))
	for _, id := range []string{"rc-metrics-nack-1", "rc-metrics-nack-2"} {
		rcAcquire(t, r, rcSubmit(t, r, rcOwner, id))
		rcDeliver(r, rcOwner, rcEnvelope(t, rcRow{frame: proto.TypeTaskNack}, rcOwner, id))
	}
	after := read()

	for _, c := range []struct {
		what      string
		got, want int64
	}{
		{"/api/metrics 的 tasks_acked", after.jsonAck - before.jsonAck, 1},
		{"/api/metrics 的 tasks_nacked", after.jsonNack - before.jsonNack, 2},
		{"/metrics 的 reins_tasks_acked_total", after.promAck - before.promAck, 1},
		{"/metrics 的 reins_tasks_nacked_total", after.promNack - before.promNack, 2},
	} {
		if c.got != c.want {
			t.Errorf("%s 应涨 %d,实际涨 %d", c.what, c.want, c.got)
		}
	}
}
