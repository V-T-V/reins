// CLI deploy 命令 —— playbook 多步编排(本地驱动)。
//
// 阶段 2:CLI 侧解析 playbook JSON,串行下发 steps,每步复用已有 CLI 函数。
// 适合在线编排(CLI 与 Agent 保持连接);离线可靠编排见后续 Agent WorkflowExecutor。
//
// playbook 格式(JSON,易于程序生成 + 无新依赖):
//
//	{
//	  "name": "deploy-myapp",
//	  "target": "win-prod-01",
//	  "target_tag": "env=prod",     // 与 target 二选一,tag 走批量
//	  "workspace": "C:\\apps\\myapp",
//	  "vars": {"port": "8080"},
//	  "steps": [
//	    {"name":"upload", "action":"upload", "src":"./app.exe", "dst":"app.exe"},
//	    {"name":"stop",   "action":"exec",   "cmd":"Stop-Service myapp"},
//	    {"name":"start",  "action":"exec",   "cmd":"Start-Process app.exe"},
//	    {"name":"verify", "action":"exec",   "cmd":"curl localhost:${port}/health", "retry":3, "delay":"2s"}
//	  ]
//	}
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"time"

	"github.com/V-T-V/reins/proto"
)

// PlayBook 部署编排描述。
type PlayBook struct {
	Name      string            `json:"name"`
	Target    string            `json:"target,omitempty"`     // 单 agent ID
	TargetTag string            `json:"target_tag,omitempty"` // 按标签批量部署尚未实现:只写它会被校验拦下(此前校验放行、第一步才失败)
	Workspace string            `json:"workspace,omitempty"`  // 覆盖 agent workspace
	Vars      map[string]string `json:"vars,omitempty"`
	Steps     []PlayStep        `json:"steps"`
}

// PlayStep 单个步骤。
type PlayStep struct {
	Name   string `json:"name"`
	Action string `json:"action"`           // upload / exec / script
	Src    string `json:"src,omitempty"`    // upload: 本地路径
	Dst    string `json:"dst,omitempty"`    // upload: 远端路径(相对 workspace)
	Cmd    string `json:"cmd,omitempty"`    // exec: powershell 命令
	Script string `json:"script,omitempty"` // script: 脚本文件路径
	Lang   string `json:"lang,omitempty"`   // script: ps1/bat
	// Timeout 步骤超时秒数(exec 默认 60/script 默认 120)。
	// npm install / 大包解压等长步骤必须显式调大——默认值会中途杀掉
	// 进程树(2026-08-31 loan-kiosk 部署会话实证:npm install 常超 60s)。
	Timeout int `json:"timeout,omitempty"`
	// 容错
	Retry int    `json:"retry,omitempty"` // 失败重试次数(默认 0)
	Delay string `json:"delay,omitempty"` // 重试间隔(默认 1s)
	// 条件
	When string `json:"when,omitempty"` // 条件表达式(简化:仅支持 "success" 判断上一步)
}

// deployRulesAck 本次 deploy run 解析出的项目规则 ack(所有步骤统一携带;
// tag 批量模式经 /api/tasks/batch 服务端构造,暂不携带——见 README 限制说明)。
var deployRulesAck string

// cmdDeploy deploy 子命令入口。
func cmdDeploy(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins deploy <run|validate|init> <playbook.json>")
	}
	switch args[0] {
	case "run":
		return deployRun(cfg, args[1:])
	case "validate", "check":
		return deployValidate(cfg, args[1:])
	case "init":
		return deployInit(args[1:])
	case "batch":
		return deployBatch()
	default:
		return fmt.Errorf("未知 deploy 子命令: %s (可用: run validate init;batch 尚未实现)", args[0])
	}
}

