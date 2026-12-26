package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// -o json 的逐条用例(2026-12-26,第五轮第三十二批)。普查(TestJSONMode*)只盯「stdout 纯不纯 / 成功有没有 JSON」,
// 这里盯各自的形状,以及普查走不到的分支。

// decodeOne 把 stdout 解成恰好一份 JSON 文档(多了少了都算失败)。
func decodeOne(t *testing.T, out string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(out))
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("stdout 不是一份 JSON 对象: %v\n%s", err, out)
	}
	if dec.More() {
		t.Fatalf("JSON 之后还有内容:\n%s", out)
	}
	return v
}

// TestTextOutFollowsJSONMode 给人看的文字:文本模式去 stdout,JSON 模式去 stderr。
// JSON 模式那一段要把 stderr 接住(captureStderr):不接的话它会混进 go test 自己的输出,
// 不带换行的最后几个字还会把后面的「--- PASS: …」粘走——按行首数结果的脚本就少数一条(第三十二批的门禁链撞到过)。
func TestTextOutFollowsJSONMode(t *testing.T) {
	if textOut() != os.Stdout {
		t.Fatalf("文本模式下文字应写 stdout")
	}
	out := captureStdout(t, func() {
		textf("a%d\n", 1)
		textln("b")
		textp("c")
	})
	if out != "a1\nb\nc" {
		t.Fatalf("文本模式下 textf / textln / textp 写 stdout,实际 %q", out)
	}
	withJSONMode(t)
	if textOut() != os.Stderr {
		t.Fatalf("JSON 模式下文字应写 stderr(stdout 只留给 JSON)")
	}
	// 同一段打印,两个流都接住:stdout 上一个字都不该有,文字原样去 stderr
	var out2 string
	errOut := captureStderr(t, func() {
		out2 = captureStdout(t, func() {
			textf("a%d\n", 1)
			textln("b")
			textp("c")
		})
	})
	if out2 != "" {
		t.Fatalf("JSON 模式下 textf / textln / textp 不该写 stdout,实际 %q", out2)
	}
	if errOut != "a1\nb\nc" {
		t.Fatalf("JSON 模式下 textf / textln / textp 应写 stderr,实际 stderr %q", errOut)
	}
}

// TestNoDirectStdoutPrints 命令代码里不许再直接往 stdout 打印:fmt.Print* 一律走 stdout,JSON 模式下会把
// 文字混到 JSON 前后(第五轮第三十二批修的就是这个——28 个文件 408 处)。用 textf / textln / textp。
// 例外只有两处:io.go(textOut 一族自己)、completion.go(往 stdout 打的是补全脚本);
// `fmt.Println(string(…))` 是各命令自己的 JSON 输出,也放过。
func TestNoDirectStdoutPrints(t *testing.T) {
	toStdout := regexp.MustCompile(`\bfmt\.(Print|Printf|Println)\(|\bfmt\.Fprint(f|ln)?\(os\.Stdout\b`)
	allowedFile := map[string]bool{"io.go": true, "completion.go": true}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var bad []string
	checked := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || allowedFile[name] {
			continue
		}
		checked++
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.Contains(line, "fmt.Println(string(") {
				continue
			}
			if toStdout.MatchString(line) {
				bad = append(bad, name+":"+strconv.Itoa(i+1)+": "+trimmed)
			}
		}
	}
	if checked < 20 {
		t.Fatalf("只扫了 %d 个源文件——是不是没在包目录里跑?", checked)
	}
	if len(bad) > 0 {
		t.Errorf("命令代码里直接往 stdout 打印(请改用 textf / textln / textp,或 outputJSON):\n%s",
			strings.Join(bad, "\n"))
	}
}

