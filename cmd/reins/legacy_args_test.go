package main

// 还在用旧参数解析(extractArg / posArg / fmt.Sscanf / 标准库 flag)的命令:flag 写错不报错、数值写错
// 悄悄用默认值、flag 的值被数成位置参数、写在子命令后面的 --relay / --token 被丢掉。
// 其中三条是崩溃或「反向执行」:exec --parallel -1 是 panic、--parallel 0 是死锁,power --delay 60
// 的空格写法被整个忽略——延迟 60 秒关机变成立刻关机。
// 每条测试都对修前的代码(5f2e111)红过;TestTagArgsSeparateFlagsFromKeys 修前就是绿的,留着当覆盖
// (它守的是第二批修掉的 tag add / remove 的参数校验)。顺带改掉的行为见 legacy_args_more_test.go。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// callCLI 调一个命令函数:panic 记成失败,8 秒不返回记成挂死(都不让测试二进制跟着崩 / 卡住)。
func callCLI(t *testing.T, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- errPanic{r}
			}
		}()
		done <- fn()
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(8 * time.Second):
		return errHung{}
	}
}

type errPanic struct{ v any }

func (e errPanic) Error() string { return "PANIC: " + fmt.Sprint(e.v) }

type errHung struct{}

func (errHung) Error() string { return "8 秒没有返回(挂死)" }

// wantErr 断言命令报错且错误里提到 want。
func wantErr(t *testing.T, name string, args []string, err error, want string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s %v: 应报错(提到 %s),实际没有报错", name, args, want)
		return
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("%s %v: 错误应提到 %s,实际 %v", name, args, want, err)
	}
}

// === exec ===

// `exec --parallel -1` 是 panic,`--parallel 0` 是死锁,`--parallel abc` / `--timeout abc` 悄悄用默认值。
func TestExecRejectsBadParallelAndTimeout(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-a", "a1", "-c", "dir", "--parallel", "-1"}, "--parallel"},
		{[]string{"-a", "a1", "-c", "dir", "--parallel", "0"}, "--parallel"},
		{[]string{"-a", "a1", "-c", "dir", "--parallel", "abc"}, "--parallel"},
		{[]string{"-a", "a1", "-c", "dir", "--timeout", "abc"}, "--timeout"},
		{[]string{"-a", "a1", "-c", "dir", "--timeout", "0"}, "--timeout"},
		{[]string{"-a", "a1", "-c", "dir", "--bogus"}, "未知参数"},
	} {
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = callCLI(t, func() error { return cmdExec(fr.cfg(), c.args) }) })
		wantErr(t, "exec", c.args, err, c.want)
		if n := len(fr.requests("POST", "/api/tasks")); n != 0 {
			t.Errorf("exec %v: 参数不对就不该下发任务,实际下发了 %d 个", c.args, n)
		}
	}
}

