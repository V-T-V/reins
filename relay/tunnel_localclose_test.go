package main

// 隧道在 Agent 那头关了(远端关闭 / 写远端失败):Relay 这边的轮询流要结束、转发中的数据请求要停下并告诉调用方
// (第五轮第二十一批)。Agent 那头发 tunnel_close 的那一半在 agent/tunnel_close_test.go。

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// sendTunnelClose 假 Agent 告诉 Relay:这条隧道在我这头关了。
func (h *holdingAgent) sendTunnelClose(t *testing.T, tunnelID, reason string) {
	t.Helper()
	env, err := proto.NewEnvelope(proto.TypeTunnelClose, h.agentID, "relay", proto.TunnelClose{TunnelID: tunnelID, Reason: reason})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.conn.Write(ctx, websocket.MessageText, mustJSON(env)); err != nil {
		t.Fatalf("发 tunnel_close: %v", err)
	}
}

// waitTunnelFrame 等 Agent 收到内容为 want 的隧道数据帧。
func waitTunnelFrame(t *testing.T, spy *holdingAgent, want, what string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got := <-spy.tunnelFrames:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("%s:Agent 没收到隧道数据帧 %q", what, want)
		}
	}
}

// assertNoTunnelFrame 一小段时间里 Agent 不该再收到隧道数据帧。
func assertNoTunnelFrame(t *testing.T, spy *holdingAgent, what string) {
	t.Helper()
	select {
	case got := <-spy.tunnelFrames:
		t.Fatalf("%s:隧道已经关了,Agent 不该再收到数据帧,实际收到 %q", what, got)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestPollEndsWhenTheAgentClosesTheTunnel 隧道开着、控制台在轮询,Agent 发来 tunnel_close(远端把连接关了):
// 轮询流应立刻结束(控制台看得到 EOF),之后同一个 tunnel_id 可以再开。
func TestPollEndsWhenTheAgentClosesTheTunnel(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-lc-1", nil, nil, nil)
	waitAgentsOnline(t, srv, "tun-lc-1")
	if code, body := openTunnel(t, srv, "t-lc-1", "tun-lc-1"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d %s", code, body)
	}
	ps := startPoll(t, srv, "t-lc-1", "tun-lc-1")
	select {
	case <-ps.heads:
	case <-time.After(5 * time.Second):
		t.Fatal("轮询请求没有挂上")
	}
	spy.sendTunnelClose(t, "t-lc-1", "eof")
	select {
	case <-ps.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Agent 说隧道关了:轮询流应结束,一直没结束")
	}
	if code, body := openTunnel(t, srv, "t-lc-1", "tun-lc-1"); code != http.StatusOK {
		t.Fatalf("关了之后同一个 tunnel_id 应能再开,实际 %d %s", code, body)
	}
}

// TestDataForwardingStopsWhenTheAgentClosesTheTunnel 控制台往隧道里流式发数据(请求体还没发完),Agent 发来 tunnel_close:
// 转发应停下——请求以 404 结束、说明隧道在转发途中关闭(不再回 sent:true),请求体里剩下的数据不再转交。
//
// 修前:处理函数只在开头查一次隧道在不在,之后一直读到请求体结束、全部转交(到了 Agent 那头按「隧道不存在」丢掉),
// 最后回 sent:true。
func TestDataForwardingStopsWhenTheAgentClosesTheTunnel(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-lc-2", nil, nil, nil)
	waitAgentsOnline(t, srv, "tun-lc-2")
	if code, body := openTunnel(t, srv, "t-lc-2", "tun-lc-2"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d %s", code, body)
	}

	// 流式的请求体:一块一块地喂,喂完第一块不关(控制台还有数据要发)
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	q := url.Values{"tunnel_id": {"t-lc-2"}, "agent_id": {"tun-lc-2"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/tunnel/data?"+q.Encode(), pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	type result struct {
		code int
		body string
		err  error
	}
	out := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		out <- result{code: resp.StatusCode, body: string(body)}
	}()
	go func() { _, _ = pw.Write([]byte("first-chunk")) }() // Write 阻塞到处理函数读走
	waitTunnelFrame(t, spy, "first-chunk", "第一块")

	spy.sendTunnelClose(t, "t-lc-2", "eof")
	select {
	case got := <-out:
		if got.err != nil {
			t.Fatalf("请求应带着状态码正常结束,实际 %v", got.err)
		}
		if got.code != http.StatusNotFound || !strings.Contains(got.body, "已关闭") || !strings.Contains(got.body, "已转交 11 字节") {
			t.Fatalf("隧道在转发途中关闭:应回 404、说明隧道已关闭和已转交 11 字节(第一块的长度),实际 %d %s", got.code, got.body)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Agent 说隧道关了:转发应停下、请求应结束,一直没结束")
	}

	// 请求体里剩下的数据不再转交
	go func() { _, _ = pw.Write([]byte("after-close")) }()
	assertNoTunnelFrame(t, spy, "隧道关了之后")
}
