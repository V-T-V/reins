package main

// 会产生任务的入口(2026-12-31 Relay 架构优化 PR 6)。这里两条是落盘失败那一个缺陷的:
// 八个生产方(POST /api/tasks / 流式 / 批量 / DAG / power / cron / 脚本库 / 自更新)里,批量 / DAG / power / cron / 脚本库 / 自更新
// 落盘失败就不投,只有 POST /api/tasks 与流式接口的在线分支记一行「持久化失败(继续投递)」照发。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestATaskThatCannotBeStoredIsNotDispatched 开了持久化、任务记录写不进去(磁盘满 / 库被锁):不投,入口回 500。
// 修前 handlePostTask 记一行「持久化失败(继续投递)」就把任务发了出去:Agent 照常执行,Relay 这头却没有它的记录——
// 结果帧过不了归属校验,被当成别家任务的结果丢弃(审计 task_frame_rejected);也不在途、不能取消、不会被回收,
// 调用方拿到的却是 202 dispatched。
func TestATaskThatCannotBeStoredIsNotDispatched(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	fs := &failingCreateStore{TaskStore: s, failAgent: "pu-unstored"} // 建任务记录报错(batch_sync_store_test.go)
	r.WithStore(fs)                                                   // Agent 连上来之前换:连接一建立,服务端那头就开始经 r.store 读
	readAudit := lcAudit(t, r)
	a := lcOnline(t, srv, r, "pu-unstored", func(string) {})
	before := lcMetric("tasks_submitted")

	code, resp := lcPost(srv, "/api/tasks", `{"task_id":"pu-unstored-1","agent_id":"pu-unstored","type":"powershell","payload":{}}`)
	time.Sleep(300 * time.Millisecond) // 万一投了:Agent 的读循环在另一个 goroutine 上,审计是异步落盘的

	if code != http.StatusInternalServerError {
		t.Errorf("落盘失败应回 500,实际 %d:%s", code, resp)
	}
	if n := a.received("pu-unstored-1"); n != 0 {
		t.Errorf("没有记录的任务不该投给 Agent:收到 %d 次", n)
	}
	if got := lcMetric("tasks_submitted") - before; got != 0 {
		t.Errorf("没发出去的任务不该记「已提交」:记了 %d 次", got)
	}
	if n := lcAuditCount(readAudit(), "task_submitted", "pu-unstored-1"); n != 0 {
		t.Errorf("没发出去的任务不该记提交审计:记了 %d 条", n)
	}

	// 对照:存储恢复之后,同一个请求照常 202、Agent 收到 1 次
	fs.failAgent = "" // 存储恢复
	code, resp = lcPost(srv, "/api/tasks", `{"task_id":"pu-unstored-1","agent_id":"pu-unstored","type":"powershell","payload":{}}`)
	if code != http.StatusAccepted {
		t.Fatalf("对照:存储恢复后应回 202,实际 %d:%s", code, resp)
	}
	lcWaitReceived(t, a, "pu-unstored-1", 1, "对照")
}

// TestAStreamedTaskThatCannotBeStoredIsNotDispatched 同一个缺陷在流式接口上:响应头还没开始流,直接回 500。
// 修前照发,这条流随后收不到结果(结果帧被丢弃),挂到超时。
func TestAStreamedTaskThatCannotBeStoredIsNotDispatched(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	fs := &failingCreateStore{TaskStore: s, failAgent: "pu-unstored-stream"}
	r.WithStore(fs)
	a := lcOnline(t, srv, r, "pu-unstored-stream", func(string) {})

	buf, _ := json.Marshal(isoTaskBody("pu-unstored-s1", "pu-unstored-stream"))
	resp, err := http.Post(srv.URL+"/api/tasks/stream", "application/json", bytes.NewReader(buf))
	if err != nil {
		t.Fatalf("POST /api/tasks/stream: %v", err)
	}
	resp.Body.Close() // 只要状态码
	time.Sleep(300 * time.Millisecond)

	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("落盘失败应回 500,实际 %d", resp.StatusCode)
	}
	if n := a.received("pu-unstored-s1"); n != 0 {
		t.Errorf("没有记录的任务不该投给 Agent:收到 %d 次", n)
	}
	if st, _ := taskStatus(s, "pu-unstored-s1"); st != "<不存在>" {
		t.Errorf("存储写不进去,不该留下记录:状态 %s", st)
	}
}
