package main

// 生产方接线守卫(2026-12-31 Relay 架构优化 PR 6):会产生任务的入口(POST /api/tasks / 流式 / 同步与异步批量 / power /
// DAG / cron / 脚本库 / 自更新)都经 Submission 交给生命周期模块的 Create;开着持久化时,Relay 里直接写任务记录的只剩
// 生命周期模块自己。结构守卫读源码与 AST——行为测试证明不了「没有旁路」;写方法清单从存储接口的声明里读,
// 调用点从各文件的 AST 里读:接口里加了写方法、入口绕开 Create、新入口不登记,这里都红。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// taskStoreReadOnly TaskStore 接口里不写任务记录的方法:读任务 / 读结果、Agent 归属绑定、关库。
// 其余都算「写任务记录」——接口里加了新方法又没归到这里,就按写处理(只有生命周期模块能调)。
// TaskOwner 读任务的归属 Agent:不解码任务体,查归属索引;加索引之前写下的记录第一次查到时它会补一条索引,
// 但从不写任务记录(2027-01-01 下一轮 P1 第一项;加进来之前这条守卫按写处理、报红——守卫在按设计工作)。
// PendingTasksForAgent 读某个 Agent 名下排队中的任务(走「排队中」的按 Agent 索引;下一轮 P1 第二项),同样只读。
// TerminalTaskStatuses 读哪几条任务到终态了(查状态索引,不解码任务体;下一轮 P1 第五项),同样只读。
var taskStoreReadOnly = map[string]bool{
	"GetTask": true, "GetResult": true, "ListTasksByStatus": true, "ListTasks": true, "ListTasksQuery": true, "TaskOwner": true, "PendingTasksForAgent": true,
	"TerminalTaskStatuses": true,
	"AgentTenant":          true, "BindAgentTenant": true, "UnbindAgentTenant": true, "ListAgentTenants": true, "Close": true,
}

// taskStoreWriters 从接口声明里读出「写任务记录」的方法名,按字母序。
func taskStoreWriters(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join("..", "internal", "taskstore", "store.go"), nil, 0)
	if err != nil {
		t.Fatalf("解析 TaskStore 接口: %v", err)
	}
	var names []string
	found := false
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, sp := range gd.Specs {
			ts, ok := sp.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "TaskStore" {
				continue
			}
			found = true
			for _, m := range ts.Type.(*ast.InterfaceType).Methods.List {
				names = append(names, m.Names[0].Name)
			}
		}
	}
	if !found {
		t.Fatalf("internal/taskstore/store.go 里没找到 TaskStore 接口")
	}
	var writers []string
	for _, n := range names {
		if !taskStoreReadOnly[n] {
			writers = append(writers, n)
		}
	}
	sort.Strings(writers)
	return writers
}

// TestOnlyTheLifecycleModuleWritesTaskRecords Relay 的生产代码里,存储的写任务记录方法只在 task_lifecycle.go 里调
// (测试文件不算:用例自己摆记录)。此前异步批量 / power / DAG / cron / 脚本库 / 流式 / 自更新各自 CreateTask,
// DAG 投不出去还直接 UpdateTaskStatus——创建规则抄了九份,改一处漏八处。
// 按调用点的接收者认:生命周期模块的方法与存储的同名(FailPending / RollbackDispatch),`x.lifecycle().FailPending(…)` 是模块、不算。
func TestOnlyTheLifecycleModuleWritesTaskRecords(t *testing.T) {
	writers := taskStoreWriters(t)
	if len(writers) != 14 { //nolint:mnd // CreateTask / CancelIfPending / CancelTask / CASDispatchToPending / DeleteTask / FailPending / MarkAcknowledged / NackToPending / ReapIfStale / RecordResult / RollbackDispatch / SaveResult / SaveTask / UpdateTaskStatus
		t.Fatalf("TaskStore 里写任务记录的方法应是 14 个,读到了 %d 个:%v——接口变了要先在这里登记", len(writers), writers)
	}
	isWriter := make(map[string]bool, len(writers))
	for _, w := range writers {
		isWriter[w] = true
	}
	entries, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var offenders []string
	for _, f := range entries {
		if strings.HasSuffix(f, "_test.go") || f == "task_lifecycle.go" {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !isWriter[sel.Sel.Name] || strings.HasSuffix(types.ExprString(sel.X), ".lifecycle()") {
				return true
			}
			offenders = append(offenders, fmt.Sprintf("%s 调了 %s.%s( ——写任务记录只能经生命周期模块", fset.Position(call.Pos()), types.ExprString(sel.X), sel.Sel.Name))
			return true
		})
	}
	sort.Strings(offenders)
	for _, o := range offenders {
		t.Errorf("%s", o)
	}
}

