package main

// config set 的脚本在真实 shell 里执行(`sh <临时文件>`,与 Agent 的调用方式一致;Windows 上是
// Git Bash 的 sh,Linux 上是 dash),以及 CLI 这一侧对任务失败的如实上报。

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runShell 和 Agent 的 script 执行器是同一种调用(executors/script.go):写临时文件、`sh <文件>`。
// Linux 上 /bin/sh 是 dash——`bash -c` 跑得过的脚本未必是 POSIX 的(数组、[[ ]]、${x//}、
// echo -e、process substitution 在 dash 里都不行或不一样)。
func runShell(t *testing.T, script string) (string, error) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("PATH 里没有 sh,跳过 sh 脚本的真实执行")
	}
	f, err := os.CreateTemp(t.TempDir(), "reins-*.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(sh, f.Name()).CombinedOutput()
	return string(out), err
}

// shellPath 给 bash 用的路径(Windows 上正斜杠形态最稳)。
func shellPath(p string) string {
	if runtime.GOOS == "windows" {
		return filepath.ToSlash(p)
	}
	return p
}

// TestConfigSetScriptShape:脚本的形状——字面量按各自 shell 的规则转义、键不当正则用、
// sh 的键值不走 awk -v(它会对值做转义处理:\n 变成换行)。
func TestConfigSetScriptShape(t *testing.T) {
	ps := configSetPS(`C:\tmp\o'brien.ini`, `a.b[x]`, `it's a \n value = 1`)
	for _, want := range []string{`'C:\tmp\o''brien.ini'`, `'a.b[x]'`, `'it''s a \n value = 1'`, ".StartsWith($k+'=')"} {
		if !strings.Contains(ps, want) {
			t.Errorf("PowerShell 脚本应含 %s:\n%s", want, ps)
		}
	}
	if strings.Contains(ps, "-match") {
		t.Error("PowerShell 脚本不该拿键当正则匹配")
	}
	sh := configSetSh("/tmp/o'brien.ini", "a.b[x]", `it's a \n value`)
	for _, want := range []string{`'/tmp/o'\''brien.ini'`, `'a.b[x]'`, `'it'\''s a \n value'`, `ENVIRON["REINS_K"]`} {
		if !strings.Contains(sh, want) {
			t.Errorf("sh 脚本应含 %s:\n%s", want, sh)
		}
	}
	if strings.Contains(sh, " -v ") {
		t.Error("sh 脚本的键值不该经 awk -v 传(会处理转义序列)")
	}
}

// TestConfigSetShRealExecution:改已有键、键里带正则字符、值里带单引号与反斜杠、追加新键、
// 中文原样、权限与备份保留、文件不存在时失败且不新建。
func TestConfigSetShRealExecution(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "app.ini")
	original := "a.b=1\naxb=2\nname=old\n中文=值\n"
	if err := os.WriteFile(file, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}

	out, err := runShell(t, configBackupSh(shellPath(file)))
	if err != nil || !strings.Contains(out, "backed-up") {
		t.Fatalf("备份脚本应成功: %v\n%s", err, out)
	}
	if bak, _ := os.ReadFile(file + ".bak"); string(bak) != original {
		t.Errorf("备份内容应与原文件一致,实际 %q", bak)
	}

	const appended = "a.b[x]=it's a \\n value = x\n" // 值里的 \n 是两个字符,不是换行
	steps := []struct{ key, val, want string }{
		{"a.b", "9", "a.b=9\naxb=2\nname=old\n中文=值\n"}, // a.b 不能匹配到 axb=
		{"a.b[x]", `it's a \n value = x`, "a.b=9\naxb=2\nname=old\n中文=值\n" + appended},
		{"中文", "新值", "a.b=9\naxb=2\nname=old\n中文=新值\n" + appended},
	}
	for _, s := range steps {
		out, err := runShell(t, configSetSh(shellPath(file), s.key, s.val))
		if err != nil || !strings.Contains(out, "updated") {
			t.Fatalf("set %s=%s 应成功: %v\n%s", s.key, s.val, err, out)
		}
		if got, _ := os.ReadFile(file); string(got) != s.want {
			t.Errorf("set %s=%s 后内容不符:\n got %q\nwant %q", s.key, s.val, got, s.want)
		}
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(file)
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Errorf("修改不该改变文件权限(应为 0600): %v %v", fi.Mode().Perm(), err)
		}
	}

	// 文件不存在:失败,不新建,不留备份
	missing := filepath.Join(dir, "missing.ini")
	out, err = runShell(t, configSetSh(shellPath(missing), "k", "v"))
	if err == nil {
		t.Fatalf("文件不存在应失败,实际成功: %s", out)
	}
	if _, statErr := os.Stat(missing); statErr == nil {
		t.Error("文件不存在时不应新建文件")
	}
	if _, statErr := os.Stat(missing + ".bak"); statErr == nil {
		t.Error("文件不存在时不应留下备份")
	}
}

