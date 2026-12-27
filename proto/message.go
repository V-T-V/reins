// Package proto 定义 reins 三组件（Relay / Agent / Console）共享的通信协议。
//
// 所有 WebSocket 与 HTTP 消息都使用统一的 Envelope 信封包装，通过 Type 字段区分种类，
// Payload 为原始 JSON，由收件方按 Type 反序列化为对应结构体。
//
// 消息流向：
//
//	Agent  ──register/heartbeat/task_result/task_progress──►  Relay
//	Agent  ◄──────────────── task_request ──────────────────  Relay
//	Console ──(HTTP POST /api/tasks) task_request────────────►  Relay
//	Console ◄───(SSE) task_result/task_progress/agent_*──────  Relay
package proto

import (
	"encoding/json"
	"strings"
	"time"
)

// 协议版本
const Version = 1

// 消息类型常量。新增类型时务必同步更新 Is* 辅助函数与各组件的分发逻辑。
const (
	// TypeRegister —— Agent→Relay：连接建立后首条消息，登记身份与能力。
	TypeRegister = "register"
	// TypeHeartbeat —— Agent→Relay：周期心跳，维持连接与在线判定。
	TypeHeartbeat = "heartbeat"
	// TypeHeartbeatAck —— Relay→Agent：心跳确认（S7 修复）。
	// 背景:watchdog 以 2×Heartbeat 无收包判定死连接,但 Relay 从不向空闲 Agent 回帧,
	// 导致空闲 Agent 每 30s 被 watchdog 误杀重连(掉线循环,隧道/任务被随机拒绝)。
	// Relay 收到心跳后回此帧,Agent 收到后仅刷新 lastRecv 不做事,保持连接活性。
	TypeHeartbeatAck = "heartbeat_ack"
	// TypeTaskRequest —— Console→Relay→Agent：下发任务。
	TypeTaskRequest = "task_request"
	// TypeTaskResult —— Agent→Relay→Console：任务终态结果。
	TypeTaskResult = "task_result"
	// TypeTaskProgress —— Agent→Relay→Console：长任务流式进度。
	TypeTaskProgress = "task_progress"
	// TypeAgentOnline —— Relay→Console：Agent 上线通知。
	TypeAgentOnline = "agent_online"
	// TypeAgentOffline —— Relay→Console：Agent 离线通知。
	TypeAgentOffline = "agent_offline"
	// TypeTaskAck —— Agent→Relay：任务已接收/已开始执行（可靠性 ACK）。
	TypeTaskAck = "task_ack"
	// TypeTaskCancel —— Console→Relay→Agent：取消正在执行的任务。
	TypeTaskCancel = "task_cancel"
	// TypeTaskNack —— Agent→Relay：任务无法执行（pool 满/连接断），Relay 应回退 pending。
	TypeTaskNack = "task_nack"
	// TypeEnroll —— Agent→Relay：用一次性注册令牌换取客户端证书（mTLS 引导）。
	// 注：enroll 实际走 HTTP POST /api/enroll（非 WS 消息），此常量保留供协议文档一致性。
	TypeEnroll = "enroll"
	// TypeEnrollResp —— Relay→Agent：签发的证书 + CA 证书。
	// 注：实际通过 HTTP 响应体返回（EnrollResp JSON），不走 WS。常量保留供文档引用。
	TypeEnrollResp = "enroll_resp"
	// TypeError —— 任意方→对方：协议级错误（预留，当前未使用，P4 可用于鉴权失败等场景）。
	TypeError = "error"
	// H3 交互式终端消息类型：
	TypeShellOpen   = "shell_open"   // Console→Relay→Agent：开会话
	TypeShellInput  = "shell_input"  // Console→Relay→Agent：发 stdin
	TypeShellOutput = "shell_output" // Agent→Relay→Console：推 stdout/stderr
	TypeShellClose  = "shell_close"  // 双向：关闭会话
	// J1 大文件传输消息类型（控制信令走 JSON，数据走二进制 WS 帧）：
	TypeFileTransferInit     = "file_xfer_init"     // Console→Relay→Agent：发起传输
	TypeFileTransferReady    = "file_xfer_ready"    // Agent→Relay→Console：就绪 + 续传偏移
	TypeFileTransferProgress = "file_xfer_progress" // Agent→Relay→Console：周期进度
	TypeFileTransferComplete = "file_xfer_complete" // Agent→Relay→Console：终态 + SHA256
	TypeFileTransferCancel   = "file_xfer_cancel"   // 双向：取消
	// TypeXferTicket —— Relay→Agent：直连传输票据授权(Phase 1 内网直连)。
	// CLI 向 Relay 请求 POST /api/transfer/direct 后,Relay 生成一次性票据:
	// 明文 secret 只回给 CLI(经 Relay 自身的鉴权通道),SHA256 hash 推给 Agent
	// (经控制 WS 本条消息)。Agent 校验 CLI 直连请求携带的 secret 时比对 hash,
	// 全程不落盘、60s 过期、用后即焚。
	TypeXferTicket = "xfer_ticket"
	// TypeDataConnJoin —— Agent→Relay:数据面连接加入(Phase 2 数据面分离)。
	// Agent 按配置额外建立 N 条 WS 数据连接(与控制连接同端点,?data=<i> 区分),
	// 首条消息发送本类型绑定 AgentID;Relay 回 data_join_ack 后连接进入数据面
	// (只承载文件传输二进制帧,心跳/任务留在控制连接)。旧 Relay 不认识本类型
	// 不回 ack,Agent 超时回落单连接模式——滚动升级零风险。
	TypeDataConnJoin = "data_join"
	// TypeDataConnAck —— Relay→Agent:数据面连接加入确认。
	TypeDataConnAck = "data_join_ack"
)

