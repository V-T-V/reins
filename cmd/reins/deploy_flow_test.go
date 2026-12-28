package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writePlaybook 在临时目录写一份 playbook 并返回路径。
func writePlaybook(t *testing.T, pb map[string]any) string {
	t.Helper()
	b, err := json.Marshal(pb)
	if err != nil {
		t.Fatalf("序列化 playbook: %v", err)
	}
	path := filepath.Join(t.TempDir(), "playbook.json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("写 playbook: %v", err)
	}
	return path
}

// TestWaitResultClearsStaleTaskFailed 实证(修前红):waitResult 的轮询分支只在失败时把全局
// taskFailed 置真,任务成功时不清零——同进程里上一次失败的标记会一直留着。
func TestWaitResultClearsStaleTaskFailed(t *testing.T) {
	fr := newFakeRelay(t)
	taskFailed = true
	fr.on("GET", "/api/tasks/t-ok", jsonHandler(http.StatusOK,
		`{"task":{"status":"completed"},"result":{"task_id":"t-ok","success":true,"exit_code":0}}`))
	done, _ := waitResult(t.Context(), fr.cfg(), "t-ok", 5)
	if !done {
		t.Fatal("任务应到达终态")
	}
	if taskFailed {
		t.Error("任务成功后 taskFailed 仍为 true(继承了上一次失败的标记)")
	}
}

// TestDeployStepRetryNotPoisonedByStaleTaskFailed 实证(修前红):playbook 的 retry 对 exec /
// script 步骤形同虚设——第一次尝试失败把全局 taskFailed 置真,重试成功后轮询分支不清零,
// runTaskSync 仍判「任务失败」,部署以「步骤失败」中止。
func TestDeployStepRetryNotPoisonedByStaleTaskFailed(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusOK, `{"task_id":"x","status":"dispatched","agent_id":"a1"}`))
	polls := 0
	fr.onPrefix("GET", "/api/tasks/", func(w http.ResponseWriter, _ *http.Request) {
		polls++
		if polls == 1 {
			_, _ = w.Write([]byte(`{"task":{"status":"failed"},"result":{"task_id":"x","success":false,"exit_code":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"task":{"status":"completed"},"result":{"task_id":"x","success":true,"exit_code":0}}`))
	})
	path := writePlaybook(t, map[string]any{
		"name": "retry-demo", "target": "a1",
		"steps": []map[string]any{{"name": "flake", "action": "exec", "cmd": "Get-Date", "retry": 1, "delay": "10ms"}},
	})

	var err error
	out := captureStdout(t, func() {
		err = deployRun(fr.cfg(), []string{path})
	})
	if err != nil {
		t.Fatalf("第一次失败、重试成功,部署应完成,实际 %v\n输出:\n%s", err, out)
	}
	if polls != 2 {
		t.Errorf("应恰好轮询到 1 次失败 + 1 次成功,实际轮询 %d 次", polls)
	}
	if !strings.Contains(out, "重试 1/1") || !strings.Contains(out, "部署完成") {
		t.Errorf("输出应体现重试后完成,实际:\n%s", out)
	}
}

// TestDeployRunStopsWhenRetriesExhausted 对照:重试用尽后仍失败,部署以退出码 2 中止,
// 后续步骤不再执行。
func TestDeployRunStopsWhenRetriesExhausted(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	fr.on("POST", "/api/tasks", jsonHandler(http.StatusOK, `{"task_id":"x","status":"dispatched","agent_id":"a1"}`))
	fr.onPrefix("GET", "/api/tasks/", jsonHandler(http.StatusOK,
		`{"task":{"status":"failed"},"result":{"task_id":"x","success":false,"exit_code":1,"error":"boom"}}`))
	path := writePlaybook(t, map[string]any{
		"name": "always-fails", "target": "a1",
		"steps": []map[string]any{
			{"name": "bad", "action": "exec", "cmd": "Get-Date", "retry": 1, "delay": "10ms"},
			{"name": "never", "action": "exec", "cmd": "Get-Date"},
		},
	})

	var err error
	_ = captureStdout(t, func() {
		err = deployRun(fr.cfg(), []string{path})
	})
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Errorf("重试用尽应退出码 2,实际 %d (%v)", code, err)
	}
	if n := len(fr.requests("POST", "/api/tasks")); n != 2 {
		t.Errorf("应只下发第 1 步的 2 次尝试,第 2 步不再执行,实际提交 %d 次", n)
	}
}

// TestDeployDryRunSubmitsNothing:dry-run 只打印计划,不向 Relay 发任何请求。
func TestDeployDryRunSubmitsNothing(t *testing.T) {
	fr := newFakeRelay(t)
	path := writePlaybook(t, map[string]any{
		"name": "plan", "target": "a1", "workspace": "C:/srv/app",
		"vars": map[string]string{"ver": "2"},
		"steps": []map[string]any{
			{"name": "up", "action": "upload", "src": "app.zip", "dst": "app.zip"},
			{"name": "run", "action": "exec", "cmd": "Write-Output ${ver}"},
			{"name": "ps1", "action": "script", "script": "x.ps1", "lang": "ps1"},
		},
	})
	var err error
	out := captureStdout(t, func() {
		err = deployRun(fr.cfg(), []string{path, "--dry-run"})
	})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	for _, want := range []string{"(dry-run) upload app.zip", "(dry-run) exec: Write-Output 2", "(dry-run) script x.ps1 (ps1)"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run 输出应含 %q,实际:\n%s", want, out)
		}
	}
	if len(fr.reqs) != 0 {
		t.Errorf("dry-run 不应向 Relay 发请求,实际 %d 条", len(fr.reqs))
	}
}

