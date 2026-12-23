package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/V-T-V/reins/client"
)

// reins_run_command 的反馈面:模型要拿得到 stderr 与退出码。PowerShell 的非终止错误不改变退出码,
// 只给 stdout 的话,「第 1 行的命令写错了」这种任务在模型看来是成功的。

// clixmlFromOlderAgent 没升级的 Agent(老调用方式)回的 stderr。
const clixmlFromOlderAgent = "#< CLIXML\r\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\">" +
	"<Obj S=\"progress\" RefId=\"0\"><AV>正在准备首次使用模块。</AV></Obj>" +
	"<S S=\"Error\">export : 无法将“export”项识别为 cmdlet、函数、脚本文件或可运行程序的名称。</S>" +
	"<S S=\"Error\">所在位置 行:1 字符: 148</S></Objs>"

func runCommandResult(t *testing.T, fr *mcpRelay) (isError bool, out map[string]any, text string) {
	t.Helper()
	m, content := toolsCall(t, client.New(fr.srv.URL, ""), "reins_run_command",
		map[string]any{"agent_id": "a1", "command": "export X=1; Write-Output after", "timeout": 30})
	isError, _ = m["isError"].(bool)
	text, _ = content["text"].(string)
	if !isError {
		out = map[string]any{}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("成功结果应是 JSON 对象,实际 %q(%v)", text, err)
		}
	}
	return isError, out, text
}

func TestMCPRunCommandReturnsStderrAndExitCode(t *testing.T) {
	fr := newMCPRelay(t)
	fr.result = map[string]any{"task_id": "t-1", "success": true, "stdout": "after\n", "exit_code": 0, "duration_ms": 5,
		"stderr": "export : 无法将“export”项识别为 cmdlet、函数、脚本文件或可运行程序的名称。\n"}
	isError, out, text := runCommandResult(t, fr)
	if isError {
		t.Fatalf("任务成功不该 isError: %s", text)
	}
	if out["stdout"] != "after\n" {
		t.Errorf("stdout 应原样返回,实际 %q", out["stdout"])
	}
	if code, ok := out["exit_code"].(float64); !ok || code != 0 {
		t.Errorf("应带退出码 0,实际 %v", out["exit_code"])
	}
	stderr, _ := out["stderr"].(string)
	if !strings.Contains(stderr, "export") {
		t.Errorf("成功时也要把 stderr 交回去(非终止错误不改变退出码),实际 %q", stderr)
	}
	note, _ := out["note"].(string)
	if !strings.Contains(note, "退出码") || !strings.Contains(note, "stderr") {
		t.Errorf("退出码 0 且 stderr 有内容时应提醒去看 stderr,实际 %q", note)
	}
}

func TestMCPRunCommandQuietSuccessCarriesNoStderr(t *testing.T) {
	fr := newMCPRelay(t)
	fr.result = map[string]any{"task_id": "t-1", "success": true, "stdout": "ok\n", "stderr": "  \r\n", "exit_code": 0, "duration_ms": 5}
	_, out, text := runCommandResult(t, fr)
	if _, has := out["stderr"]; has {
		t.Errorf("stderr 只有空白时不该带这个键,实际 %s", text)
	}
	if _, has := out["note"]; has {
		t.Errorf("没有 stderr 时不该有提醒,实际 %s", text)
	}
}

// isDecodedStderr 这段 stderr 是不是解开的文本:有报错原文,没有 CLIXML 的任何痕迹。
// (结果里的中文标点是原文;断言只认 ASCII 记号,免得受编码转换影响)
func isDecodedStderr(t *testing.T, stderr string) bool {
	t.Helper()
	if strings.Contains(stderr, "CLIXML") || strings.Contains(stderr, "<S S=") || strings.Contains(stderr, "<Objs") {
		t.Errorf("stderr 里还有 CLIXML 的痕迹: %q", stderr)
		return false
	}
	if !strings.Contains(stderr, "export : ") && !strings.Contains(stderr, "Get-Content : ") {
		t.Errorf("stderr 里应有报错原文(「命令 : 消息」),得到 %q", stderr)
		return false
	}
	return true
}

