package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// === 纯函数:格式化 / 参数提取 ===

func TestFormatSize(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"}, {1, "1 B"}, {1023, "1023 B"}, {1024, "1.0 KB"}, {1536, "1.5 KB"},
		{1024 * 1024, "1.0 MB"}, {1024 * 1024 * 1024, "1.0 GB"},
		{1 << 40, "1.0 TB"}, {1 << 50, "1.0 PB"}, {-1, "-1 B"},
	}
	for _, c := range cases {
		if got := formatSize(c.n); got != c.want {
			t.Errorf("formatSize(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		secs int64
		want string
	}{
		{0, "0s"}, {59, "59s"}, {60, "1m0s"}, {3599, "59m59s"},
		{3600, "1h0m"}, {90061, "1d1h"},
	}
	for _, c := range cases {
		if got := formatDuration(c.secs); got != c.want {
			t.Errorf("formatDuration(%d) = %q, want %q", c.secs, got, c.want)
		}
	}
}

func TestMatchTag(t *testing.T) {
	tags := map[string]string{"env": "prod", "role": "web"}
	cases := []struct {
		filter string
		want   bool
	}{
		{"env=prod", true}, {"env=dev", false}, {"prod", true}, {"web", true},
		{"nope", false}, {"role", false}, {"=prod", false},
	}
	for _, c := range cases {
		if got := matchTag(tags, c.filter); got != c.want {
			t.Errorf("matchTag(%v, %q) = %v, want %v", tags, c.filter, got, c.want)
		}
	}
	if matchTag(nil, "prod") {
		t.Error("空 tags 不应匹配任何过滤器")
	}
}

func TestExtractArg(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"-a", "x", "y"}, "x"},
		{[]string{"-a=x", "y"}, "x"},
		{[]string{"y"}, ""},
		{[]string{"-a"}, ""}, // flag 在末尾没有值:不得越界
		{[]string{"-ab", "x"}, ""},
	}
	for _, c := range cases {
		if got := extractArg(c.args, "-a"); got != c.want {
			t.Errorf("extractArg(%q) = %q, want %q", c.args, got, c.want)
		}
	}
}

func TestExtractTwoPos(t *testing.T) {
	cases := []struct {
		args []string
		a, b string
		rest []string
	}{
		{[]string{"local", "remote", "-a", "ag"}, "local", "remote", nil},
		{[]string{"-a", "ag", "local", "remote", "extra"}, "local", "remote", []string{"extra"}},
		{[]string{"-a=ag", "local", "remote"}, "local", "remote", nil},
		{[]string{"local"}, "local", "", nil},
		{[]string{"-a", "ag"}, "", "", nil},
		{[]string{"-", "remote"}, "-", "remote", nil},
		{[]string{"-a", "ag", "-", "-"}, "-", "-", nil},
		{[]string{}, "", "", nil},
	}
	for _, c := range cases {
		a, b, rest := extractTwoPos(c.args, "-a", extractArg(c.args, "-a"))
		if a != c.a || b != c.b || strings.Join(rest, ",") != strings.Join(c.rest, ",") {
			t.Errorf("extractTwoPos(%q) = (%q,%q,%q), want (%q,%q,%q)", c.args, a, b, rest, c.a, c.b, c.rest)
		}
	}
}

