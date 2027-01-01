package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/executors"
	"github.com/V-T-V/reins/proto"
)

// agentBizID 是当前 Agent 的业务身份（用于 Envelope.From）。
// 进程级变量，在 Run 启动时设置。
var agentBizID string

// agentReadLimit Agent 读 Relay 一帧的上限(控制连接与数据连接共用,与 Relay 那头相同)。超过的帧读不完,
// Agent 断开这条连接——Relay 的入口按它给任务体留了余量(relay/tasksize.go:任务体上限 16 MiB)。
const agentReadLimit = 32 << 20

// currentAgent 进程级 Agent 实例(update 任务 download 模式取 token/mTLS 凭证用)。
var currentAgent *Agent

// Agent 主体：持有配置与 dispatcher，管理到 Relay 的反向连接。
type Agent struct {
	cfg   Config
	disp  *executors.Dispatcher
	pool  *WorkerPool       // C6 并发限流
	certs *AgentCerts       // C8 mTLS 证书（nil=非 mTLS 模式）
	xfer  *xferDirectServer // Phase1 直连监听(nil=未开启)
	// relay 当前连的是哪个 Relay:配置里的主地址,或故障切换后的备用地址。
	// Run 在切换时写,数据面连接拨号 / 自动更新轮询读(不在同一个协程)——读写都过 relayMu。
	// cfg 是只读的:此前 Run 直接改写 a.cfg.RelayURL,既是数据竞态,配置也变成了一次故障切换的结果。
	relayMu sync.Mutex
	relay   string
	// Phase2 数据面连接池(与主连接同生命周期:主断全灭,重连重铸)
	dataMu    sync.Mutex
	dataConns []*wsConn
	dataNext  int
}

func NewAgent(cfg Config, disp *executors.Dispatcher) *Agent {
	a := &Agent{
		cfg:   cfg,
		disp:  disp,
		pool:  NewWorkerPool(cfg.MaxConcurrentTasks), // C6
		relay: cfg.RelayURL,
	}
	currentAgent = a
	return a
}

// WithCerts 注入 mTLS 证书（C8）。
func (a *Agent) WithCerts(c *AgentCerts) *Agent { a.certs = c; return a }

// relayURL 当前连的是哪个 Relay(主地址,或故障切换后的备用地址)。
// 没有经过 Run 的 Agent(直接拿结构体构造的)还没记过,就用配置里的地址——cfg 构造之后不再变。
func (a *Agent) relayURL() string {
	a.relayMu.Lock()
	cur := a.relay
	a.relayMu.Unlock()
	if cur != "" {
		return cur
	}
	return a.cfg.RelayURL
}

func (a *Agent) setRelayURL(url string) {
	a.relayMu.Lock()
	a.relay = url
	a.relayMu.Unlock()
}

// mtlsHTTPClient 构造用 AgentCerts 的 http.Client（跳过 Relay 证书 ServerName 校验兜底）。
func mtlsHTTPClient(certs *AgentCerts) *http.Client {
	tlsCfg := certs.TLSConfig()
	if tlsCfg == nil {
		return http.DefaultClient
	}
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: tlsCfg,
		},
	}
}

