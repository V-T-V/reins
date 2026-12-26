package main

// 直连数据面的收尾路径(2026-12-24,第五轮第十一批):
//   1. 下载流超过时长上限:客户端必须看到失败,不能把半截「干净地」收尾;流不能比处理函数活得久
//   2. 下载失败(客户端写不下去 / 读文件出错)之后会话当场撤掉
//   3. 空闲会话清扫按自己的节奏跑;正在发的下载不算空闲
//   4. 上传流到的时候会话已经不在:当场回错误,不把整个 body 读完再等 5 分钟
//   5. 客户端数据流中断:已收到的 .part 留着给续传
//   6. 控制通道重连不掐直连会话
//   7. 探活 / 握手的请求体有读时限(没有票据的连接不能靠慢速请求体一直占着)

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// directDownloadTicket 给 path 签一张下载票据,返回 begin 的结果。
func directDownloadTicket(t *testing.T, cli *directClient, ticketID, path, transferID string) map[string]any {
	t.Helper()
	secret := "d1ecd1ecd1ecd1ecd1ecd1ecd1ecd1ecd1ecd1ecd1ecd1ecd1ecd1ecd1ec"
	xferTickets.Add(proto.XferTicketGrant{
		TicketID: ticketID, SecretHash: ticketSecretHash(secret),
		Path: path, Direction: "download", ExpiryUnix: time.Now().Add(time.Minute).Unix(),
	})
	cli.token = secret
	return cli.begin(t, ticketID, path, "download", map[string]any{"transfer_id": transferID})
}

// directUploadTicket 给 path 签一张上传票据,返回 begin 的结果。
func directUploadTicket(t *testing.T, cli *directClient, ticketID, path, transferID string, size int64, extra map[string]any) map[string]any {
	t.Helper()
	secret := "a11ve5a11ve5a11ve5a11ve5a11ve5a11ve5a11ve5a11ve5a11ve5a11ve5a11ve5"
	xferTickets.Add(proto.XferTicketGrant{
		TicketID: ticketID, SecretHash: ticketSecretHash(secret),
		Path: path, Direction: "upload", ExpiryUnix: time.Now().Add(time.Minute).Unix(),
	})
	cli.token = secret
	body := map[string]any{"transfer_id": transferID, "size": size}
	for k, v := range extra {
		body[k] = v
	}
	return cli.begin(t, ticketID, path, "upload", body)
}

// readPaced 每读一块睡一小会儿,返回读到的字节数与第一个非 EOF 的错误。
func readPaced(r io.Reader, chunk int, pause time.Duration) (int64, error) {
	buf := make([]byte, chunk)
	var total int64
	for {
		n, err := r.Read(buf)
		total += int64(n)
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
		time.Sleep(pause)
	}
}

// setVarP 临时改一个包级的时长,用例结束还原。
func setDur(t *testing.T, p *time.Duration, v time.Duration) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// 1. 下载流超过时长上限。
//
// 以前:处理函数到点直接返回,net/http 把响应缓冲回收进池子;流协程还在发,下一笔写的
// 就是别人正在用的缓冲——实测是进程崩溃(空指针,没人接)。就算没崩,响应也是被正常收尾的:
// 客户端拿到半截却看不出错。
func TestXferDirectFetchTimeoutAborts(t *testing.T) {
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	cli := &directClient{base: srv.URL, http: srv.Client()}

	content := bytes.Repeat([]byte("SLOW-DL-"), 1<<20) // 8MB
	src := filepath.Join(ws, "slow.bin")
	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}
	ready := directDownloadTicket(t, cli, "slow-dl", src, "dx-slow")

	setDur(t, &xferFetchTimeout, 200*time.Millisecond)

	req, _ := http.NewRequest("POST", srv.URL+"/xfer/fetch?transfer_id=dx-slow", nil)
	req.Header.Set("X-Reins-Data-Token", ready["data_token"].(string))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fetch HTTP %d", resp.StatusCode)
	}

	// 慢慢读:服务端的流在时限到了之后还在发
	got, rerr := readPaced(resp.Body, 32<<10, 4*time.Millisecond)
	t.Logf("读到 %d/%d 字节,err=%v", got, len(content), rerr)
	if rerr == nil {
		t.Errorf("超过时长上限的下载被干净地收尾了:客户端读到 %d/%d 字节、没有报错——半截文件与完整文件分不开", got, len(content))
	}
	if got >= int64(len(content)) {
		t.Errorf("时限 200ms 内不该把 8MB 读完: %d", got)
	}
	// 流停了、会话撤了(文件句柄不挂着)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, live := transfers.session("dx-slow"); !live {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("到点之后会话还挂在表里")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 2. 下载失败之后会话当场撤掉。