// producerSites 每个生产方文件里期望的建记录调用,按出现顺序列出各自的入口(Source)。单发 / 同步批量 / 异步批量 /
// power / DAG / cron / 脚本库 / 流式 / 自更新九个入口都在册;改了哪一处都要在这里登记——新入口不登记、老入口绕开 Create,都红。
var producerSites = map[string][]string{
	"batch_endpoint.go":  {"batch"},
	"dag_endpoint.go":    {"dag"},
	"power.go":           {"power"},
	"scheduler.go":       {"cron"},
	"scriptlib.go":       {"script"},
	"stream_task.go":     {"stream", "stream"},
	"task_http.go":       {"batch"},
	"task_submission.go": {"single", "single"},
	"update_repo.go":     {"update"},
}

// submissionValue Submission 字面量里某个键的值(没有这个键时 ok=false)。
func submissionValue(lit *ast.CompositeLit, key string) (ast.Expr, bool) {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key {
				return kv.Value, true
			}
		}
	}
	return nil, false
}

// TestEveryTaskProducerCreatesTheRecordThroughTheLifecycle 每个生产方都把请求、租户、提交者、入口装进 Submission
// 直接交给 Create(调度器自己拿着存储,交给自己调的那一份 createTaskRecord):九个入口各在册几处、各是什么入口,
// 逐处对得上;Submission 字面量不交给这两个调用的(先拼好再传、或者传去了别处)也算旁路。
func TestEveryTaskProducerCreatesTheRecordThroughTheLifecycle(t *testing.T) {
	entries, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string][]string{}
	for _, f := range entries {
		if strings.HasSuffix(f, "_test.go") || f == "task_lifecycle.go" { // 模块自己的 Create(sub) 不算生产方
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		// 第一遍:找建记录的调用,记下它的 Submission 字面量
		created := map[*ast.CompositeLit]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var isCreate bool
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				isCreate = fn.Sel.Name == "Create" && len(call.Args) == 1
			case *ast.Ident:
				isCreate = fn.Name == "createTaskRecord" && len(call.Args) == 2
			}
			if !isCreate {
				return true
			}
			pos := fset.Position(call.Pos())
			lit, ok := call.Args[len(call.Args)-1].(*ast.CompositeLit)
			if !ok || exprTypeName(lit.Type) != "Submission" {
				t.Errorf("%s:%d 建记录的调用应直接带一个 Submission 字面量(租户 / 提交者 / 入口在这一处看得到)", f, pos.Line)
				return true
			}
			created[lit] = true
			for _, key := range []string{"Request", "Tenant", "Operator", "Source"} {
				if _, ok := submissionValue(lit, key); !ok {
					t.Errorf("%s:%d 建记录的 Submission 少了 %s", f, pos.Line, key)
				}
			}
			src, _ := submissionValue(lit, "Source")
			s, isStr := src.(*ast.BasicLit)
			if !isStr || s.Kind != token.STRING {
				t.Errorf("%s:%d 建记录的 Submission.Source 应是字符串字面量", f, pos.Line)
				return true
			}
			name, _ := strconv.Unquote(s.Value)
			seen[f] = append(seen[f], name)
			return true
		})
		// 第二遍:Submission 字面量只能出现在建记录的调用里
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || exprTypeName(lit.Type) != "Submission" {
				return true
			}
			if !created[lit] {
				pos := fset.Position(lit.Pos())
				t.Errorf("%s:%d Submission 字面量没有交给 Create / createTaskRecord(先拼好再传也算旁路)", f, pos.Line)
			}
			return true
		})
	}
	files := map[string]bool{}
	for f := range producerSites {
		files[f] = true
	}
	for f := range seen {
		files[f] = true
	}
	names := make([]string, 0, len(files))
	for f := range files {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		want, got := producerSites[f], seen[f]
		if len(want) != len(got) {
			t.Errorf("%s 的建记录调用应是 %d 处 %v,实际 %d 处 %v", f, len(want), want, len(got), got)
			continue
		}
		for i := range want {
			if want[i] != got[i] {
				t.Errorf("%s 第 %d 处建记录调用的入口应是 %q,实际 %q", f, i+1, want[i], got[i])
			}
		}
	}
}