// exec -c 按目标 Agent 的平台选任务类型(修前一律 powershell,Linux Agent 被拒);-s 在这里是脚本路径,
// 不是全局 --relay 的简写。
func TestExecMatchesTheAgentDialectAndKeepsLocalSFlag(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, `{"agents":[{"agent_id":"w1","os":"windows/amd64","tags":{}},{"agent_id":"l1","os":"linux/amd64","tags":{}}],"count":2}`))
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusServiceUnavailable, `{"error":"stop here"}`))
	cfg := config{relay: "http://127.0.0.1:9", token: "wrong"}
	var err error
	_ = captureStdout(t, func() {
		err = callCLI(t, func() error {
			return cmdExec(cfg, []string{"-a", "w1,l1", "-c", "uptime", "--relay", fr.srv.URL, "--token", "tok-9"})
		})
	})
	if err == nil {
		t.Fatal("假 Relay 对任务回 503,exec 应报错")
	}
	tasks := fr.requests("POST", "/api/tasks")
	if len(tasks) != 2 {
		t.Fatalf("应向假 Relay 下发 2 个任务,实际 %d 个(err=%v)", len(tasks), err)
	}
	type execBody struct {
		AgentID string `json:"agent_id"`
		Type    string `json:"type"`
		Payload struct {
			Command string `json:"command"`
			Content string `json:"content"`
			Lang    string `json:"lang"`
		} `json:"payload"`
	}
	byAgent := map[string]execBody{} // 并行下发,到达顺序不定
	for _, r := range tasks {
		if got := r.Header.Get("Authorization"); got != "Bearer tok-9" {
			t.Errorf("尾随的 --token 应生效: Authorization=%q", got)
		}
		var body execBody
		_ = r.json(&body)
		byAgent[body.AgentID] = body
	}
	if body := byAgent["w1"]; body.Type != "powershell" || body.Payload.Command != "uptime" {
		t.Errorf("Windows Agent 应收 powershell 任务,实际 %+v", body)
	}
	if body := byAgent["l1"]; body.Type != "script" || body.Payload.Lang != "sh" || body.Payload.Content != "uptime" {
		t.Errorf("Linux Agent 应收 script(sh) 任务、内容是那条命令,实际 %+v", body)
	}

	// -s 是脚本路径,不是全局 --relay 的简写:当成 relay 的话请求会发往一个不是 URL 的路径
	script := filepath.Join(t.TempDir(), "x.ps1")
	if err := os.WriteFile(script, []byte("Write-Output hi"), 0644); err != nil {
		t.Fatal(err)
	}
	fr2 := newFakeRelay(t)
	fr2.on("POST", "/api/tasks", jsonHandler(http.StatusServiceUnavailable, `{"error":"stop here"}`))
	_ = captureStdout(t, func() {
		_ = callCLI(t, func() error { return cmdExec(fr2.cfg(), []string{"-a", "a1", "-s", script}) })
	})
	reqs := fr2.requests("POST", "/api/tasks")
	if len(reqs) != 1 {
		t.Fatalf("exec -s <脚本>: 应向假 Relay 下发 1 个任务,实际 %d 个", len(reqs))
	}
	var body execBody
	_ = reqs[0].json(&body)
	if body.Type != "script" || body.Payload.Lang != "ps1" || body.Payload.Content != "Write-Output hi" {
		t.Errorf("-s 的文件应作为 ps1 脚本下发,实际 %+v", body)
	}

	// .sh 的脚本语言是 sh:修前标的是 bash,Agent 的脚本执行器只认 ps1 / bat / sh——`exec -s <x>.sh` 从来没有
	// 成功过(真实 Linux Agent 上实测:「不支持的 lang: bash」)
	shScript := filepath.Join(t.TempDir(), "it's [s] 脚本.sh")
	if err := os.WriteFile(shScript, []byte("echo marker-from-script\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fr3 := newFakeRelay(t)
	fr3.on("POST", "/api/tasks", jsonHandler(http.StatusServiceUnavailable, `{"error":"stop here"}`))
	_ = captureStdout(t, func() {
		_ = callCLI(t, func() error { return cmdExec(fr3.cfg(), []string{"-a", "a1", "-s", shScript}) })
	})
	reqs = fr3.requests("POST", "/api/tasks")
	if len(reqs) != 1 {
		t.Fatalf("exec -s <x.sh>: 应向假 Relay 下发 1 个任务,实际 %d 个", len(reqs))
	}
	_ = reqs[0].json(&body)
	if body.Type != "script" || body.Payload.Lang != "sh" || body.Payload.Content != "echo marker-from-script\n" {
		t.Errorf("-s 的 .sh 文件应作为 sh 脚本原样下发,实际 %+v", body)
	}
}

// === power ===

// `power --delay 60`(空格写法)修前被整个忽略——延迟 60 秒关机变成立刻关机;写错的值也照样下发。
func TestPowerHonoursDelayAndValidatesIt(t *testing.T) {
	type powerReq struct {
		AgentID string `json:"agent_id"`
		Op      string `json:"op"`
		Force   bool   `json:"force"`
		Delay   int    `json:"delay"`
	}
	for _, c := range []struct {
		args  []string
		delay int
		force bool
	}{
		{[]string{"shutdown", "-a", "a1", "--delay", "60", "--yes"}, 60, false},
		{[]string{"shutdown", "-a", "a1", "--delay=60", "--yes"}, 60, false},
		{[]string{"shutdown", "-a", "a1", "-y", "--delay", "5", "--force"}, 5, true},
	} {
		fr := newFakeRelay(t)
		fr.on("POST", "/api/power", jsonHandler(http.StatusOK, `{"agent_id":"a1","task_id":"t1","op":"shutdown","message":"ok"}`))
		var err error
		_ = captureStdout(t, func() { err = callCLI(t, func() error { return cmdPower(fr.cfg(), c.args) }) })
		if err != nil {
			t.Errorf("power %v: 不该报错: %v", c.args, err)
			continue
		}
		reqs := fr.requests("POST", "/api/power")
		if len(reqs) != 1 {
			t.Fatalf("power %v: 应下发 1 次电源操作,实际 %d", c.args, len(reqs))
		}
		var req powerReq
		_ = reqs[0].json(&req)
		if req.AgentID != "a1" || req.Op != "shutdown" || req.Delay != c.delay || req.Force != c.force {
			t.Errorf("power %v: 请求应为 a1 shutdown delay=%d force=%v,实际 %+v", c.args, c.delay, c.force, req)
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"shutdown", "-a", "a1", "--delay", "abc", "--yes"}, "--delay"},
		{[]string{"shutdown", "-a", "a1", "--delay", "-5", "--yes"}, "--delay"},
		{[]string{"shutdown", "-a", "a1", "--delay"}, "--delay"},
		{[]string{"shutdown", "-a", "a1", "--yes", "--bogus"}, "未知参数"},
		{[]string{"shutdown", "extra", "-a", "a1", "--yes"}, "位置参数"},
	} {
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = callCLI(t, func() error { return cmdPower(fr.cfg(), c.args) }) })
		wantErr(t, "power", c.args, err, c.want)
		if n := len(fr.requests("POST", "/api/power")); n != 0 {
			t.Errorf("power %v: 参数不对就不该下发电源操作,实际下发了 %d 次", c.args, n)
		}
	}
}

