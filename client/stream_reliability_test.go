package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// sseServer 起一个假 Relay:把 lines 原样写成 SSE 后关闭连接(或挂住等 ctx)。
func sseServer(t *testing.T, lines ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, l := range lines {
			fmt.Fprint(w, l)
		}
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// streamOrFail 在 goroutine 里执行流式任务;2 秒内不返回即判定为挂死。
func streamOrFail(t *testing.T, srv *httptest.Server) (*proto.TaskResult, error, []string) {
	t.Helper()
	c := New(srv.URL, "")
	type out struct {
		res    *proto.TaskResult
		err    error
		events []string
	}
	done := make(chan out, 1)
	go func() {
		var events []string
		res, err := c.StreamCommand(context.Background(), "agent-1", "test", 5, func(event string, _ json.RawMessage) {
			events = append(events, event)
		})
		done <- out{res, err, events}
	}()
	select {
	case o := <-done:
		return o.res, o.err, o.events
	case <-time.After(2 * time.Second):
		t.Fatalf("StreamCommand 2 秒内没有返回(挂死): %v", done)
		return nil, nil, nil
	}
}

// TestSDKStreamEndsWithoutResultReturns 实证(修前红):流在 task_result 之前结束时
// (error / timeout / 服务端直接关闭),readLine2 把 EOF 当成空行、parseSSE2 对空行无限 continue,
// StreamExec 以 100% CPU 空转永不返回。Agent 离线、投递失败、流超时都会走到这里。
func TestSDKStreamEndsWithoutResultReturns(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  error
	}{
		{"error 事件", []string{"event: error\ndata: {\"message\":\"投递失败: x\"}\n\n"}, nil},
		{"timeout 事件", []string{"event: timeout\ndata: {\"task_id\":\"t1\"}\n\n", "event: timeout\ndata: {}\n\n"}, ErrStreamTimeout},
		{"task_queued 事件", []string{"event: task_submitted\ndata: {}\n\n", "event: task_queued\ndata: {\"task_id\":\"t1\",\"message\":\"agent 离线,任务已缓存待投递\"}\n\n"}, ErrTaskQueued},
		{"服务端直接关闭", []string{"event: task_submitted\ndata: {}\n\n"}, ErrStreamEnded},
		{"半截事件后关闭", []string{"event: task_progress\ndata: {\"percent\":1}\n\nevent: task_progress\ndata: {\"percent\":"}, ErrStreamEnded},
		{"什么都没发", nil, ErrStreamEnded},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err, events := streamOrFail(t, sseServer(t, c.lines...))
			if err == nil {
				t.Fatalf("流没有以 task_result 结束,应返回错误,实际 res=%+v events=%v", res, events)
			}
			if res != nil {
				t.Errorf("没收到结果时 res 应为 nil,实际 %+v", res)
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("错误应为 %v,实际 %v", c.want, err)
			}
			if c.name == "error 事件" {
				var se *StreamError
				if !errors.As(err, &se) || !strings.Contains(se.Message, "投递失败") {
					t.Errorf("error 事件应带 Relay 的 message,实际 %v", err)
				}
			}
		})
	}
}

// TestSDKStreamLargeResultNotTruncated 实证(修前红):SSE 单行超过 256KB 时 readLine2 把它
// 硬截断——截断的 JSON 解码失败被吞掉,调用方拿到一个 stdout 为空的「结果」。
// 截图 / 浏览器任务的 data(base64)和稍大的命令输出都会超过这个长度。
func TestSDKStreamLargeResultNotTruncated(t *testing.T) {
	big := strings.Repeat("x", 300*1024) + "-TAIL"
	resJSON := mustJSON(proto.TaskResult{TaskID: "t1", Success: true, Stdout: big, ExitCode: 0, Data: json.RawMessage(`"` + strings.Repeat("i", 400*1024) + `"`)})
	res, err, events := streamOrFail(t, sseServer(t,
		"event: task_progress\ndata: {\"task_id\":\"t1\",\"percent\":100}\n\n",
		// 与 Relay 的 writeSSE 同形:外层 data 就是 TaskResult 对象
		"event: task_result\ndata: {\"agent_id\":\"agent-1\",\"data\":"+resJSON+",\"ts\":1}\n\n"))
	if err != nil {
		t.Fatalf("StreamCommand: %v", err)
	}
	if res == nil || !res.Success || !strings.HasSuffix(res.Stdout, "-TAIL") || len(res.Stdout) != len(big) {
		t.Errorf("结果被截断或丢失: nil=%v success=%v stdoutLen=%d wantLen=%d", res == nil, res != nil && res.Success, len(res.Stdout), len(big))
	}
	if len(res.Data) < 400*1024 {
		t.Errorf("data 字段被截断: %d", len(res.Data))
	}
	if len(events) != 2 {
		t.Errorf("应收到 2 个事件,实际 %v", events)
	}
}

// TestSDKStreamSlowLongStreamNotCutByClientTimeout 实证(修前红):SDK 的 HTTP 客户端带 60 秒
// 整体超时(含读响应体),长任务的流会在 60 秒处被自己掐断。流式请求不该受它限制——
// 用一个能调小的旋钮把超时压到 200ms 来验证(不动真实默认值)。
func TestSDKStreamSlowLongStreamNotCutByClientTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: task_submitted\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "event: task_result\ndata: {\"data\":{\"task_id\":\"t1\",\"success\":true,\"stdout\":\"late\"}}\n\n")
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	c.http.Timeout = 200 * time.Millisecond // 控制面客户端的超时压小
	done := make(chan error, 1)
	go func() {
		res, err := c.StreamCommand(context.Background(), "agent-1", "test", 5, nil)
		if err == nil && (res == nil || res.Stdout != "late") {
			err = fmt.Errorf("结果不符: %+v", res)
		}
		done <- err
	}()
	time.Sleep(600 * time.Millisecond) // 远超被压小的控制面超时
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("流式请求不应受控制面客户端超时影响: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("流式请求没有返回")
	}
}

// TestSDKStreamContextCancelUnblocks 阻塞在读流上时 ctx 取消必须让 StreamExec 返回 ctx.Err()。
func TestSDKStreamContextCancelUnblocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: task_submitted\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // 等客户端取消
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.StreamCommand(ctx, "agent-1", "test", 3600, nil)
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("ctx 取消后应返回 context.Canceled,实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ctx 取消后 StreamCommand 没有返回")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
