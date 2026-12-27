package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/internal/ca"
	"github.com/V-T-V/reins/internal/wsx"
	"github.com/google/uuid"

	"github.com/V-T-V/reins/proto"
)

// agentReadLimit Relay 读 Agent 一帧的上限(控制连接与数据连接共用)。与 Agent 那头的读上限相同(agent/connection.go):
// 超过的帧读不完,读到的那一方断开连接。任务体与结果帧的大小上限都按它留出了余量(relay/tasksize.go、agent/resultlimit.go)。
const agentReadLimit = 32 << 20

// wsConn 对一条 WebSocket 连接的轻封装。
//
// 封装目的：
//   - 绑定一个 agentID / consoleID（身份）。
//   - 串行化 Write（coder/websocket 的 Write 本身并发安全，但封装后便于加业务逻辑）。
type wsConn struct {
	*wsx.Writer        // 优先级写引擎(共享 internal/wsx;底层连接经 Conn() 访问)
	id          string // 连接 ID（UUID，非业务身份）
	role        string // "agent" / "console"
	biz         string // 业务身份：agentID 或 consoleID
	// M2：mTLS 客户端证书身份（非 mTLS 模式为空）
	certCN  string
	certDNS []string
	// 2026 租户加固:该连接注册凭据绑定的租户(Agent 归属的服务端事实来源)。
	// 非 mTLS 连接 = 注册所用凭据的租户;mTLS 连接若同时携带凭据则取其租户,
	// 否则为空(仅 admin 可见)。Agent 自报的 Tags 不参与。
	tenant string
	// adminCred:连接携带全局 admin 凭据(或 Relay 未启用鉴权)——注册不受归属绑定约束。
	adminCred bool
	// credClass 连接的凭据类别:"admin"(全局 admin / 未启用鉴权)/ "tenant" / "deploy"(部署
	// 专用 Token,烘焙在未鉴权的 install.ps1 里,视同公开)/ "anon"(仅凭 mTLS 证书)。
	// 数据面连接(?data=N)必须与主连接同类别、同租户才允许挂入其传输池。
	credClass string
	// origin 这条连接连进来时用的地址(scheme://host,按它自己的请求算;拿不到 / 写法不像主机名为空)。
	// 没配 ExternalURL 时 update 任务的下载地址按它拼:Agent 会带着自己的凭证去那个地址取包,
	// 所以只能给 Agent 它自己连过的地方,不能取操作员请求里的 Host / 反代头(2026-12-24)。
	origin string

	// B1/P0-C1 修复:二进制帧路由——serveAgent 的 Read 循环拦截二进制帧,
	// 按 transferID 路由到对应 channel,HTTP handler 从 channel 消费。
	//
	// P0-C1 核心修复:用 xferSession(data+done)替代裸 channel。
	// routeXferData 锁内只取 session 引用,锁外用 select+done 发送,
	// 避免持锁阻塞导致死锁(channel 满时消费者断开会双向死锁)。
	xferMu       sync.Mutex
	xferChannels map[string]*xferSession                     // transferID → 下载数据 / 隧道数据会话
	xferReady    map[string]chan *proto.FileTransferReady    // transferID → ready 信号
	xferComplete map[string]chan *proto.FileTransferComplete // transferID → 完成信号
	// xferBusy 进行中的传输 / 隧道占着的 ID(transfer_id / tunnel_id 共用一份:清理按 ID 一把删,占用也按同一份算)。
	// 登记 channel 之前先在这里占位——已在进行中的 ID 回 409,而不是顶掉前一个的通道(2026-12-23)。
	xferBusy map[string]struct{}
}

// xferSession 下载传输 / 隧道数据会话:data 为数据 channel,done 为取消信号。
//
// P0-C1 修复:done channel 在 unregister/closeAll 时 close,
// routeXferData 用 select 监听 done 优雅退出,不再持锁阻塞。
//
// 2026-12-23:处理函数(下载 / 隧道轮询)也看 done——Agent 断线、传输被取消、隧道被关时立即结束,
// 把缓冲里已有的数据发完就走(此前数据 channel 本身从不关闭,处理函数也不看 done,一律挂到 30 分钟超时)。
type xferSession struct {
	data chan []byte   // 传输数据(有消费者在读时满则背压)
	done chan struct{} // close 时通知生产者(routeXferData)与消费者(处理函数)停止
	once sync.Once
	// polling 有消费者在读(下载的处理函数 / 接上来的轮询流)。没有消费者时缓冲满了就丢帧,不挡 Agent 的读循环。
	polling bool
	// wake 轮询流走了的时候关闭:叫醒正按背压等着的生产者,让它重新看一遍「还有没有人在读」。关闭后换一个新的。
	wake chan struct{}
	// tunnel 这是隧道会话(生命周期到隧道关闭为止;文件下载的会话随请求结束)。
	tunnel bool
	// idleCheck 隧道开着却一直没有轮询流:到点把这条隧道关掉。
	idleCheck *time.Timer
	// dropLogged 没有消费者、缓冲满了开始丢帧时只记一次日志。
	dropLogged sync.Once
}

// signalDone 幂等关闭 done channel(防重复 close panic)。
func (s *xferSession) signalDone() {
	s.once.Do(func() { close(s.done) })
}

// tunnelIdle 隧道开着却一直没有轮询流在读,多久之后把它关掉(控制台崩了 / 忘了调 close):
// 到点清掉会话并通知 Agent 关远端连接。开隧道到控制台开始轮询之间、一条轮询流结束到下一条接上之间,都算「没人轮询」。
var tunnelIdle = 60 * time.Second

// xferBegin 给一次传输 / 隧道占住 ID;已在进行中返回 false(调用方回 409)。结束走 unregisterXferChannels。
func (w *wsConn) xferBegin(id string) bool {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	if _, busy := w.xferBusy[id]; busy {
		return false
	}
	if w.xferBusy == nil {
		w.xferBusy = make(map[string]struct{})
	}
	w.xferBusy[id] = struct{}{}
	return true
}

// xferExists 这个 ID 上有进行中的传输 / 隧道。
func (w *wsConn) xferExists(id string) bool {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	_, busy := w.xferBusy[id]
	return busy
}

// xferSession 取这个 ID 上的数据会话(处理函数要看它的 done)。
func (w *wsConn) xferSession(id string) (*xferSession, bool) {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	sess, ok := w.xferChannels[id]
	return sess, ok
}

// registerReadyChannel 注册等待 Agent 的 FileTransferReady（A4 修复）。
// 调用方先经 xferBegin 占住 ID——同一时刻只有一个处理函数会给同一个 ID 登记通道。
func (w *wsConn) registerReadyChannel(transferID string) chan *proto.FileTransferReady {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	if w.xferReady == nil {
		w.xferReady = make(map[string]chan *proto.FileTransferReady)
	}
	ch := make(chan *proto.FileTransferReady, 1)
	w.xferReady[transferID] = ch
	return ch
}