// TestOutputOpsJSON 「跑一段脚本看输出」的命令在 JSON 模式下的形状。
func TestOutputOpsJSON(t *testing.T) {
	cases := []struct {
		name, stdout, want string
	}{
		{"JSON 对象原样给出", `{"hostname":"h","cpu":3.5}`, `{"hostname":"h","cpu":3.5}`},
		{"JSON 数组原样给出", `[{"name":"Spooler"},{"name":"W32Time"}]`, `[{"name":"Spooler"},{"name":"W32Time"}]`},
		{"带 BOM 的 JSON 也认", "\ufeff{\"a\":1}", `{"a":1}`},
		{"前后夹着空白的 JSON 也认", "\n\n[1]\n", `[1]`},
		{"文本包成任务结果", "Name,Status\nSpooler,Running\n", `{"stdout":"Name,Status\nSpooler,Running\n","stderr":"warn","exit_code":0,"success":true}`},
		{"空输出也包", "", `{"stdout":"","stderr":"warn","exit_code":0,"success":true}`},
		{"JSON 标量不算(包起来)", "Running", `{"stdout":"Running","stderr":"warn","exit_code":0,"success":true}`},
		{"截断的 JSON 包起来", `{"a":`, `{"stdout":"{\"a\":","stderr":"warn","exit_code":0,"success":true}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := captureStdout(t, func() { outputOpsJSON(opsResult{Stdout: c.stdout, Stderr: "warn", Success: true}) })
			var want any
			if err := json.Unmarshal([]byte(c.want), &want); err != nil {
				t.Fatal(err)
			}
			var got any
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("stdout 不是 JSON: %v\n%q", err, out)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("输出不对:\n got  %s\n want %v", out, want)
			}
		})
	}
	// 键名是小写的 stdout / stderr / exit_code / success;没有 error 时不带这个键
	out := captureStdout(t, func() { outputOpsJSON(opsResult{Stdout: "x", Success: true}) })
	if strings.Contains(out, "error") || strings.Contains(out, "Stdout") || !strings.Contains(out, `"exit_code": 0`) {
		t.Errorf("包起来的任务结果键名不对: %s", out)
	}
}

// compareRelay 两个 Agent 各回各的采集结果(按任务属于谁来答)。
func compareRelay(t *testing.T) *fakeRelay {
	t.Helper()
	fr := newFakeRelay(t)
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, `{"agents":[{"agent_id":"a1","os":"windows/amd64","tags":{}},{"agent_id":"a2","os":"windows/amd64","tags":{}}],"count":2}`))
	answers := map[string]string{
		"a1": `{"hostname":"h1","os":"W","memTotal":8192,"cpu":5,"services":"Spooler,W32Time,Winmgmt"}`,
		"a2": `{"hostname":"h2","os":"W","memTotal":8192,"cpu":5,"services":"Spooler,W32Time,Dhcp"}`,
	}
	var mu sync.Mutex
	owner := map[string]string{}
	fr.on("POST", "/api/tasks", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TaskID  string `json:"task_id"`
			AgentID string `json:"agent_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		owner[body.TaskID] = body.AgentID
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"task_id": body.TaskID, "status": "dispatched"})
	})
	fr.onPrefix("GET", "/api/tasks/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
		mu.Lock()
		agent := owner[id]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sweepTaskResult(id, answers[agent]))
	})
	return fr
}

// TestCompareCountsServicesIndividually 「自动启动服务」一行按服务逐个数:修前采集脚本是逗号分隔的清单、
// 这里按换行拆——整张清单算成一项,两边只要差一个服务,「独有」列出来的就是整张清单。
func TestCompareCountsServicesIndividually(t *testing.T) {
	withCacheDir(t)
	fr := compareRelay(t)
	var err error
	out := captureStdout(t, func() { err = cmdCompare(fr.cfg(), []string{"a1", "a2"}) })
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	if strings.Count(out, "3 个服务(1 独有)") != 2 {
		t.Errorf("两边各 3 个服务、各独有 1 个,实际输出:\n%s", out)
	}
	if !strings.Contains(out, "a1 独有: Winmgmt") || !strings.Contains(out, "a2 独有: Dhcp") || strings.Contains(out, "独有: Spooler,") {
		t.Errorf("「独有」只该列出真正独有的那一项:\n%s", out)
	}

	// JSON 模式:同一份数据
	withJSONMode(t)
	out = captureStdout(t, func() { err = cmdCompare(fr.cfg(), []string{"a1", "a2"}) })
	if err != nil {
		t.Fatalf("compare -o json: %v", err)
	}
	doc := decodeOne(t, out)
	if only, _ := doc["services_only"].(map[string]any); !reflect.DeepEqual(only["a1"], []any{"Winmgmt"}) || !reflect.DeepEqual(only["a2"], []any{"Dhcp"}) {
		t.Errorf("services_only 应是各一项,实际 %v", only)
	}
	if cnt, _ := doc["services"].(map[string]any); cnt["a2"] != float64(3) {
		t.Errorf("services.a2 应是 3,实际 %v", cnt)
	}
}

