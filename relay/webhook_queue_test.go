package main

// 第五轮第四十三批:只有修后才有的东西——每个地址自己的发送队列与限速、给人看的那一行、stderr 的末尾、
// 每分钟至多一条的日志闸、Prometheus 的三个计数。(修前就编译得过的那 9 条在 webhook_delivery_test.go;
// 这个文件用到的名字修前没有。)

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/V-T-V/reins/proto"
)

// b43HoldSink 收下请求但先不应答,等放行再回 200——让工作协程卡在第一条上,好往队列里塞。
type b43HoldSink struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []map[string]any
	gate   chan struct{}
	once   sync.Once
}

func newB43HoldSink(t *testing.T) *b43HoldSink {
	t.Helper()
	s := &b43HoldSink{gate: make(chan struct{})}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		s.mu.Lock()
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()
		<-s.gate
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	t.Cleanup(s.srv.Close) // 清理按后进先出:先放行(下一行登记的),再关服务——反过来会卡在没放行的请求上
	t.Cleanup(s.release)
	return s
}

func (s *b43HoldSink) release() { s.once.Do(func() { close(s.gate) }) }

func (s *b43HoldSink) received() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.bodies...)
}

// b43StampSink 给每条到达的请求记下时刻(量同一个地址两次发送之间的间隔用)。
type b43StampSink struct {
	srv    *httptest.Server
	mu     sync.Mutex
	stamps []time.Time
}

func newB43StampSink(t *testing.T) *b43StampSink {
	t.Helper()
	s := &b43StampSink{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.mu.Lock()
		s.stamps = append(s.stamps, time.Now())
		s.mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *b43StampSink) times() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.stamps...)
}

// b43OnlyQueue 只配了一个地址时它的队列。
func b43OnlyQueue(t *testing.T) *webhookQueue {
	t.Helper()
	targets := currentWebhookTargets()
	if len(targets) != 1 || targets[0].q == nil {
		t.Fatalf("应只配了一个地址,实际 %d 个", len(targets))
	}
	return targets[0].q
}

// TestWebhookQueueOverflowDropsTheOldestAndCounts 队列容量 2:第一条被工作协程取走(卡在接收端),
// 第 2、3 条排着,第 4 条进来时最旧的(第 2 条)被丢——丢的记进 webhook_dropped_total。放行之后收到的应是第 1、5、6 条。
func TestWebhookQueueOverflowDropsTheOldestAndCounts(t *testing.T) {
	sink := newB43HoldSink(t)
	oldCap := webhookQueueCap
	webhookQueueCap = 2
	t.Cleanup(func() { webhookQueueCap = oldCap })
	setWebhookURLs([]string{"json=" + sink.srv.URL + "/hook"})
	t.Cleanup(func() { setWebhookURLs(nil) })

	before := num(metrics.Snapshot()["webhook_dropped_total"])
	// 先只排第一条,等它被工作协程取走、卡在接收端(这样后面五条进来时队列是空的,丢哪几条才是定的)
	notifyWebhook("overflow", map[string]any{"i": 0})
	b43WaitUntil(t, "第一条到了接收端", func() bool { return len(sink.received()) >= 1 && b43OnlyQueue(t).depth() == 0 }, 5*time.Second)
	for i := 1; i < 6; i++ {
		notifyWebhook("overflow", map[string]any{"i": i})
	}
	// 第 1、2 条排着;第 3 条进来时第 1 条被丢,第 4 条挤掉第 2 条,第 5 条挤掉第 3 条
	b43WaitUntil(t, "丢了正好 3 条", func() bool { return num(metrics.Snapshot()["webhook_dropped_total"]) == before+3 }, 5*time.Second)
	sink.release()
	b43WaitUntil(t, "三条都送到", func() bool { return len(sink.received()) >= 3 }, 5*time.Second)

	received := sink.received()
	got := make([]int, 0, len(received))
	for _, b := range received {
		data, _ := b["data"].(map[string]any)
		got = append(got, int(num(data["i"])))
	}
	if fmt.Sprint(got) != "[0 4 5]" {
		t.Errorf("收到的应是第 1、5、6 条(最旧的先丢),实际 %v", got)
	}
	time.Sleep(100 * time.Millisecond)
	if d := num(metrics.Snapshot()["webhook_dropped_total"]) - before; d != 3 {
		t.Errorf("webhook_dropped_total 应正好多 3 条(容量 2、共 6 条、第一条已被取走),实际多 %d", d)
	}
}

