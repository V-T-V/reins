package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/V-T-V/reins/internal/httpbody"
	"github.com/V-T-V/reins/proto"
)

// --- J2 大文件传输 stream-through ---

// normalizeSHA256 校验并归一化请求里的 sha256 参数:空串原样返回(不带摘要的上传仍允许),
// 其余必须是 64 位十六进制(大小写均可),返回小写。
func normalizeSHA256(s string) (string, bool) {
	if s == "" {
		return "", true
	}
	if len(s) != 64 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if !hexDigit(s[i]) {
			return "", false
		}
	}
	return strings.ToLower(s), true
}

func hexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// xferReadyTimeout 传输(上传 / 下载)等 Agent 回 ready 的上限;测试里调短。
// 慢 Agent 初始化、已满快路径算整文件哈希都算在这 30 秒里。
var xferReadyTimeout = 30 * time.Second //nolint:gochecknoglobals // 测试要调短

// xferTransferTimeout 一次中继传输(上传 / 下载)从头到尾的上限;测试里调短。
var xferTransferTimeout = 30 * time.Minute //nolint:gochecknoglobals // 测试要调短

// tellAgentToStopXfer Relay 放弃一次传输时让 Agent 一起收尾(2026-12-25)。会话在 Agent 回 ready 之前就建好了、
// 占着目标路径:Relay 这头只回错误就走了,那头的会话一直占到空闲清扫(2 分钟),期间同一个文件重传被
// 「路径被占用」拒绝;下载的话 Agent 回了 ready 就开始往外发,整个文件白发。
// Agent 的读循环按顺序处理信令:取消排在 init 后面,一定在建会话之后被处理——哪怕取消发出时 init 还没处理完。
// keep_partial:收到的部分是完整文件的前缀,Agent 留着它续传;false 走「取消」,上传连 .part 一起删。
func tellAgentToStopXfer(conn *wsConn, agentID, transferID, reason string, keepPartial bool) {
	cancelEnv, err := proto.NewEnvelope(proto.TypeFileTransferCancel, "relay", agentID,
		proto.FileTransferCancel{TransferID: transferID, Reason: reason, KeepPartial: keepPartial})
	if err != nil {
		return
	}
	// 不能拿请求的 ctx 写:连接断了它已经取消,多半写不出去(实测 30 次里丢 13 次)
	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer notifyCancel()
	conn.writeJSON(notifyCtx, cancelEnv)
}

// uploadDrainMaxBytes / uploadDrainTimeout 上传还没读完请求体就要回错误时,替客户端把剩下的请求体读掉的预算
// (见 drainUploadBody);没通过鉴权的请求只给 uploadDrainAnonBytes / uploadDrainAnonTimeout。
var (
	uploadDrainMaxBytes    int64         = 64 << 20
	uploadDrainTimeout     time.Duration = 30 * time.Second
	uploadDrainAnonBytes   int64         = 1 << 20
	uploadDrainAnonTimeout time.Duration = 5 * time.Second
)

// uploadStatusWriter 记下处理函数写的第一个状态码,以及这次拒绝是不是发生在鉴权 / 归属校验(authDenied)。
type uploadStatusWriter struct {
	http.ResponseWriter
	status     int
	authDenied bool
}

func (u *uploadStatusWriter) WriteHeader(code int) {
	if u.status == 0 {
		u.status = code
	}
	u.ResponseWriter.WriteHeader(code)
}

func (u *uploadStatusWriter) Write(p []byte) (int, error) {
	if u.status == 0 {
		u.status = http.StatusOK
	}
	return u.ResponseWriter.Write(p)
}

