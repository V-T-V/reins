package main

// 第四轮第三批里顺带改掉的行为(不属于「旧参数解析」那一族,同样先红后绿):
//   - update rollback 下发一句 Write-Output 就显示成功
//   - update push -f 传完再去拉版本列表、取第一项
//   - exec 全部失败时退出码 0;rescue 等到远端失败也退出码 0
//   - 通用的 sh 命令只认 linux 前缀,macOS 的 Agent 被发 powershell 任务
//   - inventory --format 写错悄悄按 json;health-check --schedule 在 Linux Agent 上建 PowerShell 巡检规则、
//     创建失败退出码仍是 0;compare 采集失败不说原因;rescue 多出来的位置参数被悄悄忽略
//   - deploy batch 在帮助和 README 里写着,却从来没有接进 cmdDeploy;只写 target_tag 的 playbook 校验放行、
//     到第一步才失败;deploy run / validate 多出来的参数被悄悄忽略
//   - Relay 回 403(策略 / 权限拒绝)退出码是 1,help 里写的「5=策略拦截」只在文件传输被拒时成立
//
// 每条测试都对修前的代码(5f2e111)红过;注明「修前就报错、留着当覆盖」的除外。

import (
	"encoding/json"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// === update ===

// update rollback 修前打印「手动回滚」并下发一句 Write-Output 'rollback triggered'——什么都没回滚。
// 现在如实报「尚未实现」,不发任何请求。
func TestUpdateRollbackIsHonest(t *testing.T) {
	fr := newFakeRelay(t)
	var err error
	_ = captureStdout(t, func() { err = callCLI(t, func() error { return updateRollback(fr.cfg(), []string{"-a", "a1"}) }) })
	wantErr(t, "update rollback", []string{"-a", "a1"}, err, "尚未实现")
	if n := len(fr.requests("POST", "/api/")); n != 0 {
		t.Errorf("update rollback 不该下发任何任务(修前下发了一句 Write-Output 就显示成功),实际 %d 个", n)
	}
	// 缺 -a、多位置参数、未知 flag 都是错
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "用法"},
		{[]string{"a1"}, "用法"},
		{[]string{"-a", "a1", "extra"}, "用法"},
		{[]string{"-a", "a1", "--force"}, "未知参数"},
	} {
		err := updateRollback(fr.cfg(), c.args)
		wantErr(t, "update rollback", c.args, err, c.want)
	}
}

// update push -f:版本号取上传响应里的那个(没给 --version 时是 Relay 自动生成的)。
// 修前传完再去拉版本列表取第一项——列表最新在前,别的版本刚传过就推错版本;列表拉失败也不报错。
func TestUpdatePushUsesTheUploadedVersion(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agent.exe")
	if err := os.WriteFile(bin, []byte("fake binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		args     []string
		uploaded string
		want     string
	}{
		{"没给 --version:用上传响应里的版本", nil, "vAuto-7", "vAuto-7"},
		{"给了 --version:上传和下发是同一个", []string{"--version", "v9.9.9"}, "v9.9.9", "v9.9.9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fr := newFakeRelay(t)
			fr.on("POST", "/api/updates/upload", jsonHandler(http.StatusOK, `{"version":"`+c.uploaded+`","sha256":"abc","message":"uploaded"}`))
			// 列表里的第一项故意不是刚传的那个
			fr.on("GET", "/api/updates", jsonHandler(http.StatusOK, `{"versions":[{"version":"v0.0.1"}],"count":1,"enabled":true}`))
			fr.on("POST", "/api/updates/apply", jsonHandler(http.StatusOK, `{"agent_id":"a1","task_id":"t1","version":"`+c.uploaded+`","old_version":"v0.0.0","message":"ok"}`))
			args := append([]string{"-a", "a1", "-f", bin}, c.args...)
			var err error
			_ = captureStdout(t, func() { err = updatePush(fr.cfg(), args) })
			if err != nil {
				t.Fatalf("update push %v: 不该报错: %v", args, err)
			}
			applies := fr.requests("POST", "/api/updates/apply")
			if len(applies) != 1 {
				t.Fatalf("apply 请求应恰好 1 个,实际 %d", len(applies))
			}
			var body map[string]any
			if err := applies[0].json(&body); err != nil {
				t.Fatal(err)
			}
			if body["version"] != c.want {
				t.Errorf("下发的版本应是 %s(上传响应里的那个),实际 %v", c.want, body["version"])
			}
			if n := len(fr.requests("GET", "/api/updates")); n != 0 {
				t.Errorf("不该再去拉版本列表(修前取列表第一项),实际 %d 次", n)
			}
		})
	}
}

