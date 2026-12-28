package main

// 运维命令(service / proc / logs / sync / snapshot / watch)的行为:flag 的值不算位置参数、
// 按目标 Agent 的平台选方言、失败如实报告(非零退出码)。
//
// 假 Relay 记录每个下发的任务,按「下发顺序」回预设的结果。每条测试都对修前的代码红过。

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// opsTask 是假 Relay 收到的一次任务下发。
type opsTask struct {
	Type    string
	Payload string
	Timeout int
}

// opsReply 是一个任务的结局。
type opsReply struct {
	ok     bool
	stdout string
	stderr string
	errMsg string
}

func opsOK(stdout string) opsReply { return opsReply{ok: true, stdout: stdout} }

// clixmlSvcMissing 是 PowerShell 报错在 stderr 里的真实形态(服务不存在)。
const clixmlSvcMissing = "#< CLIXML\r\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\"><S S=\"Error\">Get-Service : Cannot find any service with service name 'nope'._x000D__x000A_</S><S S=\"Error\">    + CategoryInfo          : ObjectNotFound: (nope:String) [Get-Service], ServiceCommandException_x000D__x000A_</S></Objs>"

// opsRelay 起一个假 Relay:Agent a1 的平台是 osName;任务按下发顺序回 replies(用完了重复最后一个)。
func opsRelay(t *testing.T, osName string, replies ...opsReply) (*fakeRelay, func() []opsTask) {
	t.Helper()
	fr := newFakeRelay(t)
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, `{"agents":[{"agent_id":"a1","hostname":"host-a1","os":"`+osName+
		`","version":"5.0.0","capabilities":["powershell","script"],"tags":{},"online_since":1700000000000}],"count":1}`))
	var mu sync.Mutex
	var ids []string
	var tasks []opsTask
	last := opsReply{}
	if len(replies) > 0 {
		last = replies[len(replies)-1]
	}
	fr.on("POST", "/api/tasks", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TaskID  string          `json:"task_id"`
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
			Timeout int             `json:"timeout"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		ids = append(ids, body.TaskID)
		tasks = append(tasks, opsTask{Type: body.Type, Payload: string(body.Payload), Timeout: body.Timeout})
		mu.Unlock()
		jsonHandler(http.StatusOK, `{"task_id":"`+body.TaskID+`","status":"pending"}`)(w, r)
	})
	fr.onPrefix("GET", "/api/tasks/", func(w http.ResponseWriter, r *http.Request) {
		id := path.Base(r.URL.Path)
		mu.Lock()
		idx := -1
		for i, x := range ids {
			if x == id {
				idx = i
				break
			}
		}
		mu.Unlock()
		if idx < 0 {
			jsonHandler(http.StatusNotFound, `{"error":"task not found"}`)(w, r)
			return
		}
		rep := last
		if idx < len(replies) {
			rep = replies[idx]
		}
		res := map[string]any{"success": rep.ok, "stdout": rep.stdout, "stderr": rep.stderr, "error": rep.errMsg}
		if !rep.ok {
			res["exit_code"] = 1
		}
		body, _ := json.Marshal(map[string]any{"task": map[string]any{"task_id": id, "status": "completed"}, "result": res})
		jsonHandler(http.StatusOK, string(body))(w, r)
	})
	return fr, func() []opsTask {
		mu.Lock()
		defer mu.Unlock()
		return append([]opsTask(nil), tasks...)
	}
}

// === service ===

// 按文档写法 `service start -a <agent> <name>`,服务名取到的是 agent id(posArg 把 -a 的值
// 当成了位置参数)——start/stop/restart 从没按文档的参数顺序工作过。
func TestServiceUsesTheServiceNameWhereverTheFlagsAre(t *testing.T) {
	cases := []struct {
		args   []string
		action string // 第 2 个任务里的 cmdlet
		before string
		after  string
	}{
		{[]string{"start", "-a", "a1", "Spooler"}, "Start-Service", "Stopped", "Running"},
		{[]string{"start", "Spooler", "-a", "a1"}, "Start-Service", "Stopped", "Running"},
		{[]string{"start", "-a=a1", "Spooler"}, "Start-Service", "Stopped", "Running"},
		{[]string{"stop", "-a", "a1", "Spooler"}, "Stop-Service", "Running", "Stopped"},
		{[]string{"restart", "Spooler", "-a=a1"}, "Restart-Service", "Running", "Running"},
	}
	for _, c := range cases {
		fr, tasks := opsRelay(t, "windows/amd64", opsOK(c.before+"\r\n"), opsOK(""), opsOK(c.after+"\r\n"))
		var err error
		out := captureStdout(t, func() { err = cmdService(fr.cfg(), c.args) })
		if err != nil {
			t.Errorf("%v: 不该报错: %v", c.args, err)
			continue
		}
		got := tasks()
		if len(got) != 3 {
			t.Errorf("%v: 应下发 3 个任务(查状态 / 操作 / 查状态),实际 %d", c.args, len(got))
			continue
		}
		for i, task := range got {
			if !strings.Contains(task.Payload, "'Spooler'") || strings.Contains(task.Payload, "a1") {
				t.Errorf("%v: 第 %d 个任务应针对服务 Spooler,实际 %s", c.args, i+1, task.Payload)
			}
		}
		if !strings.Contains(got[1].Payload, c.action) {
			t.Errorf("%v: 第 2 个任务应是 %s: %s", c.args, c.action, got[1].Payload)
		}
		if !strings.Contains(out, c.after) {
			t.Errorf("%v: 应报告新状态 %s: %s", c.args, c.after, out)
		}
	}
}

// systemctl 只认小写的 active / inactive:`service list --status Running` 在 Linux 上原样传的是
// `--state=Running`,一个单元都列不出来。
func TestServiceListStatusMatchesTheDialect(t *testing.T) {
	for _, c := range []struct{ status, sh, ps string }{
		{"Running", "--state=active", "Where Status -eq 'Running'"},
		{"Stopped", "--state=inactive", "Where Status -eq 'Stopped'"},
		{"Failed", "--state=failed", "Where Status -eq 'Failed'"},
	} {
		if !strings.Contains(serviceListSh(c.status), c.sh) {
			t.Errorf("%s: Linux 侧应换成 %s,实际 %s", c.status, c.sh, serviceListSh(c.status))
		}
		if !strings.Contains(serviceListPS(c.status), c.ps) {
			t.Errorf("%s: Windows 侧应保持 %s,实际 %s", c.status, c.ps, serviceListPS(c.status))
		}
	}
}

// 操作「成功」但状态没变(start 之后还是 Stopped):不能打 ✅。
func TestServiceReportsWhenTheActionDidNotTakeEffect(t *testing.T) {
	fr, _ := opsRelay(t, "windows/amd64", opsOK("Stopped\r\n"), opsOK(""), opsOK("Stopped\r\n"))
	var err error
	out := captureStdout(t, func() { err = cmdService(fr.cfg(), []string{"start", "-a", "a1", "Spooler"}) })
	if err == nil {
		t.Fatalf("状态没变成 Running 应报错,实际输出: %s", out)
	}
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Errorf("退出码应是 %d(任务失败),实际 %d", exitTaskFail, code)
	}
	if !strings.Contains(err.Error(), "Stopped") {
		t.Errorf("报错应带上实际状态: %v", err)
	}
	if strings.Contains(out, "✅") {
		t.Errorf("失败时不应打印成功: %s", out)
	}
}

// 服务不存在:状态查询就失败,不该再去下发操作。
func TestServiceMissingServiceDoesNotRunTheAction(t *testing.T) {
	fr, tasks := opsRelay(t, "windows/amd64", opsReply{errMsg: "exit exit status 1", stderr: clixmlSvcMissing})
	var err error
	captureStdout(t, func() { err = cmdService(fr.cfg(), []string{"start", "-a", "a1", "nope"}) })
	if err == nil {
		t.Fatal("服务不存在应报错")
	}
	if n := len(tasks()); n != 1 {
		t.Errorf("服务不存在时只该有 1 个查状态的任务,实际下发了 %d 个", n)
	}
	if !strings.Contains(err.Error(), "Cannot find any service") {
		t.Errorf("报错应带上远端的原因: %v", err)
	}
}

// Get-Service / Stop-Service 的 -Name 认通配符:`service stop -a <agent> '*'` 会停掉所有服务
// (本机 338 个),'[a-z]32time' 取到的是 W32Time。Windows 上名字按字面量交给 cmdlet;
// Linux 上 systemctl 把 * ? [ 当模式,带这些字符的服务名直接拒。
func TestServiceNameIsLiteralNotAPattern(t *testing.T) {
	fr, tasks := opsRelay(t, "windows/amd64", opsOK("Running\r\n"), opsOK(""), opsOK("Stopped\r\n"))
	var err error
	captureStdout(t, func() { err = cmdService(fr.cfg(), []string{"stop", "-a", "a1", "a*"}) })
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	got := tasks()
	if len(got) != 3 {
		t.Fatalf("应下发 3 个任务,实际 %d", len(got))
	}
	for i, task := range got {
		if !strings.Contains(task.Payload, `[WildcardPattern]::Escape('a*')`) {
			t.Errorf("第 %d 个任务应按字面量匹配服务名,实际 %s", i+1, task.Payload)
		}
	}

	for _, name := range []string{"a*", "a?b", "[a-z]x"} {
		fr, tasks = opsRelay(t, "linux/amd64", opsOK("active\n"))
		err = cmdService(fr.cfg(), []string{"stop", "-a", "a1", name})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("Linux 上带通配符的服务名 %s 应报错并指明,实际 err=%v", name, err)
		}
		if n := len(tasks()); n != 0 {
			t.Errorf("%s: 不该下发任务,实际 %d 个", name, n)
		}
	}
}

// Get-Process / Stop-Process 的 -Name 同样认通配符(本机 '*' 匹配 544 个进程);Linux 上
// pkill -x 按正则匹配,不转义时 'a.b' 会连 axb 一起结束。
func TestProcNameIsLiteralNotAPattern(t *testing.T) {
	for _, c := range []struct{ osName, name, want string }{
		{"windows/amd64", "a*", `Stop-Process -Name ([WildcardPattern]::Escape('a*')) -Force`},
		{"linux/amd64", "a.b", `pkill -9 -x -- 'a\.b' || { echo "no process named:" 'a.b' >&2; exit 1; }`},
	} {
		fr, tasks := opsRelay(t, c.osName, opsOK(""))
		var err error
		captureStdout(t, func() { err = cmdProc(fr.cfg(), []string{"kill", "-a", "a1", c.name}) })
		if err != nil {
			t.Fatalf("%s: 不该报错: %v", c.osName, err)
		}
		got := tasks()
		if len(got) != 1 {
			t.Fatalf("%s: 应下发 1 个任务,实际 %d", c.osName, len(got))
		}
		if cmd := opsCommand(opsTask{Type: got[0].Type, Payload: got[0].Payload}); !strings.Contains(cmd, c.want) {
			t.Errorf("%s: 进程名应按字面量匹配,实际 %s", c.osName, cmd)
		}
	}
}

// === proc ===

func TestProcKillTargetsThePidWhereverTheFlagsAre(t *testing.T) {
	for _, args := range [][]string{
		{"kill", "-a", "a1", "4242"},
		{"kill", "4242", "-a", "a1"},
	} {
		fr, tasks := opsRelay(t, "windows/amd64", opsOK(""))
		var err error
		captureStdout(t, func() { err = cmdProc(fr.cfg(), args) })
		if err != nil {
			t.Errorf("%v: 不该报错: %v", args, err)
			continue
		}
		got := tasks()
		if len(got) != 1 {
			t.Errorf("%v: 应下发 1 个任务,实际 %d", args, len(got))
			continue
		}
		if !strings.Contains(got[0].Payload, "4242") || strings.Contains(got[0].Payload, "a1") {
			t.Errorf("%v: 应结束进程 4242,实际命令 %s", args, got[0].Payload)
		}
	}
}

// 进程不存在:任务失败,不能报「killed」。
func TestProcKillFailureIsNotReportedAsKilled(t *testing.T) {
	fr, _ := opsRelay(t, "windows/amd64", opsReply{errMsg: "exit exit status 1",
		stderr: "#< CLIXML\r\n<Objs><S S=\"Error\">Stop-Process : Cannot find a process with the process identifier 4242._x000D__x000A_</S></Objs>"})
	var err error
	out := captureStdout(t, func() { err = cmdProc(fr.cfg(), []string{"kill", "-a", "a1", "4242"}) })
	if err == nil {
		t.Fatalf("进程不存在应报错,实际输出: %s", out)
	}
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Errorf("退出码应是 %d,实际 %d", exitTaskFail, code)
	}
	if !strings.Contains(err.Error(), "Cannot find a process") {
		t.Errorf("报错应带上远端的原因: %v", err)
	}
	if strings.Contains(out, "killed") {
		t.Errorf("失败时不应打印 killed: %s", out)
	}
}

// === logs:方言与参数 ===

// opsCommand 取任务 payload 里的命令正文(PowerShell 的 command / 脚本的 content)。
func opsCommand(task opsTask) string {
	var p map[string]string
	_ = json.Unmarshal([]byte(task.Payload), &p)
	if p["command"] != "" {
		return p["command"]
	}
	return p["content"]
}

// Linux Agent 上的 read / list / search 发的是 powershell 任务——从没工作过;路径也被取成了 agent id。
func TestLogsCommandsMatchTheAgentDialect(t *testing.T) {
	cases := []struct {
		args    []string
		linux   []string // sh 脚本里应有
		windows []string // PowerShell 命令里应有
	}{
		{[]string{"read", "-a", "a1", "/var/log/syslog", "--limit", "5"}, []string{"f='/var/log/syslog'", `tail -n 5 -- "$f"`}, []string{"-LiteralPath '/var/log/syslog'", "-Tail 5"}},
		{[]string{"list", "-a", "a1", "/var/log"}, []string{"d='/var/log'"}, []string{"-LiteralPath '/var/log'"}},
		{[]string{"search", "-a", "a1", "/var/log/syslog", "ERROR", "--max", "3"}, []string{"f='/var/log/syslog'", "grep -m 3 -e 'ERROR'"}, []string{"-LiteralPath '/var/log/syslog'", "-First 3"}},
	}
	for _, c := range cases {
		for _, osName := range []string{"linux/amd64", "windows/amd64"} {
			fr, tasks := opsRelay(t, osName, opsOK("line\n"))
			var err error
			captureStdout(t, func() { err = cmdLogs(fr.cfg(), c.args) })
			if err != nil {
				t.Errorf("%v @%s: 不该报错: %v", c.args, osName, err)
				continue
			}
			got := tasks()
			if len(got) != 1 {
				t.Errorf("%v @%s: 应下发 1 个任务,实际 %d", c.args, osName, len(got))
				continue
			}
			wantType, wants := "script", c.linux
			if osName != "linux/amd64" {
				wantType, wants = "powershell", c.windows
			}
			if got[0].Type != wantType {
				t.Errorf("%v @%s: 任务类型应是 %s,实际 %s(%s)", c.args, osName, wantType, got[0].Type, got[0].Payload)
			}
			for _, want := range wants {
				if cmd := opsCommand(got[0]); !strings.Contains(cmd, want) {
					t.Errorf("%v @%s: 命令应含 %s,实际 %s", c.args, osName, want, cmd)
				}
			}
		}
	}
}

// 数值 flag 写在路径前面时,flag 的值被当成了路径。
func TestLogsNumericFlagsMayPrecedeThePath(t *testing.T) {
	cases := []struct {
		args  []string
		wants []string
	}{
		{[]string{"read", "--limit", "5", "-a", "a1", `C:\logs\a.log`}, []string{`-LiteralPath 'C:\logs\a.log'`, "-Tail 5"}},
		{[]string{"search", "-a", "a1", "--max", "3", `C:\logs\a.log`, "ERROR"}, []string{`-LiteralPath 'C:\logs\a.log'`, "-First 3"}},
		{[]string{"list", "-a", "a1", `C:\log dir`}, []string{`-LiteralPath 'C:\log dir'`}},
	}
	for _, c := range cases {
		fr, tasks := opsRelay(t, "windows/amd64", opsOK("line\n"))
		var err error
		captureStdout(t, func() { err = cmdLogs(fr.cfg(), c.args) })
		if err != nil {
			t.Errorf("%v: 不该报错: %v", c.args, err)
			continue
		}
		got := tasks()
		if len(got) != 1 {
			t.Errorf("%v: 应下发 1 个任务,实际 %d", c.args, len(got))
			continue
		}
		for _, want := range c.wants {
			if cmd := opsCommand(got[0]); !strings.Contains(cmd, want) {
				t.Errorf("%v: 命令应含 %s,实际 %s", c.args, want, cmd)
			}
		}
	}
}

// 文件不存在:远端的说明要让人看到,退出码是 2。
func TestLogsReadMissingFileIsAnError(t *testing.T) {
	fr, _ := opsRelay(t, "windows/amd64", opsReply{errMsg: "exit exit status 1",
		stderr: "#< CLIXML\r\n<Objs><S S=\"Error\">Get-Content : Cannot find path 'C:\\nope.log' because it does not exist._x000D__x000A_</S></Objs>"})
	var err error
	out := captureStdout(t, func() { err = cmdLogs(fr.cfg(), []string{"read", "-a", "a1", `C:\nope.log`}) })
	if err == nil {
		t.Fatalf("文件不存在应报错,实际输出: %q", out)
	}
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Errorf("退出码应是 %d,实际 %d", exitTaskFail, code)
	}
	if !strings.Contains(err.Error(), "Cannot find path") {
		t.Errorf("报错应带上远端的原因: %v", err)
	}
}

// === sync ===

// 有文件传失败时 sync 仍退出 0(「✅ 同步完成」),脚本里发现不了。
func TestSyncReportsFailedFilesAsFailure(t *testing.T) {
	src := t.TempDir()
	for _, f := range []string{"a.txt", "sub/b.txt"} {
		if err := os.MkdirAll(filepath.Join(src, filepath.Dir(f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 建目录的任务成功;上传接口没注册(404)→ 两个文件都失败
	fr, _ := opsRelay(t, "windows/amd64", opsOK(""))
	var err error
	out := captureStdout(t, func() { err = cmdSync(fr.cfg(), []string{"push", "-a", "a1", src, `C:\dst`}) })
	if err == nil {
		t.Fatalf("有文件失败应报错,实际输出: %s", out)
	}
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Errorf("退出码应是 %d,实际 %d", exitTaskFail, code)
	}
	if !strings.Contains(err.Error(), "2") {
		t.Errorf("报错应带上失败个数: %v", err)
	}
}

// === snapshot diff ===

// 坏 JSON 被当成空快照:四个字段全打「✅ 无变化」。(不带 -a 的写法 `snapshot diff a.json b.json`
// 修前更早就坏了:取不到第二个文件名,直接报用法错误——这条测试修前是「因为错误的原因」通过的,
// 所以这里要求报错里指明是哪个文件、为什么。)
func TestSnapshotDiffRejectsInvalidJSON(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(good, []byte(`{"services":"a b","ports":"80,443"}`), 0o644)
	_ = os.WriteFile(bad, []byte(`{"services": a b`), 0o644)
	var err error
	out := captureStdout(t, func() { err = cmdSnapshot(newFakeRelay(t).cfg(), []string{"diff", good, bad}) })
	if err == nil {
		t.Fatalf("坏 JSON 应报错,实际输出: %s", out)
	}
	if !strings.Contains(err.Error(), "bad.json") {
		t.Errorf("报错应指明哪个文件不是合法的快照: %v", err)
	}
	if strings.Contains(out, "无变化") {
		t.Errorf("坏 JSON 不该报「无变化」: %s", out)
	}
}

// 端口是逗号分隔的一串:多了一个端口不该整串算一条差异;输出按名字排序。
func TestSnapshotDiffComparesPortsIndividuallyAndSorted(t *testing.T) {
	dir := t.TempDir()
	s1 := filepath.Join(dir, "s1.json")
	s2 := filepath.Join(dir, "s2.json")
	_ = os.WriteFile(s1, []byte(`{"ports":"443,80","services":"zeta\nalpha"}`), 0o644)
	_ = os.WriteFile(s2, []byte(`{"ports":"80,443,8080","services":"alpha\ngamma\nbeta\nzeta"}`), 0o644)
	var err error
	out := captureStdout(t, func() { err = cmdSnapshot(newFakeRelay(t).cfg(), []string{"diff", s1, s2}) })
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if !strings.Contains(out, "+ 8080") || strings.Contains(out, "80,443,8080") {
		t.Errorf("端口应逐个比较: %s", out)
	}
	if !strings.Contains(out, "+ beta") || !strings.Contains(out, "+ gamma") {
		t.Errorf("服务多出 beta / gamma 应报出来: %s", out)
	}
	if strings.Index(out, "+ beta") > strings.Index(out, "+ gamma") {
		t.Errorf("输出应按名字排序: %s", out)
	}
}

// 按文档写法 `snapshot diff -a <agent> <snap1> <snap2>`:第一个快照名被取成了 agent id。
func TestSnapshotDiffNamesWhereverTheFlagsAre(t *testing.T) {
	dir := t.TempDir()
	s1 := filepath.Join(dir, "s1.json")
	s2 := filepath.Join(dir, "s2.json")
	_ = os.WriteFile(s1, []byte(`{"ports":"80"}`), 0o644)
	_ = os.WriteFile(s2, []byte(`{"ports":"80,443"}`), 0o644)
	var err error
	out := captureStdout(t, func() { err = cmdSnapshot(newFakeRelay(t).cfg(), []string{"diff", "-a", "a1", s1, s2}) })
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if !strings.Contains(out, "+ 443") {
		t.Errorf("应报出多出的端口 443: %s", out)
	}
}

// === watch ===

// watchRelay 起假 Relay(任务按顺序回 replies)并记录创建的 cron 规则。
func watchRelay(t *testing.T, osName string, replies ...opsReply) (*fakeRelay, func() cronRuleCLI) {
	t.Helper()
	fr, _ := opsRelay(t, osName, replies...)
	var mu sync.Mutex
	var rule cronRuleCLI
	fr.on("POST", "/api/crons", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(b, &rule)
		mu.Unlock()
		jsonHandler(http.StatusOK, string(b))(w, r)
	})
	return fr, func() cronRuleCLI {
		mu.Lock()
		defer mu.Unlock()
		return rule
	}
}

// watchRuleCommand 取规则里的检查命令正文。
func watchRuleCommand(rule cronRuleCLI) string {
	return opsCommand(opsTask{Type: rule.TaskType, Payload: string(rule.Payload)})
}

// watch add 只会生成 powershell 规则:Linux Agent 上每分钟失败一次。
func TestWatchAddMatchesTheAgentDialect(t *testing.T) {
	for _, c := range []struct{ osName, taskType, want string }{
		{"linux/amd64", "script", "systemctl is-active --quiet -- 'nginx'"},
		{"windows/amd64", "powershell", "Get-Service -Name ([WildcardPattern]::Escape('nginx'))"},
	} {
		fr, rule := watchRelay(t, c.osName, opsOK("Running\r\n")) // 查服务是否存在的任务
		var err error
		captureStdout(t, func() { err = cmdWatch(fr.cfg(), []string{"add", "-a", "a1", "--svc", "nginx"}) })
		if err != nil {
			t.Fatalf("%s: 不该报错: %v", c.osName, err)
		}
		got := rule()
		cmd := watchRuleCommand(got)
		if got.TaskType != c.taskType || !strings.Contains(cmd, c.want) {
			t.Errorf("%s: 规则应是 %s 任务且用各方言的检查命令,实际 type=%s cmd=%s", c.osName, c.taskType, got.TaskType, cmd)
		}
		if !strings.Contains(cmd, "reins-watch") || !strings.Contains(cmd, "restarted") {
			t.Errorf("%s: 检查命令应带标记与拉起分支: %s", c.osName, cmd)
		}
	}
}

// 服务不存在时不建规则——否则这条规则每分钟失败一次。
func TestWatchAddMissingServiceCreatesNoRule(t *testing.T) {
	fr, _ := watchRelay(t, "windows/amd64", opsReply{errMsg: "exit exit status 1", stderr: clixmlSvcMissing})
	var err error
	captureStdout(t, func() { err = cmdWatch(fr.cfg(), []string{"add", "-a", "a1", "--svc", "nope"}) })
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("服务不存在应报错并指明服务: %v", err)
	}
	if n := len(fr.requests("POST", "/api/crons")); n != 0 {
		t.Errorf("服务不存在时不该创建规则,实际创建了 %d 条", n)
	}
}

// 文档里的 --restart <命令> 此前被忽略(打印的「重启命令」是自己拼的)。
func TestWatchAddUsesTheGivenRestartCommand(t *testing.T) {
	fr, rule := watchRelay(t, "windows/amd64", opsOK(""))
	restart := `D:\app\myapp.exe --worker`
	var err error
	captureStdout(t, func() { err = cmdWatch(fr.cfg(), []string{"add", "-a", "a1", "--proc", "myapp", "--restart", restart}) })
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	cmd := watchRuleCommand(rule())
	if !strings.Contains(cmd, restart) {
		t.Errorf("检查命令应使用给定的 --restart: %s", cmd)
	}
	if !strings.Contains(cmd, "Get-Process -Name ([WildcardPattern]::Escape('myapp'))") || !strings.Contains(cmd, "restarted") {
		t.Errorf("检查命令应查进程并在不在时拉起: %s", cmd)
	}
}

// Linux 上没有「按名字启动进程」的通用命令:守护进程必须给 --restart。
func TestWatchAddLinuxProcessNeedsRestart(t *testing.T) {
	fr, rule := watchRelay(t, "linux/amd64", opsOK(""))
	err := cmdWatch(fr.cfg(), []string{"add", "-a", "a1", "--proc", "myapp"})
	if err == nil || !strings.Contains(err.Error(), "--restart") {
		t.Fatalf("没给启动命令应报错: %v", err)
	}
	if n := len(fr.requests("POST", "/api/crons")); n != 0 {
		t.Errorf("不该创建规则,实际创建了 %d 条", n)
	}
	err = cmdWatch(fr.cfg(), []string{"add", "-a", "a1", "--proc", "myapp", "--restart", "systemctl start myapp"})
	if err != nil {
		t.Fatalf("给了 --restart 不该报错: %v", err)
	}
	got := rule()
	cmd := watchRuleCommand(got)
	if got.TaskType != "script" || !strings.Contains(cmd, "pgrep -x -- 'myapp'") || !strings.Contains(cmd, "systemctl start myapp") {
		t.Errorf("应是 sh 规则:pgrep 查、给定的命令拉起,实际 type=%s cmd=%s", got.TaskType, cmd)
	}
}

// watch list 认得出 sh 写的守护规则(此前只匹配 PowerShell 关键字,新规则靠标记认)。
func TestWatchListSeesScriptRules(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/crons", jsonHandler(http.StatusOK,
		`{"crons":[{"id":"c1","cron_expr":"* * * * *","task_type":"script","agent_id":"a1","timeout":30,`+
			`"payload":{"content":"# reins-watch\nif ! systemctl is-active --quiet -- 'nginx'; then systemctl start -- 'nginx'; echo restarted; fi","lang":"sh"}},`+
			`{"id":"c2","cron_expr":"0 3 * * *","task_type":"powershell","agent_id":"a1","timeout":30,"payload":{"command":"Get-Date"}},`+
			`{"id":"c3","cron_expr":"0 4 * * *","task_type":"powershell","agent_id":"a1","timeout":30,"payload":{"command":"$p=Get-Process -Name 'x'; if(-not $p){Start-Process 'x'}"}}],`+
			`"count":3,"enabled":true}`))
	var err error
	out := captureStdout(t, func() { err = cmdWatch(fr.cfg(), []string{"list"}) })
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if !strings.Contains(out, "c1") || !strings.Contains(out, "c3") {
		t.Errorf("应列出 sh 规则 c1 与旧写法的规则 c3: %s", out)
	}
	if strings.Contains(out, "c2") {
		t.Errorf("普通定时规则 c2 不该被当成守护规则: %s", out)
	}
}

// watch check 把服务名 / 进程名原样拼进远端命令(单引号即注入)。
func TestWatchCheckQuotesTheTarget(t *testing.T) {
	for _, c := range []struct{ osName, flag, escaped string }{
		{"windows/amd64", "--svc", `-Name ([WildcardPattern]::Escape('it''s'))`},
		{"windows/amd64", "--proc", `-Name ([WildcardPattern]::Escape('it''s'))`},
		{"linux/amd64", "--svc", `u='it'\''s'`},
		{"linux/amd64", "--proc", `-- 'it'\''s'`},
	} {
		fr, tasks := opsRelay(t, c.osName, opsOK(""))
		var err error
		captureStdout(t, func() { err = cmdWatch(fr.cfg(), []string{"check", "-a", "a1", c.flag, "it's"}) })
		if err != nil {
			t.Fatalf("%s %s: 不该报错: %v", c.osName, c.flag, err)
		}
		got := tasks()
		if len(got) != 1 {
			t.Fatalf("%s %s: 应只下发一个任务,实际 %d", c.osName, c.flag, len(got))
		}
		if cmd := opsCommand(opsTask{Type: got[0].Type, Payload: got[0].Payload}); !strings.Contains(cmd, c.escaped) {
			t.Errorf("%s %s: 名字里的单引号应转义,实际 %s", c.osName, c.flag, cmd)
		}
	}
}

