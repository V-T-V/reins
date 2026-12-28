package client

import (
	"strings"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// RunCommand 任务成功时只回 stdout,stderr 整个丢掉——而 PowerShell 的非终止错误不改变退出码,
// 「第 1 行的命令写错了」的任务在它那里只剩后面的输出。RunCommandFull 把整份结果交回去。
func TestSDKRunCommandFullReturnsStderrAndExitCode(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("win1@windows/amd64"))
	const stderr = "export : 无法将“export”项识别为 cmdlet、函数、脚本文件或可运行程序的名称。"
	fr.result = &proto.TaskResult{Success: true, ExitCode: 0, Stdout: "after\n", Stderr: stderr}
	res, err := fr.client().RunCommandFull("win1", "export X=1; Write-Output after", 5)
	if err != nil || res == nil {
		t.Fatalf("RunCommandFull: %v", err)
	}
	if !res.Success || res.ExitCode != 0 || res.Stdout != "after\n" || res.Stderr != stderr {
		t.Fatalf("整份结果应原样回来,得到 %+v", res)
	}
	// RunCommand 的老样子不变:成功只回 stdout
	if out, err := fr.client().RunCommand("win1", "export X=1; Write-Output after", 5); err != nil || out != "after\n" {
		t.Fatalf("RunCommand 成功应只回 stdout: %q %v", out, err)
	}
}

// RunCommandFull:投递失败 / 没等到结果时 err 非空;任务本身失败时 err 是空的,看 result.Success。
func TestSDKRunCommandFullSeparatesTaskFailureFromTransportFailure(t *testing.T) {
	fr := newSDKRelay(t, sdkAgents("win1@windows/amd64"))
	fr.result = &proto.TaskResult{Success: false, ExitCode: 1, Stderr: "boom"}
	res, err := fr.client().RunCommandFull("win1", "x", 5)
	if err != nil || res == nil || res.Success || res.ExitCode != 1 {
		t.Fatalf("任务失败:结果照样交回来、err 为空,得到 res=%+v err=%v", res, err)
	}
	fr.result = nil
	if res, err := fr.client().RunCommandFull("win1", "x", 5); err == nil || res != nil {
		t.Fatalf("没有结果:应报错,得到 res=%+v err=%v", res, err)
	}
}

// 失败时的错误文本取 stderr 的第一行。没升级的 Agent(老调用方式)回的 stderr 是 CLIXML,第一行是
// 「#< CLIXML」、第二行是一大段 XML——要解开了再取。
func TestSDKRunCommandFailureSkipsCLIXMLNoise(t *testing.T) {
	const cli = "#< CLIXML\r\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\">" +
		"<Obj S=\"progress\" RefId=\"0\"><AV>正在准备首次使用模块。</AV></Obj>" +
		"<S S=\"Error\">Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。</S>" +
		"<S S=\"Error\">所在位置 行:1 字符: 139</S></Objs>"
	fr := newSDKRelay(t, sdkAgents("win1@windows/amd64"))
	fr.result = &proto.TaskResult{Success: false, ExitCode: 1, Stderr: cli, Error: "exit exit status 1"}
	out, err := fr.client().RunCommand("win1", "Get-Content C:\\nope.log", 5)
	if err == nil {
		t.Fatal("任务失败应报错")
	}
	if !strings.HasPrefix(err.Error(), "exit 1: Get-Content : 找不到路径") {
		t.Errorf("错误应带退出码与 stderr 的第一句报错(不是「#< CLIXML」,也不重复「exit exit status 1」),实际 %q", err.Error())
	}
	if out != cli {
		t.Errorf("失败时交回去的 stderr 应是原样(SDK 不改结果),实际 %q", out)
	}
}

// error 里说了别的事的(超时、平台不支持)照旧带着;stderr 为空、error 也是空的要说「远端没有输出」。
func TestSDKCommandFailureErrorKeepsMeaningfulErrors(t *testing.T) {
	cases := []struct {
		name   string
		result *proto.TaskResult
		want   string
	}{
		{"超时", &proto.TaskResult{ExitCode: 1, Error: "超时或取消", Stderr: ""}, "exit 1: 超时或取消"},
		{"超时且 stderr 有内容", &proto.TaskResult{ExitCode: 1, Error: "超时或取消", Stderr: "partial output line"}, "exit 1: 超时或取消; partial output line"},
		{"平台不支持", &proto.TaskResult{Error: "powershell 仅在 Windows 上可用"}, "exit 0: powershell 仅在 Windows 上可用"},
		{"什么都没有", &proto.TaskResult{ExitCode: 2}, "exit 2: 远端没有输出"},
		{"只有通用退出码说明、stderr 为空", &proto.TaskResult{ExitCode: 127, Error: "exit exit status 127"}, "exit 127: 远端没有输出"},
		{"stderr 第一行很长:截到 200 个字符", &proto.TaskResult{ExitCode: 1, Error: "exit exit status 1", Stderr: strings.Repeat("x", 300) + "\nsecond"}, "exit 1: " + strings.Repeat("x", 200) + "…"},
	}
	for _, c := range cases {
		if got := CommandFailureError(c.result).Error(); got != c.want {
			t.Errorf("%s: 得到 %q,期望 %q", c.name, got, c.want)
		}
	}
	if CommandFailureError(nil).Error() != "无结果" {
		t.Errorf("没有结果: %q", CommandFailureError(nil).Error())
	}
}
