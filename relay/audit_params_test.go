package main

// 第五轮第三十四批:审计查询 / 导出的参数契约(两个端点对 since / limit / offset / format / 过滤条件的处理)。
//
// 修前:控制台「全部」发的 since=0s 被算成「此刻以后」(注释写的是 0s=不限);since 写错时 /api/audit/query 悄悄不限时间、
// /api/audit/export 悄悄按 1 小时(export 自己注释里写的 7d 也是——Go 的 ParseDuration 不认 d);export 的 limit 用不查错的
// fmt.Sscanf(非正数只给 1 条、没有上限);export 忽略 event / agent_id 而控制台照传;format 写错悄悄按 json;
// query 的 limit > 500 / offset 非法悄悄用默认值;导出被 limit 截断没有任何标记。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// auditParamsRelay 起一个带审计日志的测试 Relay:5 条两小时前的记录(两种事件、两台 Agent 交替)+ 1 条刚刚的。
// 返回 Relay、地址和那 5 条旧记录的时间戳。
func auditParamsRelay(t *testing.T) (*Relay, string, int64) {
	t.Helper()
	old := time.Now().Add(-2 * time.Hour).UnixMilli()
	now := time.Now().UnixMilli()
	var seeds []AuditEntry
	for i := 0; i < 5; i++ {
		event := "task_submitted"
		if i%2 == 1 {
			event = "task_blocked"
		}
		seeds = append(seeds, AuditEntry{TS: old + int64(i), Event: event, AgentID: fmt.Sprintf("agent-%d", i%2)})
	}
	seeds = append(seeds, AuditEntry{TS: now, Event: "agent_online", AgentID: "agent-9"})
	a, _ := openTestAudit(t, seeds)
	r, srv := newTestRelay(t)
	t.Cleanup(srv.Close)
	r.audit = a
	return r, srv.URL, old
}

func auditGet(t *testing.T, url string) (int, http.Header, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(b)
}

