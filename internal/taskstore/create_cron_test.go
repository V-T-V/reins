package taskstore

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// TestCreateCronRuleBolt 定时规则的「不存在才建」:建成 → 列得出 → 同 ID 再建被拒且原记录不动 →
// SaveCronRule 仍是无条件覆盖(更新 LastRun 走它)→ 删掉之后可以重建 → 关闭后报 ErrStoreClosed。
//
// 修前没有这个入口:调度器「先查再存」、存是无条件覆盖,查重与落盘之间的窗口靠调用方自己堵(Relay 级用例证伪)。
func TestCreateCronRuleBolt(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	first := CronRule{ID: "job-1", CronExpr: "@every 1h", TaskType: proto.TaskPowerShell, AgentID: "a", Tenant: "acme"}

	if err := s.CreateCronRule(first); err != nil {
		t.Fatalf("新建: %v", err)
	}
	rules := s.LoadCronRules()
	if len(rules) != 1 || rules[0].AgentID != "a" || rules[0].Tenant != "acme" {
		t.Fatalf("新建之后应列得出这一条,实际 %+v", rules)
	}

	// 同 ID 再建:拒绝,原记录原样不动
	second := first
	second.AgentID = "b"
	second.Tenant = "globex"
	if err := s.CreateCronRule(second); !errors.Is(err, ErrCronRuleExists) {
		t.Fatalf("同 ID 再建应报 ErrCronRuleExists,实际 %v", err)
	}
	rules = s.LoadCronRules()
	if len(rules) != 1 || rules[0].AgentID != "a" || rules[0].Tenant != "acme" {
		t.Fatalf("被拒之后再建不应改动原记录,实际 %+v", rules)
	}

	// SaveCronRule 照旧无条件覆盖
	if err := s.SaveCronRule(second); err != nil {
		t.Fatalf("SaveCronRule: %v", err)
	}
	rules = s.LoadCronRules()
	if len(rules) != 1 || rules[0].AgentID != "b" {
		t.Fatalf("SaveCronRule 应覆盖同 ID 的记录,实际 %+v", rules)
	}

	// 删掉之后可以重建
	if err := s.DeleteCronRule("job-1"); err != nil {
		t.Fatalf("删除: %v", err)
	}
	if err := s.CreateCronRule(first); err != nil {
		t.Fatalf("删除之后重建: %v", err)
	}
	rules = s.LoadCronRules()
	if len(rules) != 1 || rules[0].AgentID != "a" {
		t.Fatalf("删除之后重建应成功,实际 %+v", rules)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateCronRule(first); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("关闭之后新建应报 ErrStoreClosed,实际 %v", err)
	}
}
