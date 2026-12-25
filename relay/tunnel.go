// Package main — Relay 隧道透传(端口转发)。
//
// 阶段 3.1:Relay 做纯路由,不感知隧道内容。
//
// Console 端的隧道走 HTTP 端点(POST /api/tunnel/open,chunked transfer 收发数据),
// Agent 端走 WS(Envelope 控制信令 + 二进制隧道帧)。
//
// 为复用现有 xferSession 基础设施,隧道数据帧也走 routeXferData 路由:
//   - Console POST /api/tunnel/open → 发 TunnelOpen 给 Agent,注册 tunnelData channel
//   - Agent 回 TunnelReady → 转给 Console
//   - Console POST /api/tunnel/data (chunked) → 二进制帧转给 Agent
//   - Agent 发隧道二进制帧 → routeXferData → Console 的 /api/tunnel/poll 响应流
//
// 简化:隧道数据帧与文件帧共享 xferChannels(用 tunnelID 作 key)。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/V-T-V/reins/proto"
)

// tunnelReadyTimeout 开隧道时等 Agent ready 的上限。要比 Agent 拨号的上限长(10 秒,agent 的 tunnelDialTimeout):
// 目标不通的时候,客户端看到的才是 Agent 给的原因(「dial 失败: … i/o timeout」),不是 Relay 抢先回的 504。
// 2026-12-25 前是 10 秒——和拨号的上限一样长,超时基本总是 Relay 这边先到。
var tunnelReadyTimeout = 15 * time.Second //nolint:gochecknoglobals // 测试要调短

// handleTunnelOpen POST /api/tunnel/open —— Console 开启隧道。
// 请求体: proto.TunnelOpen{tunnel_id, network, target}
// 流程: 找 Agent conn → 发 TunnelOpen → 等 TunnelReady → 返回 200(或 502 失败)。
//
// 会话的生命周期(2026-12-23 起):
//   - 数据通道在这里就登记好。此前在 /api/tunnel/poll 里才登记——轮询开始之前 Agent 发来的帧找不到通道,
//     直接丢弃;目标是「服务端先说话」的协议(SSH 横幅、SMTP / Redis 问候)时,隧道开头的数据就这么没了;
//   - 开成功之后会话留着,由 /api/tunnel/close、Agent 侧的 TunnelClose、Agent 断线,或「长时间没有轮询流」来清。
//     此前 open 一返回就清:用同一个 tunnel_id 再开一次,会把正在用的数据通道删掉;
//   - 等不到 ready(超时,504)、或者客户端中途走了(502):除了回应客户端,还通知 Agent 把这条隧道关掉(2026-12-25 起)——
//     Agent 那边的拨号可能还在进行;
//   - tunnel_id 已在进行中:409(此前照常 200,再开的那一个和原来那个互相顶掉通道)。
func (r *Relay) handleTunnelOpen(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		TunnelID string `json:"tunnel_id"`
		AgentID  string `json:"agent_id"`
		Network  string `json:"network"`
		Target   string `json:"target"`
	}
	if err := decodeJSON(req, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, errMap(err))
		return
	}
	if body.TunnelID == "" || body.AgentID == "" || body.Target == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tunnel_id/agent_id/target 不能为空")))
		return
	}
	// 2026 租户加固:隧道打到别家机器 = 数据面越权——目标 Agent 归属校验
	if !r.requireAgentAccess(w, id, body.AgentID) {
		return
	}
	// 审计记在这里(位置没动):过了鉴权与归属校验的每一个开隧道请求都留痕——包括后来因 ID 已在用被拒(409)、
	// Agent 不在线的;端口转发是数据面动作,「谁想对哪台机器开隧道」比「开没开成」更要紧
	if r.audit != nil {
		// 端口转发是数据面动作,此前完全没有审计
		r.audit.Log(AuditEntry{Event: "tunnel_opened", AgentID: body.AgentID, Operator: id.auditLabel(), Detail: fmt.Sprintf("%s %s tunnel=%s", body.Network, body.Target, body.TunnelID), Tenant: id.Tenant})
	}

	conn := r.agents.Conn(body.AgentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", body.AgentID)))
		return
	}
	if !conn.xferBegin(body.TunnelID) {
		writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("tunnel_id %s 已在使用", body.TunnelID)))
		return
	}

	// 开成功才会话才留下;被拒 / 超时 / 写不出去,现在就清
	keep := false
	defer func() {
		if !keep {
			conn.unregisterXferChannels(body.TunnelID)
		}
	}()
	// 数据通道现在就登记(还没有轮询流在读:缓冲满了丢帧,不挡 Agent 的读循环)+ 等待 ready
	conn.registerTunnelData(body.TunnelID)
	readyCh := conn.registerReadyChannel(body.TunnelID)

	// 发 TunnelOpen 给 Agent
	open := proto.TunnelOpen{
		TunnelID: body.TunnelID,
		Network:  body.Network,
		Target:   body.Target,
	}
	env, _ := proto.NewEnvelope(proto.TypeTunnelOpen, "relay", body.AgentID, open)
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Minute)
	defer cancel()
	if err := conn.writeJSON(ctx, env); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("发送 TunnelOpen 失败: %w", err)))
		return
	}

	// 等 Agent ready
	select {
	case ready, ok := <-readyCh:
		if !ok || ready == nil {
			// Agent 在回 ready 之前断线:等待通道被关闭(2026-12-23 起回 502、说明原因;此前回 504「agent 返回空 ready」——
			// Agent 没有返回任何东西,它是断线了。上传 / 下载的同一种情形同一个状态码)
			writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("agent 断开等待 ready")))
			return
		}
		keep = ready.Accepted
		if ready.Accepted {
			conn.tunnelArmIdle(body.TunnelID)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tunnel_id": body.TunnelID,
			"accepted":  ready.Accepted,
			"reason":    ready.Reason,
		})
	case <-time.After(tunnelReadyTimeout):
		writeJSON(w, http.StatusGatewayTimeout, errMap(fmt.Errorf("等待 Agent ready 超时")))
		// Relay 不等了,通知 Agent 把这条隧道关掉(2026-12-25 起):它那边的拨号可能还在进行(上限 10 秒),不通知的话
		// 拨出来的连接会留成一条没人用的隧道——Relay 这边没有会话,「长时间没人轮询就关」帮不上它。先回客户端,再通知。
		conn.tellAgentTunnelClosed(body.TunnelID, "relay stopped waiting for ready")
	case <-ctx.Done():
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("客户端断开")))
		conn.tellAgentTunnelClosed(body.TunnelID, "client left before ready")
	}
}

