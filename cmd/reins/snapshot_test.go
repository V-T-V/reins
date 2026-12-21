package main

// snapshot:take 真的保存、list 列得出来、diff 能按已保存的名字比较;采集脚本在真实的
// PowerShell / sh 里跑出合法 JSON。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 修前:take 只打印不保存(「已安装软件」恒为 0),list 指着一个永远为空的目录,
// diff 只认文件路径。
func TestSnapshotTakeSavesAndListAndDiffByName(t *testing.T) {
	withCacheDir(t)
	before := `{"services":"a\nb","ports":"80,443","processes":"p","users":"u","installed":"x\ny","hostname":"H","os":"W","ts":"T1"}`
	after := `{"services":"a\nb","ports":"80,443","processes":"p","users":"u","installed":"x\ny\nz","hostname":"H","os":"W","ts":"T2"}`
	fr, tasks := opsRelay(t, "windows/amd64", opsOK(before), opsOK(after))
	cfg := fr.cfg()

	var err error
	out := captureStdout(t, func() { err = cmdSnapshot(cfg, []string{"take", "-a", "a1", "--name", "baseline"}) })
	if err != nil {
		t.Fatalf("take 不该报错: %v", err)
	}
	if !strings.Contains(out, "已安装软件: 2 个") {
		t.Errorf("已安装软件应按采集结果计数: %s", out)
	}
	if got := tasks(); len(got) != 1 || !strings.Contains(got[0].Payload, "Uninstall") {
		t.Errorf("采集命令应读卸载注册表(已安装软件此前从没采集过): %v", got)
	}
	dir, err := snapshotDir("a1")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "baseline.json")); err != nil || !strings.Contains(string(data), `"installed"`) {
		t.Errorf("快照应保存到 %s,实际 err=%v data=%q", dir, err, data)
	}

	out = captureStdout(t, func() { err = cmdSnapshot(cfg, []string{"list", "-a", "a1"}) })
	if err != nil || !strings.Contains(out, "baseline") {
		t.Errorf("list 应列出 baseline: err=%v out=%s", err, out)
	}

	if err := cmdSnapshot(cfg, []string{"take", "-a", "a1", "--name", "after"}); err != nil {
		t.Fatalf("第二份快照不该报错: %v", err)
	}
	out = captureStdout(t, func() { err = cmdSnapshot(cfg, []string{"diff", "-a", "a1", "baseline", "after"}) })
	if err != nil {
		t.Fatalf("按名字比较不该报错: %v", err)
	}
	if !strings.Contains(out, "+ z") || !strings.Contains(out, "监听端口: 无变化") {
		t.Errorf("应报出多装的 z、端口无变化: %s", out)
	}

	// 快照名拼进文件路径:不许带路径分隔符之类
	for _, bad := range []string{"../x", "a/b", `a\b`, ".hidden"} {
		if err := cmdSnapshot(cfg, []string{"take", "-a", "a1", "--name", bad}); err == nil {
			t.Errorf("快照名 %q 应被拒绝", bad)
		}
	}
}

// snapshotJSONKeys 是采集脚本必须给出的字段。
var snapshotJSONKeys = []string{"services", "ports", "processes", "users", "installed", "hostname", "os", "ts"}

// parseSnapshotOutput 从脚本输出里取出最后一个 JSON 对象(PowerShell 可能先吐别的行)。
func parseSnapshotOutput(t *testing.T, out string) map[string]any {
	t.Helper()
	start, end := strings.LastIndex(out, "{"), strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		t.Fatalf("输出里没有 JSON 对象:\n%s", out)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(out[start:end+1]), &snap); err != nil {
		t.Fatalf("输出的 JSON 解析失败: %v\n%s", err, out)
	}
	for _, k := range snapshotJSONKeys {
		if _, ok := snap[k]; !ok {
			t.Errorf("快照缺字段 %s: %v", k, snap)
		}
	}
	if s, _ := snap["hostname"].(string); s == "" {
		t.Errorf("hostname 不该为空: %v", snap)
	}
	return snap
}

// TestSnapshotShRealExecution:sh 采集脚本在真实的 sh 里跑出合法 JSON(Git Bash 上多数
// 采集命令不存在,列表为空也是合法输出);Linux 门禁的 WSL 上有真实的 systemd——表头与脚注
// 不算服务,自动启动的服务采得到。
func TestSnapshotShRealExecution(t *testing.T) {
	out, err := runShell(t, snapshotTakeSh())
	if err != nil {
		t.Fatalf("sh 脚本执行失败: %v\n%s", err, out)
	}
	snap := parseSnapshotOutput(t, out)
	if liveSystemdUnit(t) == "" {
		return
	}
	svcs := splitItems(snap["services"].(string))
	if len(svcs) == 0 {
		t.Fatalf("真实 systemd 上自动启动的服务不该是空的: %v", snap["services"])
	}
	for _, s := range svcs {
		if !strings.HasSuffix(s, ".service") {
			t.Errorf("服务列表里混进了非服务条目 %q(表头 / 脚注?):前几项 %v", s, svcs[:min(5, len(svcs))])
		}
	}
}

// 采集脚本自己的管道(ps / sort / paste)不该出现在进程列表里。此前 `ps -eo comm= | sort | paste`
// 在管道里取样:ps 总把自己数进去,sort / paste 时有时无——真实 Linux Agent 上相隔两秒的
// 两份快照 diff 出「+ paste + sort」。
func TestSnapshotShDoesNotListItsOwnPipeline(t *testing.T) {
	if _, err := os.Stat("/proc/self"); err != nil {
		t.Skip("没有 /proc,跳过(进程列表的过滤只在 Linux 上验)")
	}
	out, err := runShell(t, snapshotTakeSh())
	if err != nil {
		t.Fatalf("sh 脚本执行失败: %v\n%s", err, out)
	}
	snap := parseSnapshotOutput(t, out)
	procs := splitItems(snap["processes"].(string))
	if len(procs) == 0 {
		t.Fatalf("真实系统上进程列表不该是空的: %v", snap["processes"])
	}
	for _, p := range procs {
		if p == "ps" || p == "sort" || p == "paste" {
			t.Errorf("进程列表里不该有采集脚本自己的 %s(前几项 %v)", p, procs[:min(8, len(procs))])
		}
	}
}