// registerCompleteChannel 注册等待 Agent 的 FileTransferComplete（A5 修复）。
func (w *wsConn) registerCompleteChannel(transferID string) chan *proto.FileTransferComplete {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	if w.xferComplete == nil {
		w.xferComplete = make(map[string]chan *proto.FileTransferComplete)
	}
	ch := make(chan *proto.FileTransferComplete, 1)
	w.xferComplete[transferID] = ch
	return ch
}

// takeXferLocked 把这个 ID 上的通道与占位全部摘掉(调用方持 xferMu)。
// P0-#4/P0-C1 修复:close done channel 通知生产者停止;不持锁阻塞发送。
func (w *wsConn) takeXferLocked(id string) {
	if s, ok := w.xferChannels[id]; ok {
		delete(w.xferChannels, id)
		if s.idleCheck != nil {
			s.idleCheck.Stop()
		}
		s.signalDone() // 通知 routeXferData 与处理函数停止
	}
	if ch, ok := w.xferReady[id]; ok {
		delete(w.xferReady, id)
		safeCloseReadyChan(ch)
	}
	if ch, ok := w.xferComplete[id]; ok {
		delete(w.xferComplete, id)
		safeCloseCompleteChan(ch)
	}
	delete(w.xferBusy, id)
}

// unregisterXferChannels 结束一次传输 / 隧道:通道全部清掉、ID 的占位释放。
func (w *wsConn) unregisterXferChannels(transferID string) {
	w.xferMu.Lock()
	w.takeXferLocked(transferID)
	w.xferMu.Unlock()
}

// registerXferChannel 给文件下载登记数据通道(处理函数从头读到尾),返回只读 channel。
func (w *wsConn) registerXferChannel(transferID string) <-chan []byte {
	return w.registerXferData(transferID, true, false).data
}

// registerTunnelData 给隧道登记数据通道。开隧道时就登记:Agent 一连上目标就可能发来数据
// (服务端先说话的协议),等到控制台开始轮询才登记的话,前面的帧会被丢掉。
// 这时还没有轮询流在读(polling=false):缓冲满了就丢帧,不挡 Agent 的读循环。
func (w *wsConn) registerTunnelData(tunnelID string) *xferSession {
	return w.registerXferData(tunnelID, false, true)
}

// registerXferData 登记一个数据通道。
func (w *wsConn) registerXferData(id string, polling, tunnel bool) *xferSession {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	if w.xferChannels == nil {
		w.xferChannels = make(map[string]*xferSession)
	}
	s := &xferSession{
		data:    make(chan []byte, 32), // H3:缓冲减半
		done:    make(chan struct{}),
		wake:    make(chan struct{}),
		polling: polling,
		tunnel:  tunnel,
	}
	w.xferChannels[id] = s
	return s
}

// 轮询流接隧道数据通道的结果。
const (
	pollAttached = iota // 接上了
	pollMissing         // 隧道不存在(没开过 / 已关闭)
	pollBusy            // 已有轮询流在读
)

// pollAttach 给轮询流接上隧道的数据通道。
func (w *wsConn) pollAttach(tunnelID string) (*xferSession, int) {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	s, ok := w.xferChannels[tunnelID]
	if !ok {
		return nil, pollMissing
	}
	if s.polling {
		return nil, pollBusy
	}
	s.polling = true
	if s.idleCheck != nil {
		s.idleCheck.Stop()
	}
	return s, pollAttached
}

// pollDetach 轮询流走了:叫醒正按背压等着的生产者(polling 一变,它们要重新决定等还是丢);
// 会话还登记着的话,重新开始计「多久没人轮询」。
func (w *wsConn) pollDetach(tunnelID string, s *xferSession) {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	s.polling = false
	close(s.wake)
	s.wake = make(chan struct{})
	if cur, ok := w.xferChannels[tunnelID]; ok && cur == s {
		w.tunnelIdleCheckLocked(tunnelID)
	}
}

// tunnelArmIdle 隧道开成功了:开始计「多久没人轮询」。
func (w *wsConn) tunnelArmIdle(tunnelID string) {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	w.tunnelIdleCheckLocked(tunnelID)
}

// tunnelIdleCheckLocked 给隧道会话挂上「没人轮询」的到期检查(调用方持 xferMu)。
func (w *wsConn) tunnelIdleCheckLocked(tunnelID string) {
	s, ok := w.xferChannels[tunnelID]
	if !ok || !s.tunnel || s.polling {
		return
	}
	if s.idleCheck != nil {
		s.idleCheck.Stop()
	}
	s.idleCheck = time.AfterFunc(tunnelIdle, func() { w.tunnelExpired(tunnelID) })
}

// tunnelExpired 到点了这条隧道还是没有轮询流:关掉它——会话清掉(缓冲里的数据没人要了),并通知 Agent 关远端连接。
func (w *wsConn) tunnelExpired(tunnelID string) {
	w.xferMu.Lock()
	s, ok := w.xferChannels[tunnelID]
	if !ok || s.polling {
		w.xferMu.Unlock()
		return
	}
	w.takeXferLocked(tunnelID) // 同一把锁里摘掉:和 close / Agent 断线只会有一边清到
	w.xferMu.Unlock()
	log.Printf("[tunnel] %s 开着却 %s 没有轮询流,已关闭", tunnelID, tunnelIdle)
	w.tellAgentTunnelClosed(tunnelID, "idle")
}

// tellAgentTunnelClosed 通知 Agent 这条隧道关了(远端连接随之关闭)。
func (w *wsConn) tellAgentTunnelClosed(tunnelID, reason string) {
	env, err := proto.NewEnvelope(proto.TypeTunnelClose, "relay", w.biz, proto.TunnelClose{TunnelID: tunnelID, Reason: reason})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.writeJSON(ctx, env); err != nil {
		log.Printf("[tunnel] 通知 Agent 关闭隧道 %s 失败: %v", tunnelID, err)
	}
}

// routeXferData 把二进制帧路由到对应 transferID 的 channel。
//
// P0-C1 修复(关键):锁内只取 session 引用,锁外用 select+done 发送。
// 旧实现持锁阻塞发送 → channel 满时与 unregister 双向死锁。
// 现在即使 channel 满,done 关闭后 select 立即退出,不持锁。
//
// 2026-12-23:没有消费者在读时(隧道开着、控制台还没开始轮询,或者轮询流已经断了)缓冲满了就丢帧——
// 不等:等的话 Agent 这条连接的读循环会卡在这条隧道上,心跳和任务结果都进不来;没人在读,等多久都一样。
func (w *wsConn) routeXferData(transferID string, data []byte, isLast bool) {
	w.xferMu.Lock()
	s, ok := w.xferChannels[transferID]
	w.xferMu.Unlock()
	if !ok {
		return
	}
	if len(data) > 0 && !w.pushXferData(transferID, s, data) {
		return // 会话已结束
	}
	if isLast {
		w.pushXferData(transferID, s, nil) // EOF 标记
	}
}