// 任务类型常量，与 TaskRequest.Type 取值对应。
const (
	TaskPowerShell = "powershell" // 执行 PowerShell 命令
	TaskScript     = "script"     // 执行下发的 .ps1/.bat 脚本
	TaskFile       = "file"       // 文件上传/下载
	TaskScreenshot = "screenshot" // 窗口/全屏截图
	TaskBrowse     = "browse"     // headless 浏览器自动化
	TaskGUIClick   = "guiclick"   // 视觉驱动的桌面 GUI 点击
	TaskUpdate     = "update"     // Agent 自更新(替换二进制 + 重启)
	TaskPower      = "power"      // 电源操作(关机/重启/休眠)
	TaskMonitor    = "monitor"    // 流式系统监测(top/htop)
)

// ValidTaskTypes 已知任务类型集合（用于 Relay 侧 type 校验，防透传未知类型）。
var ValidTaskTypes = map[string]bool{
	TaskPowerShell: true,
	TaskScript:     true,
	TaskFile:       true,
	TaskScreenshot: true,
	TaskBrowse:     true,
	TaskGUIClick:   true,
	TaskUpdate:     true,
	TaskPower:      true,
	TaskMonitor:    true,
}

// IsValidTaskType 判断是否为已知任务类型。
func IsValidTaskType(t string) bool { return ValidTaskTypes[t] }

// 能力标记:出现在 Register.Capabilities 里,但不是任务类型(不对应任何 executor)。
// Agent 上报(agent/connection.go 的 advertisedCaps)与 Relay 注册收敛
// (relay/register_sanitize.go)共用这一份定义:往 Agent 加新标记必须登记在这里,
// 否则会被 Relay 当成未知能力丢掉。
const (
	CapShell      = "shell"       // 交互式终端会话(I1)
	CapXferOffset = "xfer_offset" // 文件分片下载 offset/limit(S4)
	CapUpdateDL   = "update_dl"   // update 任务支持 download_url 模式(Agent 自己 HTTP 拉取)
)

// IsKnownCapability 判断能力名是否已知:任务类型或能力标记。
func IsKnownCapability(c string) bool {
	return ValidTaskTypes[c] || c == CapShell || c == CapXferOffset || c == CapUpdateDL
}

// P0-P2 修复:协议版本校验。
// 当前只支持 v1,未来演进时需放宽或协商。
// 不匹配时调用方应记录/拒绝,防止 v2 载荷被当 v1 解析。
func (e Envelope) IsValidVersion() bool {
	return e.Version == Version
}