// === monitor ===

func TestMonitorValidatesIntervalAndDuration(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"top", "-a", "a1", "--interval", "abc"}, "--interval"},
		{[]string{"top", "-a", "a1", "--interval", "0"}, "--interval"},
		{[]string{"top", "-a", "a1", "--duration", "-1"}, "--duration"},
		{[]string{"top", "-a", "a1", "--interval", "999999"}, "--interval"},
	} {
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = callCLI(t, func() error { return cmdMonitor(fr.cfg(), c.args) }) })
		wantErr(t, "monitor", c.args, err, c.want)
		if n := len(fr.requests("POST", "/api/tasks")); n != 0 {
			t.Errorf("monitor %v: 参数不对就不该下发任务,实际下发了 %d 个", c.args, n)
		}
	}

	fr := newFakeRelay(t)
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusOK, `{"task_id":"m1","status":"pending"}`))
	fr.on("GET", "/api/events", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	var err error
	_ = captureStdout(t, func() { err = cmdMonitor(fr.cfg(), []string{"cpu", "-a", "a1", "--interval", "5", "--duration", "30"}) })
	if err != nil {
		t.Fatalf("monitor 不该报错: %v", err)
	}
	reqs := fr.requests("POST", "/api/tasks")
	if len(reqs) != 1 {
		t.Fatalf("应下发 1 个任务,实际 %d", len(reqs))
	}
	var body struct {
		AgentID string `json:"agent_id"`
		Timeout int    `json:"timeout"`
		Payload struct {
			Interval int      `json:"interval"`
			Duration int      `json:"duration"`
			Metrics  []string `json:"metrics"`
		} `json:"payload"`
	}
	_ = reqs[0].json(&body)
	if body.AgentID != "a1" || body.Payload.Interval != 5 || body.Payload.Duration != 30 || body.Timeout != 40 {
		t.Errorf("监测任务应是 a1 interval=5 duration=30 timeout=40,实际 %+v", body)
	}
}