// pushXferData 把一帧放进会话的缓冲(nil 是 EOF 标记);会话已结束返回 false。
// 有消费者在读时缓冲满了就等(背压);等的过程中消费者走了,不能接着等——所以每一轮都重新取一次
// 「有没有人在读」和「它变化时会关闭的信号」,没人读、缓冲又满就丢。
func (w *wsConn) pushXferData(transferID string, s *xferSession, frame []byte) bool {
	for {
		w.xferMu.Lock()
		polling, wake := s.polling, s.wake
		w.xferMu.Unlock()
		if !polling && len(s.data) == cap(s.data) {
			s.dropLogged.Do(func() {
				log.Printf("[tunnel] %s 没有轮询流在读,缓冲已满,开始丢帧", transferID)
			})
			return true // 丢了这一帧,会话还在
		}
		// 锁外发送:channel 满时阻塞,但 done 关闭后立即退出
		select {
		case s.data <- frame:
			return true
		case <-s.done:
			return false // 会话已结束
		case <-wake:
			// 消费者走了:回到开头重新看
		}
	}
}

// closeAllXferChannels 关闭所有传输通道(Agent 断线时调用,P1-#5 修复)。
// 让所有阻塞在 <-ch 的 HTTP handler 立即收到 channel 关闭信号并退出。
func (w *wsConn) closeAllXferChannels() {
	w.xferMu.Lock()
	defer w.xferMu.Unlock()
	ids := make(map[string]struct{}, len(w.xferBusy)+len(w.xferChannels))
	for id := range w.xferBusy {
		ids[id] = struct{}{}
	}
	for id := range w.xferChannels {
		ids[id] = struct{}{}
	}
	for id := range w.xferReady {
		ids[id] = struct{}{}
	}
	for id := range w.xferComplete {
		ids[id] = struct{}{}
	}
	for id := range ids {
		w.takeXferLocked(id)
	}
}

// safeCloseReadyChan/safeCloseCompleteChan 防 close 已关闭 channel 的 panic。
func safeCloseReadyChan(ch chan *proto.FileTransferReady) {
	defer func() { recover() }()
	close(ch)
}

func safeCloseCompleteChan(ch chan *proto.FileTransferComplete) {
	defer func() { recover() }()
	close(ch)
}

func (w *wsConn) startWriter(ctx context.Context) { w.Start(ctx) }

func (w *wsConn) writeControlJSON(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.WriteControl(ctx, websocket.MessageText, data)
}

func (w *wsConn) writeJSON(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.WriteData(ctx, websocket.MessageText, data)
}

func (w *wsConn) writeBinaryData(ctx context.Context, data []byte) error {
	return w.WriteData(ctx, websocket.MessageBinary, data)
}

func (w *wsConn) close(code websocket.StatusCode, reason string) {
	if w == nil || w.Writer == nil {
		return // nil 安全（测试 stub 可能无真实连接）
	}
	_ = w.Conn().Close(code, reason)
}

// --- 事件总线（Relay → Console 实时推送） ---
//
// 控制台通过 SSE 订阅事件。事件类型：agent_online / agent_offline / task_result / task_progress。
// Relay 把这些事件投递到事件总线，所有订阅的 Console 各取一份。

// Event 推给控制台的事件（信封形式）。
type Event struct {
	Kind    string          // agent_online / agent_offline / task_result / task_progress
	AgentID string          // 相关 Agent
	Payload json.RawMessage // 原始载荷
	TS      int64
}

// EventBus 订阅/广播模型。
//
// D7：慢消费者丢弃计数（atomic），通过 Dropped() 暴露，metrics 反映。
type EventBus struct {
	mu          sync.RWMutex
	subscribers map[string]chan Event // subID → channel
	dropped     int64                 // 累计丢弃事件数
}

func NewEventBus() *EventBus {
	return &EventBus{subscribers: make(map[string]chan Event)}
}

// Dropped 返回累计丢弃的事件数。
func (b *EventBus) Dropped() int64 { return atomic.LoadInt64(&b.dropped) }

// Subscribe 创建一个订阅，返回 subID 与只读 channel。
// buf 为 channel 缓冲大小；满则广播时丢弃该订阅的事件（避免慢消费者阻塞全局）。
func (b *EventBus) Subscribe(buf int) (string, <-chan Event) {
	ch := make(chan Event, buf)
	id := uuid.NewString()
	b.mu.Lock()
	b.subscribers[id] = ch
	b.mu.Unlock()
	return id, ch
}

func (b *EventBus) Unsubscribe(id string) {
	b.mu.Lock()
	if ch, ok := b.subscribers[id]; ok {
		delete(b.subscribers, id)
		close(ch)
	}
	b.mu.Unlock()
}

// SubscribeWithFilter 订阅指定类型的事件(D3:事件过滤,减少无关推送)。
// 只投递 filter 中包含的事件类型。filter=nil 表示全量订阅(兼容旧接口)。
func (b *EventBus) SubscribeWithFilter(bufSize int, filter map[string]bool) (string, <-chan Event) {
	if bufSize <= 0 {
		bufSize = 64
	}
	id := uuid.NewString()
	// 用包装 channel 做过滤
	rawCh := make(chan Event, bufSize)
	filteredCh := make(chan Event, bufSize)
	b.mu.Lock()
	b.subscribers[id] = rawCh
	b.mu.Unlock()
	// 单 goroutine 做过滤(避免 Broadcast 中遍历 filter)
	go func() {
		for ev := range rawCh {
			if filter == nil || filter[ev.Kind] {
				select {
				case filteredCh <- ev:
				default:
					atomic.AddInt64(&b.dropped, 1)
				}
			}
		}
		close(filteredCh)
	}()
	return id, filteredCh
}

// Broadcast 向所有订阅者非阻塞投递。慢消费者丢事件并计数(D7)。
func (b *EventBus) Broadcast(ev Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, ch := range b.subscribers {
		select {
		case ch <- ev:
		default:
			atomic.AddInt64(&b.dropped, 1)
			logDropThrottled(ev.Kind)
		}
	}
}

// dropLogInterval 「队列满丢弃」日志的最小间隔(unix 毫秒)。丢弃本身逐个计数;
// 日志只负责让人看得见有这回事——stdout 实时块让 task_progress 从偶发变成每秒数帧,
// 一个休眠标签页的队列一满,每个被丢的块都记一行就是刷屏。
const dropLogInterval = int64(10 * time.Second / time.Millisecond)

var lastDropLog atomic.Int64

func logDropThrottled(kind string) {
	now := time.Now().UnixMilli()
	last := lastDropLog.Load()
	if now-last < dropLogInterval {
		return
	}
	if lastDropLog.CompareAndSwap(last, now) {
		log.Printf("[eventbus] 订阅者队列满，丢弃事件 %s", kind)
	}
}