// Run 启动 Agent 主循环：连接 Relay → 注册 → 心跳 + 接收任务。
//
// 阻塞直到 ctx 取消。断线自动指数退避重连（1s→2s→…→30s 封顶）。
func (a *Agent) Run(ctx context.Context) error {
	agentBizID = a.cfg.AgentID
	cleanupOldRunning() // 自更新两步 rename 的残留清理(旧进程死后才可删)
	// P2-10:本地 Prometheus 指标端点(127.0.0.1:7781,metrics_addr 可改/off 禁用)
	SetActiveSessionsSource(transfers.ActiveSessions)
	if addr := a.cfg.MetricsAddr; addr != "off" {
		if addr == "" {
			addr = defaultMetricsAddr
		}
		go startMetricsServer(ctx, addr)
	}
	// W7:mTLS 证书后台续签(进程级;原只在启动时检查→24h 必过期→永久离线)
	if a.certs != nil {
		go a.certRenewLoop(ctx)
	}
	// 自动更新轮询(可选,默认关;进程级,独立于 WS 连接起伏)
	if a.cfg.AutoUpdateInterval > 0 {
		go a.autoUpdateLoop(ctx)
	}
	// Phase1 内网直连监听(进程级,不随 WS 连接起伏;失败降级中继不致命)
	if a.cfg.XferListen != "" {
		if xd, err := startXferDirect(ctx, a.cfg); err != nil {
			log.Printf("[xfer-direct] 启动失败,直连不可用(继续中继模式): %v", err)
		} else {
			a.xfer = xd
		}
	}
	// W1:候选 Relay 列表 = 主 URL 优先 + 备用(去重)
	candidates := buildRelayCandidates(a.cfg.RelayURL, a.cfg.RelayURLs)
	if len(candidates) == 0 {
		return fmt.Errorf("无 relay_url 可用(主 URL + 备用列表均空)")
	}
	relayIdx := 0
	backoff := initialBackoff
	rng := rand.New(rand.NewSource(time.Now().UnixNano())) // S1: jitter 随机源
	for {
		// 自更新:pendingRestart 标记触发优雅退出,SCM 自动拉新版本
		if pendingRestart {
			log.Printf("[agent] 自更新完成,退出以重启服务...")
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// W1:轮询候选 = candidates[relayIdx],失败后 relayIdx++ 切下一个(主→备用→…→回主)
		chosen := candidates[relayIdx%len(candidates)]
		a.setRelayURL(chosen)
		connectStart := time.Now()
		err := a.connectAndServe(ctx)
		if pendingRestart {
			log.Printf("[agent] 自更新完成,退出以重启服务...")
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// W5:曾健康保持较久(≥60s)的连接断开,重置退避(避免一次抖动后每次断线都等满 30s)
		if time.Since(connectStart) >= 60*time.Second {
			backoff = initialBackoff
		}
		relayIdx++
		nextChosen := candidates[relayIdx%len(candidates)]
		if len(candidates) > 1 {
			log.Printf("[agent] 连接 %s 断开: %v,下次将尝试 %s", chosen, err, nextChosen)
		} else {
			log.Printf("[agent] 连接 %s 断开: %v", chosen, err)
		}
		// 超过读上限的那一帧读不完,连接只能断(2026-12-27 第五轮第四十一批)。新版 Relay 不会发这么大的帧
		// (任务体在入口就拒,见 relay/tasksize.go);走到了这里多半是旧版 Relay 把超大的任务直接发了过来——
		// 日志得说清是哪回事、该怎么办,光一行「read limited at 33554433 bytes」看不出来。
		if strings.Contains(err.Error(), "message too big") || websocket.CloseStatus(err) == websocket.StatusMessageTooBig {
			log.Printf("[agent] Relay 发来的帧超过读上限 %d MiB:多半是旧版 Relay 把超大的任务直接发了过来(这条任务没有执行)"+
				"——把 Relay 升级到带大小上限的版本", agentReadLimit>>20)
		}
		// S1:full jitter 退避,防 thundering herd
		reconnectsTotal.Add(1) // P2-10:重连计数(含首次连接失败的重试)
		jittered := time.Duration(rng.Int63n(int64(backoff)))/10*9 + backoff/10
		log.Printf("[agent] %v 后重连", jittered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(jittered):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// buildRelayCandidates 构建去重的候选 Relay URL 列表:主 URL 优先,后接备用列表(W1)。
func buildRelayCandidates(primary string, backups []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	add(primary)
	for _, u := range backups {
		add(u)
	}
	return out
}

// certRenewLoop 后台定期检查证书是否需要续签,经 /api/renew 续签(W7)。
func (a *Agent) certRenewLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.certs == nil || !a.certs.needRenew() {
				continue
			}
			log.Printf("[agent] 证书即将过期,后台续签(经 /api/renew)")
			renewCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if err := a.certs.renew(renewCtx, a.cfg.AgentID); err != nil {
				log.Printf("[agent] 证书续签失败: %v(用旧证书继续,下次再试)", err)
			}
			cancel()
		}
	}
}

// connectAndServe 建立一次连接的完整生命周期。
//
// C8：mTLS 模式下用客户端证书 dial（wss://）。
func (a *Agent) connectAndServe(ctx context.Context) error {
	header := http.Header{}
	dialOpts := &websocket.DialOptions{HTTPHeader: header}

	// 非 mTLS 模式：用 token
	if a.certs == nil {
		if a.cfg.Token != "" {
			header.Set("Authorization", "Bearer "+a.cfg.Token)
		}
	} else {
		// mTLS 模式：注入 TLS 配置
		dialOpts.HTTPClient = mtlsHTTPClient(a.certs)
	}

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	relay := a.relayURL()
	c, _, err := websocket.Dial(dialCtx, relay, dialOpts) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil,无需关闭
	if err != nil {
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(agentReadLimit)

	wc := newWSConn(c)
	log.Printf("[agent] 已连接到 Relay %s", relay)

	// 子 ctx：连接级取消（断线时让心跳 goroutine 退出）
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	wc.startWriter(connCtx) // 弱网 A1:写优先级 writer(P0 心跳不被 P1 数据饿死)
	// H3:连接断开时关闭所有 shell 会话(防资源泄漏)
	defer sessions.CloseAll()
	// J1:连接断开时关闭所有文件传输会话
	defer transfers.CloseAll()
	// 阶段 3.1:连接断开时关闭所有隧道
	defer tunnelMgr.CloseAll()
	// 注入隧道 ready 回调(发 TunnelReady 给 Relay)。这条连接收尾时换回原来的——
	// 换回调的(重连)和读回调的(任务协程发 TunnelReady)不在同一个协程,读写都过锁。
	oldReady := swapTunnelReadyCb(func(ready proto.TunnelReady) {
		_ = wc.writeEnvelope(ctx, proto.TypeTunnelReady, "relay", ready)
	})
	defer swapTunnelReadyCb(oldReady)
	// 注入「隧道在 Agent 这头断了」的回调(发 TunnelClose 给 Relay)。同样每次(重)连接换一次、收尾时换回。
	oldClose := swapTunnelCloseCb(func(closeMsg proto.TunnelClose) {
		cctx, ccancel := contextWithTimeout(5 * time.Second)
		defer ccancel()
		_ = wc.writeEnvelope(cctx, proto.TypeTunnelClose, "relay", closeMsg)
	})
	defer swapTunnelCloseCb(oldClose)

	// 1. 发送 register
	if err := a.sendRegister(connCtx, wc); err != nil {
		return err
	}
	// 自更新健康确认:注册成功 = 新版本健康,取消回滚倒计时
	ConfirmUpdateHealthy()
	// 2. 连接建立后补发队列中积压的结果（R3 修复核心）
	if resultQueue.len() > 0 {
		log.Printf("[agent] 连接恢复，补发 %d 个积压结果", resultQueue.len())
		resultQueue.flushTo(wc)
	}
	// 3. 启动心跳 goroutine
	go a.heartbeatLoop(connCtx, wc)
	// Phase2:数据面连接池(注册成功后才有绑定资格;connCtx 断则全灭重铸)
	for i := 0; i < a.cfg.DataConns; i++ {
		go a.dataConnLoop(connCtx, wc, i)
	}
	// S1:启动死连接检测 watchdog。半开连接(NAT 超时/防火墙变更)时 recvLoop 永久阻塞,
	// 心跳写在 TCP 缓冲未满时可能"成功",要等 TCP 重传超时(~15 分钟)才报错。
	// watchdog 检查 lastRecv:2×Heartbeat 无收包则 closeNow 强制断开重连。
	go a.deadConnWatchdog(connCtx, wc)
	// 4. 启动进程级后台 sweep(幂等缓存清理 + shell 回收)
	// P1-A4 修复:用 sync.Once 保证只启动一次,绑定进程级 ctx(不随连接起伏)
	startBackgroundSweeps(ctx)
	// 5. 接收循环(阻塞直到断开)
	return a.recvLoop(connCtx, wc)
}

// sweepsOnce 保证后台 sweep goroutine 只启动一次(进程级)。
var sweepsOnce sync.Once

// startBackgroundSweeps 启动进程级后台任务(幂等缓存清理 + 空闲 shell 回收)。
// P1-A2/P1-A4 修复:绑定进程级 ctx,不随连接断开停止。
func startBackgroundSweeps(ctx context.Context) {
	sweepsOnce.Do(func() {
		go idempotencySweepLoop(ctx)
		go sessionsReapLoop(ctx)
		go transfers.SweepOrphanPartsLoop(ctx) // S3:孤儿分片清理
	})
}

// sessionsReapLoop 周期回收空闲 shell 会话(P1-A2 修复)。
// 原 ReapIdle 定义但从未调用,空闲 shell 永久泄漏(powershell 进程 + 2 goroutine)。
func sessionsReapLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sessions.ReapIdle(30 * time.Minute) // 30 分钟无活动的会话回收
		}
	}
}

