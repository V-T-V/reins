package main

import (
	"testing"
	"time"
)

// Scheduler 新增方法的单元面(第五轮第四十批;用到新标识符,只在修后编译)。

// newB40Scheduler 带持久化(bbolt)与审计的调度器,挂在一个有存储的 Relay 上。
func newB40Scheduler(t *testing.T) (*Relay, *Scheduler) {
	t.Helper()
	r, _, _ := newIsoRelay(t)
	return r, r.scheduler
}

func b40Rule(id string, enabled bool) CronRule {
	rule := CronRule{ID: id, CronExpr: "@every 1h", TaskType: "powershell", AgentID: "acme-01", Tenant: "acme"}
	if !enabled {
		rule.CreatedAt = -1 // AddRule 识别为「创建为禁用」
	}
	return rule
}

// TestDisabledRuleStaysOutOfTheEngineUntilEnabled 禁用的规则不登记进 cron 引擎(与 Start() 一致);
// 启用登记一次,重复启用不再登记;禁用摘掉;重复禁用无事。
func TestDisabledRuleStaysOutOfTheEngineUntilEnabled(t *testing.T) {
	_, s := newB40Scheduler(t)
	if err := s.AddRule(b40Rule("nightly", false)); err != nil {
		t.Fatalf("建禁用规则: %v", err)
	}
	if n := len(s.cron.Entries()); n != 0 {
		t.Fatalf("禁用的规则不该登记进 cron 引擎,实际 %d 条", n)
	}
	for i := 0; i < 2; i++ {
		if err := s.SetEnabled("nightly", true); err != nil {
			t.Fatalf("第 %d 次启用: %v", i+1, err)
		}
	}
	if rule, _ := s.GetRule("nightly"); !rule.Enabled {
		t.Fatal("启用之后规则应是启用")
	}
	if n := len(s.cron.Entries()); n != 1 {
		t.Fatalf("重复启用不该重复登记,应有 1 条,实际 %d 条", n)
	}
	for i := 0; i < 2; i++ {
		if err := s.SetEnabled("nightly", false); err != nil {
			t.Fatalf("第 %d 次禁用: %v", i+1, err)
		}
	}
	if rule, _ := s.GetRule("nightly"); rule.Enabled {
		t.Fatal("禁用之后规则应是禁用")
	}
	if n := len(s.cron.Entries()); n != 0 {
		t.Fatalf("禁用的规则应从 cron 引擎摘掉,实际 %d 条", n)
	}
}

// TestSetEnabledOnUnknownRuleIsNotFound 启用 / 禁用不存在的规则报错(不建出一条空规则)。
func TestSetEnabledOnUnknownRuleIsNotFound(t *testing.T) {
	_, s := newB40Scheduler(t)
	for _, enabled := range []bool{true, false} {
		err := s.SetEnabled("no-such-rule", enabled)
		if err == nil {
			t.Fatalf("SetEnabled(no-such-rule, %v) 应报错", enabled)
		}
	}
	if _, ok := s.GetRule("no-such-rule"); ok {
		t.Fatal("对不存在的规则启用 / 禁用不该把它建出来")
	}
	if n := len(s.cron.Entries()); n != 0 {
		t.Fatalf("cron 引擎里不该有东西,实际 %d 条", n)
	}
}

