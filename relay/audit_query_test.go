package main

// /api/audit/query 端点测试(过滤/分页/排序/未启用 503/坏行容错)。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// openTestAudit 打开临时审计日志并写入 seed 记录(同步落盘)。
func openTestAudit(t *testing.T, entries []AuditEntry) (*AuditLog, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.log")
	a, err := OpenAuditLog(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		a.Log(e)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	// 重新打开(读路径用);Close 后再 Open 保证 writeLoop 排空完成
	a2, err := OpenAuditLog(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a2.Close() })
	return a2, path
}

func TestAuditQueryFilterAndPaging(t *testing.T) {
	now := time.Now().UnixMilli()
	var seeds []AuditEntry
	for i := 0; i < 5; i++ {
		seeds = append(seeds, AuditEntry{
			TS:      now - int64(i)*1000,
			Event:   "task_submitted",
			AgentID: fmt.Sprintf("agent-%d", i%2),
		})
	}
	seeds = append(seeds, AuditEntry{TS: now - 5000, Event: "agent_online", AgentID: "agent-0"})
	a, _ := openTestAudit(t, seeds)

	r, srv := newTestRelay(t)
	defer srv.Close()
	r.audit = a

	// 1) 无过滤:total=6,新的在前(第一条 ts 最大)
	resp, err := http.Get(srv.URL + "/api/audit/query")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var out struct {
		Entries []auditRecord `json:"entries"`
		Count   int           `json:"count"`
		Total   int           `json:"total"`
		Offset  int           `json:"offset"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.Total != 6 || out.Count != 6 {
		t.Errorf("total=%d count=%d, 期望 6/6", out.Total, out.Count)
	}
	// 新的在前:第一条应是 ts 最大的那条,最后一条是最早的那条,中间不许倒挂。
	// (以前这条断言包在「第一条不是 agent-0 且 ts 不是 now」的条件里——永远不成立;排序反了只有后面
	// 分页那一段的断言拦着。)
	if len(out.Entries) != 6 {
		t.Fatalf("entries=%d, 期望 6", len(out.Entries))
	}
	if out.Entries[0].TS != now {
		t.Errorf("首条 ts=%d, 期望最新 ts=%d", out.Entries[0].TS, now)
	}
	if last := out.Entries[5]; last.TS != now-5000 || last.Event != "agent_online" {
		t.Errorf("末条应是最早的那条(agent_online,ts=%d),实际 event=%s ts=%d", now-5000, last.Event, last.TS)
	}
	for i := 1; i < len(out.Entries); i++ {
		if out.Entries[i].TS > out.Entries[i-1].TS {
			t.Errorf("第 %d 条 ts=%d 比前一条(ts=%d)新:不是「新的在前」", i, out.Entries[i].TS, out.Entries[i-1].TS)
		}
	}

	// 2) event 过滤 + agent 过滤
	resp2, err := http.Get(srv.URL + "/api/audit/query?event=task_submitted&agent_id=agent-1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var out2 struct {
		Entries []auditRecord `json:"entries"`
		Total   int           `json:"total"`
	}
	json.NewDecoder(resp2.Body).Decode(&out2)
	// i%2==1 → agent-1: i=1,3 → 2 条
	if out2.Total != 2 {
		t.Errorf("event+agent 过滤 total=%d, 期望 2", out2.Total)
	}
	for _, e := range out2.Entries {
		if e.Event != "task_submitted" || e.AgentID != "agent-1" {
			t.Errorf("过滤泄漏: %+v", e)
		}
	}

	// 3) 分页:limit=2 offset=2 → 第 3、4 新的
	resp3, err := http.Get(srv.URL + "/api/audit/query?limit=2&offset=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	var out3 struct {
		Entries []auditRecord `json:"entries"`
		Count   int           `json:"count"`
		Total   int           `json:"total"`
	}
	json.NewDecoder(resp3.Body).Decode(&out3)
	if out3.Count != 2 || out3.Total != 6 {
		t.Errorf("分页 count=%d total=%d, 期望 2/6", out3.Count, out3.Total)
	}
	if len(out3.Entries) == 2 && out3.Entries[0].TS < out3.Entries[1].TS {
		t.Errorf("页内排序错误: 应新的在前")
	}

	// 4) since 过滤:下界写成绝对毫秒时间戳(接口支持),只看 now-2.5s 之后的(覆盖 ts=now, now-1000, now-2000)。
	// 不拿「2.5s」这种相对值当精确断言:相对值由处理器按当时的墙钟换算——用例跑得慢(种子与查询之间
	// 超过 0.5s)会少,系统时钟往回跳会多(门禁上撞到过一次:期望 3 实得 5)。
	// 相对写法单独用「1h」验一次(6 条全在 1 小时内,墙钟差几秒也不影响)。
	resp4, err := http.Get(srv.URL + "/api/audit/query?since=" + fmt.Sprint(now-2500))
	if err != nil {
		t.Fatal(err)
	}
	defer resp4.Body.Close()
	var out4 struct {
		Total int `json:"total"`
	}
	json.NewDecoder(resp4.Body).Decode(&out4)
	if out4.Total != 3 {
		t.Errorf("since=now-2.5s total=%d, 期望 3", out4.Total)
	}
	resp4b, err := http.Get(srv.URL + "/api/audit/query?since=1h")
	if err != nil {
		t.Fatal(err)
	}
	defer resp4b.Body.Close()
	var out4b struct {
		Total int `json:"total"`
	}
	json.NewDecoder(resp4b.Body).Decode(&out4b)
	if out4b.Total != 6 {
		t.Errorf("since=1h total=%d, 期望 6", out4b.Total)
	}

	// 5) hash chain 字段透出(防篡改可验证性)
	if len(out3.Entries) > 0 && (out3.Entries[0].ThisHash == "" || out3.Entries[0].PrevHash == "") {
		t.Errorf("审计查询应透出 hash chain 字段: %+v", out3.Entries[0])
	}
}

func TestAuditQueryDisabled(t *testing.T) {
	_, srv := newTestRelay(t) // audit=nil
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/audit/query")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Errorf("审计未启用 status = %d, 期望 503", resp.StatusCode)
	}
}

func TestFilterAuditEntriesUnit(t *testing.T) {
	now := time.Now().UnixMilli()
	entries := []auditRecord{
		{AuditEntry: AuditEntry{TS: now - 1000, Event: "task_submitted", AgentID: "a"}},
		{AuditEntry: AuditEntry{TS: now - 2000, Event: "task_failed", AgentID: "b"}},
		{AuditEntry: AuditEntry{TS: now - 3000, Event: "agent_online", AgentID: "a"}},
	}
	// 多值 event
	got, _ := filterAuditEntries(entries, auditQueryFilter{Events: []string{"task_submitted", "task_failed"}})
	if len(got) != 2 {
		t.Errorf("多值 event 过滤 = %d, 期望 2", len(got))
	}
	// since
	got, _ = filterAuditEntries(entries, auditQueryFilter{SinceMs: now - 1500})
	if len(got) != 1 {
		t.Errorf("since 过滤 = %d, 期望 1", len(got))
	}
	// 空过滤=全过
	got, _ = filterAuditEntries(entries, auditQueryFilter{})
	if len(got) != 3 {
		t.Errorf("空过滤 = %d, 期望 3", len(got))
	}
	// readAuditFile: 文件不存在= nil(不 panic)
	if got := readAuditFile(filepath.Join(t.TempDir(), "nope.log")); got != nil {
		t.Errorf("文件不存在应返回 nil")
	}
}

// TestQueryAuditFileEquivalence queryAuditFile(单遍扫描)与
// readAuditFile+filterAuditEntries(两步)逐位等价——含 JSON 非安全值的回退路径
// (性能轮 2026-11-14:预筛只对 JSON 安全串生效,含转义字符的过滤值必须走全量解析)。
func TestQueryAuditFileEquivalence(t *testing.T) {
	now := time.Now().UnixMilli()
	seeds := []AuditEntry{
		{TS: now - 1000, Event: "task_submitted", AgentID: "agent-1", TaskID: "t-1"},
		{TS: now - 2000, Event: "task_result", AgentID: "agent-2", TaskID: "t-1"},
		{TS: now - 3000, Event: "task_submitted", AgentID: "agent-1", TaskID: "t-2"},
		{TS: now - 4000, Event: `ev"quote\`, AgentID: `ag"quote\`}, // JSON 转义值(非安全串)
	}
	_, path := openTestAudit(t, seeds)
	parsed := readAuditFile(path)
	if len(parsed) != 4 {
		t.Fatalf("seed 落盘数=%d, 期望 4", len(parsed))
	}

	filters := []auditQueryFilter{
		{},
		{Events: []string{"task_submitted"}},
		{AgentID: "agent-1"},
		{Events: []string{"task_result", "task_submitted"}, AgentID: "agent-2"},
		{SinceMs: now - 2500},
		{SinceMs: now - 2500, Events: []string{"task_submitted"}, AgentID: "agent-1"},
		{Events: []string{`ev"quote\`}},                   // 非安全 event:预筛回退
		{AgentID: `ag"quote\`},                            // 非安全 agent:预筛回退
		{Events: []string{"task_submitted", `ev"quote\`}}, // 混合:部分 needle
	}
	for i, f := range filters {
		want, wantTrunc := filterAuditEntries(readAuditFile(path), f)
		got, gotTrunc := queryAuditFile(path, f)
		if len(got) != len(want) || gotTrunc != wantTrunc {
			t.Fatalf("filter#%d: 单遍=%d(截断=%v) 两步=%d(截断=%v), 期望等价", i, len(got), gotTrunc, len(want), wantTrunc)
		}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("filter#%d 第 %d 条不等: 单遍=%+v 两步=%+v", i, j, got[j], want[j])
			}
		}
	}

	// 文件不存在:与两步路径一致返回空(不 panic)
	if got, _ := queryAuditFile(filepath.Join(t.TempDir(), "nope.log"), auditQueryFilter{}); got != nil {
		t.Errorf("文件不存在应返回 nil")
	}
}