func TestFilterCLIXML(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"hello", "hello"},
		{"#< CLIXML\n<Objs><Obj S=\"progress\" /></Objs>", ""},
		{"#< CLIXML\n<Objs>没有结束标记", ""},
		{"before\n#< CLIXML\n<Objs>x</Objs>\nafter", "before\n\nafter"},
		{"a#< CLIXML<Objs>x</Objs>b", "ab"},
		{"a_x000D__x000A_b", "ab"},
		{"  spaced  ", "spaced"},
	}
	for _, c := range cases {
		if got := filterCLIXML(c.in); got != c.want {
			t.Errorf("filterCLIXML(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestFilterCLIXMLKeepsErrorLines PowerShell 把报错序列化在 CLIXML 块里:每行报错是一个
// <S> 元素,进度是 <Obj>。此前整个块被删掉——Windows 上任何失败的命令,CLI 打印的 stderr 段
// 都是空的,只剩「错误: exit exit status 1」(真实执行 logs tail 的不存在的文件时发现)。
func TestFilterCLIXMLKeepsErrorLines(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"报错行还原成文本,进度对象丢掉",
			"#< CLIXML\r\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\">" +
				"<Obj S=\"progress\" RefId=\"0\"><AV>正在准备首次使用模块。</AV></Obj>" +
				"<S S=\"Error\">Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。</S>" +
				"<S S=\"Error\">所在位置 行:1 字符: 139</S>" +
				"<S S=\"Error\">    + FullyQualifiedErrorId : PathNotFound,Microsoft.PowerShell.Commands.GetContentCommand</S></Objs>",
			"Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。\n所在位置 行:1 字符: 139\n" +
				"    + FullyQualifiedErrorId : PathNotFound,Microsoft.PowerShell.Commands.GetContentCommand"},
		{"块里的一条报错被按控制台宽度折成几段(_x000D__x000A_ 是它里面的换行)",
			"#< CLIXML\r\n<Objs><S S=\"Error\">ItemNotFoundEx_x000D__x000A_ception</S></Objs>",
			"ItemNotFoundEx\nception"},
		{"实体转义还原",
			"#< CLIXML\r\n<Objs><S S=\"Error\">a &lt; b &amp; c &quot;d&quot;</S></Objs>",
			"a < b & c \"d\""},
		{"块被截断(没有收尾):已收到的报错行照样还原",
			"#< CLIXML\r\n<Objs><S S=\"Error\">partial</S><S S=\"Error\">cut",
			"partial\ncut"},
		{"块前后的普通文本保留(行尾原样)",
			"before\r\n#< CLIXML\r\n<Objs><S S=\"Error\">err</S></Objs>\r\nafter",
			"before\r\nerr\r\nafter"},
		{"原生程序的每一行 stderr 也是 <S>",
			"#< CLIXML\r\n<Objs><S S=\"Error\">cmd : 不是内部或外部命令</S><S S=\"Error\">    + CategoryInfo          : NotSpecified: (:String) [], RemoteException</S></Objs>",
			"cmd : 不是内部或外部命令\n    + CategoryInfo          : NotSpecified: (:String) [], RemoteException"},
		{"真实样本:每行报错自带换行编码——行与行之间不能再多出空行",
			"#< CLIXML\r\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\">" +
				"<Obj S=\"progress\" RefId=\"0\"><AV>正在准备首次使用模块。</AV></Obj>" +
				"<S S=\"Error\">Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。_x000D__x000A_</S>" +
				"<S S=\"Error\">所在位置 行:1 字符: 139_x000D__x000A_</S>" +
				"<S S=\"Error\"> _x000D__x000A_</S></Objs>",
			"Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。\n所在位置 行:1 字符: 139"},
	}
	for _, c := range cases {
		if got := filterCLIXML(c.in); got != c.want {
			t.Errorf("%s:\n got=%q\nwant=%q", c.name, got, c.want)
		}
	}
}

type customTimeout struct{}

func (customTimeout) Error() string   { return "something odd happened" }
func (customTimeout) Timeout() bool   { return true }
func (customTimeout) Temporary() bool { return false }

func TestIsRetryableErr(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&url.Error{Op: "Get", URL: "http://x", Err: &net.DNSError{IsTimeout: true}}, true},
		{&url.Error{Op: "Get", URL: "http://x", Err: io.EOF}, true},
		{context.DeadlineExceeded, true},
		{customTimeout{}, true},
		{io.EOF, true},
		{errors.New("dial tcp: connection refused"), true},
		{errors.New("read tcp: connection reset by peer"), true},
		{context.Canceled, false},
		{errors.New("/api/tasks: agent offline"), false},
		{errors.New("HTTP 400: bad request"), false},
	}
	for _, c := range cases {
		if got := isRetryableErr(c.err); got != c.want {
			t.Errorf("isRetryableErr(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestSSEScanner(t *testing.T) {
	in := ": keep-alive\n\n" +
		"event: a\ndata: {\"x\":1}\n\n" +
		"event: b\r\ndata: l1\r\ndata: l2\r\n\r\n" +
		"data: only-data\n\n" +
		"event: tail\ndata: no-blank-at-end"
	sc := newSSEScanner(strings.NewReader(in))
	type ev struct {
		event string
		data  string
	}
	var got []ev
	for {
		e, err := sc.Next()
		if err != nil {
			if err != io.EOF {
				t.Fatalf("意外的错误: %v", err)
			}
			break
		}
		got = append(got, ev{e.event, string(e.data)})
	}
	want := []ev{
		{"a", `{"x":1}`},
		{"b", "l1\nl2"},
		{"", "only-data"},
		{"tail", "no-blank-at-end"},
	}
	if len(got) != len(want) {
		t.Fatalf("事件数 = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("事件 %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if _, err := newSSEScanner(strings.NewReader("")).Next(); err != io.EOF {
		t.Errorf("空流的第一个事件应返回 io.EOF,实际 %v", err)
	}
}

// === HTTP 辅助:鉴权头 / 错误体 / 重试语义 ===

func TestAPIGetSendsTokenAndDecodes(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"agents":[{"agent_id":"a1"}],"count":1}`))
	}))
	defer srv.Close()

	var resp struct {
		Count int `json:"count"`
	}
	if err := apiGet(config{relay: srv.URL, token: "t1"}, "/api/agents", &resp); err != nil {
		t.Fatalf("apiGet: %v", err)
	}
	if gotAuth != "Bearer t1" {
		t.Errorf("Authorization = %q, want Bearer t1", gotAuth)
	}
	if resp.Count != 1 {
		t.Errorf("count = %d, want 1", resp.Count)
	}
}

func TestAPIErrorBodyAndMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/json":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"路径策略拒绝"}`))
		case "/api/text":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>502</html>"))
		case "/api/empty":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			_, _ = w.Write([]byte(`not json`))
		}
	}))
	defer srv.Close()
	cfg := config{relay: srv.URL}

	cases := []struct{ path, want string }{
		{"/api/json", "路径策略拒绝"},
		{"/api/text", "<html>502</html>"},
		{"/api/empty", "未知错误"},
	}
	for _, c := range cases {
		err := apiGet(cfg, c.path, &struct{}{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("apiGet(%s) = %v, want 含 %q", c.path, err, c.want)
		}
	}
	var v map[string]any
	if err := apiGet(cfg, "/api/bad", &v); err == nil || !strings.Contains(err.Error(), "解析响应失败") {
		t.Errorf("非 JSON 响应应报解析失败,实际 %v", err)
	}
}

