package main

import (
	"encoding/csv"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 第五轮第三十三批(CLI 这一侧):清单的输出顺序每次都一样。
//
// Agent 行的先后、每台 Agent 的 capabilities 先后由 Relay 排好(relay/registry_order_test.go),CLI 不重排;
// CLI 自己拼输出时按 map 遍历序走的地方在这里修:agent list 文本模式里每台的标签、inventory --format csv 的
// tags 列、history 文本的三段统计;workflow run 的变量替换按 map 序逐个替换(deploy run 一直是单遍、不递归)。
//
// 夹具里 map 的插入顺序特意选成「排好序的排列不是它的任何一个循环移位」:Go 遍历小 map 是从一个随机的槽起
// 绕一圈(两个元素时 7/8 的次数就是插入序),所以修前永远排不好——用例红得确定,不靠碰运气。

// 标签的插入序 z,a,m,b;排好序是 a,b,m,z。
const (
	orderTagsJSON = `{"z_last":"1","a_first":"2","m_mid":"3","b_second":"4"}`
	orderTagsText = "[a_first=2,b_second=4,m_mid=3,z_last=1]"
	orderTagsCSV  = "a_first=2;b_second=4;m_mid=3;z_last=1"
)

// orderAgentsJSON 两台 Agent,Relay 给的顺序是 02、01(CLI 照这个顺序出行,不重排)。
var orderAgentsJSON = `{"agents":[` + orderAgent("o-agent-02", "host-b") + `,` + orderAgent("o-agent-01", "host-a") + `],"count":2}`

func orderAgent(id, host string) string {
	return `{"agent_id":"` + id + `","hostname":"` + host + `","os":"windows/amd64","version":"5.0.0",` +
		`"capabilities":["powershell","script"],"tags":` + orderTagsJSON + `,"online_since":1700000000000}`
}

// orderTasksJSON 四条任务:状态 / 类型 / Agent 各按「不是排好序的循环移位」的顺序出现。
const orderTasksJSON = `{"tasks":[` +
	`{"request":{"task_id":"t1","type":"zeta","agent_id":"z-agent"},"status":"running","created_at":1},` +
	`{"request":{"task_id":"t2","type":"alpha","agent_id":"a-agent"},"status":"failed","created_at":2},` +
	`{"request":{"task_id":"t3","type":"mid","agent_id":"m-agent"},"status":"completed","created_at":3},` +
	`{"request":{"task_id":"t4","type":"beta","agent_id":"b-agent"},"status":"queued","created_at":4}],"count":4}`

// parseAgentListRows 从 agent list 的文本输出里取每行的 Agent ID 和方括号里的标签。
func parseAgentListRows(out string) (ids, tags []string) {
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "o-agent-") {
			continue
		}
		ids = append(ids, strings.Fields(line)[0])
		l, r := strings.Index(line, " ["), strings.Index(line, "]")
		if l < 0 || r < l {
			tags = append(tags, "<没有标签>")
			continue
		}
		tags = append(tags, line[l+1:r+1])
	}
	return ids, tags
}

// historySections 从 history 的文本输出里取三段(按状态 / 按类型 / 按 Agent)各自的行首词,按出现顺序。
func historySections(out string) map[string][]string {
	sections := map[string][]string{}
	cur := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch line {
		case "按状态:", "按类型:", "按 Agent:":
			cur = strings.TrimSuffix(line, ":")
		case "":
			cur = ""
		default:
			if cur != "" {
				sections[cur] = append(sections[cur], strings.Fields(line)[0])
			}
		}
	}
	return sections
}

func TestAgentListTextTagsSorted(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, orderAgentsJSON))
	wantIDs := []string{"o-agent-02", "o-agent-01"}
	for i := 0; i < 20; i++ {
		var err error
		out := captureStdout(t, func() { err = agentList(fr.cfg(), []string{}) })
		if err != nil {
			t.Fatalf("第 %d 次: agent list: %v", i, err)
		}
		ids, tags := parseAgentListRows(out)
		if !slices.Equal(ids, wantIDs) {
			t.Fatalf("第 %d 次: Agent 行的顺序 = %v,应为 Relay 给的顺序 %v", i, ids, wantIDs)
		}
		if !slices.Equal(tags, []string{orderTagsText, orderTagsText}) {
			t.Fatalf("第 %d 次: 每台的标签 = %v,应按名字排成 %s", i, tags, orderTagsText)
		}
	}
}

func TestInventoryCSVTagsSorted(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, orderAgentsJSON))
	for i := 0; i < 20; i++ {
		var err error
		out := captureStdout(t, func() { err = cmdInventory(fr.cfg(), []string{"--format", "csv"}) })
		if err != nil {
			t.Fatalf("第 %d 次: inventory --format csv: %v", i, err)
		}
		recs, rerr := csv.NewReader(strings.NewReader(out)).ReadAll()
		if rerr != nil || len(recs) != 3 {
			t.Fatalf("第 %d 次: CSV 应有表头 + 2 行,实际 %d 行(%v)", i, len(recs), rerr)
		}
		if got := recs[0][5]; got != "tags" {
			t.Fatalf("表头第 6 列 = %q,应为 tags", got)
		}
		for r := 1; r < len(recs); r++ {
			if got := recs[r][5]; got != orderTagsCSV {
				t.Fatalf("第 %d 次 第 %d 行的 tags 列 = %q,应按名字排成 %q", i, r, got, orderTagsCSV)
			}
		}
		if !slices.Equal([]string{recs[1][0], recs[2][0]}, []string{"o-agent-02", "o-agent-01"}) {
			t.Fatalf("第 %d 次: 行的顺序 = %s,应为 Relay 给的顺序", i, recs[1][0]+","+recs[2][0])
		}
	}
}