// 服务名 / 进程名先校验(与 watch add 同一套),两个都给、都没给也是错:一律不下发任务。
func TestWatchCheckValidatesTheTarget(t *testing.T) {
	for _, args := range [][]string{
		{"check", "-a", "a1", "--svc", "-x"},
		{"check", "-a", "a1", "--proc", "a\nb"},
		{"check", "-a", "a1", "--svc", "w32time", "--proc", "w32time"},
		{"check", "-a", "a1"},
		{"check", "--svc", "w32time"},
	} {
		fr, tasks := opsRelay(t, "windows/amd64", opsOK(""))
		if err := cmdWatch(fr.cfg(), args); err == nil {
			t.Errorf("%v: 应报错", args)
		}
		if n := len(tasks()); n != 0 {
			t.Errorf("%v: 不该下发任务,实际 %d 个", args, n)
		}
	}
}

// 平台查不到时两种方言都试(PowerShell 被拒后换 sh),与其它运维命令一致。
func TestWatchCheckTriesBothDialectsWhenPlatformUnknown(t *testing.T) {
	fr, tasks := opsRelay(t, "", opsReply{errMsg: "capability rejected"}, opsOK("active\r"))
	var err error
	out := captureStdout(t, func() { err = cmdWatch(fr.cfg(), []string{"check", "-a", "a1", "--svc", "nginx"}) })
	if err != nil || !strings.Contains(out, "active") {
		t.Fatalf("PowerShell 失败后应换 sh 并打印结果,实际 err=%v out=%q", err, out)
	}
	got := tasks()
	if len(got) != 2 || got[0].Type != "powershell" || got[1].Type != "script" {
		t.Errorf("应先 powershell 后 script,实际 %+v", got)
	}
}