// 以前失败路径不撤:留一个文件已关的死会话在表里,要等空闲清扫;期间同一个 ID 再 init
// 被「传输 ID 已在进行中」拒绝。
func TestStreamDownloadFailureReleasesSession(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	src := filepath.Join(tmp, "dl.bin")
	if err := os.WriteFile(src, bytes.Repeat([]byte("payload"), 4096), 0644); err != nil {
		t.Fatal(err)
	}
	for _, fail := range []struct {
		name  string
		write func([]byte) error
	}{
		{"客户端断开", func([]byte) error { return errors.New("write: broken pipe") }},
		{"响应已结束", func([]byte) error { return context.Canceled }},
	} {
		t.Run(fail.name, func(t *testing.T) {
			if ready := te.HandleInit(proto.FileTransferInit{TransferID: "dead-1", Direction: "download", Path: src}); !ready.Accepted {
				t.Fatalf("init 应成功: %s", ready.Reason)
			}
			var got proto.FileTransferComplete
			te.streamDownload(t.Context(), "dead-1", fail.write, nil, func(proto.FileTransferProgress) {}, func(c proto.FileTransferComplete) { got = c })
			if got.Success {
				t.Fatal("写失败应当报失败")
			}
			if _, still := te.session("dead-1"); still {
				t.Fatalf("下载失败后会话还在表里(%s):文件已关,却要等空闲清扫才能再用这个 ID", got.Error)
			}
			// 同一个 ID 马上能重新 init
			if ready := te.HandleInit(proto.FileTransferInit{TransferID: "dead-1", Direction: "download", Path: src}); !ready.Accepted {
				t.Errorf("失败之后同一个 ID 应能重新 init: %s", ready.Reason)
			}
			te.Cancel("dead-1") // 收尾:下一个子用例还要用这个 ID
		})
	}
}

// 3a. 空闲会话清扫按自己的节奏跑。
// 阈值写的是 2 分钟,可它只挂在孤儿分片那个 30 分钟一轮的扫描上(启动后第一轮也是 30 分钟后):
// 直连 begin 之后客户端崩了,它占着的上传路径要等 30 ~ 60 分钟才放,同一文件的后续上传
// 一直被「路径被占用」拒绝。
func TestIdleSessionsSweptOnTheirOwnCadence(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	setDur(t, &orphanSweepEvery, time.Hour) // 孤儿分片的扫描在本用例里一次都不该跑
	setDur(t, &idleSweepEvery, 20*time.Millisecond)
	setDur(t, &idleSessionAfter, 40*time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go te.SweepOrphanPartsLoop(ctx)

	target := filepath.Join(tmp, "dangling.bin")
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "idle-1", Direction: "upload", Path: target, Size: 10}); !ready.Accepted {
		t.Fatalf("init 应成功: %s", ready.Reason)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, live := te.session("idle-1"); !live {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("悬空会话 2 秒内没被清扫(阈值 40ms、清扫间隔 20ms)")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "idle-2", Direction: "upload", Path: target, Size: 10}); !ready.Accepted {
		t.Errorf("清扫之后路径占用应放掉: %s", ready.Reason)
	}
	if _, err := os.Stat(target + ".part"); err != nil {
		t.Errorf("清扫不该删 .part(收到的部分留着续传): %v", err)
	}
	te.Cancel("idle-2") // 收尾
}

