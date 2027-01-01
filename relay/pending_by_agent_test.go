package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 上线补投挑任务不把全部 pending 读出来(2027-01-01 下一轮 P1 第二项;基线见 task_scale_bench_test.go)。
//
// 每个 Agent 上线 / 被拒后的补投都调 pendingTasksFor 挑出自己名下排队中的任务。修前它把全部 pending 任务读出来
// (bbolt 上每条一次整条 JSON 解码)再筛自己的:队列 1 万条时每次约 55 毫秒 / 18 MB / 16 万次分配——同时重连的 Agent 越多、
// 队列越长,扫描量越是大,而挑出来的往往只有几条。

// listCountingStore 数一数「列出某个状态的全部任务」被调了几次——包在真存储外面,别的照旧。
type listCountingStore struct {
	TaskStore
	lists atomic.Int64
}

func (c *listCountingStore) ListTasksByStatus(statuses ...string) ([]StoredTask, error) {
	c.lists.Add(1)
	return c.TaskStore.ListTasksByStatus(statuses...)
}

// pendingIDsOf 「列全部 pending 再筛」的旧口径,按任务号排好序——新口径挑出来的要和它一样。
func pendingIDsOf(t *testing.T, s TaskStore, agentID string) []string {
	t.Helper()
	all, err := s.ListTasksByStatus(StatusPending)
	if err != nil {
		t.Fatalf("列 pending: %v", err)
	}
	var ids []string
	for _, task := range all {
		if task.Request.AgentID == agentID {
			ids = append(ids, task.Request.TaskID)
		}
	}
	sort.Strings(ids)
	return ids
}

// TestBacklogSelectionForOneAgentDoesNotReadTheWholeQueue 一个 Agent 名下 3 条排队中、别的 Agent 名下 301 条(其中一个的
// Agent 号以它的为前缀):给它挑任务只挑出那 3 条,过程中不把全部 pending 列一遍;挑出来的和「列全部再筛」的一样。
func TestBacklogSelectionForOneAgentDoesNotReadTheWholeQueue(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "pending.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	counting := &listCountingStore{TaskStore: s}
	r := lcRelay(counting, "mine")
	now := time.Now().UnixMilli()
	for i := 0; i < 304; i++ {
		agent := fmt.Sprintf("other-%03d", i)
		switch {
		case i < 3:
			agent = "mine"
		case i == 3:
			agent = "mine2" // Agent 号以 mine 为前缀:按前缀扫不能把它名下的也算进来
		}
		task := proto.TaskRequest{TaskID: fmt.Sprintf("p-%03d", i), Type: proto.TaskPowerShell, AgentID: agent, Timeout: 30}
		if err := s.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("新建 %s: %v", task.TaskID, err)
		}
	}
	want := pendingIDsOf(t, s, "mine")

	counting.lists.Store(0)
	got := r.dispatcher().pendingTasksFor("mine")
	if n := counting.lists.Load(); n != 0 {
		t.Fatalf("给一个 Agent 挑排队中的任务不该把全部 pending 列一遍(1 万条队列时约 55 毫秒):ListTasksByStatus 被调了 %d 次", n)
	}
	gotIDs := make([]string, 0, len(got))
	for _, task := range got {
		gotIDs = append(gotIDs, task.Request.TaskID)
	}
	if fmt.Sprint(gotIDs) != fmt.Sprint(want) {
		t.Fatalf("挑出来的任务是 [%v],「列全部再筛」是 [%v]", gotIDs, want)
	}
	if len(got) != 3 {
		t.Fatalf("应挑出 3 条,实际 %d 条", len(got))
	}
}

// TestTheHealthProbeDoesNotReadTheWholeQueue /healthz 探测「存储还能不能查」时只取 1 条:此前把全部排队中的任务读出来
// 解码了一遍(注释还写着「不实际读数据」),队列 1 万条时每次健康检查约 55 毫秒。
func TestTheHealthProbeDoesNotReadTheWholeQueue(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "health.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	counting := &listCountingStore{TaskStore: s}
	r := lcRelay(counting, "mine")
	now := time.Now().UnixMilli()
	for i := 0; i < 5; i++ {
		task := proto.TaskRequest{TaskID: fmt.Sprintf("h-%d", i), Type: proto.TaskPowerShell, AgentID: "mine", Timeout: 30}
		if err := s.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("新建 %s: %v", task.TaskID, err)
		}
	}

	counting.lists.Store(0)
	rec := httptest.NewRecorder()
	r.handleHealthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if n := counting.lists.Load(); n != 0 {
		t.Fatalf("健康检查不该把全部排队中的任务读出来:ListTasksByStatus 被调了 %d 次", n)
	}
}