// 服务查不到按失败报(退出码 2、带服务名);进程不在是正常答案(说明未运行、退出码 0)。
func TestWatchCheckReportsMissingTargets(t *testing.T) {
	fr, _ := opsRelay(t, "windows/amd64", opsReply{errMsg: "exit exit status 1", stderr: clixmlSvcMissing})
	err := cmdWatch(fr.cfg(), []string{"check", "-a", "a1", "--svc", "nope"})
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("服务不存在应报错并指明服务: %v", err)
	}
	if code := exitCodeFor(err); code != exitTaskFail {
		t.Errorf("退出码应是 %d,实际 %d", exitTaskFail, code)
	}

	fr, _ = opsRelay(t, "windows/amd64", opsOK(""))
	out := captureStdout(t, func() { err = cmdWatch(fr.cfg(), []string{"check", "-a", "a1", "--proc", "nope"}) })
	if err != nil || !strings.Contains(out, "nope 未运行") {
		t.Errorf("进程不在应说明未运行,实际 err=%v out=%q", err, out)
	}
}

// 守护进程要给名字,不是 PID:进程重启后 PID 就变了,按 PID 写的规则每分钟拉起一次。
func TestWatchAddProcRejectsPID(t *testing.T) {
	for _, osName := range []string{"windows/amd64", "linux/amd64"} {
		fr, _ := watchRelay(t, osName, opsOK(""), opsOK(""))
		err := cmdWatch(fr.cfg(), []string{"add", "-a", "a1", "--proc", "4242", "--restart", "start myapp"})
		if err == nil || !strings.Contains(err.Error(), "PID") {
			t.Errorf("%s: --proc 给 PID 应报错并说明,实际 err=%v", osName, err)
		}
		if n := len(fr.requests("POST", "/api/crons")); n != 0 {
			t.Errorf("%s: 不该创建规则,实际创建了 %d 条", osName, n)
		}
	}
}