// === exec ===

// exec 的退出码:Agent 上执行失败 → 2(修前一律 0,脚本里发现不了);成功 → 0。
func TestExecReturnsFailureWhenAgentsFail(t *testing.T) {
	for _, c := range []struct {
		name  string
		reply opsReply
		want  int
	}{
		{"执行成功", opsOK("hi"), exitOK},
		{"执行失败", opsReply{ok: false, errMsg: "boom"}, exitTaskFail},
	} {
		fr, _ := opsRelay(t, "windows/amd64", c.reply)
		var err error
		_ = captureStdout(t, func() { err = cmdExec(fr.cfg(), []string{"-a", "a1", "-c", "Write-Output hi"}) })
		if got := exitCodeOf(err); got != c.want {
			t.Errorf("%s: 退出码应是 %d,实际 %d(%v)", c.name, c.want, got, err)
		}
	}
}

// === 命令的平台判断 ===

// 通用的 sh 命令(结束进程、建目录、tail、改配置、脚本语言推断):PowerShell 执行器只在 Windows 的 Agent 上
// 注册,其余已知平台(Linux / macOS)都该发 script 任务。修前只认 linux 前缀,macOS 的 Agent 被发 powershell
// 任务、被拒。用到 /proc / systemd 的命令(体检、服务管理、进程守护、诊断、对比)只认 Linux,不在其列。
func TestGenericShCommandsTreatEveryNonWindowsAgentAsSh(t *testing.T) {
	for _, c := range []struct{ osName, taskType string }{
		{"windows/amd64", "powershell"},
		{"linux/amd64", "script"},
		{"darwin/arm64", "script"},
	} {
		fr, tasks := opsRelay(t, c.osName, opsOK(""))
		var err error
		_ = captureStdout(t, func() { err = cmdProc(fr.cfg(), []string{"kill", "-a", "a1", "4242"}) })
		if err != nil {
			t.Errorf("proc kill(%s): 不该报错: %v", c.osName, err)
			continue
		}
		got := tasks()
		if len(got) != 1 || got[0].Type != c.taskType {
			t.Errorf("proc kill(%s): 应下发 1 个 %s 任务,实际 %v", c.osName, c.taskType, got)
		}
	}
}

// sysinfo 的 sh 版依赖 /proc:Linux 的 Agent 发 script 任务,Windows 的 Agent 发 powershell 任务。
// macOS 维持原行为(powershell 任务,被 Agent 拒绝)——macOS Agent 没验证过,这里钉住的是「没有悄悄改成
// 发 Linux 脚本」:通用的 sh 命令放宽到了所有非 Windows 平台,用到 /proc / systemd 的没有。
func TestSysinfoDispatch(t *testing.T) {
	for _, c := range []struct{ osName, taskType string }{
		{"windows/amd64", "powershell"},
		{"linux/amd64", "script"},
		{"darwin/arm64", "powershell"},
	} {
		fr, tasks := opsRelay(t, c.osName, opsOK("{}"))
		var err error
		_ = captureStdout(t, func() { err = cmdSysinfo(fr.cfg(), []string{"-a", "a1"}) })
		if err != nil {
			t.Errorf("sysinfo(%s): 不该报错: %v", c.osName, err)
			continue
		}
		got := tasks()
		if len(got) != 1 || got[0].Type != c.taskType {
			t.Errorf("sysinfo(%s): 应下发 1 个 %s 任务,实际 %v", c.osName, c.taskType, got)
		}
	}
}

