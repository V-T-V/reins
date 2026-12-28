// Package main — Webhook 告警(F11 扩展)。
//
// 任务失败/Agent 离线/策略拦截/电源操作/证书撤销 时自动发 HTTP POST 到配置的 webhook 地址。
// 支持 Slack / 钉钉 / 企业微信(按各家机器人要求的格式发)与自定义 HTTP 端点(通用 JSON)。
//
// 配置(flag 或环境变量,优先级 flag > env):
//
//	-webhooks "https://hooks.slack.com/...,dingtalk=https://oapi.dingtalk.com/...,http://ops.example.com/hook"
//	或 REINS_WEBHOOKS="url1,url2"
//
// 每一项可以带格式前缀 slack= / dingtalk= / wecom= / json=;不带前缀时按主机名认(hooks.slack.com → slack、
// oapi.dingtalk.com → dingtalk、qyapi.weixin.qq.com → wecom),认不出的按通用 JSON 发。
//
// 触发事件(2026-09-14 收口:5 类事件全接线):
//   - task_failed     任务执行失败(Agent 回传 result.Success=false;带退出码与 stderr 的末尾)
//   - agent_offline   Agent 离线(带它注册上来的主机名)
//   - policy_blocked  命令策略拦截(单任务/批量/DAG 节点)
//   - power_executed  电源操作执行
//   - agent_revoked   Agent 证书撤销
//
// 2026-12-27 第五轮第四十三批(真机上量到之后改的):
//   - 修前文档说支持 Slack / 钉钉 / 企业微信,实际只发一种通用 JSON——那三家的机器人各有必填字段,收到的是拒收。
//   - 发不出去只在 Debug 里说一句(默认级别看不见)、没有指标;现在有 webhook_sent / webhook_failed / webhook_dropped
//     三个计数,没发成功记 WARN(每个地址每分钟至多一条,默认级别看得见)。
//   - 修前每个事件一个协程,40 条告警同时来就是 40 个请求同时压出去。现在每个地址有自己的队列与发送协程:
//     同一个地址先来后到、地址之间互不拖延(一个地址慢不挡别的地址),队列满了丢最旧的;
//     钉钉 / 企业微信两家都限每个机器人每分钟 20 条,同一个地址两次发送间隔不足 3 秒就等一等。
//   - 启动时逐条校验地址,写坏的点名并忽略(修前只说「已启用 count=N」,把发不出去的也算在 N 里)。
//   - 日志里只写地址的主机名与指纹(三家的地址里都带着 token;修前 Debug 行把整个地址写了进去)。
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/V-T-V/reins/proto"
)

// webhookTarget 一个告警地址、往这个地址发的时候说什么格式的话,和它自己的发送队列。
type webhookTarget struct {
	url    string
	format string // slack / dingtalk / wecom / json
	id     string // 地址的 sha256 前 8 位:日志里认地址用(地址本身带着 token,不进日志)
	host   string
	q      *webhookQueue
}

const (
	webhookFormatSlack    = "slack"
	webhookFormatDingTalk = "dingtalk"
	webhookFormatWeCom    = "wecom"
	webhookFormatJSON     = "json"
)

// webhookFormats 认得的格式前缀。
var webhookFormats = map[string]bool{webhookFormatSlack: true, webhookFormatDingTalk: true, webhookFormatWeCom: true, webhookFormatJSON: true}

var (
	webhookMu      sync.RWMutex
	webhookTargets []webhookTarget
	webhookClient  = &http.Client{Timeout: 10 * time.Second}
)

// splitWebhookEntry 拆出格式前缀与地址。前缀只认 slack= / dingtalk= / wecom= / json=(不分大小写);
// 地址自己带的等号(查询串里)不会被当成前缀。
func splitWebhookEntry(entry string) (format, raw string) {
	if i := strings.IndexByte(entry, '='); i > 0 {
		if k := strings.ToLower(entry[:i]); webhookFormats[k] {
			return k, strings.TrimSpace(entry[i+1:])
		}
	}
	return "", entry
}

// inferWebhookFormat 按主机名认格式:三家的机器人地址是固定域名。
func inferWebhookFormat(host string) string {
	switch strings.ToLower(host) {
	case "hooks.slack.com":
		return webhookFormatSlack
	case "oapi.dingtalk.com":
		return webhookFormatDingTalk
	case "qyapi.weixin.qq.com":
		return webhookFormatWeCom
	}
	return webhookFormatJSON
}

