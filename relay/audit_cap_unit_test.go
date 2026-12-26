package main

// 第五轮第三十五批:审计查询上限的函数级用例(两条扫描路径在截断带上的语义;和修复一起加,在修前代码上编译不过——
// 修前的证据是端点级用例 audit_cap_test.go + 真机对照 + 「改回去」的变异体)。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

const auditCapBase = 1_000_000

// auditCapCorpus 造 n 条记录并写成审计文件(旧的在前):租户 acme / globex 按 i%3 交替、事件 ev-a / ev-b 按 i%3、
// Agent 按 i%2 交替——每个过滤条件的匹配数都不一样,有的超过上限、有的不超过。
func auditCapCorpus(t *testing.T, n int) ([]auditRecord, string) {
	t.Helper()
	entries := make([]auditRecord, 0, n)
	var buf []byte
	for i := 0; i < n; i++ {
		rec := auditRecord{AuditEntry: AuditEntry{TS: auditCapBase + int64(i), TaskID: fmt.Sprintf("t-%d", i)}}
		if i%3 == 0 {
			rec.Event, rec.Tenant = "ev-b", "globex"
		} else {
			rec.Event, rec.Tenant = "ev-a", "acme"
		}
		rec.AgentID = fmt.Sprintf("agent-%d", i%2+1)
		entries = append(entries, rec)
		b, _ := json.Marshal(rec)
		buf = append(buf, b...)
		buf = append(buf, '\n')
	}
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, buf, 0600); err != nil {
		t.Fatal(err)
	}
	return entries, path
}

// auditCapMatch 过滤条件的参照实现(照着写一遍,不调用产品代码)。
func auditCapMatch(e auditRecord, f auditQueryFilter) bool {
	if f.SinceMs != 0 && e.TS < f.SinceMs {
		return false
	}
	if len(f.Events) > 0 && !containsString(f.Events, e.Event) {
		return false
	}
	if f.AgentID != "" && e.AgentID != f.AgentID {
		return false
	}
	if f.Tenant != "" && e.Tenant != f.Tenant {
		return false
	}
	return true
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// TestAuditCapJudgedAfterFilter:截断看的是「过滤之后」的匹配数;留下的窗口是匹配里最新的 auditQueryCap 条
// (文件顺序返回,旧的在前);两条路径(单遍扫描 queryAuditFile / 两步 filterAuditEntries)逐位等价。
func TestAuditCapJudgedAfterFilter(t *testing.T) {
	n := 2*auditQueryCap + 60
	entries, path := auditCapCorpus(t, n)
	filters := []auditQueryFilter{
		{},                   // 全部:n 条,超过上限
		{Tenant: "acme"},     // 2/3:超过上限
		{AgentID: "agent-2"}, // 一半:超过上限
		{Tenant: "globex"},   // 1/3:不超过
		{Events: []string{"ev-b"}, Tenant: "globex"},      // 同 1/3(事件与租户同相):不超过
		{SinceMs: auditCapBase + int64(auditQueryCap+61)}, // 时间下界之后恰好 19999 条:不超过
		{Tenant: "acme", AgentID: "agent-1"},              // 1/3:不超过
		{Events: []string{"ev-b"}, Tenant: "acme"},        // 事件与租户互斥:0 条
	}
	for i, f := range filters {
		var all []auditRecord
		for _, e := range entries {
			if auditCapMatch(e, f) {
				all = append(all, e)
			}
		}
		wantTrunc := len(all) > auditQueryCap
		want := all
		if wantTrunc {
			want = all[len(all)-auditQueryCap:]
		}
		gotFile, truncFile := queryAuditFile(path, f)
		gotPure, truncPure := filterAuditEntries(entries, f)
		if truncFile != wantTrunc || truncPure != wantTrunc {
			t.Errorf("filter#%d: 截断标记 单遍=%v 两步=%v,期望 %v(匹配 %d 条)", i, truncFile, truncPure, wantTrunc, len(all))
		}
		if len(gotFile) != len(want) || len(gotPure) != len(want) {
			t.Fatalf("filter#%d: 条数 单遍=%d 两步=%d,期望 %d", i, len(gotFile), len(gotPure), len(want))
		}
		for j := range want {
			if gotFile[j] != want[j] || gotPure[j] != want[j] {
				t.Fatalf("filter#%d 第 %d 条不等: 单遍=%+v 两步=%+v 期望=%+v", i, j, gotFile[j], gotPure[j], want[j])
			}
		}
	}
	// 具体钉一组:不过滤时留下的窗口是序号 cap+60 … 2·cap+59(最新的 auditQueryCap 条)
	got, truncated := queryAuditFile(path, auditQueryFilter{})
	if !truncated || got[0].TaskID != fmt.Sprintf("t-%d", auditQueryCap+60) || got[len(got)-1].TaskID != fmt.Sprintf("t-%d", n-1) {
		t.Fatalf("不过滤:应截断且窗口是序号 %d … %d,实际 truncated=%v 窗口 %s … %s", auditQueryCap+60, n-1, truncated, got[0].TaskID, got[len(got)-1].TaskID)
	}
	// 文件不存在:空、不截断
	if got, truncated := queryAuditFile(filepath.Join(t.TempDir(), "nope.log"), auditQueryFilter{}); got != nil || truncated {
		t.Fatalf("文件不存在应是 nil 且不截断,实际 %v / %v", got != nil, truncated)
	}
	// 空切片:空、不截断
	if got, truncated := filterAuditEntries(nil, auditQueryFilter{}); got == nil || len(got) != 0 || truncated {
		t.Fatalf("空输入应是空的且不截断,实际 nil=%v len=%d truncated=%v", got == nil, len(got), truncated)
	}
}
