package main

// net / find / config 的远端命令:目标先校验、路径按字面量转义、按目标平台选方言。
// 修前这些命令把主机名 / 端口 / 路径 / 模式原样拼进远端命令(带单引号即注入,主机以 - 开头被当成
// 选项),PowerShell 侧用 -Path(路径里的方括号被当通配符),平台查不到时只试 PowerShell。

import (
	"strings"
	"testing"
)

// runOnBothPlatforms 在 Linux / Windows 两个平台的假 Relay 上各跑一遍命令,返回各自下发的任务。
func runOnBothPlatforms(t *testing.T, run func(cfg config) error) map[string][]opsTask {
	t.Helper()
	got := map[string][]opsTask{}
	for _, osName := range []string{"linux/amd64", "windows/amd64"} {
		fr, tasks := opsRelay(t, osName, opsOK(""))
		if err := run(fr.cfg()); err != nil {
			t.Errorf("%s: 不该报错: %v", osName, err)
			continue
		}
		got[osName] = tasks()
	}
	return got
}

// commandOf 取该平台下发的第一个任务的命令正文。
func commandOf(t *testing.T, got map[string][]opsTask, osName string) string {
	t.Helper()
	tasks := got[osName]
	if len(tasks) != 1 {
		t.Fatalf("%s: 应只下发 1 个任务,实际 %d", osName, len(tasks))
	}
	return opsCommand(opsTask{Type: tasks[0].Type, Payload: tasks[0].Payload})
}

// 主机名 / 端口 / 状态原样拼进远端命令:net check 的主机带单引号即注入,端口不是数字也照传,
// ping 的目标以 - 开头会被当成选项。
func TestNetValidatesTargetsBeforeDispatching(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"check", "-a", "a1", "it's:80"}, "it's"},
		{[]string{"check", "-a", "a1", "example.com:abc"}, "abc"},
		{[]string{"check", "-a", "a1", "example.com:0"}, "0"},
		{[]string{"check", "-a", "a1", "example.com:70000"}, "70000"},
		{[]string{"check", "-a", "a1", "example.com"}, "host:port"},
		{[]string{"ping", "-a", "a1", "-f"}, "-f"},
		{[]string{"ping", "-a", "a1", "a;b"}, "a;b"},
		{[]string{"dns", "-a", "a1", "$(id)"}, "$(id)"},
		{[]string{"trace", "-a", "a1", "--help"}, "--help"},
		{[]string{"ports", "-a", "a1", "--state", "bogus"}, "bogus"},
	} {
		for _, osName := range []string{"linux/amd64", "windows/amd64"} {
			fr, tasks := opsRelay(t, osName, opsOK(""))
			err := cmdNet(fr.cfg(), c.args)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s %v: 应报错并指明 %q,实际 err=%v", osName, c.args, c.want, err)
			}
			if n := len(tasks()); n != 0 {
				t.Errorf("%s %v: 不该下发任务,实际 %d 个", osName, c.args, n)
			}
		}
	}
}

// 按目标平台选方言;主机名经校验后以单引号字面量交给命令。
func TestNetCommandsMatchTheAgentDialect(t *testing.T) {
	for _, c := range []struct {
		osName, want string
		args         []string
	}{
		{"linux/amd64", `ping -c 4 -W 5 -- 'example.com'`, []string{"ping", "-a", "a1", "example.com"}},
		{"windows/amd64", `Test-Connection -ComputerName 'example.com' -Count 4`, []string{"ping", "-a", "a1", "example.com"}},
		{"linux/amd64", `dig +short 'example.com' A`, []string{"dns", "-a", "a1", "example.com"}},
		{"windows/amd64", `Resolve-DnsName -Name 'example.com'`, []string{"dns", "-a", "a1", "example.com"}},
		{"linux/amd64", `traceroute -m 15 -- 'example.com'`, []string{"trace", "-a", "a1", "example.com"}},
		{"windows/amd64", `tracert -d -h 15 example.com`, []string{"trace", "-a", "a1", "example.com"}},
		{"linux/amd64", `ss -tnp state established`, []string{"ports", "-a", "a1", "--state", "established"}},
		{"windows/amd64", `Get-NetTCPConnection -State Established`, []string{"ports", "-a", "a1", "--state", "established"}},
		{"linux/amd64", `/dev/tcp/127.0.0.1/8080`, []string{"check", "-a", "a1", "127.0.0.1:8080"}},
		{"windows/amd64", `[System.Net.IPAddress]::Parse('127.0.0.1'),8080`, []string{"check", "-a", "a1", "127.0.0.1:8080"}},
	} {
		got := runOnBothPlatforms(t, func(cfg config) error { return cmdNet(cfg, c.args) })
		if cmd := commandOf(t, got, c.osName); !strings.Contains(cmd, c.want) {
			t.Errorf("%s %v: 命令应含 %s,实际 %s", c.osName, c.args, c.want, cmd)
		}
	}
}