// auditQuery 请求 /api/audit/query,返回状态码、total 和本页的事件(按返回顺序)。
func auditQuery(t *testing.T, base, q string) (int, int, []string, string) {
	t.Helper()
	code, _, body := auditGet(t, base+"/api/audit/query?"+q)
	if code != http.StatusOK {
		return code, 0, nil, body
	}
	var out struct {
		Entries []auditRecord `json:"entries"`
		Total   int           `json:"total"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("query 的应答不是 JSON(%v): %.200s", err, body)
	}
	var events []string
	for _, e := range out.Entries {
		events = append(events, e.Event)
	}
	return code, out.Total, events, body
}

// auditExportLines 请求 /api/audit/export(JSON Lines),返回状态码、应答头和每一行解析出来的记录。
func auditExportLines(t *testing.T, base, q string) (int, http.Header, []auditRecord, string) {
	t.Helper()
	code, h, body := auditGet(t, base+"/api/audit/export?"+q)
	if code != http.StatusOK {
		return code, h, nil, body
	}
	var recs []auditRecord
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if line == "" {
			continue
		}
		var rec auditRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("导出的第 %d 行不是 JSON(%v): %.200s", len(recs)+1, err, line)
		}
		recs = append(recs, rec)
	}
	return code, h, recs, body
}

// TestAuditQuerySinceZeroMeansNoBound:since=0s(控制台「全部」那个选项发的就是它)= 不限时间。
// 修前算成「此刻以后」,两小时前的 5 条一条都不返回。
func TestAuditQuerySinceZeroMeansNoBound(t *testing.T) {
	_, base, _ := auditParamsRelay(t)
	code, total, events, raw := auditQuery(t, base, "since=0s")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %.200s", code, raw)
	}
	if total != 6 || len(events) != 6 {
		t.Fatalf("since=0s 应返回全部 6 条(两小时前的 5 条 + 刚刚的 1 条),实际 total=%d 本页 %d 条: %v", total, len(events), events)
	}
	// 空的 since(不传)也是不限
	if code, total, _, raw := auditQuery(t, base, ""); code != 200 || total != 6 {
		t.Fatalf("不传 since 应返回 6 条,实际 status=%d total=%d: %.200s", code, total, raw)
	}
}

func TestAuditExportSinceZeroMeansNoBound(t *testing.T) {
	_, base, _ := auditParamsRelay(t)
	code, _, recs, raw := auditExportLines(t, base, "format=json&since=0s")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %.200s", code, raw)
	}
	if len(recs) != 6 {
		t.Fatalf("since=0s 应导出 6 条,实际 %d 条: %v", len(recs), eventsOf(recs))
	}
}

// TestAuditSinceDaysSuffix:7d 这样的写法两个端点都认(export 的注释一直写着 since=1h|24h|7d)。
func TestAuditSinceDaysSuffix(t *testing.T) {
	_, base, old := auditParamsRelay(t)
	code, _, recs, raw := auditExportLines(t, base, "format=json&since=7d")
	if code != http.StatusOK || len(recs) != 6 {
		t.Fatalf("export since=7d 应导出 6 条(含两小时前的),实际 status=%d %d 条: %v %.200s", code, len(recs), eventsOf(recs), raw)
	}
	code, total, _, raw := auditQuery(t, base, "since=7d")
	if code != http.StatusOK || total != 6 {
		t.Fatalf("query since=7d 应返回 6 条,实际 status=%d total=%d: %.200s", code, total, raw)
	}
	// 默认窗口照旧:export 不传 since 是最近 1 小时 → 只有刚刚那 1 条
	if code, _, recs, _ := auditExportLines(t, base, "format=json"); code != 200 || len(recs) != 1 {
		t.Fatalf("export 不传 since 应只有最近 1 小时的 1 条,实际 %d 条", len(recs))
	}
	_ = old
}

func eventsOf(recs []auditRecord) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, fmt.Sprintf("%s@%d", r.Event, r.TS))
	}
	return out
}

// TestAuditSinceInvalidIs400:since 写错两个端点都回 400、说明怎么写——不再一个悄悄不限时间、一个悄悄按 1 小时。
func TestAuditSinceInvalidIs400(t *testing.T) {
	_, base, _ := auditParamsRelay(t)
	for _, s := range []string{"7x", "abc", "-5h", "-1", "1e3", "24hh", "%20"} {
		code, _, _, raw := auditExportLines(t, base, "format=json&since="+s)
		if code != http.StatusBadRequest || !strings.Contains(raw, "since") {
			t.Errorf("export since=%q: 应 400 且说明 since,实际 %d: %.200s", s, code, raw)
		}
		code, _, _, raw = auditQuery(t, base, "since="+s)
		if code != http.StatusBadRequest || !strings.Contains(raw, "since") {
			t.Errorf("query since=%q: 应 400 且说明 since,实际 %d: %.200s", s, code, raw)
		}
	}
}

// TestAuditExportLimitValidation:limit 只认 1 ~ 20000 的整数。修前 0 / -1 / 1e9 都给 1 条,abc 悄悄用 1000,没有上限。
func TestAuditExportLimitValidation(t *testing.T) {
	_, base, _ := auditParamsRelay(t)
	for _, l := range []string{"0", "-1", "abc", "1e9", "20001", "99999999999999999999", "1.5"} {
		code, _, recs, raw := auditExportLines(t, base, "format=json&since=0s&limit="+l)
		if code != http.StatusBadRequest || !strings.Contains(raw, "limit") {
			t.Errorf("limit=%q: 应 400 且说明 limit,实际 %d(%d 条): %.200s", l, code, len(recs), raw)
		}
	}
	if code, _, recs, raw := auditExportLines(t, base, "format=json&since=0s&limit=20000"); code != 200 || len(recs) != 6 {
		t.Fatalf("limit=20000(上限)应 200 且 6 条,实际 %d(%d 条): %.200s", code, len(recs), raw)
	}
}

// TestAuditExportLimitAndTruncatedHeader:导出被 limit 截断时带 X-Audit-Truncated: 1,没截断不带。
// 修前截断了没有任何标记——SIEM 拿到一个「看着完整」的文件。
func TestAuditExportLimitAndTruncatedHeader(t *testing.T) {
	_, base, old := auditParamsRelay(t)
	code, h, recs, raw := auditExportLines(t, base, "format=json&since=0s&limit=2")
	if code != 200 || len(recs) != 2 {
		t.Fatalf("limit=2 应 200 且 2 条,实际 %d(%d 条): %.200s", code, len(recs), raw)
	}
	if got := h.Get("X-Audit-Truncated"); got != "1" {
		t.Fatalf("截断时应带 X-Audit-Truncated: 1,实际 %q", got)
	}
	// 导出是文件顺序(旧的在前):截断时留下的是最早的两条
	if recs[0].TS != old || recs[1].TS != old+1 {
		t.Fatalf("前两条应是文件里最早的两条,实际 %v", eventsOf(recs))
	}
	for _, q := range []string{"format=json&since=0s&limit=6", "format=json&since=0s", "format=cef&since=0s&limit=6", "format=syslog&since=0s&limit=6"} {
		code, h, raw := auditGet(t, base+"/api/audit/export?"+q)
		if code != 200 {
			t.Fatalf("%s: status = %d: %.200s", q, code, raw)
		}
		if got := h.Get("X-Audit-Truncated"); got != "" {
			t.Errorf("%s: 没截断不应带 X-Audit-Truncated,实际 %q", q, got)
		}
	}
	// 三种格式都带(cef、limit=2:给 2 行)
	code, h, raw = auditGet(t, base+"/api/audit/export?format=cef&since=0s&limit=2")
	if code != 200 || h.Get("X-Audit-Truncated") != "1" || cefLines(raw) != 2 {
		t.Fatalf("cef 截断也应带头、且只给 2 行,实际 status=%d header=%q 行数=%d", code, h.Get("X-Audit-Truncated"), cefLines(raw))
	}
	code, h, raw = auditGet(t, base+"/api/audit/export?format=syslog&since=0s&limit=2")
	if code != 200 || h.Get("X-Audit-Truncated") != "1" || cefLines(raw) != 2 {
		t.Fatalf("syslog 截断也应带头、且只给 2 行,实际 status=%d header=%q 行数=%d", code, h.Get("X-Audit-Truncated"), cefLines(raw))
	}
}

// cefLines 数 CEF / syslog 文本里的行数(每行一条记录)。
func cefLines(body string) int {
	n := 0
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// TestAuditExportFiltersByEventAndAgent:export 认 event(逗号分隔多值)和 agent_id——控制台的「导出」一直带着这两个参数,
// 修前被忽略:界面上筛了「被拦截」,导出的还是全部。
func TestAuditExportFiltersByEventAndAgent(t *testing.T) {
	_, base, _ := auditParamsRelay(t)
	cases := []struct {
		q    string
		want []string
	}{
		{"format=json&since=0s&event=task_blocked", []string{"task_blocked", "task_blocked"}},
		{"format=json&since=0s&event=task_blocked,agent_online", []string{"task_blocked", "task_blocked", "agent_online"}},
		{"format=json&since=0s&agent_id=agent-0", []string{"task_submitted", "task_submitted", "task_submitted"}},
		{"format=json&since=0s&event=task_blocked&agent_id=agent-1", []string{"task_blocked", "task_blocked"}},
		{"format=json&since=0s&event=nope", []string{}},
		{"format=json&since=0s&event=nope&limit=1", []string{}},
	}
	for _, c := range cases {
		code, h, recs, raw := auditExportLines(t, base, c.q)
		if code != 200 {
			t.Fatalf("%s: status = %d: %.200s", c.q, code, raw)
		}
		var got []string
		for _, r := range recs {
			got = append(got, r.Event)
		}
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: 事件 = %v,应为 %v", c.q, got, c.want)
		}
		if h.Get("X-Audit-Truncated") != "" {
			t.Errorf("%s: 没截断不应带 X-Audit-Truncated", c.q)
		}
	}
	// 过滤之后再算 limit:筛出来的不够 limit 时不带截断头
	code, h, recs, _ := auditExportLines(t, base, "format=json&since=0s&event=task_blocked&limit=2")
	if code != 200 || len(recs) != 2 || h.Get("X-Audit-Truncated") != "" {
		t.Fatalf("筛出来恰好 2 条、limit=2:应 2 条且不带截断头,实际 %d 条 header=%q", len(recs), h.Get("X-Audit-Truncated"))
	}
}

// TestAuditExportFormatValidation:format 只认 cef / syslog / json(不分大小写),写错回 400 而不是悄悄按 json。
func TestAuditExportFormatValidation(t *testing.T) {
	_, base, _ := auditParamsRelay(t)
	for _, f := range []string{"xml", "csv", "jsn", ""} {
		if f == "" {
			continue
		}
		code, _, raw := auditGet(t, base+"/api/audit/export?format="+f)
		if code != http.StatusBadRequest || !strings.Contains(raw, "format") {
			t.Errorf("format=%q: 应 400 且说明 format,实际 %d: %.200s", f, code, raw)
		}
	}
	code, h, body := auditGet(t, base+"/api/audit/export?format=CEF&since=0s&limit=1")
	if code != 200 || !strings.HasPrefix(body, "CEF:0|") || !strings.HasPrefix(h.Get("Content-Type"), "text/plain") {
		t.Fatalf("format=CEF(大写)应按 cef 导出,实际 status=%d ct=%s body=%.100s", code, h.Get("Content-Type"), body)
	}
	code, h, _ = auditGet(t, base+"/api/audit/export?format=json&since=0s&limit=1")
	if code != 200 || h.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("format=json 的 Content-Type 应是 application/x-ndjson,实际 %q", h.Get("Content-Type"))
	}
}

// TestAuditQueryPaginationValidation:query 的 limit 只认 1 ~ 500、offset 只认 ≥ 0 的整数,写错回 400。
// 修前 limit=501 悄悄按 50、limit=0 按默认、offset=-1 悄悄按 0。
func TestAuditQueryPaginationValidation(t *testing.T) {
	_, base, _ := auditParamsRelay(t)
	for _, l := range []string{"0", "-5", "501", "abc", "1.5"} {
		code, _, _, raw := auditQuery(t, base, "limit="+l)
		if code != http.StatusBadRequest || !strings.Contains(raw, "limit") {
			t.Errorf("limit=%q: 应 400 且说明 limit,实际 %d: %.200s", l, code, raw)
		}
	}
	for _, o := range []string{"-1", "abc", "1.5"} {
		code, _, _, raw := auditQuery(t, base, "offset="+o)
		if code != http.StatusBadRequest || !strings.Contains(raw, "offset") {
			t.Errorf("offset=%q: 应 400 且说明 offset,实际 %d: %.200s", o, code, raw)
		}
	}
	// 合法的边界照常:limit=500、offset 超过总数 → 空页
	if code, total, events, raw := auditQuery(t, base, "limit=500&offset=0"); code != 200 || total != 6 || len(events) != 6 {
		t.Fatalf("limit=500 应 200 / 6 条,实际 %d total=%d %d 条: %.200s", code, total, len(events), raw)
	}
	if code, total, events, raw := auditQuery(t, base, "offset=100"); code != 200 || total != 6 || len(events) != 0 {
		t.Fatalf("offset=100 应 200 / 空页(total 仍是 6),实际 %d total=%d %d 条: %.200s", code, total, len(events), raw)
	}
}
