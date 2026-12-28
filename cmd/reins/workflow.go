// CLI workflow / alert 命令 — 任务编排 + 告警规则(F5-F6)。
//
// 用法:
//
//	reins workflow run <workflow.json>          执行多步编排(条件+变量传递)
//	reins workflow validate <workflow.json>     校验
//	reins alert add --agent <id> --metric cpu --gt 90 --for 300 --action webhook
//	reins alert list
//	reins alert delete <rule-id>
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// === F5: workflow 任务编排 ===

// WorkflowDef 工作流定义(JSON)。
type WorkflowDef struct {
	Name      string            `json:"name"`
	Target    string            `json:"target"` // 单 agent 或留空用 steps 里的
	Variables map[string]string `json:"vars,omitempty"`
	Steps     []WorkflowStep    `json:"steps"`
	OnFailure string            `json:"on_failure,omitempty"` // abort(默认) / continue
}

// WorkflowStep 单步骤。
type WorkflowStep struct {
	Name    string `json:"name"`
	Command string `json:"command"`           // PowerShell 命令
	Timeout int    `json:"timeout,omitempty"` // 默认 60
	// 条件:上一步 stdout 匹配此正则才执行(否则 skip)
	Condition string `json:"condition,omitempty"`
	// 提取变量:从 stdout 提取命名捕获组,供后续步骤 ${var} 引用
	Extract map[string]string `json:"extract,omitempty"` // varName → 正则
}

// cmdWorkflow workflow 子命令入口。
func cmdWorkflow(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins workflow <run|validate> <workflow.json>")
	}
	switch args[0] {
	case "run":
		return workflowRun(cfg, args[1:])
	case "validate", "check":
		return workflowValidate(cfg, args[1:])
	default:
		return fmt.Errorf("未知 workflow 子命令: %s", args[0])
	}
}

func workflowValidate(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins workflow validate <workflow.json>")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return fmt.Errorf("读取失败: %w", err)
	}
	var wf WorkflowDef
	if err := json.Unmarshal(data, &wf); err != nil {
		return fmt.Errorf("JSON 解析失败: %w", err)
	}
	if wf.Name == "" {
		return fmt.Errorf("name 不能为空")
	}
	if len(wf.Steps) == 0 {
		return fmt.Errorf("steps 不能为空")
	}
	for i, s := range wf.Steps {
		if s.Command == "" {
			return fmt.Errorf("step[%d] command 不能为空", i)
		}
	}
	if jsonMode {
		outputJSON(map[string]any{"valid": true, "name": wf.Name, "target": wf.Target, "steps": wf.Steps})
		return nil
	}
	textf("✅ workflow 校验通过\n")
	textf("   名称: %s\n", wf.Name)
	textf("   步骤: %d\n", len(wf.Steps))
	for i, s := range wf.Steps {
		textf("     %d. %s", i+1, s.Name)
		if s.Condition != "" {
			textf(" (条件: %s)", s.Condition)
		}
		if len(s.Extract) > 0 {
			textf(" (提取: %d 变量)", len(s.Extract))
		}
		textln()
	}
	return nil
}

