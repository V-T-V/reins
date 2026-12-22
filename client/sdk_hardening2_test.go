package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// SDK 加固的第二组用例:下载、版本二进制的流式下载、SSE 事件流。
// 覆盖:并发下载的 transfer_id 不重复、下载不被 60 秒总超时掐断、被拒时带原因;
// SSE 单行超过 256KB 的事件照常收到、取消时返回 ctx 的错误、事件流提前结束时不干等超时。

// 并发下载的 transfer_id 不能相同。修前写死 "dl-compress":Relay 按 transfer_id 给数据分流,
// 同一个 ID 的第二次下载会顶掉第一次的通道,第一次永远等不到数据。
func TestSDKDownloadsUseDistinctTransferIDs(t *testing.T) {
	fr := newSDKRelay(t, nil)
	c := fr.client()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var buf bytes.Buffer
			if err := c.Files().downloadToWriter("a1", fmt.Sprintf("/ws/%d.bin", i), &buf); err != nil {
				t.Errorf("下载 %d: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	ids := fr.downloadIDsSoFar()
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" {
			t.Errorf("下载没带 transfer_id")
		}
		if seen[id] {
			t.Errorf("transfer_id 重复: %q(全部: %q)", id, ids)
		}
		seen[id] = true
	}
}

// slowStream 起一个先吐一半、等 600ms、再吐另一半的假 Relay 端点。
func slowStream(t *testing.T, path string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != path {
			writeJSONErr(w, http.StatusForbidden, "agent 拒绝: 路径不在 allowed_roots 内")
			return
		}
		io.Copy(io.Discard, req.Body)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "hello-")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(600 * time.Millisecond)
		io.WriteString(w, "world")
	}))
}

// 下载走流式连接:后半段 600ms 之后才到的数据不会被 http 客户端的总超时掐断。
// 白盒:把带总超时的那个客户端的 Timeout 调到 200ms。
func TestSDKDownloadIsNotBoundByTheShortClientTimeout(t *testing.T) {
	srv := slowStream(t, "/api/transfer/download")
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.http.Timeout = 200 * time.Millisecond
	var buf bytes.Buffer
	if err := c.Files().downloadToWriter("a1", "/ws/a.bin", &buf); err != nil {
		t.Fatalf("下载: %v", err)
	}
	if buf.String() != "hello-world" {
		t.Errorf("下载内容不对: %q", buf.String())
	}
}

func TestSDKDownloadCarriesTheRefusalReason(t *testing.T) {
	srv := slowStream(t, "/not-the-download-path")
	defer srv.Close()
	err := New(srv.URL, "tok").Files().downloadToWriter("a1", "/C/Windows/win.ini", io.Discard)
	if err == nil {
		t.Fatal("被拒的下载应报错")
	}
	if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "不在 allowed_roots 内") {
		t.Errorf("错误应带状态码与原因,实际 %q", err)
	}
}

// Updates().DownloadStream 返回的流同样不受总超时约束;被拒时带原因。
func TestSDKUpdateDownloadStreamIsNotCutShort(t *testing.T) {
	srv := slowStream(t, "/api/updates/download")
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.http.Timeout = 200 * time.Millisecond
	body, _, err := c.Updates().DownloadStream("v1.2.3")
	if err != nil {
		t.Fatalf("DownloadStream: %v", err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil || string(data) != "hello-world" {
		t.Errorf("600ms 的流不该被 200ms 的总超时掐断: data=%q err=%v", data, err)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		writeJSONErr(w, http.StatusForbidden, "这个凭据不能下载版本")
	}))
	defer srv2.Close()
	_, _, err = New(srv2.URL, "tok").Updates().DownloadStream("v1.2.3")
	if err == nil || !strings.Contains(err.Error(), "不能下载版本") {
		t.Errorf("被拒时应带原因,实际 %v", err)
	}
}

// sdkSSE 起一个 SSE 假 Relay:把 events 逐条写出去,然后按 hold 的意思保持连接或关掉。
func sdkSSE(t *testing.T, hold bool, events ...string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, ev := range events {
			io.WriteString(w, ev)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		if hold {
			<-req.Context().Done()
		}
	}))
}

// 单行 2MB 的事件要能收到。修前用 bufio.Scanner,单行上限 256KB——超了整条流悄悄断掉,事件丢了。
func TestSDKSubscribeEventsAcceptsLargeEvents(t *testing.T) {
	big := strings.Repeat("x", 2<<20)
	data, _ := json.Marshal(map[string]any{"data": map[string]any{"task_id": "t1", "stdout": big}})
	srv := sdkSSE(t, false, "event: task_result\ndata: "+string(data)+"\n\n")
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := make(chan int, 1)
	err := New(srv.URL, "tok").SubscribeEvents(ctx, func(ev Event) {
		if ev.Type == "task_result" {
			got <- len(ev.Data)
		}
	})
	select {
	case n := <-got:
		if n != len(data) {
			t.Errorf("收到的事件 %d 字节,发出去的是 %d", n, len(data))
		}
	default:
		t.Errorf("2MB 的事件没收到(SDK 返回 %v)", err)
	}
	if err != nil {
		t.Errorf("事件流由服务端正常关掉时应返回 nil,实际 %v", err)
	}
}

// 取消订阅:返回的是 ctx 的错误(errors.Is 能认出来),不是一条网络层的读取错误。
func TestSDKSubscribeEventsReturnsCtxErrOnCancel(t *testing.T) {
	srv := sdkSSE(t, true)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	err := New(srv.URL, "tok").SubscribeEvents(ctx, func(Event) {})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("取消后应返回 context.Canceled,实际 %v", err)
	}
}

// SubscribeTaskResult:事件流提前结束(没等到结果连接就断了)要立刻返回错误,而不是干等到超时。
func TestSDKSubscribeTaskResultReturnsWhenTheStreamEnds(t *testing.T) {
	srv := sdkSSE(t, false) // 什么都不发,立刻关掉
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_, err := New(srv.URL, "tok").SubscribeTaskResult(ctx, "t1", time.After(8*time.Second))
	if err == nil || !strings.Contains(err.Error(), "结束") {
		t.Errorf("事件流结束应报错并说明,实际 %v", err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Errorf("事件流早就断了,却 %v 才返回", el)
	}
}

// 时钟不动(同一个纳秒)时 ID 也各不相同——序号在起作用。Windows 上真会这样(纳秒戳粒度粗),
// 这里把时钟钉死,哪个平台上都能确定地验。
func TestSDKIDsStayUniqueWhenTheClockStandsStill(t *testing.T) {
	saved := idNow
	idNow = func() int64 { return 1797910000000000000 }
	defer func() { idNow = saved }()
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := newID("sdk")
		if seen[id] {
			t.Fatalf("时钟不动时第 %d 个 ID 重复: %s", i, id)
		}
		seen[id] = true
	}
}
