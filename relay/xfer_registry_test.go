package main

// 传输 / 隧道的通道登记表(第五轮第五批)。用例都是真 Relay + 真 WebSocket + 假 Agent。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/internal/wsx"
	"github.com/V-T-V/reins/proto"
)

// holdingAgent 真 WS 假 Agent,能把一次传输 / 隧道停在「进行中」,好让测试并发地发起第二个请求:
//   - 下载方向的 init:回 ready,数据要等 release 关闭才发(payload,然后 isLast;setStreamDownloads 之后连发不停);
//   - 上传方向的 init:回 ready,收完帧回 complete(与 uploadAgentSpy 相同);
//   - tunnel_open:回 ready;earlyData 非空就紧接着立刻发(模拟远端一连上就说话:SSH 的横幅之类);
//     first 关闭时发 firstData,release 关闭时发 payload。
//
// 三道闸(设了之后的请求才受影响,close 返回的通道放行):
//   - setHoldReady:传输 init 不回 ready——考「Agent 在回 ready 之前断线」(上传 / 下载各一条用例);
//   - setHoldTunnelReady:tunnel_open 不回 ready——同上,考开隧道;
//   - setHoldComplete:收完上传的数据不回 complete——考「Agent 的校验结果没回来就断线」。
type holdingAgent struct {
	conn          *websocket.Conn
	agentID       string
	downloadInits chan string
	tunnelOpens   chan string
	first         chan struct{}
	release       chan struct{}
	payload       []byte
	firstData     []byte
	earlyData     []byte

	inits      chan string                   // 收到的每个传输 init 的 transfer_id(上传 / 下载都算)
	lastFrames chan string                   // 收到 isLast 帧的 transfer_id(上传的数据已到齐,还没回 complete)
	cancels    chan proto.FileTransferCancel // Relay 发来的取消信令(客户端的上传流断了)

	tunnelFrames    chan string // 收到的隧道数据帧的内容(控制台经 Relay 发来的),按到达顺序;满了就丢
	mu              sync.Mutex
	holdReady       chan struct{}
	holdTunnelReady chan struct{}
	holdComplete    chan struct{}
	dropAfterData   chan struct{}            // 下载的数据帧发完之后等它关闭,然后断线、不发 isLast(见 setDropAfterData)
	resumeOffset    int64                    // 上传方向的 ready 报的续传偏移(见 setResumeOffset)
	closed          []string                 // Relay 让它关掉的 tunnel_id
	refuse          *proto.FileTransferReady // 设了之后的传输 init 一律回这份 ready(拒绝场景;TransferID 按实际的填)
	// streamDownloads 下载的数据连发不停(见 setStreamDownloads)。
	streamDownloads bool
	stopStream      chan struct{}
}

// setStreamDownloads 之后的下载不是「发一大包就完」:release 之后把 payload 一帧一帧连发,直到 Relay 取消、
// 连接断开,或者返回的通道关闭。回环的套接字缓冲能吞下多少字节,各平台、各时刻都不一样——想靠「一大包把缓冲
// 堵住、写卡在中途」来考「客户端中途走了」,在 Windows 上 300 次里有 3 次整包都被内核收下了,处理函数把数据
// 写完、记成成功(从 Relay 这头看确实传完了),用例的前提就不成立(2026-12-24)。
func (h *holdingAgent) setStreamDownloads() chan struct{} {
	stop := make(chan struct{})
	h.mu.Lock()
	h.streamDownloads, h.stopStream = true, stop
	h.mu.Unlock()
	return stop
}

// streamDownload 连发下载的数据帧:每 2 毫秒一帧,直到 stop 关闭或写失败。
func (h *holdingAgent) streamDownload(id string, payload []byte, stop <-chan struct{}) {
	frame := proto.BuildBinaryFrame(id, false, payload)
	for {
		select {
		case <-stop:
			return
		default:
		}
		if h.conn.Write(context.Background(), websocket.MessageBinary, frame) != nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// setDropAfterData 之后的下载:数据帧发完之后不发 isLast,等返回的通道关闭就断线——考「Agent 在下载途中断线」。
func (h *holdingAgent) setDropAfterData() chan struct{} {
	return h.setGate(&h.dropAfterData)
}

func (h *holdingAgent) dropGate() chan struct{} {
	return h.gateOf(&h.dropAfterData)
}

// setResumeOffset 之后上传方向的 ready 报这个续传偏移(像磁盘上已有半成品的样子)。
func (h *holdingAgent) setResumeOffset(n int64) {
	h.mu.Lock()
	h.resumeOffset = n
	h.mu.Unlock()
}

func (h *holdingAgent) readyResume() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resumeOffset
}

// setRefuse 之后的传输 init 不回「接受」,回这份 ready——考「Agent 拒绝时 Relay 回什么状态码」。
func (h *holdingAgent) setRefuse(r proto.FileTransferReady) {
	h.mu.Lock()
	h.refuse = &r
	h.mu.Unlock()
}

func (h *holdingAgent) currentRefuse() *proto.FileTransferReady {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.refuse
}

// closedTunnels Relay 到目前为止让 Agent 关掉的 tunnel_id。
func (h *holdingAgent) closedTunnels() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.closed...)
}

// sendTunnelFrames 给一条隧道连发 n 帧(每帧 size 字节)。
func (h *holdingAgent) sendTunnelFrames(tunnelID string, n, size int) {
	for i := 0; i < n; i++ {
		_ = h.conn.Write(context.Background(), websocket.MessageBinary,
			proto.BuildTunnelFrame(proto.ChanTypeTunnelData, tunnelID, 0, make([]byte, size)))
	}
}