// advertisedCaps 组装注册时上报的能力列表:executor 类型 + 能力标记(新切片,不动 Types 的)。
// 能力标记在 proto 里集中定义:Relay 注册时只认已知的任务类型与能力标记,这里加的每个
// 标记都必须登记进 proto.IsKnownCapability,否则会被 Relay 丢掉
// (TestAdvertisedCapabilitiesAreKnown 守着)。
func advertisedCaps(execTypes []string, interactiveShell bool) []string {
	caps := append([]string(nil), execTypes...)
	// I1：终端能力声明（shell 不是 executor，但 Agent 支持交互式终端）
	if interactiveShell {
		caps = append(caps, proto.CapShell)
	}
	// S4:文件传输能力协商。新版 Agent 支持分片下载(offset/limit),
	// 注册 xfer_offset 让 Relay/CLI 据此决定是否走分片(旧 Agent 无此能力 → 显式拒绝)。
	caps = append(caps, proto.CapXferOffset)
	// update_dl:update 任务支持 download_url 模式(Agent 自己 HTTP 流式拉取)。
	// Relay 据此决定 apply 模式:无此能力的旧 Agent 自动降级 base64 内联(legacy)。
	return append(caps, proto.CapUpdateDL)
}

// sendRegister 发送注册消息。
func (a *Agent) sendRegister(ctx context.Context, wc *wsConn) error {
	caps := advertisedCaps(a.disp.Types(), sessions.available())
	// M1 主从架构:Tags 自动加 role 标识,便于 Relay/CLI 按 role 筛选。
	// 不修改原 cfg.Tags(避免污染配置),构造副本。
	tags := make(map[string]string, len(a.cfg.Tags)+1)
	for k, v := range a.cfg.Tags {
		tags[k] = v
	}
	role := a.cfg.Role
	if role == "" {
		role = "slave" // 兼容旧版:未显式配 role 的视为 slave
	}
	tags["role"] = role
	reg := proto.Register{
		AgentID:      a.cfg.AgentID,
		Hostname:     hostname(),
		OS:           runtimeGOOS() + "/" + runtimeGOARCH(),
		Version:      version,
		Capabilities: caps,
		Tags:         tags,
	}
	// Phase1:直连监听在跑才上报地址(未开启/启动失败均不上报,CLI 据此回落中继)
	if a.xfer != nil {
		reg.XferAddrs = a.xfer.Addrs()
	}
	return wc.writeEnvelope(ctx, proto.TypeRegister, "relay", reg)
}

