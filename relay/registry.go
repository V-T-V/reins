package main

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// agentEntry 一个在线 Agent 的全部状态。
type agentEntry struct {
	info         proto.Register  // 注册信息
	conn         *wsConn         // 主(控制)WS 连接
	tenant       string          // 2026 租户加固:注册凭据绑定的租户(服务端归属,Tags 不参与鉴权)
	lastBeat     time.Time       // 最近一次心跳时间
	lastSeq      int64           // 最近心跳序号
	registeredAt time.Time       // 注册时间
	xferStats    proto.Heartbeat // V1:最近一次心跳携带的传输计数器
	inFlight     atomic.Int64    // H2:在途任务数(dispatch+1/终态·回退-1)
	loadCPU      float64         // XL6:最近 monitor 采样的 CPU 使用率(%)
	loadMem      float64         // XL6:最近 monitor 采样的内存使用率(%)
	loadSeen     time.Time       // XL6:负载采样时刻(SelectBestAgent 按 TTL 判新鲜)
	// Phase2 数据面分离:额外 N 条数据 WS 连接(只跑文件传输二进制帧,
	// 心跳/任务留主连接——根治传输挤死心跳 + 单 TCP 吞吐天花板)。
	dataMu    sync.Mutex
	dataConns []*wsConn
	dataNext  atomic.Int64 // 轮转游标
}

// Registry 维护在线 Agent 注册表。
//
// 线程安全:所有方法内部加锁。Relay 的所有组件(WS handler、REST handler、SSE 推送器)
// 都通过 Registry 读写 Agent 状态。
//
// D1 优化:capabilityCache 缓存 Agent 能力(避免 Supports() 每次遍历)。
type Registry struct {
	mu              sync.RWMutex
	agents          map[string]*agentEntry     // agentID → entry
	capabilityCache map[string]map[string]bool // agentID → {taskType: true}(D1 缓存)
}

func NewRegistry() *Registry {
	return &Registry{
		agents:          make(map[string]*agentEntry),
		capabilityCache: make(map[string]map[string]bool),
	}
}

// Register 登记一个 Agent 上线。若已存在则覆盖(重连场景)。
// D1:注册时更新 capabilityCache。
// 2026 租户加固:归属取 conn.tenant(注册连接凭据绑定的租户)——
// nil conn(测试 mock)归属为空,与「无租户 Agent 仅 admin 可见」语义一致。
func (r *Registry) Register(info proto.Register, conn *wsConn) (wasOnline bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, wasOnline = r.agents[info.AgentID]
	tenant := ""
	if conn != nil {
		tenant = conn.tenant
	}
	// 第五轮第三十三批:能力清单排好序再存(新切片,不动调用方的)。Agent 报上来的先后是它那边 map 的遍历序,
	// 每次连接都不一样——GET /api/agents 的 capabilities 跟着变,`agent list` 的 CAPS 一列每次都在跳。
	info.Capabilities = sortedCapabilities(info.Capabilities)
	r.agents[info.AgentID] = &agentEntry{
		info:         info,
		conn:         conn,
		tenant:       tenant,
		lastBeat:     time.Now(),
		registeredAt: time.Now(),
	}
	// D1:更新能力缓存(O(1) 查找替代 O(N) 遍历)
	caps := make(map[string]bool, len(info.Capabilities))
	for _, c := range info.Capabilities {
		caps[c] = true
	}
	r.capabilityCache[info.AgentID] = caps
	return wasOnline
}

// SetAgentTenant 以归属绑定覆盖注册表条目的租户(全局 admin 的连接注册一个租户 Agent 的 ID 时:
// 条目租户若取连接租户,该租户就会被锁在自己的 Agent 之外)。
func (r *Registry) SetAgentTenant(agentID, tenant string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.agents[agentID]; ok {
		e.tenant = tenant
	}
}

// Unregister 移除一个 Agent。仅当 conn 匹配时才移除（防止新连接被旧连接的断开事件误删）。
func (r *Registry) Unregister(agentID string, conn *wsConn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.agents[agentID]
	if !ok || e.conn != conn {
		return false
	}
	delete(r.agents, agentID)
	delete(r.capabilityCache, agentID) // D1:清理缓存
	e.dataMu.Lock()
	e.dataConns = nil // Phase2:主连接断开,数据面一并作废
	e.dataMu.Unlock()
	return true
}

// Hostname Agent 注册上来的主机名;不在线返回空串(2026-12-27 第五轮第四十三批:离线通知里要带它——
// 得在 Unregister 之前取,注销之后注册表里就没有了)。
func (r *Registry) Hostname(agentID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e, ok := r.agents[agentID]; ok {
		return e.info.Hostname
	}
	return ""
}

// --- Phase2 数据面连接池 ---

// BindDataConn 绑定一条数据面连接(Agent 主连接须在线)。index 仅诊断。
func (r *Registry) BindDataConn(agentID string, index int, wc *wsConn) bool {
	r.mu.Lock()
	e, ok := r.agents[agentID]
	r.mu.Unlock()
	if !ok {
		return false
	}
	e.dataMu.Lock()
	defer e.dataMu.Unlock()
	e.dataConns = append(e.dataConns, wc)
	return true
}