func exprTypeName(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// puWant2xx 受理即可(有的入口回 200、有的回 202)。
func puWant2xx(t *testing.T, res isoResult, what string) {
	t.Helper()
	if res.code != http.StatusOK && res.code != http.StatusAccepted {
		t.Errorf("%s: 状态码 = %d,期望 200 / 202(响应: %.300s)", what, res.code, res.raw)
	}
}

// TestEveryProducerRecordsTheTenantAndTheSubmitter 每个入口走真实入口提交之后,存储里的任务记录带着提交者的租户与
// 身份——租户在自己的任务列表里查得到、投递受中央闸约束、回流帧的归属校验有依据、审计里记在谁名下。
// 单发(Agent 在线)/ 同步批量 / 异步批量三条已有用例钉着(task_lifecycle_wiring_test.go / tenant_hardening2_test.go),这里补其余的:
// 流式(离线 / 在线两处)/ 编排 / 定时 / 脚本库 / 电源 / 自更新,外加单发的离线分支(变异体第一轮活下来才看出它没人盯——
// 在线分支有、离线分支没有)。此前这些入口各抄一份创建规则,谁漏了租户 / 提交者都没有用例看得到。
func TestEveryProducerRecordsTheTenantAndTheSubmitter(t *testing.T) {
	hcorp := "hcorp" // 电源与自更新是高危动作,operator 做不了——这两条用租户级 admin 的凭据
	cases := []struct {
		what     string
		token    string
		tenant   string
		operator string
		prefix   string
		fire     func(t *testing.T, r *Relay, srv *httptest.Server)
	}{
		{"流式", isoGlobOp, "globex", "globex/operator", "p6-stream-",
			func(t *testing.T, r *Relay, srv *httptest.Server) {
				b40OfflineBoundAgent(t, r, srv, isoGlobOp, "globex-p6-stream") // 离线:建好记录就排队,这条流立刻收尾
				puWant2xx(t, isoRequest(t, srv, "POST", "/api/tasks/stream", isoGlobOp, isoTaskBody("p6-stream-1", "globex-p6-stream")), "流式提交")
			}},
		{"流式（Agent 在线）", isoGlobOp, "globex", "globex/operator", "p6-stream-",
			func(t *testing.T, r *Relay, srv *httptest.Server) {
				h2Dial(t, srv, isoGlobOp, "globex-p6-stream-on", nil)
				isoWaitOnline(t, r, "globex-p6-stream-on", true)
				body, _ := json.Marshal(isoTaskBody("p6-stream-2", "globex-p6-stream-on"))
				puWant2xx(t, isoResult{code: puStreamHeads(t, srv, isoGlobOp, body)}, "流式提交（Agent 在线）")
			}},
		{"单发（Agent 离线）", isoGlobOp, "globex", "globex/operator", "p6-single-off-",
			func(t *testing.T, r *Relay, srv *httptest.Server) {
				b40OfflineBoundAgent(t, r, srv, isoGlobOp, "globex-p6-single-off") // 离线:建好记录就排队,等 Agent 上线补投
				isoWantCode(t, isoRequest(t, srv, "POST", "/api/tasks", isoGlobOp, isoTaskBody("p6-single-off-1", "globex-p6-single-off")), http.StatusAccepted, "单发提交（Agent 离线）")
			}},
		{"编排", isoGlobOp, "globex", "globex/operator", "dag-",
			func(t *testing.T, r *Relay, srv *httptest.Server) {
				h2Dial(t, srv, isoGlobOp, "globex-p6-dag", nil)
				isoWaitOnline(t, r, "globex-p6-dag", true)
				puWant2xx(t, isoRequest(t, srv, "POST", "/api/dag", isoGlobOp, map[string]any{"name": "p6", "nodes": []any{
					map[string]any{"id": "n1", "agent_id": "globex-p6-dag", "type": proto.TaskPowerShell, "payload": map[string]any{"command": "Get-Date"}, "timeout": 5},
				}}), "提交编排")
			}},
		{"定时", isoGlobOp, "globex", "cron:p6-every", "cron-p6-every-",
			func(t *testing.T, r *Relay, srv *httptest.Server) {
				b40OfflineBoundAgent(t, r, srv, isoGlobOp, "globex-p6-cron") // 离线:建好记录就排队
				rule := CronRule{ID: "p6-every", AgentID: "globex-p6-cron", TaskType: proto.TaskPowerShell,
					Payload: json.RawMessage(`{"command":"Get-Date"}`), Timeout: 30, CronExpr: "@every 1h", Tenant: "globex"}
				if err := r.scheduler.AddRule(rule); err != nil {
					t.Fatalf("建规则: %v", err)
				}
				r.scheduler.executeRule(rule) // 到点执行就是它
			}},
		{"脚本库", isoGlobOp, "globex", "globex/operator", "scriptrun-",
			func(t *testing.T, r *Relay, srv *httptest.Server) {
				h2Dial(t, srv, isoGlobOp, "globex-p6-script", nil)
				isoWaitOnline(t, r, "globex-p6-script", true)
				isoWantCode(t, isoRequest(t, srv, "POST", "/api/scripts", isoGlobOp, map[string]any{"name": "p6.ps1", "content": "Write-Output p6"}), http.StatusCreated, "上传脚本")
				puWant2xx(t, isoRequest(t, srv, "POST", "/api/scripts/p6.ps1/run", isoGlobOp, map[string]any{"agent_id": "globex-p6-script"}), "运行脚本")
			}},
		{"电源", isoHcorpAdm, hcorp, hcorp + "/admin", "power-hcorp-p6-",
			func(t *testing.T, r *Relay, srv *httptest.Server) {
				h2Dial(t, srv, isoHcorpAdm, "hcorp-p6-power", map[string]string{PowerTagKey: PowerTagValue})
				isoWaitOnline(t, r, "hcorp-p6-power", true)
				puWant2xx(t, isoRequest(t, srv, "POST", "/api/power", isoHcorpAdm, map[string]any{"op": "restart", "agent_id": "hcorp-p6-power"}), "电源操作")
			}},
		{"自更新", isoHcorpAdm, hcorp, hcorp + "/admin", "update-hcorp-p6-",
			func(t *testing.T, r *Relay, srv *httptest.Server) {
				ur, err := NewUpdateRepo(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				r.WithUpdateRepo(ur)
				isoWantCode(t, isoRequest(t, srv, "POST", "/api/updates/upload?version=v5.1.0", isoAdmin, "MZ-FAKE-PE"), http.StatusOK, "全局 admin 上传版本")
				h2Dial(t, srv, isoHcorpAdm, "hcorp-p6-update", nil)
				isoWaitOnline(t, r, "hcorp-p6-update", true)
				puWant2xx(t, isoRequest(t, srv, "POST", "/api/updates/apply", isoHcorpAdm, map[string]any{"agent_id": "hcorp-p6-update", "version": "v5.1.0"}), "推送更新")
			}},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			r, srv, _ := newIsoRelay(t)
			c.fire(t, r, srv)
			var records []StoredTask
			waitBacklog(t, c.what+"入口没有建出任务记录", 3*time.Second, func() bool {
				records = b40TasksWithPrefix(t, r, c.prefix)
				return len(records) > 0
			})
			for _, rec := range records {
				if rec.Tenant != c.tenant || rec.Submitted != c.operator {
					t.Errorf("%s: 任务 %s 的记录应带租户 %q 与提交者 %q,实际 %q / %q", c.what, rec.Request.TaskID, c.tenant, c.operator, rec.Tenant, rec.Submitted)
				}
				if rec.CreatedAt == 0 || rec.UpdatedAt == 0 {
					t.Errorf("%s: 任务 %s 的记录应带创建 / 更新时间(否则 reaper 误判超时立即回收):%d / %d", c.what, rec.Request.TaskID, rec.CreatedAt, rec.UpdatedAt)
				}
				if rec.Status != StatusPending && rec.Status != StatusDispatched && rec.Status != StatusAcknowledged {
					t.Errorf("%s: 任务 %s 刚建出来应在排队 / 已投递 / 已认领,实际 %s", c.what, rec.Request.TaskID, rec.Status)
				}
			}
		})
	}
}