func TestSplitServiceList(t *testing.T) {
	for in, want := range map[string][]string{
		"a,b,c":        {"a", "b", "c"},
		"a,b\n c\r\nd": {"a", "b", "c", "d"},
		"":             {},
		"single":       {"single"},
	} {
		if got := splitServiceList(in); len(got) != len(want) {
			t.Errorf("splitServiceList(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestExecResultsSortedAndRuneSafe 文本模式下结果按 Agent ID 排序(修前是 map 的随机顺序),
// 长输出按字符截断(修前按字节:500 字节的中文被切掉最后一个字的一半)。
func TestExecResultsSortedAndRuneSafe(t *testing.T) {
	results := map[string]*execResult{
		"zeta":  {AgentID: "zeta", Success: true, Stdout: strings.Repeat("中", 600)},
		"alpha": {AgentID: "alpha", Success: true, Stdout: "ok-alpha"},
		"mid":   {AgentID: "mid", Success: false, Error: "boom"},
	}
	for i := 0; i < 8; i++ { // 修前随机顺序:多跑几遍总会撞上不是排序的那一遍
		out := captureStdout(t, func() { printExecResults(results) })
		if a, m, z := strings.Index(out, "alpha"), strings.Index(out, "mid"), strings.Index(out, "zeta"); a >= m || m >= z {
			t.Fatalf("结果应按 Agent ID 排序(alpha < mid < zeta),实际:\n%s", out)
		}
	}
	out := captureStdout(t, func() { printExecResults(results) })
	if n := strings.Count(out, "中"); n != 500 {
		t.Errorf("长输出应截到 500 个字符,实际 %d 个", n)
	}
	if !strings.Contains(out, strings.Repeat("中", 500)+"...") || !utf8.ValidString(out) {
		t.Errorf("截断处不该有切碎的字符")
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("abc", 3); got != "abc" {
		t.Errorf("不超长应原样返回,实际 %q", got)
	}
	if got := truncateRunes("abcd", 3); got != "abc..." {
		t.Errorf("超长应截到 n 个字符再加 ...,实际 %q", got)
	}
}

// TestSnapshotTakeJSONModeSavesSnapshot JSON 模式下快照也落盘(修前这条分支直接 return,同一个命令换个
// 输出格式就不保存了),stdout 上是快照本身——`> a.json` 之后可以拿去 snapshot diff。
func TestSnapshotTakeJSONModeSavesSnapshot(t *testing.T) {
	withCacheDir(t)
	fr, _ := opsRelay(t, "windows/amd64", opsOK(`{"hostname":"H","os":"W","ts":"T1","installed":"x\ny","services":"a","ports":"80","processes":"p","users":"u"}`))
	withJSONMode(t)
	var err error
	out := captureStdout(t, func() { err = cmdSnapshot(fr.cfg(), []string{"take", "-a", "a1", "--name", "baseline"}) })
	if err != nil {
		t.Fatalf("take -o json: %v", err)
	}
	doc := decodeOne(t, out)
	if doc["hostname"] != "H" || doc["ts"] != "T1" {
		t.Errorf("stdout 应是快照本身,实际 %s", out)
	}
	dir, err := snapshotDir("a1")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "baseline.json")); err != nil || !strings.Contains(string(data), `"installed"`) {
		t.Errorf("JSON 模式下快照也应落盘: err=%v data=%q", err, data)
	}
	// snapshot list -o json 里能看到它
	out = captureStdout(t, func() { err = cmdSnapshot(fr.cfg(), []string{"list", "-a", "a1"}) })
	if err != nil {
		t.Fatalf("list -o json: %v", err)
	}
	list := decodeOne(t, out)
	if sn, _ := list["snapshots"].([]any); len(sn) != 1 || sn[0].(map[string]any)["name"] != "baseline" {
		t.Errorf("list 应列出刚采的 baseline,实际 %s", out)
	}
}

// TestDeployRunJSONModeOneDocument 两步的 playbook 在 JSON 模式下 stdout 是恰好一份文档,每一步的任务输出
// 在自己的条目里。修前每一步各打一份 {"result": …}(SSE 与轮询两条路各验一遍)。
func TestDeployRunJSONModeOneDocument(t *testing.T) {
	playbook := `{"name":"two","target":"a1","steps":[{"name":"s1","action":"exec","cmd":"echo 1"},{"name":"s2","action":"exec","cmd":"echo 2"}]}`
	for _, mode := range []string{"sse", "poll"} {
		t.Run(mode, func(t *testing.T) {
			c := sweepCase{name: "deploy run", taskStdout: "step output", noSSE: mode == "poll", setup: func(t *testing.T, _ *fakeRelay) []string {
				return []string{"deploy", "run", sweepFile(t, "p.json", playbook)}
			}}
			oc := runSweepCase(t, c)
			if oc.err != nil {
				t.Fatalf("deploy run: %v", oc.err)
			}
			doc := decodeOne(t, oc.out)
			if doc["status"] != "completed" {
				t.Errorf("status 应是 completed: %s", oc.out)
			}
			steps, _ := doc["steps"].([]any)
			if len(steps) != 2 {
				t.Fatalf("应有 2 步: %s", oc.out)
			}
			for i, want := range []string{"s1", "s2"} {
				s := steps[i].(map[string]any)
				if s["name"] != want || s["status"] != "completed" || s["stdout"] != "step output" || s["task_id"] == "" {
					t.Errorf("第 %d 步应带上任务输出和任务 ID,实际 %v", i+1, s)
				}
			}
		})
	}
}

// TestTaskStreamJSONModeKeepsStdoutToCommandOutput JSON 模式下 task stream 同 -q:stdout 只有命令的输出本身,
// 进度行与结果摘要走 stderr(修前摘要块接在命令输出后面,混在同一个流里)。
func TestTaskStreamJSONModeKeepsStdoutToCommandOutput(t *testing.T) {
	withCacheDir(t)
	withJSONMode(t)
	fr := sseRelay(t, sseSubmitted,
		sseProgress("s1", "stdout", "a\n"),
		sseProgress("s1", "run", "安装中"),
		sseResult(map[string]any{"task_id": "s1", "success": true, "exit_code": 0, "stdout": "a\n"}))
	var err error
	var out string
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { err = taskStream(fr.cfg(), []string{"-a", "a1", "-c", "x"}) })
	})
	if err != nil {
		t.Fatalf("taskStream: %v", err)
	}
	if out != "a\n" {
		t.Fatalf("JSON 模式下 stdout 应只有命令输出,实际 %q", out)
	}
	if !strings.Contains(stderr, "成功: true") || !strings.Contains(stderr, "[进度] 安装中") {
		t.Fatalf("结果摘要与进度行应在 stderr,实际 %q", stderr)
	}
}

