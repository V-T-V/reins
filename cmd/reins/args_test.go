package main

// 子命令参数解析(parseArgs):flag 的值不算位置参数、写法与顺序随意、不认识的参数报错、
// 数值 flag 严格解析;迁到 parseArgs 的命令组(net / find / config)各验一组。

import (
	"strings"
	"testing"
)

func TestParseArgs(t *testing.T) {
	cfg := config{relay: "http://default"}
	a, err := parseArgs(&cfg, []string{"start", "--limit", "5", "-a=a1", "--insecure", "-", "Spooler", "-s", "http://other"}, "-a", "--limit")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got := strings.Join(a.pos, "|"); got != "start|-|Spooler" {
		t.Errorf("位置参数应是 start / - / Spooler,实际 %q", got)
	}
	if a.Get("-a") != "a1" || a.Get("--limit") != "5" || !a.Has("--insecure") {
		t.Errorf("flag 取值不对: -a=%q --limit=%q --insecure=%v", a.Get("-a"), a.Get("--limit"), a.flags)
	}
	if cfg.relay != "http://other" || !cfg.insecure {
		t.Errorf("写在子命令后面的 -s / --insecure 应生效,实际 relay=%q insecure=%v", cfg.relay, cfg.insecure)
	}

	for _, bad := range []string{"--nope", "--limit", "-x=1"} {
		_, err := parseArgs(nil, []string{bad}, "--limit")
		if err == nil {
			t.Errorf("%s 应报错", bad)
		}
	}
	n, err := parseArgs(nil, []string{"--limit=1"}, "--limit")
	if err != nil || n.Get("--limit") != "1" {
		t.Errorf("--limit=1 该是合法写法: err=%v value=%q", err, n.Get("--limit"))
	}
	if a, err := parseArgs(nil, []string{"--limit"}, "--limit"); err == nil || !strings.Contains(err.Error(), "需要一个值") {
		t.Errorf("--limit 没给值应报错,实际 err=%v flags=%v", err, a.flags)
	}
}

func TestPosCountStrict(t *testing.T) {
	a := cmdArgs{flags: map[string]string{"-n": "3", "-bad": "abc", "-neg": "-1", "-big": "999", "-empty": ""}}
	if n, err := a.posCount("-n", 7, 1, 10); err != nil || n != 3 {
		t.Errorf("-n 3 应得 3,实际 %d %v", n, err)
	}
	if n, err := a.posCount("-missing", 7, 1, 10); err != nil || n != 7 {
		t.Errorf("没给应得默认值 7,实际 %d %v", n, err)
	}
	for _, f := range []string{"-bad", "-neg", "-big", "-empty"} {
		if _, err := a.posCount(f, 7, 1, 10); err == nil {
			t.Errorf("%s=%q 应被拒绝(此前 Sscanf 静默吞掉、悄悄用默认值)", f, a.flags[f])
		}
	}
}

// net / find / config 与 service / logs 是同一种写法:flag 写在位置参数前面时,flag 的值
// 被当成了目标(主机名、文件名)。
func TestNetFindConfigFlagsMayPrecedePositionals(t *testing.T) {
	cases := []struct {
		name  string
		run   func(config, []string) error
		args  []string
		wants []string
		nTask int
	}{
		{"net ping", cmdNet, []string{"ping", "-n", "2", "-a", "a1", "example.com"}, []string{"-Count 2", "-ComputerName 'example.com'"}, 1},
		{"net check", cmdNet, []string{"check", "-a", "a1", "example.com:443"}, []string{"'example.com',443"}, 1},
		{"net ports", cmdNet, []string{"ports", "-a", "a1", "--state", "established"}, []string{"-State Established"}, 1},
		{"find name", cmdFind, []string{"name", "--max", "5", "--dir", `C:\logs`, "-a", "a1", "app"}, []string{"-First 5", `'C:\logs'`, `'*app*'`}, 1},
		{"find grep", cmdFind, []string{"grep", "--ext", ".txt", "-a", "a1", "--dir", `C:\l`, "ERROR"}, []string{`'C:\l'`, `'*.txt'`}, 1},
		{"config get", cmdConfigMgmt, []string{"get", "-a", "a1", `C:\app.ini`}, []string{`C:\app.ini`}, 1},
		{"config diff", cmdConfigMgmt, []string{"diff", "-a", "a1", `C:\a.ini`, `C:\b.ini`}, []string{`C:\a.ini`, `C:\b.ini`}, 1},
		{"config set", cmdConfigMgmt, []string{"set", "-a", "a1", `C:\app.ini`, "k=v"}, []string{`'k'`, `'v'`}, 2},
	}
	for _, c := range cases {
		replies := make([]opsReply, c.nTask)
		for i := range replies {
			replies[i] = opsOK("updated")
		}
		fr, tasks := opsRelay(t, "windows/amd64", replies...)
		var err error
		captureStdout(t, func() { err = c.run(fr.cfg(), c.args) })
		if err != nil {
			t.Errorf("%s %v: 不该报错: %v", c.name, c.args, err)
			continue
		}
		got := tasks()
		if len(got) != c.nTask {
			t.Errorf("%s %v: 应下发 %d 个任务,实际 %d", c.name, c.args, c.nTask, len(got))
			continue
		}
		for _, want := range c.wants {
			cmd := opsCommand(got[len(got)-1])
			if !strings.Contains(cmd, want) {
				t.Errorf("%s %v: 命令应含 %s,实际 %s", c.name, c.args, want, cmd)
			}
		}
	}
}

func TestMigratedCommandsRejectBadNumbers(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(config, []string) error
		args []string
		flag string
	}{
		{"net ping", cmdNet, []string{"ping", "-n", "abc", "-a", "a1", "example.com"}, "-n"},
		{"net ping", cmdNet, []string{"ping", "-n", "0", "-a", "a1", "example.com"}, "-n"},
		{"find name", cmdFind, []string{"name", "--max", "-5", "-a", "a1", "app"}, "--max"},
		{"proc list", cmdProc, []string{"list", "-n", "x", "-a", "a1"}, "-n"},
	} {
		fr, tasks := opsRelay(t, "windows/amd64", opsOK("x"))
		err := c.run(fr.cfg(), c.args)
		if err == nil || !strings.Contains(err.Error(), c.flag) {
			t.Errorf("%s %v: 应报 %s 的错,实际 err=%v", c.name, c.args, c.flag, err)
		}
		if len(tasks()) != 0 {
			t.Errorf("%s %v: 参数不对就不该下发任务", c.name, c.args)
		}
	}
}

// 不认识的参数报错,而不是悄悄当成位置参数。
func TestUnknownFlagIsAnError(t *testing.T) {
	fr, tasks := opsRelay(t, "windows/amd64", opsOK("Running\r\n"), opsOK(""), opsOK("Running\r\n"))
	err := cmdService(fr.cfg(), []string{"start", "-a", "a1", "--forse", "Spooler"})
	if err == nil || !strings.Contains(err.Error(), "--forse") {
		t.Errorf("不认识的 --forse 应报错,实际 err=%v", err)
	}
	if len(tasks()) != 0 {
		t.Errorf("参数不对就不该下发任务,实际 %d 个", len(tasks()))
	}
}