// Linux 的进程名(comm)最长 15 个字符:pgrep -x 对更长的名字永远匹配不到,这条规则会每分钟
// 把进程拉起一次。名字超过 15 个字符就不建规则,说明原因。
func TestWatchAddLinuxProcessNameOver15CharsIsRejected(t *testing.T) {
	long := "my-very-long-process-name"
	fr, _ := watchRelay(t, "linux/amd64", opsOK(""))
	err := cmdWatch(fr.cfg(), []string{"add", "-a", "a1", "--proc", long, "--restart", "systemctl start myapp"})
	if err == nil || !strings.Contains(err.Error(), "15") || !strings.Contains(err.Error(), long) {
		t.Errorf("名字超过 15 个字符应报错并说明,实际 err=%v", err)
	}
	if n := len(fr.requests("POST", "/api/crons")); n != 0 {
		t.Errorf("不该创建规则,实际创建了 %d 条", n)
	}
}

// === runOpsTask ===

// 任务失败只回「exit exit status 1」、退出码 1:远端 stderr 里的原因被丢掉,退出码也不符合约定(2)。
func TestOpsTaskFailureCarriesTheReasonAndExitCode(t *testing.T) {
	fr, _ := opsRelay(t, "windows/amd64", opsReply{errMsg: "exit exit status 1", stderr: clixmlSvcMissing})
	_, err := runOpsTask(fr.cfg(), "a1", "Get-Service -Name 'nope'", 10)
	if err == nil {
		t.Fatal("任务失败应报错")
	}
	if code := exitCodeOf(err); code != exitTaskFail {
		t.Errorf("退出码应是 %d,实际 %d", exitTaskFail, code)
	}
	if !strings.Contains(err.Error(), "Cannot find any service") {
		t.Errorf("报错应带上远端 stderr 的原因: %v", err)
	}
}

