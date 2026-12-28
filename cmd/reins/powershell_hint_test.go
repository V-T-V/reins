package main

import "testing"

// Agent 的 PowerShell 执行器改走 stdin 之后,语法错误的 stderr 是「reins syntax error: … [ErrorId] …」,
// 不再带 ParserError 字样。CLI 的通用建议(把命令写进本地 .ps1、用 -t script)要认得这个格式;
// Agent 已经按这一条错误给了具体提示(stderr 里的 reins hint 行)的,不再叠一条通用的。
func TestResultFailureHintKnowsAgentSyntaxErrors(t *testing.T) {
	const syntax = "reins syntax error: line 1 col 14 [TerminatorExpectedAtEndOfString] 字符串缺少终止符: \"。\n"
	const agentHint = "reins hint: 目标机是 Windows PowerShell 5.1,不支持 && 与 ||(PowerShell 7 才有)。拆成两句顺序执行。\n"
	cases := []struct {
		name     string
		stderr   string
		wantHint bool
	}{
		{"Agent 报了语法错误、没有配提示(比如嵌套引号)", syntax, true},
		{"Agent 报了语法错误、也给了具体提示", syntax + agentHint, false},
		{"老 Agent:ParserError 字样", "x : ParserError\n", true},
	}
	for _, c := range cases {
		if h := resultFailureHint("ok", c.stderr, "exit exit status 1"); (h != "") != c.wantHint {
			t.Errorf("%s: 通用建议应为 %v,得到 %q", c.name, c.wantHint, h)
		}
	}
}
