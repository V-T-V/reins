package main

// 看门狗(主 Agent 盯着从 Agent 的服务)的用例。看门狗与外界打交道的口子全换成假的:
// 测试机上不真的调 sc.exe、不改任何服务。

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type fakeWatchdog struct {
	status   string // 查询服务状态得到什么
	startErr error  // sc.exe start 报不报错
	starts   []string
	stops    []string
	renames  []string // renameFile 被调用的 "from → to"
}

func useFakeWatchdog(t *testing.T, status string) *fakeWatchdog {
	t.Helper()
	f := &fakeWatchdog{status: status}
	oldQ, oldStart, oldStop := querySlaveStatus, scStart, scStop
	oldRename, oldWait, oldPath := renameFile, rollbackStopWait, slaveStatePath
	querySlaveStatus = func(string) string { return f.status }
	scStart = func(svc string) (string, error) {
		f.starts = append(f.starts, svc)
		if f.startErr != nil {
			return "", f.startErr
		}
		return "STATE: 2 START_PENDING", nil
	}
	scStop = func(svc string) error {
		f.stops = append(f.stops, svc)
		return nil
	}
	renameFile = func(from, to string) error {
		f.renames = append(f.renames, filepath.Base(from)+" → "+filepath.Base(to))
		return os.Rename(from, to)
	}
	rollbackStopWait = 0
	stateDir := t.TempDir() // 只取一次:读写要落到同一个文件
	slaveStatePath = func() string { return filepath.Join(stateDir, "slave-state.json") }
	t.Cleanup(func() {
		querySlaveStatus, scStart, scStop = oldQ, oldStart, oldStop
		renameFile, rollbackStopWait, slaveStatePath = oldRename, oldWait, oldPath
	})
	return f
}

// slaveDir 造一个从 Agent 的目录:reins-slave.exe(现役)与它的 .bak(上一版)。
func slaveDir(t *testing.T) (dir, exe, bak string) {
	t.Helper()
	dir = t.TempDir()
	exe = filepath.Join(dir, "reins-slave.exe")
	bak = exe + ".bak"
	if err := os.WriteFile(exe, []byte("CURRENT-BINARY"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bak, []byte("PREVIOUS-BINARY"), 0755); err != nil {
		t.Fatal(err)
	}
	return dir, exe, bak
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", filepath.Base(path), err)
	}
	return string(b)
}

// 查不到从服务的状态(服务名对不上、sc.exe 起不来、SCM 没应答)时,看门狗什么都不能动:
// 不救援,更不能回滚——回滚会把一个好好的从 Agent 的二进制换成上一版。
func TestWatchdogDoesNotTouchASlaveItCannotSee(t *testing.T) {
	f := useFakeWatchdog(t, "unknown")
	dir, exe, bak := slaveDir(t)
	cfg := Config{Role: "master", SlaveExeDir: dir, SlaveAgentID: "s1"}
	st := &watchdogState{firstCheck: true}

	for i := 0; i < maxStartRetries+2; i++ { // 比触发回滚的轮数多两轮
		watchdogOnce(cfg, "reins-slave", st)
	}

	if len(f.starts) != 0 || len(f.stops) != 0 || len(f.renames) != 0 {
		t.Fatalf("查不到状态时不该调 sc、不该动文件: starts=%v stops=%v renames=%v", f.starts, f.stops, f.renames)
	}
	if got := mustRead(t, exe); got != "CURRENT-BINARY" {
		t.Errorf("现役二进制被动过: %s", got)
	}
	if got := mustRead(t, bak); got != "PREVIOUS-BINARY" {
		t.Errorf(".bak 被动过: %s", got)
	}
	if st.consecutiveFailures != 0 {
		t.Errorf("查不到状态不该计入连续失败: %d", st.consecutiveFailures)
	}
	state, err := readSlaveState()
	if err != nil {
		t.Fatal(err)
	}
	if state.LastStatus != "unknown" || state.RescueCount != 0 {
		t.Errorf("状态文件应如实记「查不到、没救援」: %+v", state)
	}
}

// 查得到、确实停了:照常救援;连着几轮起不来才回滚。
func TestWatchdogRescuesAStoppedSlave(t *testing.T) {
	f := useFakeWatchdog(t, "stopped")
	dir, exe, _ := slaveDir(t)
	cfg := Config{Role: "master", SlaveExeDir: dir, SlaveAgentID: "s1"}
	st := &watchdogState{firstCheck: true}

	for i := 0; i < maxStartRetries-1; i++ {
		watchdogOnce(cfg, "reins-slave", st)
	}
	if len(f.starts) != maxStartRetries-1 {
		t.Fatalf("每轮都应试一次 sc start: %v", f.starts)
	}
	if mustRead(t, exe) != "CURRENT-BINARY" {
		t.Fatal("还没到回滚的轮数,二进制就被换了")
	}

	watchdogOnce(cfg, "reins-slave", st) // 第 maxStartRetries 轮
	if mustRead(t, exe) != "PREVIOUS-BINARY" {
		t.Errorf("连续 %d 轮起不来应回滚到 .bak,现役文件内容: %s", maxStartRetries, mustRead(t, exe))
	}
	if got := mustRead(t, exe+".bad"); got != "CURRENT-BINARY" {
		t.Errorf("被换下来的二进制应留作 .bad: %s", got)
	}
	state, err := readSlaveState()
	if err != nil {
		t.Fatal(err)
	}
	if state.LastStatus != "rolled_back" || state.RollbackCount != 1 || state.RescueCount != maxStartRetries {
		t.Errorf("状态文件应记下这一轮回滚与之前的救援: %+v", state)
	}

	// 回滚之后计数归零:从服务起来了就不会马上再回滚一次
	if st.consecutiveFailures != 0 {
		t.Errorf("回滚后应重置连续失败计数: %d", st.consecutiveFailures)
	}
	f.status = "running"
	watchdogOnce(cfg, "reins-slave", st)
	if state, _ = readSlaveState(); state.LastStatus != "running" || state.RollbackCount != 1 || state.RescueCount != maxStartRetries {
		t.Errorf("从服务恢复后历史不该清零: %+v", state)
	}
}