// errDeployBatchNotImplemented 是 deploy batch 的如实答复。这个命令在帮助和 README 里写着「多 Agent 并行
// 部署」,却从来没有接进 cmdDeploy(敲下去是「未知 deploy 子命令」);仓里那个 cmdDeployBatch 是个半成品
// (不看步骤的 action、把每一步都当 PowerShell 命令发),已删除。要发给多个 Agent:对每个 Agent 各跑一次
// deploy run,或用 exec --tag / task batch。
var errDeployBatchNotImplemented = fmt.Errorf("deploy batch 尚未实现(此前的帮助和 README 里写着这个命令,但它从来没有接通)。" +
	"现在要发给多个 Agent:对每个 Agent 各跑一次 `reins deploy run`,或用 `reins exec --tag <k=v> -c <命令>` / `reins task batch`")

func deployBatch() error {
	return errDeployBatchNotImplemented
}

// validatePlaybook 逐项检查 playbook:目标、每个步骤的 action 与必填字段、retry / delay /
// timeout 取值。返回按出现顺序的问题清单(步骤名 + 原因);空清单 = 通过。
// deployRun 在执行任何步骤之前先调它,deployValidate 只调它。
func validatePlaybook(pb *PlayBook) []string {
	var problems []string
	switch {
	case pb.Target == "" && pb.TargetTag == "":
		problems = append(problems, "playbook 缺少 target 或 target_tag")
	case pb.Target == "":
		// 修前校验放行:步骤全部发往空的 agent_id,到第一步才失败(exec 步骤报「暂不支持」、upload 步骤把
		// agent_id 留空发出去)
		problems = append(problems, "按标签批量部署尚未实现:playbook 只写了 target_tag,请写 target(单个 Agent 的 ID);要发给多个 Agent 就对每个 Agent 各跑一次")
	}
	if len(pb.Steps) == 0 {
		problems = append(problems, "playbook 没有 steps")
	}
	for i, s := range pb.Steps {
		name := s.Name
		if name == "" {
			name = fmt.Sprintf("第 %d 步", i+1)
		}
		switch s.Action {
		case "exec", "run":
			if s.Cmd == "" {
				problems = append(problems, name+": exec 步骤缺少 cmd")
			}
		case "script":
			if s.Script == "" {
				problems = append(problems, name+": script 步骤缺少 script")
			}
		case "upload", "file":
			if s.Src == "" || s.Dst == "" {
				problems = append(problems, name+": upload 步骤缺少 src/dst")
			}
		default:
			problems = append(problems, fmt.Sprintf("%s: 未知 action %q(可用: exec run script upload file)", name, s.Action))
		}
		if s.Retry < 0 {
			problems = append(problems, name+": retry 不能为负")
		}
		if s.Delay != "" {
			if _, err := time.ParseDuration(s.Delay); err != nil {
				problems = append(problems, fmt.Sprintf("%s: delay %q 不是合法时长(如 2s / 500ms)", name, s.Delay))
			}
		}
		if s.Timeout < 0 {
			problems = append(problems, name+": timeout 不能为负")
		}
	}
	return problems
}

func playbookProblemsError(problems []string) error {
	return fmt.Errorf("playbook 校验失败(%d 处):\n  - %s", len(problems), strings.Join(problems, "\n  - "))
}

// deployValidate 只校验 playbook 不执行。
//
// 2026-12-17 之前它只做 JSON 反序列化就打印「校验通过」:缺 target、未知 action、exec 缺 cmd、
// upload 缺 src/dst 这些一跑就炸的问题全放行,要到部署进行到那一步才报错。
func deployValidate(cfg config, args []string) error {
	// 修前 args[0] 就是文件,多出来的位置参数和不认识的 flag 被悄悄忽略
	a, err := parseArgs(&cfg, args)
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fmt.Errorf("用法: reins deploy validate <playbook.json>(恰好一个位置参数,多余的是: %s)", strings.Join(a.pos, " "))
	}
	pb, err := loadPlaybook(a.pos[0])
	if err != nil {
		return err
	}
	if problems := validatePlaybook(pb); len(problems) > 0 {
		return playbookProblemsError(problems)
	}
	if jsonMode {
		outputJSON(map[string]any{"valid": true, "playbook": pb})
		return nil
	}
	textf("✅ playbook 校验通过\n")
	textf("   名称: %s\n", pb.Name)
	textf("   目标: %s\n", pb.Target)
	if pb.Workspace != "" {
		textf("   workspace: %s\n", pb.Workspace)
	}
	textf("   步骤: %d 步\n", len(pb.Steps))
	for i, s := range pb.Steps {
		textf("     %d. [%s] %s", i+1, s.Action, s.Name)
		if s.Timeout > 0 {
			textf(" (timeout=%ds)", s.Timeout)
		}
		if s.Retry > 0 {
			textf(" (retry=%d)", s.Retry)
		}
		textln()
	}
	return nil
}