// TestConfigSetReportsTaskFailure:任务失败时如实报错。修前两步的错误都被丢弃——Agent 离线、
// 路径被策略拒绝、脚本报错,CLI 一律打印「配置已更新」。
func TestConfigSetReportsTaskFailure(t *testing.T) {
	fr := newFakeRelay(t)
	var n int
	var bodies []string
	fr.on("POST", "/api/tasks", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		n++
		fmt.Fprintf(w, `{"task_id":"ops-%d","status":"pending"}`, n)
	})
	// 第 i 次查询(按备份 → 修改的顺序)返回什么
	type reply struct {
		stdout string
		fail   bool
	}
	var replies []reply
	callSeq := 0
	fr.onPrefix("GET", "/api/tasks/", func(w http.ResponseWriter, _ *http.Request) {
		i := callSeq
		callSeq++
		if i >= len(replies) {
			i = len(replies) - 1
		}
		success, status := "false", "completed"
		if !replies[i].fail {
			success = "true"
		}
		jsonHandler(http.StatusOK, `{"task":{"status":"`+status+`"},"result":{"success":`+success+`,"stdout":"`+replies[i].stdout+`","error":"路径策略拒绝"}}`)(w, nil)
	})
	run := func(file, kv string) (string, error) {
		callSeq = 0
		var err error
		out := captureStdout(t, func() { err = configSet(fr.cfg(), []string{"-a", "a1", file, kv}) })
		return out, err
	}

	// 第 1 步(备份)就失败
	replies = []reply{{fail: true}, {fail: true}}
	out, err := run(`C:\app.ini`, "k=v")
	if err == nil || !strings.Contains(err.Error(), "备份失败") || !strings.Contains(err.Error(), "路径策略拒绝") {
		t.Errorf("备份失败应如实报错,实际 err=%v", err)
	}
	if strings.Contains(out, "配置已更新") {
		t.Errorf("备份失败时不应打印成功: %s", out)
	}

	// 备份成功、修改失败
	replies = []reply{{stdout: "backed-up"}, {fail: true}}
	out, err = run(`C:\app.ini`, "k=v")
	if err == nil || !strings.Contains(err.Error(), "修改失败") {
		t.Errorf("修改失败应如实报错,实际 err=%v", err)
	}
	if strings.Contains(out, "配置已更新") {
		t.Errorf("修改失败时不应打印成功: %s", out)
	}

	// 修改任务「成功」了但 Agent 没有确认更新:也算失败
	replies = []reply{{stdout: "backed-up"}, {stdout: "something else"}}
	_, err = run(`C:\app.ini`, "k=v")
	if err == nil || !strings.Contains(err.Error(), "没有确认更新") {
		t.Errorf("Agent 没有输出 updated 时应报错,实际 err=%v", err)
	}

	// 两步都成功:打印成功,且下发的脚本带着正确转义的键值
	replies = []reply{{stdout: "backed-up"}, {stdout: "updated"}}
	bodies = nil
	out, err = run(`C:\o'brien.ini`, `a.b'k=it's`)
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	if !strings.Contains(out, "配置已更新") {
		t.Errorf("成功时应打印确认: %s", out)
	}
	if len(bodies) != 2 {
		t.Fatalf("应下发两条任务(备份 + 修改),实际 %d", len(bodies))
	}
	for _, want := range []string{`C:\\o''brien.ini`, `='a.b''k'`, `='it''s'`, ".StartsWith($k+'=')"} {
		if !strings.Contains(bodies[1], want) {
			t.Errorf("下发的修改脚本应含 %s: %s", want, bodies[1])
		}
	}
}