func TestAPIPostBodyAndNilOut(t *testing.T) {
	var gotCT, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
	}))
	defer srv.Close()

	if err := apiPost(config{relay: srv.URL}, "/api/x", map[string]string{"a": "b"}, nil); err != nil {
		t.Fatalf("apiPost(nil out): %v", err)
	}
	if gotCT != "application/json" || strings.TrimSpace(gotBody) != `{"a":"b"}` {
		t.Errorf("请求 = %q %q", gotCT, gotBody)
	}
}

// dropTwiceHandler 让前 N 次请求在读到请求体后直接掐断连接(客户端看到 EOF)。
func dropTwiceHandler(t *testing.T, drop int, hits *int32, then http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if int(atomic.AddInt32(hits, 1)) <= drop {
			panic(http.ErrAbortHandler)
		}
		then(w, r)
	}
}

func TestAPIPostRetryRetriesNetworkErrorsOnly(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/flaky":
			dropTwiceHandler(t, 2, &hits, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"task_id":"t1","status":"dispatched"}`))
			})(w, r)
		case "/api/bad":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad request"}`))
		default:
			t.Errorf("意外请求 %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	cfg := config{relay: srv.URL}

	var resp struct {
		TaskID string `json:"task_id"`
	}
	// 重试退避 0.5s + 1s,写进 stderr 的提示由 captureStdout 之外的流承接。
	if err := apiPostRetry(cfg, "/api/flaky", map[string]string{"x": "1"}, &resp, 2); err != nil {
		t.Fatalf("网络错误应重试到成功,实际 %v", err)
	}
	if resp.TaskID != "t1" || atomic.LoadInt32(&hits) != 3 {
		t.Errorf("应 3 次请求后成功: hits=%d resp=%+v", hits, resp)
	}

	hits = 0
	err := apiPostRetry(cfg, "/api/bad", map[string]string{"x": "1"}, &resp, 2)
	if err == nil || !strings.Contains(err.Error(), "bad request") {
		t.Fatalf("400 应原样返回错误,实际 %v", err)
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Errorf("业务错误不应重试,实际又发了 %d 次", hits)
	}
}

func TestAPIGetRetryGivesUpAfterMaxRetry(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dropTwiceHandler(t, 1<<30, &hits, func(http.ResponseWriter, *http.Request) {})(w, r)
	}))
	defer srv.Close()

	start := time.Now()
	err := apiGetRetry(config{relay: srv.URL}, "/api/x", &struct{}{}, 1)
	if err == nil {
		t.Fatal("持续掐断应最终返回错误")
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Errorf("maxRetry=1 应共请求 2 次,实际 %d", hits)
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
		t.Errorf("重试之间应有退避,实际 %v", elapsed)
	}
}

// === 进度显示 ===

func TestProgressReaderDegradedAndPercent(t *testing.T) {
	syncQuiet.Store(false)
	t.Cleanup(func() { syncQuiet.Store(false) })

	out := captureStdout(t, func() {
		pr := &progressReader{r: strings.NewReader("abcdef"), total: -1, label: "上传"}
		_, _ = io.ReadAll(pr)
	})
	if !strings.Contains(out, "上传: 6 B") {
		t.Errorf("total=-1 应降级显示已读字节,实际 %q", out)
	}

	out = captureStdout(t, func() {
		pr := &progressReader{r: strings.NewReader("0123456789"), total: 10, label: "下载"}
		_, _ = io.ReadAll(pr)
	})
	if !strings.Contains(out, "下载: 100% (10 B / 10 B)") {
		t.Errorf("百分比模式应显示 100%%,实际 %q", out)
	}

	syncQuiet.Store(true)
	out = captureStdout(t, func() {
		pw := &progressWriter{w: io.Discard, total: 5, label: "x"}
		_, _ = pw.Write([]byte("12345"))
		pw.finish()
	})
	if out != "" {
		t.Errorf("syncQuiet 下不应有进度输出,实际 %q", out)
	}
}
