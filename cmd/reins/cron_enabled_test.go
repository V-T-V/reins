package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 第五轮第四十批:cron 的启用 / 禁用子命令;列表带上次 / 下次运行。
// 真机上量到的:`cron add -disabled` 建出来的规则没有启用入口(CLI「未知 cron 子命令: enable」);
// cron list 只有 ID / CRON / TYPE / AGENT / ENABLED 五列,看不出上次什么时候跑的、下次什么时候跑
// (Relay 那头 next_run 字段恒为 0,CLI 也不带 last_run)。

// 与实现里同一套字面量(这里只使用修前就有的标识符,用例可以原样放到修前的代码上跑)。
const (
	cronTestRunLayout = "01-02 15:04:05"
	cronTestNever     = "—"
)

func TestCronEnableDisable(t *testing.T) {
	fr := newFakeRelay(t)
	fr.onPrefix("POST", "/api/crons/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "r1", "enabled": strings.HasSuffix(r.URL.Path, "/enable")})
	})
	out := captureStdout(t, func() {
		if err := cmdCron(fr.cfg(), []string{"enable", "r1"}); err != nil {
			t.Fatalf("cron enable: %v", err)
		}
	})
	if reqs := fr.requests("POST", "/api/crons/"); len(reqs) != 1 || reqs[0].Path != "/api/crons/r1/enable" {
		t.Fatalf("应 POST /api/crons/r1/enable,实际 %+v", fr.requests("POST", "/api/crons/"))
	}
	if !strings.Contains(out, "已启用") || !strings.Contains(out, "r1") {
		t.Errorf("enable 输出 = %q", out)
	}
	out = captureStdout(t, func() {
		if err := cmdCron(fr.cfg(), []string{"disable", "r1"}); err != nil {
			t.Fatalf("cron disable: %v", err)
		}
	})
	if reqs := fr.requests("POST", "/api/crons/"); len(reqs) != 2 || reqs[1].Path != "/api/crons/r1/disable" {
		t.Fatalf("应 POST /api/crons/r1/disable,实际 %+v", reqs)
	}
	if !strings.Contains(out, "已禁用") || !strings.Contains(out, "r1") {
		t.Errorf("disable 输出 = %q", out)
	}
	// 缺 rule-id:用法错误
	if err := cmdCron(fr.cfg(), []string{"enable"}); err == nil || !strings.Contains(err.Error(), "用法") {
		t.Errorf("缺 rule-id 应报用法错误,实际 %v", err)
	}
	// Relay 说规则不存在:如实报出来,不打印「已启用」(精确路径的处理函数优先于上面那个按前缀的)
	fr.on("POST", "/api/crons/nope/enable", jsonHandler(http.StatusNotFound, `{"error":"规则不存在"}`))
	if err := cmdCron(fr.cfg(), []string{"enable", "nope"}); err == nil || !strings.Contains(err.Error(), "规则不存在") {
		t.Errorf("启用不存在的规则应报 Relay 给的原因,实际 %v", err)
	}
}

func TestCronEnableDisableJSON(t *testing.T) {
	withJSONMode(t)
	fr := newFakeRelay(t)
	fr.onPrefix("POST", "/api/crons/", jsonHandler(http.StatusOK, `{"id":"r1","enabled":false}`))
	out := captureStdout(t, func() {
		if err := cmdCron(fr.cfg(), []string{"disable", "r1"}); err != nil {
			t.Fatalf("cron disable -o json: %v", err)
		}
	})
	var got struct {
		ID      string
		Enabled bool
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("-o json 的 stdout 不是 JSON: %v(%q)", err, out)
	}
	if got.ID != "r1" || got.Enabled {
		t.Errorf("-o json 应原样给 Relay 的应答,实际 %+v", got)
	}
}