// TestWebhookClosingWhileDrainingDoesNotPanic 队列还在一条一条发的时候被关掉(换地址列表 / 用例收尾),工作协程要平静地退出。
// 第一版把「队列空不空」与「取下一条」放在两段临界区里:发完一条上锁看一眼、解锁,下一轮再上锁取——中间被 close() 清空就取到
// 空切片。所有访问都在锁里,竞态检测器报不了;Windows 上没撞到,Linux 的 CI 上 panic 了。这里排几条、发到一半就关,重复很多轮
// (panic 在工作协程里,会直接终止整个测试进程——所以这条用例过了就是没 panic)。
func TestWebhookClosingWhileDrainingDoesNotPanic(t *testing.T) {
	rec := newB43Recorder(t)
	for i := 0; i < 1500; i++ {
		setWebhookURLs([]string{rec.baseURL + "/hook"})
		for k := 0; k < 3; k++ {
			notifyWebhook("close_probe", map[string]any{"i": k})
		}
		// 关的时刻错开:有的轮次立刻关(多半还在发第一条),有的等一小会儿
		if i%3 != 0 {
			time.Sleep(time.Duration(i%5) * 100 * time.Microsecond)
		}
		setWebhookURLs(nil)
	}
	time.Sleep(200 * time.Millisecond) // 让还在飞的那几条发完
}

// TestWebhookASlowTargetDoesNotHoldUpTheOthers 一个地址卡住(接收端不应答)时,别的地址的告警照发:
// 每个地址自己的队列,地址之间不排队。(第一版是全局一个队列,真机上量到:慢地址每条压 1.5 秒,
// 40 条告警把后面的 Agent 离线通知挡了一分多钟。)
func TestWebhookASlowTargetDoesNotHoldUpTheOthers(t *testing.T) {
	hold := newB43HoldSink(t)
	rec := newB43Recorder(t)
	setWebhookURLs([]string{hold.srv.URL + "/hook", rec.baseURL + "/fast"})
	t.Cleanup(func() { setWebhookURLs(nil) })

	notifyWebhook("first", map[string]any{"i": 0}) // 这一条卡在慢地址上
	b43WaitUntil(t, "慢地址收到第一条(卡住不应答)", func() bool { return len(hold.received()) >= 1 }, 5*time.Second)
	start := time.Now()
	notifyWebhook("second", map[string]any{"i": 1}) // 慢地址的队列里排着;快地址不该等它
	b43WaitUntil(t, "快地址两条都到了", func() bool { return len(rec.byPath("/fast")) >= 2 }, 2*time.Second)
	if el := time.Since(start); el > time.Second {
		t.Errorf("快地址的第二条不该被慢地址拖着,等了 %v", el)
	}
	if n := len(hold.received()); n != 1 {
		t.Errorf("慢地址同一时刻只应有一条在发,实际 %d", n)
	}
}

// TestWebhookChatTargetsArePacedAndOthersAreNot 钉钉 / 企业微信两家都限每个机器人每分钟 20 条:同一个地址两次发送
// 之间不足间隔(线上 3 秒,这里调短)就等一等;Slack 与通用 JSON 不等,也不被别家的等待拖住。
func TestWebhookChatTargetsArePacedAndOthersAreNot(t *testing.T) {
	oldPace := webhookChatPace
	webhookChatPace = 500 * time.Millisecond
	t.Cleanup(func() { webhookChatPace = oldPace })
	ding, wecom, slack, plain := newB43StampSink(t), newB43StampSink(t), newB43StampSink(t), newB43StampSink(t)
	setWebhookURLs([]string{"dingtalk=" + ding.srv.URL, "wecom=" + wecom.srv.URL, "slack=" + slack.srv.URL, plain.srv.URL})
	t.Cleanup(func() { setWebhookURLs(nil) })

	const n = 4
	start := time.Now()
	for i := 0; i < n; i++ {
		notifyWebhook("paced", map[string]any{"i": i})
	}
	b43WaitUntil(t, "不限速的两个地址四条都到了", func() bool { return len(slack.times()) >= n && len(plain.times()) >= n }, 5*time.Second)
	if el := time.Since(start); el >= webhookChatPace {
		t.Errorf("Slack / 通用地址不该等别家的间隔,四条花了 %v(间隔 %v)", el, webhookChatPace)
	}
	b43WaitUntil(t, "限速的两个地址四条也都到了", func() bool { return len(ding.times()) >= n && len(wecom.times()) >= n }, 10*time.Second)
	for name, s := range map[string]*b43StampSink{"钉钉": ding, "企业微信": wecom} {
		ts := s.times()
		for i := 1; i < len(ts); i++ {
			if gap := ts[i].Sub(ts[i-1]); gap < webhookChatPace*8/10 {
				t.Errorf("%s地址第 %d、%d 条只隔了 %v(应不短于 %v)", name, i, i+1, gap, webhookChatPace)
			}
		}
		if span := ts[n-1].Sub(ts[0]); span < webhookChatPace*3*8/10 {
			t.Errorf("%s地址 %d 条应在约 %v 内陆续送到,实际跨度 %v", name, n, 3*webhookChatPace, span)
		}
	}
	// 默认值没被测试改掉:线上是 3 秒(两家每分钟 20 条)
	if oldPace != 3*time.Second {
		t.Errorf("webhookChatPace 的默认值应是 3 秒,实际 %v", oldPace)
	}
}