// --- Relay 主体 ---

type Relay struct {
	cfg        Config
	agents     *Registry
	backlog    *backlogTable // 被 Agent 拒收的任务的补投调度(可为 nil:方法都不做事)
	console    *EventBus
	store      TaskStore      // 任务持久化(R2/F1),可为 nil(关闭持久化)
	ca         *ca.CA         // 内置 CA(C7 身份认证),可为 nil(关闭 mTLS)
	policy     *CommandPolicy // 命令安全策略(S4)
	audit      *AuditLog      // 审计日志(F1)
	scheduler  *Scheduler     // H2 定时任务调度器,可为 nil
	updateRepo *UpdateRepo    // Agent 版本仓库(自更新分发),可为 nil
	tenants    *TenantManager // 多租户组织管理(P0-1),可为 nil(禁用租户校验)
	batches    sync.Map       // P0-1 批量分发注册表: batchID → *trackedBatch(TTL 懒清理)
	batchTasks sync.Map       // 异步批次里的任务: taskID → batchTaskRef(结果回流时找到批次;取走即删)
	dags       sync.Map       // v4.6 DAG 编排注册表: dagID → *trackedDAG(TTL 懒清理)

	// 2026 租户加固:服务端凭据索引(凭据 → 固定身份;credentialIndex 惰性构建)。
	credMu      sync.Mutex
	credentials []Identity
	credBuilt   bool

	// 2026 租户加固:agentID → 租户 的进程内绑定缓存(持久副本在 TaskStore,见 tenant_binding.go)。
	pinMu     sync.Mutex
	agentPins map[string]string
}

func NewRelay(cfg Config) *Relay {
	// 凭据配置启动即校验:角色非法/secret 复用直接 Fatal(避免带病运行)。
	if cfg.Token != "" {
		if _, err := parseCredentials(cfg.Token); err != nil {
			log.Fatalf("[auth] 配置的 token 无效: %v", err)
		}
	}
	r := &Relay{
		cfg:     cfg,
		agents:  NewRegistry(),
		backlog: newBacklogTable(),
		console: NewEventBus(),
		policy:  DefaultCommandPolicy(),
		tenants: NewTenantManager(), // 默认内存版;有 store 时由 WithTenants 替换为持久化版
	}
	if cfg.Token != "" {
		creds := r.credentialIndex()
		roles := make(map[string]int, len(creds))
		for _, c := range creds {
			roles[c.Role]++
		}
		log.Printf("[auth] 凭据已加载: %d 条 (admin=%d operator=%d viewer=%d),租户 %d 个",
			len(creds), roles[RoleAdmin], roles[RoleOperator], roles[RoleViewer], len(distinctTenants(creds)))
	}
	r.provisionTenantOrgs(true) // 静默:随后 WithTenants 换入持久化管理器时会再供给并记录
	return r
}

// distinctTenants 凭据里出现的租户集合(日志用)。
func distinctTenants(creds []Identity) map[string]bool {
	out := make(map[string]bool)
	for _, c := range creds {
		if c.Tenant != "" {
			out[c.Tenant] = true
		}
	}
	return out
}

// WithStore 注入持久化存储(C4)。
func (r *Relay) WithStore(s TaskStore) *Relay {
	r.store = s
	return r
}

// WithUpdateRepo 注入 Agent 版本仓库(自更新分发)。
func (r *Relay) WithUpdateRepo(u *UpdateRepo) *Relay {
	r.updateRepo = u
	return r
}

// WithTenants 注入多租户管理器(P0-1:带持久化的版本,组织重启不丢)。
// 换入后重新供给:凭据里的租户若在持久化组织中尚不存在则建立(已存在的禁用状态不动)。
func (r *Relay) WithTenants(m *TenantManager) *Relay {
	r.tenants = m
	r.provisionTenantOrgs(false) // 持久化管理器:这里才是真正落库的供给,记录新建的组织
	return r
}

// WithCA 注入内置 CA（C7）。
func (r *Relay) WithCA(authority *ca.CA) *Relay {
	r.ca = authority
	return r
}

// WithAudit 注入审计日志（C9）。
func (r *Relay) WithAudit(a *AuditLog) *Relay {
	r.audit = a
	return r
}

// WithScheduler 注入定时任务调度器（H2）。
func (r *Relay) WithScheduler(s *Scheduler) *Relay {
	r.scheduler = s
	return r
}

// authorize 鉴权(不返回身份的薄包装,供无需身份的既有调用点)。
//
// 实际逻辑见 rbac.go 的 authenticate:
//   - S6:常量时间比较;H4:仅 Authorization 头 + 同源 cookie(query 恒拒)。
//   - 2026 租户加固:身份(租户/角色)一律取服务端凭据条目的绑定值,
//     请求方声明的前缀不参与判定——消除「知道 secret 即自称任意租户/admin」的提权。
func (r *Relay) authorize(req *http.Request) error {
	_, err := r.authenticate(req)
	return err
}

// installTokenOK 校验请求携带的是否为部署专用 Token(-install-token)。
// 部署 Token 权限收窄:仅 Agent WS 注册与 GET /api/agents,其余端点不认。
func (r *Relay) installTokenOK(req *http.Request) bool {
	if r.cfg.InstallToken == "" {
		return false
	}
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(token), []byte(r.cfg.InstallToken)) == 1
}