// TestDeployValidateCatchesBrokenSteps 实证(修前红):`deploy validate` 此前只做 JSON 反序列化
// 就打印「✅ playbook 校验通过」——缺 target、未知 action、exec 缺 cmd、upload 缺 src/dst
// 这些一跑就炸的问题全放行。修后逐项报出并以非零退出。
func TestDeployValidateCatchesBrokenSteps(t *testing.T) {
	fr := newFakeRelay(t)
	if err := deployValidate(fr.cfg(), nil); err == nil {
		t.Error("缺 playbook 路径应报错")
	}

	broken := writePlaybook(t, map[string]any{
		"name": "broken",
		"steps": []map[string]any{
			{"name": "no-cmd", "action": "exec"},
			{"name": "teleport", "action": "teleport"},
			{"name": "no-src", "action": "upload", "dst": "x"},
			{"name": "no-script", "action": "script"},
			{"name": "bad-delay", "action": "exec", "cmd": "x", "delay": "soon"},
			{"name": "neg-retry", "action": "exec", "cmd": "x", "retry": -1},
		},
	})
	var err error
	_ = captureStdout(t, func() {
		err = deployValidate(fr.cfg(), []string{broken})
	})
	if err == nil || exitCodeOf(err) != exitGeneric {
		t.Fatalf("缺 target 且 6 个步骤各有问题,validate 应退出码 1,实际 %d (%v)", exitCodeOf(err), err)
	}
	msg := err.Error()
	for _, want := range []string{"target", "no-cmd", "teleport", "no-src", "no-script", "bad-delay", "neg-retry"} {
		if !strings.Contains(msg, want) {
			t.Errorf("validate 的报错应点名 %q,实际:\n%s", want, msg)
		}
	}
	if len(fr.reqs) != 0 {
		t.Errorf("validate 不应向 Relay 发请求,实际 %d 条", len(fr.reqs))
	}

	ok := writePlaybook(t, map[string]any{
		"name": "fine", "target": "a1",
		"steps": []map[string]any{
			{"name": "a", "action": "exec", "cmd": "Get-Date", "retry": 2, "timeout": 300},
			{"name": "b", "action": "upload", "src": "a.zip", "dst": "a.zip"},
			{"name": "c", "action": "script", "script": "x.ps1", "lang": "bat"},
		},
	})
	var out string
	err = func() error {
		var e error
		out = captureStdout(t, func() { e = deployValidate(fr.cfg(), []string{ok}) })
		return e
	}()
	if err != nil {
		t.Fatalf("完好的 playbook 应通过: %v", err)
	}
	for _, want := range []string{"校验通过", "目标: a1", "步骤: 3 步", "[exec] a (timeout=300s) (retry=2)", "[upload] b", "[script] c"} {
		if !strings.Contains(out, want) {
			t.Errorf("validate 输出应含 %q,实际:\n%s", want, out)
		}
	}
}

// TestDeployRunRejectsBrokenPlaybookBeforeAnyStep:第 2 步 action 写错时,第 1 步也不该被执行。
func TestDeployRunRejectsBrokenPlaybookBeforeAnyStep(t *testing.T) {
	fr := newFakeRelay(t)
	withCacheDir(t)
	path := writePlaybook(t, map[string]any{
		"name": "late-typo", "target": "a1",
		"steps": []map[string]any{
			{"name": "fine", "action": "exec", "cmd": "Get-Date"},
			{"name": "typo", "action": "exe"},
		},
	})
	err := deployRun(fr.cfg(), []string{path})
	if exitCodeOf(err) != exitGeneric || !strings.Contains(err.Error(), "typo: 未知 action") {
		t.Errorf("应在执行前报出第 2 步的问题,实际 %d (%v)", exitCodeOf(err), err)
	}
	if n := len(fr.requests("POST", "/api/tasks")); n != 0 {
		t.Errorf("有问题的 playbook 不应下发任何任务,实际 %d 个", n)
	}
}

// TestSubstituteVarsDeterministic:变量值里含另一个变量的占位符时,结果不随 map 迭代序变化,
// 也不会被递归展开。
func TestSubstituteVarsDeterministic(t *testing.T) {
	vars := map[string]string{"a": "${b}", "b": "x", "c": "", "d.e": "dot"}
	for i := 0; i < 20; i++ {
		if got := substituteVars("${a} ${b} ${c}|${d.e}|${nope}", vars); got != "${b} x |dot|${nope}" {
			t.Fatalf("第 %d 次: got %q", i, got)
		}
	}
	if substituteVars("${a}", nil) != "${a}" || substituteVars("", vars) != "" {
		t.Error("无变量 / 空串应原样返回")
	}
}

func TestLoadPlaybookErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte(`{"name":`), 0o644)
	if _, err := loadPlaybook(bad); err == nil {
		t.Error("坏 JSON 应报错")
	}
	if _, err := loadPlaybook(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("不存在的文件应报错")
	}
}
