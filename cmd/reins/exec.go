// CLI exec 命令 — 多 Agent 批量并行执行 + 结果汇总(F5 扩展)。
//
// 增强版 task batch:
//   - 并行下发到多个 Agent(不等单个完成)
//   - 实时汇总各 Agent 结果
//   - 支持 --tag 批量 + --agent 列表混合
//   - JSON/表格 双模式输出
//
// 用法:
//
//	reins exec -a agent-1,agent-2,agent-3 -c "Get-Date"
//	reins exec --tag env=prod -c "Get-Service MyService"
//	reins exec -a agent-1 --tag env=staging -c "hostname"
//	reins exec --tag env=prod -s ./deploy.ps1 --timeout 120
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/V-T-V/reins/proto"
)

// cmdExec exec 子命令入口。
//
// 修前用 extractArg / fmt.Sscanf:--parallel -1 是 panic(makechan: size out of range)、--parallel 0 是
// 死锁(信号量容量 0,所有 goroutine 卡在拿令牌上)、--parallel abc / --timeout abc 悄悄用默认值;
// -c 的命令一律按 powershell 任务下发,Linux / macOS Agent 被拒;全部 Agent 都失败时退出码也是 0;
// -s 的 .sh 脚本标成 lang=bash,Agent 的脚本执行器不认(只认 ps1 / bat / sh),从来没有成功过。
func cmdExec(cfg config, args []string) error {
	// -s 在这里是脚本路径(本地含义),不是全局 --relay 的简写
	a, err := parseArgsSpec(&cfg, args, argSpec{value: []string{"-a", "--tag", "-c", "-s", "--timeout", "--parallel"}, local: []string{"-s"}})
	if err != nil {
		return err
	}
	if len(a.pos) > 0 {
		return fmt.Errorf("exec 不接位置参数(命令用 -c、脚本用 -s): %s", strings.Join(a.pos, " "))
	}
	agentList, tagFilter, command, scriptPath := a.Get("-a"), a.Get("--tag"), a.Get("-c"), a.Get("-s")
	timeout, err := a.posCount("--timeout", 60, 1, 86400)
	if err != nil {
		return err
	}
	parallel, err := a.posCount("--parallel", 10, 1, 1000)
	if err != nil {
		return err
	}
	if command == "" && scriptPath == "" {
		return fmt.Errorf("用法: reins exec -a <agents> [--tag <tag>] -c <cmd> [-s <script>]")
	}

	// 收集目标 Agent 列表;顺带记下每个 Agent 的平台(-c 的命令按平台选任务类型)
	var agentIDs []string
	if agentList != "" {
		agentIDs = strings.Split(agentList, ",")
		for i := range agentIDs {
			agentIDs[i] = strings.TrimSpace(agentIDs[i])
		}
	}
	var resp struct {
		Agents []struct {
			AgentID string            `json:"agent_id"`
			OS      string            `json:"os"`
			Tags    map[string]string `json:"tags"`
		} `json:"agents"`
	}
	if err := apiGet(cfg, "/api/agents", &resp); err != nil {
		return fmt.Errorf("获取 Agent 列表失败: %w", err)
	}
	agentOSes := make(map[string]string, len(resp.Agents))
	for _, ag := range resp.Agents {
		agentOSes[ag.AgentID] = ag.OS
		if tagFilter != "" && matchTag(ag.Tags, tagFilter) && !containsStr(agentIDs, ag.AgentID) {
			agentIDs = append(agentIDs, ag.AgentID)
		}
	}

	if len(agentIDs) == 0 {
		return fmt.Errorf("无匹配 Agent")
	}

	// 每个目标一组(任务类型 + payload):脚本对所有 Agent 一样;-c 的命令在 Windows(与平台未知的 Agent)
	// 上是 powershell 任务,其余平台是 sh 脚本任务。
	type job struct {
		taskType string
		payload  json.RawMessage
	}
	scriptJob := job{}
	if scriptPath != "" {
		content, err := readFileContent(scriptPath)
		if err != nil {
			return fmt.Errorf("读取脚本失败: %w", err)
		}
		scriptJob = job{taskType: "script"}
		scriptJob.payload, _ = json.Marshal(struct {
			Lang    string `json:"lang"`
			Content string `json:"content"`
		}{Lang: scriptLangFor(scriptPath), Content: content})
	}
	jobs := make([]job, len(agentIDs))
	for i, aid := range agentIDs {
		if scriptPath != "" {
			jobs[i] = scriptJob
			continue
		}
		if strings.HasPrefix(agentOSes[aid], "windows") || agentOSes[aid] == "" {
			jobs[i].taskType = "powershell"
			jobs[i].payload, _ = json.Marshal(struct {
				Command string `json:"command"`
			}{Command: command})
			continue
		}
		jobs[i].taskType = "script"
		jobs[i].payload, _ = json.Marshal(struct {
			Lang    string `json:"lang"`
			Content string `json:"content"`
		}{Lang: "sh", Content: command})
	}

	textf("🚀 批量执行: %d 个 Agent, 并行 %d\n", len(agentIDs), parallel)
	if command != "" {
		textf("   命令: %s\n", command)
	} else {
		textf("   脚本: %s\n", scriptPath)
	}
	textln()

	// 并行下发
	results := make(map[string]*execResult)
	resultMu := sync.Mutex{}
	sem := make(chan struct{}, parallel) // 并发限制(parallel ≥ 1,见上面的校验)
	var wg sync.WaitGroup

	for i, aid := range agentIDs {
		wg.Add(1)
		go func(agentID string, j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			res := execOnAgent(cfg, agentID, j.taskType, j.payload, timeout)
			resultMu.Lock()
			results[agentID] = res
			resultMu.Unlock()
		}(aid, jobs[i])
	}
	wg.Wait()

	// 汇总输出;有 Agent 失败就是失败(修前全部失败也退出码 0)
	printExecResults(results)
	failed := 0
	for _, res := range results {
		if !res.Success {
			failed++
		}
	}
	if failed > 0 {
		return errTaskFailed(fmt.Sprintf("%d/%d 个 Agent 执行失败", failed, len(agentIDs)))
	}
	return nil
}

