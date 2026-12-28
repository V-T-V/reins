package main

// 第五轮第四十六批(2026-12-29):Agent 侧直连监听读请求体等多久——用默认的 30 秒测的几条。
// 只用到修前修后都有的入口(startTestDirectServer / directClient / xferTickets),可以原样放到修前的代码上跑:
// 修前票据不对、请求体停住 → /xfer/data 与 /xfer/fetch 35 秒内没有 401;票据对、body 停住 → 一直等(读到测试放弃)。
// 调短空闲超时来测的几条在 bodylimit_xfer_test.go(用到修后才有的名字 bodyIdleTimeout)。

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// b46StallResult 一次「发一半就停住」的结果。
type b46StallResult struct {
	resp   string        // 收到的应答(状态行起)
	closed bool          // 服务端把这条连接关了
	after  time.Duration // 从停住到收到状态行等了多久
	err    error         // 等到 wait 也没收到状态行
}

// b46Stall 裸 TLS 发请求头 + 一小段请求体,然后停住:剩下的不发、连接也不关。等到 wait(或服务端关连接为止)。
func b46Stall(t *testing.T, srv *httptest.Server, path string, headers map[string]string, partial string, declared int, wait time.Duration) b46StallResult {
	t.Helper()
	raw, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("连 %s: %v", srv.Listener.Addr(), err)
	}
	defer raw.Close()
	conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true})
	_ = conn.SetDeadline(time.Now().Add(wait + 5*time.Second))
	if err := conn.Handshake(); err != nil {
		t.Fatalf("TLS 握手: %v", err)
	}
	var head strings.Builder
	fmt.Fprintf(&head, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n", path, declared)
	if _, ok := headers["Content-Type"]; !ok {
		fmt.Fprintf(&head, "Content-Type: application/json\r\n")
	}
	for k, v := range headers {
		fmt.Fprintf(&head, "%s: %s\r\n", k, v)
	}
	fmt.Fprintf(&head, "\r\n%s", partial)
	if _, err := io.WriteString(conn, head.String()); err != nil {
		t.Fatalf("发请求头: %v", err)
	}
	start := time.Now()
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		return b46StallResult{err: fmt.Errorf("停住之后 %v 内没有收到状态行(%v)", time.Since(start).Round(time.Millisecond), err)}
	}
	after := time.Since(start)
	// 应答的其余部分读到连接关闭为止:回了之后服务端应当关掉这条连接(请求体没读完,不能复用)
	body, rerr := io.ReadAll(br)
	return b46StallResult{resp: status + string(body), closed: rerr == nil, after: after}
}

// TestAStalledXferBodyIsAnsweredWithinTheDefaultTimeout 票据不对、请求体发一半停住:data 与 fetch 都不读请求体就应答,
// 修前应答发不出去——net/http 写应答之前要替处理函数把剩下的请求体读掉,这一步没有超时(真机 35 秒没应答、没关)。
// 修后最多等到空闲超时(默认 30 秒):401 到手、连接关掉。
func TestAStalledXferBodyIsAnsweredWithinTheDefaultTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("要等默认的空闲超时(30 秒)")
	}
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	for _, c := range []struct{ name, path string }{
		{"data 票据不对", "/xfer/data?transfer_id=nope"},
		{"fetch 票据不对", "/xfer/fetch?transfer_id=nope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := b46Stall(t, srv, c.path, nil, "ab", 100, 35*time.Second)
			if res.err != nil {
				t.Fatal(res.err)
			}
			if !strings.HasPrefix(res.resp, "HTTP/1.1 401") {
				t.Errorf("停住的请求体应当在空闲超时之后拿到 401,得到: %.200s", res.resp)
			}
			if !res.closed {
				t.Errorf("应答之后应当关掉这条连接(请求体没读完,不能复用)")
			}
			t.Logf("停住之后 %v 收到: %s", res.after.Round(time.Millisecond), strings.SplitN(res.resp, "\r\n", 2)[0])
		})
	}
}

// TestAStalledAuthorizedXferUploadIsAnsweredWithinTheDefaultTimeout 过了 begin 的客户端把数据发一半停住:
// 修前 handleData 读 body 没有任何读超时——处理协程、连接、传输会话全部跟着等(真机 35 秒没应答)。
// 修后按「客户端数据流中断」回 400,收到的部分留着续传(.part 不删),连接关掉。
func TestAStalledAuthorizedXferUploadIsAnsweredWithinTheDefaultTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("要等默认的空闲超时(30 秒)")
	}
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	cli := &directClient{base: srv.URL, http: srv.Client()}
	target := filepath.Join(ws, "b46-stall.bin")
	secret := "b46feedfaceb46feedfaceb46feedfaceb46feedfaceb46feedfaceb46"
	xferTickets.Add(proto.XferTicketGrant{
		TicketID:   "b46-stall",
		SecretHash: ticketSecretHash(secret),
		Path:       target, Direction: "upload",
		ExpiryUnix: time.Now().Add(2 * time.Minute).Unix(),
	})
	cli.token = secret
	sum := sha256.Sum256(bytes.Repeat([]byte("x"), 4096))
	ready := cli.begin(t, "b46-stall", target, "upload", map[string]any{
		"transfer_id": "b46-stall", "size": 4096, "sha256": hex.EncodeToString(sum[:]),
	})
	dataToken, _ := ready["data_token"].(string)
	if dataToken == "" {
		t.Fatal("begin 应签发 data_token")
	}

	res := b46Stall(t, srv, "/xfer/data?transfer_id=b46-stall",
		map[string]string{"X-Reins-Data-Token": dataToken}, "MZ", 4096, 35*time.Second)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if !strings.HasPrefix(res.resp, "HTTP/1.1 400") || !strings.Contains(res.resp, "数据流中断") {
		t.Errorf("停住的上传应当在空闲超时之后按数据流中断回 400,得到: %.200s", res.resp)
	}
	if !res.closed {
		t.Errorf("应答之后应当关掉这条连接")
	}
	// 收到的部分留着续传:.part 里应当有发过去的那两个字节
	part, err := os.ReadFile(target + ".part")
	if err != nil || string(part) != "MZ" {
		t.Errorf("中断的上传应当把收到的部分留在 .part 里供续传(读到 %q、%v)", string(part), err)
	}
	t.Logf("停住之后 %v 收到: %s", res.after.Round(time.Millisecond), strings.SplitN(res.resp, "\r\n", 2)[0])
}