// deployRun 执行 playbook。
func deployRun(cfg config, args []string) error {
	// 修前 args[0] 就是文件、其余参数里找 --dry-run:多出来的位置参数和不认识的 flag 都被悄悄忽略
	a, err := parseArgsSpec(&cfg, args, argSpec{bool: []string{"--dry-run", "-n"}})
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fmt.Errorf("用法: reins deploy run <playbook.json> [--dry-run](恰好一个位置参数,多余的是: %s)", strings.Join(a.pos, " "))
	}
	path, dryRun := a.pos[0], a.Has("--dry-run") || a.Has("-n")
	pb, err := loadPlaybook(path)
	if err != nil {
		return err
	}
	// 动任何步骤之前先把整份 playbook 过一遍:第 4 步 action 写错不该在前 3 步已经执行之后才发现
	if problems := validatePlaybook(pb); len(problems) > 0 {
		return playbookProblemsError(problems)
	}

	textf("🚀 部署: %s (dry-run=%v)\n", pb.Name, dryRun)
	textf("   目标: %s\n", pb.Target)

	// 部署是最高风险的变更操作:开始前加载项目规则(本地 .reins/rules.md
	// 打印全文进上下文,或 rules read 缓存 ack),后续所有步骤统一携带。
	deployRulesAck = ""
	if !dryRun {
		deployRulesAck = resolveRulesAck(pb.Target, "", true)
	}

	// 变量合并:CLI 默认 vars + playbook vars
	vars := map[string]string{}
	for k, v := range pb.Vars {
		vars[k] = v
	}
	if pb.Workspace != "" {
		vars["workspace"] = pb.Workspace
	}

	// 串行执行步骤
	startTime := time.Now()
	// 每一步的结局(JSON 模式输出用;文本模式的打印照旧逐行走)
	type stepOutcome struct {
		Index    int    `json:"index"`
		Name     string `json:"name"`
		Action   string `json:"action"`
		Status   string `json:"status"` // completed / failed / dry-run
		Attempts int    `json:"attempts,omitempty"`
		TaskID   string `json:"task_id,omitempty"`
		Stdout   string `json:"stdout,omitempty"`
		Stderr   string `json:"stderr,omitempty"`
		Error    string `json:"error,omitempty"`
	}
	var outcomes []stepOutcome
	out := map[string]any{"name": pb.Name, "target": pb.Target, "dry_run": dryRun, "status": "completed"}
	// 输出结果文档。中止时也输出(已经跑过的步骤和失败原因都在里面),退出码另算。
	emit := func() {
		if jsonMode {
			out["steps"] = outcomes
			out["duration_ms"] = time.Since(startTime).Milliseconds()
			outputJSON(out)
		}
	}
	// JSON 模式下各步骤的任务结果收进上面的 outcomes,不再每步各打一份文档(见 resultSink)
	var cur *stepOutcome
	prevSink := resultSink
	resultSink = func(taskID string, res *proto.TaskResult) {
		if cur != nil && res != nil {
			cur.TaskID, cur.Stdout, cur.Stderr = taskID, res.Stdout, res.Stderr
		}
	}
	defer func() { resultSink = prevSink }()
	for i, step := range pb.Steps {
		stepNum := i + 1
		oc := stepOutcome{Index: i, Name: step.Name, Action: step.Action, Status: "completed"}
		// 变量替换
		cmd := substituteVars(step.Cmd, vars)
		script := substituteVars(step.Script, vars)
		dst := substituteVars(step.Dst, vars)

		textf("\n[%d/%d] %s (%s)\n", stepNum, len(pb.Steps), step.Name, step.Action)
		if dryRun {
			oc.Status = "dry-run"
			outcomes = append(outcomes, oc)
			switch step.Action {
			case "upload", "file":
				textf("  (dry-run) upload %s → %s\n", step.Src, dst)
			case "exec", "run":
				textf("  (dry-run) exec: %s\n", cmd)
			case "script":
				textf("  (dry-run) script %s (%s)\n", script, step.Lang)
			}
			continue
		}

		// 真实执行
		var stepErr error
		maxAttempt := step.Retry + 1
		delay := parseDelay(step.Delay)
		cur = &oc
		for attempt := 1; attempt <= maxAttempt; attempt++ {
			if attempt > 1 {
				textf("  重试 %d/%d (等待 %v)...\n", attempt-1, step.Retry, delay)
				time.Sleep(delay)
			}
			stepErr = execPlayStep(cfg, *pb, step, cmd, script, dst)
			oc.Attempts = attempt
			if stepErr == nil {
				break
			}
			if attempt < maxAttempt {
				fmt.Fprintf(os.Stderr, "  ⚠️ 步骤失败: %v\n", stepErr)
			}
		}
		if stepErr != nil {
			oc.Status, oc.Error = "failed", stepErr.Error()
			outcomes = append(outcomes, oc)
			out["status"] = "aborted"
			fmt.Fprintf(os.Stderr, "\n❌ 步骤 [%s] 失败,部署中止: %v\n", step.Name, stepErr)
			emit()
			return errTaskFailed(fmt.Sprintf("步骤 %s 失败: %v", step.Name, stepErr))
		}
		outcomes = append(outcomes, oc)
		textf("  ✅ 完成\n")
	}

	emit()
	textf("\n🎉 部署完成: %s (耗时 %v)\n", pb.Name, time.Since(startTime).Round(time.Second))
	return nil
}

