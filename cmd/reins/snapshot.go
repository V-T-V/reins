package main

// CLI snapshot 命令 — 远端系统状态快照(F9 扩展)。
//
// 采集远端系统的状态(已安装软件/服务/端口/进程/用户),存到本地,用于变更检测、合规审计、
// 故障排查的「时间点」对比。
//
// 用法:
//
//	reins snapshot take -a <agent> [--name baseline]   采集并保存快照
//	reins snapshot list -a <agent>                      列出已保存的快照
//	reins snapshot diff <snap1> <snap2>                比较两个快照(已保存的名字或 JSON 文件)
//
// 修前:take 只打印不保存(「已安装软件」从没采集过、恒为 0),list 指着一个永远为空的目录,
//	diff 不带 -a 时取不到第二个文件名、坏 JSON 当成空快照全报「无变化」、端口整串算一条差异。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// cmdSnapshot snapshot 子命令入口。
func cmdSnapshot(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins snapshot <take|list|diff> -a <agent>")
	}
	switch args[0] {
	case "take", "capture":
		return snapshotTake(cfg, args[1:])
	case "list", "ls":
		return snapshotList(cfg, args[1:])
	case "diff", "compare":
		return snapshotDiff(cfg, args[1:])
	default:
		return fmt.Errorf("未知 snapshot 子命令: %s (可用: take list diff)", args[0])
	}
}

// snapshotTakePS 采集 Windows 的状态,输出同构 JSON(列表用换行分隔,端口和用户用逗号)。
// installed 来自卸载注册表(三个位置),此前根本没有采集、展示时却报「0 个」。
func snapshotTakePS() string {
	nl := "`n"
	return "$ErrorActionPreference='SilentlyContinue';" +
		"$r=@{};" +
		"$r.services=(Get-Service | Where-Object StartType -eq 'Automatic' | Select-Object -ExpandProperty Name | Sort-Object -Unique) -join \"" + nl + "\";" +
		"$r.ports=(Get-NetTCPConnection -State Listen | Select-Object -ExpandProperty LocalPort | Sort-Object -Unique) -join ',';" +
		"$r.processes=(Get-Process | Select-Object -ExpandProperty Name | Sort-Object -Unique) -join \"" + nl + "\";" +
		"$r.users=(Get-LocalUser | Select-Object -ExpandProperty Name | Sort-Object -Unique) -join ',';" +
		"$r.installed=(Get-ItemProperty -Path 'HKLM:\\SOFTWARE\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\*','HKLM:\\SOFTWARE\\WOW6432Node\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\*','HKCU:\\SOFTWARE\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\*' | Where-Object { $_.DisplayName } | Select-Object -ExpandProperty DisplayName | Sort-Object -Unique) -join \"" + nl + "\";" +
		"$r.hostname=$env:COMPUTERNAME;" +
		"$r.os=(Get-CimInstance Win32_OperatingSystem).Caption;" +
		"$r.ts=Get-Date -Format 'o';" +
		"$r|ConvertTo-Json -Compress"
}

