package main

// 上传在请求体读完之前被拒(入口的 4xx / 5xx、Agent 回 ready 不接受、转发到一半失败)时,应答要让客户端读得到。
//
// net/http 在处理函数返回之后最多只替它读 256 KB 的请求体;多出来的还在路上时连接被带 RST 关掉——浏览器里的
// XHR / fetch 只看到「网络错误」,读不到 Relay 给的状态码和原因(第五轮第三十八批;真机:300 KB 的文件、目标目录
// 不存在,Chromium 里是 net::ERR_CONNECTION_RESET,curl 拿得到 500 的 JSON)。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// uploadReadProbe 换在处理函数前面,数「处理函数自己读了多少请求体、读到 EOF 没有」。
// net/http 在处理函数返回之后替它读的那 256 KB 不经过这里——那一段正是浏览器看不到应答的原因。
type uploadReadProbe struct {
	rc   io.ReadCloser
	n    int64
	eof  bool // 读到了 EOF:请求体被处理函数读完了
	stop bool // 读出错(客户端走了):剩下的不用再替它读
}

func (p *uploadReadProbe) Read(b []byte) (int, error) {
	n, err := p.rc.Read(b)
	p.n += int64(n)
	switch err {
	case nil:
	case io.EOF:
		p.eof = true
	default:
		p.stop = true
	}
	return n, err
}

func (p *uploadReadProbe) Close() error { return p.rc.Close() }

// uploadStatusRecorder 记下处理函数写的第一个状态码。
type uploadStatusRecorder struct {
	http.ResponseWriter
	status int
}

func (u *uploadStatusRecorder) WriteHeader(code int) {
	if u.status == 0 {
		u.status = code
	}
	u.ResponseWriter.WriteHeader(code)
}

func (u *uploadStatusRecorder) Write(b []byte) (int, error) {
	if u.status == 0 {
		u.status = http.StatusOK
	}
	return u.ResponseWriter.Write(b)
}

// Flush / Unwrap:别挡住 http.ResponseController —— 生产代码把读超时设在连接上,这一层不放行就设不上
// (变异体试出来的:不写 Unwrap 时「替读没有时间预算」的变异体杀不掉)。
func (u *uploadStatusRecorder) Flush() {
	if f, ok := u.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (u *uploadStatusRecorder) Unwrap() http.ResponseWriter { return u.ResponseWriter }

type uploadProbeResult struct {
	n      int64
	eof    bool
	stop   bool
	status int
}

// newDrainRelay 起 Relay + 测试服务器;每个上传请求的请求体换成探针,处理函数返回时把读数送进 results。
func newDrainRelay(t *testing.T, cfg Config) (*httptest.Server, <-chan uploadProbeResult) {
	t.Helper()
	relay := NewRelay(cfg)
	mux := http.NewServeMux()
	relay.registerHTTP(mux)
	mux.HandleFunc("/agent", relay.handleAgentWS)
	results := make(chan uploadProbeResult, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/transfer/upload" || r.Method != http.MethodPost {
			mux.ServeHTTP(w, r)
			return
		}
		p := &uploadReadProbe{rc: r.Body}
		r.Body = p
		rec := &uploadStatusRecorder{ResponseWriter: w}
		mux.ServeHTTP(rec, r)
		results <- uploadProbeResult{n: p.n, eof: p.eof, stop: p.stop, status: rec.status}
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		closed := make(chan struct{})
		go func() {
			srv.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Log("httptest.Server.Close 10 秒没有返回:有处理函数卡住了,泄漏这个测试服务器")
		}
	})
	return srv, results
}

// startRefusingUploadSpy 收到上传 init 就回「不接受」(Reason / Refuse 由调用方给)的 fake Agent。
func startRefusingUploadSpy(t *testing.T, srv *httptest.Server, agentID, refuse, reason string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, strings.Replace(srv.URL+"/agent", "http://", "ws://", 1), nil) //nolint:bodyclose // 成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("agent 连接失败: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	regEnv, _ := proto.NewEnvelope(proto.TypeRegister, agentID, "relay", proto.Register{
		AgentID: agentID, Hostname: "spy-host", OS: "linux/amd64", Capabilities: []string{"file"},
	})
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(regEnv)); err != nil {
		t.Fatal(err)
	}
	refusingUploadLoop(t, conn, agentID, refuse, reason)
}