// IPv6 的地址写成 [地址]:端口。
func TestNetCheckAcceptsBracketedIPv6(t *testing.T) {
	got := runOnBothPlatforms(t, func(cfg config) error { return cmdNet(cfg, []string{"check", "-a", "a1", "[::1]:8080"}) })
	// sh 侧不带方括号:实测 Ubuntu 24.04 的 bash 5.2 对 /dev/tcp/[::1]/端口 报 Invalid argument。
	if cmd := commandOf(t, got, "linux/amd64"); !strings.Contains(cmd, `/dev/tcp/::1/8080`) {
		t.Errorf("Linux 命令应带去括号的地址,实际 %s", cmd)
	}
	if cmd := commandOf(t, got, "windows/amd64"); !strings.Contains(cmd, `[System.Net.IPAddress]::Parse('::1'),8080`) {
		t.Errorf("PowerShell 命令应把地址交给 IPAddress.Parse,实际 %s", cmd)
	}
}

// 主机名(不是 IP 字面量)按字符串交给 Connect,由 Agent 那边解析。
func TestNetCheckHostnameGoesToTheResolver(t *testing.T) {
	got := runOnBothPlatforms(t, func(cfg config) error { return cmdNet(cfg, []string{"check", "-a", "a1", "db.internal:5432"}) })
	if cmd := commandOf(t, got, "windows/amd64"); !strings.Contains(cmd, `$c.Connect('db.internal',5432)`) {
		t.Errorf("主机名应按字符串传,实际 %s", cmd)
	}
	if cmd := commandOf(t, got, "linux/amd64"); !strings.Contains(cmd, `/dev/tcp/db.internal/5432`) {
		t.Errorf("Linux 命令应带主机名,实际 %s", cmd)
	}
}

// 平台查不到时两种方言都试。
func TestNetTriesBothDialectsWhenPlatformUnknown(t *testing.T) {
	fr, tasks := opsRelay(t, "", opsReply{errMsg: "capability rejected"}, opsOK("OPEN\n"))
	if err := cmdNet(fr.cfg(), []string{"check", "-a", "a1", "127.0.0.1:8080"}); err != nil {
		t.Fatalf("PowerShell 被拒后应换 sh: %v", err)
	}
	got := tasks()
	if len(got) != 2 || got[0].Type != "powershell" || got[1].Type != "script" {
		t.Errorf("应先 powershell 后 script,实际 %+v", got)
	}
}

// 路径按字面量交给远端:PowerShell 用 -LiteralPath(方括号不当通配符),单引号转义;sh 用单引号字面量。
func TestFindCommandsTreatPathsAsLiterals(t *testing.T) {
	for _, c := range []struct {
		osName, want string
		args         []string
	}{
		{"windows/amd64", `Get-ChildItem -LiteralPath 'C:\it''s [x]\logs'`, []string{"name", "-a", "a1", "err", "--dir", `C:\it's [x]\logs`}},
		{"windows/amd64", `-Filter '*err*'`, []string{"name", "-a", "a1", "err", "--dir", `C:\logs`}},
		{"linux/amd64", `d='/srv/it'\''s [x]'`, []string{"name", "-a", "a1", "err", "--dir", "/srv/it's [x]"}},
		{"linux/amd64", `find "$d" -iname '*err*' -type f`, []string{"name", "-a", "a1", "err", "--dir", "/srv/it's [x]"}},
		{"windows/amd64", `Get-Item -LiteralPath 'C:\it''s [x]\a.log'`, []string{"stat", "-a", "a1", `C:\it's [x]\a.log`}},
		{"linux/amd64", `stat -- '/srv/it'\''s [x]/a.log'`, []string{"stat", "-a", "a1", "/srv/it's [x]/a.log"}},
		{"windows/amd64", `Get-ChildItem -LiteralPath 'C:\it''s\logs'`, []string{"grep", "-a", "a1", "ERROR", "--dir", `C:\it's\logs`}},
		{"windows/amd64", `-Pattern 'it''s'`, []string{"grep", "-a", "a1", "it's", "--dir", `C:\logs`}},
		{"windows/amd64", `-Filter '*.log'`, []string{"grep", "-a", "a1", "ERROR", "--dir", `C:\logs`}},
		{"linux/amd64", `-e 'it'\''s'`, []string{"grep", "-a", "a1", "it's", "--dir", "/var/log"}},
		{"linux/amd64", "--include='*.log' -e 'ERROR' -- \"$d\"", []string{"grep", "-a", "a1", "ERROR", "--dir", "/var/log"}},
		{"windows/amd64", `Get-ChildItem -LiteralPath 'D:\it''s'`, []string{"du", "-a", "a1", `D:\it's`}},
		{"linux/amd64", `d='/srv/it'\''s'`, []string{"du", "-a", "a1", "/srv/it's"}},
		{"linux/amd64", `du -sh -- "$d"`, []string{"du", "-a", "a1", "/srv/it's"}},
	} {
		got := runOnBothPlatforms(t, func(cfg config) error { return cmdFind(cfg, c.args) })
		if cmd := commandOf(t, got, c.osName); !strings.Contains(cmd, c.want) {
			t.Errorf("%s %v: 命令应含 %s,实际 %s", c.osName, c.args, c.want, cmd)
		}
	}
}