// handleAgentWS 处理 Agent 的反向 WS 连接。
//
// 鉴权策略（S3 修复）：
//   - mTLS 模式（r.ca != nil）：身份由 TLS 客户端证书保证，跳过 token
//   - 非 mTLS：用 token（向后兼容）
//   - Origin：Agent 非浏览器，InsecureSkipVerify 仅在 Dev 模式（收紧）
func (r *Relay) handleAgentWS(w http.ResponseWriter, req *http.Request) {
	// 2026 租户加固:先解析连接凭据绑定的身份(Agent 归属的服务端事实)。
	// adminCred = 携带**全局 admin** 凭据(或未启用鉴权):注册时不受归属绑定约束。
	// 部署专用 Token / 不带凭据的 mTLS 连接:tenant 为空,只能注册 admin 域的 ID。
	connTenant, adminCred := "", r.cfg.Token == ""
	credClass := "admin"
	if r.cfg.Token != "" {
		if id, err := r.authenticate(req); err == nil {
			connTenant, adminCred = id.Tenant, isGlobalAdmin(id)
			if adminCred {
				credClass = "admin"
			} else {
				// Agent 通道上的一切行为(注册 Agent、回结果、推终端输出)都是写行为:
				// 只读的 viewer 不得接入。此前 viewer 不仅能接入,还因"无租户即 admin"的
				// 判定能顶替任意租户已绑定的 Agent。
				if id.Role == RoleViewer {
					http.Error(w, "forbidden: viewer role cannot connect as an agent", http.StatusForbidden)
					return
				}
				credClass = "tenant"
			}
		} else if r.installTokenOK(req) {
			credClass = "deploy"
		} else {
			credClass = "anon" // mTLS 模式下仅凭客户端证书
		}
	}
	if r.ca == nil {
		// 非 mTLS：用 token 校验(部署专用 Token 也可注册;其归属为空 = admin 域)
		if err := r.authorize(req); err != nil && !r.installTokenOK(req) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	c, err := websocket.Accept(w, req, &websocket.AcceptOptions{
		InsecureSkipVerify: r.cfg.Dev,
	})
	if err != nil {
		log.Printf("[agent-ws] accept 失败: %v", err)
		return
	}
	// 限制消息大小（默认 32MiB，支持大截图/文件）。Agent 那头的读上限也是这个数(agent/connection.go):
	// 两个方向上超过它的帧都读不完,读到的那一方断开连接——所以任务体在 Relay 入口就拒(relay/tasksize.go)、
	// 结果在 Agent 发送前就缩小(agent/resultlimit.go)。
	c.SetReadLimit(agentReadLimit)

	wc := &wsConn{Writer: wsx.New(c), id: uuid.NewString(), role: "agent", tenant: connTenant, adminCred: adminCred, credClass: credClass, origin: requestOrigin(req)}
	// M2：提取 mTLS 客户端证书身份（CN + DNSNames），供 serveAgent 校验
	if req.TLS != nil && len(req.TLS.PeerCertificates) > 0 {
		wc.certCN = req.TLS.PeerCertificates[0].Subject.CommonName
		wc.certDNS = req.TLS.PeerCertificates[0].DNSNames
	}
	// Phase2 数据面分离:?data= 的连接走数据面分支(只承载传输二进制帧)
	if req.URL.Query().Get("data") != "" {
		r.serveAgentData(req.Context(), wc)
		return
	}
	r.serveAgent(req.Context(), wc)
}

// serveAgentData 处理一条数据面连接(Phase 2 数据面分离)。
//
// 握手:首条消息须为 data_join(绑定 AgentID);Relay 校验该 Agent 主连接在线
// 后回 data_join_ack。此后连接只承载文件传输二进制帧——路由到主连接注册的
// transferID 通道(HTTP download handler 消费)。心跳/任务/隧道帧不经此连接,
// 传输再重也饿不死控制面(单 TCP 时代的生产实证:P2-12 被迫加发送限速)。
func (r *Relay) serveAgentData(ctx context.Context, wc *wsConn) {
	defer wc.close(websocket.StatusNormalClosure, "bye")

	// 1. 握手:等 data_join(10s 内)
	joinCtx, joinCancel := context.WithTimeout(ctx, 10*time.Second)
	msgType, data, err := wc.Conn().Read(joinCtx)
	joinCancel()
	if err != nil {
		log.Printf("[agent-data] %s 握手读失败: %v", wc.id, err)
		return
	}
	if msgType != websocket.MessageText {
		log.Printf("[agent-data] %s 首条消息须为 data_join(JSON),收到二进制帧", wc.id)
		return
	}
	var env proto.Envelope
	if err := json.Unmarshal(data, &env); err != nil || env.Type != proto.TypeDataConnJoin {
		log.Printf("[agent-data] %s 首条消息须为 data_join,实际 type=%q", wc.id, env.Type)
		return
	}
	var join proto.DataConnJoin
	if err := env.Decode(&join); err != nil || join.AgentID == "" {
		log.Printf("[agent-data] %s data_join 解析失败: %v", wc.id, err)
		return
	}
	// 绑定前校验:主连接在线 + 身份一致(mTLS 模式下证书 CN 须匹配)
	main := r.agents.Conn(join.AgentID)
	if main == nil {
		log.Printf("[agent-data] 拒绝绑定:agent %s 主连接不在线", join.AgentID)
		return
	}
	// 数据面连接的身份必须与主连接一致(同凭据类别、同租户)。此前只看主连接在线:
	// 非 mTLS 模式下任何有效凭据(含只读 viewer)或公开的部署 Token 都能把自己挂进
	// 任意在线 Agent 的传输池——Agent 默认不开数据连接,池里只有攻击者时,受害者的
	// 上传内容 100% 写到攻击者的连接上(跨租户文件泄露 + 传输 DoS)。
	if main.credClass != wc.credClass || main.tenant != wc.tenant || main.adminCred != wc.adminCred {
		log.Printf("[agent-data] 拒绝绑定:agent %s 的数据面连接身份(class=%s tenant=%q)与主连接(class=%s tenant=%q)不一致",
			join.AgentID, wc.credClass, wc.tenant, main.credClass, main.tenant)
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "data_join_rejected", AgentID: join.AgentID, Detail: "identity mismatch with main connection"})
		}
		return
	}
	if r.cfg.MTLS && wc.certCN != "" {
		if !certMatchesAgent(join.AgentID, wc.certCN, wc.certDNS) {
			log.Printf("[agent-data] 拒绝绑定:AgentID=%s 与证书身份(CN=%s)不匹配", join.AgentID, wc.certCN)
			return
		}
	}
	wc.startWriter(ctx)
	wc.biz = join.AgentID
	if !r.agents.BindDataConn(join.AgentID, join.Index, wc) {
		return
	}
	defer r.agents.UnbindDataConn(join.AgentID, wc)
	ackEnv, _ := proto.NewEnvelope(proto.TypeDataConnAck, "relay", join.AgentID,
		proto.DataConnAck(join))
	if err := wc.writeControlJSON(ctx, ackEnv); err != nil {
		log.Printf("[agent-data] %s ack 写失败: %v", wc.id, err)
		return
	}
	log.Printf("[agent-data] agent=%s 数据面连接加入(index=%d,池=%d)",
		join.AgentID, join.Index, r.agents.DataConnCount(join.AgentID))

	// 2. 读循环:二进制帧 → 主连接的 transferID 通道路由(主连接可能重连换对象,逐帧取)
	for {
		msgType, data, err := wc.Conn().Read(ctx)
		if err != nil {
			log.Printf("[agent-data] agent=%s 数据连接断开: %v", join.AgentID, err)
			return
		}
		if msgType != websocket.MessageText {
			transferID, isLast, payload, parseErr := proto.ParseBinaryFrame(data)
			if parseErr != nil {
				continue
			}
			if main := r.agents.Conn(join.AgentID); main != nil {
				main.routeXferData(transferID, payload, isLast)
			}
			continue
		}
		// JSON 帧:数据面不承载控制信令,忽略(容忍优先,防协议误用炸连接)
	}
}