// TestWebhookLineIsReadableAndStable 给人看的那一行:以「[reins] 事件名」开头(钉钉 / 企业微信的关键词填 reins 就能收到),
// 字段按键名排序、多行压成一行、空值不写。
func TestWebhookLineIsReadableAndStable(t *testing.T) {
	at := time.Date(2026, 12, 27, 22, 30, 0, 0, time.FixedZone("CST", 8*3600))
	line := webhookLine(webhookJob{event: "task_failed", at: at, data: map[string]any{
		"task_id": "t-1", "agent_id": "a-1", "error": "line one\nline two", "stderr_tail": "", "exit_code": 1,
	}})
	want := "[reins] task_failed agent_id=a-1 error=line one line two exit_code=1 task_id=t-1 (2026-12-27 22:30:00+08:00)"
	if line != want {
		t.Errorf("一行正文不对:\n 得到 %q\n 期望 %q", line, want)
	}
	body, _ := json.Marshal(webhookBody(webhookFormatSlack, webhookJob{event: "x", at: at, data: map[string]any{"k": "v"}}))
	if string(body) != `{"text":"[reins] x k=v (2026-12-27 22:30:00+08:00)"}` {
		t.Errorf("Slack 的请求体应是 {\"text\": …},得到 %s", body)
	}
	body, _ = json.Marshal(webhookBody(webhookFormatDingTalk, webhookJob{event: "x", at: at, data: map[string]any{"k": "v"}}))
	if string(body) != `{"msgtype":"text","text":{"content":"[reins] x k=v (2026-12-27 22:30:00+08:00)"}}` {
		t.Errorf("钉钉的请求体应是 msgtype=text + text.content,得到 %s", body)
	}
	body, _ = json.Marshal(webhookBody(webhookFormatJSON, webhookJob{event: "x", at: at, data: map[string]any{"k": "v"}}))
	var generic map[string]any
	_ = json.Unmarshal(body, &generic)
	if generic["source"] != "reins" || generic["event"] != "x" || generic["timestamp"] != "2026-12-27T22:30:00+08:00" || fmt.Sprint(generic["data"]) != "map[k:v]" {
		t.Errorf("通用 JSON 应与修前相同(source / event / timestamp / data),得到 %s", body)
	}
}

// TestTruncateTailDropsTheCutLineAndKeepsCharactersWhole stderr 的末尾:取最后 500 字节、不切坏字、开头被切断的那半行丢掉。
func TestTruncateTailDropsTheCutLineAndKeepsCharactersWhole(t *testing.T) {
	if got := truncateTail("short", 500); got != "short" {
		t.Errorf("不超长应原样,得到 %q", got)
	}
	got := truncateTail("head\r\n"+strings.Repeat("x", 600)+"\r\nlast line", 500)
	if got != "…last line" {
		t.Errorf("开头被切断的半行应丢掉,得到 %q", got)
	}
	got = truncateTail(strings.Repeat("错", 300), 500)
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "…") || len(got) != 3+498 {
		t.Errorf("末尾 500 字节应是 166 个完整的字,得到有效=%v 长度=%d", utf8.ValidString(got), len(got))
	}
	if got := truncateTail("one line only\r\n", 500); got != "one line only\r\n" {
		t.Errorf("不超长(带结尾换行)应原样,得到 %q", got)
	}
}