// UnbindDataConn 按连接指针移除一条数据面连接(该连接断开时调用)。
func (r *Registry) UnbindDataConn(agentID string, wc *wsConn) {
	r.mu.RLock()
	e, ok := r.agents[agentID]
	r.mu.RUnlock()
	if !ok {
		return
	}
	e.dataMu.Lock()
	defer e.dataMu.Unlock()
	for i, c := range e.dataConns {
		if c == wc {
			e.dataConns = append(e.dataConns[:i], e.dataConns[i+1:]...)
			return
		}
	}
}

// DataConnFor 按 key(transferID)稳定取一条数据面连接。
// 同一传输的帧恒落同一条连接——单传输独占一条 TCP 保证字节流顺序
// (逐帧轮转会乱序落盘,E2E SHA 对拍逮住);跨传输天然分散,分片并发
// (N 个 transferID)即 N 条 TCP 并行。池空返回 nil(回落主连接)。
func (r *Registry) DataConnFor(agentID, key string) *wsConn {
	r.mu.RLock()
	e, ok := r.agents[agentID]
	r.mu.RUnlock()
	if !ok {
		return nil
	}
	e.dataMu.Lock()
	defer e.dataMu.Unlock()
	n := len(e.dataConns)
	if n == 0 {
		return nil
	}
	return e.dataConns[int(fnv32(key))%n]
}

// fnv32 FNV-1a 32 位(稳定散列,跨进程一致——双侧同款绑定)。
func fnv32(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// DataConnCount 数据面连接数(诊断/测试用)。
func (r *Registry) DataConnCount(agentID string) int {
	r.mu.RLock()
	e, ok := r.agents[agentID]
	r.mu.RUnlock()
	if !ok {
		return 0
	}
	e.dataMu.Lock()
	defer e.dataMu.Unlock()
	return len(e.dataConns)
}

// Touch 更新心跳时间与序号。
func (r *Registry) Touch(agentID string, seq int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.agents[agentID]
	if !ok {
		return false
	}
	e.lastBeat = time.Now()
	e.lastSeq = seq
	return true
}

// TouchWithStats 更新心跳 + 存储传输计数器(V1:Agent 心跳上报的 per-agent 画像)。
func (r *Registry) TouchWithStats(hb proto.Heartbeat) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.agents[hb.AgentID]
	if !ok {
		return false
	}
	e.lastBeat = time.Now()
	e.lastSeq = hb.Seq
	e.xferStats = hb // 存完整心跳(含 ub/db/uc/dc/fc)
	return true
}

// XferStatsOf 返回指定 Agent 的传输计数器快照(V1:/api/agents 输出用)。
func (r *Registry) XferStatsOf(agentID string) (proto.Heartbeat, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.agents[agentID]
	if !ok {
		return proto.Heartbeat{}, false
	}
	return e.xferStats, true
}

// Conn 取 Agent 的连接（用于转发任务）。不存在返回 nil。
func (r *Registry) Conn(agentID string) *wsConn {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e, ok := r.agents[agentID]; ok {
		return e.conn
	}
	return nil
}

// sortedCapabilities 返回按名字升序的副本(nil 原样返回)。
func sortedCapabilities(caps []string) []string {
	if caps == nil {
		return nil
	}
	out := slices.Clone(caps)
	slices.Sort(out)
	return out
}

// byAgentID 按 Agent ID 升序比两条注册信息。
func byAgentID(a, b proto.Register) int { return strings.Compare(a.AgentID, b.AgentID) }

// Snapshot 返回所有在线 Agent 的注册信息快照（供控制台列表展示）。
// 顺序:Agent ID 升序(第五轮第三十三批——此前是 map 的遍历序,每次调用都不一样)。
func (r *Registry) Snapshot() []proto.Register {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]proto.Register, 0, len(r.agents))
	for _, e := range r.agents {
		out = append(out, e.info)
	}
	slices.SortFunc(out, byAgentID)
	return out
}

// SnapshotForTenant 返回指定租户可见的 Agent 快照(2026 租户加固)。
// tenant 为空 = admin 视角,返回全量;否则只返回归属相同的 Agent。顺序:Agent ID 升序。
func (r *Registry) SnapshotForTenant(tenant string) []proto.Register {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]proto.Register, 0, len(r.agents))
	for _, e := range r.agents {
		if tenant == "" || e.tenant == tenant {
			out = append(out, e.info)
		}
	}
	slices.SortFunc(out, byAgentID)
	return out
}

// TenantOf 返回 Agent 的服务端绑定租户;Agent 不在线时 ok=false(调用方 fail-closed)。
func (r *Registry) TenantOf(agentID string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e, ok := r.agents[agentID]; ok {
		return e.tenant, true
	}
	return "", false
}

// OnlineSince 返回 Agent 本次注册(上线)的 Unix 毫秒时间戳;不在线返回 0。
// proto.Register 不携带注册时刻(那是 Relay 侧状态),列表端点用此补齐。
func (r *Registry) OnlineSince(agentID string) int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e, ok := r.agents[agentID]; ok {
		return e.registeredAt.UnixMilli()
	}
	return 0
}