// serveAgent 处理一条 Agent 连接的完整生命周期。
//
// 流程：循环读取消息 → register 首条登记身份 → 后续按 Type 分发 → 断开时清理。
func (r *Relay) serveAgent(ctx context.Context, wc *wsConn) {
	var agentID string
	cleanup := func() {
		if agentID != "" {
			// 第五轮第四十三批:主机名要在注销之前取(注销之后注册表里就没有它了);修前离线通知里写死了空串
			hostname := r.agents.Hostname(agentID)
			if r.agents.Unregister(agentID, wc) {
				r.backlog.forget(agentID)
				r.console.Broadcast(Event{
					Kind:    proto.TypeAgentOffline,
					AgentID: agentID,
					TS:      time.Now().UnixMilli(),
				})
				log.Printf("[agent] %s 离线", agentID)
				// F11:webhook 告警(Agent 离线)
				notifyAgentOffline(agentID, hostname)
			}
		}
		// P1-#5 修复:Agent 断线时关闭所有传输通道,
		// 让阻塞的 HTTP upload/download handler 立即退出(否则会挂到超时,最长 30 分钟)
		wc.closeAllXferChannels()
		wc.close(websocket.StatusNormalClosure, "bye")
	}
	defer cleanup()

	wc.startWriter(ctx) // A2:写优先级
	for {
		msgType, data, err := wc.Conn().Read(ctx)
		if err != nil {
			log.Printf("[agent-read] %s 连接断开: %v", wc.id, err)
			// 超过读上限的那一帧读不完,连接只能断(2026-12-27 第五轮第四十一批)。新版 Agent 不会发这么大的帧
			// (执行器里封顶、发送前再过一道闸);走到了这里多半是旧版 Agent 把整段大输出放进了结果帧——
			// 日志得说清是哪回事、该怎么办,光一行「read limited at 33554433 bytes」看不出来。
			if strings.Contains(err.Error(), "message too big") || websocket.CloseStatus(err) == websocket.StatusMessageTooBig {
				log.Printf("[agent-read] %s Agent 发来的帧超过读上限 %d MiB:多半是旧版 Agent 把整段大输出放进了结果帧"+
					"(结果丢了,任务会被重投、再断一次)——把这台 Agent 升级到带大小上限的版本", wc.id, agentReadLimit>>20)
			}
			return
		}
		if msgType != websocket.MessageText {
			// B1 修复：二进制帧 = 文件下载数据，路由到 transferID 的 channel
			transferID, isLast, payload, parseErr := proto.ParseBinaryFrame(data)
			if parseErr == nil {
				wc.routeXferData(transferID, payload, isLast)
			}
			continue
		}
		var env proto.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			log.Printf("[agent-read] JSON 解析失败: %v", err)
			continue
		}
		// P0-P2 修复:协议版本校验(防 v2 载荷被当 v1 解析)
		if !env.IsValidVersion() {
			log.Printf("[agent-read] %s 收到不兼容的协议版本 v=%d (期望 %d),忽略",
				wc.id, env.Version, proto.Version)
			continue
		}

		// 未注册的连接只允许 register。此前注册前的帧照常处理(此时 agentID 为空):
		// 任何有效凭据或公开的部署 Token 握手后不发 register,就能向**全租户**的事件流
		// 注入终端输出(空 AgentID 的事件不过滤)、给任意 task_id 回结果改状态。
		if agentID == "" && env.Type != proto.TypeRegister {
			log.Printf("[agent-read] %s 未注册即发送 %s,忽略", wc.id, env.Type)
			continue
		}

		switch env.Type {
		case proto.TypeRegister:
			var reg proto.Register
			if err := env.Decode(&reg); err != nil {
				log.Printf("[agent-read] register 解析失败: %v", err)
				continue
			}
			// M2 修复：mTLS 模式下校验 AgentID 与证书身份绑定
			if r.cfg.MTLS && wc.certCN != "" {
				if !certMatchesAgent(reg.AgentID, wc.certCN, wc.certDNS) {
					log.Printf("[agent-read] 拒绝注册：AgentID=%s 与证书身份(CN=%s DNS=%v)不匹配",
						reg.AgentID, wc.certCN, wc.certDNS)
					wc.close(websocket.StatusPolicyViolation, "agentID does not match certificate")
					return
				}
			}
			// 2026 租户加固:归属绑定准入——某 ID 首次注册即落绑定(租户凭据 → 该租户;
			// admin 域连接 → 按凭据类别的域值),此后连接身份必须等于绑定:其它租户、部署 Token、
			// 无凭据 mTLS 不得顶替租户已绑定的 ID,租户凭据也不得认领 admin 域已接入的 ID。
			// 全局 admin 凭据不受绑定约束。
			if err := r.admitAgentRegistration(wc, reg.AgentID); err != nil {
				log.Printf("[tenant] 拒绝注册: %v", err)
				if r.audit != nil {
					r.audit.Log(AuditEntry{Event: "agent_register_rejected", AgentID: reg.AgentID, Tenant: wc.tenant})
				}
				// 关闭原因不回显持有者租户名,也不区分"已绑定 / ID 非法 / 绑定失败"(连接方可能是冒充者)
				wc.close(websocket.StatusPolicyViolation, "agent id is not available for this connection")
				return
			}
			// 全局 admin 虽不受绑定约束,但不得顶掉一条**正在线**的非 admin 连接:注册表后注册者覆盖,
			// 顶掉之后租户的任务投不到这条 admin 连接(投递闸),租户的 Agent 就此失联。
			if wc.adminCred {
				if cur := r.agents.Conn(reg.AgentID); cur != nil && cur != wc && !cur.adminCred {
					log.Printf("[tenant] 拒绝注册: agent %s 正以其它凭据类别在线,admin 连接不得顶替", reg.AgentID)
					if r.audit != nil {
						r.audit.Log(AuditEntry{Event: "agent_register_rejected", AgentID: reg.AgentID})
					}
					wc.close(websocket.StatusPolicyViolation, "agent id is currently connected")
					return
				}
			}
			agentID = reg.AgentID
			wc.biz = agentID
			// 自报的展示字段先收敛(能力只认已知类型、去控制字符 / 格式字符、限长)再进注册表、
			// 事件流与日志——见 sanitizeRegister
			sanitizeRegister(&reg)
			was := r.agents.Register(reg, wc)
			r.backlog.reset(agentID)
			// 注册表条目的租户以绑定为准:全局 admin 注册一个租户 Agent 的 ID 时,归属仍是
			// 该租户(此前条目租户取连接租户,admin 连接一上来租户就被锁在自己的 Agent 之外)。
			if t, ok := r.pinnedTenant(agentID); ok && t != wc.tenant {
				r.agents.SetAgentTenant(agentID, t)
			}
			r.console.Broadcast(Event{
				Kind:    proto.TypeAgentOnline,
				AgentID: agentID,
				Payload: mustMarshal(reg),
				TS:      time.Now().UnixMilli(),
			})
			log.Printf("[agent] %s 上线 (hostname=%s caps=%v 重连=%v)", agentID, reg.Hostname, reg.Capabilities, was)
			// C4：Agent 上线后补投 pending 任务
			r.dispatchPendingTasks(agentID)

		case proto.TypeHeartbeat:
			var hb proto.Heartbeat
			if err := env.Decode(&hb); err == nil {
				// 心跳只作用于本连接注册的 Agent:此前按载荷里自报的 agent_id 更新注册表,
				// 一条连接可以给他租户(甚至已死的)Agent 续命、改写其传输统计。
				hb.AgentID = agentID
				r.agents.TouchWithStats(hb) // V1:存心跳 + 传输计数器
				// S7:回 heartbeat_ack,防空闲 Agent 被 watchdog 误杀。
				// watchdog 以 2×Heartbeat 无收包判定死连接并强制重连,
				// 若 Relay 不回帧,空闲 Agent 每 30s 掉线一次(掉线循环,
				// 隧道/任务在断线窗口内被随机拒绝,表现为"Agent 拒绝"或超时)。
				ackCtx, ackCancel := context.WithTimeout(ctx, 5*time.Second)
				if ackEnv, ackErr := proto.NewEnvelope(proto.TypeHeartbeatAck, "relay", agentID, hb); ackErr == nil {
					_ = wc.writeControlJSON(ackCtx, ackEnv) // A2:P0 高优先
				}
				ackCancel()
			}

		case proto.TypeTaskAck:
			// C5：任务 ACK，更新状态
			// E1/B1 修复：改用 UpdateTaskStatus，经终态锁校验（防 cancel 后被 ACK 改回）
			var ack proto.TaskAck
			if err := env.Decode(&ack); err == nil && r.store != nil {
				if !r.taskBelongsTo(agentID, ack.TaskID) {
					r.rejectForeignTaskFrame(agentID, "task_ack", ack.TaskID)
					continue
				}
				if err := r.store.UpdateTaskStatus(ack.TaskID, StatusAcknowledged); err == nil {
					metrics.Inc("acked") // D7
				}
			}

		case proto.TypeTaskNack:
			// D4：任务拒绝（Agent 工作池满 / 无法执行），回退 pending——之后由 backlog 调度补投
			// (Agent 每结束一个任务补投一个;没有结束信号时按退避探测;Agent 重连时全量补投)。
			// 修前回退之后就没人管了:只有 Agent 重连才补投,不重连就一直卡在 pending。
			// D5：终态校验在 NackToPending 里
			var nack proto.TaskNack
			if err := env.Decode(&nack); err == nil && r.store != nil {
				if !r.taskBelongsTo(agentID, nack.TaskID) {
					r.rejectForeignTaskFrame(agentID, "task_nack", nack.TaskID)
					continue
				}
				metrics.Inc("nacked") // D7
				// 拒收是背压不是投递失败:退回 pending 的同时把这次投递记的次数退回去
				moved, err := r.store.NackToPending(nack.TaskID)
				if err != nil {
					log.Printf("[task] 收到 NACK task=%s reason=%s,但没能回退: %v", nack.TaskID, nack.Reason, err)
					continue
				}
				if !moved {
					continue // 已经是 pending(重复的拒收帧 / reaper 已经回退过)
				}
				log.Printf("[task] 收到 NACK task=%s reason=%s，回退 pending",
					nack.TaskID, nack.Reason)
				r.agents.DecInFlight(agentID) // 这一个不在途了
				r.backlog.poolFull(agentID, func() { r.retryPending(agentID) })
				r.pumpPending(agentID)
			}

		case proto.TypeTaskResult:
			r.onTaskResult(agentID, &env)

		case proto.TypeTaskProgress:
			var p proto.TaskProgress
			if err := env.Decode(&p); err == nil {
				if !r.taskBelongsTo(agentID, p.TaskID) {
					r.rejectForeignTaskFrame(agentID, "task_progress", p.TaskID)
					continue
				}
				// XL6:monitor 采样回流 → 更新 Registry 负载缓存(供 SelectBestAgent 评分)
				if p.Step == "monitor" {
					if cpu, memPct, ok := parseMonitorLoad(p.Message); ok {
						r.agents.UpdateLoad(agentID, cpu, memPct)
					}
				}
				r.console.Broadcast(Event{
					Kind:    proto.TypeTaskProgress,
					AgentID: agentID,
					Payload: env.Payload,
					TS:      time.Now().UnixMilli(),
				})
			}

		case proto.TypeShellOutput:
			// H3：终端输出转发给 Console（复用 EventBus 广播）
			var out proto.ShellOutput
			if err := env.Decode(&out); err == nil {
				r.console.Broadcast(Event{
					Kind:    proto.TypeShellOutput,
					AgentID: agentID,
					Payload: env.Payload,
					TS:      time.Now().UnixMilli(),
				})
			}

		case proto.TypeShellClose:
			var sc proto.ShellClose
			if err := env.Decode(&sc); err == nil {
				r.console.Broadcast(Event{
					Kind:    proto.TypeShellClose,
					AgentID: agentID,
					Payload: mustMarshal(sc),
					TS:      time.Now().UnixMilli(),
				})
			}

		case proto.TypeFileTransferReady:
			// A4:路由到 ready channel(让 upload/download handler 等待)
			// P1-#6 修复:阻塞式发送(持锁),替代原 select-default 丢弃语义。
			// handler 端用 select+time.After 消费,buf=1,正常情况立即送达。
			var ready proto.FileTransferReady
			if err := env.Decode(&ready); err == nil {
				wc.xferMu.Lock()
				ch, ok := wc.xferReady[ready.TransferID]
				if ok {
					select {
					case ch <- &ready:
					default:
						// buf=1 满了说明 handler 没消费(异常),保留旧值优先
					}
				}
				wc.xferMu.Unlock()
			}
			r.console.Broadcast(Event{
				Kind: env.Type, AgentID: agentID, Payload: env.Payload, TS: time.Now().UnixMilli(),
			})

		case proto.TypeFileTransferComplete:
			// A5:路由到 complete channel(让 upload handler 等待完成)
			var complete proto.FileTransferComplete
			if err := env.Decode(&complete); err == nil {
				wc.xferMu.Lock()
				ch, ok := wc.xferComplete[complete.TransferID]
				if ok {
					select {
					case ch <- &complete:
					default:
					}
				}
				wc.xferMu.Unlock()
			}
			r.console.Broadcast(Event{
				Kind: env.Type, AgentID: agentID, Payload: env.Payload, TS: time.Now().UnixMilli(),
			})

		case proto.TypeFileTransferProgress:
			r.console.Broadcast(Event{
				Kind:    env.Type,
				AgentID: agentID,
				Payload: env.Payload,
				TS:      time.Now().UnixMilli(),
			})

		case proto.TypeTunnelReady:
			// 阶段 3.1:隧道 ready 路由到 xferReady(复用,handler 按 tunnelID 匹配)
			var ready proto.TunnelReady
			if err := env.Decode(&ready); err == nil {
				wc.xferMu.Lock()
				ch, ok := wc.xferReady[ready.TunnelID]
				if ok {
					// 把 TunnelReady 映射为 FileTransferReady 复用 channel
					fr := &proto.FileTransferReady{
						TransferID: ready.TunnelID,
						Accepted:   ready.Accepted,
						Reason:     ready.Reason,
					}
					select {
					case ch <- fr:
					default:
					}
				}
				wc.xferMu.Unlock()
			}

		case proto.TypeTunnelClose:
			// 隧道关闭:通知 dataCh 消费者 EOF
			var tc proto.TunnelClose
			if err := env.Decode(&tc); err == nil {
				wc.routeXferData(tc.TunnelID, nil, true) // 发 EOF(nil + isLast)
				// 远端关了:会话一并清掉——轮询流把缓冲发完就结束,之后同一个 tunnel_id 可以再开
				wc.unregisterXferChannels(tc.TunnelID)
			}

		default:
			log.Printf("[agent-read] 未知消息类型 %s from %s", env.Type, agentID)
		}
	}
}

