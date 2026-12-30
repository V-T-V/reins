package main

// 第五轮第四十五批(2026-12-28):读请求体的空闲超时、更新包大小上限、net/http 替读剩下那一段的超时(drainBound)——
// 把空闲超时调短来测的几条(用到修后才有的名字)。
// 用默认的 30 秒 / 替读预算的 5 秒测的三条在 body_idle_default_test.go(修前修后都编译得过)。

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/internal/httpbody"
)

// b45ShortIdle 把空闲超时调到 d,用完还原。
func b45ShortIdle(t *testing.T, d time.Duration) {
	t.Helper()
	old := bodyIdleTimeout
	bodyIdleTimeout = d
	t.Cleanup(func() { bodyIdleTimeout = old })
}

// TestBodyIdleTimeoutDefaultsToThirtySeconds 默认值写死在文档里(「两次读到数据之间最多等 30 秒」),钉住。
func TestBodyIdleTimeoutDefaultsToThirtySeconds(t *testing.T) {
	if bodyIdleTimeout != 30*time.Second {
		t.Errorf("默认的空闲超时应当是 30 秒,得到 %v", bodyIdleTimeout)
	}
}

// TestUpdatePackageLimitDefaultsTo512MiB 更新包的上限写死在文档里(512 MiB),钉住。
func TestUpdatePackageLimitDefaultsTo512MiB(t *testing.T) {
	if updatePackageLimit != 512<<20 {
		t.Errorf("更新包的默认上限应当是 512 MiB,得到 %s", humanBytes(updatePackageLimit))
	}
}

// TestCappedReaderStopsAtTheCap cappedReader 一共只交出 left 个字节(多一个都不读),读满之后报 errBodyTooLarge;
// 没读满就 EOF 的照常 EOF。落盘的一方靠它不多写一个字节——所以 left 按「允许的最大字节数 + 1」给。
func TestCappedReaderStopsAtTheCap(t *testing.T) {
	src := strings.NewReader("0123456789")
	c := &cappedReader{r: src, left: 5} // 允许 4 个字节
	got, err := io.ReadAll(c)
	if err != errBodyTooLarge || string(got) != "01234" {
		t.Errorf("允许 4 个字节、来源 10 个字节:应当读到 01234 之后报 errBodyTooLarge,得到 %q、%v", got, err)
	}
	// 读满之后来源里剩下的一个没少:多读出去的字节会被写进文件
	if rest, _ := io.ReadAll(src); string(rest) != "56789" {
		t.Errorf("读满之后不该再从来源里多拿字节,来源里剩下 %q", rest)
	}
	c = &cappedReader{r: strings.NewReader("abcd"), left: 5}
	if got, err := io.ReadAll(c); err != nil || string(got) != "abcd" {
		t.Errorf("允许 4 个字节、来源恰好 4 个字节:应当读到 abcd、EOF,得到 %q、%v", got, err)
	}
}

// TestDrainBoundLeavesAHijackedConnectionAlone 被接管的连接不归 drainBound 管:处理函数接管了连接就返回、请求体没读完,
// 接管的那一方之后在这条连接上读数据(不设自己的超时),不该被 drainBound 留下的读超时掐掉。
func TestDrainBoundLeavesAHijackedConnectionAlone(t *testing.T) {
	b45ShortIdle(t, 200*time.Millisecond)
	hijacked := make(chan net.Conn, 1)
	srv := httptest.NewServer(httpbody.BoundDrain(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("接管连接: %v", err)
			return
		}
		hijacked <- conn // 交给下面的协程用;处理函数立刻返回(请求体没读)
	}), bodyIdleTimeout))
	defer srv.Close()

	client, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, _ = io.WriteString(client, "POST /x HTTP/1.1\r\nHost: reins.test\r\nContent-Length: 10\r\n\r\n01234")
	serverSide := <-hijacked
	defer serverSide.Close()
	time.Sleep(700 * time.Millisecond) // 比空闲超时长:读超时真的设下了的话,到这儿已经过了
	go func() { _, _ = io.WriteString(client, "56789") }()
	_ = serverSide.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 5)
	if _, err := io.ReadFull(serverSide, buf); err != nil || string(buf) != "56789" {
		t.Errorf("接管的一方在空闲超时之后仍应当读得到客户端发来的数据(得到 %q、%v)", buf, err)
	}
}