// Flush / Unwrap:让 http.ResponseController 与 Flusher 能穿到真正的 ResponseWriter(读超时要设在连接上)。
func (u *uploadStatusWriter) Flush() {
	if f, ok := u.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (u *uploadStatusWriter) Unwrap() http.ResponseWriter { return u.ResponseWriter }

// markUploadAuthDenied 记一笔:这次拒绝发生在鉴权 / 归属校验(没到 Agent)——后面的替读只给小预算。
func markUploadAuthDenied(w http.ResponseWriter) {
	if uw, ok := w.(*uploadStatusWriter); ok {
		uw.authDenied = true
	}
}

// handleTransferUpload POST /api/transfer/upload:外层只管一件事——应答是错误(≥ 400)而请求体还没读完时,
// 把剩下的请求体读掉再返回(第五轮第三十八批)。原因见 drainUploadBody;上传本身在 handleTransferUploadInner。
func (r *Relay) handleTransferUpload(w http.ResponseWriter, req *http.Request) {
	body := httpbody.Track(req.Body)
	req.Body = body
	w2 := &uploadStatusWriter{ResponseWriter: w}
	r.handleTransferUploadInner(w2, req)
	if w2.status < http.StatusBadRequest || body.Done() || req.ContentLength == 0 {
		return
	}
	maxBytes, timeout := uploadDrainMaxBytes, uploadDrainTimeout
	if w2.authDenied {
		// 没通过鉴权的请求少花点:只为让对方读到「鉴权失败」
		maxBytes, timeout = uploadDrainAnonBytes, uploadDrainAnonTimeout
	}
	drainUploadBody(w2, body, maxBytes, timeout)
}

// drainUploadBody 替客户端把还没读的请求体读掉(有字节 / 时间预算),读到的内容丢掉。
//
// 上传还没读完请求体就要回错误(入口的 4xx / 5xx、Agent 回 ready 不接受、转发到一半 Agent 掉了)时不读的话:
// net/http 在处理函数返回之后最多只替它读 256 KB,多出来的还在路上时连接被带 RST 关掉——浏览器里的 XHR / fetch
// 只看到「网络错误」,读不到这里给的状态码和原因(真机:300 KB 的文件、目标目录不存在,Chromium 里是
// net::ERR_CONNECTION_RESET;curl 拿得到 500 的 JSON)。错误应答还在缓冲里,读完了才发出去:客户端先发完、再读到它。
// 预算用完(字节数 / 时间)或客户端断开就停:这一段只为对方读得到应答,不值得无限等。
//
// 时间预算到了之后读超时不清掉(2026-12-28 第五轮第四十五批):处理函数返回之后 net/http 还会替它把剩下的请求体读掉
// (不足 256 KiB 的那部分,同样没有自己的超时)——读超时还在,它一读就超时、把连接关掉,应答才发得出去。
// 此前这里清回 0:请求体发一半停住的客户端(凭据不对的上传)连 401 都一直收不到(时间预算等于没有)。
// 读完了(EOF)的时候 net/http 自己会清掉读超时,连接照常复用。
func drainUploadBody(w http.ResponseWriter, body *httpbody.Body, maxBytes int64, timeout time.Duration) {
	if timeout > 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
	}
	buf := Get256K()
	defer Put256K(buf)
	left := maxBytes
	for left > 0 {
		chunk := buf
		if int64(len(chunk)) > left {
			chunk = buf[:left]
		}
		n, err := body.Read(chunk)
		left -= int64(n)
		if err != nil {
			return // EOF:读完了;别的错:超时 / 客户端走了
		}
	}
}