// heartbeatLoop 周期发送心跳。所有 Write 经 wc.writeJSON 串行化。
func (a *Agent) heartbeatLoop(ctx context.Context, wc *wsConn) {
	interval := a.cfg.Heartbeat
	if interval <= 0 {
		// 直接构造 Config(不经 loadConfig 填默认)时的兜底——零值会让
		// NewTicker(0) panic(故障切换 E2E 测试实证)。
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var seq int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			seq++
			hb := proto.Heartbeat{AgentID: a.cfg.AgentID, Seq: seq}
			// V1:心跳携带 Agent 传输计数器(供 Relay 聚合,打通 per-agent 可观测性)
			hb.UploadBytes, hb.DownloadBytes, hb.UploadCount, hb.DownloadCount, hb.FailedCount = transfers.SnapshotStats()
			wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
			if err := wc.writeControlEnvelope(wctx, proto.TypeHeartbeat, "relay", hb); err != nil {
				log.Printf("[agent] 心跳发送失败: %v", err)
				wcancel()
				// C2 修复：主动关闭连接，强制打断 recvLoop 的 Read，
				// 否则 TCP 半开时 recvLoop 可能阻塞数分钟才超时
				wc.closeNow()
				return
			}
			wcancel()
		}
	}
}

// deadConnWatchdog 死连接检测(S1 修复)。
// 半开连接(TCP 黑洞)时,recvLoop 的 Read 永久阻塞,心跳 Write 在缓冲未满时可能成功,
// 要等 TCP 重传超时(~15 分钟)才报错。watchdog 按 Heartbeat 周期检查 lastRecv 时间戳,
// 超过 2×Heartbeat 无收包则 closeNow 强制断开,让 Run 循环重连。
func (a *Agent) deadConnWatchdog(ctx context.Context, wc *wsConn) {
	// 检查间隔 = Heartbeat,容忍度 = 2×Heartbeat(给一次心跳往返的余量)
	interval := a.cfg.Heartbeat
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}
	threshold := 3 * interval // B1:弱网容忍突发丢包(2×→3×)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			last := time.UnixMilli(wc.lastRecvMs())
			if time.Since(last) > threshold {
				log.Printf("[agent] 死连接检测: %s 无收包,强制断开重连",
					time.Since(last).Truncate(time.Second))
				wc.closeNow()
				return
			}
		}
	}
}