func workflowRun(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins workflow run <workflow.json>")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return fmt.Errorf("读取失败: %w", err)
	}
	var wf WorkflowDef
	if err := json.Unmarshal(data, &wf); err != nil {
		return fmt.Errorf("JSON 解析失败: %w", err)
	}
	if wf.Target == "" {
		return fmt.Errorf("target 不能为空")
	}

	// 变量上下文(初始用 wf.Variables,逐步追加 Extract 结果)
	vars := make(map[string]string)
	for k, v := range wf.Variables {
		vars[k] = v
	}

	textf("🔄 工作流: %s (%d 步)\n\n", wf.Name, len(wf.Steps))

	// 每一步的结局(JSON 模式输出用;文本模式的打印照旧逐行走)
	type stepOutcome struct {
		Index     int               `json:"index"`
		Name      string            `json:"name"`
		Status    string            `json:"status"` // completed / skipped / failed
		Command   string            `json:"command,omitempty"`
		Stdout    string            `json:"stdout,omitempty"`
		Error     string            `json:"error,omitempty"`
		Extracted map[string]string `json:"extracted,omitempty"`
	}
	var outcomes []stepOutcome
	// 输出结果文档。中止时也输出(已经跑过的步骤和失败原因都在里面),退出码另算。
	emit := func() {
		if jsonMode {
			outputJSON(map[string]any{"name": wf.Name, "target": wf.Target, "steps": outcomes, "variables": vars})
		}
	}

	for i, step := range wf.Steps {
		oc := stepOutcome{Index: i, Name: step.Name, Status: "completed"}
		finish := func() { outcomes = append(outcomes, oc) }
		// 条件检查
		if step.Condition != "" {
			re, err := regexp.Compile(step.Condition)
			if err != nil {
				finish()
				emit()
				return fmt.Errorf("step[%d] 条件正则错误: %w", i, err)
			}
			prevVar := vars["__last_stdout__"]
			if !re.MatchString(prevVar) {
				oc.Status = "skipped"
				textf("[%d/%d] %s ⏭️ skip (条件不匹配)\n", i+1, len(wf.Steps), step.Name)
				finish()
				continue
			}
		}

		// 变量替换 ${var}:和 deploy run 同一个函数——单遍扫描,值里的占位符不展开。
		// 第五轮第三十三批——此前按 map 的遍历序逐个 ReplaceAll:一个变量的值里含另一个变量的占位符时,
		// 展得开展不开看哪个先被替换,同一条工作流时好时坏。
		cmd := substituteVars(step.Command, vars)
		oc.Command = cmd

		textf("[%d/%d] %s\n", i+1, len(wf.Steps), step.Name)

		// 执行
		timeout := step.Timeout
		if timeout <= 0 {
			timeout = 60
		}
		stdout, err := runOpsTask(cfg, wf.Target, cmd, timeout)
		if err != nil {
			oc.Status, oc.Error = "failed", err.Error()
			textf("  ❌ 失败: %v\n", err)
			if wf.OnFailure != "continue" {
				finish()
				textln("\n🛑 工作流中止(on_failure=abort)")
				emit()
				return errTaskFailed(fmt.Sprintf("step %s 失败", step.Name))
			}
			textln("  ⚠️ continue(配置了 on_failure=continue)")
			finish()
			continue
		}
		oc.Stdout = stdout

		// 提取变量
		for varName, pattern := range step.Extract {
			re, err := regexp.Compile(pattern)
			if err != nil {
				continue
			}
			matches := re.FindStringSubmatch(stdout)
			if len(matches) > 1 {
				vars[varName] = matches[1]
				if oc.Extracted == nil {
					oc.Extracted = map[string]string{}
				}
				oc.Extracted[varName] = matches[1]
				textf("  📎 提取 %s = %s\n", varName, matches[1])
			}
		}

		// 保存 stdout 供下一步条件判断
		vars["__last_stdout__"] = stdout
		textf("  ✅ 完成\n")
		finish()
	}

	emit()
	textf("\n🎉 工作流完成: %s\n", wf.Name)
	return nil
}

// === F6: alert 告警规则 ===

// AlertRule 告警规则定义。
type AlertRule struct {
	ID         string `json:"id"`
	AgentID    string `json:"agent_id"`
	Metric     string `json:"metric"`      // cpu / mem / disk
	Operator   string `json:"operator"`    // gt / lt
	Threshold  int    `json:"threshold"`   // 90
	ForSeconds int    `json:"for_seconds"` // 持续秒数(简化:单次触发)
	CronExpr   string `json:"cron_expr"`   // 检查频率(默认 */1 * * * *)
}

func cmdAlert(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins alert <add|list|delete> [args]")
	}
	switch args[0] {
	case "add", "create":
		return alertAdd(cfg, args[1:])
	case "list", "ls":
		return alertList(cfg, args[1:])
	case "delete", "rm":
		return alertDelete(cfg, args[1:])
	default:
		return fmt.Errorf("未知 alert 子命令: %s", args[0])
	}
}