// === file upload / download ===

// 分片 flag 写错(不是数字、0、负数)修前被静默忽略、按默认值继续传。
func TestFileCommandsValidateChunkFlags(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "local.bin")
	if err := os.WriteFile(local, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	origCS, origConc, origRetry := chunkSizeArg, concurrencyArg, chunkMaxRetryArg
	t.Cleanup(func() { chunkSizeArg, concurrencyArg, chunkMaxRetryArg = origCS, origConc, origRetry })
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--concurrency", "abc"}, "--concurrency"},
		{[]string{"--concurrency", "0"}, "--concurrency"},
		{[]string{"--concurrency", "-5"}, "--concurrency"},
		{[]string{"--chunk-size", "abc"}, "--chunk-size"},
		{[]string{"--chunk-size", "0"}, "--chunk-size"},
		{[]string{"--chunk-retry", "x"}, "--chunk-retry"},
		{[]string{"--chunk-retry", "0"}, "--chunk-retry"},
	} {
		up := append([]string{"-a", "a1", local, "remote.bin"}, c.args...)
		down := append([]string{"-a", "a1", "remote.bin", filepath.Join(dir, "dl.bin")}, c.args...)
		for _, x := range []struct {
			name string
			args []string
			run  func(config, []string) error
		}{{"file upload", up, fileUpload}, {"file download", down, fileDownload}} {
			fr := newFakeRelay(t)
			var err error
			_ = captureStdout(t, func() { err = callCLI(t, func() error { return x.run(fr.cfg(), x.args) }) })
			wantErr(t, x.name, x.args, err, c.want)
			if len(fr.reqs) != 0 {
				t.Errorf("%s %v: 参数不对就不该发任何请求,实际发了 %d 个", x.name, x.args, len(fr.reqs))
			}
		}
	}

	// 写对了照常生效
	fr := newFakeRelay(t)
	fr.on("POST", "/api/transfer/upload", jsonHandler(http.StatusOK, `{"error":"stop here"}`))
	var err error
	_ = captureStdout(t, func() {
		err = fileUpload(fr.cfg(), []string{"-a", "a1", local, "remote.bin", "--concurrency", "3", "--chunk-size", "5M", "--chunk-retry=7"})
	})
	if concurrencyArg != 3 || chunkSizeArg != 5*1024*1024 || chunkMaxRetryArg != 7 {
		t.Errorf("写对的分片 flag 应生效: concurrency=%d chunk-size=%d retry=%d (err=%v)", concurrencyArg, chunkSizeArg, chunkMaxRetryArg, err)
	}
}

