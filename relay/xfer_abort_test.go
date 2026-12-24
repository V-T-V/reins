package main

// 客户端中途断开(第五轮第十一批)。真 Relay + 真 WebSocket + 假 Agent。
//   1. 上传流断了:Relay 给 Agent 的取消信令要送得到、且带 keep_partial——收到的部分是完整文件的
//      前缀,Agent 留着它续传。以前拿已经取消的请求 ctx 去写,实测 30 次里丢 13 次;送到了也不带这个字段,
//      Agent 走「取消」把 .part 一起删。
//   2. 下载读到一半客户端走了:Relay 要让 Agent 停下,并且不能把这次记成下载成功。
//      以前不发取消(Agent 把剩下的整个文件发完),只要写出过字节就记成功。
//   3. Agent 在下载途中断线(第五轮第十六批):客户端这头必须是错误。以前 Relay 把缓冲里的发完就让应答
//      正常收尾,客户端看到的是正常的 EOF——整文件下载把半截文件落盘、报成功。

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	q := "agent_id=abort-agent&path=ws%2Fblob.bin&transfer_id=" + transferID + "&size=1000000"
	req, err := http.NewRequest(http.MethodPost, srvURL+"/api/transfer/upload?"+q, io.MultiReader(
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