// TestQueryAuditFileCapTruncation 截断语义:匹配数超过 auditQueryCap 时只留**最新**的 auditQueryCap 条
// (文件顺序返回,旧的在前)并报截断——此前留的是最早的那些,最新的记录翻不到(第五轮第三十五批)。
// 两条路径(单遍扫描 / 两步)逐位等价;恰好等于上限不算截断。
func TestQueryAuditFileCapTruncation(t *testing.T) {
	// 直接构造超量行文件(绕过 AuditLog,精确控制行数):TS = 序号,越靠后越新
	var buf []byte
	for i := 0; i < auditQueryCap+50; i++ {
		rec := auditRecord{AuditEntry: AuditEntry{TS: int64(i), Event: "e"}}
		b, _ := json.Marshal(rec)
		buf = append(buf, b...)
		buf = append(buf, '\n')
	}
	path := filepath.Join(t.TempDir(), "cap.jsonl")
	if err := os.WriteFile(path, buf, 0600); err != nil {
		t.Fatal(err)
	}
	got, truncated := queryAuditFile(path, auditQueryFilter{})
	if len(got) != auditQueryCap || !truncated {
		t.Fatalf("单遍:截断=%d(期望 %d) truncated=%v(期望 true)", len(got), auditQueryCap, truncated)
	}
	if got[0].TS != 50 || got[len(got)-1].TS != auditQueryCap+49 {
		t.Fatalf("单遍:留下的应是序号 50 … %d(最新的 %d 条),实际 %d … %d", auditQueryCap+49, auditQueryCap, got[0].TS, got[len(got)-1].TS)
	}
	want, wantTrunc := filterAuditEntries(readAuditFile(path), auditQueryFilter{})
	if len(want) != len(got) || wantTrunc != truncated {
		t.Fatalf("两步:截断=%d truncated=%v,与单遍(%d / %v)不等价", len(want), wantTrunc, len(got), truncated)
	}
	for j := range want {
		if got[j] != want[j] {
			t.Fatalf("第 %d 条不等: 单遍=%+v 两步=%+v", j, got[j], want[j])
		}
	}
	// 恰好等于上限:不算截断
	exact := entriesWithTS(0, auditQueryCap)
	if got, truncated := filterAuditEntries(exact, auditQueryFilter{}); len(got) != auditQueryCap || truncated {
		t.Fatalf("恰好 %d 条应不截断,实际 %d 条 truncated=%v", auditQueryCap, len(got), truncated)
	}
	if got, truncated := filterAuditEntries(exact, auditQueryFilter{AgentID: "nope"}); len(got) != 0 || truncated || got == nil {
		t.Fatalf("一条都不匹配应是空的且不截断,实际 %d 条 truncated=%v nil=%v", len(got), truncated, got == nil)
	}
}

// entriesWithTS 造 n 条、TS = start 起递增的记录。
func entriesWithTS(start, n int) []auditRecord {
	out := make([]auditRecord, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, auditRecord{AuditEntry: AuditEntry{TS: int64(start + i), Event: "e"}})
	}
	return out
}