// 3b. 正在发的下载不算空闲:进度回调 500ms 才发一次,慢链路上两块之间可以隔很久。
// 以前清扫只看上一次进度的时刻——清扫那一轮正好落在这个空档里,下载就被掐掉
// (「读文件失败: file already closed」)。
func TestIdleSweepKeepsStreamingDownloads(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	src := filepath.Join(tmp, "slow-dl.bin")
	content := bytes.Repeat([]byte("STREAMING-"), 1<<16) // 768KB,好几块
	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "slow-1", Direction: "download", Path: src}); !ready.Accepted {
		t.Fatalf("init 应成功: %s", ready.Reason)
	}

	release := make(chan struct{})
	var got []byte
	done := make(chan proto.FileTransferComplete, 1)
	go te.streamDownload(t.Context(), "slow-1", func(b []byte) error {
		<-release // 客户端读得慢:每一块都卡一会儿
		got = append(got, b...)
		return nil
	}, nil, func(proto.FileTransferProgress) {}, func(c proto.FileTransferComplete) { done <- c })

	time.Sleep(50 * time.Millisecond) // 比空闲阈值长
	if n := te.sweepIdleSessions(30 * time.Millisecond); n != 0 {
		t.Errorf("正在发的下载被当成空闲清扫掉了 %d 个", n)
	}
	close(release)
	select {
	case c := <-done:
		if !c.Success {
			t.Fatalf("下载应成功: %s", c.Error)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("下载内容不符: %d bytes", len(got))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("流没有结束")
	}
	// 没在发的会话照常清
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "idle-2", Direction: "download", Path: src}); !ready.Accepted {
		t.Fatalf("init 应成功: %s", ready.Reason)
	}
	time.Sleep(5 * time.Millisecond)
	if n := te.sweepIdleSessions(0); n != 1 {
		t.Errorf("没在发的会话应被清扫: %d", n)
	}
}

// 4. 上传流到的时候会话已经不在。
// 以前:数据一段段喂进去、引擎找不到会话什么也不说,handler 把整个 body 读完、再等 5 分钟
// 才回 504。
func TestXferDirectDataFailsFastWhenSessionIsGone(t *testing.T) {
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	cli := &directClient{base: srv.URL, http: srv.Client()}

	target := filepath.Join(ws, "gone.bin")
	ready := directUploadTicket(t, cli, "gone", target, "dx-gone", 8<<20, nil)
	setDur(t, &xferDataWait, 3*time.Second)

	// 客户端还没开始发,会话就没了(空闲清扫 / 经 Relay 取消)
	transfers.Cancel("dx-gone")

	start := time.Now()
	req, _ := http.NewRequest("POST", srv.URL+"/xfer/data?transfer_id=dx-gone", bytes.NewReader(bytes.Repeat([]byte{7}, 8<<20)))
	req.Header.Set("X-Reins-Data-Token", ready["data_token"].(string))
	resp, err := srv.Client().Do(req)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	t.Logf("HTTP %d 用时 %v: %s", resp.StatusCode, elapsed, out.Error)
	if elapsed >= 2*time.Second {
		t.Errorf("会话已经不在,还是把 body 读完又等到了超时:HTTP %d 用时 %v", resp.StatusCode, elapsed)
	}
	if resp.StatusCode != http.StatusGone {
		t.Errorf("会话已经不在应回 410(重新 begin),实际 HTTP %d", resp.StatusCode)
	}
}

