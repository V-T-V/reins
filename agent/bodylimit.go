// Agent 侧两个 HTTP 监听(直连传输 /xfer/* 与本机 metrics)读请求体的「等多久」(第五轮第四十六批,2026-12-29)。
//
// 与 Relay 侧 bodylimit.go(第四十五批)同一种口径,实现是各自的一份——agent 不 import relay(会把整个
// relay 包拖进 Agent 二进制):
//   - 两次读到数据之间最多等 bodyIdleTimeout(默认 30 秒):发得慢但一直在发的不受影响,停住不发的到点断;
//   - 处理函数没读完请求体就应答的(票据不对的 401 / 会话不在的 410……),net/http 替它把剩下的读掉的那一步
//     (不足 256 KiB,为了下个请求还能用这条连接)也要有同样的上限——修前停住的小请求体连 401 都收不到
//     (真机:35 秒没应答、没关连接;probe / begin 有 15 秒的整段上限,做对照有应答)。
// probe / begin 的 xferBodyReadWait(15 秒,读完整段小请求体)维持不变。

package main

import (
	"errors"
	"io"
	"net/http"
	"time"
)

// bodyIdleTimeout 读请求体时两次读到数据之间最多等多久(常量;测试里会调短)。要做成配置项留给所有者。
var bodyIdleTimeout = 30 * time.Second

// idleBody 每次读之前把这条连接的读超时往后推 idle。连接不支持设读超时的时候(测试里的 ResponseRecorder)就不设。
type idleBody struct {
	rc   *http.ResponseController
	body io.ReadCloser
	idle time.Duration
	off  bool
}

func (b *idleBody) Read(p []byte) (int, error) {
	if !b.off {
		if err := b.rc.SetReadDeadline(time.Now().Add(b.idle)); err != nil {
			b.off = true
		}
	}
	return b.body.Read(p)
}

func (b *idleBody) Close() error { return b.body.Close() }

// unreadBodyProbe 套在请求体外面的读数:读到 EOF / 读出错之后,就不用再替它读。
// (Relay 侧叫 uploadBodyProbe——那边套它的入口自带一套替读预算;Agent 侧只做这一层。)
type unreadBodyProbe struct {
	io.ReadCloser
	eof  bool
	stop bool
}

func (b *unreadBodyProbe) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	switch err {
	case nil:
	case io.EOF:
		b.eof = true
	default:
		b.stop = true
	}
	return n, err
}

// drainBound 处理函数没把请求体读完就应答(票据不对的 401 / 会话不在的 410……)时,net/http 写应答之前会替它
// 把剩下的请求体读掉——这一步没有自己的超时。处理函数返回时请求体还没读完的,把这条连接的读超时设成
// bodyIdleTimeout:到点读不到就算了——应答照发,连接关掉。请求体读完了(或读出错)的时候不设;接管了的连接
// (websocket 之类)也不设——连接已经交给处理函数的那一方了。
//
// 时机依据第四十五批 Relay 侧的实测:替读发生在处理函数返回之后、应答发出去之前,所以这里设的读超时赶得上。
type drainBound struct{ next http.Handler }

func (d drainBound) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	probe := &unreadBodyProbe{ReadCloser: req.Body}
	req.Body = probe
	d.next.ServeHTTP(w, req)
	if probe.eof || probe.stop || req.ContentLength == 0 {
		return
	}
	// 零字节写:连接被接管了的话返回 http.ErrHijacked(标准库文档写明的查法),别的没有副作用
	if _, err := w.Write(nil); errors.Is(err, http.ErrHijacked) {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyIdleTimeout))
}
