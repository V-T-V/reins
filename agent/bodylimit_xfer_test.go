package main

// 第五轮第四十六批(2026-12-29):Agent 侧直连监听读请求体等多久——把空闲超时调短来测的几条(用到修后才有的名字 bodyIdleTimeout)。
// 用默认的 30 秒测的两条在 body_stall_default_test.go(修前修后都编译得过;修前红)。

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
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

	"github.com/V-T-V/reins/proto"
)

// b46ShortIdle 把空闲超时调到 d,用完还原。
func b46ShortIdle(t *testing.T, d time.Duration) {
	t.Helper()
	old := bodyIdleTimeout
	bodyIdleTimeout = d
	t.Cleanup(func() { bodyIdleTimeout = old })
}

// TestXferBodyIdleDefaultsToThirtySeconds 默认值与 Relay 侧一致(文档里写「最多 30 秒」),钉住。
func TestXferBodyIdleDefaultsToThirtySeconds(t *testing.T) {
	if bodyIdleTimeout != 30*time.Second {
		t.Errorf("默认的空闲超时应当是 30 秒,得到 %v", bodyIdleTimeout)
	}
}

// TestAStalledXferBodyIsCutOffWithShortIdle 空闲超时调到 200 毫秒:票据不对、请求体停住的,200 毫秒上下拿到 401、连接关掉;
// metrics 同款(handler 不读请求体)也一样拿到应答。
func TestAStalledXferBodyIsCutOffWithShortIdle(t *testing.T) {
	b46ShortIdle(t, 200*time.Millisecond)
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	for _, c := range []struct{ name, path string }{
		{"data 票据不对", "/xfer/data?transfer_id=nope"},
		{"fetch 票据不对", "/xfer/fetch?transfer_id=nope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := b46Stall(t, srv, c.path, nil, "ab", 100, 3*time.Second)
			if res.err != nil {
				t.Fatal(res.err)
			}
			if !strings.HasPrefix(res.resp, "HTTP/1.1 401") {
				t.Errorf("停住的请求体应当在空闲超时之后回 401,得到: %.200s", res.resp)
			}
			if !res.closed {
				t.Errorf("回了之后应当关掉这条连接(请求体没读完,不能复用)")
			}
			if res.after > 2*time.Second {
				t.Errorf("空闲超时是 200 毫秒,%v 才回", res.after.Round(time.Millisecond))
			}
		})
	}
	// metrics:handler 不读请求体,带停住的请求体的 POST 也要在空闲超时内拿到应答(装配同真机:newMetricsHandler)
	msrv := httptest.NewServer(newMetricsHandler())
	defer msrv.Close()
	conn, err := net.DialTimeout("tcp", msrv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "POST /metrics HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nab")
	start := time.Now()
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("metrics 停住的请求体应当在空闲超时之后有应答,等到 %v: %v", time.Since(start).Round(time.Millisecond), err)
	}
	rest, rerr := io.ReadAll(br)
	if !strings.HasPrefix(status, "HTTP/1.1 200") || rerr != nil {
		t.Errorf("metrics 停住的请求体应当在空闲超时之后拿到 200 并关连接,得到: %s%s(err=%v)", status, rest, rerr)
	}
	if got := time.Since(start); got > 2*time.Second {
		t.Errorf("空闲超时是 200 毫秒,%v 才应答", got.Round(time.Millisecond))
	}
}

// b46BeginUpload 走完票据 + begin,返回 data_token 与目标文件路径。
func b46BeginUpload(t *testing.T, srv *httptest.Server, ws, name string, size int64, sha string) (string, string) {
	t.Helper()
	cli := &directClient{base: srv.URL, http: srv.Client()}
	target := filepath.Join(ws, name)
	secret := "b46feedfaceb46feedfaceb46feedfaceb46feedfaceb46feedfaceb46"
	xferTickets.Add(proto.XferTicketGrant{
		TicketID:   name,
		SecretHash: ticketSecretHash(secret),
		Path:       target, Direction: "upload",
		ExpiryUnix: time.Now().Add(2 * time.Minute).Unix(),
	})
	cli.token = secret
	ready := cli.begin(t, name, target, "upload", map[string]any{
		"transfer_id": name, "size": size, "sha256": sha,
	})
	token, _ := ready["data_token"].(string)
	if token == "" {
		t.Fatal("begin 应签发 data_token")
	}
	return token, target
}