// 回滚时 .bak 换不进正位(比如被安全软件拦了):上一步已经把现役二进制挪成 .bad 了,
// 必须把它还回去——不然从服务的正位上连二进制都没有。
func TestWatchdogRollbackPutsTheBinaryBackWhenItCannotSwapIn(t *testing.T) {
	f := useFakeWatchdog(t, "stopped")
	dir, exe, bak := slaveDir(t)

	realRename := renameFile
	var swapErr = errors.New("rename 被拒(模拟安全软件拦截)")
	renameFile = func(from, to string) error {
		if filepath.Clean(to) == filepath.Clean(exe) && filepath.Clean(from) == filepath.Clean(bak) {
			f.renames = append(f.renames, filepath.Base(from)+" → "+filepath.Base(to))
			return swapErr
		}
		return realRename(from, to)
	}

	if rollbackSlave(Config{SlaveExeDir: dir}) {
		t.Fatal(".bak 换不进正位却报回滚成功")
	}
	if got := mustRead(t, exe); got != "CURRENT-BINARY" {
		t.Errorf("回滚失败后正位上应是原来的二进制,实际: %q", got)
	}
	if _, err := os.Stat(exe + ".bad"); !os.IsNotExist(err) {
		t.Errorf(".bad 应当已经还回正位(还留着: err=%v)", err)
	}
	if got := mustRead(t, bak); got != "PREVIOUS-BINARY" {
		t.Errorf(".bak 不该被动: %s", got)
	}
	if len(f.starts) != 0 {
		t.Errorf("换不进去就不该再去启动服务: %v", f.starts)
	}
}

// 状态文件是给 CLI 查救援历史用的:次数要累加,从服务恢复运行时不能清零。
func TestSlaveStateKeepsRescueHistory(t *testing.T) {
	useFakeWatchdog(t, "running")
	cfg := Config{Role: "master", SlaveExeDir: t.TempDir(), SlaveAgentID: "s1"}

	writeSlaveState(cfg, "reins-slave", "running", "", false) // 平时的记录
	if state, _ := readSlaveState(); state == nil {
		t.Fatal("状态文件没写出来")
	}
	writeSlaveState(cfg, "reins-slave", "stopped", "sc start 成功(第 1 次)", false)
	writeSlaveState(cfg, "reins-slave", "stopped", "sc start 失败(第 2 次)", false)
	state, err := readSlaveState()
	if err != nil {
		t.Fatal(err)
	}
	if state.RescueCount != 2 {
		t.Errorf("救援次数应累加到 2,实际 %d", state.RescueCount)
	}
	if state.LastRescueMsg != "sc start 失败(第 2 次)" || state.LastRescue.IsZero() {
		t.Errorf("应记下最近一次救援: %q at %v", state.LastRescueMsg, state.LastRescue)
	}

	writeSlaveState(cfg, "reins-slave", "rolled_back", "", true)
	if state, _ = readSlaveState(); state.RollbackCount != 1 {
		t.Errorf("回滚次数应记 1,实际 %d", state.RollbackCount)
	}
	writeSlaveState(cfg, "reins-slave", "rolled_back", "", true)
	if state, _ = readSlaveState(); state.RollbackCount != 2 {
		t.Errorf("回滚次数应累加到 2,实际 %d", state.RollbackCount)
	}

	// 从服务恢复运行:只更新状态,历史留着
	writeSlaveState(cfg, "reins-slave", "running", "", false)
	state, err = readSlaveState()
	if err != nil {
		t.Fatal(err)
	}
	if state.LastStatus != "running" || state.RescueCount != 2 || state.RollbackCount != 2 {
		t.Errorf("恢复运行后历史不该清零: %+v", state)
	}
	if state.LastRescueMsg != "sc start 失败(第 2 次)" {
		t.Errorf("最近一次救援的记录不该丢: %q", state.LastRescueMsg)
	}
	if state.SlaveAgentID != "s1" || state.SlaveService != "reins-slave" {
		t.Errorf("从的标识应保持: %+v", state)
	}
}

func TestParseServiceState(t *testing.T) {
	cases := []struct{ name, out, want string }{
		{"运行中", "SERVICE_NAME: reins-slave\r\n        TYPE               : 10  WIN32_OWN_PROCESS\r\n        STATE              : 4  RUNNING\r\n", "running"},
		{"已停止", "        STATE              : 1  STOPPED\r\n", "stopped"},
		{"正在启动按运行中", "        STATE              : 2  START_PENDING\r\n", "running"},
		{"正在停止按已停止", "        STATE              : 3  STOP_PENDING\r\n", "stopped"},
		{"认不出来", "The specified service does not exist as an installed service.", "unknown"},
		{"空输出", "", "unknown"},
	}
	for _, c := range cases {
		if got := parseServiceState(c.out); got != c.want {
			t.Errorf("%s: parseServiceState = %q,应为 %q", c.name, got, c.want)
		}
	}
}
