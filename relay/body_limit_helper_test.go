package main

// 第五轮第四十四批:只有修后才有的东西——readJSONLimited 自己(读到上限就停 / 不是合法 JSON 仍回 400 / 审计、指标与日志)
// 与 humanBytes。入口层面的那几条在 body_limit_test.go(修前修后都编译得过)。

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// b44GenBody 要多少有多少的请求体:开头固定,后面全是 'a',给了够数之后接上结尾、然后结束;数着一共被读走了多少字节。
type b44GenBody struct {
	head, tail string
	left       int64 // 还能给出多少个 'a'
	read       int64 // 一共被读走的字节数
}

func (b *b44GenBody) Read(p []byte) (int, error) {
	if b.head != "" {
		n := copy(p, b.head)
		b.head = b.head[n:]
		b.read += int64(n)
		return n, nil
	}
	if b.left > 0 {
		n := len(p)
		if int64(n) > b.left {
			n = int(b.left)
		}
		for i := 0; i < n; i++ {
			p[i] = 'a'
		}
		b.left -= int64(n)
		b.read += int64(n)
		return n, nil
	}
	if b.tail != "" {
		n := copy(p, b.tail)
		b.tail = b.tail[n:]
		b.read += int64(n)
		return n, nil
	}
	return 0, io.EOF
}

// b44Decode 调一次 readJSONLimited,返回「接没接受」与应答。
func b44Decode(r *Relay, body io.Reader, limit int64, token string) (bool, *httptest.ResponseRecorder, map[string]any) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/x", body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	var v map[string]any
	return r.readJSONLimited(rr, req, &v, limit, "/api/x"), rr, v
}

// TestReadJSONLimitedStopsAtTheLimit 请求体比上限大得多:读到上限就停,回 413。标准库的 http.MaxBytesReader 会多读 1 个字节
// 来判断超了(「差 1 个字节到上限」与「超过上限」要靠多读的这一个来分),所以从请求体里最多再拿 1 个字节,之后不再读。
func TestReadJSONLimitedStopsAtTheLimit(t *testing.T) {
	r, _, _ := newIsoRelay(t)
	for _, c := range []struct {
		name  string
		limit int64
		big   int64
	}{
		{"1 MiB 的上限,64 MiB 的请求体", 1 << 20, 64 << 20},
		{"17 MiB 的上限,64 MiB 的请求体", 17 << 20, 64 << 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := &b44GenBody{head: `{"pad":"`, left: c.big}
			ok, rr, v := b44Decode(r, body, c.limit, "")
			if ok {
				t.Fatalf("超过上限的请求体不该被接受")
			}
			if rr.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("状态码 = %d,期望 413(响应: %s)", rr.Code, rr.Body.String())
			}
			if body.read != c.limit+1 {
				t.Errorf("应当读走上限 %d 字节、再为判断超限多拿 1 个就停,读走了 %d", c.limit, body.read)
			}
			if len(v) != 0 {
				t.Errorf("超限的请求体不该被解码,得到 %v", v)
			}
		})
	}
}

// TestReadJSONLimitedAcceptsABodyExactlyAtTheLimit 请求体正好等于上限:照常读完、解码,字段都在。
func TestReadJSONLimitedAcceptsABodyExactlyAtTheLimit(t *testing.T) {
	r, _, _ := newIsoRelay(t)
	for _, limit := range []int64{64 << 10, 1 << 20, 17 << 20} {
		const head, tail = `{"pad":"`, `"}`
		body := &b44GenBody{head: head, tail: tail, left: limit - int64(len(head)+len(tail))}
		ok, rr, v := b44Decode(r, body, limit, "")
		if !ok {
			t.Errorf("上限 %d:正好等于上限的请求体应当被接受,得到 %d(响应: %s)", limit, rr.Code, rr.Body.String())
			continue
		}
		pad, _ := v["pad"].(string)
		if int64(len(pad)) != limit-int64(len(head)+len(tail)) || body.read != limit {
			t.Errorf("上限 %d:填充长度 = %d、读走 %d 字节,期望 %d / %d", limit, len(pad), body.read, limit-int64(len(head)+len(tail)), limit)
		}
	}
}