// 5. 客户端数据流中断:已收到的 .part 留着给续传。
// 以前走的是「取消」:连 .part 一起删——直连断了回落中继,只能从头传。
func TestXferDirectUploadInterruptedKeepsPartForResume(t *testing.T) {
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	cli := &directClient{base: srv.URL, http: srv.Client()}

	content := bytes.Repeat([]byte("RESUME-ME-"), 1<<18) // 2.5MB
	sum := sha256.Sum256(content)
	wantSHA := hex.EncodeToString(sum[:])
	target := filepath.Join(ws, "resume.bin")
	ready := directUploadTicket(t, cli, "resume", target, "dx-resume", int64(len(content)), map[string]any{"sha256": wantSHA})

	// 发到三分之一把连接掐断
	sent := len(content) / 3
	host := strings.TrimPrefix(srv.URL, "https://")
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", host, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // 测试
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "POST /xfer/data?transfer_id=dx-resume HTTP/1.1\r\nHost: %s\r\nX-Reins-Data-Token: %s\r\nContent-Length: %d\r\n\r\n",
		host, ready["data_token"].(string), len(content))
	if _, err := conn.Write(content[:sent]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond) // 让服务端把这一段落盘
	conn.Close()
	time.Sleep(300 * time.Millisecond)

	info, err := os.Stat(target + ".part")
	if err != nil {
		t.Fatalf("数据流中断之后 .part 没了(%v):回落中继只能从头传", err)
	}
	t.Logf("中断时已落盘 %d 字节", info.Size())
	if info.Size() == 0 || info.Size() > int64(sent) {
		t.Fatalf(".part 大小不对: %d(发出 %d)", info.Size(), sent)
	}

	// 同一个文件再 init:从断点续
	ready2 := directUploadTicket(t, cli, "resume-2", target, "dx-resume-2", int64(len(content)), map[string]any{"sha256": wantSHA})
	off := int64(ready2["resume_offset"].(float64))
	if off != info.Size() {
		t.Fatalf("续传偏移应等于已落盘的大小: got %d want %d", off, info.Size())
	}
	req, _ := http.NewRequest("POST", srv.URL+"/xfer/data?transfer_id=dx-resume-2", bytes.NewReader(content[off:]))
	req.Header.Set("X-Reins-Data-Token", ready2["data_token"].(string))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
		Error  string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&result)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("续传失败 HTTP %d: %s", resp.StatusCode, result.Error)
	}
	// 摘要覆盖整个文件(续传前缀 + 这一段);字节数只算这一段收到的
	if result.SHA256 != wantSHA || result.Bytes != int64(len(content))-off {
		t.Errorf("续传结果不符: bytes=%d want %d sha=%s", result.Bytes, int64(len(content))-off, result.SHA256)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, content) {
		t.Errorf("落盘内容不符: %d bytes", len(got))
	}
}