// recvLoop 接收并处理消息（task/shell/file_transfer 控制信令 + 二进制数据帧）。
func (a *Agent) recvLoop(ctx context.Context, wc *wsConn) error {
	for {
		// U2 修复:自更新完成后置 pendingRestart,这里主动退出让 SCM 重启服务。
		// 之前只在 connectAndServe 返回后检查——连接不断开就永远不退出,
		// 新 exe 替换了却无法重启生效(实测 v4.2.1 更新后进程仍跑旧代码)。
		if pendingRestart {
			log.Printf("[agent] 自更新完成,recvLoop 退出以重启服务")
			return nil
		}
		msgType, data, err := wc.read(ctx)
		if err != nil {
			return err
		}
		// 二进制帧:文件上传数据 OR 隧道数据(阶段 1.2 帧扩展区分)
		if msgType == websocket.MessageBinary {
			if proto.IsTunnelFrame(data) {
				// 隧道帧:交给 TunnelManager 排进这条隧道的发送队列就返回,写远端在它自己的协程里
				// (2026-12-25 起;此前在这里同步写远端——目标暂时不读的时候,读循环跟着卡住,最长 10 秒)。
				// 顺序处理仍然必须:同一条隧道的数据按到达顺序排队。
				tunnelID, _, _, payload, err := proto.ParseTunnelFrame(data)
				if err == nil {
					tunnelMgr.HandleData(tunnelID, payload)
				}
			} else {
				// 文件帧:顺序处理(必须!异步 go 会导致帧乱序 + isLast 提前到达 → 文件损坏)
				// F1 修复:之前每个帧 `go handleUploadData`,goroutine 调度不保证顺序,
				// 最后几帧可能乱序或 isLast 先执行 → file 提前 close → "file already closed"
				// + 数据丢失(实测 1GB 文件丢失 5832 字节)。
				// 现在 recvLoop 顺序处理:同一 transfer 的帧严格按到达顺序写入。
				// panic recovery 防止执行器内部 panic 崩溃整个 Agent。
				func() {
					defer func() {
						if r := recover(); r != nil {
							// S5:输出 stack trace 便于排查(之前只有错误信息无堆栈)
							log.Printf("[agent] handleUploadData panic(已恢复): %v\n%s", r, debug.Stack())
						}
					}()
					a.handleUploadData(ctx, wc, data)
				}()
			}
			continue
		}
		// JSON 帧 = 控制信令
		var env proto.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			log.Printf("[agent] 消息解析失败: %v", err)
			continue
		}
		// P0-P2 修复:协议版本校验
		if !env.IsValidVersion() {
			log.Printf("[agent] 收到不兼容的协议版本 v=%d (期望 %d),忽略", env.Version, proto.Version)
			continue
		}
		switch env.Type {
		case proto.TypeHeartbeatAck:
			// S7:Relay 对心跳的确认帧。仅用于证明链路双向可用
			// (read 已刷新 lastRecv,watchdog 不会误判死连接),无业务动作。
		case proto.TypeTaskRequest:
			safeCall("task", func() { a.handleTaskWithPool(ctx, wc, env, a.pool) })
		case proto.TypeTaskCancel:
			safeCall("cancel", func() { a.handleCancel(env) })
		case proto.TypeShellOpen:
			safeCall("shell_open", func() { a.handleShellOpen(ctx, wc, env) })
		case proto.TypeShellInput:
			safeCall("shell_input", func() { a.handleShellInput(env) })
		case proto.TypeShellClose:
			safeCall("shell_close", func() { a.handleShellClose(env) })
		case proto.TypeFileTransferInit:
			safeCall("xfer_init", func() { a.handleTransferInit(ctx, wc, env) })
		case proto.TypeFileTransferCancel:
			// 这三支都在 recvLoop 的协程里直接跑,和其余各支一样隔住 panic:
			// 一条信令处理时 panic 不该沿 recvLoop 带崩 Agent。
			safeCall("xfer_cancel", func() { handleTransferCancel(env) })
		case proto.TypeXferTicket:
			// Phase1:Relay 推来的直连票据授权(存内存,一次性消费,60s TTL 懒清理)
			safeCall("xfer_ticket", func() {
				var grant proto.XferTicketGrant
				if err := env.Decode(&grant); err != nil {
					return
				}
				// 不带载荷的信封 Decode 直接返回,各字段都是零值:字段不全的票据不入库。
				if grant.TicketID == "" || grant.SecretHash == "" || grant.Path == "" ||
					(grant.Direction != "upload" && grant.Direction != "download") || grant.ExpiryUnix <= 0 {
					log.Printf("[xfer-direct] 票据不完整,忽略(ticket=%q direction=%q)", grant.TicketID, grant.Direction)
					return
				}
				xferTickets.Add(grant)
				log.Printf("[xfer-direct] 收到票据 %s (%s %s,过期 %d)",
					ticketIDForLog(grant.TicketID), grant.Direction, grant.Path, grant.ExpiryUnix)
			})
		case proto.TypeTunnelOpen:
			safeCall("tunnel_open", func() { a.handleTunnelOpen(ctx, wc, env) })
		case proto.TypeTunnelClose:
			safeCall("tunnel_close", func() {
				var tc proto.TunnelClose
				if err := env.Decode(&tc); err == nil {
					tunnelMgr.Close(tc.TunnelID, "remote closed: "+tc.Reason)
				}
			})
		default:
			log.Printf("[agent] 忽略消息类型 %s", env.Type)
		}
	}
}