// P1-P9 修复:任务状态公开常量(供 CLI/Console 复用,避免硬编码漂移)。
// 与 relay/store.go 的 Status* 保持一致(单向依赖:relay 定义,这里导出给外部)。
const (
	StatusPending      = "pending"
	StatusDispatched   = "dispatched"
	StatusAcknowledged = "acknowledged"
	StatusCompleted    = "completed"
	StatusFailed       = "failed"
	StatusCancelled    = "cancelled"
)

// IsTerminalStatus 判断是否终态(不可变更)。
func IsTerminalStatus(status string) bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCancelled
}

// 默认任务超时（秒）。TaskRequest.Timeout 为 0 时使用此值。
const DefaultTaskTimeout = 60

// Envelope 是所有消息的统一信封。
//
// 设计要点：
//   - Payload 用 json.RawMessage 延迟解码，允许 Relay 仅做路由而不关心具体载荷。
//   - To 为 "*" 时表示广播（仅用于 agent_online/offline 等通知）。
//   - ID 由发送方生成（UUIDv4），ReplyTo 用于结果/进度回填对应请求。
type Envelope struct {
	Version int             `json:"v"`                  // 协议版本，当前 1
	Type    string          `json:"type"`               // 消息类型，取 Type* 常量
	From    string          `json:"from"`               // 发送方 ID（agent-xxx / console-xxx / relay）
	To      string          `json:"to,omitempty"`       // 接收方 ID；"*" 表示广播
	ID      string          `json:"id"`                 // 消息 ID（UUIDv4）
	ReplyTo string          `json:"reply_to,omitempty"` // 对应请求的 ID（结果/进度回填）
	Payload json.RawMessage `json:"payload,omitempty"`  // 按 Type 反序列化
	TS      int64           `json:"ts"`                 // Unix 毫秒时间戳
}

// NewEnvelope 构造一个带默认字段的信封。payload 可为 nil。
func NewEnvelope(typ, from, to string, payload any) (Envelope, error) {
	env := Envelope{
		Version: Version,
		Type:    typ,
		From:    from,
		To:      to,
		ID:      uuidString(),
		TS:      time.Now().UnixMilli(),
	}
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return Envelope{}, err
		}
		env.Payload = raw
	}
	return env, nil
}

// Decode 把信封的 Payload 反序列化到 v。
func (e Envelope) Decode(v any) error {
	if len(e.Payload) == 0 {
		return nil
	}
	return json.Unmarshal(e.Payload, v)
}

// --- Agent 注册与心跳 ---

// Register 由 Agent 在连接建立后发送，登记身份与支持的任务类型。
type Register struct {
	AgentID      string            `json:"agent_id"`       // Agent 唯一 ID
	Hostname     string            `json:"hostname"`       // 主机名
	OS           string            `json:"os"`             // runtime.GOOS/runtime.GOARCH
	Version      string            `json:"version"`        // Agent 二进制版本
	Capabilities []string          `json:"capabilities"`   // 支持的任务类型列表
	Tags         map[string]string `json:"tags,omitempty"` // 业务自定义标签
	// XferAddrs 直连传输监听地址列表(Phase 1 内网直连,如 ["192.168.1.5:7783"])。
	// Agent 配置 xfer_listen 开启直连监听后,枚举本机非回环 IPv4 地址 × 监听端口
	// 填入此处(xfer_advertise 配置可显式覆盖)。空 = 未开启直连,CLI 走中继路径。
	// omitempty 兼容:旧 Agent 不填,Relay/CLI 据此回落。
	XferAddrs []string `json:"xfer_addrs,omitempty"`
}

