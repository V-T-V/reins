package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// failingCreateStore 让指定 Agent 的任务建不出来(模拟落盘失败)。
type failingCreateStore struct {
	TaskStore
	failAgent string
}

func (d *failingCreateStore) CreateTask(t StoredTask) error {
	if t.Request.AgentID == d.failAgent {
		return errors.New("disk full")
	}
	return d.TaskStore.CreateTask(t)
}

// batchAuditAgents 审计里「批量下发」那几笔 task_submitted 各是哪台 Agent 的(审计是异步落盘:等 wanted 都出现才返回)。
func batchAuditAgents(t *testing.T, srv *httptest.Server, wanted ...string) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got []string
	for {
		got = nil
		q := isoRequest(t, srv, "GET", "/api/audit/query", isoAdmin, nil)
		entries, _ := q.body["entries"].([]any)
		for _, e := range entries {
			m, _ := e.(map[string]any)
			if m["event"] == "task_submitted" && m["detail"] == "batch:env=prod" {
				agent, _ := m["agent_id"].(string)
				got = append(got, agent)
			}
		}
		seen := strings.Join(got, ",")
		ok := true
		for _, w := range wanted {
			if !strings.Contains(seen, w) {
				ok = false
			}
		}
		if ok || time.Now().After(deadline) {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestSyncBatchTargetWhoseTaskCannotBeStoredIsNotDispatchedCountedOrAudited 同步批量端点里有目标落盘失败:
// 那个目标不投、不记「已提交」、审计里没有它的 task_submitted、store 里没有它的任务;别的目标照常。
//
// 第一版把落盘失败的目标 continue 掉了,但「已提交」计数在落盘之前就加了、审计也照记一笔——任务其实没建出来
// (审读自己的 diff 时发现的)。更早之前 SaveTask 的错误被整个丢掉,任务照样往下投。
func TestSyncBatchTargetWhoseTaskCannotBeStoredIsNotDispatchedCountedOrAudited(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	d := &failingCreateStore{TaskStore: r.store, failAgent: "globex-01"}
	r.store = d // 在 Agent 连入之前换上(处理 Agent 帧的 goroutine 读 r.store);收尾关的是原始 store
	isoRegister(t, r, srv)
	before := toInt64(metrics.Snapshot()["tasks_submitted"])

	res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks/batch", isoAdmin, map[string]any{
		"tag": "env=prod", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}}), http.StatusAccepted, "同步批量下发")

	targets := res.body["dispatched"].([]any)
	dispatched := make([]string, 0, len(targets))
	for _, v := range targets {
		dispatched = append(dispatched, v.(string))
	}
	sort.Strings(dispatched)
	if got := strings.Join(dispatched, ","); got != "acme-01,admin-01" {
		t.Fatalf("落盘失败的那台不该被投递,其余照常:应 acme-01,admin-01,实际 %s", got)
	}
	if got := toInt64(metrics.Snapshot()["tasks_submitted"]) - before; got != 2 {
		t.Fatalf("「已提交」应只记建出来的 2 条,实际 %d", got)
	}
	if audited := batchAuditAgents(t, srv, "acme-01", "admin-01"); strings.Contains(strings.Join(audited, ","), "globex-01") {
		t.Fatalf("审计里不该有落盘失败那台的 task_submitted,实际 %v", audited)
	}
	if tasks, _ := d.ListTasksQuery(taskstore.TaskQuery{AgentID: "globex-01"}); len(tasks) != 0 {
		t.Fatalf("store 里不该有 globex-01 的批量任务,实际 %d 条", len(tasks))
	}
}
