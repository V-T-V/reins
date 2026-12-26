package main

// 第五轮第三十五批:审计文件远超上限时的查询开销(看「只留最新的」有没有变慢)。
// 修前从文件头扫到第 auditQueryCap 条匹配就停;修后从末尾往前扫够 auditQueryCap 条就停——两边都读整个文件、
// 都只解析 auditQueryCap 条。这个基准只用修前就有的东西,修前修后两边都能编译,拿同一份文件对拍。

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// benchAuditQueryOverCap 造 n 条审计记录,跑 handler 全路径(读文件 → 扫描 → 逆序排序 → 分页 → 写应答)。
func benchAuditQueryOverCap(b *testing.B, n int, query string) {
	b.Helper()
	path := filepath.Join(b.TempDir(), "audit-bench-over.jsonl")
	seedAuditForBench(b, path, n)
	relay := NewRelay(Config{Dev: true})
	var err error
	if relay.audit, err = OpenAuditLog(path); err != nil {
		b.Fatal(err)
	}
	defer relay.audit.Close()
	req := httptest.NewRequest(http.MethodGet, query, nil)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		relay.handleAuditQuery(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	}
}

// BenchmarkAuditQueryOverCapNoFilter 200000 条(上限的 10 倍)、不过滤:全部匹配,修前修后都只解析 auditQueryCap 条。
func BenchmarkAuditQueryOverCapNoFilter(b *testing.B) {
	benchAuditQueryOverCap(b, 200000, "/api/audit/query?limit=50")
}

// BenchmarkAuditQueryOverCapSparse 200000 条、按 agent-3 过滤(五分之一 = 40000 条,超过上限)。
func BenchmarkAuditQueryOverCapSparse(b *testing.B) {
	benchAuditQueryOverCap(b, 200000, "/api/audit/query?agent_id=agent-3&limit=50")
}
