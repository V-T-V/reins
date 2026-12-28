package main

// CLI 隧道:轮询流(Agent → 本地)结束的时候,本地连接的写方向要关掉(第五轮第二十一批)。
//
// 远端把连接关了之后,Agent 会告诉 Relay、Relay 结束轮询流;CLI 这头要把这个「对端关了」传给本地程序——
// 只是不再往本地连接里写的话,等着读到 EOF 的程序(比如等响应体结束的 HTTP 客户端)要等到自己超时。
//
// 轮询没成(不是 200)或者请求没发出去的时候也一样要传到;Relay 的错误体不是目标发来的数据,不能写进本地连接。

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// localPair 起一对回环的 TCP 连接:一头像 CLI 手里的「本地连接」,另一头像本地程序那一头。
func localPair(t *testing.T) (cliSide, appSide net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := ln.Accept()
		ch <- result{c, err}
	}()
	app, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r.err != nil {
		app.Close()
		t.Fatal(r.err)
	}
	t.Cleanup(func() { _ = r.conn.Close(); _ = app.Close() })
	return r.conn, app
}

// TestPumpPollToLocalHalfClosesTheLocalConn 轮询流结束之后,本地程序要能在自己的 socket 上读到 EOF。
//
// 修前轮询结束时只是不再往本地连接里写:本地程序那一头读不到 EOF,要等到自己超时。
func TestPumpPollToLocalHalfClosesTheLocalConn(t *testing.T) {
	cliSide, appSide := localPair(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		pumpPollToLocal(strings.NewReader("payload"), cliSide)
	}()
	_ = appSide.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, len("payload"))
	if _, err := io.ReadFull(appSide, buf); err != nil || string(buf) != "payload" {
		t.Fatalf("轮询流里的数据应写到本地连接,实际 %q (err=%v)", buf, err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pumpPollToLocal 一直没结束")
	}
	buf = make([]byte, 1)
	if n, err := appSide.Read(buf); n != 0 || err != io.EOF {
		t.Fatalf("轮询流结束了:本地程序这一头应读到 EOF,实际 %d 字节,err=%v", n, err)
	}
}

// TestPumpPollToLocalWorksOnConnsWithoutHalfClose 本地连接不支持半关(不是 TCP)时照样把数据写完、正常返回。
func TestPumpPollToLocalWorksOnConnsWithoutHalfClose(t *testing.T) {
	cliSide, appSide := net.Pipe()
	t.Cleanup(func() { _ = cliSide.Close(); _ = appSide.Close() })

	done := make(chan struct{})
	go func() {
		defer close(done)
		pumpPollToLocal(strings.NewReader("payload"), cliSide)
	}()
	buf := make([]byte, len("payload"))
	_ = appSide.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(appSide, buf); err != nil || string(buf) != "payload" {
		t.Fatalf("轮询流里的数据应写到本地连接,实际 %q (err=%v)", buf, err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pumpPollToLocal 一直没结束")
	}
}

// readToLocalEOF 像本地程序那样一直读到 EOF,返回读到的全部字节;读超时或别的读错都算失败。
func readToLocalEOF(t *testing.T, appSide net.Conn) []byte {
	t.Helper()
	_ = appSide.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(appSide)
	if err != nil {
		t.Fatalf("本地程序应读到 EOF,实际读出错(已读 %d 字节): %v", len(got), err)
	}
	return got
}

// TestPollFailureIsNotWrittenToTheLocalConn 轮询不是 200(Relay 回 404:隧道已关闭):Relay 的错误体不是目标发来的数据,
// 不能写进本地连接——本地程序读到的应是 0 字节 + EOF,原因打在终端上。
// 修前错误体原样写进了本地连接:真机上目标一接受就关时,Agent 的关闭信令常比 CLI 的轮询请求先到,轮询当场回 404,
// 本地程序收到了 54 字节的 {"error":"隧道 … 不存在或已关闭"},被当成了对端发来的头几个字节。
func TestPollFailureIsNotWrittenToTheLocalConn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("{\"error\":\"隧道 t-1 不存在或已关闭\"}\n"))
	}))
	defer srv.Close()
	req, err := http.NewRequest("GET", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	cliSide, appSide := localPair(t)

	out := captureStderr(t, func() {
		pollRemote("t-1", req, cliSide)
	})
	if got := readToLocalEOF(t, appSide); len(got) != 0 {
		t.Fatalf("轮询没成,Relay 的错误体不该写进本地连接,本地程序却读到了 %d 字节: %q", len(got), got)
	}
	if !strings.Contains(out, "隧道 t-1 不存在或已关闭") {
		t.Fatalf("终端上应有 Relay 给的原因,实际 %q", out)
	}
}

// TestPollRequestFailureHalfClosesTheLocalConn 轮询请求本身没发出去(连接被拒):本地程序也要读到 EOF——
// 轮询这条路结束了,之后不会再有目标发来的数据。修前本地程序一直挂着,要等自己超时。
func TestPollRequestFailureHalfClosesTheLocalConn(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // 这个端口上没有人监听:连上去就被拒
	req, err := http.NewRequest("GET", "http://"+addr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	cliSide, appSide := localPair(t)

	out := captureStderr(t, func() {
		pollRemote("t-1", req, cliSide)
	})
	if got := readToLocalEOF(t, appSide); len(got) != 0 {
		t.Fatalf("轮询没发出去,本地程序却读到了 %d 字节: %q", len(got), got)
	}
	if !strings.Contains(out, "poll 请求失败") {
		t.Fatalf("终端上应说明轮询请求失败,实际 %q", out)
	}
}

// TestPollRemoteWritesStreamDataThenEOF 轮询是 200:流里的数据原样写给本地连接,流一结束本地程序读到 EOF;终端上不多说什么。
func TestPollRemoteWritesStreamDataThenEOF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello from the target"))
	}))
	defer srv.Close()
	req, err := http.NewRequest("GET", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	cliSide, appSide := localPair(t)

	out := captureStderr(t, func() {
		pollRemote("t-1", req, cliSide)
	})
	if got := readToLocalEOF(t, appSide); string(got) != "hello from the target" {
		t.Fatalf("流里的数据应原样写到本地连接,实际 %q", got)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("轮询正常,终端上不该有报错,实际 %q", out)
	}
}