// Heartbeat 心跳载荷。Seq 为递增序号，用于检测丢包。
// V1 可观测性:可选携带 Agent 传输计数器(全 omitempty,旧版 Agent 不填=不上报,Relay 零兼容成本)。
type Heartbeat struct {
	AgentID string `json:"agent_id"`
	Seq     int64  `json:"seq"`
	// V1:Agent 传输累计计数器(由 transfers.SnapshotStats 填充)
	UploadBytes   int64 `json:"ub,omitempty"` // 累计上传字节
	DownloadBytes int64 `json:"db,omitempty"` // 累计下载字节
	UploadCount   int64 `json:"uc,omitempty"` // 上传次数
	DownloadCount int64 `json:"dc,omitempty"` // 下载次数
	FailedCount   int64 `json:"fc,omitempty"` // 失败次数
}

// --- 任务请求与结果 ---

// TaskRequest 由控制台构造，经 Relay 路由到指定 Agent。
type TaskRequest struct {
	TaskID   string          `json:"task_id"`            // 任务唯一 ID（UUIDv4）
	Type     string          `json:"type"`               // 任务类型，取 Task* 常量
	AgentID  string          `json:"agent_id"`           // 目标 Agent ID
	Payload  json.RawMessage `json:"payload"`            // 按 Type 反序列化
	Timeout  int             `json:"timeout"`            // 秒，0 表示用 DefaultTaskTimeout
	Priority int             `json:"priority,omitempty"` // 0-9，预留
	// IdempotencyKey 幂等键：同一 key 在窗口期内只执行一次（防重投重复执行）。
	// 为空时由 Relay 用 TaskID 兜底。
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// Attempt 第几次投递（Relay 重投时递增，Agent 可据此判断是否重复）。
	Attempt int `json:"attempt,omitempty"`
	// RulesAck 项目规则回执：请求方已读取目标 Agent 上 .reins/rules.md 的证明
	// （rules read 命令输出的 ack 串，本质是规则内容指纹）。Agent 开启
	// rules_gate 门禁时，变更类任务(powershell/script/browse/guiclick/update/power)
	// 必须携带与当前规则一致的 ack 才执行——规则变更后旧 ack 失效，强制重新读取。
	// 设计意图：AI/自动化运维在操作被部署项目前，必须先 `reins rules read`
	// 加载项目定制规则并遵守。门禁默认关闭(向后兼容)，Agent config rules_gate 开启。
	RulesAck string `json:"rules_ack,omitempty"`
}

// TaskResult 任务终态结果。
type TaskResult struct {
	TaskID   string          `json:"task_id"`
	Success  bool            `json:"success"`
	Stdout   string          `json:"stdout,omitempty"`
	Stderr   string          `json:"stderr,omitempty"`
	ExitCode int             `json:"exit_code"`
	Data     json.RawMessage `json:"data,omitempty"` // 结构化结果（截图 base64、元素坐标等）
	Duration int             `json:"duration_ms"`
	Error    string          `json:"error,omitempty"`
	// 2026-12-27 第五轮第四十一批:stdout / stderr 因超过上限被截断(保留开头部分,末尾有一行说明);
	// 放不下整帧的结构化数据(data)被放弃时也置位。StdoutBytes / StderrBytes 是截断前的完整字节数——只在被截时带。
	Truncated   bool  `json:"truncated,omitempty"`
	StdoutBytes int64 `json:"stdout_bytes,omitempty"`
	StderrBytes int64 `json:"stderr_bytes,omitempty"`
}

// TaskProgress 长任务的流式进度。
type TaskProgress struct {
	TaskID  string `json:"task_id"`
	Step    string `json:"step"`    // 当前步骤标识
	Message string `json:"message"` // 人类可读描述;Step == StepStdout 时是 stdout 的一块原样字节
	Percent int    `json:"percent"` // 0-100
}

// StepStdout TaskProgress.Step 的约定值:实时输出。powershell / script 任务的 stdout 分块外送,
// Message 是原样字节(含换行、可能切在行中间,Percent 恒为 0),不是人类可读的进度文案。
// 执行器产生(executors)、Agent 原样上报、Relay 原样转发、CLI 原样打印。
const StepStdout = "stdout"

// --- 各任务类型的 Payload ---

// PowerShellTask 执行内联 PowerShell 命令。
type PowerShellTask struct {
	Command         string `json:"command"`                    // PowerShell 命令文本
	ExecutionPolicy string `json:"execution_policy,omitempty"` // 默认 Bypass
}

