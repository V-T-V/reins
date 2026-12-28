package main

// snapshot:take 真的保存、list 列得出来、diff 能按已保存的名字比较;采集脚本在真实的
// PowerShell / sh 里跑出合法 JSON。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// pinSnapshotClock 把自动快照名用的时钟钉在某一秒(收尾恢复)。
func pinSnapshotClock(t *testing.T, sec time.Time) {
	t.Helper()
	saved := snapshotClock
	snapshotClock = func() time.Time { return sec }
	t.Cleanup(func() { snapshotClock = saved })
}

func snapshotFiles(t *testing.T, agentID string) map[string]string {
	t.Helper()
	dir, err := snapshotDir(agentID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(data)
	}
	return out
}

// TestSnapshotAutoNameDoesNotOverwriteAnEarlierSnapshot 不带 --name 连续采三次:三份快照都在,各自的内容没被覆盖。
//
// 修前:自动名字是「snap-<日期>-<时分秒>」,同一秒里的第二次采集同名覆盖——前一份没了,命令照常回「已保存」。
func TestSnapshotAutoNameDoesNotOverwriteAnEarlierSnapshot(t *testing.T) {
	withCacheDir(t)
	prefix := `{"services":"a","ports":"80","processes":"p","users":"u","installed":"x","hostname":"H","os":"W",`
	replies := []opsReply{opsOK(prefix + `"ts":"T1"}`), opsOK(prefix + `"ts":"T2"}`), opsOK(prefix + `"ts":"T3"}`)}
	fr, _ := opsRelay(t, "windows/amd64", replies...)
	cfg := fr.cfg()
	pinSnapshotClock(t, time.Date(2026, 1, 2, 15, 4, 5, 0, time.Local))

	outs := make([]string, len(replies))
	for i := range replies {
		var err error
		outs[i] = captureStdout(t, func() { err = cmdSnapshot(cfg, []string{"take", "-a", "a1"}) })
		if err != nil {
			t.Fatalf("第 %d 次采集不该报错: %v", i+1, err)
		}
	}
	names := []string{"snap-20260102-150405", "snap-20260102-150405-2", "snap-20260102-150405-3"}
	marks := []string{`"ts":"T1"`, `"ts":"T2"`, `"ts":"T3"`}
	for i, name := range names {
		if !strings.Contains(outs[i], "系统快照: "+name) {
			t.Fatalf("同一秒里的三次采集:名字应是时间戳、撞名后接序号,第 %d 次应是 %s\n%s", i+1, name, outs[i])
		}
	}

	files := snapshotFiles(t, "a1")
	if len(files) != len(names) {
		t.Fatalf("应有 %d 份快照,实际 %d 份: %v", len(names), len(files), files)
	}
	for i, name := range names {
		if !strings.Contains(files[name+".json"], marks[i]) {
			t.Fatalf("%s 的内容应是第 %d 次采的(%s): %v", name, i+1, marks[i], files)
		}
	}
	var err error
	out := captureStdout(t, func() { err = cmdSnapshot(cfg, []string{"list", "-a", "a1"}) })
	if err != nil || !strings.Contains(out, names[2]) {
		t.Fatalf("list 应列出三份: err=%v\n%s", err, out)
	}
}

// TestSnapshotExplicitNameStillOverwrites 显式 --name 同名覆盖是既有行为(「重新采一份覆盖旧的」),不变。
func TestSnapshotExplicitNameStillOverwrites(t *testing.T) {
	withCacheDir(t)
	before := `{"services":"a","ports":"80","processes":"p","users":"u","installed":"x","hostname":"H","os":"W","ts":"T1"}`
	after := `{"services":"a","ports":"80","processes":"p","users":"u","installed":"x","hostname":"H","os":"W","ts":"T2"}`
	fr, _ := opsRelay(t, "windows/amd64", opsOK(before), opsOK(after))
	cfg := fr.cfg()

	for i := 0; i < 2; i++ {
		if err := cmdSnapshot(cfg, []string{"take", "-a", "a1", "--name", "baseline"}); err != nil {
			t.Fatalf("第 %d 次采集不该报错: %v", i+1, err)
		}
	}
	files := snapshotFiles(t, "a1")
	if len(files) != 1 {
		t.Fatalf("显式同名应只有一份,实际 %d 份: %v", len(files), files)
	}
	if !strings.Contains(files["baseline.json"], `"ts":"T2"`) {
		t.Fatalf("显式同名应以后一次为准: %v", files)
	}
}
