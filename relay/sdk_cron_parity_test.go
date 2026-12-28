package main

import (
	"encoding/json"
	"testing"

	"github.com/V-T-V/reins/client"
	"github.com/V-T-V/reins/proto"
)

// 第五轮第四十二批:Go SDK 的定时任务接口对着真 Relay 过一遍(进程内的 Relay,走真 HTTP)。
//
// 修前(主线 578b338):SDK 的 CronRule 只有 id / cron_expr / task_type / agent_id / payload / timeout 六个字段——
// 规则建没建成启用、上次 / 下次什么时候跑,SDK 的调用方都看不到;没有启用 / 禁用的方法(REST 与 CLI 在第四十批有了);
// 删除只回一个 error,「攒下的排队任务一并作废了几条」拿不到。Add() 还把 CronRule 这个结构体原样当请求体发出去:
// 一旦给它补上 enabled 字段(bool 的零值 false),Relay 就会把每条新建的规则都当成「显式 enabled:false」建成禁用——
// 这一条用真 Relay 钉住,假服务器看不出。

// TestSDKCronParityAgainstTheRealRelay SDK 的定时任务接口对真 Relay:建出来是启用的、应答里的排程字段解得出来、
// 禁用 / 启用真的改了规则、删除应答带作废条数。
func TestSDKCronParityAgainstTheRealRelay(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	const agent = "b42-sdk-cron-agent"
	b40OfflineBoundAgent(t, r, srv, isoAdmin, agent)
	c := client.New(srv.URL, isoAdmin)
	payload := json.RawMessage(`{"command":"Get-Date"}`)

	rule, err := c.Cron().Add(agent, "@every 1h", proto.TaskPowerShell, payload, 60)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if rule.ID == "" || rule.AgentID != agent || rule.CronExpr != "@every 1h" || rule.TaskType != proto.TaskPowerShell || rule.Timeout != 60 {
		t.Errorf("Add 的应答没解出来:%+v", rule)
	}
	if !rule.Enabled || rule.CreatedAt == 0 || rule.NextRun == 0 {
		t.Errorf("Add 建出来的规则应是启用的、带 created_at 与 next_run,得到 %+v", rule)
	}
	stored, ok := r.scheduler.GetRule(rule.ID)
	if !ok || !stored.Enabled {
		t.Fatalf("Relay 里的规则应是启用的,得到 ok=%v %+v", ok, stored)
	}

	// 列表:应答里带排程字段
	rules, err := c.Cron().List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var listed *client.CronRule
	for i := range rules {
		if rules[i].ID == rule.ID {
			listed = &rules[i]
		}
	}
	if listed == nil || !listed.Enabled || listed.CreatedAt != rule.CreatedAt || listed.NextRun == 0 || listed.LastRun != 0 {
		t.Errorf("List 里这条规则应带 enabled / created_at / next_run / last_run,得到 %+v", listed)
	}

	// 禁用:规则真的被摘出 cron 引擎(NextRun 归零)
	if err := c.Cron().Disable(rule.ID); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if stored, _ = r.scheduler.GetRule(rule.ID); stored.Enabled || stored.NextRun != 0 {
		t.Errorf("Disable 之后规则应是禁用的、不再排程,得到 %+v", stored)
	}
	if err := c.Cron().Enable(rule.ID); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if stored, _ = r.scheduler.GetRule(rule.ID); !stored.Enabled || stored.NextRun == 0 {
		t.Errorf("Enable 之后规则应是启用的、重新排程,得到 %+v", stored)
	}

	// 建成禁用
	off, err := c.Cron().AddDisabled(agent, "@every 2h", proto.TaskPowerShell, payload, 30)
	if err != nil {
		t.Fatalf("AddDisabled: %v", err)
	}
	if off.Enabled || off.ID == "" || off.ID == rule.ID {
		t.Errorf("AddDisabled 建出来的规则应是禁用的、另有一个 ID,得到 %+v", off)
	}

	// 删除:应答带条数;规则真的没了
	res, err := c.Cron().DeleteWithResult(rule.ID)
	if err != nil {
		t.Fatalf("DeleteWithResult: %v", err)
	}
	if res == nil || !res.Deleted || res.ID != rule.ID || res.CancelledPending != 0 {
		t.Errorf("DeleteWithResult 的应答应是 id 一致、deleted true、cancelled_pending 0,得到 %+v", res)
	}
	if _, ok := r.scheduler.GetRule(rule.ID); ok {
		t.Errorf("删除之后规则不该还在")
	}
	// 删一条不存在的:错误里带 Relay 的原因(404 规则不存在)
	if err := c.Cron().Delete(rule.ID); err == nil {
		t.Errorf("删不存在的规则应报错")
	}
	if err := c.Cron().Enable("no-such-rule-b42"); err == nil {
		t.Errorf("启用不存在的规则应报错")
	}
}
