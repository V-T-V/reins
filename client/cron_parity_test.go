package client

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
)

// 第五轮第四十二批:Go SDK 的定时任务接口补齐(字段 / 启用 / 禁用 / 删除应答),以及 Add() 的请求体形状。
// 对着真 Relay 的那一条在 relay 包(relay/sdk_cron_parity_test.go);这里管请求发得对不对、应答解得对不对。

// TestSDKCronAddSendsOnlyTheRuleFields Add() 的请求体只带规则本身的字段。CronRule 现在有 enabled(应答里是普通 bool),
// 它进了请求体就是「显式 enabled:false」——Relay 会把规则建成禁用。请求体单独定义,不许带 id / enabled / 排程字段。
func TestSDKCronAddSendsOnlyTheRuleFields(t *testing.T) {
	var sent map[string]json.RawMessage
	srv := mockServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "cron-7", "cron_expr": "*/5 * * * *", "enabled": true, "created_at": 1700000000000, "next_run": 1700000060000})
	})
	defer srv.Close()

	rule, err := New(srv.URL, "").Cron().Add("agent-1", "*/5 * * * *", "powershell", json.RawMessage(`{"command":"Get-Date"}`), 30)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if rule == nil || rule.ID != "cron-7" || !rule.Enabled || rule.CreatedAt != 1700000000000 || rule.NextRun != 1700000060000 {
		t.Errorf("应答没解出来:%+v", rule)
	}
	for _, k := range []string{"id", "enabled", "created_at", "last_run", "next_run", "tenant", "tags"} {
		if _, has := sent[k]; has {
			t.Errorf("Add 的请求体不该带 %q(请求体 %s)", k, mustJSONText(t, sent))
		}
	}
	want := map[string]string{"cron_expr": `"*/5 * * * *"`, "task_type": `"powershell"`, "agent_id": `"agent-1"`, "payload": `{"command":"Get-Date"}`, "timeout": "30"}
	for k, v := range want {
		if string(sent[k]) != v {
			t.Errorf("请求体 %s = %s,期望 %s", k, sent[k], v)
		}
	}
}

// TestSDKCronAddDisabledSendsEnabledFalse AddDisabled 显式带 enabled:false;Disable / Enable 打到各自的端点、规则 ID 转义进路径。
func TestSDKCronAddDisabledSendsEnabledFalse(t *testing.T) {
	type hit struct {
		method, path string
		body         map[string]json.RawMessage
	}
	var mu sync.Mutex
	var hits []hit
	record := func(h hit) { mu.Lock(); hits = append(hits, h); mu.Unlock() }
	snapshot := func() []hit { mu.Lock(); defer mu.Unlock(); return append([]hit(nil), hits...) }
	srv := mockServer(t, func(w http.ResponseWriter, r *http.Request) {
		h := hit{method: r.Method, path: r.URL.EscapedPath()}
		if r.Method == "POST" {
			_ = json.NewDecoder(r.Body).Decode(&h.body)
		}
		record(h)
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/crons":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cron-off", "enabled": false, "created_at": 1})
		case r.Method == "POST" && r.URL.Path == "/api/crons/r/1/enable":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "r/1", "enabled": true})
		case r.Method == "POST" && r.URL.Path == "/api/crons/r/1/disable":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "r/1", "enabled": false})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"规则不存在"}`))
		}
	})
	defer srv.Close()
	c := New(srv.URL, "").Cron()

	off, err := c.AddDisabled("agent-1", "@daily", "powershell", nil, 0)
	if err != nil {
		t.Fatalf("AddDisabled: %v", err)
	}
	if off == nil || off.Enabled {
		t.Errorf("AddDisabled 的应答应是禁用的,得到 %+v", off)
	}
	if got := snapshot(); len(got) != 1 || got[0].path != "/api/crons" || string(got[0].body["enabled"]) != "false" {
		t.Errorf("AddDisabled 应 POST /api/crons 且带 enabled:false,实际 %+v", got)
	}
	mu.Lock()
	hits = nil
	mu.Unlock()
	if err := c.Disable("r/1"); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if err := c.Enable("r/1"); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if got := snapshot(); len(got) != 2 || got[0].method != "POST" || got[0].path != "/api/crons/r%2F1/disable" || got[1].path != "/api/crons/r%2F1/enable" {
		t.Errorf("Disable / Enable 应各打一次对应的端点(规则 ID 转义进路径),实际 %+v", got)
	}
	// 不存在的规则:错误里带 Relay 的原因
	if err := c.Enable("nope"); err == nil {
		t.Errorf("启用不存在的规则应报错")
	}
}

// TestSDKCronDeleteWithResultReturnsCancelledCount 删除的应答里有「一并作废了几条排队任务」;Delete() 只要错误,行为不变。
// 规则 ID 带斜杠:两种删除都得把它转义进路径(规则 ID 允许的字符里没有斜杠,可 SDK 不替调用方担保这一点)。
func TestSDKCronDeleteWithResultReturnsCancelledCount(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := mockServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.EscapedPath())
		mu.Unlock()
		if r.Method == "DELETE" && r.URL.Path == "/api/crons/cron/3" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cron/3", "deleted": true, "cancelled_pending": 3})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"规则不存在"}`))
	})
	defer srv.Close()
	c := New(srv.URL, "").Cron()
	res, err := c.DeleteWithResult("cron/3")
	if err != nil {
		t.Fatalf("DeleteWithResult: %v", err)
	}
	if res == nil || res.ID != "cron/3" || !res.Deleted || res.CancelledPending != 3 {
		t.Errorf("应答没解出来:%+v", res)
	}
	if err := c.Delete("cron/3"); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if _, err := c.DeleteWithResult("nope"); err == nil {
		t.Errorf("删不存在的规则应报错")
	}
	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	if len(got) != 3 || got[0] != "DELETE /api/crons/cron%2F3" || got[1] != "DELETE /api/crons/cron%2F3" || got[2] != "DELETE /api/crons/nope" {
		t.Errorf("三次删除都应打到 DELETE /api/crons/{id}(规则 ID 转义进路径),实际 %v", got)
	}
}

// mustJSONText 把抓到的请求体编成一行 JSON(断言信息用)。
func mustJSONText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}
