// 请求体的两道边界:读多少(第五轮第四十四批)、等多久(第五轮第四十五批,2026-12-28)。
//
// 读多少——读 JSON 请求体的入口一律「读之前就限」:请求体先套上 http.MaxBytesReader,超过上限回 413,解码最多再从请求体里
// 多拿 1 个字节(标准库靠这一个判断超了),之后不再读。修前(第四十三批合并之后的主线)这些入口用 json.NewDecoder(req.Body)
// 不设上限地读。真机上对每个入口 POST 一个 64 MiB 的请求体(每个入口一个全新的 Relay 进程),15 个入口把它整段读进了内存——
// 单个请求就让 Relay 的私有内存涨 257 ~ 452 MiB(/api/tasks +452、/api/tunnel/open +443、/api/power +323……);
// 任务类入口虽然有 16 MiB 的闸(第四十一批),但闸在读完之后才判。只有定时规则 / 脚本上传 / Secret 三个入口(前几批加的)
// 与需要内置 CA 的四个入口在读之前就拒。
//
// 等多久——读请求体的时候,两次读到数据之间最多等 bodyIdleTimeout(默认 30 秒):发得慢但一直在发的客户端不受影响,
// 停住不发的到点就断(408)。http.Server 只设了 ReadHeaderTimeout(请求头 10 秒),请求体本身没有读超时——第四十四批之后
// 读多少有了上限,但发一半停住的连接还是可以一直开着:处理函数的协程、这条连接、已经读进来的那部分内存都跟着等。
// 真机上对 6 个入口(JSON / LimitReader 读的三个 / 更新包上传)发请求头 + 一小段请求体然后停住,35 秒内没有应答、连接也没关。
//
// 还有一处不归处理函数管:没读请求体就应答的请求,net/http 写应答之前自己会把剩下的请求体读掉(最多 256 KiB),这一步同样没有超时
// ——带着错的凭据、发一小段就停住的请求,连 401 都要等到客户端动。入口统一套 drainBound,给这一步同一个上限。

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

// 各入口的请求体上限(常量;要做成配置项留给所有者)。
const (
	// jsonBodyLimit 小请求(agent_id / 任务 ID / 路径 / 电源操作的消息之类)的 JSON 请求体上限。
	jsonBodyLimit = 1 << 20
	// enrollBodyLimit /api/enroll 与 /api/renew 的请求体上限:CSR PEM 只有几 KiB。/api/enroll 在读请求体之前没有凭据可验
	// (注册令牌就在请求体里);/api/renew 的身份是 TLS 层的客户端证书。两个入口都只该收到一个 CSR,更要读之前就限。
	enrollBodyLimit = 64 << 10
	// taskBodyLimit 任务类入口(单发 / 流式 / 同步批量 / 异步批量)的请求体上限:任务体序列化后的上限,外加 1 MiB 的余量
	// (task_id / agent_id / timeout 这些字段,以及载荷里.pretty-print 的空白——序列化时 RawMessage 会被压紧,请求体可以比它大)。
	// 超过任务体上限但没超过这个数的,照旧走到第四十一批那道闸(413 + 审计 task_oversized)。
	taskBodyLimit = maxTaskPayloadBytes + (1 << 20)
	// dagBodyLimit /api/dag 的请求体上限:每个节点的载荷各自受 maxTaskPayloadBytes 约束,节点数没有上限,整个请求体另设一道。
	dagBodyLimit = 64 << 20
	// shellInputBodyLimit /api/shell/input 的请求体上限(键盘输入 / 粘贴的内容,base64 之后)。
	shellInputBodyLimit = jsonBodyLimit
)

// bodyIdleTimeout 读请求体时两次读到数据之间最多等多久(常量;要做成配置项留给所有者)。测试里会调短。
var bodyIdleTimeout = 30 * time.Second

// idleBody 每次读之前把这条连接的读超时往后推 idle——所以这是「两次读到数据之间」的上限,不是整个请求体的上限:
// 发得慢但一直在发的客户端不会被掐。连接不支持设读超时的时候(测试里的 ResponseRecorder)就不设。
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

// withIdleTimeout 把请求体包一层「两次读到数据之间最多等 bodyIdleTimeout」(不换掉 req.Body):
// 给 io.LimitReader 截着读的入口与流式落盘的入口用。
func withIdleTimeout(w http.ResponseWriter, req *http.Request) io.Reader {
	return &idleBody{rc: http.NewResponseController(w), body: req.Body, idle: bodyIdleTimeout}
}