// TestEnabledRuleSurvivesSchedulerRestart 启用的规则、禁用的规则在调度器重启(取同一个存储)之后各自还是各自的状态。
func TestEnabledRuleSurvivesSchedulerRestart(t *testing.T) {
	r, s := newB40Scheduler(t)
	if err := s.AddRule(b40Rule("on", true)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRule(b40Rule("off", false)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnabled("on", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnabled("off", true); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	store, ok := r.store.(*Store)
	if !ok {
		t.Fatalf("测试 Relay 应带 bbolt 存储,实际 %T", r.store)
	}
	again := NewScheduler(store, r)
	t.Cleanup(again.Stop)
	if err := again.Start(); err != nil {
		t.Fatal(err)
	}
	if rule, _ := again.GetRule("on"); rule.Enabled {
		t.Fatal("重启前禁用的规则,重启后应还是禁用")
	}
	if rule, _ := again.GetRule("off"); !rule.Enabled {
		t.Fatal("重启前启用的规则,重启后应还是启用")
	}
	if n := len(again.cron.Entries()); n != 1 {
		t.Fatalf("重启后 cron 引擎里应只有启用的那一条,实际 %d 条", n)
	}
}

// TestSchedulerNextRun 登记进引擎的规则有下一次触发时刻;禁用的没有。
func TestSchedulerNextRun(t *testing.T) {
	_, s := newB40Scheduler(t)
	if err := s.AddRule(b40Rule("hourly", true)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRule(b40Rule("off", false)); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(time.Hour)
	next := s.NextRun("hourly")
	if next <= time.Now().UnixMilli() || next > before.Add(10*time.Second).UnixMilli() {
		t.Fatalf("hourly 的下一次应在现在之后、一小时多之内,实际 %d(现在 %d)", next, time.Now().UnixMilli())
	}
	if got := s.NextRun("off"); got != 0 {
		t.Fatalf("禁用的规则没有下一次,实际 %d", got)
	}
	if got := s.NextRun("no-such-rule"); got != 0 {
		t.Fatalf("不存在的规则没有下一次,实际 %d", got)
	}
	// 列表与单条都带着
	rules := s.ListRules()
	nexts := map[string]int64{}
	for _, rule := range rules {
		nexts[rule.ID] = rule.NextRun
	}
	if nexts["hourly"] != next || nexts["off"] != 0 {
		t.Fatalf("ListRules 的 NextRun 应与 NextRun() 一致,实际 %v", nexts)
	}
	if rule, _ := s.GetRule("hourly"); rule.NextRun != next {
		t.Fatalf("GetRule 的 NextRun 应与 NextRun() 一致,实际 %d / %d", rule.NextRun, next)
	}
}

// TestEveryDuration `@every <时长>` 的时长识别:不足 1 秒的由 AddRule 拒绝,其余表达式不归它管。
func TestEveryDuration(t *testing.T) {
	cases := []struct {
		expr string
		want time.Duration
		ok   bool
	}{
		{"@every 100ms", 100 * time.Millisecond, true},
		{"@every 1ms", time.Millisecond, true},
		{"@every 999ms", 999 * time.Millisecond, true},
		{"@every 1s", time.Second, true},
		{"@every 1h30m", 90 * time.Minute, true},
		{"@EVERY 2s", 2 * time.Second, true},
		{"@every  3m ", 3 * time.Minute, true},
		{"*/5 * * * *", 0, false},
		{"@hourly", 0, false},
		{"@every abc", 0, false},
		{"@every", 0, false},
	}
	for _, c := range cases {
		got, ok := everyDuration(c.expr)
		if ok != c.ok || got != c.want {
			t.Errorf("everyDuration(%q) = %v, %v;期望 %v, %v", c.expr, got, ok, c.want, c.ok)
		}
	}
	_, s := newB40Scheduler(t)
	for _, expr := range []string{"@every 100ms", "@every 1ms", "@every 999ms", "@EVERY 10ms"} {
		rule := b40Rule("fast", true)
		rule.CronExpr = expr
		if err := s.AddRule(rule); err == nil {
			t.Errorf("AddRule(%q) 应报错(间隔不足 1 秒)", expr)
		}
	}
	for i, expr := range []string{"@every 1s", "@every 1500ms", "@every 2h"} {
		rule := b40Rule("ok-"+string(rune('A'+i)), true)
		rule.CronExpr = expr
		if err := s.AddRule(rule); err != nil {
			t.Errorf("AddRule(%q) 不该报错,实际 %v", expr, err)
		}
	}
}
