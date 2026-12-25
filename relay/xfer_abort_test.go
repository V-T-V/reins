package main

// 客户端中途断开(第五轮第十一批)。真 Relay + 真 WebSocket + 假 Agent。
//   1. 上传流断了:Relay 给 Agent 的取消信令要送得到、且带 keep_partial——收到的部分是完整文件的
//      前缀,Agent 留着它续传。以前拿已经取消的请求 ctx 去写,实测 30 次里丢 13 次;送到了也不带这个字段,
//      Agent 走「取消」把 .part 一起删。
//   2. 下载读到一半客户端走了:Relay 要让 Agent 停下,并且不能把这次记成下载成功。
//      以前不发取消(Agent 把剩下的整个文件发完),只要写出过字节就记成功。
//   3. Agent 在下载途中断线(第五轮第十六批):客户端这头必须是错误。以前 Relay 把缓冲里的发完就让应答
//      正常收尾,客户端看到的是正常的 EOF——整文件下载把半截文件落盘、报成功。
//   4. Relay 放弃一次传输时让 Agent 一起收尾(第五轮第十八批)。会话在 Agent 回 ready 之前就建好了、占着目标
//      路径:Relay 只回错误、不发取消,那头的会话一直占到空闲清扫(2 分钟),期间同一个文件重传被
//      「路径被占用」拒绝。第 1 条修的只是正式传数据时断线的那一处;这几处是同一种漏洞的另外几个阶段——
//      上传:续传跳字节失败 / 等 ready 超时 / 等 ready 时客户端走了;下载:后两处。

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// failingReader 读第一笔就出错。
type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

type zeroReader struct{}

func (zeroReader) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = 0
	}
	return len(b), nil
}

// postInterruptedUpload 发一次上传:先发 300KB(不止一帧),然后请求体出错、连接随之断开。
// 不等应答(客户端这边拿到的是错误)。
func postInterruptedUpload(srvURL, transferID string) {
	postInterruptedUploadWithQuery(srvURL,
		"agent_id=abort-agent&path=ws%2Fblob.bin&transfer_id="+transferID+"&size=1000000")
}