// TestWebhookFailureLogIsRateLimitedAndSummarizes 同一个地址一分钟内连着失败只记一条 WARN,窗口里的次数攒着,
// 下一条 WARN 带上「另有 N 次」;不同地址各记各的;指标每次都记。
func TestWebhookFailureLogIsRateLimitedAndSummarizes(t *testing.T) {
	rec := newB43Recorder(t)
	logs := b43CaptureLogs(t)
	u500, uother := rec.baseURL+"/fail500", rec.baseURL+"/fail/other"
	setWebhookURLs([]string{u500, uother})
	t.Cleanup(func() { setWebhookURLs(nil) })

	before := num(metrics.Snapshot()["webhook_failed_total"])
	for i := 0; i < 3; i++ {
		notifyWebhook("unit_event", map[string]any{"i": i})
	}
	b43WaitUntil(t, "两个地址各收到三次", func() bool { return len(rec.byPath("/fail500")) >= 3 && len(rec.byPath("/fail/other")) >= 3 }, 5*time.Second)
	b43WaitUntil(t, "六次失败都记进指标", func() bool { return num(metrics.Snapshot()["webhook_failed_total"]) >= before+6 }, 5*time.Second)

	warnsOf := func(id string) []b43LogLine {
		var out []b43LogLine
		for _, l := range logs.lines() {
			if l.Level == "WARN" && strings.Contains(l.Raw, `"target":"`+id+`"`) {
				out = append(out, l)
			}
		}
		return out
	}
	if n := len(warnsOf(b43TargetID(u500))); n != 1 {
		t.Errorf("同一个地址一分钟内应只记一条 WARN,实际 %d 条", n)
	}
	if n := len(warnsOf(b43TargetID(uother))); n != 1 {
		t.Errorf("另一个地址应有自己的一条 WARN,实际 %d 条", n)
	}

	// 把窗口拨回一分钟以前:下一次失败该记第二张,并带上窗口里攒下的 2 次
	webhookNoteMu.Lock()
	for _, n := range webhookFailNotes {
		n.mu.Lock()
		n.last = time.Now().Add(-2 * time.Minute)
		n.mu.Unlock()
	}
	webhookNoteMu.Unlock()
	notifyWebhook("unit_event", map[string]any{"i": 3})
	b43WaitUntil(t, "第四次到了", func() bool { return len(rec.byPath("/fail500")) >= 4 }, 5*time.Second)
	b43WaitUntil(t, "第二张 WARN 记上了", func() bool { return len(warnsOf(b43TargetID(u500))) >= 2 }, 5*time.Second)
	second := warnsOf(b43TargetID(u500))[1]
	if !strings.Contains(second.Raw, `"suppressed_since_last":2`) || !strings.Contains(second.Raw, "HTTP 500") {
		t.Errorf("窗口过去之后的第一张 WARN 应带上攒下的次数与原因,得到 %s", second.Raw)
	}
}

// TestPrometheusExposesWebhookCounters /metrics 里有 webhook 的三个计数,数值与 /api/metrics 对得上。
func TestPrometheusExposesWebhookCounters(t *testing.T) {
	metrics.Inc("webhook_sent")
	metrics.Inc("webhook_failed")
	metrics.Inc("webhook_dropped")
	relay := NewRelay(Config{Dev: true})
	rr := httptest.NewRecorder()
	relay.handlePromMetrics(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rr.Body.String()
	snap := metrics.Snapshot()
	for key, prom := range map[string]string{
		"webhook_sent_total":    "reins_webhook_sent_total",
		"webhook_failed_total":  "reins_webhook_failed_total",
		"webhook_dropped_total": "reins_webhook_dropped_total",
	} {
		want := fmt.Sprintf("%s %d", prom, num(snap[key]))
		if !strings.Contains(body, want) || !strings.Contains(body, "# TYPE "+prom+" counter") {
			t.Errorf("/metrics 应有 %q(TYPE counter),输出里没有:\n%s", want, body)
		}
	}
}

// TestRegistryHostnameFollowsRegistration 注册表按 ID 给主机名;不在线是空串。
func TestRegistryHostnameFollowsRegistration(t *testing.T) {
	r := NewRegistry()
	r.Register(proto.Register{AgentID: "a-1", Hostname: "host-1"}, nil)
	if got := r.Hostname("a-1"); got != "host-1" {
		t.Errorf("应给注册上来的主机名,得到 %q", got)
	}
	if got := r.Hostname("nope"); got != "" {
		t.Errorf("不在线应给空串,得到 %q", got)
	}
}