// snapshotTakeSh 采集 Linux 的状态,输出同构 JSON(列表用空格分隔,端口和用户用逗号)。
// 包管理器哪个有就用哪个;systemctl 的表头与脚注用 --no-legend 去掉(此前表头的 UNIT FILE
// 和脚注的「N unit files listed.」都被算成了服务)。
//
// 进程列表要把自己所在的进程组排除掉:ps 在管道里取样,总把自己数进去,sort / paste 时有时无——
// 真实 Linux Agent 上相隔两秒的两份快照 diff 出「+ paste + sort」。Agent 给任务进程单独设了
// 进程组,所以按进程组过滤只会去掉采集脚本自己的管道。
func snapshotTakeSh() string {
	return "SVCS=$(systemctl list-unit-files --type=service --state=enabled --no-legend --no-pager 2>/dev/null | awk '{print $1}' | sort -u | paste -sd' ' -)\n" +
		"PORTS=$(ss -tln 2>/dev/null | tail -n +2 | awk '{print $4}' | awk -F: '{print $NF}' | sort -nu | paste -sd, -)\n" +
		"PROCS=$( { ps -eo pgid=,comm= 2>/dev/null || ps -axo pgid=,comm= 2>/dev/null; } | " +
		"awk -v g=\"$(ps -o pgid= -p \"$$\" 2>/dev/null | tr -d ' \\t')\" '$1 != g { sub(/^[ \\t]*[0-9]+[ \\t]+/, \"\"); print }' | sort -u | paste -sd' ' -)\n" +
		"USERS=$(awk -F: '$3>=1000 || $3==0 {print $1}' /etc/passwd 2>/dev/null | paste -sd, -)\n" +
		"INSTALLED=$( { dpkg-query -W -f='${Package}\\n' 2>/dev/null; rpm -qa --qf '%{NAME}\\n' 2>/dev/null; apk info 2>/dev/null; pacman -Qq 2>/dev/null; } | sort -u | paste -sd' ' -)\n" +
		"TS=$(date -Iseconds)\n" +
		"printf '{\"services\":\"%s\",\"ports\":\"%s\",\"processes\":\"%s\",\"users\":\"%s\",\"installed\":\"%s\",\"hostname\":\"%s\",\"os\":\"%s\",\"ts\":\"%s\"}' " +
		"\"$SVCS\" \"$PORTS\" \"$PROCS\" \"$USERS\" \"$INSTALLED\" \"$(hostname)\" \"$(uname -s) $(uname -r)\" \"$TS\""
}

// snapshotNameRune 快照名里允许的字符:字母数字和 . _ -。
func snapshotNameRune(c rune) bool {
	return isASCIILetter(c) || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
}

// validSnapshotName 快照名拼进本地文件名:只许字母数字和 . _ -。
func validSnapshotName(name string) error {
	if name == "" {
		return fmt.Errorf("快照名不能为空")
	}
	for _, c := range name {
		if !snapshotNameRune(c) {
			return fmt.Errorf("--name 只能含字母、数字和 . _ -,实际 %q", name)
		}
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		return fmt.Errorf("快照名不能以 . 或 - 开头: %q", name)
	}
	return nil
}

// snapshotDir 是某个 Agent 的快照目录(用户缓存目录下的 reins/snapshots/<agent>/)。
func snapshotDir(agentID string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("找不到用户缓存目录: %w", err)
	}
	safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(agentID)
	return filepath.Join(base, "reins", "snapshots", safe), nil
}

// snapshotClock 是自动快照名取时间的地方(测试里钉住)。
var snapshotClock = time.Now

// snapshotTake 采集并保存快照。
func snapshotTake(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "--name")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	if agentID == "" {
		return fmt.Errorf("用法: reins snapshot take -a <agent> [--name baseline]")
	}
	name := a.Get("--name")
	fresh := name == "" // 自动名字:不覆盖已有的快照
	if fresh {
		name = "snap-" + snapshotClock().Format("20060102-150405")
	}
	if err := validSnapshotName(name); err != nil {
		return err
	}

	res, err := runOpsDialectFull(cfg, agentID, snapshotTakePS(), snapshotTakeSh(), 60)
	if err != nil {
		return fmt.Errorf("采集快照失败: %w", err)
	}
	stdout := res.Stdout
	var snap map[string]any
	if err := json.Unmarshal([]byte(stdout), &snap); err != nil {
		return fmt.Errorf("远端返回的不是快照 JSON: %v\n%s", err, stdout)
	}
	// 自动名字撞上已有快照时会换下一个(…-2、-3 …):下面打印的与之后比较用的都是最终落盘的名字
	name, path, err := saveSnapshot(agentID, name, stdout, fresh)
	if err != nil {
		return err
	}

	if jsonMode {
		// 输出的就是快照本身(照旧,`> a.json` 之后可以拿去 snapshot diff)。修前这条分支在这里直接
		// return:快照没有落盘——同一个命令换个输出格式就不保存了,snapshot list 里看不到它(2026-12-26)。
		// 落盘位置走 stderr,stdout 只有 JSON。
		fmt.Fprintf(os.Stderr, "已保存: %s (%s)\n", name, path)
		outputJSON(snap)
		return nil
	}

	textf("📸 系统快照: %s\n", name)
	textf("   主机: %v\n", snap["hostname"])
	textf("   系统: %v\n", snap["os"])
	textf("   时间: %v\n", snap["ts"])
	textf("   已安装软件: %d 个\n", countItems(snap["installed"]))
	textf("   自动启动服务: %d 个\n", countItems(snap["services"]))
	textf("   监听端口: %d 个\n", countItems(snap["ports"]))
	textf("   运行进程: %d 个\n", countItems(snap["processes"]))
	textf("   本地用户: %v\n", snap["users"])
	textf("   已保存: %s\n", path)
	textf("   比较: reins snapshot diff %s <另一个快照>\n", name)
	return nil
}