// 6. 控制通道重连不掐直连会话。
// 直连监听是进程级的、数据不过控制通道;可会话表是共用的,控制通道一重连 CloseAll 把它们
// 一起关了——局域网里正在传的那一条跟着失败,回落中继从头传。
func TestCloseAllKeepsDirectSessions(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	src := filepath.Join(tmp, "dl.bin")
	content := bytes.Repeat([]byte("DIRECT-ALIVE"), 1<<14)
	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}
	up := filepath.Join(tmp, "up.bin")

	// 直连:下载 + 上传
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "direct-dl", Direction: "download", Path: src}); !ready.Accepted {
		t.Fatalf("直连下载 init 应成功: %s", ready.Reason)
	}
	te.MarkDirect("direct-dl")
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "direct-up", Direction: "upload", Path: up, Size: 100}); !ready.Accepted {
		t.Fatalf("直连上传 init 应成功: %s", ready.Reason)
	}
	te.MarkDirect("direct-up")
	// 中继:控制通道断了必须关
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "relay-dl", Direction: "download", Path: src}); !ready.Accepted {
		t.Fatalf("中继下载 init 应成功: %s", ready.Reason)
	}

	te.CloseAll()

	if _, live := te.session("relay-dl"); live {
		t.Error("中继会话应在 CloseAll 里关掉")
	}
	if _, live := te.session("direct-dl"); !live {
		t.Fatal("直连下载会话被 CloseAll 掐掉了")
	}
	if _, live := te.session("direct-up"); !live {
		t.Fatal("直连上传会话被 CloseAll 掐掉了")
	}
	if _, busy := te.pathInUse[pathKey(up)]; !busy {
		t.Error("直连上传会话还活着,它占着的路径不该被放掉(否则两个会话写同一个 .part)")
	} else if ready := te.HandleInit(proto.FileTransferInit{TransferID: "other-up", Direction: "upload", Path: up, Size: 1}); ready.Accepted {
		t.Error("同一个路径还有一个直连上传在传,不该再开一个")
	}
	// 直连下载照常传完
	var got []byte
	var c proto.FileTransferComplete
	te.streamDownload(t.Context(), "direct-dl", func(b []byte) error { got = append(got, b...); return nil }, nil, func(proto.FileTransferProgress) {}, func(x proto.FileTransferComplete) { c = x })
	if !c.Success || !bytes.Equal(got, content) {
		t.Errorf("直连下载应成功: success=%v err=%q bytes=%d", c.Success, c.Error, len(got))
	}
	// 直连上传照常收数据(会话要是被关了,写文件会失败、会话当场撤掉)
	te.ReceiveUploadData("direct-up", []byte("hello"), false, func(proto.FileTransferProgress) {}, func(proto.FileTransferComplete) {})
	if sess, live := te.session("direct-up"); !live {
		t.Error("直连上传会话被 CloseAll 掐掉了:再收数据时写文件失败")
	} else {
		sess.mu.Lock()
		done := sess.bytesDone
		sess.mu.Unlock()
		if done != 5 {
			t.Errorf("直连上传应还能收数据: bytesDone=%d", done)
		}
	}
	// 取消对直连会话照常有效(收尾)
	te.Cancel("direct-up")
	te.Cancel("direct-dl")
	if n := len(te.sessions); n != 0 {
		t.Errorf("收尾:两个直连会话都取消之后表里应空,剩 %d", n)
	}
	if busy := len(te.pathInUse); busy != 0 {
		t.Errorf("收尾:路径占用应清空,剩 %d", busy)
	}
}

// 7. 探活 / 握手的请求体有读时限。
// ReadHeaderTimeout 只管请求头;请求头之后一个字节一个字节地拖着发,连接就一直占着——
// 不需要票据。
func TestXferDirectSmallBodyHasReadDeadline(t *testing.T) {
	for _, path := range []string{"/xfer/probe", "/xfer/begin"} {
		t.Run(path, func(t *testing.T) {
			srv := startTestDirectServer(t, t.TempDir())
			setDur(t, &xferBodyReadWait, 300*time.Millisecond)

			host := strings.TrimPrefix(srv.URL, "https://")
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", host, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // 测试
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: 200\r\n\r\n{", path, host)

			// 要么读到应答(请求体读超时 → 400),要么连接被关;不能一直没动静
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 512)
			n, err := conn.Read(buf)
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatalf("慢速请求体的连接 3 秒还没动静(没有票据也能一直占着): %v", err)
			}
			t.Logf("n=%d err=%v 首行=%q", n, err, firstLine(buf[:n]))
		})
	}
}

func firstLine(b []byte) string {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return strings.TrimRight(string(b[:i]), "\r")
	}
	return string(b)
}

