// CLI health-check / inventory / history — 多 Agent 运维扩展(F2-F4)。
//
// deploy batch 不在这里:它在帮助和 README 里写着,却从来没有接进 cmdDeploy——现在是如实的
// 「尚未实现」(deploy.go)。按标签批量部署要做的话,得按 deploy run 的步骤语义(upload / exec / script /
// retry / 规则 ack)对每个 Agent 各跑一遍,不是把每步当 PowerShell 命令发。
//
// 用法:
//
//	reins health-check [--tag env=prod] [--schedule "*/5 * * * *"]  健康巡检
//	reins inventory [--format csv|json]                      Agent 清单导出
//	reins history [--agent <id>] [--status failed] [-n 100]  历史趋势统计
package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// === F2: health-check 健康巡检 ===

func cmdHealthCheck(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "--tag", "--schedule")
	if err != nil {
		return err
	}
	if len(a.pos) > 0 {
		return fmt.Errorf("health-check 不接位置参数(多余的是: %s)", strings.Join(a.pos, " "))
	}
	tag, schedule := a.Get("--tag"), a.Get("--schedule")

	// 如果指定了 --schedule,创建 cron 规则
	if schedule != "" {
		// 用 diagnose 命令作为巡检脚本
		// 简化:创建一个 cron 规则,定期检查 CPU/内存/磁盘
		var resp struct {
			Agents []struct {
				AgentID string            `json:"agent_id"`
				OS      string            `json:"os"`
				Tags    map[string]string `json:"tags"`
			} `json:"agents"`
		}
		if err := apiGet(cfg, "/api/agents", &resp); err != nil {
			return err
		}
		count := 0
		failed := 0
		var createdRules []cronRuleCLI
		for _, ag := range resp.Agents {
			if tag != "" && !matchTag(ag.Tags, tag) {
				continue
			}
			// 巡检脚本是 PowerShell:只在 Windows 的 Agent 上建规则,其余平台如实跳过
			if ag.OS != "" && !strings.HasPrefix(ag.OS, "windows") {
				fmt.Fprintf(os.Stderr, "⏭ %s 跳过:巡检脚本只支持 Windows Agent(平台 %s)\n", ag.AgentID, ag.OS)
				continue
			}
			// 创建巡检 cron
			checkCmd := `$r=@{cpu=[math]::Round((Get-Counter '\Processor(_Total)\% Processor Time').CounterSamples.CookedValue,1);mem=[math]::Round((Get-CimInstance Win32_OperatingSystem).TotalVisibleMemorySize/1MB,1);memFree=[math]::Round((Get-CimInstance Win32_OperatingSystem).FreePhysicalMemory/1MB,1);diskC=[math]::Round((Get-PSDrive C).Used/((Get-PSDrive C).Used+(Get-PSDrive C).Free)*100,1)};if($r.cpu -gt 90 -or $r.diskC -gt 90){Write-Output ('ALERT: CPU='+$r.cpu+'% Disk='+$r.diskC+'%')}else{Write-Output 'OK'};$r|ConvertTo-Json -Compress`
			payload, _ := json.Marshal(map[string]string{"command": checkCmd})
			cronBody := cronRuleCLI{
				CronExpr: schedule,
				TaskType: "powershell",
				AgentID:  ag.AgentID,
				Payload:  payload,
				Timeout:  30,
			}
			var created cronRuleCLI
			if err := apiPost(cfg, "/api/crons", cronBody, &created); err != nil {
				fmt.Fprintf(os.Stderr, "⚠️ %s 创建巡检规则失败: %v\n", ag.AgentID, err)
				failed++
				continue
			}
			createdRules = append(createdRules, created)
			textf("✅ %s 巡检已创建 (cron=%s, id=%s)\n", ag.AgentID, schedule, created.ID)
			count++
		}
		if jsonMode {
			outputJSON(map[string]any{"schedule": schedule, "created": createdRules, "failed": failed})
		} else {
			textf("\n共创建 %d 个巡检规则\n", count)
		}
		if failed > 0 {
			return errTaskFailed(fmt.Sprintf("%d 个 Agent 的巡检规则创建失败", failed))
		}
		return nil
	}

	// 一次性巡检(复用 diagnose;连接参数已经写回 cfg,只把过滤条件传下去)
	diagArgs := []string{}
	if tag != "" {
		diagArgs = append(diagArgs, "--tag", tag)
	}
	textln("🏥 健康巡检(一次性)")
	return cmdDiagnose(cfg, diagArgs)
}

// === F3: inventory 清单导出 ===