// ticketIDForLog 票据 ID 在日志里的短形态。ID 来自 Relay、长度不定,不能定长切片(空 ID 一切片就 panic)。
func ticketIDForLog(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// runTask 执行单个任务的核心逻辑(C5 增强版:ACK + 幂等 + 队列发送)。
// 由 handleTaskWithPool 经 worker pool 限流后调用。
func (a *Agent) runTask(parent context.Context, wc *wsConn, env proto.Envelope) {
	var task proto.TaskRequest
	if err := env.Decode(&task); err != nil {
		log.Printf("[agent] 任务解析失败: %v", err)
		return
	}

	// 1. 立即发 ACK（received）
	ackCtx, ackCancel := contextWithTimeout(5 * time.Second)
	_ = wc.writeEnvelope(ackCtx, proto.TypeTaskAck, "relay", proto.TaskAck{
		TaskID: task.TaskID, Status: "received",
	})
	ackCancel()

	// 任务超时(秒):执行的时限,也是「等正在执行的那一份」的时限
	timeout := proto.DefaultTaskTimeout
	if task.Timeout > 0 {
		timeout = task.Timeout
	}

	// 2. 幂等:认领这个键——已有结果回放;正在执行就等它出结果(同一条任务不执行两遍);
	//    等到任务时限还没结束的按修前的做法自己执行
	idemKey := keyFor(task)
	waitCtx, waitCancel := context.WithTimeout(parent, time.Duration(timeout)*time.Second)
	claim, cached, waited := idempotencyCache.await(idemKey, waitCtx.Done())
	waitCancel()
	if claim == idemReplay {
		if waited {
			log.Printf("[agent] 任务 %s 正在执行,等它的结果回放（不重复执行）", task.TaskID)
		} else {
			log.Printf("[agent] 任务 %s 命中幂等缓存，回放结果（不重复执行）", task.TaskID)
		}
		cached.TaskID = task.TaskID
		a.sendResult(parent, wc, cached)
		return
	}

	log.Printf("[agent] 执行任务 %s type=%s (attempt=%d)", task.TaskID, task.Type, task.Attempt)
	start := time.Now()

	// 3. 任务超时 ctx
	ctx, cancel := context.WithTimeout(parent, time.Duration(timeout)*time.Second)
	defer cancel()
	handle := activeTasks.store(task.TaskID, cancel)
	defer activeTasks.deleteIf(task.TaskID, handle)

	// 4. 进度上报回调
	progress := func(step, message string, percent int) {
		p := proto.TaskProgress{TaskID: task.TaskID, Step: step, Message: message, Percent: percent}
		pctx, pcancel := contextWithTimeout(5 * time.Second)
		defer pcancel()
		if err := wc.writeEnvelope(pctx, proto.TypeTaskProgress, "relay", p); err != nil {
			log.Printf("[agent] 进度上报失败: %v", err)
		}
	}

	// 5. 执行
	// update 任务特殊处理:不走标准 Executor(强依赖 agent 包的 os.Executable/version)
	//
	// 统一经 Dispatcher 分发(update 已作为标准 Executor 注册;master 不注册→fail-closed 拒绝)
	//
	// 执行器里的 panic 转成这条任务的失败结果照常回给 Relay(Dispatcher 自己不 recover):
	// 此前 panic 一路带崩 Agent——这台机器上全部会话 / 传输 / 隧道一起断,任务没有结果。
	result, panicked := func() (result proto.TaskResult, panicked bool) {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[agent] 任务 %s 执行 panic(已恢复): %v\n%s", task.TaskID, r, debug.Stack())
				result = proto.TaskResult{Success: false, Error: fmt.Sprintf("任务执行 panic: %v", r)}
				panicked = true
			}
		}()
		return a.disp.Dispatch(ctx, task, progress), false
	}()
	// 如果是被取消的,标注
	if ctx.Err() == context.Canceled && !panicked {
		result.Error = "任务被取消"
	}
	result.Duration = int(time.Since(start) / time.Millisecond)
	result.TaskID = task.TaskID

	// 6. 存入幂等缓存。panic 出来的失败不存:它多半是偶发的,重投的任务该有机会成功——位子让出来,
	//    正在等这一份的那些帧醒来轮到自己执行。
	if !panicked {
		idempotencyCache.put(idemKey, result)
	} else {
		idempotencyCache.abandon(idemKey)
	}

	// 7. 发送结果（经队列，失败重投）
	a.sendResult(parent, wc, result)
}

// sendResult 把结果经队列发送，并补发队列中积压的结果。
func (a *Agent) sendResult(parent context.Context, wc *wsConn, result proto.TaskResult) {
	// 发送前的最后一道大小闸(2026-12-27 第五轮第四十一批,见 resultlimit.go):序列化后超过单帧上限的先缩小——
	// 超了的那一帧读不完,Relay 会断开这条 Agent 连接,结果丢了、任务被重投。
	if fitted, changed := fitResult(result); changed {
		log.Printf("[agent] 结果 %s 超过单帧上限 %d MiB,已缩小(truncated=%v stdout_bytes=%d stderr_bytes=%d)",
			result.TaskID, maxResultFrame>>20, fitted.Truncated, fitted.StdoutBytes, fitted.StderrBytes)
		result = fitted
	}
	// 构造 Envelope 入队
	env, err := proto.NewEnvelope(proto.TypeTaskResult, a.cfg.AgentID, "relay", result)
	if err != nil {
		log.Printf("[agent] 结果序列化失败: %v", err)
		return
	}
	resultQueue.enqueue(env)
	// 尝试 flush（发送成功出队，失败留队列）
	resultQueue.flushTo(wc)
	if resultQueue.len() > 0 {
		log.Printf("[agent] 结果 %s 入队待发（队列剩 %d），将下次重连补发",
			result.TaskID, resultQueue.len())
	} else {
		log.Printf("[agent] 任务 %s 完成 success=%v duration=%dms",
			result.TaskID, result.Success, result.Duration)
	}
}