// alertAdd 建告警规则(cron 规则,按周期跑一段 PowerShell 检查命令)。--gt / --lt 的值修前原样拼进那段
// 命令:--gt "90); calc;" 也「告警规则已创建」;--gt 与 --lt 同时给时 --lt 被悄悄丢掉;--op 写错了按 gt。
func alertAdd(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "--agent", "--metric", "--op", "--gt", "--lt", "--cron")
	if err != nil {
		return err
	}
	usage := "用法: reins alert add --agent <id> --metric cpu --gt 90 [--op gt|lt|ge|le] [--cron '*/1 * * * *']"
	if len(a.pos) > 0 {
		return fmt.Errorf("alert add 不接位置参数(多余的是: %s)\n%s", strings.Join(a.pos, " "), usage)
	}
	agentID, metric := a.Get("--agent"), a.Get("--metric")
	gt, hasGt, err := a.floatFlag("--gt")
	if err != nil {
		return err
	}
	lt, hasLt, err := a.floatFlag("--lt")
	if err != nil {
		return err
	}
	if hasGt && hasLt {
		return fmt.Errorf("--gt 与 --lt 二选一(阈值按大于还是小于比较)")
	}
	operator := a.Get("--op")
	switch {
	case operator != "":
	case hasLt:
		operator = "lt"
	default:
		operator = "gt"
	}
	if !containsStr([]string{"gt", "lt", "ge", "le"}, operator) {
		return fmt.Errorf("--op 只支持 gt / lt / ge / le,实际 %q", operator)
	}
	if agentID == "" || metric == "" || (!hasGt && !hasLt) {
		return fmt.Errorf("%s", usage)
	}
	if !containsStr([]string{"cpu", "mem", "disk"}, metric) {
		return fmt.Errorf("metric 只支持: cpu / mem / disk")
	}
	threshold := gt
	if hasLt {
		threshold = lt
	}
	thresholdText := strconv.FormatFloat(threshold, 'f', -1, 64)
	cronExpr := a.Get("--cron")
	if cronExpr == "" {
		cronExpr = "*/1 * * * *"
	}

	// 构造检查命令(根据 metric + operator + threshold)
	var checkCmd string
	switch metric {
	case "cpu":
		checkCmd = `$cpu=[math]::Round((Get-Counter '\Processor(_Total)\% Processor Time').CounterSamples.CookedValue,1);` +
			`if($cpu ` + psOperator(operator) + ` ` + thresholdText + `){Write-Output ('ALERT: CPU='+$cpu+'%')};$cpu`
	case "mem":
		checkCmd = `$os=Get-CimInstance Win32_OperatingSystem;$mem=[math]::Round(($os.TotalVisibleMemorySize-$os.FreePhysicalMemory)/$os.TotalVisibleMemorySize*100,1);` +
			`if($mem ` + psOperator(operator) + ` ` + thresholdText + `){Write-Output ('ALERT: MEM='+$mem+'%')};$mem`
	case "disk":
		checkCmd = `$d=Get-PSDrive C;$disk=[math]::Round($d.Used/($d.Used+$d.Free)*100,1);` +
			`if($disk ` + psOperator(operator) + ` ` + thresholdText + `){Write-Output ('ALERT: DISK='+$disk+'%')};$disk`
	}

	// 创建 cron 规则
	payload, _ := json.Marshal(map[string]string{"command": checkCmd})
	rule := cronRuleCLI{
		CronExpr: cronExpr,
		TaskType: "powershell",
		AgentID:  agentID,
		Payload:  payload,
		Timeout:  30,
	}
	var created cronRuleCLI
	if err := apiPost(cfg, "/api/crons", rule, &created); err != nil {
		return err
	}

	if jsonMode {
		outputJSON(map[string]any{"cron_id": created.ID, "agent_id": agentID, "metric": metric, "operator": operator, "threshold": threshold, "cron_expr": cronExpr})
		return nil
	}
	textf("✅ 告警规则已创建\n")
	textf("   Agent: %s\n", agentID)
	textf("   条件: %s %s %s%%\n", metric, operatorStr(operator), thresholdText)
	textf("   频率: %s\n", cronExpr)
	textf("   cron ID: %s\n", created.ID)
	textf("   (配 REINS_WEBHOOKS 环境变量可自动推送告警到 Slack/钉钉)\n")
	return nil
}

func alertList(cfg config, args []string) error {
	// 复用 cron list,过滤含 ALERT 的规则
	var resp struct {
		Crons []cronRuleCLI `json:"crons"`
	}
	if err := apiGet(cfg, "/api/crons", &resp); err != nil {
		return err
	}
	alerts := []cronRuleCLI{}
	for _, c := range resp.Crons {
		if strings.Contains(string(c.Payload), "ALERT") {
			alerts = append(alerts, c)
		}
	}
	if jsonMode {
		outputJSON(map[string]any{"alerts": alerts, "count": len(alerts)})
		return nil
	}
	if len(alerts) == 0 {
		textln("无告警规则(用 alert add 创建)")
		return nil
	}
	textf("告警规则 (%d):\n", len(alerts))
	for _, a := range alerts {
		textf("  %s  agent=%s  cron=%s\n", a.ID, a.AgentID, a.CronExpr)
	}
	return nil
}

func alertDelete(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins alert delete <rule-id>")
	}
	return cronDelete(cfg, args)
}

func psOperator(op string) string {
	switch op {
	case "gt":
		return "-gt"
	case "lt":
		return "-lt"
	case "ge":
		return "-ge"
	case "le":
		return "-le"
	default:
		return "-gt"
	}
}

func operatorStr(op string) string {
	switch op {
	case "gt":
		return ">"
	case "lt":
		return "<"
	case "ge":
		return ">="
	case "le":
		return "<="
	default:
		return ">"
	}
}

// 确保 time 引用。
var _ = time.Second