// execPlayStep 执行单个步骤(复用已有 CLI 函数)。
func execPlayStep(cfg config, pb PlayBook, step PlayStep, cmd, script, dst string) error {
	target := pb.Target
	switch step.Action {
	case "upload", "file":
		if step.Src == "" || dst == "" {
			return fmt.Errorf("upload 步骤缺少 src/dst")
		}
		// dst 相对 workspace 时,拼绝对路径(Agent 侧 FilePolicy 校验)
		remotePath := dst
		if pb.Workspace != "" && !filepathIsAbs(dst) {
			remotePath = joinPath(pb.Workspace, dst)
		}
		return runFileUpload(cfg, target, step.Src, remotePath)
	case "exec", "run":
		if cmd == "" {
			return fmt.Errorf("exec 步骤缺少 cmd")
		}
		return runTaskSync(cfg, target, "powershell", cmd, stepTimeout(step, 60))
	case "script":
		if script == "" {
			return fmt.Errorf("script 步骤缺少 script")
		}
		lang := step.Lang
		if lang == "" {
			lang = "ps1"
		}
		return runTaskSyncScript(cfg, target, script, lang, stepTimeout(step, 120))
	default:
		return fmt.Errorf("未知 action: %s", step.Action)
	}
}

// stepTimeout 解析步骤超时:显式配置优先,否则用默认值。
func stepTimeout(step PlayStep, def int) int {
	if step.Timeout > 0 {
		return step.Timeout
	}
	return def
}