// XferAddrsOf 返回 Agent 注册时上报的直连传输地址列表(Phase 1 内网直连)。
// 未开启直连(xfer_listen 未配置)或 Agent 不在线返回 nil。
func (r *Registry) XferAddrsOf(agentID string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e, ok := r.agents[agentID]; ok {
		return e.info.XferAddrs
	}
	return nil
}

// FindByTag 返回带指定标签的在线 Agent ID 列表(C10 批量下发用)。
// tag 格式 "key=value",匹配 Agent 的 Tags。顺序:Agent ID 升序(批量 / 编排的目标清单跟着它)。
func (r *Registry) FindByTag(tag string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for id, e := range r.agents {
		for k, v := range e.info.Tags {
			if k+"="+v == tag {
				out = append(out, id)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// FindByTagForTenant 返回指定租户可见、且带指定标签的在线 Agent 列表(2026 租户加固)。
// tenant 为空 = admin 视角不设限;否则结果只含归属相同的 Agent——
// 批量/DAG 目标解析的租户收口点。顺序:Agent ID 升序。
func (r *Registry) FindByTagForTenant(tag, tenant string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for id, e := range r.agents {
		if tenant != "" && e.tenant != tenant {
			continue
		}
		for k, v := range e.info.Tags {
			if k+"="+v == tag {
				out = append(out, id)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// Capabilities 返回指定 Agent 的能力列表(S3 能力感知路由用)。
func (r *Registry) Capabilities(agentID string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e, ok := r.agents[agentID]; ok {
		return e.info.Capabilities
	}
	return nil
}

// Supports 检查指定 Agent 是否支持给定任务类型。
// D1 优化:用 capabilityCache O(1) 查找,替代 O(N) 遍历 Capabilities slice。
func (r *Registry) Supports(agentID, taskType string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if caps, ok := r.capabilityCache[agentID]; ok {
		return caps[taskType] // O(1) hash 查找
	}
	return false
}

// Sweep 清理超时未心跳的 Agent，返回被清理的 agentID 列表。
// Sweep 清理超时未心跳的 Agent，返回被清理的 agentID 列表。
// 超时阈值建议为心跳间隔的 3 倍（默认心跳 15s → 阈值 45s）。
//
// R4 修复：删除条目时主动关闭底层 WS 连接，驱动 serveAgent 的 Read 循环退出，
// 避免连接泄漏与状态分裂（Registry 已删但 serveAgent 仍在读）。
func (r *Registry) Sweep(timeout time.Duration) []string {
	r.mu.Lock()
	var removed []string
	var connsToClose []*wsConn
	now := time.Now()
	for id, e := range r.agents {
		if now.Sub(e.lastBeat) > timeout {
			delete(r.agents, id)
			removed = append(removed, id)
			connsToClose = append(connsToClose, e.conn)
		}
	}
	r.mu.Unlock()
	// 在锁外关闭连接（close 可能触发对方回调，避免持锁死锁）
	for _, c := range connsToClose {
		c.close(websocket.StatusPolicyViolation, "heartbeat timeout")
	}
	return removed
}

// IncInFlight/DecInFlight/InFlight:在途任务计数(H2,供 SelectBestAgent O(1) 读)。
func (r *Registry) IncInFlight(agentID string) {
	r.mu.RLock()
	e := r.agents[agentID]
	r.mu.RUnlock()
	if e != nil {
		e.inFlight.Add(1)
	}
}
func (r *Registry) DecInFlight(agentID string) {
	r.mu.RLock()
	e := r.agents[agentID]
	r.mu.RUnlock()
	if e == nil {
		return
	}
	// H-3:CAS 下限钳 0(防 cancel后result/重连清零后旧任务 Dec 致负漂移)
	for {
		old := e.inFlight.Load()
		if old <= 0 {
			return
		}
		if e.inFlight.CompareAndSwap(old, old-1) {
			return
		}
	}
}
func (r *Registry) InFlight(agentID string) int64 {
	r.mu.RLock()
	e := r.agents[agentID]
	r.mu.RUnlock()
	if e == nil {
		return 0
	}
	return e.inFlight.Load()
}

// UpdateLoad 记录 Agent 最近一次 monitor 采样的负载(XL6:monitor progress 帧
// 回流时调用,SelectBestAgent 评分用)。cpu/memPct 单位 %。Agent 不在线返回 false。
func (r *Registry) UpdateLoad(agentID string, cpu, memPct float64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.agents[agentID]
	if !ok {
		return false
	}
	e.loadCPU = cpu
	e.loadMem = memPct
	e.loadSeen = time.Now()
	return true
}

// LoadOf 返回 Agent 负载采样快照(XL6)。seen 是采样时刻,调用方按 TTL 判新鲜;
// 无采样(未跑过 monitor)时 ok=false,seen 为零值。
func (r *Registry) LoadOf(agentID string) (cpu, memPct float64, seen time.Time, ok bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.agents[agentID]
	if !ok || e.loadSeen.IsZero() {
		return 0, 0, time.Time{}, false
	}
	return e.loadCPU, e.loadMem, e.loadSeen, true
}