// 背靠背下发的任务 ID 必须互不相同:ID 曾是 "ops-" + time.Now().UnixNano(),Windows 上时钟粒度粗,
// 隔着一次本机 HTTP 往返的两个任务就撞了 ID(本机 200 个里 56 个重复),Relay 对重复的 task_id
// 回 409——多步命令(service 的「查状态 → 操作 → 再查状态」、sync pull 的逐文件 stat)会间歇性失败。
func TestOpsTaskIDsAreUniqueBackToBack(t *testing.T) {
	fr, _ := opsRelay(t, "windows/amd64", opsOK("x"))
	const n = 200
	for i := 0; i < n; i++ {
		if _, err := runOpsTask(fr.cfg(), "a1", "Get-Date", 5); err != nil {
			t.Fatalf("第 %d 个任务不该失败: %v", i+1, err)
		}
	}
	count := map[string]int{}
	for _, req := range fr.requests("POST", "/api/tasks") {
		var body struct {
			TaskID string `json:"task_id"`
		}
		_ = req.json(&body)
		if body.TaskID == "" {
			t.Error("任务 ID 不该为空")
			continue
		}
		count[body.TaskID]++
	}
	dup := 0
	for _, c := range count {
		if c > 1 {
			dup += c - 1
		}
	}
	if dup > 0 {
		t.Errorf("背靠背下发的 %d 个任务里有 %d 个与前面的任务 ID 相同(共 %d 个不同的 ID)", n, dup, len(count))
	}
}