// floodTunnel 不停地往一条隧道发帧(每 2 毫秒一帧,32KB),直到 stop 关闭;连接断了就停。
func (h *holdingAgent) floodTunnel(tunnelID string, stop <-chan struct{}) {
	frame := proto.BuildTunnelFrame(proto.ChanTypeTunnelData, tunnelID, 0, make([]byte, 32*1024))
	for {
		select {
		case <-stop:
			return
		default:
		}
		if h.conn.Write(context.Background(), websocket.MessageBinary, frame) != nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// setHoldReady 之后的传输 init 不回 ready;close 返回的通道才回。
func (h *holdingAgent) setHoldReady() chan struct{} {
	return h.setGate(&h.holdReady)
}

// setHoldTunnelReady 之后的 tunnel_open 不回 ready;close 返回的通道才回——考「Agent 回 ready 之前断线」。
func (h *holdingAgent) setHoldTunnelReady() chan struct{} {
	return h.setGate(&h.holdTunnelReady)
}

// setHoldComplete 之后收到的 isLast 帧先不回 complete;close 返回的通道才回——考「Agent 校验结果没回来就断线」。
func (h *holdingAgent) setHoldComplete() chan struct{} {
	return h.setGate(&h.holdComplete)
}

func (h *holdingAgent) setGate(slot *chan struct{}) chan struct{} {
	ch := make(chan struct{})
	h.mu.Lock()
	*slot = ch
	h.mu.Unlock()
	return ch
}

func (h *holdingAgent) readyGate() chan struct{} {
	return h.gateOf(&h.holdReady)
}

func (h *holdingAgent) tunnelReadyGate() chan struct{} {
	return h.gateOf(&h.holdTunnelReady)
}

func (h *holdingAgent) completeGate() chan struct{} {
	return h.gateOf(&h.holdComplete)
}

func (h *holdingAgent) gateOf(slot *chan struct{}) chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return *slot
}

func startHoldingAgent(t *testing.T, srv *httptest.Server, agentID string, payload, first, early []byte) *holdingAgent {
	t.Helper()
	return startHoldingAgentWith(t, srv, agentID, []string{"file", "tunnel"}, payload, first, early)
}

// startHoldingAgentWith 同上,能力清单由用例给(分片下载要 xfer_offset)。
func startHoldingAgentWith(t *testing.T, srv *httptest.Server, agentID string, capabilities []string, payload, first, early []byte) *holdingAgent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, strings.Replace(srv.URL+"/agent", "http://", "ws://", 1), nil) //nolint:bodyclose // 成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("agent 连接失败: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	conn.SetReadLimit(1 << 20)
	regEnv, _ := proto.NewEnvelope(proto.TypeRegister, agentID, "relay", proto.Register{
		AgentID: agentID, Hostname: "holding-host", OS: "linux/amd64", Capabilities: capabilities,
	})
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(regEnv)); err != nil {
		t.Fatal(err)
	}
	h := &holdingAgent{
		conn: conn, agentID: agentID,
		downloadInits: make(chan string, 16), tunnelOpens: make(chan string, 16),
		inits: make(chan string, 16), lastFrames: make(chan string, 16),
		cancels: make(chan proto.FileTransferCancel, 16), tunnelFrames: make(chan string, 64),
		first: make(chan struct{}), release: make(chan struct{}),
		payload: payload, firstData: first, earlyData: early,
	}
	go func() {
		uploaded := map[string][]byte{} // 只在这个 goroutine 里用
		for {
			mt, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			switch mt {
			case websocket.MessageText:
				var env proto.Envelope
				if json.Unmarshal(data, &env) != nil {
					continue
				}
				switch env.Type {
				case proto.TypeFileTransferInit:
					var init proto.FileTransferInit
					if env.Decode(&init) != nil {
						continue
					}
					h.inits <- init.TransferID
					if refused := h.currentRefuse(); refused != nil {
						ready := *refused
						ready.TransferID = init.TransferID
						readyEnv, _ := proto.NewEnvelope(proto.TypeFileTransferReady, agentID, "relay", ready)
						_ = conn.Write(ctx, websocket.MessageText, mustJSON(readyEnv))
						break
					}
					// 下载方向的 ready 带上文件大小(真 Agent 报的是整个文件的大小;这里就是 payload 的长度);
					// 上传方向带上设过的续传偏移
					readySize, readyResume := int64(0), int64(0)
					if init.Direction == "download" {
						readySize = int64(len(h.payload))
					} else {
						readyResume = h.readyResume()
					}
					sendReady := func(id string) {
						readyEnv, _ := proto.NewEnvelope(proto.TypeFileTransferReady, agentID, "relay", proto.FileTransferReady{
							TransferID: id, Accepted: true, Size: readySize, ResumeOffset: readyResume})
						_ = conn.Write(ctx, websocket.MessageText, mustJSON(readyEnv))
					}
					if gate := h.readyGate(); gate != nil {
						go func(id string) {
							<-gate
							sendReady(id)
						}(init.TransferID)
					} else {
						sendReady(init.TransferID)
					}
					if init.Direction == "download" {
						h.downloadInits <- init.TransferID
						h.mu.Lock()
						stream, stop := h.streamDownloads, h.stopStream
						h.mu.Unlock()
						go func(id string) {
							<-h.release
							if stream {
								h.streamDownload(id, h.payload, stop)
								return
							}
							_ = conn.Write(ctx, websocket.MessageBinary, proto.BuildBinaryFrame(id, false, h.payload))
							if gate := h.dropGate(); gate != nil {
								<-gate
								conn.CloseNow() // 断线,而且没有发 isLast
								return
							}
							_ = conn.Write(ctx, websocket.MessageBinary, proto.BuildBinaryFrame(id, true, nil))
						}(init.TransferID)
					}
				case proto.TypeTunnelOpen:
					var open proto.TunnelOpen
					if env.Decode(&open) != nil {
						continue
					}
					sendReady := func() {
						readyEnv, _ := proto.NewEnvelope(proto.TypeTunnelReady, agentID, "relay", proto.TunnelReady{TunnelID: open.TunnelID, Accepted: true})
						_ = conn.Write(ctx, websocket.MessageText, mustJSON(readyEnv))
					}
					if gate := h.tunnelReadyGate(); gate != nil {
						go func() {
							<-gate
							sendReady()
						}()
					} else {
						sendReady()
					}
					h.tunnelOpens <- open.TunnelID
					if len(h.earlyData) > 0 {
						_ = conn.Write(ctx, websocket.MessageBinary, proto.BuildTunnelFrame(proto.ChanTypeTunnelData, open.TunnelID, 0, h.earlyData))
					}
					if len(h.firstData) > 0 {
						go func(id string) {
							<-h.first
							_ = conn.Write(ctx, websocket.MessageBinary, proto.BuildTunnelFrame(proto.ChanTypeTunnelData, id, 0, h.firstData))
						}(open.TunnelID)
					}
					if len(h.payload) > 0 {
						go func(id string) {
							<-h.release
							_ = conn.Write(ctx, websocket.MessageBinary, proto.BuildTunnelFrame(proto.ChanTypeTunnelData, id, 0, h.payload))
						}(open.TunnelID)
					}
				case proto.TypeFileTransferCancel:
					// 客户端的上传流断了:Relay 让 Agent 停下这次传输
					var cancel proto.FileTransferCancel
					if env.Decode(&cancel) == nil {
						h.cancels <- cancel
					}
				case proto.TypeTunnelClose:
					// Relay 让 Agent 关隧道(控制台调了 close / 长时间没有轮询流)
					var tc proto.TunnelClose
					if env.Decode(&tc) == nil {
						h.mu.Lock()
						h.closed = append(h.closed, tc.TunnelID)
						h.mu.Unlock()
					}
				}
			case websocket.MessageBinary:
				if proto.IsTunnelFrame(data) {
					// 隧道数据帧(控制台经 Relay 发来的):只记内容。原先按文件帧去解析,解析不了就让读循环退出
					if _, _, _, payload, terr := proto.ParseTunnelFrame(data); terr == nil {
						select {
						case h.tunnelFrames <- string(payload):
						default:
						}
					}
					continue
				}
				transferID, isLast, payload, perr := proto.ParseBinaryFrame(data)
				if perr != nil {
					return
				}
				uploaded[transferID] = append(uploaded[transferID], payload...)
				if !isLast {
					continue
				}
				h.lastFrames <- transferID
				// 在这个 goroutine 里把要校验的内容拷出来:下面那个协程不再碰 uploaded
				buf := append([]byte(nil), uploaded[transferID]...)
				sendComplete := func() {
					sum := sha256.Sum256(buf)
					compEnv, _ := proto.NewEnvelope(proto.TypeFileTransferComplete, agentID, "relay",
						proto.FileTransferComplete{TransferID: transferID, Success: true, SHA256Actual: hex.EncodeToString(sum[:]), Bytes: int64(len(buf))})
					_ = conn.Write(ctx, websocket.MessageText, mustJSON(compEnv))
				}
				if gate := h.completeGate(); gate != nil {
					go func() {
						<-gate
						sendComplete()
					}()
				} else {
					sendComplete()
				}
			}
		}
	}()
	return h
}