// 写在子命令后面的 --relay / --token 修前被丢掉——连的是默认地址。
func TestFileCommandsApplyTrailingConnectionFlags(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "local.bin")
	if err := os.WriteFile(local, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	fr := newFakeRelay(t)
	fr.on("POST", "/api/transfer/upload", jsonHandler(http.StatusOK, `{"error":"stop here"}`))
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusServiceUnavailable, `{"error":"stop here"}`))
	cfg := config{relay: "http://127.0.0.1:9", token: "wrong"}
	for _, x := range []struct {
		name string
		run  func(config, []string) error
		args []string
	}{
		{"file upload", fileUpload, []string{"-a", "a1", local, "remote.bin", "--relay", fr.srv.URL, "--token", "tok-9"}},
		{"file download", fileDownload, []string{"-a", "a1", "remote.bin", filepath.Join(dir, "dl.bin"), "--relay", fr.srv.URL, "--token", "tok-9"}},
	} {
		fr.mu.Lock()
		fr.reqs = nil
		fr.mu.Unlock()
		var err error
		_ = captureStdout(t, func() { _ = callCLI(t, func() error { err = x.run(cfg, x.args); return nil }) })
		reqs := fr.requests("POST", "/api/")
		if len(reqs) == 0 {
			t.Errorf("%s: 尾随 --relay 指向假 Relay,请求却没到(err=%v)", x.name, err)
			continue
		}
		for _, r := range reqs {
			if got := r.Header.Get("Authorization"); got != "Bearer tok-9" {
				t.Errorf("%s %s: 尾随 --token 应生效: Authorization=%q", x.name, r.Path, got)
			}
		}
	}
}

// 不认识的参数、多余的位置参数修前被悄悄丢掉。
func TestFileCommandsRejectUnknownFlagsAndExtraPositionals(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "local.bin")
	if err := os.WriteFile(local, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	dl := filepath.Join(dir, "dl.bin")
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"file upload", []string{"-a", "a1", local, "remote.bin", "--chunk-szie", "5M"}, "未知参数"},
		{"file upload", []string{"-a", "a1", local, "remote.bin", "extra"}, "位置参数"},
		{"file upload", []string{"-a", "a1", local}, "用法"},
		{"file upload", []string{"-a", local, "remote.bin"}, "用法"}, // 少一个位置参数
		{"file download", []string{"-a", "a1", "remote.bin", dl, "--chunk-szie", "5M"}, "未知参数"},
		{"file download", []string{"-a", "a1", "remote.bin", dl, "extra"}, "位置参数"},
		{"file download", []string{"-a", "a1", "remote.bin"}, "用法"},
		{"file download", []string{"-a", "remote.bin", dl}, "用法"},
	} {
		run := fileUpload
		if c.name == "file download" {
			run = fileDownload
		}
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = callCLI(t, func() error { return run(fr.cfg(), c.args) }) })
		wantErr(t, c.name, c.args, err, c.want)
		if len(fr.reqs) != 0 {
			t.Errorf("%s %v: 参数不对就不该发任何请求,实际发了 %d 个", c.name, c.args, len(fr.reqs))
		}
	}
}

// === alert add ===

// `--gt` 的值被原样拼进 PowerShell 命令(写错了也「告警规则已创建」);--lt 与 --gt 同时给时 --lt 被丢。
func TestAlertAddValidatesThreshold(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--agent", "a1", "--metric", "cpu", "--gt", "90); calc;"}, "--gt"},
		{[]string{"--agent", "a1", "--metric", "cpu", "--gt", "abc"}, "--gt"},
		{[]string{"--agent", "a1", "--metric", "cpu", "--lt", "NaN"}, "--lt"},
		{[]string{"--agent", "a1", "--metric", "cpu", "--gt", "90", "--lt", "10"}, "二选一"},
		{[]string{"--agent", "a1", "--metric", "cpu", "--op", "bogus", "--gt", "90"}, "--op"},
	} {
		fr := newFakeRelay(t)
		fr.on("POST", "/api/crons", jsonHandler(http.StatusOK, `{"id":"c1"}`))
		var err error
		_ = captureStdout(t, func() { err = callCLI(t, func() error { return alertAdd(fr.cfg(), c.args) }) })
		wantErr(t, "alert add", c.args, err, c.want)
		if n := len(fr.requests("POST", "/api/crons")); n != 0 {
			t.Errorf("alert add %v: 参数不对就不该建规则,实际建了 %d 条", c.args, n)
		}
	}

	fr := newFakeRelay(t)
	fr.on("POST", "/api/crons", jsonHandler(http.StatusOK, `{"id":"c1"}`))
	var err error
	_ = captureStdout(t, func() {
		err = callCLI(t, func() error { return alertAdd(fr.cfg(), []string{"--agent", "a1", "--metric", "mem", "--lt", "10.5"}) })
	})
	if err != nil {
		t.Fatalf("alert add 不该报错: %v", err)
	}
	reqs := fr.requests("POST", "/api/crons")
	if len(reqs) != 1 {
		t.Fatalf("应建 1 条规则,实际 %d", len(reqs))
	}
	var rule cronRuleCLI
	_ = reqs[0].json(&rule)
	if rule.AgentID != "a1" || !strings.Contains(string(rule.Payload), " -lt 10.5)") {
		t.Errorf("规则应是 a1、阈值 10.5 按 < 比较,实际 %+v", rule)
	}
}