// === inventory / health-check / compare / deploy batch / rescue ===

// inventory --format 写错了要报错(修前悄悄按 json 输出)。
func TestInventoryFormatIsValidated(t *testing.T) {
	fr := newFakeRelay(t)
	var err error
	_ = captureStdout(t, func() { err = cmdInventory(fr.cfg(), []string{"--format", "xml"}) })
	wantErr(t, "inventory", []string{"--format", "xml"}, err, "--format")

	out := captureStdout(t, func() { err = cmdInventory(fr.cfg(), []string{"--format", "csv"}) })
	if err != nil {
		t.Fatalf("inventory --format csv: 不该报错: %v", err)
	}
	if !strings.HasPrefix(out, "agent_id,") {
		t.Errorf("inventory --format csv 应输出 CSV 表头,实际 %q", firstLine(out))
	}
}

// health-check --schedule:巡检脚本是 PowerShell,只在 Windows 的 Agent 上建规则(其余如实跳过);
// 创建失败时退出码 2(修前一律 0)。
func TestHealthCheckScheduleSkipsNonWindowsAndReportsFailures(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, `{"agents":[`+
		`{"agent_id":"w1","os":"windows/amd64","tags":{}},`+
		`{"agent_id":"l1","os":"linux/amd64","tags":{}}],"count":2}`))
	var mu sync.Mutex
	var forAgents []string
	fr.on("POST", "/api/crons", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AgentID string `json:"agent_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		forAgents = append(forAgents, body.AgentID)
		mu.Unlock()
		// w1 建失败,l1(不该被建)要是来了就让它成功
		if body.AgentID == "w1" {
			jsonHandler(http.StatusInternalServerError, `{"error":"db locked"}`)(w, r)
			return
		}
		jsonHandler(http.StatusOK, `{"id":"c1"}`)(w, r)
	})

	var err error
	_ = captureStdout(t, func() { err = cmdHealthCheck(fr.cfg(), []string{"--schedule", "*/5 * * * *"}) })
	mu.Lock()
	defer mu.Unlock()
	if len(forAgents) != 1 || forAgents[0] != "w1" {
		t.Errorf("应只给 Windows 的 w1 建巡检规则,实际给了 %v", forAgents)
	}
	if got := exitCodeOf(err); got != exitTaskFail {
		t.Errorf("w1 的规则创建失败,退出码应是 %d,实际 %d(%v)", exitTaskFail, got, err)
	}
}

// compare:采集失败时说出是哪个 Agent、为什么(修前把采集的错误丢掉,只说一句「采集失败」)。
func TestCompareReportsWhyCollectionFailed(t *testing.T) {
	fr := newFakeRelay(t) // /api/tasks 没挂 → 404 not found
	var err error
	_ = captureStdout(t, func() { err = cmdCompare(fr.cfg(), []string{"a1", "ghost"}) })
	if err == nil {
		t.Fatal("compare: 采集失败时应报错")
	}
	for _, want := range []string{"采集失败", "a1 与 ghost", "not found"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("compare 的错误应提到 %q,实际 %v", want, err)
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"a1"}, "用法"},
		{[]string{"a1", "a2", "a3"}, "用法"},
		{[]string{"a1", "a2", "--bogus"}, "未知参数"},
	} {
		err := cmdCompare(fr.cfg(), c.args)
		wantErr(t, "compare", c.args, err, c.want)
	}
}

// playbookTagOnly 是一份只写了 target_tag 的 playbook(steps 由调用方给)。
func playbookTagOnly(steps ...map[string]any) map[string]any {
	return map[string]any{"name": "x", "target_tag": "env=prod", "steps": steps}
}

// playbookSingle 是一份写了 target 的单 Agent playbook。
func playbookSingle() map[string]any {
	return map[string]any{"name": "x", "target": "a1", "steps": []map[string]any{{"name": "s", "action": "exec", "cmd": "Write-Output hi"}}}
}

// deploy batch 在帮助和 README 里写着「多 Agent 并行部署」,却从来没有接进 cmdDeploy(修前敲下去是
// 「未知 deploy 子命令」);仓里那个 cmdDeployBatch 是半成品,已删除。现在如实报「尚未实现」,不发请求。
func TestDeployBatchIsHonest(t *testing.T) {
	fr := newFakeRelay(t)
	var err error
	_ = captureStdout(t, func() { err = cmdDeploy(fr.cfg(), []string{"batch", "pb.json", "--tag", "env=prod"}) })
	wantErr(t, "deploy batch", []string{"pb.json", "--tag", "env=prod"}, err, "尚未实现")
	if n := len(fr.reqs); n != 0 {
		t.Errorf("deploy batch 不该发任何请求,实际 %d 个", n)
	}
}

// playbook 只写 target_tag:校验就该拦下。修前校验放行、deploy validate 打印「校验通过」,deploy run
// 要到第一步才失败(exec 步骤报「暂不支持」,upload 步骤把 agent_id 留空发出去)。
func TestDeployTagOnlyPlaybookIsRejectedUpfront(t *testing.T) {
	for _, step := range []map[string]any{
		{"name": "s", "action": "exec", "cmd": "Write-Output hi"},
		{"name": "s", "action": "upload", "src": "a.bin", "dst": "b.bin"},
	} {
		pb := writePlaybook(t, playbookTagOnly(step))
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = deployRun(fr.cfg(), []string{pb}) })
		wantErr(t, "deploy run(只写 target_tag)", nil, err, "按标签批量部署尚未实现")
		_ = captureStdout(t, func() { err = deployValidate(fr.cfg(), []string{pb}) })
		wantErr(t, "deploy validate(只写 target_tag)", nil, err, "按标签批量部署尚未实现")
		if n := len(fr.reqs); n != 0 {
			t.Errorf("只写 target_tag 的 playbook(%v):校验拦下之前不该发任何请求,实际 %d 个", step["action"], n)
		}
	}
	// 写了 target 的照常通过
	fr := newFakeRelay(t)
	pb := writePlaybook(t, playbookSingle())
	var err error
	out := captureStdout(t, func() { err = deployValidate(fr.cfg(), []string{pb}) })
	if err != nil || !strings.Contains(out, "校验通过") {
		t.Errorf("写了 target 的 playbook 应校验通过: %v %q", err, firstLine(out))
	}
}

// deploy run / validate 的参数:恰好一个位置参数,不认识的 flag 报错;--dry-run 写在文件前后都行(修前 args[0]
// 就是文件:--dry-run 在前会被当成文件名,多出来的参数被悄悄忽略)。
func TestDeployRunValidateParseArgs(t *testing.T) {
	pb := writePlaybook(t, playbookSingle())
	for _, c := range []struct {
		fn   func(config, []string) error
		args []string
		want string
	}{
		{deployRun, []string{"--bogus", pb}, "未知参数"},
		{deployRun, []string{pb, "extra.json"}, "位置参数"},
		{deployRun, []string{pb, "--dry-run", "extra"}, "位置参数"},
		{deployRun, nil, "用法"},
		{deployValidate, []string{pb, "--dry-run"}, "未知参数"},
		{deployValidate, []string{pb, "extra.json"}, "位置参数"},
		{deployValidate, nil, "用法"},
	} {
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = c.fn(fr.cfg(), c.args) })
		wantErr(t, "deploy", c.args, err, c.want)
		if n := len(fr.reqs); n != 0 {
			t.Errorf("deploy %v: 参数不对就不该发请求,实际 %d 个", c.args, n)
		}
	}
	for _, args := range [][]string{{pb, "--dry-run"}, {"--dry-run", pb}, {pb, "-n"}} {
		fr := newFakeRelay(t)
		var err error
		out := captureStdout(t, func() { err = deployRun(fr.cfg(), args) })
		if err != nil || !strings.Contains(out, "dry-run=true") {
			t.Errorf("deploy run %v: 应按 dry-run 走完,实际 %v %q", args, err, firstLine(out))
		}
		if n := len(fr.requests("POST", "/api/")); n != 0 {
			t.Errorf("deploy run %v: dry-run 不该下发任何东西,实际 %d 个", args, n)
		}
	}
}

// rescue:多出来的位置参数、未知 flag 都是用法错,不发请求(修前悄悄忽略、照常下发)。
// 「update 缺 -a / -v」两条修前就报错,留着当覆盖。
func TestRescueRejectsExtraPositionals(t *testing.T) {
	for _, c := range []struct {
		name string
		fn   func(config, []string) error
		args []string
		want string
	}{
		{"restart", rescueRestart, []string{"-a", "master", "extra"}, "用法"},
		{"rollback", rescueRollback, []string{"-a", "master", "extra"}, "用法"},
		{"status", rescueStatus, []string{"-a", "master", "extra"}, "用法"},
		{"update 缺 -v", rescueUpdate, []string{"-a", "slave"}, "用法"},
		{"update 缺 -a", rescueUpdate, []string{"-v", "1.2.3"}, "用法"},
		{"update 多位置参数", rescueUpdate, []string{"-a", "slave", "-v", "1.2.3", "extra"}, "用法"},
		{"update 未知 flag", rescueUpdate, []string{"-a", "slave", "-v", "1.2.3", "--force"}, "未知参数"},
	} {
		fr := newFakeRelay(t)
		var err error
		_ = captureStdout(t, func() { err = c.fn(fr.cfg(), c.args) })
		wantErr(t, "rescue "+c.name, c.args, err, c.want)
		if n := len(fr.reqs); n != 0 {
			t.Errorf("rescue %s %v: 不该发任何请求,实际 %d 个", c.name, c.args, n)
		}
	}
}

// rescue restart / rollback:远端任务失败时退出码 2。修前 runRescuePS 等到结果就返回 nil——
// 从服务起不来、没有备份,CLI 的退出码都是 0。
func TestRescueReportsRemoteFailure(t *testing.T) {
	for _, c := range []struct {
		name    string
		success bool
		want    int
	}{
		{"远端成功", true, exitOK},
		{"远端失败(服务起不来)", false, exitTaskFail},
	} {
		t.Run(c.name, func(t *testing.T) {
			fr := newFakeRelay(t)
			status := "failed"
			if c.success {
				status = "completed"
			}
			fr.on("POST", "/api/tasks", func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					TaskID string `json:"task_id"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				jsonHandler(http.StatusOK, `{"task_id":"`+body.TaskID+`","status":"dispatched"}`)(w, r)
			})
			fr.onPrefix("GET", "/api/tasks/", func(w http.ResponseWriter, r *http.Request) {
				id := path.Base(r.URL.Path)
				jsonHandler(http.StatusOK, `{"task":{"task_id":"`+id+`","status":"`+status+`"},`+
					`"result":{"task_id":"`+id+`","success":`+strconv.FormatBool(c.success)+`,"stdout":"RESTART_FAILED: STATE : 1 STOPPED","exit_code":1}}`)(w, r)
			})
			var err error
			_ = captureStdout(t, func() { err = rescueRestart(fr.cfg(), []string{"-a", "master"}) })
			if got := exitCodeOf(err); got != c.want {
				t.Errorf("退出码应是 %d,实际 %d(%v)", c.want, got, err)
			}
		})
	}
}