// refusingUploadLoop 在一条已注册的连接上:收到上传 init 就回「不接受」(Reason / Refuse 由调用方给)。
func refusingUploadLoop(t *testing.T, conn *websocket.Conn, agentID, refuse, reason string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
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
			if json.Unmarshal(data, &env) != nil || env.Type != proto.TypeFileTransferInit {
				continue
			}
			var init proto.FileTransferInit
			if err := env.Decode(&init); err != nil {
				continue
			}
			readyEnv, _ := proto.NewEnvelope(proto.TypeFileTransferReady, agentID, "relay",
				proto.FileTransferReady{TransferID: init.TransferID, Accepted: false, Refuse: refuse, Reason: reason})
			_ = conn.Write(ctx, websocket.MessageText, mustJSON(readyEnv))
		}
	}()
}

// postUploadRaw 发一次上传:body 原样、Content-Length 由 bytes.Reader 给出;返回状态码与应答体。
func postUploadRaw(t *testing.T, srv *httptest.Server, query, token string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/transfer/upload?"+query, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("POST 失败: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// postUploadBestEffort 同 postUploadRaw,但客户端拿不到应答(连接被关)也不让用例失败:调用方只看服务端的读数。
func postUploadBestEffort(t *testing.T, srv *httptest.Server, query, token string, body []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/transfer/upload?"+query, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
}

// TestUploadRefusalDrainsRequestBodyBeforeAnswering 上传被拒时(Relay 入口的 4xx / 5xx、Agent 不接受、没通过鉴权),
// 处理函数要把请求体读完再返回——否则浏览器只看到「网络错误」。
//
// 修前红:处理函数一个字节都没读就返回(读数 0 / 600 KB)。
func TestUploadRefusalDrainsRequestBodyBeforeAnswering(t *testing.T) {
	srv, results := newDrainRelay(t, Config{Dev: true, Addr: ":0"})
	startRefusingUploadSpy(t, srv, "spy-refuse", proto.RefuseIO, "打开文件失败: 目标目录不存在")
	waitAgentsOnline(t, srv, "spy-refuse")
	body := bytes.Repeat([]byte("x"), 600<<10) // 比 net/http 替处理函数读的 256 KB 多

	cases := []struct {
		name   string
		query  string
		status int
		has    string
	}{
		{"Agent 不接受", "agent_id=spy-refuse&path=ws%2Fblob.bin&transfer_id=ref-agent", http.StatusInternalServerError, "目标目录不存在"},
		{"Agent 不在线", "agent_id=nobody-home&path=ws%2Fblob.bin&transfer_id=ref-offline", http.StatusNotFound, "不在线"},
		{"sha256 写错", "agent_id=spy-refuse&path=ws%2Fblob.bin&transfer_id=ref-sha&sha256=abc", http.StatusBadRequest, "64 位十六进制"},
		{"缺 path", "agent_id=spy-refuse&transfer_id=ref-nopath", http.StatusBadRequest, "不能为空"},
	}
	for _, c := range cases {
		code, respBody := postUploadRaw(t, srv, c.query, "", body)
		if code != c.status || !strings.Contains(respBody, c.has) {
			t.Errorf("%s: 应 %d 且带「%s」,实际 %d: %.200s", c.name, c.status, c.has, code, respBody)
		}
		got := <-results
		if got.status != code {
			t.Errorf("%s: 探针记的状态码 %d 与客户端收到的 %d 不一致", c.name, got.status, code)
		}
		if !got.eof {
			t.Errorf("%s: 处理函数返回时请求体还没读完(处理函数自己读了 %d / %d 字节)——多出来的还在路上时连接会被带 RST 关掉,浏览器只看到「网络错误」", c.name, got.n, len(body))
		}
	}

	// token 模式的 Relay。
	authSrv, authResults := newDrainRelay(t, Config{Addr: ":0", Token: isoTokenCfg})
	code, respBody := postUploadRaw(t, authSrv, "agent_id=any&path=ws%2Fblob.bin&transfer_id=ref-auth", "wrong-token", body)
	if code != http.StatusUnauthorized {
		t.Fatalf("错 token 应 401,实际 %d: %.200s", code, respBody)
	}
	if got := <-authResults; !got.eof {
		t.Errorf("401: 处理函数返回时请求体还没读完(%d / %d 字节)", got.n, len(body))
	}
	// 正确的 token + Agent 不接受(路径策略):2 MB,比「没通过鉴权」的预算(1 MB)大——Agent 的拒绝给的是完整预算。
	// token 模式下 Agent 自己也要带 token 拨号。
	refusingUploadLoop(t, isoDial(t, authSrv, isoAdmin, "spy-auth", nil), "spy-auth", proto.RefusePolicy, "路径策略拒绝")
	waitAgentOnlineToken(t, authSrv, "spy-auth", isoAdmin)
	big := bytes.Repeat([]byte("y"), 2<<20)
	code, respBody = postUploadRaw(t, authSrv, "agent_id=spy-auth&path=ws%2Fblob.bin&transfer_id=ref-auth-2", isoAdmin, big)
	if code != http.StatusForbidden || !strings.Contains(respBody, "路径策略拒绝") {
		t.Errorf("策略拒绝应 403 且带原因,实际 %d: %.200s", code, respBody)
	}
	if got := <-authResults; !got.eof {
		t.Errorf("403(Agent 拒绝): 处理函数返回时请求体还没读完(%d / %d 字节)", got.n, len(big))
	}
	// 别的租户的操作员往 admin 域的 Agent 上传:归属校验拒绝(没到 Agent)——600 KB 在小预算之内,同样读完
	code, respBody = postUploadRaw(t, authSrv, "agent_id=spy-auth&path=ws%2Fblob.bin&transfer_id=ref-auth-3", isoAcmeOp, body)
	if code != http.StatusForbidden {
		t.Errorf("跨租户上传应 403,实际 %d: %.200s", code, respBody)
	}
	if got := <-authResults; !got.eof {
		t.Errorf("403(归属校验): 处理函数返回时请求体还没读完(%d / %d 字节)", got.n, len(body))
	}
	// 同样是归属校验拒绝、请求体 2 MB:只替读小预算(1 MB)就应答——没通过鉴权的请求不值得陪它读完
	// (此时客户端可能先撞上连接被关,拿不到应答:只看服务端的读数)
	postUploadBestEffort(t, authSrv, "agent_id=spy-auth&path=ws%2Fblob.bin&transfer_id=ref-auth-4", isoAcmeOp, big)
	if got := <-authResults; got.eof || got.status != http.StatusForbidden || got.n > uploadDrainAnonBytes {
		t.Errorf("归属校验拒绝 + 2 MB:应在小预算(%d 字节)内停下,实际读了 %d 字节(eof=%v,status=%d)", uploadDrainAnonBytes, got.n, got.eof, got.status)
	}
}

// waitAgentOnlineToken 等 fake Agent 注册(token 模式的 Relay 要带 token 才查得到清单)。
func waitAgentOnlineToken(t *testing.T, srv *httptest.Server, agentID, token string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/agents", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := (&http.Client{}).Do(req)
		if err == nil {
			var list struct {
				Agents []proto.Register `json:"agents"`
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if json.Unmarshal(raw, &list) == nil {
				for _, a := range list.Agents {
					if a.AgentID == agentID {
						return
					}
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("agent %s 未上线", agentID)
}

// TestUploadAcceptedStillStreamsToAgent 顺利的上传不受影响:请求体原样到 Agent、200(回归对照)。
func TestUploadAcceptedStillStreamsToAgent(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startUploadSpy(t, srv, "spy-ok", "")
	waitAgentsOnline(t, srv, "spy-ok")
	content := bytes.Repeat([]byte("z"), 600<<10)
	code, body := postUpload(t, srv, "spy-ok", "ok-1", "", content)
	if code != http.StatusOK {
		t.Fatalf("顺利的上传应 200,实际 %d: %s", code, body)
	}
	spy.mu.Lock()
	got := len(spy.gotBytes)
	spy.mu.Unlock()
	if got != len(content) {
		t.Errorf("Agent 收到 %d 字节,应为 %d", got, len(content))
	}
}