// drainBound 处理函数没把请求体读完就应答(鉴权失败的 401 / 脚本不存在的 404 / Content-Length 就超了上限的 413……)时,
// net/http 写应答之前会替它把剩下的请求体读掉——最多 256 KiB,为了下个请求还能用这条连接;剩下的超过 256 KiB 就不读了、直接应答。
// 这一步没有超时:客户端发了一小段就停住,服务端就一直等在这里,应答写不出去。处理函数返回时请求体还没读完,就把这条连接的
// 读超时设成 bodyIdleTimeout:到点读不到就算了——应答照写,连接关掉。
//
// 请求体读完了(或读出错)的时候不设:那时用不着;net/http 读完请求体之后转去后台等这条连接被客户端关掉(不带超时),再设会搅乱它。
// 接管了的连接(websocket)也不设——连接已经交给处理函数的那一方了。
type drainBound struct{ next http.Handler }

func (d drainBound) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	probe := &uploadBodyProbe{ReadCloser: req.Body}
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

// bodyTimedOut 读请求体的错误是不是「等不到下一个字节」(空闲超时到了)。
func bodyTimedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// writeBodyTimeout 请求体没在 bodyIdleTimeout 内传完:408 + 日志。不记审计(不是谁做了什么,与 400 一样)。
func writeBodyTimeout(w http.ResponseWriter, what string) {
	log.Printf("[body] 请求体超时(%s):%s 内没有读到数据", what, bodyIdleTimeout)
	writeJSON(w, http.StatusRequestTimeout, errMap(fmt.Errorf("请求体超时:%s 的请求体没有传完(两次读到数据之间最多等 %s;一直在发的不受影响)", what, bodyIdleTimeout)))
}

// readJSONLimited 把 JSON 请求体读到 v:读之前先按 limit 截着读,两次读到数据之间最多等 bodyIdleTimeout。
// 请求体不是合法 JSON 回 400;超过上限回 413、记一条审计(request_oversized);停住不发的回 408。
// 返回 false 的时候应答已经写好,调用方直接 return。
//
// what 写进日志 / 审计 / 应答里,说明是哪个入口(如 "/api/power")。
func (r *Relay) readJSONLimited(w http.ResponseWriter, req *http.Request, v any, limit int64, what string) bool {
	req.Body = http.MaxBytesReader(w, &idleBody{rc: http.NewResponseController(w), body: req.Body, idle: bodyIdleTimeout}, limit)
	err := json.NewDecoder(req.Body).Decode(v)
	if err == nil {
		return true
	}
	if bodyTimedOut(err) {
		writeBodyTimeout(w, what)
		return false
	}
	var tooBig *http.MaxBytesError
	if !errors.As(err, &tooBig) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("请求体解析失败: %w", err)))
		return false
	}
	log.Printf("[body] 拒绝超大请求体(%s):超过 %s", what, humanBytes(limit))
	metrics.Inc("blocked")
	if r.audit != nil {
		operator, tenant := "", ""
		if id, ok := r.identityOf(req); ok {
			operator, tenant = id.auditLabel(), id.Tenant
		}
		r.audit.Log(AuditEntry{Event: "request_oversized", Type: what, Operator: operator, Tenant: tenant,
			Detail: fmt.Sprintf("请求体超过 %s(读之前就拒)", humanBytes(limit))})
	}
	writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("请求体过大:%s 的上限是 %s(大脚本 / 大文件请走文件传输,落到 Agent 上再执行)", what, humanBytes(limit))))
	return false
}

// errBodyTooLarge 请求体读满了上限还有:让边收边落盘的一方停下来,别把超出的也写进去。
var errBodyTooLarge = errors.New("请求体超过大小上限")

// cappedReader 最多交出 left 个字节,一个不多:读满之后再来问,一律报 errBodyTooLarge(不去看来源后面还有没有——所以 left 要按
// 「允许的最大字节数 + 1」给:读满 limit + 1 个字节 = 请求体超过了 limit;没读满就 EOF 的都在 limit 以内)。
type cappedReader struct {
	r    io.Reader
	left int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errBodyTooLarge
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// humanBytes 把字节数写成人看的样子(64 KiB / 1 MiB / 17 MiB)。
func humanBytes(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d 字节", n)
}