// TestTheRelayHTTPHandlerIsAssembledWithTheDrainBound 真机用的装配(newHTTPHandler)套着 drainBound:
// 停住的请求体在不读就应答的入口上,空闲超时之后拿到本来的应答。
func TestTheRelayHTTPHandlerIsAssembledWithTheDrainBound(t *testing.T) {
	b45ShortIdle(t, 200*time.Millisecond)
	r := NewRelay(Config{Addr: ":0", Token: isoTokenCfg})
	srv := httptest.NewServer(newHTTPHandler(r))
	defer srv.Close()
	res := b45Stall(t, srv.Listener.Addr().String(), "/api/power", `{"agent_id":"a",`, 100, 3*time.Second, "not-a-token")
	if res.err != nil {
		t.Fatal(res.err)
	}
	if !strings.HasPrefix(res.resp, "HTTP/1.1 401") || !res.closed || res.after > 2*time.Second {
		t.Errorf("停住的请求体应当在空闲超时之后拿到 401 并关连接(%.0f 毫秒),得到: %.200s", float64(res.after.Microseconds())/1000, res.resp)
	}
}

// TestAStalledRequestBodyIsCutOffWith408 请求体发一半就停住:每一类读请求体的入口都在空闲超时之后回 408,并关掉这条连接;
// 更新包上传的半截文件删掉;日志记下是哪个入口。
func TestAStalledRequestBodyIsCutOffWith408(t *testing.T) {
	b45ShortIdle(t, 200*time.Millisecond)
	h := newB44Harness(t)
	addr := h.srv.Listener.Addr().String()
	var logs bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldWriter) })
	for _, c := range []struct{ what, path, partial string }{
		{"JSON:/api/power", "/api/power", `{"agent_id":"a",`},
		{"JSON:/api/tasks", "/api/tasks", `{"task_id":"x",`},
		{"LimitReader:/api/crons", "/api/crons", `{"id":"x",`},
		{"LimitReader:/api/scripts", "/api/scripts", `{"name":"x",`},
		{"LimitReader:/api/secrets", "/api/secrets", `{"value":"v",`},
		{"流式落盘:/api/updates/upload", "/api/updates/upload?version=b45-stall", "MZ\x00\x00\x00"},
	} {
		t.Run(c.what, func(t *testing.T) {
			res := b45Stall(t, addr, c.path, c.partial, 100, 3*time.Second, isoAdmin)
			if res.err != nil {
				t.Fatal(res.err)
			}
			if !strings.HasPrefix(res.resp, "HTTP/1.1 408") {
				t.Errorf("停住的请求体应当在空闲超时之后回 408,得到: %.200s", res.resp)
			}
			if !strings.Contains(res.resp, "请求体超时") || !strings.Contains(res.resp, endpoint(c.what)) {
				t.Errorf("应答应当说清是 %s 的请求体超时,得到: %.300s", endpoint(c.what), res.resp)
			}
			if !res.closed {
				t.Errorf("回了 408 之后应当关掉这条连接(请求体没读完,不能复用)")
			}
			if res.after > 2*time.Second {
				t.Errorf("空闲超时是 200 毫秒,%v 才回", res.after.Round(time.Millisecond))
			}
		})
	}
	for _, e := range []string{"/api/power", "/api/tasks", "/api/crons", "/api/scripts", "/api/secrets", "/api/updates/upload"} {
		if !strings.Contains(logs.String(), "[body] 请求体超时("+e+")") {
			t.Errorf("日志里应当记下 %s 的请求体超时,日志:\n%s", e, logs.String())
		}
	}
	if p := h.r.updateRepo.BinPath("b45-stall"); p != "" {
		t.Errorf("停住的上传不该留下半截的文件: %s", p)
	}
}

// endpoint 从用例名(JSON:/api/power)里取出入口。
func endpoint(what string) string { return what[strings.Index(what, ":")+1:] }

