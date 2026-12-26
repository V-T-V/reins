package main

// 第五轮第三十五批:审计查询的 20000 条上限。
//
// 修前:匹配的记录超过 auditQueryCap(20000)时,扫描到第 20000 条匹配就停——留下的是文件里最早的 20000 条
// (审计文件是旧的在前),再按新的在前排序分页。也就是窗口里的记录一超过 20000 条,最新的那些永远翻不到:
// 控制台「审计日志」页第一页显示的是那 20000 条里最新的,应答里 total 就写 20000,没有任何「被截断」的标记。
// 「全部」(since=0s)是第三十四批才修好的,修好之后累计超过 20000 条的部署选「全部」就会撞上这一条。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// auditCapRelay 造一个审计文件:auditQueryCap+over 条、时间戳递增(文件顺序 = 旧的在前,与真实审计文件一致),
// TaskID = "t-<序号>"(序号越大越新),两台 Agent 交替;绕过 AuditLog 的异步写入直接写文件。返回测试 Relay 与地址。
func auditCapRelay(t *testing.T, over int) (*Relay, string) {
	t.Helper()
	n := auditQueryCap + over
	var buf []byte
	for i := 0; i < n; i++ {
		rec := auditRecord{AuditEntry: AuditEntry{
			TS: 1_700_000_000_000 + int64(i), Event: "task_submitted",
			AgentID: fmt.Sprintf("agent-%d", i%2), TaskID: fmt.Sprintf("t-%d", i),
		}}
		b, _ := json.Marshal(rec)
		buf = append(buf, b...)
		buf = append(buf, '\n')
	}
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, buf, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := OpenAuditLog(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	r, srv := newTestRelay(t)
	t.Cleanup(srv.Close)
	r.audit = a
	return r, srv.URL
}

type auditCapPage struct {
	Entries   []auditRecord `json:"entries"`
	Total     int           `json:"total"`
	Truncated bool          `json:"truncated"`
}

func auditCapQuery(t *testing.T, base, q string) (int, auditCapPage, string) {
	t.Helper()
	var page auditCapPage
	code, _, raw := auditGet(t, base+"/api/audit/query?"+q)
	if code != http.StatusOK {
		return code, page, raw
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatalf("query 的应答不是 JSON(%v): %.200s", err, raw)
	}
	return code, page, raw
}

func taskIDs(p auditCapPage) []string {
	out := make([]string, 0, len(p.Entries))
	for _, e := range p.Entries {
		out = append(out, e.TaskID)
	}
	return out
}

// wantIDs 期望的第一页:序号从 from 起、新的在前、共 n 条。
func wantIDs(from, n int) string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf("t-%d", from-i))
	}
	return strings.Join(out, ",")
}

// TestAuditQueryOverCapShowsNewest:匹配的记录超过上限时,第一页必须是最新的那些——
// 修前第一页是最早那 20000 条里最新的 5 条(t-19999 … t-19995),真正的最新记录翻不到。
// 可翻的范围 = 最新的 auditQueryCap 条(序号 50 … 20049);offset ≥ 上限是空页。
func TestAuditQueryOverCapShowsNewest(t *testing.T) {
	_, base := auditCapRelay(t, 50)
	code, page, raw := auditCapQuery(t, base, "limit=5&offset=0")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %.200s", code, raw)
	}
	want := wantIDs(auditQueryCap+49, 5)
	if got := strings.Join(taskIDs(page), ","); got != want {
		t.Fatalf("超过上限时第一页应是最新的 5 条 %s,实际 %s", want, got)
	}
	// 翻到可翻范围的尽头,再往后才是空:可翻的是最新的 auditQueryCap 条(序号 50 … 20049),
	// 最后一页(offset = 上限 - 5)是最早的 5 条:序号 54 … 50
	code, page, raw = auditCapQuery(t, base, fmt.Sprintf("limit=5&offset=%d", auditQueryCap-5))
	if code != http.StatusOK || strings.Join(taskIDs(page), ",") != wantIDs(54, 5) {
		t.Fatalf("可翻范围的最后一页应是序号 54 … 50,实际 status=%d %v: %.200s", code, taskIDs(page), raw)
	}
	code, page, raw = auditCapQuery(t, base, fmt.Sprintf("offset=%d", auditQueryCap))
	if code != http.StatusOK || len(page.Entries) != 0 {
		t.Fatalf("offset = 上限 应是空页,实际 status=%d %d 条: %.200s", code, len(page.Entries), raw)
	}
}