// parseWebhookTarget 解析一项并给它建好队列;地址无效(解析不了、不是 http / https、没有主机名)时返回错误。
func parseWebhookTarget(entry string) (webhookTarget, error) {
	format, raw := splitWebhookEntry(entry)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return webhookTarget{}, errors.New("地址无效:只认 http:// 、https:// 开头的地址,前面可以带 slack= / dingtalk= / wecom= / json= 指定格式")
	}
	if format == "" {
		format = inferWebhookFormat(u.Hostname())
	}
	sum := sha256.Sum256([]byte(raw))
	t := webhookTarget{url: raw, format: format, id: hex.EncodeToString(sum[:4]), host: u.Host}
	t.q = newWebhookQueue(t)
	return t, nil
}

// parseWebhookTargets 解析逗号分隔的列表:返回有效的地址与写坏的那些(原文)。
func parseWebhookTargets(raw string) (targets []webhookTarget, bad []string) {
	for _, e := range parseWebhookURLs(raw) {
		t, err := parseWebhookTarget(e)
		if err != nil {
			bad = append(bad, e)
			continue
		}
		targets = append(targets, t)
	}
	return targets, bad
}

// parseWebhookURLs 解析逗号分隔的 webhook URL 列表(去空白/去空项)。
func parseWebhookURLs(raw string) []string {
	if raw == "" {
		return nil
	}
	var urls []string
	for _, u := range strings.Split(raw, ",") {
		if u = strings.TrimSpace(u); u != "" {
			urls = append(urls, u)
		}
	}
	return urls
}

// initWebhooks 初始化 webhook 地址。
// 优先级:flag 显式配置(-webhooks) > 环境变量(REINS_WEBHOOKS)。
// 写坏的地址逐条点名(WARN)并忽略——修前启动日志只说「已启用 count=N」,把发不出去的也算在 N 里。
func initWebhooks(flagURLs string) {
	raw := flagURLs
	if len(parseWebhookURLs(raw)) == 0 {
		raw = os.Getenv("REINS_WEBHOOKS")
	}
	targets, bad := parseWebhookTargets(raw)
	for _, b := range bad {
		slog.Warn("webhook 地址无效,已忽略", "entry", truncate(b, 80))
	}
	setWebhookTargets(targets)
	if len(targets) > 0 {
		slog.Info("webhook 告警已启用", "count", len(targets), "targets", webhookSummary(targets))
	}
}

// webhookSummary 启动日志里各地址的样子:格式、主机名、指纹(不写地址)。
func webhookSummary(targets []webhookTarget) []string {
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		out = append(out, fmt.Sprintf("%s://%s id=%s", t.format, t.host, t.id))
	}
	return out
}

// setWebhookURLs 设置全局 webhook 列表(测试/运行时配置用)。每一项可以是带格式前缀的地址;写坏的忽略。
func setWebhookURLs(urls []string) {
	var targets []webhookTarget
	for _, u := range urls {
		if t, err := parseWebhookTarget(u); err == nil {
			targets = append(targets, t)
		}
	}
	setWebhookTargets(targets)
}

// setWebhookTargets 换地址列表:旧地址的队列关掉(手头那一条发完,排着的不再发),新地址各有各的队列。
func setWebhookTargets(targets []webhookTarget) {
	webhookMu.Lock()
	old := webhookTargets
	webhookTargets = targets
	webhookMu.Unlock()
	for _, t := range old {
		t.q.close()
	}
}

// currentWebhookTargets 当前地址列表的副本。
func currentWebhookTargets() []webhookTarget {
	webhookMu.RLock()
	defer webhookMu.RUnlock()
	return append([]webhookTarget(nil), webhookTargets...)
}

type webhookJob struct {
	event string
	data  map[string]any
	at    time.Time
}

// webhookQueue 一个地址的发送队列:同一时刻至多一个工作协程按先来后到发,队列空了协程就退出(下一条进来再起);
// 满了丢最旧的(新告警比旧告警要紧)。每个地址一个——一个地址慢(超时 10 秒 / 限速)不挡别的地址。
type webhookQueue struct {
	self     webhookTarget // 队列属于哪个地址(q 为空)
	mu       sync.Mutex
	jobs     []webhookJob
	cap      int
	pace     time.Duration // 两次发送之间的最小间隔(钉钉 / 企业微信 3 秒,其余 0)
	lastSent time.Time
	running  bool
	closed   bool
}

var (
	// webhookQueueCap 每个地址的队列容量(测试里调小)。
	webhookQueueCap = 1024
	// webhookChatPace 钉钉 / 企业微信两次发送之间的最小间隔:两家都限每个机器人每分钟 20 条,发快了被拒(测试里调短)。
	webhookChatPace = 3 * time.Second
)