// handleCancel 处理任务取消（C6 完善前先实现基础版）。
func (a *Agent) handleCancel(env proto.Envelope) {
	var cancel proto.TaskCancel
	if err := env.Decode(&cancel); err != nil {
		return
	}
	if cancelFn, ok := activeTasks.load(cancel.TaskID); ok {
		cancelFn()
		log.Printf("[agent] 任务 %s 已取消", cancel.TaskID)
	}
}

// --- H3 交互式终端 handler ---

// handleShellOpen 开启 shell 会话。
func (a *Agent) handleShellOpen(ctx context.Context, wc *wsConn, env proto.Envelope) {
	var open proto.ShellOpen
	if err := env.Decode(&open); err != nil {
		return
	}
	// output 回调：经 WS 发 shell_output
	outputCb := func(out proto.ShellOutput) {
		wctx, wcancel := contextWithTimeout(5 * time.Second)
		defer wcancel()
		_ = wc.writeEnvelope(wctx, proto.TypeShellOutput, "relay", out)
	}
	if err := sessions.OpenSession(open.SessionID, open.Cols, open.Rows, open.Shell, outputCb); err != nil {
		log.Printf("[shell] 开启会话 %q 失败: %v", open.SessionID, err)
		_ = wc.writeEnvelope(ctx, proto.TypeShellOutput, "relay", proto.ShellOutput{
			SessionID: open.SessionID, Exit: true, ExitCode: -1,
		})
	}
}

// handleShellInput 向会话写入 stdin。
func (a *Agent) handleShellInput(env proto.Envelope) {
	var input proto.ShellInput
	if err := env.Decode(&input); err != nil {
		return
	}
	data, err := base64.StdEncoding.DecodeString(input.DataB64)
	if err != nil {
		return
	}
	if err := sessions.WriteInput(input.SessionID, data); err != nil {
		log.Printf("[shell] 写入会话 %s 失败: %v", input.SessionID, err)
	}
}

// handleShellClose 关闭会话。
func (a *Agent) handleShellClose(env proto.Envelope) {
	var close proto.ShellClose
	if err := env.Decode(&close); err != nil {
		return
	}
	sessions.CloseSession(close.SessionID, close.Reason)
}

// --- J1 大文件传输 handler ---

// handleTunnelOpen 处理 tunnel_open(阶段 3.1:端口转发)。
// 解析 TunnelOpen,委托 TunnelManager.Dial 远端并启动双向转发。
func (a *Agent) handleTunnelOpen(ctx context.Context, wc *wsConn, env proto.Envelope) {
	var open proto.TunnelOpen
	if err := env.Decode(&open); err != nil {
		log.Printf("[tunnel] open 解析失败: %v", err)
		return
	}
	// writeBin:串行化 WS 写(复用 writeMu)
	writeBin := func(frame []byte) error {
		wctx, wcancel := contextWithTimeout(10 * time.Second)
		defer wcancel()
		return wc.writeBinaryData(wctx, frame)
	}
	tunnelMgr.HandleOpen(open, writeBin)
}

// handleTransferInit 处理 file_xfer_init:占住 transferID 就返回,准备文件在自己的协程里做,做完经 transferReady 发 ready。
//
// 准备文件可能很久(续传时重算半截的哈希、.part 已满时的快路径),以前在读循环里同步做(2026-12-26 之前)——
// 算多久读循环卡多久,这个 Agent 上别的隧道、任务、文件传输全排在后面,再大一点自己的看门狗先把连接掐了。
func (a *Agent) handleTransferInit(ctx context.Context, wc *wsConn, env proto.Envelope) {
	var init proto.FileTransferInit
	if err := env.Decode(&init); err != nil {
		return
	}
	transfers.HandleInitAsync(init, func(ready proto.FileTransferReady) { a.transferReady(ctx, wc, init, ready) })
}