// 8. fetch 到的时候会话已经不在(begin 之后隔太久被清扫):回 410,不是 200 加空 body。
func TestXferDirectFetchFailsWhenSessionIsGone(t *testing.T) {
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	cli := &directClient{base: srv.URL, http: srv.Client()}
	src := filepath.Join(ws, "gone-dl.bin")
	if err := os.WriteFile(src, []byte("never sent"), 0644); err != nil {
		t.Fatal(err)
	}
	ready := directDownloadTicket(t, cli, "gone-dl", src, "dx-gone-dl")
	transfers.Cancel("dx-gone-dl")

	req, _ := http.NewRequest("POST", srv.URL+"/xfer/fetch?transfer_id=dx-gone-dl", nil)
	req.Header.Set("X-Reins-Data-Token", ready["data_token"].(string))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Errorf("会话已经不在应回 410,实际 HTTP %d、body %q(客户端会把空的 200 当成一个空文件)", resp.StatusCode, string(body))
	}
}

//  9. 中继路径:客户端的上传流断了——Relay 转来的取消带 keep_partial,已收到的部分留着续传;
//     不带的(真要丢弃这次上传)照旧删 .part。走全局引擎:取消信令的处理函数只认它。
func TestRelayAbortKeepsTheReceivedPart(t *testing.T) {
	useGlobalEngine(t)
	tmp := t.TempDir()
	up := filepath.Join(tmp, "relay-up.bin")
	noopProgress := func(proto.FileTransferProgress) {}
	noopComplete := func(proto.FileTransferComplete) {}
	cancelFromRelay := func(id string, keep bool) {
		env, err := proto.NewEnvelope(proto.TypeFileTransferCancel, "relay", "agent",
			proto.FileTransferCancel{TransferID: id, Reason: "client aborted: unexpected EOF", KeepPartial: keep})
		if err != nil {
			t.Fatal(err)
		}
		handleTransferCancel(env)
	}

	if ready := transfers.HandleInit(proto.FileTransferInit{TransferID: "ra-1", Direction: "upload", Path: up, Size: 1000}); !ready.Accepted {
		t.Fatalf("init 应成功: %s", ready.Reason)
	}
	transfers.ReceiveUploadData("ra-1", []byte("0123456789"), false, noopProgress, noopComplete)
	cancelFromRelay("ra-1", true)
	if _, live := transfers.session("ra-1"); live {
		t.Error("取消之后会话应撤掉")
	}
	info, err := os.Stat(up + ".part")
	if err != nil || info.Size() != 10 {
		t.Fatalf("带 keep_partial 的取消应留下已收到的 10 字节: info=%v err=%v(删了的话重传只能从头来)", info, err)
	}
	// 带期望摘要的重传(CLI 的重试、拿可定位 reader 的 SDK)从断点续。不带摘要的重传不接着传
	// (没法核对已有的半截是不是这次的内容,2026-12-25;见 filetransfer_hashless_test.go)。
	content := append([]byte("0123456789"), bytes.Repeat([]byte("z"), 990)...)
	ready := transfers.HandleInit(proto.FileTransferInit{TransferID: "ra-2", Direction: "upload", Path: up, Size: 1000,
		SHA256: computeTestSHA256(t, content)})
	if !ready.Accepted || ready.ResumeOffset != 10 {
		t.Fatalf("路径应放掉、下一次从断点续: accepted=%v resume=%d %s", ready.Accepted, ready.ResumeOffset, ready.Reason)
	}
	transfers.Cancel("ra-2") // 收尾(真取消:连 .part 一起删)

	if ready := transfers.HandleInit(proto.FileTransferInit{TransferID: "ra-3", Direction: "upload", Path: up, Size: 1000}); !ready.Accepted {
		t.Fatalf("init 应成功: %s", ready.Reason)
	}
	transfers.ReceiveUploadData("ra-3", []byte("0123456789"), false, noopProgress, noopComplete)
	cancelFromRelay("ra-3", false)
	if _, err := os.Stat(up + ".part"); !os.IsNotExist(err) {
		t.Errorf("不带 keep_partial 的取消应删 .part: %v", err)
	}
}

