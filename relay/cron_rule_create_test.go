package main

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cron 规则的创建(第五轮第三批连带):自动 ID 不撞号,同一个规则 ID 并发新建只有一个成功。

// pinNanoSeries 把 uniqueNano 换成「从一个定值起每次加一」的发生器。
func pinNanoSeries(t *testing.T, base int64) {
	t.Helper()
	real := uniqueNano
	var n atomic.Int64
	uniqueNano = func() int64 { return base + n.Add(1) - 1 }
	t.Cleanup(func() { uniqueNano = real })
}

// TestCronRuleAutoIDsGoThroughUniqueNano 不带 id 连续建三条 cron 规则:ID 是 uniqueNano 给的纳秒戳,一条一个。
//
// 修前 ID 是「cron-<毫秒戳>」:Windows 上系统时间隔一阵才走一格,脚本连着建规则会拿到同一个 ID——第二条被当成
// 「规则 ID 已存在」回 409(调用方根本没给 ID);要是撞在查重与落盘之间,后一条把前一条覆盖掉。
func TestCronRuleAutoIDsGoThroughUniqueNano(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	const base = 1_000_000_000_000
	pinNanoSeries(t, base)

	for i := 0; i < 3; i++ {
		res := isoWantCode(t, isoRequest(t, srv, "POST", "/api/crons", isoAcmeOp,
			h3CronBody("acme-01", map[string]any{"cron_expr": "@every 1h"})), http.StatusCreated, "新建 cron 规则(不带 id)")
		want := fmt.Sprintf("cron-%d", base+int64(i))
		if got, _ := res.body["id"].(string); got != want {
			t.Fatalf("第 %d 条规则的 ID 应是 %s,实际 %q", i+1, want, got)
		}
	}
	if n := len(r.scheduler.ListRules()); n != 3 {
		t.Fatalf("应有 3 条规则,实际 %d 条", n)
	}
}

// TestCronRulesWithTheSameIDCreatedConcurrentlyOnlyOneWins 两个租户同时用同一个规则 ID 建规则:只有一个成功。
//
// 修前 AddRule 的查重与落盘不在一把锁里、落盘是无条件覆盖:两个都回 201,后写的把先写的覆盖掉(规则划进了另一个租户),
// 而且两条都登记进 cron 引擎——同一规则到点触发两遍。
func TestCronRulesWithTheSameIDCreatedConcurrentlyOnlyOneWins(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	isoRegister(t, r, srv)
	// 把两个提交都卡在「都要建」之后(此时谁都没落盘),再一起放行
	var arrivals sync.WaitGroup
	arrivals.Add(2)
	release := make(chan struct{})
	saved := beforeCronRuleSaved
	beforeCronRuleSaved = func(string) {
		arrivals.Done()
		<-release
	}
	t.Cleanup(func() { beforeCronRuleSaved = saved })

	tokens := []string{isoAcmeOp, isoGlobOp}
	agents := []string{"acme-01", "globex-01"}
	tenants := []string{"acme", "globex"}
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = postJSONCode(srv, "/api/crons", tokens[i], h3CronBody(agents[i], map[string]any{"id": "shared-job", "cron_expr": "@every 1h"}))
		}(i)
	}
	allArrived := make(chan struct{})
	go func() { arrivals.Wait(); close(allArrived) }()
	select {
	case <-allArrived:
	case <-time.After(5 * time.Second):
		// 没到齐也放行:后面的断言会说明谁没做成
	}
	close(release)
	wg.Wait()

	win := -1
	for i, c := range codes {
		switch c {
		case http.StatusCreated:
			if win >= 0 {
				t.Fatalf("两个租户都建成了(状态码 %v)——同一个规则 ID 只能有一条", codes)
			}
			win = i
		case http.StatusConflict:
		default:
			t.Fatalf("租户 %d 建规则回了 %d", i, c)
		}
	}
	if win < 0 {
		t.Fatalf("没有人建成(状态码 %v)", codes)
	}
	rule, ok := r.scheduler.GetRule("shared-job")
	if !ok || rule.AgentID != agents[win] || rule.Tenant != tenants[win] {
		t.Fatalf("规则应是赢家的(agent %s / 租户 %s),实际 %+v", agents[win], tenants[win], rule)
	}
	// cron 引擎里只登记一条(修前两条都登记,同一规则到点触发两遍)
	if entries := r.scheduler.cron.Entries(); len(entries) != 1 {
		t.Fatalf("cron 引擎里应只有 1 条,实际 %d 条", len(entries))
	}
}