// ScriptTask 执行下发的脚本文件。
type ScriptTask struct {
	Lang    string `json:"lang"`    // "ps1" 或 "bat"
	Content string `json:"content"` // 脚本文本（含中文需 UTF-8 BOM，Agent 负责）
}

// FileTask 文件上传/下载。
type FileTask struct {
	Op         string `json:"op"`          // "upload"（写文件）或 "download"（读文件）
	Path       string `json:"path"`        // 目标机绝对路径
	ContentB64 string `json:"content_b64"` // upload 时为 base64 编码的文件内容
	// H1 分块传输（突破 10MB 限制）：
	// chunk_upload: 按 ChunkIndex 写临时分片，TotalChunks 到齐后合并到 Path
	// chunk_download: 按 ChunkIndex 读取对应分块返回
	ChunkIndex  int    `json:"chunk_index,omitempty"`  // 当前分块序号（从 0 开始）
	TotalChunks int    `json:"total_chunks,omitempty"` // 总分块数
	UploadID    string `json:"upload_id,omitempty"`    // 分块会话 ID（同一文件的分块共享）
	// rules: 读取项目规则文件(.reins/rules.md)——Path 指定项目目录时读
	// <Path>/.reins/rules.md；Path 为空时在允许根目录内自动发现(深度受限)。
	// 返回 Data: {files:[{path,bytes,sha256_16,content}], ack:"<组合指纹>"}。
	// 供 `reins rules read` 使用；内容随 Data 返回(base64 明文,非 ContentB64)。
}

// ScreenshotTask 截图任务。
type ScreenshotTask struct {
	Target   string `json:"target,omitempty"`   // 进程名或窗口标题（模糊匹配），空则全屏
	Hwnd     int64  `json:"hwnd,omitempty"`     // 直接指定窗口句柄（优先级高于 Target）
	Full     bool   `json:"full,omitempty"`     // 强制全屏 CopyFromScreen
	Activate bool   `json:"activate,omitempty"` // 截图前激活窗口到前台
}

// BrowseTask headless 浏览器自动化。
type BrowseTask struct {
	URL     string         `json:"url"`     // 起始 URL
	Actions []BrowseAction `json:"actions"` // 有序动作序列
}
type BrowseAction struct {
	Op    string `json:"op"`              // navigate/click/fill/wait/screenshot/eval
	Value string `json:"value,omitempty"` // 选择器、文本、URL、JS 表达式
	Wait  int    `json:"wait,omitempty"`  // 动作后等待毫秒数
}

// GUIClickTask 视觉驱动的桌面点击。
type GUIClickTask struct {
	Intent   string `json:"intent"`              // 自然语言意图描述（如"点击登录按钮"）
	Target   string `json:"target,omitempty"`    // 目标窗口进程名/标题（限定截图范围）
	MaxSteps int    `json:"max_steps,omitempty"` // 最大交互步数，默认 5
}

// --- 错误 ---

// ErrorPayload 协议级错误载荷。
type ErrorPayload struct {
	Code    string `json:"code"`    // 机器可读错误码
	Message string `json:"message"` // 人类可读描述
}

// --- 可靠性与取消 ---

// TaskAck 任务确认。Agent 收到任务后立即发（status=received），执行完成也可再发（status=completed）。
// Relay 据此判断任务是否抵达 Agent，未收到 ACK 的任务在 Relay 重启后会重新投递。
type TaskAck struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"` // received / completed / failed
}

// TaskCancel 任务取消请求。
type TaskCancel struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason,omitempty"`
}

// TaskNack 任务拒绝（Agent 无法执行）。Relay 收到后应把任务回退 pending。
type TaskNack struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"` // pool_full / connection_lost / unknown
}

// --- mTLS 引导（Enrollment） ---

// Enroll Agent→Relay：用一次性注册令牌换取客户端证书。
type Enroll struct {
	AgentID string `json:"agent_id"` // 申请者自报 Agent ID（Relay 校验令牌绑定）
	Token   string `json:"token"`    // 一次性注册令牌
	CSRPEM  string `json:"csr_pem"`  // PEM 编码的 CSR（CN=agent-id）
}