// scriptLangFor 按扩展名给 exec -s 的脚本定语言:.sh → sh、.bat / .cmd → bat,其余(.ps1 与没有扩展名的)→ ps1。
// Agent 的脚本执行器只认 ps1 / bat / sh;修前 .sh 标的是 bash——执行器不认,`exec -s <x>.sh` 从来没有成功过
// (真实 Linux Agent 上实测:「不支持的 lang: bash」)。
func scriptLangFor(path string) string {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".sh"):
		return "sh"
	case strings.HasSuffix(lower, ".bat"), strings.HasSuffix(lower, ".cmd"):
		return "bat"
	}
	return "ps1"
}

// execResult 单个 Agent 执行结果。
type execResult struct {
	AgentID string
	Success bool
	Stdout  string
	Stderr  string
	Error   string
	DurMS   int
}

// execOnAgent 在单个 Agent 上执行任务并等待结果。
func execOnAgent(cfg config, agentID, taskType string, payload json.RawMessage, timeout int) *execResult {
	taskID := "exec-" + agentID + "-" + fmt.Sprint(uniqueNano())
	body := taskSubmitBody{
		TaskID: taskID, Type: taskType, AgentID: agentID,
		Payload: payload, Timeout: timeout,
		// 多目标场景静默携带缓存的规则 ack(单目标打印由 task run/deploy 承担)
		RulesAck: resolveRulesAck(agentID, "", false),
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := apiPost(cfg, "/api/tasks", body, &resp); err != nil {
		return &execResult{AgentID: agentID, Error: err.Error()}
	}

	// 轮询等结果
	for i := 0; i < timeout+10; i++ {
		var r struct {
			Task *struct {
				Status string `json:"status"`
			} `json:"task"`
			Result *proto.TaskResult `json:"result"`
		}
		if err := apiGet(cfg, "/api/tasks/"+taskID, &r); err == nil && r.Task != nil {
			if r.Task.Status == proto.StatusCompleted || r.Task.Status == proto.StatusFailed {
				if r.Result != nil {
					return &execResult{
						AgentID: agentID,
						Success: r.Result.Success,
						Stdout:  r.Result.Stdout,
						Stderr:  r.Result.Stderr,
						Error:   r.Result.Error,
						DurMS:   r.Result.Duration,
					}
				}
				return &execResult{AgentID: agentID, Error: "无结果"}
			}
		}
		sleepDuration(1)
	}
	return &execResult{AgentID: agentID, Error: "超时"}
}

// printExecResults 汇总输出。
func printExecResults(results map[string]*execResult) {
	if jsonMode {
		data, _ := json.Marshal(results)
		fmt.Println(string(data))
		return
	}

	success := 0
	failed := 0
	agentIDs := make([]string, 0, len(results))
	for aid, r := range results {
		agentIDs = append(agentIDs, aid)
		if r.Success {
			success++
		} else {
			failed++
		}
	}
	// 按 Agent ID 排序(map 的遍历顺序每次都不一样,此前同一批结果两次运行的输出顺序不同;2026-12-26)
	sort.Strings(agentIDs)

	textf("=== 执行结果 (%d 成功, %d 失败) ===\n\n", success, failed)
	for _, aid := range agentIDs {
		r := results[aid]
		status := "✅"
		if !r.Success {
			status = "❌"
		}
		textf("%s %s (%dms)\n", status, aid, r.DurMS)
		if r.Stdout != "" {
			// 截断长输出(每个 Agent 最多显示 500 个字符;按字符截——按字节截会把汉字切掉半个)
			out := truncateRunes(r.Stdout, 500)
			textf("   %s\n", strings.ReplaceAll(strings.TrimSpace(out), "\n", "\n   "))
		}
		if r.Error != "" {
			textf("   ⚠️ %s\n", r.Error)
		}
		textln()
	}
}

// truncateRunes 把 s 截到最多 n 个字符,超了在末尾接 "..."。
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n]) + "..."
}

// readFileContent 读取文件内容。
func readFileContent(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
