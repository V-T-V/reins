// Package main — 实时输出透传:Agent 上报的 stdout 块(task_progress, step=stdout)原样、
// 按序、在 task_result 之前到达 POST /api/tasks/stream,并扇出到控制台事件流。
//
// 执行器以前把 ProgressFunc 丢掉,这条链路上从来没有 stdout 块走过——各层的「原样字节」
// (CRLF、空行、切在行中间的残片、中文、末尾换行)是不是真的不被改动,此前无从验证。
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// TestStreamTaskForwardsStdoutChunks stdout 块原样、按序到达流式端点,且都在 task_result 之前;
// 拼起来等于结果里的 stdout。同时订阅控制台事件流,确认它也收得到。
func TestStreamTaskForwardsStdoutChunks(t *testing.T) {
	relay := NewRelay(Config{Dev: true, Addr: ":0"})
	mux := http.NewServeMux()
	relay.registerHTTP(mux)
	mux.HandleFunc("/agent", relay.handleAgentWS)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 控制台事件流:在任务提交之前订阅
	consoleRaw := make(chan string, 64)
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/events?events=task_progress", nil)
	//nolint:bodyclose // Body 在下面的 goroutine 里读到流结束,defer 在测试结束时才关
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("console SSE: %v", err)
	}
	defer resp.Body.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				consoleRaw <- string(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()

	chunks := []string{"line-1\n", "line-2\r\n", "par", "tial\n", "\n", "中文输出\n", "tail-no-newline"}
	conn, _ := dialRegisterAgent(ctx, t, srv, "live-1", []string{proto.TaskPowerShell})
	defer conn.CloseNow()
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var env proto.Envelope
			if json.Unmarshal(data, &env) != nil || env.Type != proto.TypeTaskRequest {
				continue
			}
			var task proto.TaskRequest
			_ = env.Decode(&task)
			for _, chunk := range chunks {
				p, _ := proto.NewEnvelope(proto.TypeTaskProgress, "live-1", "relay", proto.TaskProgress{
					TaskID: task.TaskID, Step: "stdout", Message: chunk,
				})
				if conn.Write(ctx, websocket.MessageText, mustJSON(p)) != nil {
					return
				}
			}
			res, _ := proto.NewEnvelope(proto.TypeTaskResult, "live-1", "relay", proto.TaskResult{
				TaskID: task.TaskID, Success: true, Stdout: strings.Join(chunks, ""),
			})
			_ = conn.Write(ctx, websocket.MessageText, mustJSON(res))
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !relay.agents.Supports("live-1", proto.TaskPowerShell) {
		if time.Now().After(deadline) {
			t.Fatal("agent live-1 未在期内就绪")
		}
		time.Sleep(10 * time.Millisecond)
	}

	_, events, raw := h3StreamTask(t, srv, "", map[string]any{
		"task_id":  "live-task-1",
		"agent_id": "live-1",
		"type":     proto.TaskPowerShell,
		"payload":  mustJSON(proto.PowerShellTask{Command: "echo hi"}),
		"timeout":  10,
	})
	if raw != "" {
		t.Fatalf("流式端点回错误: %s", raw)
	}

	var got []string
	var resultIdx = -1
	for i, ev := range events {
		switch ev.event {
		case proto.TypeTaskProgress:
			var outer struct {
				Data struct {
					TaskID  string `json:"task_id"`
					Step    string `json:"step"`
					Message string `json:"message"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(ev.data), &outer); err != nil {
				t.Fatalf("task_progress 事件解码失败: %v(%s)", err, ev.data)
			}
			if outer.Data.TaskID != "live-task-1" || outer.Data.Step != "stdout" {
				t.Fatalf("进度帧形状不对: %+v", outer.Data)
			}
			got = append(got, outer.Data.Message)
		case proto.TypeTaskResult:
			resultIdx = i
		}
	}
	if resultIdx < 0 {
		t.Fatalf("流应以 task_result 结束,实际事件 %+v", events)
	}
	if strings.Join(got, "") != strings.Join(chunks, "") || len(got) != len(chunks) {
		t.Fatalf("stdout 块应原样、逐块到达:\n got=%q\nwant=%q", got, chunks)
	}
	for i, ev := range events {
		if ev.event == proto.TypeTaskProgress && i > resultIdx {
			t.Fatalf("stdout 块出现在 task_result 之后(第 %d 个事件)", i)
		}
	}

	// 控制台事件流:同一个任务的 stdout 块也要到
	deadline = time.Now().Add(3 * time.Second)
	var feed strings.Builder
	for strings.Count(feed.String(), `"step":"stdout"`) < len(chunks) && time.Now().Before(deadline) {
		select {
		case part := <-consoleRaw:
			feed.WriteString(part)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if n := strings.Count(feed.String(), `"step":"stdout"`); n != len(chunks) {
		t.Fatalf("控制台事件流应收到 %d 个 stdout 块,实际 %d:\n%s", len(chunks), n, feed.String())
	}
}