// EnrollResp Relay→Agent：签发的客户端证书 + CA 证书。
type EnrollResp struct {
	AgentID   string `json:"agent_id"`
	CertPEM   string `json:"cert_pem"`   // 签发给 Agent 的客户端证书（短期）
	CAPEM     string `json:"ca_pem"`     // Relay 的 CA 根证书（Agent 用于校验 Relay）
	ExpiresAt int64  `json:"expires_at"` // 证书过期 Unix 时间戳
	Success   bool   `json:"success"`
	Error     string `json:"error,omitempty"`
}

// --- H3 交互式终端 ---

// ShellOpen 开会话（Console→Relay→Agent）。
type ShellOpen struct {
	SessionID string `json:"session_id"` // 会话 ID（Console 生成）
	Cols      int    `json:"cols,omitempty"`
	Rows      int    `json:"rows,omitempty"`
	Shell     string `json:"shell,omitempty"` // 指定 shell（默认 powershell/cmd/bash）
}

// ShellInput 发送 stdin（Console→Relay→Agent）。
type ShellInput struct {
	SessionID string `json:"session_id"`
	DataB64   string `json:"data_b64"` // base64 编码的 stdin 字节
}

// ShellOutput 推送 stdout/stderr（Agent→Relay→Console）。
type ShellOutput struct {
	SessionID string `json:"session_id"`
	DataB64   string `json:"data_b64"`         // base64 编码的输出字节
	Stream    string `json:"stream,omitempty"` // stdout/stderr
	Exit      bool   `json:"exit,omitempty"`   // 进程退出标记
	ExitCode  int    `json:"exit_code,omitempty"`
}

// ShellClose 关闭会话（双向）。
type ShellClose struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason,omitempty"`
}

// --- J1 大文件传输 ---

// FileTransferInit 发起传输（Console→Relay→Agent）。
type FileTransferInit struct {
	TransferID string `json:"transfer_id"`      // UUID，贯穿全生命周期
	Direction  string `json:"direction"`        // "upload"(Console→Agent) / "download"(Agent→Console)
	Path       string `json:"path"`             // Agent 侧绝对路径
	Size       int64  `json:"size"`             // upload 时已知；download 时 Agent 回填
	SHA256     string `json:"sha256,omitempty"` // upload: Console 预算的摘要；download: Agent 算完回填
	Offset     int64  `json:"offset,omitempty"` // O3:download 分片起始偏移(Agent Seek 到此处开始读),upload 忽略
}

// FileTransferReady Agent 就绪（含续传偏移）。
type FileTransferReady struct {
	TransferID   string `json:"transfer_id"`
	Accepted     bool   `json:"accepted"`
	ResumeOffset int64  `json:"resume_offset"`  // 已落盘字节数，发送方 Seek 到此偏移
	Size         int64  `json:"size,omitempty"` // download 时 Agent 回填
	Reason       string `json:"reason,omitempty"`
	// Refuse 拒绝的种类(Accepted=false 时才有;2026-12-24)。Relay 与 Agent 的直连监听按它定 HTTP
	// 状态码,CLI 按状态码定退出码。以前除了策略拦截,文件不存在 / 路径被占用 / 打开失败也都被
	// 报成「策略拦截」的专用退出码。不带的旧 Agent 按原因里的固定说法认(见 RefusalHTTPStatus)。
	Refuse string `json:"refuse,omitempty"`
}

// 传输被拒绝的种类。
const (
	RefusePolicy   = "policy"    // 路径策略拒绝——终态,换个路径或改策略
	RefuseBusy     = "busy"      // 同一个路径 / ID 上还有别的传输,等一会儿再试
	RefuseNotFound = "not_found" // 要下载的文件不存在
	RefuseIO       = "io"        // Agent 那头打开 / 读写文件失败
	RefuseInvalid  = "invalid"   // 请求本身不对(偏移越界之类)
)