// handleTunnelData POST /api/tunnel/data —— Console ↔ Agent 隧道数据流(chunks)。
//
// Console 把要发给 Agent 的数据 POST 到此端点(chunked body),
// Relay 读 body 转为隧道二进制帧发给 Agent。
// Agent→Console 方向用 GET /api/tunnel/poll 读。
// 隧道不存在(没开过 / 已关闭)回 404(2026-12-23 起;此前照样往下发,Agent 那边按「隧道不存在」丢弃)。
// 转发途中隧道关了也回 404、带上已转交的字节数(2026-12-25 起;此前把请求体读完、全部转交之后回 sent:true)。
func (r *Relay) handleTunnelData(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	tunnelID := req.URL.Query().Get("tunnel_id")
	agentID := req.URL.Query().Get("agent_id")
	if tunnelID == "" || agentID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tunnel_id/agent_id 不能为空")))
		return
	}
	if !r.requireAgentAccess(w, id, agentID) { // 2026 租户加固
		return
	}
	conn := r.agents.Conn(agentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent 不在线")))
		return
	}
	// 隧道的数据通道是开隧道时就登记好的;拿它的会话——下面转发的时候要等「隧道还在不在」
	sess, ok := conn.xferSession(tunnelID)
	if !ok {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("隧道 %s 不存在或已关闭", tunnelID)))
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Minute)
	defer cancel()

	// 允许边读请求体边写回应答:HTTP/1 的服务器默认要等请求体读完(或读的那一步松手)才写响应头——
	// 下面读请求体的协程阻塞在等客户端的下一块时,「隧道已关闭」的 404 就写不出去。
	_ = http.NewResponseController(w).EnableFullDuplex()

	// 读请求体放到自己的协程里,一块一块递给下面的循环:隧道在 Agent 那头关了(远端关闭 / 写失败)的时候,
	// 这里多半正等在请求体上,只有把「请求体」「隧道还在不在」「客户端还在不在」放在一起等才醒得过来(2026-12-25 起)。
	// 此前只在函数开头查一次隧道在不在,之后一直读到请求体结束、全部转交(到了 Agent 那头按「隧道不存在」丢掉),
	// 最后回 sent:true。
	chunks := make(chan []byte)
	bodyErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := req.Body.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				select {
				case chunks <- chunk:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				bodyErr <- err
				return
			}
		}
	}()

	forwarded := 0
	for {
		select {
		case chunk := <-chunks:
			frame := proto.BuildTunnelFrame(proto.ChanTypeTunnelData, tunnelID, 0, chunk)
			if werr := conn.writeBinaryData(ctx, frame); werr != nil {
				writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("WS写失败: %w", werr)))
				return
			}
			forwarded += len(chunk)
		case err := <-bodyErr:
			if err == io.EOF {
				writeJSON(w, http.StatusOK, map[string]any{"tunnel_id": tunnelID, "sent": true})
			} else {
				writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("读请求体失败: %w", err)))
			}
			return
		case <-sess.done:
			// 隧道在转发途中关了:Agent 那头的远端关闭 / 写失败、控制台调了 close、长时间没人轮询。
			// 剩下的请求体不再转交——回 404 并说明转交了多少,调用方不会把没送到的数据当成已发送。
			writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("隧道 %s 已关闭(转发途中,已转交 %d 字节)", tunnelID, forwarded)))
			return
		case <-ctx.Done():
			return // 客户端走了:没有人收回应
		}
	}
}

