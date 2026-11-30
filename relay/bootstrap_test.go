// Package main — bootstrap 端点测试(方案 B:一行命令远程部署)。
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// newBootstrapRelay 创建带 Token 的 Relay(用 httptest 真实 server)。
func newBootstrapRelay(token string, dev bool) (*Relay, *httptest.Server) {
	r := &Relay{
		cfg:     Config{Addr: ":7780", Token: token, Dev: dev},
		agents:  NewRegistry(),
		console: NewEventBus(),
		policy:  DefaultCommandPolicy(),
		store:   NewMemoryStore(),
	}
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	return r, httptest.NewServer(mux)
}

// TestBootstrapRequiresAuth 无 Token 应返回 401。
func TestBootstrapRequiresAuth(t *testing.T) {
	_, srv := newBootstrapRelay("secret-token", false)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("无 Token 应返回 401,得到 %d", resp.StatusCode)
	}
}

// TestBootstrapWithToken 带 Token + ?host= 应返回完整部署信息。
func TestBootstrapWithToken(t *testing.T) {
	_, srv := newBootstrapRelay("my-secret-1234567890", false)
	defer srv.Close()

	req, _ := http.NewRequest("GET", srv.URL+"/api/bootstrap?host=14.1.2.3", nil)
	req.Header.Set("Authorization", "Bearer my-secret-1234567890")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	var info bootstrapInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}

	// 验证字段
	if !strings.Contains(info.ServerURL, "14.1.2.3") {
		t.Errorf("ServerURL 应包含查询参数 host,得到 %s", info.ServerURL)
	}
	if info.Token != "my-secret-1234567890" {
		t.Errorf("Token 不匹配")
	}
	if !strings.Contains(info.OneLineCmd, "/install.ps1") {
		t.Errorf("OneLineCmd 应指向 install.ps1(零参数版),得到 %s", info.OneLineCmd)
	}
	if !strings.Contains(info.OneLineCmd, "-Token 'my-secret-1234567890'") {
		t.Errorf("OneLineCmd 应包含 -Token,得到 %s", info.OneLineCmd)
	}
	if strings.Contains(info.OneLineCmd, "-Server") || strings.Contains(info.OneLineCmd, "-Relay") {
		t.Errorf("地址已由端点烘焙,OneLineCmd 不应再含 -Server/-Relay,得到 %s", info.OneLineCmd)
	}
	if !strings.Contains(info.OneLineCmd, "14.1.2.3") {
		t.Errorf("OneLineCmd 应包含 host,得到 %s", info.OneLineCmd)
	}
	if info.InstallScriptURL == "" || info.AgentDownloadURL == "" {
		t.Errorf("InstallScriptURL/AgentDownloadURL 不应为空")
	}
}

// TestBootstrapDevMode dev 模式(Token 空)authorize 跳过,OneLineCmd 不应含 -Token。
func TestBootstrapDevMode(t *testing.T) {
	_, srv := newBootstrapRelay("", true)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/bootstrap?host=10.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("dev 模式应放行,得到 %d", resp.StatusCode)
	}
	var info bootstrapInfo
	json.NewDecoder(resp.Body).Decode(&info)
	if !strings.HasPrefix(info.OneLineCmd, "iex (((irm '") {
		t.Errorf("dev 模式 OneLineCmd 应以 iex ((irm ' 开头,得到 %s", info.OneLineCmd)
	}
	if strings.Contains(info.OneLineCmd, "-Token") {
		t.Errorf("dev 模式 OneLineCmd 不应含 -Token,得到 %s", info.OneLineCmd)
	}
}