// RefusalHTTPStatus 把拒绝的种类翻成 HTTP 状态码(Relay 的上传 / 下载与 Agent 的直连 begin 共用)。
// 种类是 Agent 自报的字符串,这里只拿它在固定的几张表里挑一个状态码。
// 旧 Agent 不带种类:按原因里的固定说法认;认不出的按 I/O 失败算——只有带「路径策略拒绝」的才是策略拦截。
func RefusalHTTPStatus(refuse, reason string) int {
	switch refuse {
	case RefusePolicy:
		return 403
	case RefuseBusy:
		return 409
	case RefuseNotFound:
		return 404
	case RefuseIO:
		return 500
	case RefuseInvalid:
		return 400
	}
	for _, prefix := range []string{"路径策略拒绝", "该路径正在被另一个传输占用", "传输 ID 已在进行中", "文件不存在"} {
		if strings.HasPrefix(reason, prefix) {
			switch prefix {
			case "路径策略拒绝":
				return 403
			case "文件不存在":
				return 404
			default:
				return 409
			}
		}
	}
	if strings.HasPrefix(reason, "offset ") {
		return 400
	}
	return 500
}

// FileTransferProgress 传输进度。
type FileTransferProgress struct {
	TransferID string `json:"transfer_id"`
	BytesDone  int64  `json:"bytes_done"`
	Total      int64  `json:"total"`
	Percent    int    `json:"percent"`
	SpeedBps   int64  `json:"speed_bps"` // Agent 按 Δbytes/Δt 估算
}

// FileTransferComplete 传输终态。
type FileTransferComplete struct {
	TransferID   string `json:"transfer_id"`
	Success      bool   `json:"success"`
	SHA256Actual string `json:"sha256_actual,omitempty"`
	Bytes        int64  `json:"bytes"`
	Error        string `json:"error,omitempty"`
}

// FileTransferCancel 取消传输。
type FileTransferCancel struct {
	TransferID string `json:"transfer_id"`
	Reason     string `json:"reason,omitempty"`
	// KeepPartial:客户端的数据流断了,不是有人要丢弃这次上传——Agent 放掉会话、留下已收到的
	// .part 给续传(2026-12-24)。不认这个字段的旧 Agent 照旧删 .part。
	KeepPartial bool `json:"keep_partial,omitempty"`
}

// --- Phase 1 内网直连传输票据 ---

// XferTicketGrant Relay→Agent 的一次性直连传输授权(经控制 WS 推送)。
//
// 信任模型:CLI 已通过 Relay 鉴权(RBAC/token),Relay 代它向 Agent 授权:
//   - SecretHash = SHA256(secret) 的 hex。明文 secret 只经 Relay 的 HTTP 响应
//     回给 CLI,绝不进本消息(Agent 被攻破也造不出合法 secret,只能验证)
//   - Path/Direction 绑定:票据只能用于该路径 + 该方向(Path 为分片上传的
//     基路径时,Agent 接受 <Path>.ftpartNNNN 前缀匹配)
//   - ExpiryUnix 过期即废(默认签发后 60s)
//   - 一次性:Agent 校验成功即删除,重放第二次拒绝
type XferTicketGrant struct {
	TicketID   string `json:"ticket_id"`   // 票据 ID(UUID)
	SecretHash string `json:"secret_hash"` // SHA256(secret) hex,Agent 侧比对用
	Path       string `json:"path"`        // 绑定的目标路径(分片模式为基路径)
	Direction  string `json:"direction"`   // "upload" / "download"
	ExpiryUnix int64  `json:"expiry_unix"` // 过期 Unix 秒
}

// --- Phase 2 数据面分离 ---

// DataConnJoin Agent→Relay:数据面连接绑定请求(连接首条消息)。
type DataConnJoin struct {
	AgentID string `json:"agent_id"` // 绑定的 Agent 身份(须与已注册的主连接一致)
	Index   int    `json:"index"`    // 连接序号(0..N-1,仅诊断用)
}

// DataConnAck Relay→Agent:数据面连接绑定确认。
type DataConnAck struct {
	AgentID string `json:"agent_id"`
	Index   int    `json:"index"`
}

// --- 辅助 ---

// uuidString 生成 UUIDv4 字符串。通过 google/uuid 实现。
func uuidString() string {
	return uuidNewString()
}