// handleTunnelPoll GET /api/tunnel/poll —— 拉 Agent→Console 方向的隧道数据。
// 用 SSE 式流:从隧道的数据通道读数据,流式写 HTTP response。
//
// 接的是 /api/tunnel/open 登记好的那条通道(2026-12-23 起):隧道不存在回 404;同一条隧道同时只能有一个轮询流,
// 第二个回 409(此前每个 poll 都新登记一条通道顶掉前一个——前一个流从此读不到东西,而且它退出时会把后一个的通道删掉)。
// 隧道被关、Agent 断线:把缓冲里剩下的发完就结束(此前挂到 30 分钟超时)。
func (r *Relay) handleTunnelPoll(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	tunnelID := req.URL.Query().Get("tunnel_id")
	agentID := req.URL.Query().Get("agent_id")
	if tunnelID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tunnel_id 不能为空")))
		return
	}
	if agentID != "" && !r.requireAgentAccess(w, id, agentID) { // 2026 租户加固
		return
	}
	conn := r.agents.Conn(agentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent 不在线")))
		return
	}
	sess, state := conn.pollAttach(tunnelID)
	switch state {
	case pollMissing:
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("隧道 %s 不存在或已关闭", tunnelID)))
		return
	case pollBusy:
		writeJSON(w, http.StatusConflict, errMap(fmt.Errorf("隧道 %s 已有轮询在进行", tunnelID)))
		return
	}
	defer conn.pollDetach(tunnelID, sess)

	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush() // 让控制台立刻知道流接上了,不必等到第一帧数据
	}
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Minute)
	defer cancel()
	for {
		var data []byte
		var ok bool
		select {
		case <-ctx.Done():
			return
		case data, ok = <-sess.data:
		case <-sess.done:
			// 隧道被关 / Agent 断线:缓冲里还有的就发完
			select {
			case data, ok = <-sess.data:
			default:
				return
			}
		}
		if !ok || data == nil {
			return // EOF / channel close
		}
		if len(data) > 0 {
			w.Write(data)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// handleTunnelClose POST /api/tunnel/close —— 关闭隧道。
func (r *Relay) handleTunnelClose(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	var body struct {
		TunnelID string `json:"tunnel_id"`
		AgentID  string `json:"agent_id"`
		Reason   string `json:"reason"`
	}
	if err := decodeJSON(req, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, errMap(err))
		return
	}
	if body.AgentID != "" && !r.requireAgentAccess(w, id, body.AgentID) { // 2026 租户加固
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "tunnel_closed", AgentID: body.AgentID, Operator: id.auditLabel(), Detail: body.TunnelID, Tenant: id.Tenant})
	}
	conn := r.agents.Conn(body.AgentID)
	if conn != nil {
		// 先清会话(2026-12-23):在用的轮询流随之结束,之后同一个 tunnel_id 可以再开;再通知 Agent 关远端连接
		conn.unregisterXferChannels(body.TunnelID)
		tc := proto.TunnelClose{TunnelID: body.TunnelID, Reason: body.Reason}
		env, _ := proto.NewEnvelope(proto.TypeTunnelClose, "relay", body.AgentID, tc)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.writeJSON(ctx, env)
	}
	writeJSON(w, http.StatusOK, map[string]any{"tunnel_id": body.TunnelID, "closed": true})
}

// decodeJSON 从 req.Body 解析 JSON。
func decodeJSON(req *http.Request, v any) error {
	return json.NewDecoder(req.Body).Decode(v)
}

// 占位:避免 import io 未用(预留接口)