// useGlobalEngine 这条用例用全局的 transfers:放行路径,结束时关掉会话、还原策略。
func useGlobalEngine(t *testing.T) {
	t.Helper()
	orig := transfers.policy
	transfers.SetPolicy(allowAllPaths)
	t.Cleanup(func() {
		transfers.CloseAll()
		transfers.policy = orig
	})
}

//  11. 取消了的下载流不再往下写。限速等待会因取消提前返回(「放弃节流」),要是就这么接着写,
//     取消之后还能再发出去一块。
func TestStreamDownloadStopsWhenCancelled(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	src := filepath.Join(tmp, "cancel-dl.bin")
	if err := os.WriteFile(src, bytes.Repeat([]byte("CANCEL-"), 1<<16), 0644); err != nil {
		t.Fatal(err)
	}
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "cancel-1", Direction: "download", Path: src}); !ready.Accepted {
		t.Fatalf("init 应成功: %s", ready.Reason)
	}
	te.SetSendRateLimit(1) // 每秒 1 字节:第一块就停在限速等待上

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	writes := 0
	var got proto.FileTransferComplete
	te.streamDownload(ctx, "cancel-1", func([]byte) error { writes++; return nil }, nil, func(proto.FileTransferProgress) {}, func(c proto.FileTransferComplete) { got = c })
	if got.Success || !strings.Contains(got.Error, "已取消") {
		t.Errorf("取消之后应以「已取消」结束: %+v", got)
	}
	if writes != 0 {
		t.Errorf("取消之后不该再往下写: 写了 %d 块", writes)
	}
}

// wsRecorder 一条真 WebSocket 连接,把对面发来的信令排进 got。
type wsRecorder struct {
	wc  *wsConn
	got chan proto.Envelope
}

func newWSRecorder(t *testing.T) *wsRecorder {
	t.Helper()
	got := make(chan proto.Envelope, 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		go func() {
			defer c.CloseNow()
			for {
				mt, data, err := c.Read(context.Background()) // 读循环不能用请求的 context
				if err != nil {
					return
				}
				if mt != websocket.MessageText {
					continue
				}
				var env proto.Envelope
				if json.Unmarshal(data, &env) == nil {
					got <- env
				}
			}
		}()
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, srv.URL, nil) //nolint:bodyclose // 成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { c.CloseNow() })
	wc := newWSConn(c)
	wc.startWriter(ctx)
	return &wsRecorder{wc: wc, got: got}
}

//  10. 中继路径:数据帧到了、会话已经不在。以前什么也不回,Relay 把剩下的数据照发、再干等 5 分钟,
//     最后报「校验结果未知」。
func TestUploadDataForAVanishedSessionReportsFailure(t *testing.T) {
	rec := newWSRecorder(t)
	defer resultQueue.drain()
	a := &Agent{}

	// 普通数据帧:不回(会话可能是在前一段数据上出的终态,Relay 手里已经有结果)
	a.handleUploadData(t.Context(), rec.wc, proto.BuildBinaryFrame("vanished-1", false, []byte("tail")))
	a.handleUploadData(t.Context(), rec.wc, proto.BuildBinaryFrame("vanished-1", true, nil))

	select {
	case env := <-rec.got:
		var c proto.FileTransferComplete
		if err := env.Decode(&c); err != nil || env.Type != proto.TypeFileTransferComplete {
			t.Fatalf("应收到 file_xfer_complete: type=%s err=%v", env.Type, err)
		}
		if c.TransferID != "vanished-1" || c.Success {
			t.Errorf("应是对这个传输的失败终态: %+v", c)
		}
		if c.Error == "" {
			t.Error("失败终态应带原因")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("isLast 帧到了、会话已经不在:Agent 什么都没回,Relay 只能等到 5 分钟超时再报「结果未知」")
	}
	// 普通数据帧那一笔没有多发终态
	select {
	case env := <-rec.got:
		t.Errorf("普通数据帧不该单独回终态: %s", env.Type)
	case <-time.After(200 * time.Millisecond):
	}
}