// transferReady 初始化做完了:发 ready;已满快路径直接发 complete;下载起流推数据。
// 做到一半被取消 / 中断 / 断线作废的初始化不会走到这里(HandleInitAsync 不调它)。
func (a *Agent) transferReady(ctx context.Context, wc *wsConn, init proto.FileTransferInit, ready proto.FileTransferReady) {
	if ctx.Err() != nil {
		// 连接已经没了:ready 发不出去,起了下载流也只会把一条没人等的「已取消」塞进补发队列
		log.Printf("[xfer] %s 初始化做完时连接已断开,不发 ready", init.TransferID)
		return
	}
	// 发 ready 回 Relay
	_ = wc.writeEnvelope(ctx, proto.TypeFileTransferReady, "relay", ready)

	// R2 已满快路径:.part 已满且校验通过时,HandleInit 在 Reason 里带 "ALREADY_COMPLETE:<sha>"
	// 约定前缀。此时不建 session,直接发 complete 让 Relay 立即返回成功(不等 sender 发数据)。
	if ready.Accepted && strings.HasPrefix(ready.Reason, "ALREADY_COMPLETE:") {
		actualSHA := strings.TrimPrefix(ready.Reason, "ALREADY_COMPLETE:")
		comp := proto.FileTransferComplete{
			TransferID: init.TransferID, Success: true,
			SHA256Actual: actualSHA, Bytes: ready.Size,
		}
		sendCompleteReliably(wc, comp)
		return
	}

	// 如果是下载，Agent 主动开始推数据
	if ready.Accepted && init.Direction == "download" {
		go func() {
			progressCb := func(p proto.FileTransferProgress) {
				pctx, pcancel := contextWithTimeout(5 * time.Second)
				defer pcancel()
				_ = wc.writeEnvelope(pctx, proto.TypeFileTransferProgress, "relay", p)
			}
			completeCb := func(c proto.FileTransferComplete) {
				sendCompleteReliably(wc, c)
			}
			frameW := func(c context.Context, frame []byte) error {
				return a.writeFramePooled(c, wc, frame)
			}
			transfers.SendDownloadData(ctx, frameW, init.TransferID, progressCb, completeCb)
		}()
	}
}

// sendCompleteReliably 发送传输 Complete 终态帧(P1-5:at-least-once)。
// 原实现丢弃写错误(best-effort),断线瞬间的 complete 丢失会让 Console 侧
// 会话挂到 30 分钟 ctx 超时。现与任务结果同款:先入 resultQueue 再 flush,
// 发送成功出队、失败留队,重连后 flushTo 补发。
// progress/ready 中间帧保持 best-effort(丢失无碍,下一帧自然刷新)。
func sendCompleteReliably(wc *wsConn, c proto.FileTransferComplete) {
	env, err := proto.NewEnvelope(proto.TypeFileTransferComplete, agentBizID, "relay", c)
	if err != nil {
		log.Printf("[xfer] complete 帧序列化失败: %v", err)
		return
	}
	resultQueue.enqueue(env)
	resultQueue.flushTo(wc)
	if left := resultQueue.len(); left > 0 {
		log.Printf("[xfer] transfer=%s complete 入队待发(队列剩 %d),重连补发", c.TransferID, left)
	}
}

// handleUploadData 处理上传二进制数据帧。
func (a *Agent) handleUploadData(ctx context.Context, wc *wsConn, data []byte) {
	transferID, isLast, payload, err := proto.ParseBinaryFrame(data)
	if err != nil {
		log.Printf("[xfer] 解析二进制帧失败: %v", err)
		return
	}
	progressCb := func(p proto.FileTransferProgress) {
		pctx, pcancel := contextWithTimeout(5 * time.Second)
		defer pcancel()
		_ = wc.writeEnvelope(pctx, proto.TypeFileTransferProgress, "relay", p)
	}
	completeCb := func(c proto.FileTransferComplete) {
		sendCompleteReliably(wc, c)
	}
	// 会话已经不在(超时清扫 / 取消 / 前一段数据已经出了终态):普通数据帧不回——会话可能是在前一段
	// 数据上出的终态,Relay 手里已经有结果;最后一帧到了还不回,Relay 只能把剩下的数据照发、再干等
	// 5 分钟,最后报「校验结果未知」(2026-12-24)。
	if !transfers.ReceiveUploadData(transferID, payload, isLast, progressCb, completeCb) && isLast {
		sendCompleteReliably(wc, proto.FileTransferComplete{
			TransferID: transferID, Success: false, Error: "传输会话已不存在(超时清理或被取消),请重新发起",
		})
	}
}

// handleTransferCancel Relay 的取消信令。
// keep_partial:客户端的数据流断了,不是有人要丢弃这次上传——放掉会话、留下已收到的 .part 续传
// (以前一律走「取消」连 .part 一起删,重传只能从头来)。
func handleTransferCancel(env proto.Envelope) {
	var cancel proto.FileTransferCancel
	if err := env.Decode(&cancel); err != nil {
		return
	}
	if cancel.KeepPartial {
		transfers.Interrupt(cancel.TransferID)
		return
	}
	transfers.Cancel(cancel.TransferID)
}

// 退避参数用 var（非 const），便于测试临时覆盖加速。
var (
	initialBackoff = 1 * time.Second
	maxBackoff     = 30 * time.Second
)

// idempotencySweepLoop 周期清理过期的幂等缓存项。
func idempotencySweepLoop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			idempotencyCache.sweep()
		}
	}
}

// safeCall 包装 handler 调用,防止单个 handler/任务 panic 崩溃整个 Agent 进程(W3)。
func safeCall(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[agent] %s 处理 panic(已恢复): %v\n%s", name, r, debug.Stack())
		}
	}()
	fn()
}