// net ping / trace / dns 的目标写成 [::1](与 net check 的写法一致):方括号是 host:port 里用来隔开端口的,
// ping / tracert / dig 不认——修前原样下发,ping [::1] 报「找不到主机」。现在还原成裸地址。
func TestNetHostCommandsAcceptBracketedIPv6(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(config, []string) error
	}{
		{"ping", netPing}, {"dns", netDNS}, {"trace", netTrace},
	} {
		for _, osName := range []string{"linux/amd64", "windows/amd64"} {
			fr, tasks := opsRelay(t, osName, opsOK("x\n"))
			if err := c.run(fr.cfg(), []string{"-a", "a1", "[::1]"}); err != nil {
				t.Errorf("net %s [::1] (%s) 不该报错: %v", c.name, osName, err)
				continue
			}
			got := tasks()
			if len(got) != 1 {
				t.Fatalf("net %s: 应下发 1 个任务,实际 %d", c.name, len(got))
			}
			if strings.Contains(got[0].Payload, "[::1]") || !strings.Contains(got[0].Payload, "::1") {
				t.Errorf("net %s (%s): 目标应是裸地址 ::1,实际 %s", c.name, osName, got[0].Payload)
			}
		}
	}
	// 方括号里不是 IP 的拒掉
	fr, _ := opsRelay(t, "linux/amd64", opsOK("x\n"))
	if err := netPing(fr.cfg(), []string{"-a", "a1", "[not-an-ip]"}); err == nil {
		t.Error("net ping [not-an-ip] 应报错")
	}
}

// === 其余还在用旧解析的命令:不认识的参数要报错 ===

func TestLegacyCommandsRejectUnknownFlags(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(config, []string) error
		args []string
	}{
		{"sysinfo", cmdSysinfo, []string{"-a", "a1", "--bogus"}},
		{"update rollback", updateRollback, []string{"-a", "a1", "--bogus"}},
		{"update push", updatePush, []string{"-a", "a1", "--version", "v9", "--bogus"}},
		{"diagnose", cmdDiagnose, []string{"-a", "a1", "--bogus"}},
		{"compare", cmdCompare, []string{"a1", "a2", "--bogus"}},
		{"history", cmdHistory, []string{"--bogus"}},
		{"inventory", cmdInventory, []string{"--bogus"}},
		{"rescue status", rescueStatus, []string{"-a", "a1", "--bogus"}},
		{"rescue restart", rescueRestart, []string{"-a", "a1", "--bogus"}},
		{"rescue rollback", rescueRollback, []string{"-a", "a1", "--bogus"}},
		{"rescue update", rescueUpdate, []string{"-a", "a1", "-v", "v9", "--bogus"}},
		{"deploy run", deployRun, []string{"pb.json", "--bogus"}},
		{"health-check", cmdHealthCheck, []string{"--bogus"}},
		{"group run", groupRun, []string{"--tag", "x", "-c", "dir", "--bogus"}},
		{"tag add", func(cfg config, args []string) error { return cmdTag(cfg, append([]string{"add"}, args...)) }, []string{"-a", "a1", "--bogus", "env=prod"}},
	} {
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = callCLI(t, func() error { return c.run(fr.cfg(), c.args) }) })
		wantErr(t, c.name, c.args, err, "未知参数")
	}
}