// saveSnapshot 把快照 JSON 写进 Agent 的快照目录,返回最终用的名字与路径。
// 显式指定的名字同名覆盖(「重新采一份覆盖旧的」);自动名字(fresh)不覆盖已有的快照——同一秒里再采一次
// 得到 snap-…-2、-3 …,落盘用「不存在才创建」,两个 CLI 进程同时采也不会落到同一个文件。
// 此前自动名字精确到秒,同一秒里的第二次采集把前一份盖掉,命令照常回「已保存」。
func saveSnapshot(agentID, name, data string, fresh bool) (string, string, error) {
	dir, err := snapshotDir(agentID)
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("创建快照目录失败: %w", err)
	}
	body := []byte(strings.TrimSpace(data) + "\n")
	for n := 1; ; n++ {
		candidate := name
		if n > 1 {
			if n > snapshotNameTries {
				return "", "", fmt.Errorf("快照名 %s 撞名的太多(%d 个)", name, snapshotNameTries)
			}
			candidate = fmt.Sprintf("%s-%d", name, n)
		}
		path := filepath.Join(dir, candidate+".json")
		if !fresh {
			if err := os.WriteFile(path, body, 0o644); err != nil {
				return "", "", fmt.Errorf("写快照失败: %w", err)
			}
			return candidate, path, nil
		}
		err := writeNewFile(path, body)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("写快照失败: %w", err)
		}
		return candidate, path, nil
	}
}

// snapshotNameTries 是自动快照名撞名后最多试多少个序号。
const snapshotNameTries = 10000

// writeNewFile 写一个新文件:已经存在就回 fs.ErrExist、不动它。
func writeNewFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// snapshotList 列出某个 Agent 已保存的快照。
func snapshotList(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	if agentID == "" {
		return fmt.Errorf("用法: reins snapshot list -a <agent>")
	}
	dir, err := snapshotDir(agentID)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取快照目录失败: %w", err)
	}
	type saved struct {
		name string
		snap map[string]any
	}
	var list []saved
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		snap, err := loadSnapshotFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		list = append(list, saved{strings.TrimSuffix(e.Name(), ".json"), snap})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].name < list[j].name })
	if jsonMode {
		items := make([]map[string]any, 0, len(list))
		for _, s := range list {
			items = append(items, map[string]any{"name": s.name, "hostname": s.snap["hostname"], "ts": s.snap["ts"]})
		}
		outputJSON(map[string]any{"agent_id": agentID, "snapshots": items, "count": len(items)})
		return nil
	}
	if len(list) == 0 {
		textf("Agent %s 还没有快照(用 snapshot take 采集)\n", agentID)
		return nil
	}
	textf("Agent %s 的快照(%d):\n", agentID, len(list))
	for _, s := range list {
		textf("   %-40s 主机=%v 时间=%v\n", s.name, s.snap["hostname"], s.snap["ts"])
	}
	return nil
}

// snapshotDiff 比较两个快照:参数是 JSON 文件,或已保存的快照名(按名找要带 -a <agent>)。
func snapshotDiff(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	if len(a.pos) != 2 {
		return fmt.Errorf("用法: reins snapshot diff <snap1> <snap2>(已保存的快照名要带 -a <agent>)")
	}
	s1, err := loadSnapshotArg(a.Get("-a"), a.pos[0])
	if err != nil {
		return err
	}
	s2, err := loadSnapshotArg(a.Get("-a"), a.pos[1])
	if err != nil {
		return err
	}

	fields := []struct{ field, label string }{
		{"installed", "已安装软件"}, {"services", "自动启动服务"}, {"ports", "监听端口"}, {"processes", "运行进程"}, {"users", "本地用户"},
	}
	if jsonMode {
		changes := map[string]any{}
		for _, f := range fields {
			added, removed := snapshotFieldDiff(s1, s2, f.field)
			changes[f.field] = map[string]any{"added": added, "removed": removed}
		}
		outputJSON(map[string]any{
			"a":       map[string]any{"hostname": s1["hostname"], "ts": s1["ts"]},
			"b":       map[string]any{"hostname": s2["hostname"], "ts": s2["ts"]},
			"changes": changes,
		})
		return nil
	}
	textln("=== 快照差异 ===")
	textf("A: %v @ %v\nB: %v @ %v\n", s1["hostname"], s1["ts"], s2["hostname"], s2["ts"])
	for _, f := range fields {
		compareSnapshotField(s1, s2, f.field, f.label)
	}
	return nil
}