// xferResult 一次下载 / 上传请求的结果。
type xferResult struct {
	code int
	body string
	err  error
}

func (r xferResult) String() string {
	if r.err != nil {
		return fmt.Sprintf("{code:%d err:%v}", r.code, r.err)
	}
	return fmt.Sprintf("{code:%d body:%q}", r.code, r.body)
}

// postDownload 发起下载并读完整个响应。客户端 8 秒超时:通道被顶掉的下载在修前会一直等到 30 分钟超时。
func postDownload(srv *httptest.Server, agentID, transferID string) xferResult {
	q := url.Values{"agent_id": {agentID}, "path": {"ws/blob.bin"}, "transfer_id": {transferID}}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/transfer/download?"+q.Encode(), nil)
	if err != nil {
		return xferResult{err: err}
	}
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return xferResult{err: err}
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(resp.Body)
	return xferResult{code: resp.StatusCode, body: string(body), err: rerr}
}

// startDownload 在另一个 goroutine 里发起下载,结果走 channel 回来。
func startDownload(srv *httptest.Server, agentID, transferID string) <-chan xferResult {
	out := make(chan xferResult, 1)
	go func() { out <- postDownload(srv, agentID, transferID) }()
	return out
}

// postUploadResult 发起上传并读完整个响应(客户端 8 秒超时,同 postDownload)。
func postUploadResult(srv *httptest.Server, agentID, transferID string, content []byte) xferResult {
	q := "agent_id=" + agentID + "&path=ws%2Fblob.bin&transfer_id=" + transferID + "&size=" + strconv.Itoa(len(content))
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/transfer/upload?"+q, strings.NewReader(string(content)))
	if err != nil {
		return xferResult{err: err}
	}
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return xferResult{err: err}
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(resp.Body)
	return xferResult{code: resp.StatusCode, body: string(body), err: rerr}
}

// startUpload 在另一个 goroutine 里发起上传,结果走 channel 回来。
func startUpload(srv *httptest.Server, agentID, transferID string, content []byte) <-chan xferResult {
	out := make(chan xferResult, 1)
	go func() { out <- postUploadResult(srv, agentID, transferID, content) }()
	return out
}

// waitResult 等另一个 goroutine 里的请求结束;超过 d 还没结束就判失败(修前的情形是挂到 30 分钟超时)。
func waitResult(t *testing.T, what string, res <-chan xferResult, d time.Duration) xferResult {
	t.Helper()
	select {
	case got := <-res:
		return got
	case <-time.After(d):
		t.Fatalf("%s:Agent 断线之后请求应结束,一直没结束(修前要挂到 30 分钟超时)", what)
		return xferResult{}
	}
}

// postJSON 发一个 JSON POST,读完响应。
func postJSON(t *testing.T, srv *httptest.Server, path string, body map[string]string) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Post(srv.URL+path, "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("POST %s 失败: %v", path, err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(got)
}

func openTunnel(t *testing.T, srv *httptest.Server, tunnelID, agentID string) (int, string) {
	t.Helper()
	return postJSON(t, srv, "/api/tunnel/open", map[string]string{"tunnel_id": tunnelID, "agent_id": agentID, "network": "tcp", "target": "127.0.0.1:22"})
}

func closeTunnel(t *testing.T, srv *httptest.Server, tunnelID, agentID string) (int, string) {
	t.Helper()
	return postJSON(t, srv, "/api/tunnel/close", map[string]string{"tunnel_id": tunnelID, "agent_id": agentID, "reason": "test"})
}

// pollStatus 只看轮询请求的状态码(拿到响应头就取消)。
func pollStatus(srv *httptest.Server, tunnelID, agentID string) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := url.Values{"tunnel_id": {tunnelID}, "agent_id": {agentID}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/tunnel/poll?"+q.Encode(), nil)
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// pollStream 是一条进行中的轮询流:读到的字节追加进 data,流结束时关闭 done;stop 取消这条请求。
//
// 请求必须能取消:处理函数要是自己不结束(修前的轮询在 Agent 断线后会一直挂着),httptest.Server.Close 会等它等到天荒地老。
type pollStream struct {
	mu     sync.Mutex
	data   []byte
	heads  chan struct{} // 收到响应头(修后的处理函数一进来就刷)时关闭
	done   chan struct{}
	cancel context.CancelFunc
}

func startPoll(t *testing.T, srv *httptest.Server, tunnelID, agentID string) *pollStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ps := &pollStream{heads: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	t.Cleanup(ps.stop) // 用例怎么结束都要把这条流收掉:否则收尾里的 httptest.Server.Close 会一直等它
	go func() {
		defer close(ps.done)
		q := url.Values{"tunnel_id": {tunnelID}, "agent_id": {agentID}}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/tunnel/poll?"+q.Encode(), nil)
		resp, err := (&http.Client{}).Do(req) // 不设超时:流的长短由测试控制(Agent 断线 / 隧道关闭 / stop)
		close(ps.heads)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		buf := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				ps.mu.Lock()
				ps.data = append(ps.data, buf[:n]...)
				ps.mu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()
	return ps
}

func (ps *pollStream) String() string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return string(ps.data)
}

// sendFirst 等轮询请求在 Relay 那边挂上,再让 Agent 发第一帧。
// 修后的处理函数一进来就刷出响应头,等到头就行;修前不刷,只能等一小会儿
// (不等的话帧可能比登记先到——那是「早发的数据被丢」那条用例的事,不是这些用例要考的)。
func (h *holdingAgent) sendFirst(ps *pollStream) {
	select {
	case <-ps.heads:
	case <-time.After(300 * time.Millisecond):
	}
	close(h.first)
}

// wait 等流里出现 want(最多 d)。
func (ps *pollStream) wait(want string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if strings.Contains(ps.String(), want) {
			return true
		}
		select {
		case <-ps.done:
			return strings.Contains(ps.String(), want)
		case <-time.After(10 * time.Millisecond):
		}
	}
	return strings.Contains(ps.String(), want)
}