// TestBootstrapInstallTokenZeroArg 配了 InstallToken 时 Token 已服务端烘焙,
// OneLineCmd 应回退零参数形态(iex ((irm ...).TrimStart),目标机器连 Token 都不用传。
func TestBootstrapInstallTokenZeroArg(t *testing.T) {
	r := &Relay{
		cfg: Config{
			Addr:         ":7780",
			Token:        "admin-secret-tok",
			InstallToken: "deploy-tok",
		},
		agents:  NewRegistry(),
		console: NewEventBus(),
		policy:  DefaultCommandPolicy(),
		store:   NewMemoryStore(),
	}
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req, _ := http.NewRequest("GET", srv.URL+"/api/bootstrap?host=14.1.2.3", nil)
	req.Header.Set("Authorization", "Bearer admin-secret-tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	var info bootstrapInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(info.OneLineCmd, "iex (((irm '") {
		t.Errorf("配 InstallToken 时 OneLineCmd 应以 iex ((irm ' 开头(零参数),得到 %s", info.OneLineCmd)
	}
	if strings.Contains(info.OneLineCmd, "-Token") {
		t.Errorf("Token 已服务端烘焙,OneLineCmd 不应再含 -Token,得到 %s", info.OneLineCmd)
	}
}

// TestBootstrapPortOverride 验证 ?port= 参数。
func TestBootstrapPortOverride(t *testing.T) {
	_, srv := newBootstrapRelay("tk", false)
	defer srv.Close()

	req, _ := http.NewRequest("GET", srv.URL+"/api/bootstrap?host=1.2.3.4&port=443", nil)
	req.Header.Set("Authorization", "Bearer tk")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var info bootstrapInfo
	json.NewDecoder(resp.Body).Decode(&info)
	if !strings.Contains(info.ServerURL, "1.2.3.4:443") {
		t.Errorf("应使用 port 覆盖,得到 %s", info.ServerURL)
	}
}

// TestBootstrapExternalURL 验证 ExternalURL 配置(经 nginx 反代/TLS 终端)。
// 配置 https://203.0.113.10/rmm 应派生出:
//   - server_url = https://203.0.113.10/rmm
//   - relay_url  = wss://203.0.113.10/rmm/agent
//   - ?host=/?port= 应被忽略(ExternalURL 权威)
func TestBootstrapExternalURL(t *testing.T) {
	r := &Relay{
		cfg: Config{
			Addr:        ":7780",
			Token:       "tk",
			ExternalURL: "https://203.0.113.10/rmm",
		},
		agents:  NewRegistry(),
		console: NewEventBus(),
		policy:  DefaultCommandPolicy(),
		store:   NewMemoryStore(),
	}
	mux := http.NewServeMux()
	r.registerHTTP(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 传 host=?? port=?? 应被忽略
	req, _ := http.NewRequest("GET", srv.URL+"/api/bootstrap?host=IGNORED&port=9999", nil)
	req.Header.Set("Authorization", "Bearer tk")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var info bootstrapInfo
	json.NewDecoder(resp.Body).Decode(&info)

	if info.ServerURL != "https://203.0.113.10/rmm" {
		t.Errorf("ServerURL 应为 ExternalURL,得到 %s", info.ServerURL)
	}
	if info.RelayURL != "wss://203.0.113.10/rmm/agent" {
		t.Errorf("RelayURL 应派生为 wss://.../rmm/agent,得到 %s", info.RelayURL)
	}
	if !strings.Contains(info.OneLineCmd, "https://203.0.113.10/rmm") {
		t.Errorf("OneLineCmd 应含 ExternalURL,得到 %s", info.OneLineCmd)
	}
	if strings.Contains(info.OneLineCmd, "IGNORED") || strings.Contains(info.OneLineCmd, "9999") {
		t.Errorf("ExternalURL 模式应忽略 host/port 参数,得到 %s", info.OneLineCmd)
	}
}

// TestBootstrapListenAddrForms 未配 ExternalURL 时,server_url / relay_url 的端口取自 -addr,
// 三种写法(":7780" / "127.0.0.1:7780" / "[::]:7780")都要取对。
//
// 2026-11-30 发版冒烟逮住:Relay 以 `-addr 127.0.0.1:17790` 启动,bootstrap 给出的
// server_url 是 http://<ip>:127.0.0.1:17790——这里用 TrimPrefix(Addr, ":") 取端口,只认 ":7780"
// 形态。10-27 启动横幅的同款 bug 已修(addrPort),这一处漏了。
// host 用 ?host= 钉死,断言只盯「URL 合法 + host 与端口正确」。
func TestBootstrapListenAddrForms(t *testing.T) {
	cases := map[string]string{
		":7780":           "7780",
		"127.0.0.1:7780":  "7780",
		"0.0.0.0:9000":    "9000",
		"[::]:7780":       "7780",
		"localhost:17890": "17890",
	}
	for addr, wantPort := range cases {
		r := &Relay{
			cfg:     Config{Addr: addr, Token: "tk-bootstrap-port-123456"},
			agents:  NewRegistry(),
			console: NewEventBus(),
			policy:  DefaultCommandPolicy(),
			store:   NewMemoryStore(),
		}
		mux := http.NewServeMux()
		r.registerHTTP(mux)
		srv := httptest.NewServer(mux)

		req, _ := http.NewRequest("GET", srv.URL+"/api/bootstrap?host=10.9.8.7", nil)
		req.Header.Set("Authorization", "Bearer tk-bootstrap-port-123456")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		var info bootstrapInfo
		decodeErr := json.NewDecoder(resp.Body).Decode(&info)
		resp.Body.Close()
		srv.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("addr %q: status = %d, want 200", addr, resp.StatusCode)
			continue
		}
		if decodeErr != nil {
			t.Errorf("addr %q: 响应不是合法 JSON: %v", addr, decodeErr)
			continue
		}

		for name, raw := range map[string]string{"server_url": info.ServerURL, "relay_url": info.RelayURL} {
			u, err := url.Parse(raw)
			if err != nil {
				t.Errorf("addr %q: %s %q 不是合法 URL: %v", addr, name, raw, err)
				continue
			}
			if u.Hostname() != "10.9.8.7" || u.Port() != wantPort {
				t.Errorf("addr %q: %s = %q, want host 10.9.8.7 port %s", addr, name, raw, wantPort)
			}
		}
	}
}