// TestCronDeleteReportsCancelledQueuedTasks 删规则的应答里 cancelled_pending(一并作废的排队任务数)要带出来:
// 文本模式多一行,JSON 模式多一个字段。
func TestCronDeleteReportsCancelledQueuedTasks(t *testing.T) {
	fr := newFakeRelay(t)
	fr.onPrefix("DELETE", "/api/crons/", jsonHandler(http.StatusOK, `{"id":"r1","deleted":true,"cancelled_pending":3}`))
	out := captureStdout(t, func() {
		if err := cronDelete(fr.cfg(), []string{"r1"}); err != nil {
			t.Fatalf("cron delete: %v", err)
		}
	})
	if !strings.Contains(out, "已删除") || !strings.Contains(out, "3 条") {
		t.Errorf("删规则应说明一并作废了几条排队任务,输出 = %q", out)
	}
	withJSONMode(t)
	fr.onPrefix("DELETE", "/api/crons/", jsonHandler(http.StatusOK, `{"id":"r2","deleted":true,"cancelled_pending":0}`))
	out = captureStdout(t, func() {
		if err := cronDelete(fr.cfg(), []string{"r2"}); err != nil {
			t.Fatalf("cron delete -o json: %v", err)
		}
	})
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("-o json 的 stdout 不是 JSON: %v(%q)", err, out)
	}
	if got["id"] != "r2" || got["status"] != "deleted" {
		t.Errorf("-o json 的 id / status 不该变,实际 %v", got)
	}
	if _, ok := got["cancelled_pending"]; !ok {
		t.Errorf("-o json 应带 cancelled_pending(哪怕 Relay 给的是 0),实际 %v", got)
	}
	// Relay 回 404(规则不存在):如实报错
	fr.on("DELETE", "/api/crons/nope", jsonHandler(http.StatusNotFound, `{"error":"规则不存在"}`))
	if err := cronDelete(fr.cfg(), []string{"nope"}); err == nil || !strings.Contains(err.Error(), "规则不存在") {
		t.Errorf("删不存在的规则应报 Relay 给的原因,实际 %v", err)
	}
}

func TestCronListShowsLastAndNextRun(t *testing.T) {
	fr := newFakeRelay(t)
	last := time.Date(time.Now().Year(), 12, 27, 9, 30, 0, 0, time.Local)
	next := last.Add(time.Hour)
	fr.on("GET", "/api/crons", jsonHandler(http.StatusOK, fmt.Sprintf(
		`{"crons":[{"id":"r1","cron_expr":"0 * * * *","task_type":"powershell","agent_id":"a1","enabled":true,"last_run":%d,"next_run":%d},`+
			`{"id":"r2","cron_expr":"@every 1h","task_type":"powershell","agent_id":"a1","enabled":false,"last_run":0,"next_run":0}],"count":2,"enabled":true}`,
		last.UnixMilli(), next.UnixMilli())))
	out := captureStdout(t, func() {
		if err := cronList(fr.cfg(), nil); err != nil {
			t.Fatalf("cron list: %v", err)
		}
	})
	for _, want := range []string{"LAST RUN", "NEXT RUN"} {
		if !strings.Contains(out, want) {
			t.Errorf("表头应有 %s 一列,输出 = %q", want, out)
		}
	}
	lineOf := func(id string) string {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, id+" ") {
				return l
			}
		}
		return ""
	}
	if l := lineOf("r1"); !strings.Contains(l, last.Format(cronTestRunLayout)) || !strings.Contains(l, next.Format(cronTestRunLayout)) {
		t.Errorf("r1 那一行应带上次 / 下次运行时刻(%s / %s),实际 %q", last.Format(cronTestRunLayout), next.Format(cronTestRunLayout), l)
	}
	if l := lineOf("r2"); !strings.Contains(l, cronTestNever) {
		t.Errorf("没跑过、也没排上(禁用)的规则两列都应是 %q,实际 %q", cronTestNever, l)
	}
	// 原有的列还在
	if !strings.Contains(out, "共 2 条规则") || !strings.Contains(out, "a1") {
		t.Errorf("原有内容不应丢,输出 = %q", out)
	}
}

func TestCronListJSONCarriesRunTimes(t *testing.T) {
	withJSONMode(t)
	fr := newFakeRelay(t)
	fr.on("GET", "/api/crons", jsonHandler(http.StatusOK,
		`{"crons":[{"id":"r1","cron_expr":"0 * * * *","task_type":"powershell","agent_id":"a1","enabled":true,"last_run":1700000000000,"next_run":1700003600000}],"count":1,"enabled":true}`))
	out := captureStdout(t, func() {
		if err := cronList(fr.cfg(), nil); err != nil {
			t.Fatalf("cron list -o json: %v", err)
		}
	})
	var got struct {
		Crons []struct {
			ID      string
			LastRun int64 `json:"last_run"`
			NextRun int64 `json:"next_run"`
		} `json:"crons"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("-o json 的 stdout 不是 JSON: %v(%q)", err, out)
	}
	if len(got.Crons) != 1 || got.Crons[0].LastRun != 1700000000000 || got.Crons[0].NextRun != 1700003600000 {
		t.Errorf("-o json 应带上 last_run / next_run,实际 %+v", got)
	}
}