// handleTransferUploadInner 上传：Console HTTP body → Relay 转发 init → Agent ready → 二进制帧流。
//
// Console 用 multipart 或 raw body 上传文件。Relay 做 stream-through：
// 1. 发 file_xfer_init 给 Agent
// 2. 等 Agent ready（含续传偏移）
// 3. 读 HTTP body 分块转二进制 WS 帧发给 Agent
// 4. Agent 收完算 SHA256 + 回 complete
// Relay 不落盘，仅 256KB 缓冲转发。
func (r *Relay) handleTransferUploadInner(w http.ResponseWriter, req *http.Request) {
	xferStart := time.Now() // Q4:传输耗时日志
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		markUploadAuthDenied(w)
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	agentID := req.URL.Query().Get("agent_id")
	path := req.URL.Query().Get("path")
	transferID := req.URL.Query().Get("transfer_id")
	if agentID == "" || path == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 和 path 不能为空")))
		return
	}
	// 2026 租户加固:上传是写动作——目标 Agent 归属校验
	if !r.requireAgentAccess(w, id, agentID) {
		markUploadAuthDenied(w)
		return
	}
	// 摘要会原样进 Agent 的上传 init 并参与完成比对:非 64 位十六进制在这里就拒绝
	// (畸形值走到 Agent 才在失败日志的定长切片上出问题)。大写归一成小写——Agent 比对区分大小写。
	sha256sum, ok := normalizeSHA256(req.URL.Query().Get("sha256"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("sha256 必须是 64 位十六进制")))
		return
	}
	// 调用方没给 transfer_id:纳秒戳(uniqueNano)。此前是裸 time.Now——Windows 上同时发起的两次上传会拿到
	// 同一个 ID,Relay 与 Agent 都按它登记通道 / 落盘分片,两次上传的分片混进同一个文件
	if transferID == "" {
		transferID = "xfer-" + fmt.Sprint(uniqueNano())
	}

	conn := r.agents.Conn(agentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", agentID)))
		return
	}

	// 2026-12-23:先占住 transfer_id——已在进行中(同一个 ID 的上传 / 下载 / 隧道还没结束)回 409。
	// 此前按 ID 无条件登记:后到的请求顶掉先到的通道,任一方退出时还把对方的通道一并删掉。
	if !conn.xferBegin(transferID) {
		writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("transfer_id %s 已在进行中", transferID)))
		return
	}
	// 1. 注册 ready + complete channel（A4/A5 修复）
	readyCh := conn.registerReadyChannel(transferID)
	completeCh := conn.registerCompleteChannel(transferID)
	defer conn.unregisterXferChannels(transferID)

	// 2. 发 init
	// FT 修复:大文件经 nginx 反代时,Content-Length 可能不可靠或 -1(chunked)。
	// 优先用 query 参数 size(CLI 显式传),其次用 ContentLength。
	fileSize := req.ContentLength
	if sizeStr := req.URL.Query().Get("size"); sizeStr != "" {
		if parsed, err := strconv.ParseInt(sizeStr, 10, 64); err == nil && parsed > 0 {
			fileSize = parsed
		}
	}
	init := proto.FileTransferInit{
		TransferID: transferID,
		Direction:  "upload",
		Path:       path,
		Size:       fileSize,
		SHA256:     sha256sum,
	}
	initEnv, _ := proto.NewEnvelope(proto.TypeFileTransferInit, "relay", agentID, init)
	ctx, cancel := context.WithTimeout(req.Context(), xferTransferTimeout)
	defer cancel()
	if err := conn.writeJSON(ctx, initEnv); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("发送 init 失败: %w", err)))
		return
	}

	// A4 修复:等 Agent ready(检查路径校验是否通过 + 获取续传偏移)
	// P1-P10 修复:加 case <-ctx.Done() 让客户端断开及时取消
	select {
	case ready, ok := <-readyCh:
		if !ok || ready == nil {
			// Agent 在回 ready 之前断线:等待通道被关闭(2026-12-23 起回 502;此前对着空指针取字段 panic,
			// 被 net/http 接住、连接直接被掐断,客户端只拿到 EOF)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 断开等待 ready")))
			return
		}
		if !ready.Accepted {
			// 状态码按拒绝的种类来(2026-12-24):只有策略拦截才是 403——CLI 把 403 当成「策略拦截」的终态退出码。
			writeJSON(w, proto.RefusalHTTPStatus(ready.Refuse, ready.Reason), errMap(fmt.Errorf("agent 拒绝: %s", ready.Reason)))
			return
		}
		// A6 修复:续传偏移——丢弃 HTTP body 前 N 字节
		if ready.ResumeOffset > 0 {
			if _, err := io.CopyN(io.Discard, req.Body, ready.ResumeOffset); err != nil {
				// 请求体比续传偏移短,或者跳到一半客户端的流断了(这一段客户端在满速上传,断线概率与正式传一样)。
				// 这一次没往 Agent 的半成品里写过:已有的 .part 原样留着(keep_partial)。
				log.Printf("[xfer] 续传 %s: 跳过前 %d 字节时请求体断了: %v", transferID, ready.ResumeOffset, err)
				tellAgentToStopXfer(conn, agentID, transferID, "resume skip failed: "+err.Error(), true)
				writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("续传 seek 失败: %w", err)))
				return
			}
			log.Printf("[xfer] 续传 %s: 跳过 %d 字节", transferID, ready.ResumeOffset)
		}
	case <-time.After(xferReadyTimeout): // S5:10s→30s,慢 Agent 初始化/已满快路径算 hash
		// Agent 迟早回 ready、建起会话(比如已满快路径的哈希还在算):得有人让它收掉
		tellAgentToStopXfer(conn, agentID, transferID, "relay stopped waiting for ready", true)
		writeJSON(w, http.StatusGatewayTimeout, errMap(fmt.Errorf("等待 Agent ready 超时")))
		return
	case <-ctx.Done():
		tellAgentToStopXfer(conn, agentID, transferID, "client left before ready", true)
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("客户端断开等待 ready")))
		return
	}

	// 3. stream-through:读 HTTP body → 二进制 WS 帧
	// P1-#7 修复:只有 Read 返回 io.EOF(正常结束)才发 isLast;
	// 其它错误(客户端断开/超时)不发 isLast,避免 Agent 把截断的文件当完整文件校验。
	buf := Get256K()
	defer Put256K(buf)
	totalSent := int64(0)
	aborted := false
	// Phase2:帧写入走数据面连接池轮转(池空回落主连接)——单 TCP 吞吐天花板
	// 与"传输挤死心跳"一并解决;isLast/cancel 等控制帧仍走主连接。
	writeFrame := func(frame []byte) error {
		if dc := r.agents.DataConnFor(agentID, transferID); dc != nil {
			metrics.IncXfer("dataconn_frames", 1) // D:数据面分流量观测
			return dc.writeBinaryData(ctx, frame)
		}
		return conn.writeBinaryData(ctx, frame)
	}
	for {
		n, readErr := req.Body.Read(buf)
		if n > 0 {
			frame := proto.BuildBinaryFrame(transferID, false, buf[:n])
			if err := writeFrame(frame); err != nil {
				// 数据帧送不到 Agent 了(数据面连接断了 / 这次传输的总超时到了):会话开着等后面的数据——
				// 让它收尾。已经写过去的都是这个文件的前缀,留着续传。
				tellAgentToStopXfer(conn, agentID, transferID, "relay could not forward the data: "+err.Error(), true)
				writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("WS写失败: %w", err)))
				return
			}
			totalSent += int64(n)
		}
		if readErr != nil {
			if readErr != io.EOF {
				// 客户端中断或读错误:不发 isLast,通知 Agent 停下。
				aborted = true
				log.Printf("[xfer] 上传中断 %s: 已发 %d bytes, 错误: %v", transferID, totalSent, readErr)
				metrics.IncXfer("upload_fail", 1)
				if r.audit != nil {
					// 已经写到 Agent 上的字节留在 .part 里等续传——单独记一笔,不混进上传成功的记录
					r.audit.Log(AuditEntry{Event: "file_upload_aborted", AgentID: agentID, Operator: id.auditLabel(), Tenant: id.Tenant,
						Detail: fmt.Sprintf("%s aborted after %d bytes", transferID, totalSent)})
				}
				// keep_partial:收到的部分是完整文件的前缀,Agent 留着它续传(以前走「取消」,连 .part 一起删)。
				// 取消信令拿单独的短 ctx 写,理由见 tellAgentToStopXfer。
				tellAgentToStopXfer(conn, agentID, transferID, "client aborted: "+readErr.Error(), true)
			}
			break
		}
	}
	if !aborted {
		// 正常结束:发 isLast 帧——必须与数据帧同路(writeFrame 同 transferID
		// 恒绑同一条连接):走主连接会与数据连接上的尾帧赛跑,isLast 先到
		// 致 Agent 对不完整数据算 hash(SHA 不匹配,E2E 并行上传逮住)
		frame := proto.BuildBinaryFrame(transferID, true, nil)
		// H-5:isLast 写错检查(原 ignoring 让 Agent 悬挂→Relay 卡 completeCh 至 30 分钟)
		if wErr := writeFrame(frame); wErr != nil {
			// isLast 没送到:Agent 不知道已经传完,会话开着等后面的数据——同上,让它收尾(半成品是完整的前缀)
			tellAgentToStopXfer(conn, agentID, transferID, "relay could not deliver the last frame: "+wErr.Error(), true)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("isLast 帧写失败: %w", wErr)))
			return
		}
	} else {
		// 中断:不等 complete,直接返回错误
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("上传中断: 已传 %d bytes", totalSent)))
		return
	}

	// A5 修复:等 Agent 完成校验后再返回(而非发完就 200)
	// P1-P10:加 ctx.Done() 让客户端断开及时取消
	select {
	case complete, ok := <-completeCh:
		if !ok || complete == nil {
			// Agent 在回校验结果之前断线:等待通道被关闭(2026-12-23 起回 502;此前对着空指针取字段 panic,
			// 被 net/http 接住、连接直接被掐断,客户端只拿到 EOF——数据已经全部发出,写没写成功无从得知)
			log.Printf("[xfer] 上传后 Agent 断线 %s agent=%s: 已发 %d bytes,没有收到校验结果", transferID, agentID, totalSent)
			metrics.IncXfer("upload_fail", 1)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 断开等待校验结果: 已发 %d bytes,是否写入成功未知", totalSent)))
			return
		}
		elapsed := time.Since(xferStart) // Q4:传输耗时
		if complete.Success {
			rate := float64(complete.Bytes) / 1024 / 1024 / elapsed.Seconds()
			log.Printf("[xfer] 上传完成 %s agent=%s: %d bytes %.2f MB/s %s sha=%s",
				transferID, agentID, complete.Bytes, rate, elapsed.Truncate(time.Millisecond), truncate(complete.SHA256Actual, 16))
			// M1:文件传输指标埋点(成功次数 + 字节)
			metrics.IncXfer("upload_success", 1)
			metrics.IncXfer("upload_bytes", complete.Bytes)
			if r.audit != nil {
				r.audit.Log(AuditEntry{Event: "file_upload", AgentID: agentID, Operator: id.auditLabel(), Detail: fmt.Sprintf("%s %d bytes sha=%s", transferID, complete.Bytes, complete.SHA256Actual), Tenant: id.Tenant})
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"transfer_id": transferID,
				"bytes":       complete.Bytes,
				"sha256":      complete.SHA256Actual,
				"status":      "uploaded",
			})
		} else {
			log.Printf("[xfer] 上传失败 %s agent=%s %s: %s", transferID, agentID, elapsed.Truncate(time.Millisecond), complete.Error)
			metrics.IncXfer("upload_fail", 1) // M1:失败计数
			writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("agent 校验失败: %s", complete.Error)))
		}
	case <-ctx.Done():
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("客户端断开等待校验完成")))
	case <-time.After(5 * time.Minute):
		// 超时:已发送但 Agent 校验未完成
		writeJSON(w, http.StatusAccepted, map[string]any{
			"transfer_id": transferID,
			"bytes":       totalSent,
			"status":      "uploaded_pending_verification",
		})
	}
}

