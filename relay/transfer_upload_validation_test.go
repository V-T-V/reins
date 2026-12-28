package main

// /api/transfer/upload 入口对请求参数的校验 + 对 Agent 回报内容的健壮性。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// uploadAgentSpy 真 WS fake Agent:收 init(记录下来)→ 回 ready;收完二进制帧回 complete。
// completeSHA 非空时原样放进 complete(Agent 回报内容不可信的用例),为空则回真实摘要。
type uploadAgentSpy struct {
	mu       sync.Mutex
	inits    []proto.FileTransferInit
	gotBytes []byte
}

func startUploadSpy(t *testing.T, srv *httptest.Server, agentID, completeSHA string) *uploadAgentSpy {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, strings.Replace(srv.URL+"/agent", "http://", "ws://", 1), nil) //nolint:bodyclose // 成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("agent 连接失败: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	conn.SetReadLimit(1 << 20)
	regEnv, _ := proto.NewEnvelope(proto.TypeRegister, agentID, "relay", proto.Register{
		AgentID: agentID, Hostname: "spy-host", OS: "linux/amd64", Capabilities: []string{"file"},
	})
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(regEnv)); err != nil {
		t.Fatal(err)
	}
	spy := &uploadAgentSpy{}
	go func() {
		for {
			mt, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			switch mt {
			case websocket.MessageText:
				var env proto.Envelope
				if json.Unmarshal(data, &env) != nil || env.Type != proto.TypeFileTransferInit {
					continue
				}
				var init proto.FileTransferInit
				if err := env.Decode(&init); err != nil {
					continue
				}
				spy.mu.Lock()
				spy.inits = append(spy.inits, init)
				spy.mu.Unlock()
				readyEnv, _ := proto.NewEnvelope(proto.TypeFileTransferReady, agentID, "relay",
					proto.FileTransferReady{TransferID: init.TransferID, Accepted: true})
				_ = conn.Write(ctx, websocket.MessageText, mustJSON(readyEnv))
			case websocket.MessageBinary:
				transferID, isLast, payload, perr := proto.ParseBinaryFrame(data)
				if perr != nil {
					return
				}
				spy.mu.Lock()
				spy.gotBytes = append(spy.gotBytes, payload...)
				buf := append([]byte{}, spy.gotBytes...)
				spy.mu.Unlock()
				if !isLast {
					continue
				}
				sum := sha256.Sum256(buf)
				reported := completeSHA
				if reported == "" {
					reported = hex.EncodeToString(sum[:])
				}
				compEnv, _ := proto.NewEnvelope(proto.TypeFileTransferComplete, agentID, "relay",
					proto.FileTransferComplete{TransferID: transferID, Success: true, SHA256Actual: reported, Bytes: int64(len(buf))})
				_ = conn.Write(ctx, websocket.MessageText, mustJSON(compEnv))
			}
		}
	}()
	return spy
}

func (s *uploadAgentSpy) initCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inits)
}

func (s *uploadAgentSpy) lastInit() proto.FileTransferInit {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.inits) == 0 {
		return proto.FileTransferInit{}
	}
	return s.inits[len(s.inits)-1]
}