// TestReadJSONLimitedKeeps400ForMalformedJSON 不是合法 JSON 的小请求体仍回 400,不记 request_oversized、不计被拦。
func TestReadJSONLimitedKeeps400ForMalformedJSON(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	blocked := num(metrics.Snapshot()["tasks_blocked"])
	before := len(b44Audit(t, srv, "request_oversized", "type", "/api/x"))
	for _, bad := range []string{`{bad`, ``, `[]`} {
		ok, rr, _ := b44Decode(r, strings.NewReader(bad), 1<<20, isoAdmin)
		if ok {
			t.Errorf("请求体 %q 不是合法 JSON,不该被接受", bad)
		}
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "请求体解析失败") {
			t.Errorf("请求体 %q 应当回 400 并说明解析失败,得到 %d(响应: %s)", bad, rr.Code, rr.Body.String())
		}
	}
	if got := num(metrics.Snapshot()["tasks_blocked"]) - blocked; got != 0 {
		t.Errorf("解析失败不该计入被拦,加了 %d", got)
	}
	if got := len(b44Audit(t, srv, "request_oversized", "type", "/api/x")) - before; got != 0 {
		t.Errorf("解析失败不该记 request_oversized,记了 %d 条", got)
	}
}

// TestReadJSONLimitedRecordsWhoAndWhere 超限的应答说清入口与上限、大东西该走哪条路;审计带入口与操作者;被拦计数加一;
// 日志一行。
func TestReadJSONLimitedRecordsWhoAndWhere(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	var logs strings.Builder
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	blocked := num(metrics.Snapshot()["tasks_blocked"])
	ok, rr, _ := b44Decode(r, &b44GenBody{head: `{"pad":"`, left: 2 << 20}, 1<<20, isoAdmin)
	if ok || rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超限:接受 = %v,状态码 = %d,期望 false / 413", ok, rr.Code)
	}
	for _, want := range []string{"/api/x", "1 MiB", "文件传输"} {
		if !strings.Contains(rr.Body.String(), want) {
			t.Errorf("应答应当提到 %q,得到: %s", want, rr.Body.String())
		}
	}
	entries := b44WaitAudit(t, srv, "request_oversized", "type", "/api/x", 1)
	if len(entries) != 1 {
		t.Fatalf("审计应当记一条 request_oversized,得到 %d 条", len(entries))
	}
	e := entries[0]
	if e["type"] != "/api/x" || e["operator"] != "admin" {
		t.Errorf("审计应当带入口 /api/x 与操作者 admin,得到 type=%v operator=%v", e["type"], e["operator"])
	}
	if d, _ := e["detail"].(string); !strings.Contains(d, "1 MiB") {
		t.Errorf("审计详情应当写明上限,得到: %q", d)
	}
	if got := num(metrics.Snapshot()["tasks_blocked"]) - blocked; got != 1 {
		t.Errorf("被拦计数应当加 1,得到 %d", got)
	}
	if n := strings.Count(logs.String(), "[body] 拒绝超大请求体(/api/x):超过 1 MiB"); n != 1 {
		t.Errorf("日志应当恰好一行说清哪个入口、超过多少,得到 %d 行:%s", n, logs.String())
	}
}

// TestHumanBytes 字节数写给人看的样子。
func TestHumanBytes(t *testing.T) {
	for _, c := range []struct {
		in   int64
		want string
	}{
		{100, "100 字节"},
		{1536, "1536 字节"},
		{64 << 10, "64 KiB"},
		{1 << 20, "1 MiB"},
		{1<<20 + 512<<10, "1.5 MiB"},
		{17 << 20, "17 MiB"},
		{64 << 20, "64 MiB"},
	} {
		if got := humanBytes(c.in); got != c.want {
			t.Errorf("humanBytes(%d) = %q,期望 %q", c.in, got, c.want)
		}
	}
}