// TestFileCommandJSONModeOutcome file upload / download 在 JSON 模式下给出一份传输结局;
// 校验不一致照旧报错、不给结局;下载到 stdout 时 stdout 只有文件内容。
func TestFileCommandJSONModeOutcome(t *testing.T) {
	t.Setenv("REINS_NO_DIRECT", "1") // 不试直连
	withJSONMode(t)
	src := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(src, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("hello\n"))
	goodSHA := hex.EncodeToString(sum[:])
	badSHA := strings.Repeat("ab", 32)

	fr := newSweepRelay(t)
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, `{"agents":[{"agent_id":"a1","os":"windows/amd64","tags":{}}],"count":1}`))
	reply := func(sha string) {
		fr.on("POST", "/api/transfer/upload", jsonHandler(http.StatusOK, `{"transfer_id":"t1","bytes":6,"sha256":"`+sha+`","status":"ok"}`))
	}
	var err error
	reply(goodSHA)
	out := captureStdout(t, func() { err = cmdFile(fr.cfg(), []string{"upload", "-a", "a1", src, "C:/remote/x.txt"}) })
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	up := decodeOne(t, out)
	if up["direction"] != "upload" || up["mode"] != "relay" || up["sha256_verified"] != true || up["bytes"] != float64(6) ||
		up["remote_path"] != "C:/remote/x.txt" || up["sha256"] != goodSHA {
		t.Errorf("上传结局不对: %s", out)
	}

	reply(badSHA)
	out = captureStdout(t, func() { err = cmdFile(fr.cfg(), []string{"upload", "-a", "a1", src, "C:/remote/x.txt"}) })
	if err == nil || out != "" {
		t.Errorf("校验不一致应报错且不输出结局: err=%v out=%q", err, out)
	}

	// 应答里没有 SHA256(Agent 没回传):结局如实报「没比对过」,不冒充校验过
	fr.on("POST", "/api/transfer/upload", jsonHandler(http.StatusOK, `{"transfer_id":"t1","bytes":6,"status":"ok"}`))
	out = captureStdout(t, func() { err = cmdFile(fr.cfg(), []string{"upload", "-a", "a1", src, "C:/remote/x.txt"}) })
	if err != nil {
		t.Fatalf("upload(无 SHA256 应答): %v", err)
	}
	up = decodeOne(t, out)
	if up["sha256_verified"] != false || up["sha256"] != nil {
		t.Errorf("应答里没有 SHA256 时 sha256_verified 应是 false、没有 sha256 键: %s", out)
	}

	fr.on("POST", "/api/transfer/download", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Xfer-Size", "3")
		_, _ = w.Write([]byte("abc"))
	})
	dst := filepath.Join(t.TempDir(), "y.txt")
	out = captureStdout(t, func() { err = cmdFile(fr.cfg(), []string{"download", "-a", "a1", "C:/remote/y.txt", dst}) })
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	down := decodeOne(t, out)
	if down["direction"] != "download" || down["mode"] != "relay" || down["bytes"] != float64(3) || down["sha256_verified"] != false ||
		down["local_path"] != dst || down["sha256"] != nil {
		t.Errorf("下载结局不对(整文件下载两端都不算 SHA256,所以没有 sha256 键): %s", out)
	}
	if b, err := os.ReadFile(dst); err != nil || string(b) != "abc" {
		t.Errorf("文件应落盘: err=%v data=%q", err, b)
	}

	// 下载到 stdout:stdout 是文件内容本身,不在后面接 JSON
	out = captureStdout(t, func() { err = cmdFile(fr.cfg(), []string{"download", "-a", "a1", "C:/remote/y.txt", "-"}) })
	if err != nil || out != "abc" {
		t.Errorf("下载到 stdout 时 stdout 应只有文件内容: err=%v out=%q", err, out)
	}
}