// TestAuditQueryOverCapFlagsTruncation:超过上限时要带 truncated = true(total 只是下限 = 上限);没超过时不带。
func TestAuditQueryOverCapFlagsTruncation(t *testing.T) {
	_, base := auditCapRelay(t, 50)
	code, page, raw := auditCapQuery(t, base, "limit=5")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %.200s", code, raw)
	}
	if !page.Truncated || page.Total != auditQueryCap {
		t.Fatalf("匹配 %d 条(超过上限)应 truncated=true 且 total 是下限 %d,实际 truncated=%v total=%d", auditQueryCap+50, auditQueryCap, page.Truncated, page.Total)
	}
	// 过滤之后不够上限:不截断,total 是实数(两台交替:agent-1 占一半)
	_, page, raw = auditCapQuery(t, base, "limit=5&agent_id=agent-1")
	half := (auditQueryCap + 50) / 2
	if page.Truncated || page.Total != half {
		t.Fatalf("按 agent-1 过滤后 %d 条(没超上限)应 truncated=false 且 total 是实数,实际 truncated=%v total=%d: %.200s", half, page.Truncated, page.Total, raw)
	}
	// 最新 5 条 agent-1 的:序号 20049、20047 …(新的在前)
	var want []string
	for i := auditQueryCap + 49; len(want) < 5; i -= 2 {
		want = append(want, fmt.Sprintf("t-%d", i))
	}
	if got := strings.Join(taskIDs(page), ","); got != strings.Join(want, ",") {
		t.Fatalf("按 agent-1 过滤后第一页应是最新的 5 条 %s,实际 %s", strings.Join(want, ","), got)
	}
}

// TestAuditQueryUnderCapNotTruncated:没超过上限时照旧——truncated 不带,total 是实数,第一页是最新。
func TestAuditQueryUnderCapNotTruncated(t *testing.T) {
	_, base := auditCapRelay(t, -50)
	code, page, raw := auditCapQuery(t, base, "limit=5")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %.200s", code, raw)
	}
	if page.Truncated || page.Total != auditQueryCap-50 {
		t.Fatalf("没超上限应 truncated=false 且 total=%d,实际 truncated=%v total=%d", auditQueryCap-50, page.Truncated, page.Total)
	}
	want := wantIDs(auditQueryCap-51, 5)
	if got := strings.Join(taskIDs(page), ","); got != want {
		t.Fatalf("第一页应是最新的 5 条 %s,实际 %s", want, got)
	}
}

// TestAuditQueryTiesKeepFileOrder:时间戳相同的记录,先后仍是文件顺序(旧的在前)——
// 扫描方向改成从末尾往前之后,同一毫秒里的记录不能倒过来。
func TestAuditQueryTiesKeepFileOrder(t *testing.T) {
	ts := time.Now().Add(-time.Hour).UnixMilli()
	seeds := []AuditEntry{
		{TS: ts, Event: "task_submitted", TaskID: "first"},
		{TS: ts + 5, Event: "task_submitted", TaskID: "newer"},
		{TS: ts, Event: "task_result", TaskID: "second"},
		{TS: ts, Event: "task_blocked", TaskID: "third"},
	}
	a, _ := openTestAudit(t, seeds)
	r, srv := newTestRelay(t)
	t.Cleanup(srv.Close)
	r.audit = a
	code, page, raw := auditCapQuery(t, srv.URL, "since=0s")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %.200s", code, raw)
	}
	if got, want := strings.Join(taskIDs(page), ","), "newer,first,second,third"; got != want {
		t.Fatalf("同一毫秒里的记录应保持文件顺序 %s,实际 %s", want, got)
	}
}