// puStreamHeads 发一个流式请求、只等到响应头回来就返回状态码:这条流要等任务结果才收尾(假 Agent 不回结果),
// 而建记录发生在写响应头之前——头回来了,记录就在。返回时取消请求,这条流随之收尾。
func puStreamHeads(t *testing.T, srv *httptest.Server, token string, body []byte) int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/tasks/stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	type heads struct {
		resp *http.Response
		err  error
	}
	ch := make(chan heads, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		ch <- heads{resp, err}
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body) // 请求取消之后自己结束
			resp.Body.Close()
		}
	}()
	select {
	case h := <-ch:
		if h.err != nil {
			t.Fatalf("流式提交: %v", h.err)
		}
		return h.resp.StatusCode
	case <-time.After(5 * time.Second):
		t.Fatalf("流式接口 5 秒没回响应头")
		return 0
	}
}

// TestADagTaskThatIsNotDeliveredKeepsTheReason 编排的一个目标投不出去(Agent 离线 / 任务帧没写出去):任务记录转 failed 的
// 同时,原因落成结果——查这条任务的人看得到为什么失败。修前直接改状态、不留原因:查出来是一条 failed、错误为空的任务。
func TestADagTaskThatIsNotDeliveredKeepsTheReason(t *testing.T) {
	cases := []struct {
		what   string
		node   string // 编排里那一个节点
		reason string // 结果里应点名的原因
		setUp  func(t *testing.T) (*Relay, *httptest.Server)
	}{
		{"Agent 离线", `{"id":"deploy","tag":"env=prod","type":"powershell","payload":{"command":"upgrade.ps1"},"timeout":5}`, "离线", func(t *testing.T) (*Relay, *httptest.Server) {
			relay := NewRelay(Config{Token: "t"}).WithStore(taskstore.NewMemoryStore())
			relay.agents.Register(proto.Register{AgentID: "pu-dag-offline", Tags: map[string]string{"env": "prod"}}, nil) // conn=nil → 离线
			srv := newDAGTestServer(relay)
			t.Cleanup(srv.Close)
			return relay, srv
		}},
		{"任务帧没写出去", `{"id":"deploy","agent_id":"pu-dag-write","type":"powershell","payload":{"command":"upgrade.ps1"},"timeout":5}`, "没写出去", func(t *testing.T) (*Relay, *httptest.Server) {
			r, srv, _ := newBacklogRelay(t)
			lcOnline(t, srv, r, "pu-dag-write", func(string) {})
			dispatchWrite = func(*wsConn, context.Context, proto.Envelope) error { return errors.New("连接已断") }
			t.Cleanup(func() { dispatchWrite = nil })
			return r, srv
		}},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			relay, srv := c.setUp(t)
			code, started := dagDo(t, srv, "POST", "/api/dag", `{"name":"pu-dag","nodes":[`+c.node+`]}`)
			if code != http.StatusAccepted {
				t.Fatalf("提交应 202,实际 %d: %v", code, started)
			}
			dagID, _ := started["dag_id"].(string)
			deadline := time.Now().Add(15 * time.Second)
			var nodes []any
			for time.Now().Before(deadline) {
				_, snap := dagDo(t, srv, "GET", "/api/dag/"+dagID, "")
				if snap["status"] == "finished" {
					nodes, _ = snap["nodes"].([]any)
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if len(nodes) != 1 {
				t.Fatalf("编排应在期限内终态且只有 1 个节点,实际节点 %d 个", len(nodes))
			}
			node, _ := nodes[0].(map[string]any)
			if node["status"] != "failed" {
				t.Fatalf("投不出去的节点应 failed,实际 %v", node["status"])
			}
			// 投不出去的任务号不进编排快照(task_ids 只记投出去的),按前缀到存储里找
			var records []StoredTask
			waitBacklog(t, "投不出去的编排任务没有留下记录", 3*time.Second, func() bool {
				records = b40TasksWithPrefix(t, relay, "dag-")
				return len(records) > 0
			})
			if len(records) != 1 {
				t.Fatalf("应只留下 1 条任务记录,实际 %d 条:%+v", len(records), records)
			}
			rec := records[0]
			if rec.Status != StatusFailed {
				t.Errorf("投不出去的编排任务应转 failed,实际 %s", rec.Status)
			}
			res, err := relay.store.GetResult(rec.Request.TaskID)
			if err != nil || res == nil {
				t.Fatalf("投不出去的编排任务应留下结果(原因),没读到: %v", err)
			}
			if res.Success || !strings.Contains(res.Error, c.reason) {
				t.Errorf("结果应是失败、原因点名「%s」,实际 success=%v error=%q", c.reason, res.Success, res.Error)
			}
		})
	}
}
