// CLI tunnel 命令 —— 本地端口转发(ssh -L 体验)。
//
// 阶段 3.1:
//
//	reins tunnel -L 8080:db.internal:3306 -a agent-01
//	reins tunnel -L 8080:db.internal:3306 -a agent-01 --local 127.0.0.1
//
// 流程:
//  1. 本地起 TCP listener(默认 0.0.0.0:8080)
//  2. 每个 accept 的连接 → 生成 tunnelID
//  3. POST /api/tunnel/open {tunnelID, agentID, target} → 等 accepted
//  4. 两个 goroutine:
//     a. 本地 conn → POST /api/tunnel/data (chunked body)
//     b. GET /api/tunnel/poll → 本地 conn (流式读 response)
//  5. 任一方 EOF → POST /api/tunnel/close
//
// 注:当前实现每个 accept 起两个 HTTP 长连接(一读一写)。
// 生产可升级为 WebSocket(Console↔Relay 全双工),但当前 stream-through 够用。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/google/uuid"
)

// cmdTunnel tunnel 子命令入口。
func cmdTunnel(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins tunnel -L <local>:<remote_host>:<remote_port> -a <agent>")
	}

	// 解析 -L 参数(支持 -L 8080:host:3306 或 -L 127.0.0.1:8080:host:3306)
	var localAddr, remoteTarget, agentID string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-L" && i+1 < len(args) {
			localAddr, remoteTarget = parseForwardSpec(args[i+1])
			i++
		} else if strings.HasPrefix(a, "-L=") {
			localAddr, remoteTarget = parseForwardSpec(strings.TrimPrefix(a, "-L="))
		} else if a == "-a" && i+1 < len(args) {
			agentID = args[i+1]
			i++
		} else if strings.HasPrefix(a, "-a=") {
			agentID = strings.TrimPrefix(a, "-a=")
		}
	}

	if localAddr == "" || remoteTarget == "" {
		return fmt.Errorf("-L 参数格式错误,应为 <local_port>:<remote_host>:<remote_port> 或 <local_addr>:<local_port>:<remote_host>:<remote_port>")
	}
	if agentID == "" {
		return fmt.Errorf("-a <agent_id> 必填")
	}

	return runTunnel(cfg, agentID, localAddr, remoteTarget)
}

// parseForwardSpec 解析转发规格。
// "8080:host:3306" → ("127.0.0.1:8080", "host:3306")
// "0.0.0.0:8080:host:3306" → ("0.0.0.0:8080", "host:3306")
func parseForwardSpec(spec string) (localAddr, remoteTarget string) {
	parts := strings.Split(spec, ":")
	if len(parts) == 3 {
		// port:host:remotePort
		return "127.0.0.1:" + parts[0], parts[1] + ":" + parts[2]
	}
	if len(parts) == 4 {
		// addr:port:host:remotePort
		return parts[0] + ":" + parts[1], parts[2] + ":" + parts[3]
	}
	return "", ""
}

// runTunnel 启动本地 listener + 转发。
func runTunnel(cfg config, agentID, localAddr, remoteTarget string) error {
	ln, err := net.Listen("tcp", localAddr)
	if err != nil {
		return fmt.Errorf("本地监听失败 %s: %w", localAddr, err)
	}

	fmt.Printf("🔌 隧道已建立\n")
	fmt.Printf("   本地: %s\n", ln.Addr().String())
	fmt.Printf("   经由: %s (agent=%s)\n", cfg.relay, agentID)
	fmt.Printf("   转发到: %s\n", remoteTarget)
	fmt.Printf("   Ctrl+C 关闭\n\n")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup
	go func() {
		<-ctx.Done()
		fmt.Println("\n关闭隧道...")
		ln.Close()
	}()

	connID := 0
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				wg.Wait()
				return nil
			default:
				return fmt.Errorf("accept 失败: %w", err)
			}
		}
		connID++
		tunnelID := "tun-" + uuid.NewString()[:8]
		fmt.Printf("→ [%s] 新连接 from %s\n", tunnelID, conn.RemoteAddr())

		wg.Add(1)
		go func(c net.Conn, tid string) {
			defer wg.Done()
			defer c.Close()
			handleTunnelConn(cfg, agentID, tid, remoteTarget, c)
		}(conn, tunnelID)
	}
}

// pumpPollToLocal 把轮询流(Agent → 本地)的数据写给本地连接,流结束才返回;流一结束就把本地连接的写方向关掉——
// 远端关了连接(或者隧道断了),本地程序要能在自己的 socket 上读到 EOF(2026-12-25 起;此前只是不再往里写,
// 等着读到 EOF 的程序——比如等响应体结束的 HTTP 客户端——要等到自己超时)。读方向不动:本地程序可能还有话没说完,
// 主线程那条 POST 数据的请求会一直陪到它关连接。
func pumpPollToLocal(src io.Reader, localConn net.Conn) {
	_, _ = io.Copy(localConn, src)
	halfCloseWrite(localConn)
}