func TestHistoryTextSorted(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/tasks", jsonHandler(http.StatusOK, orderTasksJSON))
	want := map[string][]string{
		"按状态":     {"completed", "failed", "queued", "running"},
		"按类型":     {"alpha", "beta", "mid", "zeta"},
		"按 Agent": {"a-agent", "b-agent", "m-agent", "z-agent"},
	}
	for i := 0; i < 20; i++ {
		var err error
		out := captureStdout(t, func() { err = cmdHistory(fr.cfg(), []string{}) })
		if err != nil {
			t.Fatalf("第 %d 次: history: %v", i, err)
		}
		got := historySections(out)
		for _, name := range []string{"按状态", "按类型", "按 Agent"} {
			if !slices.Equal(got[name], want[name]) {
				t.Fatalf("第 %d 次: %s 一段的行序 = %v,应为 %v", i, name, got[name], want[name])
			}
		}
	}
}

// TestWorkflowRunSubstitutesVarsSinglePass:workflow run 的变量替换和 deploy run 同一个做法——单遍扫描、
// 值里的占位符不再展开。修前按 map 序逐个 ReplaceAll:文件里 zz 写在 aa 前面时,7/8 的次数 ${zz} 先被换成
// "${aa}-tail"、紧接着 ${aa} 也被展开成 head-tail,另 1/8 的次数原样留下——同一条工作流时好时坏。
func TestWorkflowRunSubstitutesVarsSinglePass(t *testing.T) {
	fr := newSweepRelay(t)
	path := filepath.Join(t.TempDir(), "w.json")
	spec := `{"name":"w","target":"a1","vars":{"zz":"${aa}-tail","aa":"head"},"steps":[{"name":"s","command":"echo ${zz}"}]}`
	if err := os.WriteFile(path, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		var err error
		_ = captureStdout(t, func() { err = workflowRun(fr.cfg(), []string{path}) })
		if err != nil {
			t.Fatalf("第 %d 次: workflow run: %v", i, err)
		}
		reqs := fr.requests("POST", "/api/tasks")
		if len(reqs) != i+1 {
			t.Fatalf("第 %d 次: 一共提交了 %d 个任务,每个来回应恰好 1 个", i, len(reqs))
		}
		var body struct {
			Payload struct {
				Command string `json:"command"`
			} `json:"payload"`
		}
		if err := reqs[len(reqs)-1].json(&body); err != nil {
			t.Fatal(err)
		}
		if body.Payload.Command != "echo ${aa}-tail" {
			t.Fatalf("第 %d 次: 下发的命令 = %q,应为 echo ${aa}-tail(值里的 ${aa} 不展开)", i, body.Payload.Command)
		}
	}
}

// TestListOutputsRepeatable:同一条清单命令连跑 30 遍,输出逐字节相同(回潮守护——新写的 map 遍历拼输出会被它拦)。
func TestListOutputsRepeatable(t *testing.T) {
	fr := newFakeRelay(t)
	fr.on("GET", "/api/agents", jsonHandler(http.StatusOK, orderAgentsJSON))
	fr.on("GET", "/api/tasks", jsonHandler(http.StatusOK, orderTasksJSON))
	type command struct {
		name string
		json bool
		run  func(config, []string) error
		args []string
	}
	cmds := []command{
		{"agent list", false, agentList, nil},
		{"agent list -o json", true, agentList, nil},
		{"inventory", false, cmdInventory, nil},
		{"inventory --format csv", false, cmdInventory, []string{"--format", "csv"}},
		{"tag list", false, tagList, nil},
		{"topology", false, cmdTopology, nil},
		{"topology -o json", true, cmdTopology, nil},
		{"history", false, cmdHistory, nil},
		{"history -o json", true, cmdHistory, nil},
	}
	for _, c := range cmds {
		var first string
		for i := 0; i < 30; i++ {
			jsonMode = c.json
			var err error
			out := captureStdout(t, func() { err = c.run(fr.cfg(), c.args) })
			jsonMode = false
			if err != nil {
				t.Fatalf("%s 第 %d 次: %v", c.name, i+1, err)
			}
			if i == 0 {
				if strings.TrimSpace(out) == "" {
					t.Fatalf("%s: 没有输出", c.name)
				}
				first = out
				continue
			}
			if out != first {
				t.Fatalf("%s 第 %d 遍的输出和第 1 遍不同:\n第 1 遍:\n%s\n第 %d 遍:\n%s", c.name, i+1, first, i+1, out)
			}
		}
	}
}

// TestDiagnoseTextSorted:批量诊断(以及一次性的 health-check)每台的结果块按 Agent ID 排序。
// 修前把并行诊断的结果放进 map 再按遍历序打印;夹具的插入序 z,a,m,b 的循环移位没有一个等于 a,b,m,z,修前永远排不好。
func TestDiagnoseTextSorted(t *testing.T) {
	mk := func(id string) *diagResult {
		return &diagResult{AgentID: id, Hostname: "host-" + id, Online: true, Healthy: true}
	}
	results := map[string]*diagResult{"z-agent": mk("z-agent"), "a-agent": mk("a-agent"), "m-agent": mk("m-agent"), "b-agent": mk("b-agent")}
	want := []string{"a-agent", "b-agent", "m-agent", "z-agent"}
	for i := 0; i < 20; i++ {
		out := captureStdout(t, func() { printDiagResults(results) })
		var got []string
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) >= 2 && strings.HasSuffix(f[1], "-agent") {
				got = append(got, f[1])
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("第 %d 次: 结果块的顺序 = %v,应为 %v", i, got, want)
		}
	}
}
