// CLI 平台感知(P1-4 Linux Agent):按目标 Agent 的 OS 生成 PowerShell 或
// POSIX shell 方言,替代旧的"先 PS 失败再试 sh"盲发双任务。
package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/V-T-V/reins/proto"
)

// agentOS 查询目标 Agent 的平台标识(如 "windows/amd64"/"linux/amd64")。
// Agent 不在线或查询失败返回 ""——调用方回退到旧的双发行为(向后兼容)。
func agentOS(cfg config, agentID string) string {
	var resp struct {
		Agents []struct {
			AgentID string `json:"agent_id"`
			OS      string `json:"os"`
		} `json:"agents"`
	}
	if err := apiGet(cfg, "/api/agents", &resp); err != nil {
		return ""
	}
	for _, a := range resp.Agents {
		if a.AgentID == agentID {
			return a.OS
		}
	}
	return ""
}

// 两个平台判断,别混用:
//   - usesShDialect:目标 Agent 上有 POSIX shell(PowerShell 执行器只在 Windows 的 Agent 上注册,其余已知
//     平台 Linux / macOS 都走 sh 脚本)。给通用的 sh 命令用——结束进程、建目录、tail、改配置、脚本语言推断。
//     修前这些也只认 linux 前缀,macOS 的 Agent 被发 powershell 任务、被拒。
//   - isLinuxAgent:目标 Agent 是 Linux。给用到 /proc 或 systemd 的命令用(系统体检、服务管理、进程守护、
//     诊断、对比)——macOS 上没有这两样,这些命令维持原行为(macOS Agent 未验证)。
//
// 两者在平台查不到(Agent 不在线)时都是 false,走 Windows 方言(旧行为)。
func usesShDialect(cfg config, agentID string) bool {
	osName := agentOS(cfg, agentID)
	return osName != "" && !strings.HasPrefix(osName, "windows")
}

func isLinuxAgent(cfg config, agentID string) bool {
	return strings.HasPrefix(agentOS(cfg, agentID), "linux")
}

// opsResult 是一个运维任务的完整结果。
type opsResult struct {
	Stdout   string
	Stderr   string
	Error    string
	ExitCode int
	Success  bool
}

// opsPollInterval 是轮询任务结果的间隔(测试里调小)。
var opsPollInterval = time.Second

// runOps 下发一个运维任务并等结果,返回 stdout。
//
// 任务失败时错误里带上远端 stderr 的原文(CLIXML 解码后)——只回一句「exit exit status 1」,
// 用户看不到命令为什么失败;退出码按约定:任务失败 2、等待超时 3(此前都是 1)。
func runOps(cfg config, agentID, taskType string, payload any, timeout int) (opsResult, error) {
	if agentID == "" {
		return opsResult{}, fmt.Errorf("-a <agent_id> 必填")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return opsResult{}, err
	}
	taskID := "ops-" + fmt.Sprint(uniqueNano())
	body := struct {
		TaskID  string          `json:"task_id"`
		Type    string          `json:"type"`
		AgentID string          `json:"agent_id"`
		Payload json.RawMessage `json:"payload"`
		Timeout int             `json:"timeout"`
	}{
		TaskID: taskID, Type: taskType, AgentID: agentID,
		Payload: raw, Timeout: timeout,
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := apiPost(cfg, "/api/tasks", body, &resp); err != nil {
		return opsResult{}, err
	}
	for i := 0; i < timeout+10; i++ {
		var r struct {
			Task *struct {
				Status string `json:"status"`
			} `json:"task"`
			Result *struct {
				Stdout   string `json:"stdout"`
				Stderr   string `json:"stderr"`
				Error    string `json:"error"`
				ExitCode int    `json:"exit_code"`
				Success  bool   `json:"success"`
			} `json:"result"`
		}
		if err := apiGet(cfg, "/api/tasks/"+taskID, &r); err == nil && r.Task != nil {
			switch r.Task.Status {
			case "", proto.StatusPending, proto.StatusDispatched, proto.StatusAcknowledged:
				// 还没到终态,接着等
			case proto.StatusCancelled:
				return opsResult{}, errTaskFailed("任务 " + taskID + " 被取消")
			default:
				if r.Result == nil {
					return opsResult{}, errTaskFailed("任务 " + taskID + " 没有返回结果(状态 " + r.Task.Status + ")")
				}
				res := opsResult{
					Stdout: r.Result.Stdout, Stderr: r.Result.Stderr, Error: r.Result.Error,
					ExitCode: r.Result.ExitCode, Success: r.Result.Success,
				}
				if !res.Success {
					return res, errTaskFailed(failReason(res))
				}
				return res, nil
			}
		}
		time.Sleep(opsPollInterval)
	}
	return opsResult{}, errWaitTimeout(fmt.Sprintf("等待任务 %s 的结果超时(任务可能仍在运行)", taskID))
}

// failReason 把任务的 error 与 stderr 拼成一句人看得懂的原因。
func failReason(res opsResult) string {
	reason := strings.TrimSpace(res.Error)
	if reason == "" {
		reason = "任务失败"
	}
	if stderr := strings.TrimSpace(filterCLIXML(res.Stderr)); stderr != "" && !strings.Contains(reason, stderr) {
		return reason + ": " + stderr
	}
	return reason
}

// runOpsTask 下发 powershell 命令并等待结果,返回 stdout。
func runOpsTask(cfg config, agentID, cmd string, timeout int) (string, error) {
	res, err := runOps(cfg, agentID, "powershell", struct {
		Command string `json:"command"`
	}{Command: cmd}, timeout)
	return res.Stdout, err
}

// runOpsScript 向 Agent 下发 POSIX shell 脚本(script lang=sh)并轮询结果。
// 语义与 runOpsTask 一致,仅任务类型不同(供 Linux 方言命令使用)。
func runOpsScript(cfg config, agentID, script string, timeout int) (string, error) {
	res, err := runOps(cfg, agentID, "script", struct {
		Content string `json:"content"`
		Lang    string `json:"lang"`
	}{Content: script, Lang: "sh"}, timeout)
	return res.Stdout, err
}

// runOpsDialect 按目标 Agent 的平台选方言:Windows 走 PowerShell,其余(Linux / macOS)走 sh 脚本——
// PowerShell 执行器只在 Windows 的 Agent 上注册,别的平台发 powershell 任务只会被拒。
// 平台查不到(Agent 不在线 / 未知)时两种都试——旧的盲发行为,两个都失败时把两个原因都报出来。
func runOpsDialect(cfg config, agentID, psCmd, shScript string, timeout int) (string, error) {
	osName := agentOS(cfg, agentID)
	if strings.HasPrefix(osName, "windows") {
		return runOpsTask(cfg, agentID, psCmd, timeout)
	}
	if osName != "" {
		return runOpsScript(cfg, agentID, shScript, timeout)
	}
	out, errPS := runOpsTask(cfg, agentID, psCmd, timeout)
	if errPS == nil {
		return out, nil
	}
	out, errSh := runOpsScript(cfg, agentID, shScript, timeout)
	if errSh == nil {
		return out, nil
	}
	return "", errTaskFailed(fmt.Sprintf("PowerShell 与 sh 都失败了。PowerShell: %v;sh: %v", errPS, errSh))
}