// stop 取消这条流并等它收尾(流已经结束的话立即返回)。
func (ps *pollStream) stop() {
	ps.cancel()
	select {
	case <-ps.done:
	case <-time.After(3 * time.Second):
	}
}

// TestTransferIDInUseIsRejectedAndTheFirstTransferIsUndisturbed 下载进行中(Agent 回了 ready、数据还没发),
// 同一个 transfer_id 的上传 / 下载再来:回 409,先到的下载照常拿到完整内容;传输结束后同一个 ID 可以再用。
//
// 修前:登记表按 ID 无条件登记——后到的请求顶掉先到的通道,任一方退出时还会把对方的通道一并删掉:
// 后到的上传 200「成功」,先到的下载等到超时、拿到一个空响应。
func TestTransferIDInUseIsRejectedAndTheFirstTransferIsUndisturbed(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "hold-1", []byte("file-body"), nil, nil)
	waitAgentsOnline(t, srv, "hold-1")

	first := startDownload(srv, "hold-1", "dup-1")
	select {
	case got := <-spy.downloadInits:
		if got != "dup-1" {
			t.Fatalf("下载 init 的 transfer_id 应是 dup-1,实际 %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("下载没走到 Agent")
	}

	if code, body := postUpload(t, srv, "hold-1", "dup-1", "", []byte("abc")); code != http.StatusConflict {
		t.Errorf("transfer_id 已在进行中:上传应 409,实际 %d: %s", code, body)
	}
	if got := postDownload(srv, "hold-1", "dup-1"); got.code != http.StatusConflict {
		t.Errorf("transfer_id 已在进行中:下载应 409,实际 %+v", got)
	}

	close(spy.release)
	got := <-first
	if got.code != http.StatusOK || got.body != "file-body" {
		t.Fatalf("先到的下载应照常拿到完整内容,实际 %+v", got)
	}
	// 传输结束:同一个 ID 可以再用
	if got := postDownload(srv, "hold-1", "dup-1"); got.code != http.StatusOK || got.body != "file-body" {
		t.Fatalf("传输结束后同一个 transfer_id 应可再用,实际 %+v", got)
	}
}

// TestTwoConcurrentDownloadsWithTheSameIDOnlyOneProceeds 同时发起的两个下载用同一个 transfer_id:恰好一个拿到内容,另一个 409。
//
// 判定要在放行之前做:先到的那个在等数据(测试没放行,它完不了),后到的那个此刻必然已经被拒——它的结果先回来。
// 不这么做的话,「两个都 200」是合法的串行情形(先到的已经传完、ID 已释放),不是缺陷。
func TestTwoConcurrentDownloadsWithTheSameIDOnlyOneProceeds(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "hold-2", []byte("body-2"), nil, nil)
	waitAgentsOnline(t, srv, "hold-2")

	a, b := startDownload(srv, "hold-2", "same"), startDownload(srv, "hold-2", "same")
	// 等到有一个下载走到了 Agent
	select {
	case <-spy.downloadInits:
	case <-time.After(5 * time.Second):
		t.Fatal("没有下载走到 Agent")
	}

	var loser, winner xferResult
	var winnerCh <-chan xferResult
	select {
	case r := <-a:
		loser, winnerCh = r, b
	case r := <-b:
		loser, winnerCh = r, a
	case <-time.After(3 * time.Second):
		t.Fatal("先到的在等数据,后到的本该此刻就被拒(409);两个都没被拒")
	}
	if loser.code != http.StatusConflict {
		t.Fatalf("两个同时进行的下载用同一个 transfer_id:后到的应 409,实际 %+v", loser)
	}
	close(spy.release)
	winner = <-winnerCh
	if winner.code != http.StatusOK || winner.body != "body-2" {
		t.Fatalf("先到的下载应拿到完整内容,实际 %+v", winner)
	}
}