// taskBelongsTo 回流帧(task_result / ack / nack / progress)里的 task_id 是否属于本连接注册的
// Agent。持久化未启用时无从校验(单信任域模式),放行;启用时未知任务一律视为不属于——
// 所有投递路径都先落盘再投递,不存在"没记录却合法在跑"的任务。
func (r *Relay) taskBelongsTo(agentID, taskID string) bool {
	if r.store == nil {
		return true
	}
	if agentID == "" || taskID == "" {
		return false
	}
	t, err := r.store.GetTask(taskID)
	if err != nil || t == nil {
		return false
	}
	return t.Request.AgentID == agentID
}

// rejectForeignTaskFrame 丢弃并审计一条"任务不属于本连接 Agent"的回流帧。
// 审计记到**受害任务**的租户名下:该租户要能在自己的审计视图里看到这次企图。
func (r *Relay) rejectForeignTaskFrame(agentID, kind, taskID string) {
	log.Printf("[tenant] 丢弃回流帧 %s:task=%s 不属于 agent %s", kind, taskID, agentID)
	if r.audit == nil {
		return
	}
	victimTenant := ""
	if r.store != nil {
		if t, _ := r.store.GetTask(taskID); t != nil {
			victimTenant = t.Tenant
		}
	}
	r.audit.Log(AuditEntry{Event: "task_frame_rejected", AgentID: agentID, TaskID: taskID, Detail: kind, Tenant: victimTenant})
}

