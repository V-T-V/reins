package main

// v4.7.1 自动更新链路 Relay 侧测试:
//   1. /api/updates/latest:数值最新/空仓库/鉴权
//   2. /api/updates/download:404/流式内容+sha 头
//   3. Save 拒收 dev 版本
//   4. apply download 模式:有 update_dl 能力 → 任务带 download_url 零内联
//   5. apply 能力门:旧 Agent(无 update_dl)→ 自动降级 legacy 内联
//   6. relayDownloadURL 推导:ExternalURL 优先;没配时按 Agent 自己连进来用的地址(操作员请求里的
//      Host / 反代头不进 download_url——那是 Agent 带着凭证去取包的地方)
//   7. requestOrigin:连接地址只取连接自己的 Host

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

func newUpdateTestRelay(t *testing.T) (*Relay, *httptest.Server, *UpdateRepo) {
	t.Helper()
	relay := NewRelay(Config{Dev: true, Addr: ":0"})
	repo, err := NewUpdateRepo(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	relay.WithUpdateRepo(repo)
	mux := http.NewServeMux()
	relay.registerHTTP(mux)
	mux.HandleFunc("/agent", relay.handleAgentWS)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return relay, srv, repo
}

func TestUpdateLatestEndpoint(t *testing.T) {
	_, srv, repo := newUpdateTestRelay(t)
	// 存 v2.0.0 与 v10.0.0(数值感知:v10 才是最新)
	if _, _, err := repo.Save("v2.0.0", strings.NewReader("bin-v2")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.Save("v10.0.0", strings.NewReader("bin-v10")); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(srv.URL + "/api/updates/latest")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Latest struct {
			Version string `json:"version"`
			SHA256  string `json:"sha256"`
		} `json:"latest"`
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.Enabled || out.Latest.Version != "v10.0.0" {
		t.Errorf("latest 应为 v10.0.0(数值感知): %+v", out)
	}
	if len(out.Latest.SHA256) != 64 {
		t.Errorf("latest 应回填 sha256")
	}
}

func TestUpdateLatestEmptyRepo(t *testing.T) {
	_, srv, _ := newUpdateTestRelay(t)
	resp, err := http.Get(srv.URL + "/api/updates/latest")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Latest  any  `json:"latest"`
		Enabled bool `json:"enabled"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.Latest != nil {
		t.Errorf("空仓库 latest 应为 null: %v", out.Latest)
	}
}

func TestUpdateDownloadEndpoint(t *testing.T) {
	_, srv, repo := newUpdateTestRelay(t)
	content := "fake-agent-binary-内容-for-download-test"
	if _, sha, err := repo.Save("v1.2.3", strings.NewReader(content)); err != nil || sha == "" {
		t.Fatal(err, sha)
	}

	// 未知版本 404
	resp, err := http.Get(srv.URL + "/api/updates/download?version=nosuch")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知版本应 404,实际 %d", resp.StatusCode)
	}

	// 正常下载:内容一致 + sha 头
	resp2, err := http.Get(srv.URL + "/api/updates/download?version=v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("期望 200,实际 %d", resp2.StatusCode)
	}
	b, _ := io.ReadAll(resp2.Body)
	if string(b) != content {
		t.Errorf("下载内容不符: %q", string(b)[:min(30, len(b))])
	}
	if resp2.Header.Get("X-Xfer-SHA256") == "" {
		t.Error("应回传 X-Xfer-SHA256 头")
	}
	if resp2.Header.Get("Content-Length") != fmtInt(int64(len(content))) {
		t.Errorf("Content-Length 应精确: %s", resp2.Header.Get("Content-Length"))
	}
}

func fmtInt(n int64) string { return jsonInt(n) }
func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestUpdateSaveRejectsDev(t *testing.T) {
	_, _, repo := newUpdateTestRelay(t)
	if _, _, err := repo.Save("dev", strings.NewReader("x")); err == nil {
		t.Error("dev 版本应被拒收")
	}
	// 自动生成时间戳版本仍允许(空 version)
	if _, _, err := repo.Save("", strings.NewReader("x")); err != nil {
		t.Errorf("自动生成版本应允许: %v", err)
	}
}

// updatePayloadSink 线程安全收集 fake Agent 收到的 update 任务载荷。
type updatePayloadSink struct {
	mu sync.Mutex
	m  map[string]any
}

func (s *updatePayloadSink) store(p map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range p {
		s.m[k] = v
	}
}

func (s *updatePayloadSink) get(key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	return v, ok
}

// startUpdateCapAgent 起 fake Agent WS 并注册,收到 update 任务载荷存入 sink。
func startUpdateCapAgent(t *testing.T, srv *httptest.Server, agentID string, caps []string, sink *updatePayloadSink) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	conn, _, err := websocket.Dial(ctx, strings.Replace(srv.URL+"/agent", "http://", "ws://", 1), nil) //nolint:bodyclose
	if err != nil {
		t.Fatalf("agent 连接失败: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	conn.SetReadLimit(64 << 20)

	regEnv, _ := proto.NewEnvelope(proto.TypeRegister, agentID, "relay", proto.Register{
		AgentID: agentID, Hostname: "h", OS: "linux/amd64", Capabilities: caps,
	})
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(regEnv)); err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			mt, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var env proto.Envelope
			if json.Unmarshal(data, &env) != nil || env.Type != proto.TypeTaskRequest {
				continue
			}
			var tr proto.TaskRequest
			if env.Decode(&tr) != nil || tr.Type != proto.TaskUpdate {
				continue
			}
			var p map[string]any
			if json.Unmarshal(tr.Payload, &p) == nil {
				sink.store(p)
			}
		}
	}()
}

func TestUpdateApplyDownloadMode(t *testing.T) {
	relay, srv, repo := newUpdateTestRelay(t)
	if _, _, err := repo.Save("v4.7.1", strings.NewReader("new-agent-bin")); err != nil {
		t.Fatal(err)
	}
	_ = relay

	got := &updatePayloadSink{m: map[string]any{}}
	startUpdateCapAgent(t, srv, "dl-agent", []string{"update", "update_dl"}, got)
	waitFor(t, func() bool { return len(relay.agents.Snapshot()) > 0 })

	resp, err := http.Post(srv.URL+"/api/updates/apply", "application/json",
		strings.NewReader(`{"agent_id":"dl-agent","version":"v4.7.1","mode":"download"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("apply 应 202,实际 %d", resp.StatusCode)
	}

	waitFor(t, func() bool { _, ok := got.get("download_url"); return ok })
	if u, _ := got.get("download_url"); !strings.Contains(u.(string), "/api/updates/download?version=v4.7.1") {
		t.Errorf("download_url 应指向版本仓库端点: %v", u)
	}
	if _, hasB64 := got.get("binary_b64"); hasB64 {
		t.Error("download 模式不应内联 binary_b64")
	}
	if v, _ := got.get("version"); v != "v4.7.1" {
		t.Errorf("version 透传失败: %v", v)
	}
}

// 2026-12-24:download_url 的地址不能取操作员请求里的 Host / 反代头——Agent 会带着自己的凭证去这个地址
// 取包,持有 update 权限的操作员改一下请求头就能把 Agent 的 token 引到别的主机。没配 ExternalURL 时按
// Agent 自己连进来用的地址拼。
func TestUpdateApplyIgnoresForgedHostHeaders(t *testing.T) {
	relay, srv, repo := newUpdateTestRelay(t)
	if _, _, err := repo.Save("v4.7.1", strings.NewReader("new-agent-bin")); err != nil {
		t.Fatal(err)
	}

	got := &updatePayloadSink{m: map[string]any{}}
	startUpdateCapAgent(t, srv, "dl-agent", []string{"update", "update_dl"}, got)
	waitFor(t, func() bool { return len(relay.agents.Snapshot()) > 0 })

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/updates/apply",
		strings.NewReader(`{"agent_id":"dl-agent","version":"v4.7.1","mode":"download"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "attacker.example" // 请求仍发到 srv,但 Host 说是别的主机
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Host", "attacker.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("apply 应 202,实际 %d", resp.StatusCode)
	}

	waitFor(t, func() bool { _, ok := got.get("download_url"); return ok })
	u, _ := got.get("download_url")
	if strings.Contains(u.(string), "attacker.example") {
		t.Fatalf("download_url 带了操作员请求里的主机(Agent 的凭证会被发到那里): %s", u)
	}
	if !strings.HasPrefix(u.(string), srv.URL+"/api/updates/download?version=v4.7.1") {
		t.Errorf("download_url 应按 Agent 自己连进来的地址拼(%s/…),实际: %s", srv.URL, u)
	}
}

func TestUpdateApplyDownloadLegacyFallback(t *testing.T) {
	relay, srv, repo := newUpdateTestRelay(t)
	if _, _, err := repo.Save("v4.7.1", strings.NewReader("legacy-bin-content")); err != nil {
		t.Fatal(err)
	}

	// 旧 Agent:无 update_dl 能力
	got := &updatePayloadSink{m: map[string]any{}}
	startUpdateCapAgent(t, srv, "old-agent", []string{"update"}, got)
	waitFor(t, func() bool { return len(relay.agents.Snapshot()) > 0 })

	resp, err := http.Post(srv.URL+"/api/updates/apply", "application/json",
		strings.NewReader(`{"agent_id":"old-agent","version":"v4.7.1","mode":"download"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("apply 应 202,实际 %d", resp.StatusCode)
	}

	// 能力门:降级 legacy 内联(与旧版行为一致,滚动升级安全)
	waitFor(t, func() bool { _, ok := got.get("binary_b64"); return ok })
	if _, has := got.get("download_url"); has {
		t.Errorf("旧 Agent 不应收 download_url")
	}
	if b64, _ := got.get("binary_b64"); b64.(string) == "" {
		t.Error("降级路径应携带内联 binary_b64")
	}
}

// 没配 ExternalURL、这条连接也没留下可信的地址:拼不出下载地址就降级内联,不下发一个空的或猜的地址。
func TestUpdateApplyFallsBackToInlineWithoutAKnownOrigin(t *testing.T) {
	relay, srv, repo := newUpdateTestRelay(t)
	if _, _, err := repo.Save("v4.7.1", strings.NewReader("inline-bin-content")); err != nil {
		t.Fatal(err)
	}

	got := &updatePayloadSink{m: map[string]any{}}
	startUpdateCapAgent(t, srv, "dl-agent", []string{"update", "update_dl"}, got)
	waitFor(t, func() bool { return len(relay.agents.Snapshot()) > 0 })
	if conn := relay.agents.Conn("dl-agent"); conn != nil {
		conn.origin = ""
	}
	// 改完过一把注册表的写锁:后面读它的 HTTP 处理协程走的是同一把锁的读锁,竞态检测器认这条先后关系
	// (「我先写、再发请求、它后读」这种只靠网络保证的先后,检测器不认,会报数据竞争)。
	relay.agents.mu.Lock()
	relay.agents.mu.Unlock()

	resp, err := http.Post(srv.URL+"/api/updates/apply", "application/json",
		strings.NewReader(`{"agent_id":"dl-agent","version":"v4.7.1","mode":"download"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("apply 应 202,实际 %d", resp.StatusCode)
	}

	waitFor(t, func() bool { _, ok := got.get("binary_b64"); return ok })
	if _, has := got.get("download_url"); has {
		t.Error("拼不出 Agent 连得上的地址时不应下发 download_url")
	}
	if b64, _ := got.get("binary_b64"); b64.(string) == "" {
		t.Error("降级路径应携带内联 binary_b64")
	}
}

func TestRelayDownloadURLDerivation(t *testing.T) {
	const want = "https://relay.example.com/rmm/api/updates/download?version=v1.0.0"
	// ExternalURL 优先,不看连接
	r := &Relay{cfg: Config{ExternalURL: "https://relay.example.com/rmm"}}
	if got := r.relayDownloadURL(nil, "v1.0.0"); got != want {
		t.Errorf("ExternalURL 推导不符: %s", got)
	}
	if got := r.relayDownloadURL(&wsConn{origin: "http://10.0.0.9:7780"}, "v1.0.0"); got != want {
		t.Errorf("配了 ExternalURL 就不该看连接地址: %s", got)
	}
	// 没配 ExternalURL:按这个 Agent 自己连进来用的地址
	r2 := &Relay{cfg: Config{}}
	if got := r2.relayDownloadURL(&wsConn{origin: "https://203.0.113.99"}, "v2.0.0"); got != "https://203.0.113.99/api/updates/download?version=v2.0.0" {
		t.Errorf("按连接地址推导不符: %s", got)
	}
	// Agent 不在线 / 它的连接没留下可信的地址:回空串(调用方降级内联),不猜
	if got := r2.relayDownloadURL(nil, "v3.0.0"); got != "" {
		t.Errorf("没有连接应回空串,实际: %s", got)
	}
	if got := r2.relayDownloadURL(&wsConn{}, "v3.0.0"); got != "" {
		t.Errorf("连接没留下地址应回空串,实际: %s", got)
	}
}

func TestRequestOrigin(t *testing.T) {
	cases := []struct {
		name, host, fwdProto, fwdHost, want string
		tls                                 bool
	}{
		{"直连 http", "10.1.2.3:7780", "", "", "http://10.1.2.3:7780", false},
		{"TLS 直连", "relay.example.com", "", "", "https://relay.example.com", true},
		{"反代声明 https", "relay.example.com", "https", "", "https://relay.example.com", false},
		{"反代头不是 https 就按 http", "relay.example.com", "http, https", "", "http://relay.example.com", false},
		{"X-Forwarded-Host 不取", "10.1.2.3:7780", "", "203.0.113.99", "http://10.1.2.3:7780", false},
		{"Host 不像主机名", "relay example.com", "", "", "", false},
		{"Host 为空", "", "", "", "", false},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1/x", nil)
		req.Host = c.host
		if c.fwdProto != "" {
			req.Header.Set("X-Forwarded-Proto", c.fwdProto)
		}
		if c.fwdHost != "" {
			req.Header.Set("X-Forwarded-Host", c.fwdHost)
		}
		if c.tls {
			req.TLS = &tls.ConnectionState{}
		}
		if got := requestOrigin(req); got != c.want {
			t.Errorf("%s: requestOrigin = %q, want %q", c.name, got, c.want)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("等待条件超时")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