// jsonStringPath 从结果文本(JSON)里按路径取字符串字段。
func jsonStringPath(t *testing.T, text string, path ...string) string {
	t.Helper()
	var cur any = json.RawMessage(text)
	for _, key := range path {
		raw, ok := cur.(json.RawMessage)
		if !ok {
			t.Fatalf("%v: 不是 JSON 对象了,走到 %q: %s", path, key, text)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("结果不是 JSON 对象: %v(%s)", err, text)
		}
		cur = m[key]
	}
	var s string
	if err := json.Unmarshal(cur.(json.RawMessage), &s); err != nil {
		return ""
	}
	return s
}

// 没升级的 Agent 回的 stderr 是 CLIXML:成功与失败两条路上都解成文本再给模型。
func TestMCPRunCommandDecodesCLIXMLFromOlderAgents(t *testing.T) {
	fr := newMCPRelay(t)
	fr.result = map[string]any{"task_id": "t-1", "success": true, "stdout": "after\n", "stderr": clixmlFromOlderAgent, "exit_code": 0, "duration_ms": 5}
	_, out, _ := runCommandResult(t, fr)
	stderr, _ := out["stderr"].(string)
	isDecodedStderr(t, stderr)
	if !strings.Contains(stderr, "148") {
		t.Errorf("解开的文本里应有位置那一行,实际 %q", stderr)
	}

	fr2 := newMCPRelay(t)
	fr2.result = map[string]any{"task_id": "t-1", "success": false, "stderr": clixmlFromOlderAgent, "exit_code": 1, "duration_ms": 5, "error": "exit exit status 1"}
	isError, _, text := runCommandResult(t, fr2)
	if !isError {
		t.Fatalf("任务失败应 isError: %s", text)
	}
	if strings.Contains(text, "#< CLIXML") || !strings.Contains(text, "exit 1: ") || !strings.Contains(text, "export : ") || !strings.Contains(text, "148") {
		t.Errorf("错误文本应是「退出码 + 第一句报错 + 远端 stderr 全文」且没有 XML,实际 %q", text)
	}
}

// 说明里要点明目标方言与退出码的口径:模型是照着工具说明写命令的。
func TestMCPRunCommandDescriptionNamesTheDialect(t *testing.T) {
	tool := findTool("reins_run_command")
	if tool == nil {
		t.Fatal("没有 reins_run_command 这个工具")
	}
	for _, want := range []string{"Windows PowerShell 5.1", "&&", "退出码", "stderr", "$LASTEXITCODE"} {
		if !strings.Contains(tool.Description, want) {
			t.Errorf("reins_run_command 的说明应提到 %q,实际:%s", want, tool.Description)
		}
	}
}

// 下发任意类型任务的两个工具回的结果里,stderr 同样是解开的文本。
func TestMCPTaskToolsDecodeCLIXML(t *testing.T) {
	const cli = "#< CLIXML\r\n<Objs><S S=\"Error\">Get-Content : 找不到路径“C:\\nope.log”。</S><S S=\"Error\">所在位置 行:1 字符: 139</S></Objs>"
	fr := newMCPRelay(t)
	fr.result = map[string]any{"task_id": "t-1", "success": true, "stdout": "", "stderr": cli, "exit_code": 0, "duration_ms": 5}
	_, content := toolsCall(t, client.New(fr.srv.URL, ""), "reins_task_run",
		map[string]any{"agent_id": "a1", "task_type": "powershell", "payload": map[string]any{"command": "Get-Content C:\\nope.log"}})
	text, _ := content["text"].(string)
	isDecodedStderr(t, jsonStringPath(t, text, "stderr"))

	_, content = toolsCall(t, client.New(fr.srv.URL, ""), "reins_task_get", map[string]any{"task_id": "t-1"})
	text, _ = content["text"].(string)
	isDecodedStderr(t, jsonStringPath(t, text, "result", "stderr"))
}
