package main

// Relay 放弃等隧道的 ready 时,让 Agent 一起收尾(第五轮第二十批)。
//
// 等不到 ready(超时)或者客户端先走了,Relay 回应完就把这个 tunnel_id 的会话清掉;Agent 那边拨号可能还在进行
// (它的上限是 10 秒)。不通知的话,拨出来的连接在 Agent 上留成一条没人用的隧道:Relay 这边已经没有会话,
// 「长时间没人轮询就关」那条路帮不上它,只能等连接断开。

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// shortenTunnelReadyWait 把「等 Agent ready」的上限调短(用例结束恢复)。
func shortenTunnelReadyWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := tunnelReadyTimeout
	tunnelReadyTimeout = d
	t.Cleanup(func() { tunnelReadyTimeout = old })
}

// answerTunnelReadyAgain 取消「扣住 ready 不回」:之后的 tunnel_open 立刻回 ready。
func (h *holdingAgent) answerTunnelReadyAgain() {
	h.mu.Lock()
	h.holdTunnelReady = nil
	h.mu.Unlock()
}

// TestTunnelReadyTimeoutTellsTheAgentToClose Agent 一直没回 ready,Relay 等到上限回 504:要通知 Agent 把这条隧道关掉。
// 之后同一个 tunnel_id 可以再开(ID 当场腾出来)。
//
// 修前:只回 504,不通知 Agent。
func TestTunnelReadyTimeoutTellsTheAgentToClose(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-giveup-1", nil, nil, nil)
	waitAgentsOnline(t, srv, "tun-giveup-1")
	gate := spy.setHoldTunnelReady()
	defer close(gate)
	shortenTunnelReadyWait(t, 300*time.Millisecond)

	code, body := openTunnel(t, srv, "t-no-ready", "tun-giveup-1")
	if code != http.StatusGatewayTimeout || !strings.Contains(body, "等待 Agent ready 超时") {
		t.Fatalf("Agent 没回 ready:应回 504,实际 %d %s", code, body)
	}
	waitTunnelClosed(t, spy, "t-no-ready", "等 ready 超时")

	// Relay 这边的会话清掉了:同一个 ID 可以再开(这次 Agent 照常回 ready)
	spy.answerTunnelReadyAgain()
	code, body = openTunnel(t, srv, "t-no-ready", "tun-giveup-1")
	if code != http.StatusOK || !strings.Contains(body, `"accepted":true`) {
		t.Fatalf("超时之后同一个 tunnel_id 应能再开,实际 %d %s", code, body)
	}
}

// TestTunnelClientLeavingBeforeReadyTellsTheAgentToClose 客户端等 ready 的中途走了(请求取消):Relay 回 502,
// 同样要通知 Agent 关掉这条隧道。
//
// 修前:只回 502,不通知 Agent。
func TestTunnelClientLeavingBeforeReadyTellsTheAgentToClose(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-giveup-2", nil, nil, nil)
	waitAgentsOnline(t, srv, "tun-giveup-2")
	gate := spy.setHoldTunnelReady()
	defer close(gate)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := `{"tunnel_id":"t-client-gone","agent_id":"tun-giveup-2","network":"tcp","target":"127.0.0.1:22"}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/tunnel/open", strings.NewReader(q))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	left := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		left <- err
	}()
	select {
	case <-spy.tunnelOpens:
	case <-time.After(5 * time.Second):
		t.Fatal("开隧道的请求没走到 Agent")
	}
	cancel()
	select {
	case err := <-left:
		if err == nil {
			t.Fatal("请求取消了,客户端这边应拿到错误")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("客户端走了之后开隧道的请求应结束,一直没结束")
	}
	waitTunnelClosed(t, spy, "t-client-gone", "客户端断开")
}

// TestTunnelReadyWaitOutlastsTheAgentDialTimeout Relay 等 ready 的上限要比 Agent 拨号的上限(agent 的 tunnelDialTimeout,10 秒)长:
// 目标不通的时候,客户端看到的才是 Agent 给的原因(「dial 失败: … i/o timeout」),不是 Relay 抢先回的 504。
// 两个常量在两个包里(都是 package main),对不上账,这里钉住 Relay 这一侧。
func TestTunnelReadyWaitOutlastsTheAgentDialTimeout(t *testing.T) {
	const agentDialTimeout = 10 * time.Second
	if tunnelReadyTimeout < agentDialTimeout+5*time.Second {
		t.Errorf("Relay 等 ready 的上限 %s 应比 Agent 拨号的上限 %s 至少长 5 秒", tunnelReadyTimeout, agentDialTimeout)
	}
}