// onTaskResult 处理一条 task_result 回流:持久化 + 审计 + 广播给控制台。
// 性能轮 2026-11-14 从 serveAgent 抽出(单入口,基准测真实代码不测镜像):
// 广播载荷改用 env.Payload 原始字节(与 TaskProgress/ShellOutput 同语义),
// 消除 Decode 后 mustMarshal(res) 的重复序列化——stdout 大时可省一次全量 marshal。
func (r *Relay) onTaskResult(agentID string, env *proto.Envelope) {
	var res proto.TaskResult
	if err := env.Decode(&res); err != nil {
		return
	}
	// 结果必须属于本连接注册的 Agent:此前按载荷里的 task_id 直接落盘、改状态——任何一条
	// Agent 连接(租户 operator 自己就能起一条)都能给别家任务回伪造结果,连已完成任务的输出也能覆盖。
	if !r.taskBelongsTo(agentID, res.TaskID) {
		r.rejectForeignTaskFrame(agentID, "task_result", res.TaskID)
		return
	}
	resultTenant := ""    // 任务的归属租户:让本租户在自己的审计视图里看得到这条结果
	leftInFlight := false // 这条结果让一个在途任务离场了(在途计数要减)
	if r.store != nil {
		if t, _ := r.store.GetTask(res.TaskID); t != nil {
			resultTenant = t.Tenant
			leftInFlight = inFlightStatus(t.Status)
		}
	}
	if r.store != nil {
		_ = r.store.SaveResult(res.TaskID, res)
		// D5：用状态机校验更新（终态不可变更，防 cancel/result 竞态）
		newStatus := StatusFailed
		if res.Success {
			newStatus = StatusCompleted
		}
		// 只有这次转换真的成了才减在途:任务已被取消 / 已被 reaper 回退的到这里已是别的状态,
		// 那条路径已经减过——两边都减会把在途算少
		if err := r.store.UpdateTaskStatus(res.TaskID, newStatus); err == nil {
			if res.Success {
				metrics.Inc("completed") // D7
			} else {
				metrics.Inc("failed")
			}
		} else {
			leftInFlight = false
		}
	}
	// C9 审计：记录任务结果
	if r.audit != nil {
		r.audit.Log(AuditEntry{
			Event:   "task_result",
			AgentID: agentID,
			TaskID:  res.TaskID,
			Detail:  fmt.Sprintf("success=%v exit=%d duration=%dms", res.Success, res.ExitCode, res.Duration),
			Tenant:  resultTenant,
		})
	}
	// 异步批次里的任务:把结局记回批次进度(批次按执行结果计数,不按投递;2026-12-26 第五轮第三十一批)
	r.noteBatchOutcome(res.TaskID, res.Success, taskFailureDetail(res))
	// F11:webhook 告警(任务失败;带退出码与 stderr 的末尾——第五轮第四十三批)
	if !res.Success {
		notifyTaskFailed(agentID, res.TaskID, res)
	}
	r.console.Broadcast(Event{
		Kind:    proto.TypeTaskResult,
		AgentID: agentID,
		Payload: env.Payload,
		TS:      time.Now().UnixMilli(),
	})

	// 这一个不在途了(在途计数只在任务离开 dispatched / acknowledged 时减:已取消 / 已被 reaper
	// 回退的到这里已经减过——修前完成的任务永远算在途,SelectBestAgent 的评分被历史累计带偏)。
	// 空出来的位置留给被拒的任务:Agent 池满时退回 pending 的任务靠这个信号补投。
	if leftInFlight {
		r.agents.DecInFlight(agentID)
	}
	r.backlog.slotFreed(agentID)
	r.pumpIfRefused(agentID)
}

// handleConsoleWS 处理控制台的 WS 连接（P0 控制台用 SSE+REST，此端点预留兼容）。
func (r *Relay) handleConsoleWS(w http.ResponseWriter, req *http.Request) {
	if err := r.authorize(req); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	c, err := websocket.Accept(w, req, &websocket.AcceptOptions{InsecureSkipVerify: r.cfg.Dev})
	if err != nil {
		return
	}
	c.Close(websocket.StatusPolicyViolation, "P0 控制台请使用 SSE /api/events")
}

// mustMarshal 编码失败返回 nil（不应发生）。
func mustMarshal(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// certMatchesAgent 校验 AgentID 是否与证书身份匹配（M2 修复）。
// 检查 CN 和 DNSNames 是否包含 agentID。
func certMatchesAgent(agentID, certCN string, dnsNames []string) bool {
	if agentID == certCN {
		return true
	}
	for _, name := range dnsNames {
		if name == agentID {
			return true
		}
	}
	return false
}
