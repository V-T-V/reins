package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/V-T-V/reins/client"
)

// 第五轮第四十二批:MCP 服务器补上定时规则的启用 / 禁用(REST 与 CLI 在第四十批有了,MCP 这头一直只有 list / add / delete),
// 删除的应答把「一并作废了几条排队任务」交给模型。

// b42CronRelay 记录请求的假 Relay:定时规则相关路径都应答,别的回 404。
func b42CronRelay(t *testing.T, cancelled int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.EscapedPath())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/crons/") && strings.HasSuffix(r.URL.Path, "/enable"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/crons/"), "/enable"), "enabled": true})
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/crons/") && strings.HasSuffix(r.URL.Path, "/disable"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/crons/"), "/disable"), "enabled": false})
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/api/crons/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cron-1", "deleted": true, "cancelled_pending": cancelled})
		case r.Method == "GET" && r.URL.Path == "/api/crons":
			_ = json.NewEncoder(w).Encode(map[string]any{"crons": []map[string]any{{"id": "cron-1", "cron_expr": "@every 1h", "enabled": false, "created_at": int64(1700000000000), "last_run": int64(0), "next_run": int64(0)}}, "count": 1})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"规则不存在"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), hits...)
	}
}

// b42ToolText 取工具应答里的那段文本。
func b42ToolText(t *testing.T, m, content map[string]any) string {
	t.Helper()
	if m["isError"] == true {
		t.Fatalf("不该 isError:%v", content["text"])
	}
	s, _ := content["text"].(string)
	return s
}

// TestMCPCronEnableAndDisableToolsAreListed 工具清单里有 reins_cron_enable / reins_cron_disable(修前只有 list / add / delete)。
func TestMCPCronEnableAndDisableToolsAreListed(t *testing.T) {
	resp := call(t, client.New("http://127.0.0.1:1", ""), "tools/list", map[string]any{}, "2")
	m, _ := resp.Result.(map[string]any)
	tools, _ := m["tools"].([]map[string]any)
	if len(tools) < 16 {
		t.Fatalf("工具数 = %d,期望 >=16", len(tools))
	}
	names := map[string]bool{}
	for _, tl := range tools {
		name, _ := tl["name"].(string)
		names[name] = true
	}
	for _, want := range []string{"reins_cron_list", "reins_cron_add", "reins_cron_delete", "reins_cron_enable", "reins_cron_disable"} {
		if !names[want] {
			t.Errorf("缺定时任务工具 %s(清单 %v)", want, names)
		}
	}
}

// TestMCPCronEnableAndDisableHitTheRightEndpoints 启用 / 禁用各打一次对应的端点,应答告诉模型规则现在的状态。
func TestMCPCronEnableAndDisableHitTheRightEndpoints(t *testing.T) {
	srv, hits := b42CronRelay(t, 0)
	c := client.New(srv.URL, "")

	m, content := toolsCall(t, c, "reins_cron_enable", map[string]any{"rule_id": "cron-1"})
	text := b42ToolText(t, m, content)
	var out struct {
		RuleID  string `json:"rule_id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.RuleID != "cron-1" || !out.Enabled {
		t.Errorf("reins_cron_enable 的应答应是 {rule_id: cron-1, enabled: true},得到 %q", text)
	}
	m, content = toolsCall(t, c, "reins_cron_disable", map[string]any{"rule_id": "cron-1"})
	text = b42ToolText(t, m, content)
	out.Enabled = true
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.RuleID != "cron-1" || out.Enabled {
		t.Errorf("reins_cron_disable 的应答应是 {rule_id: cron-1, enabled: false},得到 %q", text)
	}
	if got := hits(); len(got) != 2 || got[0] != "POST /api/crons/cron-1/enable" || got[1] != "POST /api/crons/cron-1/disable" {
		t.Errorf("应各打一次 /enable 与 /disable,实际 %v", got)
	}
}

// TestMCPCronToolsRefuseMissingRuleIDLocally 规则 ID 缺了 / 是空白:本地拦下(isError 点名 rule_id),一个请求都不发给 Relay。
func TestMCPCronToolsRefuseMissingRuleIDLocally(t *testing.T) {
	srv, hits := b42CronRelay(t, 0)
	c := client.New(srv.URL, "")
	for _, tool := range []string{"reins_cron_enable", "reins_cron_disable", "reins_cron_delete"} {
		for _, args := range []map[string]any{{}, {"rule_id": ""}, {"rule_id": "  "}} {
			m, content := toolsCall(t, c, tool, args)
			if m["isError"] != true || !strings.Contains(content["text"].(string), "rule_id") {
				t.Errorf("%s %v:应 isError 且点名 rule_id,实际 isError=%v text=%v", tool, args, m["isError"], content["text"])
			}
		}
	}
	if n := len(hits()); n != 0 {
		t.Errorf("参数不对就不该发任何请求,实际发了 %d 个:%v", n, hits())
	}
}

// TestMCPCronDeleteTellsTheModelHowManyQueuedTasksWereCancelled 删除规则时,它攒下的排队任务一并作废——条数要交给模型
// (修前只回一个 "ok")。
func TestMCPCronDeleteTellsTheModelHowManyQueuedTasksWereCancelled(t *testing.T) {
	srv, _ := b42CronRelay(t, 3)
	m, content := toolsCall(t, client.New(srv.URL, ""), "reins_cron_delete", map[string]any{"rule_id": "cron-1"})
	text := b42ToolText(t, m, content)
	var out struct {
		ID               string `json:"id"`
		Deleted          bool   `json:"deleted"`
		CancelledPending int    `json:"cancelled_pending"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.ID != "cron-1" || !out.Deleted || out.CancelledPending != 3 {
		t.Errorf("reins_cron_delete 的应答应带 deleted 与 cancelled_pending(3),得到 %q", text)
	}
}

// TestMCPCronListShowsScheduleState 列表里的规则带 enabled / next_run(模型据此知道一条规则现在是停着还是在跑)。
func TestMCPCronListShowsScheduleState(t *testing.T) {
	srv, _ := b42CronRelay(t, 0)
	m, content := toolsCall(t, client.New(srv.URL, ""), "reins_cron_list", map[string]any{})
	text := b42ToolText(t, m, content)
	var out []map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil || len(out) != 1 {
		t.Fatalf("reins_cron_list 的应答应是一条规则的数组,得到 %q", text)
	}
	if out[0]["enabled"] != false || out[0]["created_at"] != float64(1700000000000) || out[0]["next_run"] != float64(0) || out[0]["last_run"] != float64(0) {
		t.Errorf("规则应带 enabled / created_at / last_run / next_run,得到 %v", out[0])
	}
}