// postInterruptedUploadWithQuery 同 postInterruptedUpload,查询串由调用方给。
func postInterruptedUploadWithQuery(srvURL, query string) {
	req, err := http.NewRequest(http.MethodPost, srvURL+"/api/transfer/upload?"+query, io.MultiReader(
		io.LimitReader(zeroReader{}, 300<<10),
		failingReader{err: io.ErrUnexpectedEOF},
	))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	go func() {
		resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
}

func TestInterruptedUploadTellsTheAgentToKeepTheReceivedPart(t *testing.T) {
	_, srv := newUploadRelay(t)
	agent := startHoldingAgent(t, srv, "abort-agent", nil, nil, nil)
	waitAgentsOnline(t, srv, "abort-agent")

	// 连着来五次:取消信令拿的是已经取消的 ctx 时送不送得到是掷骰子,一次绿说明不了什么
	for i := 0; i < 5; i++ {
		id := "abort-" + string(rune('1'+i))
		postInterruptedUpload(srv.URL, id)
		select {
		case cancel := <-agent.cancels:
			if cancel.TransferID != id {
				t.Errorf("第 %d 次:取消信令应针对这次传输 %s,实际 %q", i+1, id, cancel.TransferID)
			}
			if !cancel.KeepPartial {
				t.Errorf("第 %d 次:客户端的数据流断了,取消信令应带 keep_partial(Agent 才会留下 .part 续传)", i+1)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("第 %d 次:上传中断之后 Agent 没收到取消信令(Relay 那头的会话一直占到空闲清扫)", i+1)
		}
	}
}

// expectXferCancel 等 Relay 让 Agent 收掉这次传输;keepPartial 说的是取消信令该不该带 keep_partial。
func expectXferCancel(t *testing.T, agent *holdingAgent, what, transferID string, keepPartial bool) {
	t.Helper()
	select {
	case cancel := <-agent.cancels:
		if cancel.TransferID != transferID {
			t.Errorf("%s:取消信令应针对这次传输 %s,实际 %q", what, transferID, cancel.TransferID)
		}
		if cancel.KeepPartial != keepPartial {
			t.Errorf("%s:取消信令的 keep_partial 应为 %v,实际 %v", what, keepPartial, cancel.KeepPartial)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("%s:Relay 放弃了这次传输,Agent 没收到取消信令(会话占到空闲清扫,期间同一个文件重传被「路径被占用」拒绝)", what)
	}
}

// holdReadyUntilDone 拖住假 Agent 的 ready 到用例结束。Relay 早已不等了,收尾时放行的迟到 ready 没人接。
func holdReadyUntilDone(t *testing.T, agent *holdingAgent) {
	t.Helper()
	gate := agent.setHoldReady()
	t.Cleanup(func() { close(gate) })
}

// freeHeldDownloadAtCleanup 用例结束时放行假 Agent 里等着 release 的下载发送协程(免得留到进程结束)。
// 用例自己不关 release 的时候才用。
func freeHeldDownloadAtCleanup(t *testing.T, agent *holdingAgent) {
	t.Helper()
	t.Cleanup(func() { close(agent.release) })
}

// 续传跳字节(第五轮第十八批):Agent 报了续传偏移,Relay 要把请求体的前 N 字节丢掉。
//   - 请求体比 N 短:磁盘上的半截比这次的文件大,这次又没带 size(Agent 无从据大小丢弃它)——发这种请求的只有
//     直接调接口的调用方(CLI 带 sha256 的上传一定带 size);
//   - 跳到一半客户端的流断了:这一段客户端在满速上传,断线概率与正式传一样。
//
// 修前只回 400、不发取消。keep_partial 必须是 true:这一次没往 Agent 的半成品里写过,已有的 .part 原样留着。
func TestUploadThatCannotSkipToItsResumeOffsetReleasesTheAgent(t *testing.T) {
	_, srv := newUploadRelay(t)
	agent := startHoldingAgent(t, srv, "skip-fail", nil, nil, nil)
	agent.setResumeOffset(1 << 20)
	waitAgentsOnline(t, srv, "skip-fail")

	t.Run("请求体比续传偏移短", func(t *testing.T) {
		got := postUploadResult(srv, "skip-fail", "skip-1", []byte("only ten  "))
		if got.code != http.StatusBadRequest {
			t.Fatalf("请求体比续传偏移短应回 400,实际 %+v", got)
		}
		expectXferCancel(t, agent, "请求体比续传偏移短", "skip-1", true)
	})
	t.Run("跳到一半客户端的流断了", func(t *testing.T) {
		// 300KB 之后请求体出错:离 1MB 的续传偏移还差得远
		postInterruptedUploadWithQuery(srv.URL,
			"agent_id=skip-fail&path=ws%2Fblob.bin&transfer_id=skip-2&size=4000000&sha256="+strings.Repeat("a", 64))
		expectXferCancel(t, agent, "跳到一半客户端的流断了", "skip-2", true)
	})
}

// 等 ready 的时候客户端走了(第五轮第十八批)。Agent 可能还在准备(路径检查、打开文件、已满快路径算哈希),
// 准备完会话就建起来——没人通知它,会话一直占到空闲清扫。请求不带请求体:带的话服务端要等请求体读完
// 才开始监听连接,察觉不到客户端走了。
func TestUploadWhoseClientLeavesBeforeReadyReleasesTheAgent(t *testing.T) {
	_, srv := newUploadRelay(t)
	agent := startHoldingAgent(t, srv, "gone-early", nil, nil, nil)
	holdReadyUntilDone(t, agent)
	waitAgentsOnline(t, srv, "gone-early")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		srv.URL+"/api/transfer/upload?agent_id=gone-early&path=ws%2Fblob.bin&transfer_id=gone-1&size=10", nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		resp, derr := (&http.Client{}).Do(req) //nolint:bodyclose // 请求被取消:拿不到应答,拿到了也只读完就关
		if derr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	select {
	case id := <-agent.inits:
		if id != "gone-1" {
			t.Fatalf("上传 init 的 transfer_id 应是 gone-1,实际 %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Agent 没收到上传 init")
	}
	cancel() // 客户端走了
	expectXferCancel(t, agent, "等 ready 时客户端走了", "gone-1", true)
}

// 等 ready 超时(第五轮第十八批)。真 Agent 的读循环被别的事占着时才会这么慢——比如已满快路径在读循环里
// 算一个几 GB 的 .part 的哈希。超时之后 Agent 迟早回 ready、建起会话,得有人让它收掉。
func TestUploadThatTimesOutWaitingForReadyReleasesTheAgent(t *testing.T) {
	oldTimeout := xferReadyTimeout
	xferReadyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { xferReadyTimeout = oldTimeout })
	_, srv := newUploadRelay(t)
	agent := startHoldingAgent(t, srv, "slow-ready", nil, nil, nil)
	holdReadyUntilDone(t, agent)
	waitAgentsOnline(t, srv, "slow-ready")

	got := postUploadResult(srv, "slow-ready", "slow-1", []byte("0123456789"))
	if got.code != http.StatusGatewayTimeout {
		t.Fatalf("Agent 一直不回 ready 应回 504,实际 %+v", got)
	}
	expectXferCancel(t, agent, "等 ready 超时", "slow-1", true)
}

// pauseReader 读第一笔之前先停一会儿。
type pauseReader struct {
	after time.Duration
	next  io.Reader
	once  bool
}

func (p *pauseReader) Read(b []byte) (int, error) {
	if !p.once {
		p.once = true
		time.Sleep(p.after)
	}
	return p.next.Read(b)
}

// postUploadBody 同 postUploadResult,请求体由调用方给(不给 size:长度未知的请求体走 chunked)。
func postUploadBody(srv *httptest.Server, agentID, transferID string, body io.Reader) xferResult {
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/api/transfer/upload?agent_id="+agentID+"&path=ws%2Fblob.bin&transfer_id="+transferID, body)
	if err != nil {
		return xferResult{err: err}
	}
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return xferResult{err: err}
	}
	defer resp.Body.Close()
	b, rerr := io.ReadAll(resp.Body)
	return xferResult{code: resp.StatusCode, body: string(b), err: rerr}
}

// Relay 中途送不出数据帧了(第五轮第十八批):数据面连接断了,或者这次传输的总超时到了。修前只回 502,
// Agent 那头的会话开着等后面的数据,占到空闲清扫。这里用总超时来造:请求体发完第一笔之后停一会儿,
// 等超时过了再往下发——之后每一帧都写不出去。半成品留着(keep_partial):已经写到 Agent 上的都是这个文件的前缀。
func TestUploadThatRelayStopsForwardingReleasesTheAgent(t *testing.T) {
	oldTimeout := xferTransferTimeout
	xferTransferTimeout = 300 * time.Millisecond
	t.Cleanup(func() { xferTransferTimeout = oldTimeout })
	_, srv := newUploadRelay(t)
	agent := startHoldingAgent(t, srv, "no-forward", nil, nil, nil)
	waitAgentsOnline(t, srv, "no-forward")

	t.Run("数据帧写不出去", func(t *testing.T) {
		body := io.MultiReader(io.LimitReader(zeroReader{}, 300<<10), // 先发 300KB(不止一帧),写得出
			&pauseReader{after: 700 * time.Millisecond, next: io.LimitReader(zeroReader{}, 300<<10)}) // 停到超时过了再发
		got := postUploadBody(srv, "no-forward", "nf-1", body)
		if got.code != http.StatusBadGateway {
			t.Fatalf("数据帧写不出去应回 502,实际 %+v", got)
		}
		expectXferCancel(t, agent, "数据帧写不出去", "nf-1", true)
	})
	t.Run("isLast 帧写不出去", func(t *testing.T) {
		body := io.MultiReader(io.LimitReader(zeroReader{}, 300<<10),
			&pauseReader{after: 700 * time.Millisecond, next: strings.NewReader("")}) // 停到超时过了才报 EOF
		got := postUploadBody(srv, "no-forward", "nf-2", body)
		if got.code != http.StatusBadGateway {
			t.Fatalf("isLast 帧写不出去应回 502,实际 %+v", got)
		}
		expectXferCancel(t, agent, "isLast 帧写不出去", "nf-2", true)
	})
}

// 下载方向:等 ready 的时候客户端走了(第五轮第十八批)。修前这里连请求的 ctx 都没监听——客户端走了,
// Relay 还干等 30 秒才回 504;Agent 回了 ready 就开始往外发,整个文件白发(keep_partial 对下载没有意义,不查)。
func TestDownloadWhoseClientLeavesBeforeReadyStopsWaitingAndReleasesTheAgent(t *testing.T) {
	_, srv := newUploadRelay(t)
	agent := startHoldingAgent(t, srv, "dl-gone", bytes.Repeat([]byte("NEVER-SENT-"), 1<<10), nil, nil)
	holdReadyUntilDone(t, agent)
	freeHeldDownloadAtCleanup(t, agent)
	waitAgentsOnline(t, srv, "dl-gone")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		srv.URL+"/api/transfer/download?agent_id=dl-gone&path=ws%2Fbig.bin&transfer_id=dl-gone-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		resp, derr := (&http.Client{}).Do(req) //nolint:bodyclose // 请求被取消:拿不到应答,拿到了也只读完就关
		if derr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	select {
	case id := <-agent.downloadInits:
		if id != "dl-gone-1" {
			t.Fatalf("下载 init 的 transfer_id 应是 dl-gone-1,实际 %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Agent 没收到下载 init")
	}
	cancel() // 客户端走了
	// 3 秒之内要收到:修前要等满 30 秒的超时
	expectXferCancel(t, agent, "下载等 ready 时客户端走了", "dl-gone-1", true)
}

// 下载方向:等 ready 超时(第五轮第十八批)。Agent 迟到的 ready 之后跟着的是整个文件,得让它停下。
func TestDownloadThatTimesOutWaitingForReadyReleasesTheAgent(t *testing.T) {
	oldTimeout := xferReadyTimeout
	xferReadyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { xferReadyTimeout = oldTimeout })
	_, srv := newUploadRelay(t)
	agent := startHoldingAgent(t, srv, "dl-slow", bytes.Repeat([]byte("NEVER-SENT-"), 1<<10), nil, nil)
	holdReadyUntilDone(t, agent)
	freeHeldDownloadAtCleanup(t, agent)
	waitAgentsOnline(t, srv, "dl-slow")

	got := postDownload(srv, "dl-slow", "dl-slow-1")
	if got.err != nil || got.code != http.StatusGatewayTimeout {
		t.Fatalf("Agent 一直不回 ready 应回 504,实际 %+v", got)
	}
	expectXferCancel(t, agent, "下载等 ready 超时", "dl-slow-1", true)
}

func TestClientLeavingADownloadStopsTheAgentAndIsNotASuccess(t *testing.T) {
	// 指标是全局的:换一个干净的,别的用例加过的数不混进来(本包的用例不并行)
	oldMetrics := metrics
	metrics = &Metrics{StartedAt: time.Now()}
	t.Cleanup(func() { metrics = oldMetrics })

	_, srv := newUploadRelay(t)
	// 64KB 一帧、连发不停(见 setStreamDownloads):传输一定停在半路。以前是「一次发 29MB、指望写卡在回环的
	// 套接字缓冲上」——Windows 上内核缓冲有时把 29MB 整包收下,处理函数把数据写完、记成成功(从 Relay 这头看
	// 确实传完了),单独循环 300 次里红 3 次(2026-12-24)。
	payload := bytes.Repeat([]byte("DOWNLOAD-BODY-"), 1<<12)
	agent := startHoldingAgent(t, srv, "dl-abort", payload, nil, nil)
	stop := agent.setStreamDownloads()
	t.Cleanup(func() { close(stop) })
	waitAgentsOnline(t, srv, "dl-abort")

	// 应答头要等第一笔数据才发得出去:请求放在另一个协程里,先让 Agent 开始发
	type respResult struct {
		resp *http.Response
		err  error
	}
	respCh := make(chan respResult, 1)
	go func() {
		dlURL := srv.URL + "/api/transfer/download?agent_id=dl-abort&path=ws%2Fbig.bin&transfer_id=dl-abort-1"
		resp, err := (&http.Client{Timeout: 20 * time.Second}).Post(dlURL, "application/json", nil) //nolint:bodyclose // 应答交给下面:读 64KB 之后由用例关掉
		respCh <- respResult{resp, err}
	}()
	select {
	case id := <-agent.downloadInits:
		if id != "dl-abort-1" {
			t.Fatalf("下载 init 的 transfer_id 应是 dl-abort-1,实际 %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Agent 没收到下载 init")
	}
	close(agent.release) // Agent 开始发

	var resp *http.Response
	select {
	case got := <-respCh:
		if got.err != nil {
			t.Fatalf("下载请求失败: %v", got.err)
		}
		resp = got.resp
	case <-time.After(10 * time.Second):
		t.Fatal("Agent 开始发之后 10 秒还没拿到应答头")
	}
	// 读一小段就把连接掐了
	if n, err := io.ReadFull(resp.Body, make([]byte, 64<<10)); err != nil {
		t.Fatalf("先读 64KB(读到 %d): %v;应答 %s", n, err, resp.Status)
	}
	resp.Body.Close()

	select {
	case cancel := <-agent.cancels:
		if cancel.TransferID != "dl-abort-1" {
			t.Errorf("取消信令应针对这次下载,实际 %q", cancel.TransferID)
		}
	case <-time.After(5 * time.Second):
		t.Error("客户端中途断开:Relay 应让 Agent 停下(以前不发取消,Agent 把剩下的整个文件发完)")
	}

	// 等处理函数收尾:失败 +1、成功不动
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap := metrics.Snapshot()
		if snap["xfer_download_failures"] == int64(1) && snap["xfer_downloads_total"] == int64(0) {
			return
		}
		if snap["xfer_downloads_total"] != int64(0) {
			break // 已经记成成功了,再等也不会变回去
		}
		time.Sleep(20 * time.Millisecond)
	}
	snap := metrics.Snapshot()
	t.Errorf("没传完的下载被记成成功: downloads_total=%v failures=%v", snap["xfer_downloads_total"], snap["xfer_download_failures"])
}

// 空文件的下载是传完:记成功。以前按「写出过字节」判,空文件记成失败。
func TestEmptyDownloadCountsAsSuccess(t *testing.T) {
	oldMetrics := metrics
	metrics = &Metrics{StartedAt: time.Now()}
	t.Cleanup(func() { metrics = oldMetrics })

	_, srv := newUploadRelay(t)
	agent := startHoldingAgent(t, srv, "dl-empty", nil, nil, nil)
	waitAgentsOnline(t, srv, "dl-empty")

	res := startDownload(srv, "dl-empty", "dl-empty-1")
	select {
	case id := <-agent.downloadInits:
		if id != "dl-empty-1" {
			t.Fatalf("下载 init 的 transfer_id 应是 dl-empty-1,实际 %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Agent 没收到下载 init")
	}
	close(agent.release)
	got := waitResult(t, "空文件下载", res, 5*time.Second)
	if got.code != http.StatusOK || got.body != "" {
		t.Fatalf("空文件应 200 加空 body,实际 %+v", got)
	}
	snap := metrics.Snapshot()
	if snap["xfer_downloads_total"] != int64(1) || snap["xfer_download_failures"] != int64(0) {
		t.Errorf("空文件下载应记成功: downloads_total=%v failures=%v", snap["xfer_downloads_total"], snap["xfer_download_failures"])
	}
}

// 整文件下载的应答头带文件大小(X-Xfer-Size,2026-12-25):客户端拿它对长度——应答正常收尾了、字节却不够的事
// 是有的(Agent 断线、被代理掐断)。分片下载(offset / limit)的应答只是文件的一段,不带。
func TestDownloadResponseCarriesTheFileSize(t *testing.T) {
	_, srv := newUploadRelay(t)
	payload := bytes.Repeat([]byte("SIZED-BODY-!"), 1<<10)
	agent := startHoldingAgentWith(t, srv, "dl-sized", []string{"file", proto.CapXferOffset}, payload, nil, nil)
	waitAgentsOnline(t, srv, "dl-sized")
	close(agent.release) // 下载 init 一到就把数据发出去

	type dlOut struct {
		size, body string
		err        error
	}
	get := func(transferID, extra string) dlOut {
		resp, err := (&http.Client{Timeout: 8 * time.Second}).Post( //nolint:bodyclose // 读完就关
			srv.URL+"/api/transfer/download?agent_id=dl-sized&path=ws%2Fp.bin&transfer_id="+transferID+extra, "application/json", nil)
		if err != nil {
			t.Fatalf("下载 %s: %v", transferID, err)
		}
		defer resp.Body.Close()
		b, rerr := io.ReadAll(resp.Body)
		return dlOut{resp.Header.Get("X-Xfer-Size"), string(b), rerr}
	}

	whole := get("dl-sized-1", "")
	if whole.err != nil || whole.body != string(payload) {
		t.Fatalf("整文件下载应原样收到 payload:读错 %v,长度 %d(应 %d)", whole.err, len(whole.body), len(payload))
	}
	if whole.size != fmt.Sprint(len(payload)) {
		t.Errorf("整文件下载的应答头 X-Xfer-Size 应是文件大小 %d,实际 %q", len(payload), whole.size)
	}
	part := get("dl-sized-2", "&offset=10&limit=100")
	if part.err != nil {
		t.Fatalf("分片下载:读错 %v", part.err)
	}
	if part.size != "" {
		t.Errorf("分片下载的应答只是文件的一段,不该带 X-Xfer-Size,实际 %q", part.size)
	}
}

// Agent 在下载途中断线:客户端这头必须以错误结束,不能是「读完了」。
// 修前 Relay 把缓冲里的发完就让应答正常收尾——客户端看到的是正常的 EOF:整文件下载(不超过 50MB 的文件
// 走的正是这条路)把半截文件落盘、报成功。分片下载逐片对长度、直连下载 2026-12-24 起对长度,都不受影响。
func TestAgentLeavingMidDownloadIsAnErrorForTheClient(t *testing.T) {
	oldMetrics := metrics
	metrics = &Metrics{StartedAt: time.Now()}
	t.Cleanup(func() { metrics = oldMetrics })

	_, srv := newUploadRelay(t)
	payload := bytes.Repeat([]byte("CUT-SHORT-."), 1<<16) // 1MB,够客户端先读到一段
	agent := startHoldingAgent(t, srv, "dl-cut", payload, nil, nil)
	drop := agent.setDropAfterData()
	waitAgentsOnline(t, srv, "dl-cut")

	type respResult struct {
		resp *http.Response
		err  error
	}
	respCh := make(chan respResult, 1)
	go func() {
		resp, err := (&http.Client{Timeout: 20 * time.Second}).Post( //nolint:bodyclose // 应答交给下面:读完(或读出错)之后由用例关掉
			srv.URL+"/api/transfer/download?agent_id=dl-cut&path=ws%2Fbig.bin&transfer_id=dl-cut-1", "application/json", nil)
		respCh <- respResult{resp, err}
	}()
	select {
	case id := <-agent.downloadInits:
		if id != "dl-cut-1" {
			t.Fatalf("下载 init 的 transfer_id 应是 dl-cut-1,实际 %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Agent 没收到下载 init")
	}
	close(agent.release)

	var resp *http.Response
	select {
	case got := <-respCh:
		if got.err != nil {
			t.Fatalf("下载请求失败: %v", got.err)
		}
		resp = got.resp
	case <-time.After(10 * time.Second):
		t.Fatal("Agent 开始发之后 10 秒还没拿到应答头")
	}
	// 先读 64KB:数据已经在路上了(这一步修前修后都一样)
	if n, err := io.ReadFull(resp.Body, make([]byte, 64<<10)); err != nil {
		t.Fatalf("先读 64KB(读到 %d): %v;应答 %s", n, err, resp.Status)
	}
	close(drop) // Agent 断线:数据帧发了一部分,没有 isLast
	rest, rerr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if rerr == nil {
		t.Fatalf("Agent 断线之后应答正常收尾了:客户端又读到 %d 字节、没有报错——半截文件会被当成下载完成", len(rest))
	}
	// 中断的记账照旧:失败 +1、成功不动
	snap := metrics.Snapshot()
	if snap["xfer_download_failures"] != int64(1) || snap["xfer_downloads_total"] != int64(0) {
		t.Errorf("没传完的下载应记失败: downloads_total=%v failures=%v", snap["xfer_downloads_total"], snap["xfer_download_failures"])
	}
}

// 「没传完就掐断应答」在 HTTP/2 下也成立吗——Relay 直接跑 TLS 时,Go 的客户端默认协商 h2。
// 这里不看 Relay,只钉住前提:处理函数写了一部分之后 panic(http.ErrAbortHandler),客户端读到的是错误,不是正常的 EOF。
func TestAbortedResponseIsAnErrorForHTTP2ClientsToo(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 4096))
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond) // 客户端这时候已经读到前面那一段
		panic(http.ErrAbortHandler)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Post(srv.URL+"/x", "application/json", nil) //nolint:bodyclose // 读完就关
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("这条用例要走 HTTP/2,实际 %s", resp.Proto)
	}
	_, rerr := io.ReadAll(resp.Body)
	if rerr == nil {
		t.Fatal("HTTP/2:应答被掐断之后客户端读到的是正常的 EOF——半截的下载会被当成传完")
	}
}