// runTaskSync 下发 powershell 命令并等待完成,失败返回 error。
func runTaskSync(cfg config, agentID, taskType, cmd string, timeout int) error {
	if agentID == "" {
		return fmt.Errorf("target_tag 批量部署暂不支持 exec 步骤(需单 target)")
	}
	payload, err := json.Marshal(struct {
		Command string `json:"command"`
	}{Command: cmd})
	if err != nil {
		return err
	}
	taskID := "deploy-" + fmt.Sprint(uniqueNano())
	body := taskSubmitBody{
		TaskID: taskID, Type: taskType, AgentID: agentID,
		Payload: payload, Timeout: timeout,
		RulesAck: deployRulesAck,
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := apiPost(cfg, "/api/tasks", body, &resp); err != nil {
		return err
	}
	// 等结果
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	done, _ := waitResult(ctx, cfg, taskID, timeout)
	if !done {
		return fmt.Errorf("任务超时: %s", taskID)
	}
	if taskFailed {
		return fmt.Errorf("任务失败: %s", taskID)
	}
	return nil
}

// runTaskSyncScript 下发脚本并等待。
func runTaskSyncScript(cfg config, agentID, scriptPath, lang string, timeout int) error {
	content, err := os.ReadFile(scriptPath)
	if err != nil {
		return fmt.Errorf("读取脚本失败: %w", err)
	}
	payload, err := json.Marshal(struct {
		Lang    string `json:"lang"`
		Content string `json:"content"`
	}{Lang: lang, Content: string(content)})
	if err != nil {
		return err
	}
	taskID := "deploy-script-" + fmt.Sprint(uniqueNano())
	body := taskSubmitBody{
		TaskID: taskID, Type: "script", AgentID: agentID,
		Payload: payload, Timeout: timeout,
		RulesAck: deployRulesAck,
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := apiPost(cfg, "/api/tasks", body, &resp); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	done, _ := waitResult(ctx, cfg, taskID, timeout)
	if !done {
		return fmt.Errorf("脚本任务超时: %s", taskID)
	}
	if taskFailed {
		return fmt.Errorf("脚本任务失败: %s", taskID)
	}
	return nil
}

// runFileUpload 复用 fileUpload 逻辑(构造 args 调用)。
func runFileUpload(cfg config, agentID, localPath, remotePath string) error {
	// 复用 fileUpload 的完整逻辑(进度/hash/校验),构造等效 args
	return fileUpload(cfg, []string{"-a", agentID, localPath, remotePath})
}

// loadPlaybook 从 JSON 文件加载。
func loadPlaybook(path string) (*PlayBook, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 playbook 失败: %w", err)
	}
	var pb PlayBook
	if err := json.Unmarshal(data, &pb); err != nil {
		return nil, fmt.Errorf("解析 playbook JSON 失败: %w", err)
	}
	if pb.Name == "" {
		pb.Name = path
	}
	if len(pb.Steps) == 0 {
		return nil, fmt.Errorf("playbook 无步骤")
	}
	return &pb, nil
}

// substituteVars 替换 ${var} 变量。
// substituteVars 把 ${name} 替换成 vars[name](未知变量原样保留)。单遍扫描、不递归展开:
// 此前按 map 迭代序逐个 ReplaceAll,一个变量的值里若含另一个变量的占位符,结果取决于
// 哪个变量先被替换(Go 的 map 迭代序每次不同)。
func substituteVars(s string, vars map[string]string) string {
	if s == "" || len(vars) == 0 {
		return s
	}
	return varPattern.ReplaceAllStringFunc(s, func(m string) string {
		if v, ok := vars[m[2:len(m)-1]]; ok {
			return v
		}
		return m
	})
}

var varPattern = regexp.MustCompile(`\$\{([^{}]*)\}`)

// parseDelay 解析延迟字符串("2s"/"500ms")。
func parseDelay(s string) time.Duration {
	if s == "" {
		return time.Second
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return time.Second
	}
	return d
}

// filepathIsAbs 跨平台绝对路径判断(避免 import 路径冲突)。
func filepathIsAbs(s string) bool {
	if len(s) >= 1 && (s[0] == '/' || s[0] == '\\') {
		return true
	}
	// Windows C:\
	if len(s) >= 3 && s[1] == ':' && (s[2] == '\\' || s[2] == '/') {
		return true
	}
	return false
}

// joinPath 拼接路径(用 / 或 \ 由 Agent 侧解析)。
func joinPath(base, rel string) string {
	if base == "" {
		return rel
	}
	sep := "/"
	if strings.Contains(base, "\\") {
		sep = "\\"
	}
	return strings.TrimRight(base, "/\\") + sep + strings.TrimLeft(rel, "/\\")
}