// TestASlowButSteadyXferUploadIsNotCutOff 空闲超时管的是「两次读到数据之间」,不是整个 body:每 80 毫秒发一块、
// 总共发 0.8 秒的照常收完(空闲超时 200 毫秒)。
func TestASlowButSteadyXferUploadIsNotCutOff(t *testing.T) {
	b46ShortIdle(t, 200*time.Millisecond)
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	content := bytes.Repeat([]byte("trickle-"), 1024) // 8 KiB
	sum := sha256.Sum256(content)
	token, target := b46BeginUpload(t, srv, ws, "b46-trickle", int64(len(content)), hex.EncodeToString(sum[:]))

	raw, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn := tlsClientForTest(t, raw)
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	_, err = io.WriteString(conn, fmt.Sprintf("POST /xfer/data?transfer_id=b46-trickle HTTP/1.1\r\nHost: x\r\nContent-Type: application/octet-stream\r\nX-Reins-Data-Token: %s\r\nContent-Length: %d\r\n\r\n", token, len(content)))
	if err != nil {
		t.Fatal(err)
	}
	for len(content) > 0 {
		n := 512
		if n > len(content) {
			n = len(content)
		}
		if _, err := conn.Write(content[:n]); err != nil {
			t.Fatalf("发数据: %v", err)
		}
		content = content[n:]
		time.Sleep(80 * time.Millisecond)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("一直在发的上传应当照常收完(连接被掐的话这里读不到应答): %v", err)
	}
	defer resp.Body.Close()
	var result struct {
		SHA256 string `json:"sha256"`
		Bytes  int64  `json:"bytes"`
		Error  string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode != 200 || result.SHA256 != hex.EncodeToString(sum[:]) || result.Bytes != 8192 {
		t.Errorf("一直在发的上传应当 200 且校验相符,得到 %d: sha=%s bytes=%d err=%s", resp.StatusCode, result.SHA256, result.Bytes, result.Error)
	}
	if got, _ := os.ReadFile(target); len(got) != 8192 {
		t.Errorf("落盘的文件应当是 8192 字节,得到 %d", len(got))
	}
}

// TestTheIdleDeadlineDoesNotCarryOverToTheNextXferRequest 读超时只管请求体:同一条 keep-alive 连接上,上一个请求
// 读完请求体之后歇一会儿(比空闲超时长)再来一个请求,照常处理——不会被上一个请求留下的读超时掐掉。
func TestTheIdleDeadlineDoesNotCarryOverToTheNextXferRequest(t *testing.T) {
	b46ShortIdle(t, 200*time.Millisecond)
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	raw, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn := tlsClientForTest(t, raw)
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReader(conn)
	send := func(what string) {
		t.Helper()
		body := `{"path":"x","direction":"upload"}`
		_, err := io.WriteString(conn, fmt.Sprintf("POST /xfer/probe HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nX-Reins-Ticket: nope:nope\r\nContent-Length: %d\r\n\r\n%s", len(body), body))
		if err != nil {
			t.Fatalf("%s: 发请求: %v", what, err)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("%s: 读应答(连接被掐的话这里读不到): %v", what, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Logf("%s: %s %s", what, resp.Status, string(b))
	}
	send("第一个请求")
	time.Sleep(700 * time.Millisecond) // 比空闲超时长:连接空闲着也不该被掐
	send("歇了 700 毫秒之后的第二个请求")
}

// TestAStalledAuthorizedXferUploadIsCutOffWithShortIdle 过了 begin 的客户端把数据发一半停住(空闲超时 200 毫秒):
// 按数据流中断回 400、收到的部分留在 .part 里供续传、连接关掉。修前读 body 没有任何超时,一直等。
func TestAStalledAuthorizedXferUploadIsCutOffWithShortIdle(t *testing.T) {
	b46ShortIdle(t, 200*time.Millisecond)
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	sum := sha256.Sum256(bytes.Repeat([]byte("x"), 4096))
	token, target := b46BeginUpload(t, srv, ws, "b46-stall2", 4096, hex.EncodeToString(sum[:]))

	res := b46Stall(t, srv, "/xfer/data?transfer_id=b46-stall2",
		map[string]string{"X-Reins-Data-Token": token, "Content-Type": "application/octet-stream"}, "MZ", 4096, 3*time.Second)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if !strings.HasPrefix(res.resp, "HTTP/1.1 400") || !strings.Contains(res.resp, "数据流中断") {
		t.Errorf("停住的上传应当在空闲超时之后按数据流中断回 400,得到: %.200s", res.resp)
	}
	if !res.closed {
		t.Errorf("应答之后应当关掉这条连接")
	}
	if res.after > 2*time.Second {
		t.Errorf("空闲超时是 200 毫秒,%v 才回", res.after.Round(time.Millisecond))
	}
	part, err := os.ReadFile(target + ".part")
	if err != nil || string(part) != "MZ" {
		t.Errorf("中断的上传应当把收到的部分留在 .part 里供续传(读到 %q、%v)", string(part), err)
	}
}

// tlsClientForTest 把一条裸连接包成不验证书的 TLS 客户端连接(httptest 的自签证书)。
func tlsClientForTest(t *testing.T, raw net.Conn) *tls.Conn {
	t.Helper()
	conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true})
	if err := conn.Handshake(); err != nil {
		t.Fatalf("TLS 握手: %v", err)
	}
	return conn
}