// halfCloseWrite 关掉本地连接的写方向(不支持半关的连接什么都不做):本地程序读到 EOF,它那边还能接着写。
func halfCloseWrite(localConn net.Conn) {
	if cw, ok := localConn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// pollRemote 发轮询请求,把流里的数据(Agent → 本地)经 pumpPollToLocal 写给本地连接。返回时本地连接的写方向一定关了:
// 这个函数返回之后不会再有目标发来的数据(流结束 / 轮询没成 / 请求没发出去都一样),本地程序读到 EOF 就知道对端不会再说了。
//
// 轮询不是 200 的时候,Relay 的错误体不是目标发来的数据,不往本地连接里写(2026-12-25 起;此前照样写进去——真机上
// 目标一接受就关时,Agent 的关闭信令常比 CLI 的轮询请求先到,轮询当场回 404,本地程序收到了 54 字节的
// {"error":"隧道 … 不存在或已关闭"},被当成了对端发来的头几个字节),原因打到终端上。
func pollRemote(tunnelID string, req *http.Request, localConn net.Conn) {
	resp, err := streamingClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "✗ [%s] poll 请求失败: %v\n", tunnelID, err)
		halfCloseWrite(localConn)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = json.Unmarshal(body, &failure)
		fmt.Fprintf(os.Stderr, "✗ [%s] poll 失败(HTTP %d): %s\n", tunnelID, resp.StatusCode, failure.Error)
		halfCloseWrite(localConn)
		return
	}
	pumpPollToLocal(resp.Body, localConn)
}

// handleTunnelConn 处理单个隧道连接。
func handleTunnelConn(cfg config, agentID, tunnelID, target string, localConn net.Conn) {
	// 1. 开隧道
	openBody := map[string]string{
		"tunnel_id": tunnelID,
		"agent_id":  agentID,
		"target":    target,
	}
	data, _ := json.Marshal(openBody)
	openURL := cfg.relay + "/api/tunnel/open"
	req, _ := http.NewRequest("POST", openURL, strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	openResp, err := controlClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "✗ [%s] open 失败: %v\n", tunnelID, err)
		return
	}
	openRaw, _ := io.ReadAll(openResp.Body)
	openResp.Body.Close()
	if openResp.StatusCode != http.StatusOK {
		// Relay 拒绝了(tunnel_id 已在使用 / 没权限 / Agent 不在线):原因在响应体的 error 字段里。
		// 此前只看下面的 accepted 字段——Relay 的错误体里没有它,打印出来的是「Agent 拒绝: 」加一个空原因。
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(openRaw, &failure)
		fmt.Fprintf(os.Stderr, "✗ [%s] Relay 拒绝(HTTP %d): %s\n", tunnelID, openResp.StatusCode, failure.Error)
		return
	}
	var openResult struct {
		Accepted bool   `json:"accepted"`
		Reason   string `json:"reason"`
	}
	_ = json.Unmarshal(openRaw, &openResult)

	if !openResult.Accepted {
		fmt.Fprintf(os.Stderr, "✗ [%s] Agent 拒绝: %s\n", tunnelID, openResult.Reason)
		return
	}
	fmt.Printf("✓ [%s] 隧道就绪 → %s\n", tunnelID, target)

	// 2. 启动读 goroutine:从 poll 端点读 Agent→本地
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		pollURL := fmt.Sprintf("%s/api/tunnel/poll?tunnel_id=%s&agent_id=%s",
			cfg.relay, url.QueryEscape(tunnelID), url.QueryEscape(agentID))
		req, _ := http.NewRequest("GET", pollURL, nil)
		if cfg.token != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.token)
		}
		pollRemote(tunnelID, req, localConn)
	}()

	// 3. 主线程:本地→POST data 端点(写 Agent)
	dataURL := fmt.Sprintf("%s/api/tunnel/data?tunnel_id=%s&agent_id=%s",
		cfg.relay, url.QueryEscape(tunnelID), url.QueryEscape(agentID))
	req2, _ := http.NewRequest("POST", dataURL, localConn)
	if cfg.token != "" {
		req2.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	req2.Header.Set("Content-Type", "application/octet-stream")
	resp2, err := streamingClient.Do(req2)
	if err == nil {
		resp2.Body.Close()
	}

	// 4. 等 poll 结束 + 关闭
	<-pollDone
	closeBody := map[string]string{
		"tunnel_id": tunnelID,
		"agent_id":  agentID,
		"reason":    "local closed",
	}
	apiPost(cfg, "/api/tunnel/close", closeBody, nil)
	fmt.Printf("⏹ [%s] 连接关闭\n", tunnelID)
}