func cmdInventory(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "--format")
	if err != nil {
		return err
	}
	if len(a.pos) > 0 {
		return fmt.Errorf("inventory 不接位置参数(多余的是: %s)", strings.Join(a.pos, " "))
	}
	// 修前 --format 写错了悄悄按 json 输出
	format := a.Get("--format")
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "csv" {
		return fmt.Errorf("--format 只支持 json / csv,实际 %q", format)
	}

	var resp struct {
		Agents []struct {
			AgentID      string            `json:"agent_id"`
			Hostname     string            `json:"hostname"`
			OS           string            `json:"os"`
			Version      string            `json:"version"`
			Capabilities []string          `json:"capabilities"`
			Tags         map[string]string `json:"tags"`
		} `json:"agents"`
		Count int `json:"count"`
	}
	if err := apiGet(cfg, "/api/agents", &resp); err != nil {
		return err
	}

	switch format {
	case "csv":
		w := csv.NewWriter(os.Stdout)
		defer w.Flush()
		w.Write([]string{"agent_id", "hostname", "os", "version", "capabilities", "tags"})
		for _, a := range resp.Agents {
			// tags 列按名字排序(第五轮第三十三批——此前按 map 的遍历序,同一台 Agent 每次导出的先后都不同)
			w.Write([]string{
				a.AgentID, a.Hostname, a.OS, a.Version,
				strings.Join(a.Capabilities, ";"),
				strings.Join(sortedTagPairs(a.Tags), ";"),
			})
		}
	default:
		data, _ := json.MarshalIndent(resp.Agents, "", "  ")
		fmt.Println(string(data))
	}
	return nil
}

// === F4: history 历史趋势统计 ===

// cmdHistory 历史趋势统计。-n 修前是 fmt.Sscanf:`-n abc` 悄悄用 100,`-n -1` / `-n 0` 原样拼进查询
// (本机实测 `/api/tasks?limit=-1`)。
func cmdHistory(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "--agent", "--status", "-n")
	if err != nil {
		return err
	}
	if len(a.pos) > 0 {
		return fmt.Errorf("history 不接位置参数(多余的是: %s)", strings.Join(a.pos, " "))
	}
	agentFilter, statusFilter := a.Get("--agent"), a.Get("--status")
	limit, err := a.posCount("-n", 100, 1, 1000)
	if err != nil {
		return err
	}

	var resp struct {
		Tasks []struct {
			Request struct {
				TaskID  string `json:"task_id"`
				Type    string `json:"type"`
				AgentID string `json:"agent_id"`
			} `json:"request"`
			Status    string `json:"status"`
			CreatedAt int64  `json:"created_at"`
		} `json:"tasks"`
		Count int `json:"count"`
	}
	queryLimit := limit
	if agentFilter != "" || statusFilter != "" {
		queryLimit *= 5
	}
	if err := apiGet(cfg, fmt.Sprintf("/api/tasks?limit=%d", queryLimit), &resp); err != nil {
		return err
	}

	// 过滤
	var filtered []struct {
		Type      string
		AgentID   string
		Status    string
		CreatedAt int64
	}
	for _, t := range resp.Tasks {
		if agentFilter != "" && t.Request.AgentID != agentFilter {
			continue
		}
		if statusFilter != "" && t.Status != statusFilter {
			continue
		}
		filtered = append(filtered, struct {
			Type      string
			AgentID   string
			Status    string
			CreatedAt int64
		}{t.Request.Type, t.Request.AgentID, t.Status, t.CreatedAt})
	}
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}

	// 统计
	total := len(filtered)
	statusCount := map[string]int{}
	typeCount := map[string]int{}
	agentCount := map[string]int{}
	for _, t := range filtered {
		statusCount[t.Status]++
		typeCount[t.Type]++
		agentCount[t.AgentID]++
	}

	if jsonMode {
		out := map[string]any{
			"total":     total,
			"by_status": statusCount,
			"by_type":   typeCount,
			"by_agent":  agentCount,
		}
		if completed := statusCount["completed"] + statusCount["failed"]; completed > 0 {
			out["succeeded"] = statusCount["completed"]
			out["finished"] = completed
			out["success_rate"] = float64(statusCount["completed"]) / float64(completed)
		}
		outputJSON(out)
		return nil
	}

	textf("📊 历史统计 (%d 条任务)\n\n", total)

	// 三段统计都按名字排序(第五轮第三十三批——此前按 map 的遍历序,每次运行的行序都不同)

	// 按状态
	textln("按状态:")
	for _, s := range sortedKeys(statusCount) {
		c := statusCount[s]
		pct := float64(c) / float64(total) * 100
		bar := strings.Repeat("█", c*20/total)
		textf("  %-14s %4d (%5.1f%%) %s\n", s, c, pct, bar)
	}

	// 按类型
	textln("\n按类型:")
	for _, t := range sortedKeys(typeCount) {
		textf("  %-14s %4d\n", t, typeCount[t])
	}

	// 按 Agent
	textln("\n按 Agent:")
	for _, a := range sortedKeys(agentCount) {
		textf("  %-30s %4d\n", a, agentCount[a])
	}

	// 成功率
	if completed := statusCount["completed"] + statusCount["failed"]; completed > 0 {
		rate := float64(statusCount["completed"]) / float64(completed) * 100
		textf("\n成功率: %.1f%% (%d/%d)\n", rate, statusCount["completed"], completed)
	}
	return nil
}
