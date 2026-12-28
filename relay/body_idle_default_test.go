package main

// 第五轮第四十五批(2026-12-28):读请求体的空闲超时——用默认的 30 秒测的那一条。
// 只用到修前修后都有的入口,可以原样放到修前的代码上跑:修前请求体发一半停住,连接一直开着,等到测试放弃(35 秒)也没有应答。
// 调短空闲超时来测的几条在 body_idle_test.go(用到修后才有的名字 bodyIdleTimeout)。

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// b45StallResult 一次「发一半就停住」的结果。
type b45StallResult struct {
	resp   string        // 收到的应答(状态行起)
	closed bool          // 服务端把这条连接关了
	after  time.Duration // 从停住到收到状态行等了多久
	err    error         // 等到 wait 也没收到状态行
}

// b45Stall 用裸 TCP 发请求头 + 一小段请求体,然后停住:剩下的不发、连接也不关。等到 wait(或服务端关连接为止)。
func b45Stall(t *testing.T, addr, path, partial string, declared int, wait time.Duration, token string) b45StallResult {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("连 %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(wait + 2*time.Second))
	var head strings.Builder
	fmt.Fprintf(&head, "POST %s HTTP/1.1\r\nHost: reins.test\r\n", path)
	if token != "" {
		fmt.Fprintf(&head, "Authorization: Bearer %s\r\n", token)
	}
	fmt.Fprintf(&head, "Content-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", declared, partial)
	if _, err := io.WriteString(conn, head.String()); err != nil {
		t.Fatalf("发请求头: %v", err)
	}
	start := time.Now()
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		return b45StallResult{err: fmt.Errorf("停住之后 %v 内没有收到状态行(%v)", time.Since(start).Round(time.Millisecond), err)}
	}
	after := time.Since(start)
	// 应答的其余部分读到连接关闭为止:回了 408 之后服务端应当关掉这条连接(请求体没读完,不能复用)
	body, rerr := io.ReadAll(br)
	return b45StallResult{resp: status + string(body), closed: rerr == nil, after: after}
}

// TestAStalledRequestBodyIsAnsweredWith408WithinTheDefaultTimeout 请求体发一半就停住:Relay 不该一直等——默认 30 秒内回 408,
// 然后关掉这条连接。修前连接一直开着,等到测试放弃(35 秒)也没有应答。
func TestAStalledRequestBodyIsAnsweredWith408WithinTheDefaultTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("要等默认的空闲超时(30 秒)")
	}
	_, srv, _ := newIsoRelay(t)
	res := b45Stall(t, srv.Listener.Addr().String(), "/api/power", `{"agent_id":"a",`, 100, 35*time.Second, isoAdmin)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if !strings.HasPrefix(res.resp, "HTTP/1.1 408") {
		t.Errorf("停住的请求体应当在空闲超时之后回 408,得到: %.200s", res.resp)
	}
	if !strings.Contains(res.resp, "请求体超时") || !strings.Contains(res.resp, "/api/power") {
		t.Errorf("应答应当说清是 /api/power 的请求体超时,得到: %.300s", res.resp)
	}
	if !res.closed {
		t.Errorf("回了 408 之后应当关掉这条连接(请求体没读完,不能复用)")
	}
	t.Logf("停住之后 %v 收到: %s", res.after.Round(time.Millisecond), strings.SplitN(res.resp, "\r\n", 2)[0])
}

// TestAStalledBodyOnAnEarlyRejectPathIsAnsweredWithinTheIdleTimeout 不读请求体就应答的请求(这里是凭据不对的 401)也一样:
// net/http 写应答之前要替处理函数把剩下的请求体读完(最多 256 KiB)才肯写,这一步修前没有超时——请求体发一小段就停住的,
// 连 401 都要等到客户端动。修后最多等到空闲超时:默认 30 秒内拿到 401,连接关掉。
// 这里的服务器由 newIsoRelay 起(与真机同一种装配);修前 35 秒内没有应答。
func TestAStalledBodyOnAnEarlyRejectPathIsAnsweredWithinTheIdleTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("要等默认的空闲超时(30 秒)")
	}
	_, srv, _ := newIsoRelay(t)
	res := b45Stall(t, srv.Listener.Addr().String(), "/api/power", `{"agent_id":"a",`, 100, 35*time.Second, "not-a-token")
	if res.err != nil {
		t.Fatal(res.err)
	}
	if !strings.HasPrefix(res.resp, "HTTP/1.1 401") {
		t.Errorf("凭据不对的请求应当在空闲超时之后拿到 401,得到: %.200s", res.resp)
	}
	if !res.closed {
		t.Errorf("应答之后应当关掉这条连接(请求体没读完,不能复用)")
	}
	t.Logf("停住之后 %v 收到: %s", res.after.Round(time.Millisecond), strings.SplitN(res.resp, "\r\n", 2)[0])
}

// TestAStalledUnauthenticatedUploadGetsIts401WithinTheDrainBudget 上传被拒时 Relay 自己有一套「替客户端把请求体读掉」的预算
// (没通过鉴权的 5 秒;第三十八批)。修前预算到了之后把读超时清回 0,处理函数一返回 net/http 又接着替它读剩下那一段——
// 请求体发一半停住的客户端,5 秒的预算过了也收不到 401(修前停在测试里 14 秒没有应答)。修后预算一到应答就发出去、连接关掉。
// 这里的服务器由 newIsoRelay 起(与真机同一种装配)。
func TestAStalledUnauthenticatedUploadGetsIts401WithinTheDrainBudget(t *testing.T) {
	_, srv, _ := newIsoRelay(t)
	res := b45Stall(t, srv.Listener.Addr().String(), "/api/transfer/upload?agent_id=a&path=/tmp/x", "ab", 100, uploadDrainAnonTimeout+10*time.Second, "not-a-token")
	if res.err != nil {
		t.Fatal(res.err)
	}
	if !strings.HasPrefix(res.resp, "HTTP/1.1 401") {
		t.Errorf("凭据不对的上传、请求体停住:应当在时间预算之后拿到 401,得到: %.200s", res.resp)
	}
	if !res.closed {
		t.Errorf("应答之后应当关掉这条连接(请求体没读完,不能复用)")
	}
	if low, high := uploadDrainAnonTimeout-200*time.Millisecond, uploadDrainAnonTimeout+3*time.Second; res.after < low || res.after > high {
		t.Errorf("应当在时间预算(%v)一到就应答(上下 3 秒的余量),%v 才应答", uploadDrainAnonTimeout, res.after.Round(time.Millisecond))
	}
	t.Logf("停住之后 %v 收到: %s", res.after.Round(time.Millisecond), strings.SplitN(res.resp, "\r\n", 2)[0])
}