// loadSnapshotArg 先按文件读;文件不存在再当已保存的快照名,到 Agent 的快照目录里找。
func loadSnapshotArg(agentID, arg string) (map[string]any, error) {
	data, err := os.ReadFile(arg)
	switch {
	case err == nil:
		return parseSnapshot(arg, string(data))
	case agentID == "":
		return nil, fmt.Errorf("读取快照 %s 失败: 文件不存在(要按已保存的快照名找,请带 -a <agent>)", arg)
	case validSnapshotName(arg) != nil:
		return nil, fmt.Errorf("读取快照 %s 失败: 文件不存在", arg)
	}
	dir, err := snapshotDir(agentID)
	if err != nil {
		return nil, err
	}
	if data, err = os.ReadFile(filepath.Join(dir, arg+".json")); err != nil {
		return nil, fmt.Errorf("读取快照 %s 失败: 文件不存在,Agent %s 已保存的快照里也没有(snapshot list 查看)", arg, agentID)
	}
	return parseSnapshot(arg, string(data))
}

func loadSnapshotFile(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseSnapshot(path, string(data))
}

// parseSnapshot 解析快照 JSON;不是 JSON 对象就报错并指明是哪个文件。
func parseSnapshot(name, data string) (map[string]any, error) {
	var snap map[string]any
	if err := json.Unmarshal([]byte(data), &snap); err != nil || snap == nil {
		return nil, fmt.Errorf("解析快照 %s 失败: 不是合法的快照 JSON", name)
	}
	return snap, nil
}

// snapshotFieldDiff 比较快照的某个列表字段:B 有、A 没有的(added)和 A 有、B 没有的(removed),都按名字排序。
func snapshotFieldDiff(s1, s2 map[string]any, field string) (added, removed []string) {
	v1, _ := s1[field].(string)
	v2, _ := s2[field].(string)
	set1 := stringToSet(v1)
	set2 := stringToSet(v2)

	added, removed = []string{}, []string{}
	for k := range set2 {
		if !set1[k] {
			added = append(added, k)
		}
	}
	for k := range set1 {
		if !set2[k] {
			removed = append(removed, k)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

// compareSnapshotField 比较快照的某字段,输出按名字排序。
func compareSnapshotField(s1, s2 map[string]any, field, label string) {
	added, removed := snapshotFieldDiff(s1, s2, field)

	if len(added) == 0 && len(removed) == 0 {
		textf("✅ %s: 无变化\n", label)
		return
	}
	textf("📝 %s:\n", label)
	for _, a := range added {
		textf("   + %s\n", a)
	}
	for _, r := range removed {
		textf("   - %s\n", r)
	}
}

// splitItems 把快照的一个列表字段拆成条目:有换行就按行(Windows 侧的写法;进程名可以带空格),
// 否则按逗号和空格(Linux 侧端口 / 用户用逗号、其余用空格)。
func splitItems(s string) []string {
	var items []string
	if strings.Contains(s, "\n") {
		for _, line := range strings.Split(s, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				items = append(items, line)
			}
		}
		return items
	}
	for _, part := range strings.FieldsFunc(s, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
		if part = strings.TrimSpace(part); part != "" {
			items = append(items, part)
		}
	}
	return items
}

// countItems 快照列表字段里的条目数。
func countItems(v any) int {
	s, ok := v.(string)
	if !ok {
		return 0
	}
	return len(splitItems(s))
}

func stringToSet(s string) map[string]bool {
	set := make(map[string]bool)
	for _, item := range splitItems(s) {
		set[item] = true
	}
	return set
}