// b45Trickle 发请求头,然后每 interval 发一块,发完整个请求体之后读应答。
func b45Trickle(t *testing.T, addr, path, token, body string, chunk int, interval time.Duration) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("连 %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: reins.test\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		path, token, len(body))
	if err != nil {
		t.Fatal(err)
	}
	for len(body) > 0 {
		n := chunk
		if n > len(body) {
			n = len(body)
		}
		if _, err := io.WriteString(conn, body[:n]); err != nil {
			t.Fatalf("发请求体: %v", err)
		}
		body = body[n:]
		time.Sleep(interval)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("读应答: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.Status + " " + string(b)
}

// TestASlowButSteadyRequestBodyIsNotCutOff 空闲超时管的是「两次读到数据之间」,不是整个请求体:发得慢但一直在发的照常收完。
// 这条请求体每 100 毫秒发一块、总共发 0.8 秒;空闲超时是 200 毫秒。
func TestASlowButSteadyRequestBodyIsNotCutOff(t *testing.T) {
	b45ShortIdle(t, 200*time.Millisecond)
	_, srv, _ := newIsoRelay(t)
	body := `{"agent_id":"nope","op":"reboot","message":"` + strings.Repeat("x", 3000) + `"}`
	resp := b45Trickle(t, srv.Listener.Addr().String(), "/api/power", isoAdmin, body, 400, 100*time.Millisecond)
	if !strings.HasPrefix(resp, "404") {
		t.Errorf("一直在发的请求体应当照常处理(Agent 不在线 → 404),得到: %.200s", resp)
	}
}

// TestTheIdleDeadlineDoesNotCarryOverToTheNextRequest 读超时只管请求体:同一条 keep-alive 连接上,上一个请求读完请求体之后
// 歇一会儿(比空闲超时长得多)再来一个请求,照常处理——不会被上一个请求留下的读超时掐掉。
func TestTheIdleDeadlineDoesNotCarryOverToTheNextRequest(t *testing.T) {
	b45ShortIdle(t, 200*time.Millisecond)
	_, srv, _ := newIsoRelay(t)
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReader(conn)
	const small = `{"agent_id":"nope","op":"reboot"}`
	send := func(what string) int {
		t.Helper()
		_, err := fmt.Fprintf(conn, "POST /api/power HTTP/1.1\r\nHost: reins.test\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			isoAdmin, len(small), small)
		if err != nil {
			t.Fatalf("%s: 发请求: %v", what, err)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("%s: 读应答: %v", what, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: 期望 404(Agent 不在线),得到 %d: %.200s", what, resp.StatusCode, b)
		}
		return resp.StatusCode
	}
	send("第一个请求")
	time.Sleep(700 * time.Millisecond)
	send("歇了 700 毫秒之后的第二个请求")
}

// TestUpdatePackageOverTheLimitIsRefusedAndLeavesNothing 更新包有大小上限:Content-Length 就超了的不读就拒;不带 Content-Length
// (分块传输)的读到上限再拒,半截文件删掉;正好等于上限的照常收下。
func TestUpdatePackageOverTheLimitIsRefusedAndLeavesNothing(t *testing.T) {
	b45ShortIdle(t, time.Second)
	h := newB44Harness(t)
	old := updatePackageLimit
	updatePackageLimit = 4 << 10
	t.Cleanup(func() { updatePackageLimit = old })
	post := func(version string, size int, chunked bool) (int, string) {
		t.Helper()
		req, err := http.NewRequest("POST", h.srv.URL+"/api/updates/upload?version="+version, bytes.NewReader(bytes.Repeat([]byte("M"), size)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+isoAdmin)
		if chunked {
			req.ContentLength = -1
		}
		resp, err := b44Client.Do(req)
		if err != nil {
			t.Fatalf("POST /api/updates/upload?version=%s: %v", version, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	addr := h.srv.Listener.Addr().String()
	want413 := func(what string, res b45StallResult) {
		t.Helper()
		if res.err != nil {
			t.Fatal(what + ": " + res.err.Error())
		}
		if !strings.HasPrefix(res.resp, "HTTP/1.1 413") || !strings.Contains(res.resp, "更新包过大") || !strings.Contains(res.resp, "4 KiB") {
			t.Errorf("%s:期望 413 并说清上限,得到: %.200s", what, res.resp)
		}
	}

	// 线上口径:Content-Length 超了上限,剩下的远不止 256 KiB(上限是 512 MiB)——不读请求体就拒。只发请求头和一小段请求体,
	// 应答来得比空闲超时(这里是 1 秒)快,说明不是等到超时才来的。
	big := b45Stall(t, addr, "/api/updates/upload?version=b45-big-cl", "MZ", 4<<10+300<<10, 3*time.Second, isoAdmin)
	want413("Content-Length 超了上限", big)
	if big.after >= bodyIdleTimeout {
		t.Errorf("Content-Length 就超了上限的应当不读就拒(%v 内却没应答,等到空闲超时才来)", bodyIdleTimeout)
	}
	// 剩下的不足 256 KiB(线上出不来:处理函数一进来剩下的必然超过上限;这里是把上限调小了才凑得出):net/http 写应答之前
	// 要替处理函数把剩下的读完才肯写,客户端停住的话——最多等到空闲超时,照样 413,连接关掉。
	small := b45Stall(t, addr, "/api/updates/upload?version=b45-big-small", "MZ", 5<<10, 3*time.Second, isoAdmin)
	want413("Content-Length 超了上限、剩下的不足 256 KiB", small)
	if !small.closed {
		t.Errorf("被拒的请求体没读完,应当关掉这条连接")
	}
	if small.after > bodyIdleTimeout+2*time.Second {
		t.Errorf("剩下的请求体客户端停住没发:最多等到空闲超时(%v),%v 才应答", bodyIdleTimeout, small.after.Round(time.Millisecond))
	}

	// 不带 Content-Length(分块传输)、超过上限:读到上限就报错,应答里说清上限
	if code, body := post("b45-big-chunked", 5<<10, true); code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "更新包过大") || !strings.Contains(body, "4 KiB") {
		t.Errorf("分块传输、超过上限:状态码 = %d,期望 413 并说清上限(响应: %.200s)", code, body)
	}
	if code, body := post("b45-exact", 4<<10, false); code != http.StatusOK || !strings.Contains(body, "sha256") {
		t.Errorf("正好等于上限:状态码 = %d,期望 200(响应: %.200s)", code, body)
	}
	for _, v := range []string{"b45-big-cl", "b45-big-small", "b45-big-chunked"} {
		if p := h.r.updateRepo.BinPath(v); p != "" {
			t.Errorf("被拒的更新包不该留下文件: %s", p)
		}
	}
	if p := h.r.updateRepo.BinPath("b45-exact"); p == "" {
		t.Errorf("正好等于上限的更新包应当收下")
	}
	versions := h.r.updateRepo.List()
	have := make([]string, 0, len(versions))
	for _, v := range versions {
		have = append(have, v.Version)
	}
	if strings.Join(have, ",") != "b45-exact" {
		t.Errorf("版本仓库里应当只有 b45-exact,得到 %v", have)
	}
}

// TestAStalledBodyIsNotHeldOnPathsThatAnswerBeforeReading 不读请求体就应答的入口(鉴权失败 / 没权限 / 脚本不存在 / 版本仓库没启用)
// 也一样:net/http 写应答之前替处理函数读剩下那一段的等待有上限——停住的请求在空闲超时之后拿到本来的那个应答,连接关掉。
// 修前这些请求连 401 都要等到客户端把请求体发完;新装配见 drainBound。
func TestAStalledBodyIsNotHeldOnPathsThatAnswerBeforeReading(t *testing.T) {
	b45ShortIdle(t, 200*time.Millisecond)
	_, srv, _ := newIsoRelay(t)
	addr := srv.Listener.Addr().String()
	for _, c := range []struct {
		what, path, token, status string
	}{
		{"凭据不对:/api/power", "/api/power", "not-a-token", "401"},
		{"脚本不存在:/api/scripts/<name>/run", "/api/scripts/b45-no-such-script/run", isoAdmin, "404"},
		{"版本仓库没启用:/api/updates/apply", "/api/updates/apply", isoAdmin, "503"},
	} {
		t.Run(c.what, func(t *testing.T) {
			res := b45Stall(t, addr, c.path, `{"agent_id":"a",`, 100, 3*time.Second, c.token)
			if res.err != nil {
				t.Fatal(res.err)
			}
			if !strings.HasPrefix(res.resp, "HTTP/1.1 "+c.status+" ") {
				t.Errorf("停住的请求体应当在空闲超时之后拿到 %s,得到: %.200s", c.status, res.resp)
			}
			if !res.closed {
				t.Errorf("应答之后应当关掉这条连接(请求体没读完,不能复用)")
			}
			if res.after > 2*time.Second {
				t.Errorf("空闲超时是 200 毫秒,%v 才应答", res.after.Round(time.Millisecond))
			}
		})
	}
}

// TestARejectedRequestWhoseBodyArrivesKeepsTheConnectionUsable 限的只是「等剩下那一段」:请求体照常发完的请求,应答之后
// 连接照常复用——同一条连接上的下一个请求照常处理。三种情形各来一个:请求体读完之后才拒的(400)、不读就拒的(401)、
// 照常处理的(404:Agent 不在线)。
func TestARejectedRequestWhoseBodyArrivesKeepsTheConnectionUsable(t *testing.T) {
	b45ShortIdle(t, 200*time.Millisecond)
	_, srv, _ := newIsoRelay(t)
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReader(conn)
	type step struct {
		what, path, token, body string
		want                    int
	}
	send := func(s step) {
		t.Helper()
		_, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: reins.test\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			s.path, s.token, len(s.body), s.body)
		if err != nil {
			t.Fatalf("%s: 发请求: %v", s.what, err)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("%s: 读应答: %v(连接被掐的话这里读不到应答)", s.what, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Logf("%s: %s %s", s.what, resp.Status, string(b))
		if resp.StatusCode != s.want {
			t.Errorf("%s: 期望 %d,得到 %s", s.what, s.want, resp.Status)
		}
	}
	steps := []step{
		{"请求体读完才拒的请求", "/api/crons", isoAdmin, `{}`, http.StatusBadRequest},
		{"不读就拒的请求", "/api/power", "not-a-token", `{"agent_id":"a","op":"reboot"}`, http.StatusUnauthorized},
		{"照常处理的请求", "/api/power", isoAdmin, `{"agent_id":"nope","op":"reboot"}`, http.StatusNotFound},
	}
	for i, s := range steps {
		if i > 0 {
			time.Sleep(700 * time.Millisecond) // 比空闲超时长:连接空闲着也不该被掐
		}
		send(step{"同一条连接上的第 " + fmt.Sprint(i+1) + " 个:" + s.what, s.path, s.token, s.body, s.want})
	}
}