// 布尔 flag(--force、-y)不带值:写了别的值要报错(修前悄悄忽略);写了 =false 与不写一样。
func TestBoolFlagsAreStrict(t *testing.T) {
	fr := newFakeRelay(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-a", "a1", "--version", "v9", "--force=maybe"}, "不带值"},
		{[]string{"-a", "a1", "--version", "v9", "--force", "true"}, "位置参数"},
	} {
		err := updatePush(fr.cfg(), c.args)
		wantErr(t, "update push", c.args, err, c.want)
	}
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"-a", "a1", "--version", "v9"}, false},
		{[]string{"-a", "a1", "--version", "v9", "--force"}, true},
		{[]string{"-a", "a1", "--version", "v9", "--force=true"}, true},
		{[]string{"-a", "a1", "--version", "v9", "--force=FALSE"}, false},
	} {
		fr := newFakeRelay(t)
		fr.on("POST", "/api/updates/apply", jsonHandler(http.StatusOK, `{"agent_id":"a1","task_id":"t1","version":"v9","message":"ok"}`))
		var err error
		_ = captureStdout(t, func() { err = updatePush(fr.cfg(), c.args) })
		if err != nil {
			t.Errorf("update push %v: 不该报错: %v", c.args, err)
			continue
		}
		applies := fr.requests("POST", "/api/updates/apply")
		if len(applies) != 1 {
			t.Fatalf("update push %v: apply 请求应恰好 1 个,实际 %d", c.args, len(applies))
		}
		var body map[string]any
		if err := applies[0].json(&body); err != nil {
			t.Fatal(err)
		}
		if body["force"] != c.want {
			t.Errorf("update push %v: 请求体 force 应为 %v,实际 %v", c.args, c.want, body["force"])
		}
	}
}