// handleTransferDownload 下载：Agent 读文件 → 二进制帧 → Relay → Console HTTP response。
func (r *Relay) handleTransferDownload(w http.ResponseWriter, req *http.Request) {
	xferStart := time.Now() // Q4:传输耗时
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	agentID := req.URL.Query().Get("agent_id")
	path := req.URL.Query().Get("path")
	transferID := req.URL.Query().Get("transfer_id")
	if agentID == "" || path == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 和 path 不能为空")))
		return
	}
	// 2026 租户加固:下载是读动作——目标 Agent 归属校验(cookie 路径的身份同样生效)
	if !r.requireAgentAccess(w, id, agentID) {
		return
	}
	// 调用方没给 transfer_id:纳秒戳(uniqueNano),理由同上传
	if transferID == "" {
		transferID = "xfer-" + fmt.Sprint(uniqueNano())
	}

	conn := r.agents.Conn(agentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", agentID)))
		return
	}

	// 2026-12-23:先占住 transfer_id——已在进行中回 409(理由同上传)
	if !conn.xferBegin(transferID) {
		writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("transfer_id %s 已在进行中", transferID)))
		return
	}
	// B1/D9 修复：先注册 channel 再发 init，防止 Agent 处理过快时
	// 二进制帧在 channel 就绪前到达被 routeXferData 丢弃。
	ch := conn.registerXferChannel(transferID)
	sess, _ := conn.xferSession(transferID) // 下面的循环要看它的 done(Agent 断线 / 传输被取消)
	readyCh := conn.registerReadyChannel(transferID)
	defer conn.unregisterXferChannels(transferID)

	// 发 init（download 方向）
	init := proto.FileTransferInit{
		TransferID: transferID,
		Direction:  "download",
		Path:       path,
	}
	// O3:分片下载支持。offset > 0 时 Agent Seek 到指定偏移;
	// limit > 0 时只读 limit 字节(Size 字段在分片模式下复用为本次长度)。
	if v := req.URL.Query().Get("offset"); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			init.Offset = parsed
		}
	}
	if v := req.URL.Query().Get("limit"); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			init.Size = parsed
		}
	}
	// S4:能力协商。分片下载(offset>0)需要 Agent 支持 xfer_offset。
	// 旧 Agent 无此能力 → 显式拒绝(而非静默从头读返回错误内容,导致 CLI 死循环重试)。
	if init.Offset > 0 && !r.agents.Supports(agentID, proto.CapXferOffset) {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 不支持分片下载(xfer_offset),请升级 Agent")))
		return
	}
	initEnv, _ := proto.NewEnvelope(proto.TypeFileTransferInit, "relay", agentID, init)
	ctx, cancel := context.WithTimeout(req.Context(), xferTransferTimeout)
	defer cancel()
	if err := conn.writeJSON(ctx, initEnv); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("发送 init 失败: %w", err)))
		return
	}

	// D9 修复：等待 Agent ready（检查文件是否存在、路径策略是否通过）
	// ready 留到 select 之外用:下面的应答头要带它报的文件大小。
	var ready *proto.FileTransferReady
	var readyOK bool
	select {
	case ready, readyOK = <-readyCh:
		if !readyOK || ready == nil {
			// Agent 在回 ready 之前断线:等待通道被关闭(2026-12-23 起回 502;此前对着空指针取字段 panic,
			// 被 net/http 接住、连接直接被掐断,客户端只拿到 EOF)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 断开等待 ready")))
			return
		}
		if !ready.Accepted {
			// 状态码按拒绝的种类来(2026-12-24):只有策略拦截才是 403——CLI 把 403 当成「策略拦截」的终态退出码。
			writeJSON(w, proto.RefusalHTTPStatus(ready.Refuse, ready.Reason), errMap(fmt.Errorf("agent 拒绝: %s", ready.Reason)))
			return
		}
	case <-time.After(xferReadyTimeout): // S5:10s→30s
		// Agent 迟到的 ready 之后跟着的是整个文件:得让它停下(理由见 tellAgentToStopXfer)
		tellAgentToStopXfer(conn, agentID, transferID, "relay stopped waiting for ready", true)
		writeJSON(w, http.StatusGatewayTimeout, errMap(fmt.Errorf("等待 Agent 就绪超时")))
		return
	case <-ctx.Done():
		// 客户端走了就别干等了(2026-12-25;此前要等满上面的超时才收尾)
		tellAgentToStopXfer(conn, agentID, transferID, "client left before ready", true)
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("客户端断开等待 ready")))
		return
	}

	// 整文件下载的应答头带文件大小:客户端据此对长度(2026-12-25)。分片下载(offset / limit)的应答只是文件的
	// 一段,不带。
	if init.Offset == 0 && init.Size == 0 && ready.Size > 0 {
		w.Header().Set("X-Xfer-Size", strconv.FormatInt(ready.Size, 10))
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", filepath.Base(path)))
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	totalWritten := int64(0)
	complete := false // Agent 的 isLast 到了、而且每一笔都写给客户端了
	for {
		var data []byte
		var ok bool
		select {
		case <-ctx.Done():
			goto done
		case data, ok = <-ch:
		case <-sess.done:
			// Agent 断线 / 这次传输被取消:缓冲里还有的就发完(2026-12-23 起;此前不看 done,一律挂到 30 分钟超时)
			select {
			case data, ok = <-ch:
			default:
				goto done
			}
		}
		if !ok {
			goto done // channel 关闭
		}
		if data == nil {
			// isLast 空帧 → EOF（D9 修复：不能忽略 nil，否则永久阻塞）
			complete = true
			goto done
		}
		if len(data) > 0 {
			if _, werr := w.Write(data); werr != nil {
				goto done // 客户端断了:这一笔没写出去,别再往里灌
			}
			if flusher != nil {
				flusher.Flush()
			}
			totalWritten += int64(len(data))
		}
	}
done:
	elapsed := time.Since(xferStart) // Q4:下载耗时日志
	if complete && ctx.Err() == nil {
		// 注:数据交给了内核缓冲就算写出去了——客户端在处理函数返回之后才断开,这里看不到。
		rate := float64(totalWritten) / 1024 / 1024 / elapsed.Seconds()
		if elapsed.Seconds() > 0 && totalWritten > 0 {
			log.Printf("[xfer] 下载完成 %s agent=%s: %d bytes %.2f MB/s %s",
				transferID, agentID, totalWritten, rate, elapsed.Truncate(time.Millisecond))
		}
		// M1:下载指标埋点(传完的才算成功——空文件也是传完)
		metrics.IncXfer("download_success", 1)
		metrics.IncXfer("download_bytes", totalWritten)
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "file_download", AgentID: agentID, Operator: id.auditLabel(), Detail: fmt.Sprintf("%s %d bytes", transferID, totalWritten), Tenant: id.Tenant})
		}
		return
	}

	// 没传完(2026-12-24):客户端中途断了,或者 Agent 那头断了 / 这次传输被取消。
	//   - 让 Agent 停下:以前不发取消,客户端 Ctrl+C 之后 Agent 照样把剩下的整个文件发完;
	//   - 记成失败:以前只要写出过字节就记成功、日志写「下载完成」,审计里和传完的下载分不开;
	//   - 写不出去的那一笔不算字节(以前连它一起加)。
	// 取消信令用单独的短 ctx 写:请求的 ctx 这时候多半已经取消,拿它写不出去(同上传中断)。
	log.Printf("[xfer] 下载中断 %s agent=%s: 客户端收到 %d bytes 之后断开 %s",
		transferID, agentID, totalWritten, elapsed.Truncate(time.Millisecond))
	metrics.IncXfer("download_fail", 1)
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "file_download_aborted", AgentID: agentID, Operator: id.auditLabel(), Tenant: id.Tenant,
			Detail: fmt.Sprintf("%s aborted after %d bytes", transferID, totalWritten)})
	}
	if cancelEnv, err := proto.NewEnvelope(proto.TypeFileTransferCancel, "relay", agentID,
		proto.FileTransferCancel{TransferID: transferID, Reason: "client aborted download"}); err == nil {
		notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn.writeJSON(notifyCtx, cancelEnv)
		notifyCancel()
	}
	// 没传完的应答不能正常收尾(2026-12-25)。收尾了,客户端看到的就是「读完了」:整文件下载(不超过 50MB 的
	// 文件走的正是这条路)把半截文件落盘、报成功——修前这里照常 return,应答正常收尾。掐断连接,客户端读到的是错误。
	// 已经写给客户端的字节收不回来,所以上面的 X-Xfer-Size 是第二道(中间的代理可能把掐断「理顺」成正常收尾)。
	if !complete {
		panic(http.ErrAbortHandler)
	}
}
