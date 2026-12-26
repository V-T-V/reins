package main

// 第五轮第三十四批:审计查询 / 导出参数解析与导出读取的函数级用例(和修复一起加;在修前代码上编译不过,
// 修前的证据是端点级用例 + 真机对照 + 「改回去」的变异体)。

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestParseAuditSince 两个端点共用的 since 解析(纯函数,时刻钉住)。
func TestParseAuditSince(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	hour := int64(time.Hour / time.Millisecond)
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"", 0, false},
		{"0s", 0, false}, {"0", 0, false}, {"0h", 0, false}, {"0d", 0, false},
		{"30m", now.UnixMilli() - hour/2, false},
		{"24h", now.UnixMilli() - 24*hour, false},
		{"7d", now.UnixMilli() - 7*24*hour, false},
		{"1d12h", now.UnixMilli() - 36*hour, false},
		// 天数有上限(100 年):再大 time.Duration 会溢出成负的,「最近」就变成「此刻以后」
		{"36500d", now.UnixMilli() - 36500*24*hour, false},
		{"36501d", 0, true}, {"200000d", 0, true}, {"99999999999999999999d", 0, true},
		{"1700000000123", 1700000000123, false},
		{"7x", 0, true}, {"abc", 0, true}, {"-5h", 0, true}, {"-1", 0, true}, {"1e3", 0, true},
		{"24hh", 0, true}, {" 24h", 0, true}, {"d", 0, true}, {"-7d", 0, true}, {"1.5d", 0, true},
		{"7d24hh", 0, true}, {"1d-12h", 0, true},
	}
	for _, c := range cases {
		got, err := parseAuditSince(c.in, now)
		if (err != nil) != c.wantErr {
			t.Errorf("since=%q: err = %v,期望有错=%v", c.in, err, c.wantErr)
			continue
		}
		if got != c.want {
			t.Errorf("since=%q: = %d,期望 %d", c.in, got, c.want)
		}
	}
}

// TestExportAuditEntriesTenantScope:导出按租户过滤的语义和修前一致(旧记录没有租户 → 租户身份下不导出;admin 全量)。
func TestExportAuditEntriesTenantScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	a, err := OpenAuditLog(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []AuditEntry{
		{Event: "e0", TS: 1},
		{Event: "e1", Tenant: "acme", TS: 2},
		{Event: "e2", Tenant: "other", TS: 3},
		{Event: "e3", Tenant: "acme", TS: 4},
	} {
		a.Log(e)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	// 写入是异步的:等到 4 条都落盘(最多 2 秒)
	for i := 0; i < 40; i++ {
		if raw, _ := os.ReadFile(path); len(splitLines(raw)) >= 4 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	one, trunc := exportAuditEntries(path, auditQueryFilter{Tenant: "acme"}, 100)
	if len(one) != 2 || one[0].Event != "e1" || one[1].Event != "e3" || trunc {
		t.Fatalf("tenant=acme 应 e1,e3 且未截断,实际 %+v trunc=%v", one, trunc)
	}
	if all, _ := exportAuditEntries(path, auditQueryFilter{}, 100); len(all) != 4 {
		t.Fatalf("admin 应全量 4 条,实际 %d", len(all))
	}
	if none, _ := exportAuditEntries(path, auditQueryFilter{Tenant: "nobody"}, 100); len(none) != 0 {
		t.Fatalf("tenant=nobody 应 0 条,实际 %d", len(none))
	}
	// 截断的判定看「过滤之后」:4 条里 acme 只有 2 条,limit=2 不算截断;admin limit=2 算
	if got, trunc := exportAuditEntries(path, auditQueryFilter{Tenant: "acme"}, 2); len(got) != 2 || trunc {
		t.Fatalf("acme limit=2:应 2 条且未截断,实际 %d 条 trunc=%v", len(got), trunc)
	}
	if got, trunc := exportAuditEntries(path, auditQueryFilter{}, 2); len(got) != 2 || !trunc {
		t.Fatalf("admin limit=2:应 2 条且截断,实际 %d 条 trunc=%v", len(got), trunc)
	}
	if _, trunc := exportAuditEntries(path, auditQueryFilter{}, 4); trunc {
		t.Fatal("admin limit=4 恰好够:不应标截断")
	}
}