// TestVersionJSONMode `reins -o json version` 给 JSON。
func TestVersionJSONMode(t *testing.T) {
	oc := runSweepCase(t, sweepCase{name: "version", args: []string{"version"}})
	if oc.err != nil {
		t.Fatal(oc.err)
	}
	if doc := decodeOne(t, oc.out); doc["name"] != "reins" || doc["version"] == "" {
		t.Errorf("version 的 JSON 不对: %s", oc.out)
	}
}

// TestPureJSONShapes 纯净度判定自己认得三种合法形态(空 / 一份文档 / 一行一份的流),别的不放行。
func TestPureJSONShapes(t *testing.T) {
	ok := []string{"", "  \n", "{}", "{\n  \"a\": 1\n}", "[1,2]", "{\"a\":1}\n{\"a\":2}\n", "{\n \"a\": 1\n}\n"}
	for _, s := range ok {
		if why, good := pureJSON(s); !good {
			t.Errorf("%q 应算纯(%s)", s, why)
		}
	}
	bad := []string{"hello", "{} trailing", "{\n  \"a\": 1\n}\ntext", "{\n \"a\": 1\n}\n{\n \"b\": 2\n}", "{\"a\":1}\nnot json\n"}
	for _, s := range bad {
		if _, good := pureJSON(s); good {
			t.Errorf("%q 不该算纯", s)
		}
	}
}