// Relay 回 403(命令策略、电源操作的标签白名单、角色 / 租户边界)→ 退出码 5「策略拦截」,与 help 里写的一致。
// 修前 apiGet / apiPost 对所有 4xx 都回普通 error(退出码 1),退出码 5 只有文件传输被 Agent 拒绝时才会出现。
// 其余状态码不变;错误文案不变。
func TestRelayForbiddenIsPolicyBlocked(t *testing.T) {
	for _, c := range []struct {
		name   string
		method string
		path   string
		run    func(config) error
		status int
		want   int
	}{
		{"POST /api/power 403", "POST", "/api/power", func(cfg config) error { return cmdPower(cfg, []string{"shutdown", "-a", "a1", "--yes"}) }, http.StatusForbidden, exitBlocked},
		{"POST /api/power 404(Agent 不在线)", "POST", "/api/power", func(cfg config) error { return cmdPower(cfg, []string{"shutdown", "-a", "a1", "--yes"}) }, http.StatusNotFound, exitGeneric},
		{"POST /api/power 500", "POST", "/api/power", func(cfg config) error { return cmdPower(cfg, []string{"shutdown", "-a", "a1", "--yes"}) }, http.StatusInternalServerError, exitGeneric},
		{"GET /api/agents 403", "GET", "/api/agents", func(cfg config) error { return cmdInventory(cfg, nil) }, http.StatusForbidden, exitBlocked},
		{"GET /api/agents 401", "GET", "/api/agents", func(cfg config) error { return cmdInventory(cfg, nil) }, http.StatusUnauthorized, exitGeneric},
	} {
		fr := newFakeRelay(t)
		fr.on(c.method, c.path, jsonHandler(c.status, `{"error":"denied by policy"}`))
		var err error
		_ = captureStdout(t, func() { err = c.run(fr.cfg()) })
		if err == nil || !strings.Contains(err.Error(), "denied by policy") {
			t.Errorf("%s: 应带着 Relay 的原文报错,实际 %v", c.name, err)
			continue
		}
		if got := exitCodeOf(err); got != c.want {
			t.Errorf("%s: 退出码应是 %d,实际 %d(%v)", c.name, c.want, got, err)
		}
	}
}

// firstLine 取输出第一行(报错时打印用)。
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