// 默认目录按平台(Windows C:\,Linux /);--ext 写成 .log 或 log 都行。
func TestFindDefaultsFollowThePlatform(t *testing.T) {
	got := runOnBothPlatforms(t, func(cfg config) error { return cmdFind(cfg, []string{"name", "-a", "a1", "err"}) })
	if cmd := commandOf(t, got, "windows/amd64"); !strings.Contains(cmd, `-LiteralPath 'C:\'`) {
		t.Errorf("Windows 默认目录应是 C:\\,实际 %s", cmd)
	}
	if cmd := commandOf(t, got, "linux/amd64"); !strings.Contains(cmd, "d='/'\n") {
		t.Errorf("Linux 默认目录应是 /,实际 %s", cmd)
	}
	got = runOnBothPlatforms(t, func(cfg config) error { return cmdFind(cfg, []string{"grep", "-a", "a1", "ERROR", "--ext", "log"}) })
	if cmd := commandOf(t, got, "windows/amd64"); !strings.Contains(cmd, `-Filter '*.log'`) {
		t.Errorf("--ext log 应成 *.log,实际 %s", cmd)
	}
}

// 路径里的控制字符直接拒(不下发任务)。
func TestFindRejectsControlCharactersInPaths(t *testing.T) {
	for _, args := range [][]string{
		{"stat", "-a", "a1", "a\nb"},
		{"du", "-a", "a1", "x\x00y"},
		{"name", "-a", "a1", "e\rr", "--dir", `C:\`},
	} {
		fr, tasks := opsRelay(t, "windows/amd64", opsOK(""))
		if err := cmdFind(fr.cfg(), args); err == nil {
			t.Errorf("%q: 应报错", args)
		}
		if n := len(tasks()); n != 0 {
			t.Errorf("%q: 不该下发任务,实际 %d 个", args, n)
		}
	}
}

// config get / backup / diff 的路径按字面量转义(修前是 `'%s'` 直接拼)。
func TestConfigCommandsTreatPathsAsLiterals(t *testing.T) {
	for _, c := range []struct {
		osName, want string
		args         []string
	}{
		{"windows/amd64", `Get-Content -LiteralPath 'C:\it''s\app.ini'`, []string{"get", "-a", "a1", `C:\it's\app.ini`}},
		{"linux/amd64", `cat -- '/etc/it'\''s.ini'`, []string{"get", "-a", "a1", "/etc/it's.ini"}},
		{"windows/amd64", "$f='C:\\it''s\\app.ini'", []string{"backup", "-a", "a1", `C:\it's\app.ini`}},
		{"windows/amd64", `Copy-Item -LiteralPath $f -Destination ($f+'.bak') -Force`, []string{"backup", "-a", "a1", `C:\it's\app.ini`}},
		{"linux/amd64", `f='/etc/it'\''s.ini'`, []string{"backup", "-a", "a1", "/etc/it's.ini"}},
		{"windows/amd64", `Compare-Object (Get-Content -LiteralPath 'a''b.ini') (Get-Content -LiteralPath 'c''d.ini')`, []string{"diff", "-a", "a1", "a'b.ini", "c'd.ini"}},
		{"linux/amd64", `diff -u -- 'a'\''b.ini' 'c'\''d.ini'`, []string{"diff", "-a", "a1", "a'b.ini", "c'd.ini"}},
	} {
		got := runOnBothPlatforms(t, func(cfg config) error { return cmdConfigMgmt(cfg, c.args) })
		if cmd := commandOf(t, got, c.osName); !strings.Contains(cmd, c.want) {
			t.Errorf("%s %v: 命令应含 %s,实际 %s", c.osName, c.args, c.want, cmd)
		}
	}
}