func newWebhookQueue(t webhookTarget) *webhookQueue {
	pace := time.Duration(0)
	if t.format == webhookFormatDingTalk || t.format == webhookFormatWeCom {
		pace = webhookChatPace
	}
	return &webhookQueue{self: webhookTarget{url: t.url, format: t.format, id: t.id, host: t.host}, cap: webhookQueueCap, pace: pace}
}

// push 排进一条;队列满了丢掉最旧的并返回 true。不阻塞调用方。
func (q *webhookQueue) push(j webhookJob) (dropped bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.cap <= 0 {
		return true
	}
	if len(q.jobs) >= q.cap {
		q.jobs = q.jobs[1:]
		dropped = true
	}
	q.jobs = append(q.jobs, j)
	if !q.running {
		q.running = true
		go q.run() // 调用时刻队列里至少有这一条,run 一上来就能取到
	}
	return dropped
}

// run 工作协程:一条一条发;队列空了就退出(下一条进来时 push 再起一个),队列关了也退出。
// 「空不空 / 关没关」与「取第 0 条」必须在同一段临界区里:第一版是发完一条上锁看一眼、解锁,下一轮再上锁取——
// 中间被 close() 清空就取到空切片(所有访问都在锁里,竞态检测器报不了;Windows 上没撞到,Linux 的 CI 上 panic 了)。
func (q *webhookQueue) run() {
	for {
		q.mu.Lock()
		if q.closed || len(q.jobs) == 0 {
			q.jobs = nil
			q.running = false
			q.mu.Unlock()
			return
		}
		j := q.jobs[0]
		q.jobs = q.jobs[1:]
		q.mu.Unlock()
		q.send(j)
	}
}

// send 发一条:同一个地址两次发送的间隔不够就先等够,然后记数、没发成功记 WARN。
func (q *webhookQueue) send(j webhookJob) {
	q.mu.Lock()
	var wait time.Duration
	if q.pace > 0 && !q.lastSent.IsZero() {
		if d := q.pace - time.Since(q.lastSent); d > 0 {
			wait = d
		}
	}
	q.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}
	if err := postWebhook(q.self, j); err != nil {
		metrics.Inc("webhook_failed")
		noteWebhookFailure(q.self, err)
	} else {
		metrics.Inc("webhook_sent")
	}
	q.mu.Lock()
	q.lastSent = time.Now()
	q.mu.Unlock()
}

// close 关队列:排着的不再发;正在发的那一条发完就退出。
func (q *webhookQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.jobs = nil
}

// depth 队列里排着几条(还没被工作协程取走的)。
func (q *webhookQueue) depth() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.jobs)
}

// webhookNote 「每分钟至多记一条」的日志闸:窗口里的后续几次只计数,下一条日志带上「另有 N 次」。
type webhookNote struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (n *webhookNote) fire(msg string, args ...any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.last.IsZero() && time.Since(n.last) < time.Minute {
		n.suppressed++
		return
	}
	if n.suppressed > 0 {
		args = append(args, "suppressed_since_last", n.suppressed)
	}
	n.suppressed = 0
	n.last = time.Now()
	slog.Warn(msg, args...)
}

var (
	webhookNoteMu    sync.Mutex
	webhookFailNotes = map[string]*webhookNote{} // 按地址指纹
	webhookDropNote  = &webhookNote{}
)

// notifyWebhook 把一条告警排进每个地址的队列(非阻塞)。没配地址就什么都不做。
func notifyWebhook(event string, payload map[string]any) {
	targets := currentWebhookTargets()
	if len(targets) == 0 {
		return
	}
	job := webhookJob{event: event, data: payload, at: time.Now()}
	for _, t := range targets {
		if t.q.push(job) {
			metrics.Inc("webhook_dropped")
			webhookDropNote.fire("webhook 队列满了,丢掉最旧的告警", "target", t.id, "host", t.host, "dropped_total", atomic.LoadInt64(&metrics.WebhookDropped))
		}
	}
}

// noteWebhookFailure 每个地址每分钟至多一条 WARN:带指纹、主机名、格式、原因(不带地址本身)。
func noteWebhookFailure(t webhookTarget, err error) {
	webhookNoteMu.Lock()
	n := webhookFailNotes[t.id]
	if n == nil {
		n = &webhookNote{}
		webhookFailNotes[t.id] = n
	}
	webhookNoteMu.Unlock()
	n.fire("webhook 没发成功", "target", t.id, "host", t.host, "format", t.format, "error", err.Error())
}