// history -n 写错修前悄悄用 100。
func TestHistoryLimitIsStrict(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-n", "abc"}, "-n"},
		{[]string{"-n", "0"}, "-n"},
		{[]string{"-n", "-1"}, "-n"},
	} {
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = callCLI(t, func() error { return cmdHistory(fr.cfg(), c.args) }) })
		wantErr(t, "history", c.args, err, c.want)
		if len(fr.requests("GET", "/api/tasks")) != 0 {
			t.Errorf("history %v: 参数不对就不该查任务,实际查了", c.args)
		}
	}
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks", jsonHandler(http.StatusOK, `{"tasks":[],"count":0}`))
	var err error
	_ = captureStdout(t, func() { err = cmdHistory(fr.cfg(), []string{"-n", "5"}) })
	if err != nil {
		t.Fatalf("history 不该报错: %v", err)
	}
	if reqs := fr.requests("GET", "/api/tasks"); len(reqs) != 1 || reqs[0].Query.Get("limit") != "5" {
		t.Errorf("history -n 5 应按 limit=5 查,实际 %+v", reqs)
	}
}

// tag add / remove 的位置参数是键(-a 的值不算);没给键、add 给了不带值的键要报错。
func TestTagArgsSeparateFlagsFromKeys(t *testing.T) {
	agent, keys, err := tagArgs([]string{"-a", "a1", "env=prod", "tier=web"}, true)
	if err != nil || agent != "a1" || strings.Join(keys, ",") != "env,tier" {
		t.Errorf("tag add -a a1 env=prod tier=web → a1 [env tier],实际 %q %v %v", agent, keys, err)
	}
	if _, _, err := tagArgs([]string{"-a", "a1"}, true); err == nil {
		t.Error("tag add 没给键应报错")
	}
	if _, _, err := tagArgs([]string{"-a", "a1", "tier"}, true); err == nil {
		t.Error("tag add 的键不带值应报错")
	}
	agent, keys, err = tagArgs([]string{"env", "-a=a1"}, false)
	if err != nil || agent != "a1" || len(keys) != 1 || keys[0] != "env" {
		t.Errorf("tag remove env -a=a1 → a1 [env],实际 %q %v %v", agent, keys, err)
	}
}

// deploy init:flag 写在名称前后都行;模板名不对、名称多了都要报错。
func TestDeployInitParsesFlagsOnEitherSideOfTheName(t *testing.T) {
	dir := t.TempDir()
	// flag 写在名称前后都行,生成的模板跟着 --template 走(修前靠一个手写的 reorderInitArgs 把 flag 挪到
	// 名称前面兜着;现在统一走 parseArgsSpec,重排函数删掉)
	for _, c := range []struct {
		args []string
		want string // 生成之后打印的模板名
	}{
		{[]string{"node", "--template", "zip-node", "-o", filepath.Join(dir, "a.pb.json")}, "模板 zip-node"},
		{[]string{"--template", "zip-node", "-o", filepath.Join(dir, "b.pb.json"), "node"}, "模板 zip-node"},
		{[]string{"--template=basic", "node", "--o", filepath.Join(dir, "c.pb.json")}, "模板 basic"},
	} {
		var err error
		out := captureStdout(t, func() { err = deployInit(c.args) })
		if err != nil || !strings.Contains(out, c.want) {
			t.Errorf("deploy init %v: 应按「%s」生成,实际 %v %q", c.args, c.want, err, firstLine(out))
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"node", "--template", "nope"}, "模板"},
		{[]string{"node", "extra"}, "位置参数"},
		{[]string{"node", "--bogus"}, "bogus"},
	} {
		if err := deployInit(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("deploy init %v: 应报错(提到 %s),实际 %v", c.args, c.want, err)
		}
	}
}