func postUpload(t *testing.T, srv *httptest.Server, agentID, transferID, shaParam string, content []byte) (int, string) {
	t.Helper()
	q := "agent_id=" + agentID + "&path=ws%2Fblob.bin&transfer_id=" + transferID + "&size=" + strconv.FormatInt(int64(len(content)), 10)
	if shaParam != "" {
		q += "&sha256=" + shaParam
	}
	resp, err := http.Post(srv.URL+"/api/transfer/upload?"+q, "application/octet-stream", strings.NewReader(string(content)))
	if err != nil {
		return 0, "POST 失败: " + err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// newUploadRelay 起 Relay(开发模式、随机端口)+ 测试 HTTP 服务器;收尾时关掉它。
func newUploadRelay(t *testing.T) (*Relay, *httptest.Server) {
	t.Helper()
	relay := NewRelay(Config{Dev: true, Addr: ":0"})
	mux := http.NewServeMux()
	relay.registerHTTP(mux)
	mux.HandleFunc("/agent", relay.handleAgentWS)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		// 先掐掉还连着的客户端:挂在 ctx.Done 上的处理函数随之返回。Close 要等所有处理函数都返回——
		// 处理函数卡死时(回归)别让整包测试跟着挂到 go test 的超时:记一行,泄漏这个测试服务器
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
	return relay, srv
}

// TestTransferUploadRejectsMalformedSHA256 实证(修前红):?sha256= 不校验就透传进 Agent 的
// 上传 init。Agent 侧拿它与实际摘要比对并在失败日志里定长切片——畸形值一路走到 Agent 才出
// 问题(见 agent/filetransfer_integrity_test.go:短于 16 字符时 panic、会话与路径占用泄漏)。
// 入口直接拒绝:非 64 位十六进制一律 400,Agent 不收到 init。
func TestTransferUploadRejectsMalformedSHA256(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startUploadSpy(t, srv, "spy-sha", "")
	waitAgentsOnline(t, srv, "spy-sha")
	content := []byte("payload for relay-side sha validation")

	for _, bad := range []string{"abc", strings.Repeat("0", 63), strings.Repeat("z", 64), "0x" + strings.Repeat("0", 62), "abc def"} {
		code, body := postUpload(t, srv, "spy-sha", "bad-"+strconv.Itoa(len(bad)), bad, content)
		if code != http.StatusBadRequest {
			t.Errorf("sha256=%q 应 400,实际 %d: %s", bad, code, body)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if n := spy.initCount(); n != 0 {
		t.Errorf("畸形摘要的请求不该走到 Agent(收到 %d 个 init)", n)
	}

	// 64 位大写十六进制是合法写法:接受,并归一成小写透传(Agent 比对区分大小写)
	sum := sha256.Sum256(content)
	code, body := postUpload(t, srv, "spy-sha", "upper-1", strings.ToUpper(hex.EncodeToString(sum[:])), content)
	if code != http.StatusOK {
		t.Fatalf("大写摘要应 200,实际 %d: %s", code, body)
	}
	if got := spy.lastInit().SHA256; got != hex.EncodeToString(sum[:]) {
		t.Errorf("透传给 Agent 的摘要应是小写,实际 %q", got)
	}
	// 不带摘要(旧行为)照常
	if code, body := postUpload(t, srv, "spy-sha", "none-1", "", content); code != http.StatusOK {
		t.Fatalf("不带摘要应 200,实际 %d: %s", code, body)
	}
}

// TestTransferUploadSurvivesAgentReportedShortSHA:Agent 回报的 sha256_actual 畸形时,Relay 的
// 上传处理不该 panic(实证修前红:定长切片越界 → net/http recover 并掐断连接,客户端拿到 EOF)。
func TestTransferUploadSurvivesAgentReportedShortSHA(t *testing.T) {
	_, srv := newUploadRelay(t)
	startUploadSpy(t, srv, "spy-short", "x")
	waitAgentsOnline(t, srv, "spy-short")

	code, body := postUpload(t, srv, "spy-short", "short-1", "", []byte("payload"))
	if code != http.StatusOK {
		t.Fatalf("Agent 回报畸形摘要时 Relay 也应正常收尾,实际 %d: %s", code, body)
	}
	var result struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal([]byte(body), &result); err != nil {
		t.Fatalf("响应不是 JSON: %v (%s)", err, body)
	}
	if result.SHA256 != "x" {
		t.Errorf("响应应原样带回 Agent 报的摘要,实际 %q", result.SHA256)
	}
}

// waitAgentsOnline:等 fake Agent 完成注册。
func waitAgentsOnline(t *testing.T, srv *httptest.Server, agentID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(srv.URL + "/api/agents")
		if err == nil {
			var list struct {
				Agents []proto.Register `json:"agents"`
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if json.Unmarshal(body, &list) == nil {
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