// TestTunnelDataSentBeforeTheConsolePollsIsNotLost 开隧道之后 Agent 立刻发来的数据(远端一连上就说话),
// 控制台还没开始轮询:数据不能丢,轮询一开始就该读到。
//
// 修前:数据通道在 /api/tunnel/poll 里才登记——轮询开始之前到的帧找不到通道,直接丢弃。
// 目标是「服务端先说话」的协议(SSH 横幅、SMTP / Redis 问候)时,隧道开头的数据就这么没了。
func TestTunnelDataSentBeforeTheConsolePollsIsNotLost(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-1", []byte("after-release\n"), nil, []byte("SSH-2.0-reins\r\n"))
	waitAgentsOnline(t, srv, "tun-1")

	if code, body := openTunnel(t, srv, "t-early", "tun-1"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	select {
	case <-spy.tunnelOpens:
	case <-time.After(5 * time.Second):
		t.Fatal("tunnel_open 没走到 Agent")
	}
	ps := startPoll(t, srv, "t-early", "tun-1")
	if !ps.wait("SSH-2.0-reins", 3*time.Second) {
		t.Fatalf("轮询开始前 Agent 发来的数据被丢了,轮询读到 %q", ps.String())
	}
	close(spy.release)
	if !ps.wait("after-release", 3*time.Second) {
		t.Fatalf("轮询开始后 Agent 发来的数据应照常读到,实际 %q", ps.String())
	}
}

// TestReopeningATunnelInUseIsRejectedWithoutCuttingItsStream 隧道在用(轮询流正读着),用同一个 tunnel_id 再开一次:
// 回 409,原来的流不受影响。
//
// 修前:第二次 open 照常 200,而它一返回就把这个 tunnel_id 的数据通道删了——原来的轮询流从此读不到东西。
func TestReopeningATunnelInUseIsRejectedWithoutCuttingItsStream(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-2", []byte("after-reopen\n"), []byte("first\n"), nil)
	waitAgentsOnline(t, srv, "tun-2")

	if code, body := openTunnel(t, srv, "t-reopen", "tun-2"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	ps := startPoll(t, srv, "t-reopen", "tun-2")
	spy.sendFirst(ps)
	if !ps.wait("first", 3*time.Second) {
		t.Fatalf("轮询应读到第一帧,实际 %q", ps.String())
	}
	if code, body := openTunnel(t, srv, "t-reopen", "tun-2"); code != http.StatusConflict {
		t.Errorf("tunnel_id 已在使用:再开一次应 409,实际 %d: %s", code, body)
	}
	close(spy.release)
	if !ps.wait("after-reopen", 3*time.Second) {
		t.Fatalf("再开一次之后原来的流应照常读到数据,实际 %q", ps.String())
	}
}

// TestSecondPollOnTheSameTunnelIsRejected 同一条隧道同时只能有一个轮询:第二个回 409。
//
// 修前:每个 poll 都新登记一个数据通道顶掉前一个——前一个流从此读不到东西,而且它退出时会把后一个的通道删掉。
func TestSecondPollOnTheSameTunnelIsRejected(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-3", []byte("later\n"), []byte("hello\n"), nil)
	waitAgentsOnline(t, srv, "tun-3")

	if code, body := openTunnel(t, srv, "t-poll", "tun-3"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	ps := startPoll(t, srv, "t-poll", "tun-3")
	spy.sendFirst(ps)
	if !ps.wait("hello", 3*time.Second) {
		t.Fatalf("第一个轮询应读到数据,实际 %q", ps.String())
	}
	if code := pollStatus(srv, "t-poll", "tun-3"); code != http.StatusConflict {
		t.Errorf("已有轮询在进行:第二个应 409,实际 %d", code)
	}
	close(spy.release)
	if !ps.wait("later", 3*time.Second) {
		t.Fatalf("第二个轮询被拒之后,第一个应照常读到数据,实际 %q", ps.String())
	}
}

// TestPollOnAnUnknownOrClosedTunnelIsRejected 没开过的隧道、已经关掉的隧道:轮询回 404,而不是挂成一条空流;
// 关掉之后同一个 tunnel_id 可以再开。
func TestPollOnAnUnknownOrClosedTunnelIsRejected(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-4", []byte("again\n"), []byte("once\n"), nil)
	waitAgentsOnline(t, srv, "tun-4")

	if code := pollStatus(srv, "never-opened", "tun-4"); code != http.StatusNotFound {
		t.Errorf("没开过的隧道:轮询应 404,实际 %d", code)
	}
	if code, body := openTunnel(t, srv, "t-closed", "tun-4"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	ps := startPoll(t, srv, "t-closed", "tun-4")
	spy.sendFirst(ps)
	if !ps.wait("once", 3*time.Second) {
		t.Fatalf("轮询应读到数据,实际 %q", ps.String())
	}
	if code, body := closeTunnel(t, srv, "t-closed", "tun-4"); code != http.StatusOK {
		t.Fatalf("关隧道应 200,实际 %d: %s", code, body)
	}
	if code := pollStatus(srv, "t-closed", "tun-4"); code != http.StatusNotFound {
		t.Errorf("已经关掉的隧道:轮询应 404,实际 %d", code)
	}
	select {
	case <-ps.done: // 关隧道之后,在用的轮询流应当结束
	case <-time.After(3 * time.Second):
		t.Fatalf("关隧道之后轮询流应结束,一直没结束(读到 %q)", ps.String())
	}
	if code, body := openTunnel(t, srv, "t-closed", "tun-4"); code != http.StatusOK {
		t.Fatalf("关掉之后同一个 tunnel_id 应可再开,实际 %d: %s", code, body)
	}
}

// TestDownloadEndsWhenTheAgentGoesAway 下载进行中 Agent 断线:下载请求应立即结束,而不是挂到 30 分钟超时。
//
// 修前:Agent 断线时数据通道只是被标记「结束」,通道本身没关,下载的处理函数也不看那个标记——一直等到 30 分钟超时或客户端自己断开。
func TestDownloadEndsWhenTheAgentGoesAway(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "hold-3", []byte("never-sent"), nil, nil)
	waitAgentsOnline(t, srv, "hold-3")

	first := startDownload(srv, "hold-3", "gone-1")
	select {
	case <-spy.downloadInits:
	case <-time.After(5 * time.Second):
		t.Fatal("下载没走到 Agent")
	}
	spy.conn.CloseNow()
	select {
	case got := <-first:
		if got.body != "" {
			t.Fatalf("Agent 没发数据就断线了,响应体应是空的,实际 %q", got.body)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Agent 断线之后下载请求应结束,一直没结束(修前要挂到 30 分钟超时)")
	}
}

// TestDownloadFailsCleanlyWhenTheAgentGoesAwayBeforeReady 下载发出 init 之后 Agent 一直没回 ready 就断线了:回 502、说明原因。
//
// 修前:断线时等待 ready 的通道被关闭,处理函数对着空指针取字段 panic——被 net/http 接住、连接直接被掐断,客户端只拿到 EOF。
func TestDownloadFailsCleanlyWhenTheAgentGoesAwayBeforeReady(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "hold-4", []byte("never-sent"), nil, nil)
	waitAgentsOnline(t, srv, "hold-4")
	gate := spy.setHoldReady()

	first := startDownload(srv, "hold-4", "no-ready-1")
	select {
	case <-spy.downloadInits:
	case <-time.After(5 * time.Second):
		t.Fatal("下载没走到 Agent")
	}
	spy.conn.CloseNow()
	select {
	case got := <-first:
		if got.code != http.StatusBadGateway {
			t.Fatalf("Agent 回 ready 之前断线:下载应回 502,实际 %+v", got)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Agent 断线之后下载请求应结束,一直没结束")
	}
	close(gate)
}

// TestUploadFailsCleanlyWhenTheAgentGoesAwayBeforeReady 上传发出 init 之后 Agent 一直没回 ready 就断线了:回 502、说明原因(与下载同理)。
func TestUploadFailsCleanlyWhenTheAgentGoesAwayBeforeReady(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "hold-5", nil, nil, nil)
	waitAgentsOnline(t, srv, "hold-5")
	gate := spy.setHoldReady()

	first := startUpload(srv, "hold-5", "no-ready-2", []byte("payload"))
	select {
	case <-spy.inits:
	case <-time.After(5 * time.Second):
		t.Fatal("上传没走到 Agent")
	}
	spy.conn.CloseNow()
	got := waitResult(t, "上传等 ready", first, 4*time.Second)
	if got.code != http.StatusBadGateway {
		t.Fatalf("Agent 回 ready 之前断线:上传应回 502,实际 %+v", got)
	}
	close(gate)
}

// TestUploadFailsCleanlyWhenTheAgentGoesAwayBeforeCompleting 上传的数据已经全部到了 Agent,校验结果还没回来 Agent 就断线了:
// 回 502、说明原因。
//
// 修前:断线时等待 complete 的通道被关闭,处理函数对着空指针取字段 panic——被 net/http 接住、连接直接被掐断,客户端只拿到 EOF。
func TestUploadFailsCleanlyWhenTheAgentGoesAwayBeforeCompleting(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "hold-6", nil, nil, nil)
	waitAgentsOnline(t, srv, "hold-6")
	gate := spy.setHoldComplete()

	first := startUpload(srv, "hold-6", "no-complete-1", []byte("payload"))
	select {
	case <-spy.lastFrames:
	case <-time.After(5 * time.Second):
		t.Fatal("上传的数据没走到 Agent")
	}
	spy.conn.CloseNow()
	got := waitResult(t, "上传等校验结果", first, 4*time.Second)
	if got.code != http.StatusBadGateway {
		t.Fatalf("Agent 回校验结果之前断线:上传应回 502,实际 %+v", got)
	}
	close(gate)
}

// TestTunnelOpenFailsCleanlyWhenTheAgentGoesAwayBeforeReady 开隧道的请求发出之后 Agent 一直没回 ready 就断线了:回 502、说明原因。
//
// 此前回 504「agent 返回空 ready」——Agent 没有返回任何东西,它是断线了;与上传 / 下载的同一种情形对齐成 502。
func TestTunnelOpenFailsCleanlyWhenTheAgentGoesAwayBeforeReady(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-9", nil, nil, nil)
	waitAgentsOnline(t, srv, "tun-9")
	gate := spy.setHoldTunnelReady()

	type openResult struct {
		code int
		body string
		err  error
	}
	out := make(chan openResult, 1)
	go func() {
		q := `{"tunnel_id":"t-no-ready","agent_id":"tun-9","network":"tcp","target":"127.0.0.1:22"}`
		resp, err := (&http.Client{Timeout: 8 * time.Second}).Post(srv.URL+"/api/tunnel/open", "application/json", strings.NewReader(q))
		if err != nil {
			out <- openResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		out <- openResult{code: resp.StatusCode, body: string(body)}
	}()
	select {
	case <-spy.tunnelOpens:
	case <-time.After(5 * time.Second):
		t.Fatal("开隧道的请求没走到 Agent")
	}
	spy.conn.CloseNow()
	select {
	case got := <-out:
		if got.err != nil || got.code != http.StatusBadGateway {
			t.Fatalf("Agent 回 ready 之前断线:开隧道应回 502,实际 %+v", got)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Agent 断线之后开隧道的请求应结束,一直没结束")
	}
	close(gate)
}

// TestPollEndsWhenTheAgentGoesAway 隧道在用(Agent 还连着远端)时 Agent 断线:轮询流应立即结束,而不是挂到 30 分钟超时(与下载同理)。
func TestPollEndsWhenTheAgentGoesAway(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-5", nil, []byte("hi\n"), nil)
	waitAgentsOnline(t, srv, "tun-5")

	if code, body := openTunnel(t, srv, "t-gone", "tun-5"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	ps := startPoll(t, srv, "t-gone", "tun-5")
	spy.sendFirst(ps)
	if !ps.wait("hi", 3*time.Second) {
		t.Fatalf("轮询应读到数据,实际 %q", ps.String())
	}
	spy.conn.CloseNow()
	select {
	case <-ps.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Agent 断线之后轮询流应结束,一直没结束")
	}
}

// TestTunnelWithoutPollingIsClosedAfterTheIdlePeriod 隧道开成功之后控制台一直不轮询(崩了 / 忘了调 close):
// 过了「没人轮询」的期限 Relay 把它关掉——通知 Agent 关远端连接;之后轮询回 404、同一个 tunnel_id 可以再开。
func TestTunnelWithoutPollingIsClosedAfterTheIdlePeriod(t *testing.T) {
	old := tunnelIdle
	tunnelIdle = 200 * time.Millisecond
	t.Cleanup(func() { tunnelIdle = old })

	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-6", nil, nil, []byte("early\n"))
	waitAgentsOnline(t, srv, "tun-6")

	if code, body := openTunnel(t, srv, "t-idle", "tun-6"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if closed := spy.closedTunnels(); len(closed) > 0 {
			if closed[0] != "t-idle" {
				t.Fatalf("到期关掉的应是 t-idle,实际 %v", closed)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("过了「没人轮询」的期限,Relay 没有通知 Agent 关隧道")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code := pollStatus(srv, "t-idle", "tun-6"); code != http.StatusNotFound {
		t.Errorf("到期关掉之后:轮询应 404,实际 %d", code)
	}
	if code, body := openTunnel(t, srv, "t-idle", "tun-6"); code != http.StatusOK {
		t.Fatalf("关掉之后同一个 tunnel_id 应可再开,实际 %d: %s", code, body)
	}
}

// TestUnpolledTunnelFramesDoNotBlockTheAgentConnection 隧道开着、控制台一直没轮询,Agent 那头照常往里发:
// 缓冲满了之后丢帧可以,但不能把 Agent 这条连接的读循环挡住——否则这台 Agent 的心跳、任务结果全都进不来。
func TestUnpolledTunnelFramesDoNotBlockTheAgentConnection(t *testing.T) {
	old := tunnelIdle
	tunnelIdle = 10 * time.Second // 这条用例里不让它到期
	t.Cleanup(func() { tunnelIdle = old })

	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-7", []byte("still-alive"), nil, nil)
	waitAgentsOnline(t, srv, "tun-7")

	if code, body := openTunnel(t, srv, "t-flood", "tun-7"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	// 在另一个 goroutine 里发:读循环要是被挡住(不该发生),这里的写会跟着挡住——不能让它挡住用例自己;
	// 下面的下载带 8 秒超时,读循环被挡住时它会失败
	go spy.sendTunnelFrames("t-flood", 200, 32*1024) // 远超缓冲(32 帧)
	time.Sleep(200 * time.Millisecond)               // 让帧先涌一会儿
	close(spy.release)
	// 同一台 Agent 上的另一次传输照常完成 = 读循环没被挡住
	if got := postDownload(srv, "tun-7", "after-flood"); got.code != http.StatusOK || got.body != "still-alive" {
		t.Fatalf("没人轮询的隧道发来的帧不该挡住这台 Agent 的其它消息,下载应照常完成,实际 %+v", got)
	}
}

// TestTunnelFramesDoNotStallTheAgentConnectionAfterThePollStreamLeaves 隧道在用、Agent 正往里推数据,这时轮询流断开、控制台没有再来:
// 之后 Agent 发来的帧不能把这台 Agent 的读循环挡住(任务结果、心跳应答都走这条连接)。
//
// 守的是这一批新生命周期(会话从开隧道留到隧道关闭)下的不变量:轮询流走了,「有人在读」的标记要摘掉,之后缓冲满了
// 按「没人在读」丢帧。修前的轮询处理函数退出时会清掉通道(帧是静默丢的,不挡人)——这条在修前的代码上也是绿的(实测)。
// 「正按背压等着的帧在轮询流走了之后不再等」从 HTTP 外面只能撞运气撞上(处理函数走了之前还会顺手取走一两帧),
// 由上面直接对会话验的那条用例守着。
func TestTunnelFramesDoNotStallTheAgentConnectionAfterThePollStreamLeaves(t *testing.T) {
	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-10", []byte("still-alive"), nil, nil)
	waitAgentsOnline(t, srv, "tun-10")

	if code, body := openTunnel(t, srv, "t-stall", "tun-10"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	ps := startPoll(t, srv, "t-stall", "tun-10")
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go spy.floodTunnel("t-stall", stop)
	time.Sleep(300 * time.Millisecond) // 轮询流在读、Agent 在推
	ps.stop()                          // 轮询流断开,之后没有新的轮询
	// 再让它推一会儿:帧足以把缓冲(32 帧)写满——还在按背压等的实现,从这时起读循环被挡住
	time.Sleep(300 * time.Millisecond)
	close(spy.release)
	// 同一台 Agent 上的另一次传输照常完成 = 读循环没有卡在这条隧道上
	if got := postDownload(srv, "tun-10", "after-stall"); got.code != http.StatusOK || got.body != "still-alive" {
		t.Fatalf("轮询流走了之后,Agent 的帧不该挡住这台 Agent 的其它消息,下载应照常完成,实际 %+v", got)
	}
}

// openAndPoll 开一条隧道并接上轮询流,等到流里出现 want(隧道开成到轮询流接上之间机器很慢的话隧道可能已经到期——接不上就重开)。
func openAndPoll(t *testing.T, srv *httptest.Server, tunnelID, agentID, want string) *pollStream {
	t.Helper()
	for try := 0; ; try++ {
		if code, body := openTunnel(t, srv, tunnelID, agentID); code != http.StatusOK {
			t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
		}
		ps := startPoll(t, srv, tunnelID, agentID)
		if ps.wait(want, 2*time.Second) {
			return ps
		}
		if try >= 2 {
			t.Fatalf("轮询应读到 %q,实际 %q", want, ps.String())
		}
	}
}

// waitTunnelClosed 等 Relay 让 Agent 关掉这条隧道(最多 5 秒)。
func waitTunnelClosed(t *testing.T, spy *holdingAgent, tunnelID, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if closed := spy.closedTunnels(); len(closed) > 0 {
			if closed[0] != tunnelID {
				t.Fatalf("%s:关掉的应是 %s,实际 %v", what, tunnelID, closed)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s:Relay 没有通知 Agent 关隧道 %s", what, tunnelID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestTunnelWithAnActivePollStreamIsNotClosedAsIdle 隧道开着、轮询流一直在读:过了好几个「没人轮询」的期限也不该被关掉。
// 期限只管「开着却没人读」的隧道。
func TestTunnelWithAnActivePollStreamIsNotClosedAsIdle(t *testing.T) {
	old := tunnelIdle
	tunnelIdle = 200 * time.Millisecond
	t.Cleanup(func() { tunnelIdle = old })

	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-12", nil, nil, []byte("early\n"))
	waitAgentsOnline(t, srv, "tun-12")

	ps := openAndPoll(t, srv, "t-busy", "tun-12", "early")
	time.Sleep(3 * tunnelIdle)
	if closed := spy.closedTunnels(); len(closed) != 0 {
		t.Fatalf("有轮询流在读的隧道不该按「没人轮询」关掉,实际让 Agent 关了 %v", closed)
	}
	select {
	case <-ps.done:
		t.Fatal("有轮询流在读的隧道不该到期,轮询流却结束了")
	default:
	}
	if code := pollStatus(srv, "t-busy", "tun-12"); code != http.StatusConflict {
		t.Errorf("隧道应还在用(第二个轮询 409),实际 %d", code)
	}
}

// TestTunnelIsClosedAfterItsLastPollStreamLeaves 隧道用过之后轮询流断开、控制台没有再来:和「从没人轮询」一样,
// 过了期限 Relay 把它关掉(通知 Agent)。轮询流在的时候到期的检查是停着的——它走了要重新开始计。
func TestTunnelIsClosedAfterItsLastPollStreamLeaves(t *testing.T) {
	old := tunnelIdle
	tunnelIdle = 400 * time.Millisecond
	t.Cleanup(func() { tunnelIdle = old })

	_, srv := newUploadRelay(t)
	spy := startHoldingAgent(t, srv, "tun-11", nil, nil, []byte("early\n"))
	waitAgentsOnline(t, srv, "tun-11")

	ps := openAndPoll(t, srv, "t-leave", "tun-11", "early")
	ps.stop() // 轮询流断开(控制台崩了 / 网络断了),之后没有新的轮询
	waitTunnelClosed(t, spy, "t-leave", "最后一条轮询流走了之后")
	if code := pollStatus(srv, "t-leave", "tun-11"); code != http.StatusNotFound {
		t.Errorf("到期关掉之后:轮询应 404,实际 %d", code)
	}
}

// TestXferDataWaitingForAPollStreamIsReleasedWhenTheStreamLeaves 有消费者在读、缓冲满了:这时来的帧按背压等,不丢;
// 等的过程中轮询流走了:等着的帧不能再等下去——重新看一遍「还有没有人在读」,没人就丢。
// 不这么办的话,Agent 这条连接的读循环就卡在这一帧上(心跳、任务结果都进不来),直到隧道被关。
//
// 这一批的头一版实现里:「有没有人在读」只在进等待之前看一次,等进去之后消费者走了它不知道——一直等到这条隧道被关
// (「长时间没人轮询」到期,默认 60 秒)。从 HTTP 外面只能撞运气撞上这个时刻(轮询处理函数走了之前还会顺手取走一两帧,
// 写过的那条端到端用例修前修后都绿),所以直接对会话验。
func TestXferDataWaitingForAPollStreamIsReleasedWhenTheStreamLeaves(t *testing.T) {
	old := tunnelIdle
	tunnelIdle = time.Hour // 到期检查不参与:只考「轮询流走了」这一下
	t.Cleanup(func() { tunnelIdle = old })

	w := &wsConn{}
	if !w.xferBegin("t-wait") {
		t.Fatal("占位应成功")
	}
	sess := w.registerTunnelData("t-wait")
	s, state := w.pollAttach("t-wait")
	if state != pollAttached {
		t.Fatalf("轮询流应接上,实际 %d", state)
	}
	for i := 0; i < cap(sess.data); i++ {
		w.routeXferData("t-wait", []byte("x"), false)
	}
	pushed := make(chan struct{})
	go func() {
		w.routeXferData("t-wait", []byte("y"), false) // 有消费者在读、缓冲满了:等
		close(pushed)
	}()
	select {
	case <-pushed:
		t.Fatal("有消费者在读、缓冲满了时来的帧不该丢,应按背压等")
	case <-time.After(200 * time.Millisecond):
	}
	w.pollDetach("t-wait", s)
	select {
	case <-pushed:
	case <-time.After(2 * time.Second):
		t.Fatal("轮询流走了之后,等着的帧不该继续等(要等到隧道被关才放)")
	}
	// 缓冲里一帧没少、都是最初写满的那些;等的那一帧丢了(没人在读)
	if got, want := len(sess.data), cap(sess.data); got != want {
		t.Errorf("缓冲里应仍是 %d 帧,实际 %d", want, got)
	}
	for i := 0; i < cap(sess.data); i++ {
		if frame := <-sess.data; string(frame) != "x" {
			t.Fatalf("缓冲里应是最初写满的帧,实际多出 %q", frame)
		}
	}
	w.unregisterXferChannels("t-wait")
}

// newBareConn 一个带真实 WebSocket 写端、没有登记到 Relay 的连接:给直接调方法的单元用例用——
// 「通知 Agent」那一步有地方可写。inbox 接住它发出去的每条文本消息。
func newBareConn(t *testing.T) (*wsConn, <-chan []byte) {
	t.Helper()
	inbox := make(chan []byte, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		go func() {
			defer c.CloseNow()
			for {
				// 读循环不能用请求的 context:处理函数一返回它就取消了
				_, data, rerr := c.Read(context.Background())
				if rerr != nil {
					return
				}
				inbox <- data
			}
		}()
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, strings.Replace(srv.URL, "http://", "ws://", 1), nil) //nolint:bodyclose // 成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { c.CloseNow() })
	w := &wsConn{Writer: wsx.New(c), id: "bare-1", role: "agent", biz: "bare-agent"}
	w.Start(ctx)
	return w, inbox
}

// TestTunnelExpiredLeavesATunnelThatIsBeingPolledAlone 到期检查到点的那一刻这条隧道已经有轮询流在读(重连正好卡在期限上):
// 不能关——轮询流接上时会停掉到期检查,但已经点火的那个拦不住,靠它自己再看一眼「有没有人在读」。
// 没人读的到点才关,并通知 Agent(原因 idle)。直接调 tunnelExpired:从外面没法让计时器正好在轮询流接上的那一毫秒点火。
func TestTunnelExpiredLeavesATunnelThatIsBeingPolledAlone(t *testing.T) {
	w, inbox := newBareConn(t)
	if !w.xferBegin("t-expire") {
		t.Fatal("占位应成功")
	}
	sess := w.registerTunnelData("t-expire")
	attached, state := w.pollAttach("t-expire")
	if state != pollAttached {
		t.Fatalf("轮询流应接上,实际 %d", state)
	}

	w.tunnelExpired("t-expire") // 有人在读
	if _, ok := w.xferSession("t-expire"); !ok {
		t.Fatal("有轮询流在读的隧道不该被到期检查关掉")
	}
	select {
	case <-sess.done:
		t.Fatal("有轮询流在读的隧道不该被到期检查结束")
	default:
	}
	select {
	case msg := <-inbox:
		t.Fatalf("有轮询流在读时不该通知 Agent 关隧道,实际发了 %s", msg)
	case <-time.After(200 * time.Millisecond):
	}

	w.pollDetach("t-expire", attached)
	w.tunnelExpired("t-expire") // 没人读了
	if _, ok := w.xferSession("t-expire"); ok {
		t.Fatal("没人轮询的隧道到点应被关掉")
	}
	select {
	case <-sess.done:
	case <-time.After(2 * time.Second):
		t.Fatal("关掉之后会话应结束")
	}
	select {
	case msg := <-inbox:
		if !strings.Contains(string(msg), `"reason":"idle"`) {
			t.Fatalf("应通知 Agent 关隧道(原因 idle),实际 %s", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("关掉之后应通知 Agent 关隧道")
	}
}

// TestTunnelDataToAnUnknownTunnelIsRejected 往没开过 / 已关掉的隧道发数据:404;开着的时候照常 200。
// 修前不查隧道在不在,照样往下发(Agent 那边按「隧道不存在」丢弃),调用方以为发出去了。
func TestTunnelDataToAnUnknownTunnelIsRejected(t *testing.T) {
	_, srv := newUploadRelay(t)
	_ = startHoldingAgent(t, srv, "tun-8", nil, nil, nil)
	waitAgentsOnline(t, srv, "tun-8")

	postData := func(t *testing.T, tunnelID string) int {
		t.Helper()
		q := url.Values{"tunnel_id": {tunnelID}, "agent_id": {"tun-8"}}
		resp, err := (&http.Client{Timeout: 8 * time.Second}).Post(srv.URL+"/api/tunnel/data?"+q.Encode(), "application/octet-stream", strings.NewReader("ping"))
		if err != nil {
			t.Fatalf("POST /api/tunnel/data 失败: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if code := postData(t, "never-opened"); code != http.StatusNotFound {
		t.Errorf("没开过的隧道:发数据应 404,实际 %d", code)
	}
	if code, body := openTunnel(t, srv, "t-data", "tun-8"); code != http.StatusOK {
		t.Fatalf("开隧道应 200,实际 %d: %s", code, body)
	}
	if code := postData(t, "t-data"); code != http.StatusOK {
		t.Errorf("开着的隧道:发数据应 200,实际 %d", code)
	}
	if code, body := closeTunnel(t, srv, "t-data", "tun-8"); code != http.StatusOK {
		t.Fatalf("关隧道应 200,实际 %d: %s", code, body)
	}
	if code := postData(t, "t-data"); code != http.StatusNotFound {
		t.Errorf("已经关掉的隧道:发数据应 404,实际 %d", code)
	}
}