// === sync pull ===

// 列目录让远端直接给相对路径(此前拿绝对路径再去掉前缀猜,猜不对就写到别处);
// 目录不存在时任务失败。
func TestSyncPullAsksTheAgentForRelativePaths(t *testing.T) {
	fr, tasks := opsRelay(t, "windows/amd64", opsOK("a.txt\nsub\b.txt\n"))
	var err error
	out := captureStdout(t, func() { err = cmdSync(fr.cfg(), []string{"pull", "-a", "a1", `C:\src`, t.TempDir()}) })
	if err == nil {
		t.Fatalf("下载接口不通,两个文件都该失败: %s", out)
	}
	if code := exitCodeOf(err); code != exitTaskFail || !strings.Contains(err.Error(), "2 个文件") {
		t.Errorf("应报 2 个文件失败、退出码 2,实际 err=%v code=%d", err, exitCodeOf(err))
	}
	// 第 1 个任务是列目录;后面的是 fileDownload 自己下发的查询任务
	got := tasks()
	if len(got) == 0 {
		t.Fatal("应有列目录任务")
	}
	if cmd := opsCommand(got[0]); !strings.Contains(cmd, `Resolve-Path -LiteralPath 'C:\src'`) || !strings.Contains(cmd, "FullName.Substring($root.Length)") {
		t.Errorf("列目录应返回相对根目录的路径: %s", cmd)
	}
}