// postWebhook 按地址的格式发一条。HTTP ≥ 400 算失败;钉钉 / 企业微信回的是 HTTP 200 + errcode,errcode ≠ 0 也算失败
// (修前只看状态码:被那两家拒了也当发成功)。
func postWebhook(t webhookTarget, j webhookJob) error {
	body, err := json.Marshal(webhookBody(t.format, j))
	if err != nil {
		return fmt.Errorf("编码失败: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return errors.New(redactURL(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "reins-webhook")
	resp, err := webhookClient.Do(req)
	if err != nil {
		return errors.New(redactURL(err))
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, truncate(strings.TrimSpace(string(respBody)), 120))
	}
	if t.format == webhookFormatDingTalk || t.format == webhookFormatWeCom {
		var r struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
		}
		if json.Unmarshal(respBody, &r) == nil && r.ErrCode != 0 {
			return fmt.Errorf("errcode=%d %s", r.ErrCode, truncate(r.ErrMsg, 120))
		}
	}
	return nil
}

// redactURL 把 net/http 错误里的地址去掉:它形如 `Post "https://…token…": dial tcp …`,地址原样带着。
func redactURL(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Op + ": " + ue.Err.Error()
	}
	return err.Error()
}

// webhookBody 按格式造请求体。
//
//	json             —— 通用 JSON(source / event / timestamp / data),自定义端点用,与修前相同
//	slack            —— {"text": "…"}
//	dingtalk / wecom —— {"msgtype":"text","text":{"content":"…"}}
//
// 文本以「[reins] 事件名」开头:钉钉 / 企业微信机器人的「关键词」安全设置填 reins 就能收到。
func webhookBody(format string, j webhookJob) any {
	switch format {
	case webhookFormatSlack:
		return map[string]any{"text": webhookLine(j)}
	case webhookFormatDingTalk, webhookFormatWeCom:
		return map[string]any{"msgtype": "text", "text": map[string]string{"content": webhookLine(j)}}
	}
	return map[string]any{"source": "reins", "event": j.event, "timestamp": j.at.Format(time.RFC3339), "data": j.data}
}

// webhookLine 给人看的一行:事件名 + 按键名排好序的 k=v(空值不写)+ 时间。
func webhookLine(j webhookJob) string {
	keys := make([]string, 0, len(j.data))
	for k := range j.data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := strings.Join(strings.Fields(fmt.Sprint(j.data[k])), " ")
		if v == "" {
			continue
		}
		parts = append(parts, k+"="+v)
	}
	line := "[reins] " + j.event
	if len(parts) > 0 {
		line += " " + strings.Join(parts, " ")
	}
	return line + " (" + j.at.Format("2006-01-02 15:04:05Z07:00") + ")"
}

// === 事件触发点(在 relay 各 handler 中调用) ===

// notifyTaskFailed 任务失败通知:带退出码与 stderr 的末尾(修前只有一句 Error——真机上是「exit exit status 1」,看不出为什么失败)。
func notifyTaskFailed(agentID, taskID string, res proto.TaskResult) {
	notifyWebhook("task_failed", map[string]any{
		"agent_id":    agentID,
		"task_id":     taskID,
		"error":       truncate(strings.TrimSpace(res.Error), 500),
		"exit_code":   res.ExitCode,
		"stderr_tail": truncateTail(strings.TrimSpace(res.Stderr), 500),
	})
}

// notifyAgentOffline Agent 离线通知(hostname:它注册上来的主机名)。
func notifyAgentOffline(agentID, hostname string) {
	notifyWebhook("agent_offline", map[string]any{
		"agent_id": agentID,
		"hostname": hostname,
	})
}

// notifyPolicyBlocked 策略拦截通知。
func notifyPolicyBlocked(agentID, taskType, detail string) {
	notifyWebhook("policy_blocked", map[string]any{
		"agent_id": agentID,
		"type":     taskType,
		"detail":   truncate(detail, 500),
	})
}

// notifyPowerExecuted 电源操作通知。
func notifyPowerExecuted(agentID, op string, delay int) {
	notifyWebhook("power_executed", map[string]any{
		"agent_id": agentID,
		"op":       op,
		"delay":    delay,
	})
}

// notifyAgentRevoked Agent 证书撤销通知。
func notifyAgentRevoked(agentID string) {
	notifyWebhook("agent_revoked", map[string]any{
		"agent_id": agentID,
	})
}

// truncate 截断字符串:保留开头最多 max 字节,不把一个字切成两半,末尾加省略号。
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// truncateTail 取末尾最多 max 字节(不把一个字切成两半),开头被切断的那半行丢掉,前面加省略号。
func truncateTail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := len(s) - max
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	s = s[cut:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i+1 < len(s) {
		s = s[i+1:]
	}
	return "…" + s
}
