package main

// reins tunnel:开隧道被 Relay 拒绝时要把 Relay 的原因打印出来(第五轮第五批)。

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestTunnelOpenRejectionShowsTheRelayReason Relay 回 409(tunnel_id 已在使用):终端上要看到原因、要说清是 Relay 拒绝的。
// 修前只看响应里的 accepted 字段——Relay 的错误体里没有它,打印出来的是「Agent 拒绝: 」加一个空原因。
func TestTunnelOpenRejectionShowsTheRelayReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"tunnel_id t-1 已在使用"}`))
	}))
	defer srv.Close()

	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	out := captureStderr(t, func() {
		handleTunnelConn(config{relay: srv.URL}, "agent-1", "t-1", "127.0.0.1:1", local)
	})
	if !strings.Contains(out, "tunnel_id t-1 已在使用") {
		t.Fatalf("应打印 Relay 的拒绝原因,实际 %q", out)
	}
	if strings.Contains(out, "Agent 拒绝") {
		t.Fatalf("拒绝来自 Relay,不该说成 Agent 拒绝: %q", out)
	}
}