func TestSyncPullMissingRemoteDirIsAnError(t *testing.T) {
	fr, _ := opsRelay(t, "windows/amd64", opsReply{errMsg: "exit exit status 1"})
	err := cmdSync(fr.cfg(), []string{"pull", "-a", "a1", `C:\nope`, t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), `C:\nope`) {
		t.Errorf("远端目录不存在应报错并指明目录: %v", err)
	}
}

func TestSyncRejectsBadParallelism(t *testing.T) {
	for _, j := range []string{"0", "-2", "abc", "65"} {
		err := cmdSync(newFakeRelay(t).cfg(), []string{"push", "-a", "a1", "-j", j, "src", "dst"})
		if err == nil || !strings.Contains(err.Error(), "-j") {
			t.Errorf("-j %s 应被拒绝,实际 err=%v", j, err)
		}
	}
}

// 远端给的路径要拼进本地路径:越界的不能落盘。
func TestSafeRelPath(t *testing.T) {
	ok := map[string]string{
		"a.txt":          "a.txt",
		"sub/b.txt":      "sub/b.txt",
		"./a.txt":        "a.txt",
		"sub/../a.txt":   "a.txt",
		`sub\deep\c.txt`: "sub/deep/c.txt",
	}
	for in, want := range ok {
		if got, err := safeRelPath(in); err != nil || got != want {
			t.Errorf("safeRelPath(%q) = %q, %v;应为 %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "   ", "..", "../x", "a/../../x", "/etc/passwd", `C:\Windows\x`, "file.txt:stream", "a\x00b"} {
		if got, err := safeRelPath(bad); err == nil {
			t.Errorf("safeRelPath(%q) 应拒绝,实际得到 %q", bad, got)
		}
	}
}
