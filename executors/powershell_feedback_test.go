package executors

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/V-T-V/reins/proto"
)

// PowerShell 执行器的反馈面:调用方(尤其是照着报错改命令的模型)拿到的 stderr 是纯文本、报错位置
// 对得上它自己写的脚本、语法错误带着行列号、退出码与改调用方式之前逐条一致。
// 标了「仅 Windows」的在真实的 Windows PowerShell 上跑,其余平台跳过。

func requireWindowsPowerShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows")
	}
}

func runPowerShellTask(t *testing.T, e *PowerShellExecutor, command string) proto.TaskResult {
	t.Helper()
	payload, err := jsonMarshal(proto.PowerShellTask{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	return e.Exec(ctx, payload, nil)
}

// runLegacyTask 用老调用方式跑同一条脚本:退出码对拍的基准。
func runLegacyTask(t *testing.T, e *PowerShellExecutor, command string) proto.TaskResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	stdout, stderr, err := e.execLegacy(ctx, "Bypass", command, nil)
	return exitResult(ctx, stdout, stderr, err)
}

// normOutput 换行统一、去首尾空白:两边的输出按这个比。
func normOutput(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

// TestPowerShellStderrIsPlainText 没报错时 stderr 是空的;报错是文本。改前 5.1 每次都往 stderr 里写
// 一条 CLIXML 进度记录,报错也被包进 XML。
func TestPowerShellStderrIsPlainText(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	t.Run("没报错时 stderr 为空", func(t *testing.T) {
		r := runPowerShellTask(t, e, "Write-Output ok")
		if !r.Success {
			t.Fatalf("期望成功: %s (stderr=%s)", r.Error, r.Stderr)
		}
		if strings.TrimSpace(r.Stderr) != "" {
			t.Fatalf("没报错时 stderr 应为空,得到:\n%s", r.Stderr)
		}
	})
	t.Run("报错是文本不是 CLIXML", func(t *testing.T) {
		r := runPowerShellTask(t, e, "Write-Output before\nWrite-Error 'reins-boom'\nWrite-Output after")
		if normOutput(r.Stdout) != "before\nafter" {
			t.Fatalf("stdout 应原样回来,得到: %q", r.Stdout)
		}
		if !strings.Contains(r.Stderr, "reins-boom") {
			t.Fatalf("stderr 里应有报错原文,得到:\n%s", r.Stderr)
		}
		for _, xml := range []string{"#< CLIXML", "<S S=", "_x000D_", "<Objs"} {
			if strings.Contains(r.Stderr, xml) {
				t.Fatalf("stderr 里不该有 CLIXML(%q),得到:\n%s", xml, r.Stderr)
			}
		}
	})
}

// TestPowerShellErrorEchoesTheOffendingLine 报错回显的是出错的那一行本身。改前用户脚本被接在 Agent
// 自己的前缀后面,回显的是前缀,列号也是整段命令里的位置。
func TestPowerShellErrorEchoesTheOffendingLine(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	r := runPowerShellTask(t, e, "Get-Item -LiteralPath reins-missing-xyz\nWrite-Output after")
	if normOutput(r.Stdout) != "after" {
		t.Fatalf("非终止错误不该打断脚本,stdout 应为 after,得到: %q (stderr=%s)", r.Stdout, r.Stderr)
	}
	if !strings.Contains(r.Stderr, "+ Get-Item -LiteralPath reins-missing-xyz") {
		t.Fatalf("stderr 应回显出错的那一行,得到:\n%s", r.Stderr)
	}
	if strings.Contains(r.Stderr, "OutputEncoding") {
		t.Fatalf("回显里不该出现 Agent 自己的前缀,得到:\n%s", r.Stderr)
	}
}

// TestPowerShellSyntaxErrorReportsLineAndColumn 语法错误:带着相对用户脚本的行列号、不执行任何一句。
func TestPowerShellSyntaxErrorReportsLineAndColumn(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	r := runPowerShellTask(t, e, "Write-Output 'line 1'\nWrite-Output two && Write-Output three")
	if r.Success || r.ExitCode != 1 {
		t.Fatalf("语法错误应失败、退出码 1,得到 success=%v exit=%d", r.Success, r.ExitCode)
	}
	if strings.TrimSpace(r.Stdout) != "" {
		t.Fatalf("语法错误时不该执行任何一句,stdout 得到: %q", r.Stdout)
	}
	if !strings.Contains(r.Stderr, "reins syntax error: line 2 col 18 [InvalidEndOfLine]") {
		t.Fatalf("stderr 应带行列号与 ErrorId,得到:\n%s", r.Stderr)
	}
	if !strings.Contains(r.Stderr, "&&") {
		t.Fatalf("stderr 应带原始消息(里面有出错的记号),得到:\n%s", r.Stderr)
	}
}

// TestPowerShellSyntaxHints 模型最常踩的几处语法错误,每条后面跟一行提示。ErrorId 是真实的
// Windows PowerShell 5.1 解析器报出来的,不是拼出来的。
func TestPowerShellSyntaxHints(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	cases := []struct{ name, script, errorID, hint string }{
		{"&& 是 7 的语法", "Write-Output one && Write-Output two", "[InvalidEndOfLine]", "&&"},
		{"|| 是 7 的语法", "Write-Output one || Write-Output two", "[InvalidEndOfLine]", "||"},
		{"三元运算符是 7 的语法", "$x = 5\nWrite-Output ($x -gt 3 ? 'big' : 'small')", "[UnexpectedToken]", "三元"},
		{"?? 是 7 的语法", "$x = $null\nWrite-Output ($x ?? 'default')", "[UnexpectedToken]", "??"},
		{"双引号里变量后面跟冒号", "$drive = 'C'\nWrite-Output \"$drive:\\temp\"", "[InvalidVariableReferenceWithDrive]", "${"},
		{"here-string 的结束符缩进", "$t = @\"\n    hello\n    \"@\nWrite-Output $t", "[WhitespaceBeforeHereStringFooter]", "顶格"},
		{"少了右引号", "Write-Output \"unterminated", "[TerminatorExpectedAtEndOfString]", "反引号"},
		{"大括号没配对", "if ($true) {\nWrite-Output 'x'", "[MissingEndCurlyBrace]", "配对"},
		{"< 输入重定向是 bash 的写法", "Get-Content logs.txt > all.txt\nsort < all.txt", "[RedirectionNotSupported]", "Get-Content"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := runPowerShellTask(t, e, c.script)
			if r.Success || r.ExitCode != 1 || strings.TrimSpace(r.Stdout) != "" {
				t.Fatalf("语法错误应退出码 1 且什么都不执行,得到 success=%v exit=%d stdout=%q", r.Success, r.ExitCode, r.Stdout)
			}
			if !strings.Contains(r.Stderr, c.errorID) {
				t.Fatalf("5.1 解析器应报 %s,得到:\n%s", c.errorID, r.Stderr)
			}
			if !strings.Contains(r.Stderr, "reins hint: ") || !strings.Contains(r.Stderr, c.hint) {
				t.Fatalf("这条语法错误应带提示(含 %q),得到:\n%s", c.hint, r.Stderr)
			}
		})
	}
}

// TestPowerShellLongCommandIsNotLimitedByTheCommandLine 改前脚本整体在命令行上,约 1.2 万字符以上进程就起不来。
func TestPowerShellLongCommandIsNotLimitedByTheCommandLine(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		b.WriteString("# pad line so that the command outgrows the Windows command-line limit\n")
	}
	b.WriteString("Write-Output 'long-ok'")
	r := runPowerShellTask(t, e, b.String())
	if !r.Success {
		t.Fatalf("长脚本应能执行: %s (stderr=%s)", r.Error, r.Stderr)
	}
	if normOutput(r.Stdout) != "long-ok" {
		t.Fatalf("stdout 应为 long-ok,得到: %q", r.Stdout)
	}
}

// TestPowerShellCommandIsNotReadableFromTheCommandLine 改前脚本整体(base64)在进程的命令行里,机器上
// 任何进程都看得到——脚本里有口令就等于明文。用例让脚本自己报出所在 PowerShell 进程的命令行。
func TestPowerShellCommandIsNotReadableFromTheCommandLine(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	const marker = "REINS-SECRET-MARKER-7f3a"
	script := "$secret = '" + marker + "'\n" +
		"$me = Get-CimInstance Win32_Process -Filter \"ProcessId=$PID\"\n" +
		"Write-Output $me.CommandLine"
	r := runPowerShellTask(t, e, script)
	if !r.Success {
		t.Fatalf("期望成功: %s (stderr=%s)", r.Error, r.Stderr)
	}
	for _, line := range commandLineTexts(r.Stdout) {
		if strings.Contains(line, marker) {
			t.Fatalf("PowerShell 进程的命令行里能读到脚本内容:\n%s", line)
		}
	}
}

// commandLineTexts 把「自己报出的命令行」里能还原的文字都还原出来:-EncodedCommand 的参数解开。
func commandLineTexts(stdout string) []string {
	var out []string
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		out = append(out, line)
		i := strings.Index(line, "-EncodedCommand ")
		if i < 0 {
			continue
		}
		fields := strings.Fields(line[i+len("-EncodedCommand "):])
		if len(fields) == 0 {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(fields[0])
		if err != nil {
			continue
		}
		units := make([]uint16, len(raw)/2)
		for j := range units {
			units[j] = uint16(raw[2*j]) | uint16(raw[2*j+1])<<8
		}
		out = append(out, string(utf16.Decode(units)))
	}
	return out
}

// TestPowerShellExitCodesMatchThePreviousInvocation 新调用方式的退出码与输出,对同一批脚本逐条等于
// 老调用方式,并且等于表里写明的数(免得两边一起错)。
func TestPowerShellExitCodesMatchThePreviousInvocation(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	cases := []struct{ name, script, wantOut string }{
		{"末尾:退出码 3 的原生命令", "cmd /c \"exit 3\"", ""},
		{"末尾:Write-Error", "Write-Error 'reins-e'", ""},
		{"中间:退出码 3 的原生命令,后面有输出", "cmd /c \"exit 3\"\nWrite-Output 'after'", "after"},
		{"throw", "throw 'reins-x'", ""},
		{"exit 5", "Write-Output 'bye'\nexit 5", "bye"},
		{"Stop 后中途出错", "$ErrorActionPreference = 'Stop'\nWrite-Output 'line 1'\nGet-Item -LiteralPath reins-missing-xyz\nWrite-Output 'line 3'", "line 1"},
		{"末尾:失败的 cmdlet + SilentlyContinue", "Get-Item -LiteralPath reins-missing-xyz -ErrorAction SilentlyContinue", ""},
		{"末尾:try/catch 里处理掉的错误", "try { Get-Item -LiteralPath reins-missing-xyz -ErrorAction Stop } catch { Write-Output 'handled' }", "handled"},
		{"末尾是注释行", "Write-Output 'x'\n# done", "x"},
		{"只有注释", "# nothing", ""},
		{"末尾:函数调用(函数内部 return)", "function f { return 1 }\nf", "1"},
		{"末尾:多行 if 块", "if ($true) {\n    Write-Output 'a'\n}", "a"},
		{"末尾:exit $LASTEXITCODE(原生命令退出码 3)", "cmd /c \"exit 3\"\nexit $LASTEXITCODE", ""},
		{"CRLF 换行 + 第 2 行出错", "Write-Output 'l1'\r\nGet-Item -LiteralPath reins-missing-xyz\r\nWrite-Output 'l3'", "l1\nl3"},
		{"Stop + 末尾:退出码 3 的原生命令", "$ErrorActionPreference = 'Stop'\ncmd /c \"exit 3\"", ""},
		{"函数里 exit 0", "function f { exit 0 }\nf\nWrite-Output 'not reached'", ""},
		{"末尾:原生命令退出码 0", "cmd /c \"exit 0\"", ""},
		{"末尾:原生命令失败后接 Out-Null", "cmd /c \"exit 3\" | Out-Null", ""},
		{"末尾:.NET 调用成功", "[Console]::WriteLine('x')", "x"},
		{"末尾:管道输出到 foreach", "1..2 | ForEach-Object { $_ }", "1\n2"},
		{"末尾:Set-StrictMode 之后失败的原生命令", "Set-StrictMode -Version Latest\ncmd /c \"exit 3\"", ""},
		{"末尾:Set-StrictMode 之后成功", "Set-StrictMode -Version Latest\nWrite-Output 'ok'", "ok"},
		{"先 Stop 再改回 Continue,最后失败的 cmdlet", "$ErrorActionPreference = 'Stop'\nWrite-Output 'a'\n$ErrorActionPreference = 'Continue'\nGet-Item -LiteralPath reins-missing-xyz", "a"},
		{"末尾:Write-Host", "Write-Host hi", "hi"},
		{"末尾:here-string 赋值(结束符顶格)", "$t = @'\nabc\n'@\nWrite-Output $t", "abc"},
		{"末尾:双引号 here-string 里有一行 '@", "$t = @\"\nline '@\n\"@\nWrite-Output $t", "line '@"},
		{"末尾行尾是反引号续行 + 空行", "Write-Output 'a' `\n", "a"},
		{"用户脚本里改写了包装脚本的同名变量(不碍事)", "$global:__reins_sb = 'mine'\nWrite-Output $global:__reins_sb", "mine"},
		{"exit 不带码", "exit", ""},
		{"同一行:失败的 cmdlet 后接成功输出", "Get-Item -LiteralPath reins-missing-xyz; Write-Output 'after'", "after"},
		{"末尾:throw 在函数里,函数外没有捕获", "function f { throw 'inner' }\nf", ""},
		{"末尾:exit 3 在函数里", "function f { exit 3 }\nf", ""},
		{"param 块", "param($a = 'default')\nWrite-Output \"a=$a\"", "a=default"},
		{"中文注释与中文输出", "# 注释\nWrite-Output '中文输出'", "中文输出"},
		{"用户脚本自己读 stdin(读到空)", "$x = [Console]::In.ReadToEnd()\nWrite-Output ('stdin=' + $x.Length)", "stdin=0"},
	}
	wantExit := map[string]int{
		"exit 5": 5, "末尾:exit $LASTEXITCODE(原生命令退出码 3)": 3, "末尾:exit 3 在函数里": 3,
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := runPowerShellTask(t, e, c.script)
			legacy := runLegacyTask(t, e, c.script)
			if r.ExitCode != legacy.ExitCode || r.Success != legacy.Success {
				t.Fatalf("退出码应与老方式一致: 新 %d 成功=%v / 老 %d 成功=%v", r.ExitCode, r.Success, legacy.ExitCode, legacy.Success)
			}
			if normOutput(r.Stdout) != normOutput(legacy.Stdout) {
				t.Fatalf("stdout 应与老方式一致:\n新: %q\n老: %q", r.Stdout, legacy.Stdout)
			}
			if want, ok := wantExit[c.name]; ok && r.ExitCode != want {
				t.Fatalf("退出码应为 %d,得到 %d", want, r.ExitCode)
			}
			if _, spelledOut := wantExit[c.name]; !spelledOut && r.ExitCode != 0 && r.ExitCode != 1 {
				t.Fatalf("没写明的退出码只该是 0 或 1,得到 %d", r.ExitCode)
			}
			if normOutput(r.Stdout) != c.wantOut {
				t.Fatalf("stdout 应为 %q,得到 %q", c.wantOut, r.Stdout)
			}
			if strings.Contains(r.Stderr, "#< CLIXML") {
				t.Fatalf("stderr 里不该有 CLIXML:\n%s", r.Stderr)
			}
		})
	}
}

// TestPowerShellTopLevelExitWordsKeepThePreviousExitCodes 顶层写了 return / break / continue 的脚本
// 让脚本块提前返回,包装脚本记不到最后一句的 $?——这类脚本走老方式,「失败后 return」照旧是 1。
func TestPowerShellTopLevelExitWordsKeepThePreviousExitCodes(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	cases := []struct {
		name, script string
		wantExit     int // -1:只和老方式对拍(没单独量过的写法)
		wantOut      string
		flagged      bool // 应不该被认出有让脚本块提前返回的语句(循环里的 break 不会让脚本块返回,不该)
	}{
		{"原生命令失败后顶层 return", "cmd /c \"exit 3\"\nreturn", 1, "", true},
		{"cmdlet 失败后顶层 return", "Get-Item -LiteralPath reins-missing-xyz\nreturn", 1, "", true},
		{"块里失败后 return,后面还有输出", "if ($true) { Write-Error 'reins-e'; return }\nWrite-Output 'after'", 1, "", true},
		{"成功后顶层 return", "Write-Output 'ok'\nreturn", 0, "ok", true},
		{"处理掉的错误后顶层 return", "try { Get-Item -LiteralPath reins-missing-xyz -ErrorAction Stop } catch { Write-Output 'handled' }\nreturn", 0, "handled", true},
		{"switch 的 case 里失败后 return", "switch ('a') {\n    'a' { Write-Error 'reins-e'; return }\n}\nWrite-Output 'after'", -1, "", true},
		{"循环里的 break 不让脚本块返回:走新方式,退出码照旧", "foreach ($i in 1..2) {\n    cmd /c \"exit 3\"\n    break\n}", -1, "", false},
		{"不带括号的 switch 的 case 里失败后 return", "$x = 'a'\nswitch $x {\n    'a' { Write-Error 'reins-e'; return }\n}\nWrite-Output 'after'", 1, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			legacy := runLegacyTask(t, e, c.script)
			if normOutput(legacy.Stdout) != c.wantOut {
				t.Fatalf("老方式下 stdout 应为 %q,得到 %q:对拍的基准变了", c.wantOut, legacy.Stdout)
			}
			if c.wantExit >= 0 && legacy.ExitCode != c.wantExit {
				t.Fatalf("老方式的退出码应为 %d,得到 %d:对拍的基准变了", c.wantExit, legacy.ExitCode)
			}
			if got := hasTopLevelExitWord(c.script); got != c.flagged {
				t.Fatalf("认不认得出「会让脚本块提前返回的语句」应为 %v,得到 %v:\n%s", c.flagged, got, c.script)
			}
			r := runPowerShellTask(t, e, c.script)
			if r.ExitCode != legacy.ExitCode || r.Success != legacy.Success {
				t.Fatalf("退出码应与老方式一致: 新 %d 成功=%v / 老 %d 成功=%v", r.ExitCode, r.Success, legacy.ExitCode, legacy.Success)
			}
			if normOutput(r.Stdout) != c.wantOut {
				t.Fatalf("stdout 应为 %q,得到 %q", c.wantOut, r.Stdout)
			}
		})
	}
}

// TestPowerShellFallsBackWhenTheWrapperIsUnsupported 包装脚本在目标机上用不了(受约束语言模式)时,
// 用户脚本一个字都没执行:按老方式再跑一遍,而且只跑一遍。本机是完整语言模式,把「期望的语言模式」
// 换掉来走这条分支;真机上受约束那一档没法在本机复现。
func TestPowerShellFallsBackWhenTheWrapperIsUnsupported(t *testing.T) {
	requireWindowsPowerShell(t)
	// 每执行一次脚本,往痕迹文件里追加一个词
	scriptWithProof := func(t *testing.T, tail string) (script, proof string) {
		t.Helper()
		proof = filepath.Join(t.TempDir(), "ran.txt")
		return "Add-Content -LiteralPath '" + proof + "' -Value 'ran'\n" + tail, proof
	}
	runs := func(t *testing.T, proof string) int {
		t.Helper()
		b, err := os.ReadFile(proof)
		if err != nil {
			return 0
		}
		return len(strings.Fields(string(b)))
	}
	fixedNonce := func() string { return "nonce-abc" }

	t.Run("包装脚本用不了:老方式接上,脚本恰好执行一次", func(t *testing.T) {
		e := NewPowerShell()
		e.languageMode = "ConstrainedLanguage"
		e.nonce = fixedNonce
		script, proof := scriptWithProof(t, "Write-Output 'ran the script'")
		r := runPowerShellTask(t, e, script)
		if !r.Success || normOutput(r.Stdout) != "ran the script" {
			t.Fatalf("脚本应经老方式执行成功: success=%v stdout=%q stderr=%q", r.Success, r.Stdout, r.Stderr)
		}
		if n := runs(t, proof); n != 1 {
			t.Fatalf("脚本应恰好执行一次,痕迹文件里有 %d 条", n)
		}
		// 老方式:5.1 把错误流序列化成 CLIXML、没报错也有一条进度记录——Agent 上解掉,交回去的还是纯文本
		if strings.Contains(r.Stderr, "CLIXML") || strings.TrimSpace(r.Stderr) != "" {
			t.Fatalf("老方式的 stderr 应在 Agent 上解成文本、没报错时为空,得到:\n%s", r.Stderr)
		}
	})
	notAgain := []struct{ name, tail string }{
		{"退出码 97 但没有标记", "exit 97"},
		{"标记对但一次性串不对", "Write-Output 'REINS_WRAPPER_UNSUPPORTED nonce-xyz'\nexit 97"},
		{"标记与一次性串都对但退出码不是 97", "Write-Output 'REINS_WRAPPER_UNSUPPORTED nonce-abc'\nexit 0"},
		{"标记后面还跟着别的输出", "Write-Output 'REINS_WRAPPER_UNSUPPORTED nonce-abc more'\nexit 97"},
	}
	for _, c := range notAgain {
		t.Run(c.name+":不重跑", func(t *testing.T) {
			e := NewPowerShell()
			e.nonce = fixedNonce
			script, proof := scriptWithProof(t, c.tail)
			runPowerShellTask(t, e, script)
			if n := runs(t, proof); n != 1 {
				t.Fatalf("脚本应只执行一次,痕迹文件里有 %d 条", n)
			}
		})
	}
}

// hasOutputLine s 里有没有恰好等于 want 的一行。
func hasOutputLine(s, want string) bool {
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimRight(line, "\r") == want {
			return true
		}
	}
	return false
}

// TestPowerShellStreamsStdout 新调用方式下 stdout 照旧分块外送(实时输出靠它),结果里的字节不变。
func TestPowerShellStreamsStdout(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	var mu sync.Mutex
	var chunks []string
	progress := func(step, message string, percent int) {
		mu.Lock()
		defer mu.Unlock()
		if step == proto.StepStdout {
			chunks = append(chunks, message)
		}
	}
	payload, err := jsonMarshal(proto.PowerShellTask{Command: "1..200 | ForEach-Object { Write-Output ('reins-chunk-' + $_) }"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r := e.Exec(ctx, payload, progress)
	mu.Lock()
	joined := strings.Join(chunks, "")
	mu.Unlock()
	for _, want := range []string{"reins-chunk-1", "reins-chunk-100", "reins-chunk-200"} {
		if !hasOutputLine(r.Stdout, want) || !hasOutputLine(joined, want) {
			t.Fatalf("结果与外送的块里都应有单独一行 %q:\n结果: %q\n块: %q", want, r.Stdout, joined)
		}
	}
	if joined != r.Stdout {
		t.Fatalf("外送的块拼起来应与结果里的 stdout 逐字节相同(长度 %d 对 %d)", len(joined), len(r.Stdout))
	}
}

// TestPowerShellTrailingBacktickWithoutNewline 脚本最后是一个反引号、后面没有换行:两种调用方式下都是
// 「不完整的字符串记号」、退出码 1、什么都不执行(新方式的语法预检是对着用户脚本自己做的,脚本末尾追加的
// 那句不在里面)。钉在这里:这个写法差一点就成了两种方式退出码不一样的地方。
// 另外,追加的那句和脚本之间要空一行——只隔一个换行的话,末尾是反引号续行的脚本在建脚本块那一步出错、
// 回落到老方式(退出码不变,只是走不到新方式)。
func TestPowerShellTrailingBacktickWithoutNewline(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	const script = "Write-Output 'a' `"
	legacy := runLegacyTask(t, e, script)
	if legacy.Success || legacy.ExitCode != 1 || normOutput(legacy.Stdout) != "" {
		t.Fatalf("老方式下末尾的反引号应是解析错误: success=%v exit=%d stdout=%q", legacy.Success, legacy.ExitCode, legacy.Stdout)
	}
	r := runPowerShellTask(t, e, script)
	if r.Success || r.ExitCode != 1 || normOutput(r.Stdout) != "" {
		t.Fatalf("新方式下也应退出码 1 且什么都不执行: success=%v exit=%d stdout=%q stderr:\n%s", r.Success, r.ExitCode, r.Stdout, r.Stderr)
	}
	if !strings.Contains(r.Stderr, "reins syntax error: line 1 col 20 [IncompleteString]") {
		t.Fatalf("新方式下应带行列号与 ErrorId,得到:\n%s", r.Stderr)
	}
}

// TestPowerShellErrorRaisedByTheInvocationItselfExitsOne 出错的不一定是脚本里的某一句——「调用脚本块」这一句
// 自己也会出语句级终止错误:报错、$? 变假、但不往外抛。实测到两种:顶层 param 带强制参数而没传值(非交互下
// 不提示,直接报错;下面这条)、脚本在调用时才编译而被 Defender 判成恶意内容(依赖环境,不进用例)。
// 脚本里追加的「最后一句失败就以 1 退出」这时轮不到执行,得靠包装脚本在点源之后再看一次 $?。
func TestPowerShellErrorRaisedByTheInvocationItselfExitsOne(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	proof := filepath.Join(t.TempDir(), "ran.txt")
	r := runPowerShellTask(t, e, "param([Parameter(Mandatory = $true)] $Name)\nAdd-Content -LiteralPath '"+proof+"' -Value 'ran'")
	if r.Success || r.ExitCode != 1 {
		t.Fatalf("调用这一句出的错也应以 1 退出: success=%v exit=%d stderr:\n%s", r.Success, r.ExitCode, r.Stderr)
	}
	if strings.TrimSpace(r.Stdout) != "" || r.Error != "exit exit status 1" {
		t.Fatalf("应是普通的执行失败: stdout=%q error=%q", r.Stdout, r.Error)
	}
	if b, err := os.ReadFile(proof); err == nil {
		t.Fatalf("没绑上参数时脚本不该执行,痕迹文件里却有 %q", b)
	}
}

// TestPowerShellTimeoutIsReported 新调用方式下超时照旧报成「超时或取消」。
func TestPowerShellTimeoutIsReported(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	payload, err := jsonMarshal(proto.PowerShellTask{Command: "Start-Sleep -Seconds 30"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	r := e.Exec(ctx, payload, nil)
	if r.Success || !strings.Contains(r.Error, "超时或取消") {
		t.Fatalf("超时应报「超时或取消」,得到 success=%v error=%q", r.Success, r.Error)
	}
}

// TestPowerShellRejectsEmptyCommand 载荷不对 / 命令为空:照旧拒绝,不拉进程。
func TestPowerShellRejectsEmptyCommand(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows")
	}
	e := NewPowerShell()
	if r := e.Exec(context.Background(), []byte(`{"command":""}`), nil); r.Success || !strings.Contains(r.Error, "不能为空") {
		t.Fatalf("空命令应被拒绝,得到 %+v", r)
	}
	if r := e.Exec(context.Background(), []byte(`{not json`), nil); r.Success {
		t.Fatalf("坏载荷应被拒绝,得到 %+v", r)
	}
}

// TestPowerShellLeadingBOMIsIgnored 脚本开头的 UTF-8 BOM 不算内容。实测(2026-12-23)带 BOM 时 5.1 报
// 「'Write-Output' 不是命令名」——一个看不见的字符,照着报错改不出来。两种调用方式都剥掉开头的;只有 BOM
// 的命令算空。BOM 在脚中间不是「开头」,照旧是内容(照旧报错)。
func TestPowerShellLeadingBOMIsIgnored(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	cases := []struct {
		name, script, wantOut string
		wantOK                bool
	}{
		{"stdin 方式", "\xEF\xBB\xBFWrite-Output bom-ok", "bom-ok", true},
		{"老方式(顶层 return)", "\xEF\xBB\xBFWrite-Output 'before'\nreturn\nWrite-Output 'after'", "before", true},
		{"BOM 在脚中间不算开头、照旧是内容", "Write-Output 'a'\n\xEF\xBB\xBFWrite-Output 'b'", "a", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := runPowerShellTask(t, e, c.script)
			if r.Success != c.wantOK || normOutput(r.Stdout) != c.wantOut {
				t.Fatalf("应成功=%v 且 stdout 为 %q,得到 success=%v exit=%d stdout=%q stderr:\n%s", c.wantOK, c.wantOut, r.Success, r.ExitCode, r.Stdout, r.Stderr)
			}
		})
	}
	if r := e.Exec(context.Background(), []byte("{\"command\":\"\xEF\xBB\xBF\"}"), nil); r.Success || !strings.Contains(r.Error, "不能为空") {
		t.Fatalf("只有 BOM 的命令应按空命令拒绝,得到 %+v", r)
	}
}

// TestPowerShellWrapperVariablesStayOutOfTheScriptScope 包装脚本自己的变量尽量不留在用户脚本能列出来的范围里:
// 用户脚本运行期间列变量,只多出一个 $global:__reins_sb(脚本块自己,躲不掉);本地作用域里一个都没有。
// (探针实测:改前列出 6 个 __reins_*;Get-Variable 不带 -Scope 会连父作用域的变量一起列。)
func TestPowerShellWrapperVariablesStayOutOfTheScriptScope(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	r := runPowerShellTask(t, e, "$mine = 1\n$listed = @(Get-Variable | Where-Object { $_.Name -like '*reins*' } | ForEach-Object { $_.Name })\n"+
		"$local = @(Get-Variable -Scope Local | Where-Object { $_.Name -like '*reins*' } | ForEach-Object { $_.Name })\n"+
		"Write-Output ('visible=' + ($listed -join ','))\nWrite-Output ('local=' + ($local -join ','))\nWrite-Output ('mine=' + $mine)")
	if !r.Success {
		t.Fatalf("应成功,得到 exit=%d stderr:\n%s", r.ExitCode, r.Stderr)
	}
	if want := "visible=__reins_sb\nlocal=\nmine=1"; normOutput(r.Stdout) != want {
		t.Fatalf("用户脚本运行期间列变量应为 %q,得到 %q", want, r.Stdout)
	}
}

// TestPowerShellDialectFacts 给模型看的速查表(docs/powershell-notes.md)里那几条,钉在真实执行器上:
// 表里的说法要是变了,这里先红。
func TestPowerShellDialectFacts(t *testing.T) {
	requireWindowsPowerShell(t)
	e := NewPowerShell()
	cases := []struct{ name, script, want string }{
		{"目标机是 Windows PowerShell 5.1", "$PSVersionTable.PSVersion.Major", "5"},
		{"比较运算不分大小写", "Write-Output ('ABC' -eq 'abc')", "True"},
		{"字符串方法分大小写", "Write-Output ('ABC'.Contains('abc'))", "False"},
		{"哈希表的键不分大小写", "Write-Output (@{ a = 1 }['A'])", "1"},
		{"对集合用 -eq 是筛选,返回元素本身", "Write-Output (@(80, 443) -eq 80)", "80"},
		{"空集合 -eq 什么都筛不出来,当条件是假", "Write-Output ([bool](@() -eq 'x'))", "False"},
		{"非空字符串都是真", "Write-Output ([bool]'false')", "True"},
		{"字符串加数字是拼接", "Write-Output ('5' + 3)", "53"},
		{"字符串减数字是算术", "Write-Output ('5' - 3)", "2"},
		{"-replace 是正则、不分大小写、全替换", "Write-Output ('a-b-A-B' -replace 'b', 'X')", "a-X-A-X"},
		{".Replace() 是字面量、分大小写", "Write-Output ('a-b-A-B'.Replace('b', 'X'))", "a-X-A-B"},
		{"curl 是 Invoke-WebRequest 的别名", "Write-Output ((Get-Command curl).Definition)", "Invoke-WebRequest"},
		{"原生命令的退出码在 $LASTEXITCODE 里", "cmd /c \"exit 3\"\nWrite-Output $LASTEXITCODE", "3"},
		{"ErrorActionPreference=Stop 管不到原生命令的退出码", "$ErrorActionPreference = 'Stop'\ncmd /c \"exit 3\"\nWrite-Output 'still here'", "still here"},
		{"-replace 的正则元字符", "Write-Output ('a.b' -replace '.', 'X')", "XXX"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := runPowerShellTask(t, e, c.script)
			if normOutput(r.Stdout) != c.want {
				t.Fatalf("stdout 应为 %q,得到 %q(stderr=%s)", c.want, r.Stdout, r.Stderr)
			}
		})
	}
	t.Run("写错的命令:退出码 0,但 stderr 里有报错", func(t *testing.T) {
		r := runPowerShellTask(t, e, "export REINS_PROBE=1\nWrite-Output 'after'")
		if !r.Success || normOutput(r.Stdout) != "after" {
			t.Fatalf("非终止错误不打断脚本也不改退出码: success=%v stdout=%q", r.Success, r.Stdout)
		}
		if !strings.Contains(r.Stderr, "export") {
			t.Fatalf("stderr 里应有这条报错,得到:\n%s", r.Stderr)
		}
	})
	t.Run("路径里的方括号:要 -LiteralPath", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "a[1].txt")
		if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		r := runPowerShellTask(t, e, "Write-Output (Test-Path -Path '"+file+"')\nWrite-Output (Test-Path -LiteralPath '"+file+"')")
		if normOutput(r.Stdout) != "False\nTrue" {
			t.Fatalf("-Path 把方括号当通配符、-LiteralPath 不当:得到 %q (stderr=%s)", r.Stdout, r.Stderr)
		}
	})
}

// --- 纯函数(任何平台都跑) ---

// TestWrapperNonceIsFreshPerCall 「包装脚本不支持」标记里的一次性串每次都不一样。Agent 靠「退出码 + 标记」
// 决定按老方式把脚本再跑一遍:一次性串要是固定的话,用户脚本照着打印同一句话再退出 97,就会被执行两遍。
func TestWrapperNonceIsFreshPerCall(t *testing.T) {
	next := NewPowerShell().nonceFunc()
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		n := next()
		if len(n) < 12 {
			t.Fatalf("第 %d 次得到 %q:太短,容易撞", i, n)
		}
		if seen[n] {
			t.Fatalf("第 %d 次重复出现 %q", i, n)
		}
		seen[n] = true
	}
}

// TestHasTopLevelExitWord 识别「会让脚本块提前返回」的语句。拿不准的往「有」偏:多走一次老方式没有损失。
func TestHasTopLevelExitWord(t *testing.T) {
	yes := []struct{ name, script string }{
		{"顶层 return", "Write-Output 'x'\nreturn"},
		{"顶层 return(大写)", "RETURN"},
		{"if 后面没有大括号", "if ($x) return"},
		{"顶层 if 块里", "if ($true) { return }"},
		{"顶层 foreach 里 return", "foreach ($i in 1..3) {\n    if ($i -eq 2) { return }\n}"},
		{"顶层 try / catch / finally 里", "try { return } catch { return } finally { return }"},
		{"顶层 trap 里", "trap { return }"},
		{"顶层 do-while 里 return", "do { return } while ($true)"},
		{"顶层 while 里 return", "while ($true) { return }"},
		{"顶层 switch 的 case 里(字符串条件)", "switch ($x) {\n    'a' { return }\n}"},
		{"顶层 switch 的 case 里(default)", "switch ($x) {\n    default { return }\n}"},
		{"顶层 switch 的 case 里(变量条件)", "switch ($x) {\n    $true { return }\n}"},
		{"顶层 switch 的 case 里(裸词条件)", "switch ($x) {\n    start { return }\n}"},
		{"顶层 switch 带选项", "switch -Regex -CaseSensitive ($x) {\n    'a' { return }\n}"},
		{"顶层 switch 不带括号(条件是变量)", "switch $x {\n    'a' { Write-Error 'reins-e'; return }\n}"},
		{"顶层 switch 带选项、不带括号", "switch -Regex $x {\n    'a' { return }\n}"},
		{"顶层 switch 的 case 里,case 体里再套 if", "switch ($x) {\n    'a' { if ($true) { return } }\n}"},
		{"顶层 process / begin / end 块里", "begin { return }\nprocess { return }\nend { return }"},
		{"顶层 else 块里", "if ($false) { } else { return }"},
		{"顶层 catch [类型] 里", "try { } catch [Exception] { return }"},
		{"不在循环里的顶层 break", "Write-Output 'x'\nbreak"},
		{"不在循环里的顶层 continue", "Write-Output 'x'\ncontinue"},
		{"if 块里不在循环的 break", "if ($true) { break }"},
		{"循环里的 break 不算,循环外 else 块里的 break 算", "if ($true) { foreach ($i in 1..2) { break } } else { break }"},
		{"脚本块字面量在脚本最前面(拿不准,按有算)", "{ return } | ForEach-Object { & $_ }"},
		{"命令名后面跟脚本块、写在括号实参之后(拿不准,按有算)", "Invoke-Command (1) { return }"},
		{"函数带参数括号(拿不准,按有算)", "function f ($a) { return }"},
		{"-Return 这样的参数名(拿不准,按有算)", "Do-Thing -Return 1"},
		{"裸词 return(拿不准,按有算)", "Write-Output return"},
		{"$ {名字} 里的不算大括号,后面的 return 还是顶层", "$x = ${a}\nreturn"},
		{"嵌套块注释后面的 return", "<# <# 注释里的 { #> return #>\nreturn"},
		{"带反引号续行的 return", "Write-Output 'a' `\nreturn"},
		{"函数定义的右大括号之后又出现 return", "function f { return }\nf\nreturn"},
		{"@ 后面跟着引号但同一行还有内容(不是 here-string),下一行的 return 还是顶层", "Write-Output @'x'\nreturn"},
		{"裸词 switch 之后的 if 块里的 break 还是顶层", "Write-Output switch\nif ($true) { break }"},
	}
	for _, c := range yes {
		if !hasTopLevelExitWord(c.script) {
			t.Errorf("%s: 应认出会让脚本块提前返回的语句:\n%s", c.name, c.script)
		}
	}
	no := []struct{ name, script string }{
		{"没有", "Write-Output 'x'\nGet-Date"},
		{"注释里", "# return\nWrite-Output 'x'"},
		{"块注释里", "<# return\nbreak #>"},
		{"单引号字符串里", "Write-Output 'return break continue'"},
		{"双引号字符串里", "Write-Output \"return $x\""},
		{"双引号字符串的 $(...) 里嵌着带引号的代码", "Write-Output \"$($x -replace 'a', \"return\")\""},
		{"双引号字符串里反引号转义的引号", "Write-Output \"say `\"return`\"\""},
		{"here-string 里", "$t = @'\nreturn\nbreak\n'@\nWrite-Output $t"},
		{"here-string 里有单引号", "$t = @'\nit's fine\nreturn\n'@\nWrite-Output $t"},
		{"双引号 here-string 里有 '@", "$t = @\"\nline '@\nreturn\n\"@\nWrite-Output $t"},
		{"双引号 here-string 里顶格的一行 '@", "$t = @\"\n'@\nreturn\n\"@\nWrite-Output $t"},
		{"函数体里", "function f {\n    return 1\n}\nf"},
		{"函数体里 if 块的 return", "function f {\n    if ($true) { return }\n}\nf"},
		{"filter 体里", "filter f { return $_ }\n1..2 | f"},
		{"类体里", "class C {\n    [void]M() { return }\n}"},
		{"赋值给变量的脚本块里", "$f = {\n    return 1\n}\n& $f"},
		{"管道给 cmdlet 的脚本块里", "1..3 | ForEach-Object { return $_ }"},
		{"脚本块当实参(-Filter)", "Get-Thing -Filter { return $true }"},
		{"脚本块当实参(-Process)", "1..2 | ForEach-Object -Process { return $_ }"},
		{"脚本块当实参(-Begin / -End)", "1..2 | ForEach-Object -Begin { return } -End { return }"},
		{"哈希表值里的脚本块", "$h = @{\n    run = { return 1 }\n}\n& $h.run"},
		{"数组字面量里的脚本块", "$a = @({ return }, { return })"},
		{"ValidateScript 里", "param([ValidateScript({ return $true })]$x)"},
		{"点源调用的脚本块里", ". { return }"},
		{"& 调用的脚本块里", "& { return }"},
		{"管道后面直接跟脚本块", "1..2 | { process { return } }"},
		{"顶层循环里的 break", "foreach ($i in 1..3) {\n    break\n}"},
		{"顶层循环里的 continue", "foreach ($i in 1..3) {\n    continue\n}"},
		{"顶层循环里的 if 块里的 break", "foreach ($i in 1..3) {\n    if ($i -eq 2) { break }\n}"},
		{"顶层循环里的 try 块里的 break", "foreach ($i in 1..3) {\n    try { break } catch { }\n}"},
		{"顶层 while / for / do 里的 break", "while ($true) { break }\nfor (;;) { break }\ndo { break } until ($true)"},
		{"循环里的脚本块里的 return", "foreach ($i in 1..3) { & { return } }"},
		{"循环里的脚本块字面量里再嵌 if 的 return", "1..3 | ForEach-Object { if ($_ -eq 1) { return } }"},
		{"顶层循环结束之后没有退出语句", "foreach ($i in 1..3) {\n    Write-Output $i\n}\nWrite-Output 'done'"},
		{"循环结束后函数里的 return", "foreach ($i in 1..3) { break }\nfunction f { return }"},
		{"循环体里定义了函数,后面还有 break", "foreach ($i in 1..3) {\n    function f { return }\n    break\n}"},
		{"函数里的循环里的 break,函数外没有", "function f {\n    foreach ($i in 1..2) { break }\n}\nf"},
		{"成员访问 $x.return", "$x = [pscustomobject]@{ return = 1 }\nWrite-Output $x.return"},
		{"静态成员访问 [T]::return", "Write-Output ([datetime]::return)"},
		{"变量名 $return / $break", "Write-Output $return $break $continue"},
		{"switch 的 case 体里的 break", "switch ($x) {\n    'a' { break }\n}"},
		{"switch 的 case 体里的 continue", "switch ($x) {\n    'a' { continue }\n}"},
		{"不带括号的 switch 的 case 体里的 break", "switch $x {\n    'a' { break }\n}"},
		{"带选项、不带括号的 switch 的 case 体里的 break", "switch -Regex $x {\n    'a' { break }\n}"},
		{"email 一样的写法不是 here-string", "Write-Output user@example.com"},
		{"@ 后面跟着引号但同一行还有内容(不是 here-string)", "Write-Output @'x'"},
		{"workflow 的活动里", "workflow w {\n    sequence { return }\n}"},
	}
	for _, c := range no {
		if hasTopLevelExitWord(c.script) {
			t.Errorf("%s: 不该当成会让脚本块提前返回的语句:\n%s", c.name, c.script)
		}
	}
}

// TestSyntaxHint 提示按 ErrorId 配;消息里的记号只找原样的 ASCII(引号随系统语言变)。
func TestSyntaxHint(t *testing.T) {
	cases := []struct{ errorID, message, want string }{
		{"InvalidEndOfLine", "标记“&&”不是此版本中的有效语句分隔符。", "&&"},
		{"InvalidEndOfLine", "The token '||' is not a valid statement separator in this version.", "||"},
		{"InvalidEndOfLine", "别的记号", ""},
		{"UnexpectedToken", "表达式或语句中包含意外的标记“??”。", "??"},
		{"UnexpectedToken", "表达式或语句中包含意外的标记\"?\"。", "三元"},
		{"UnexpectedToken", "Unexpected token 'return' in expression or statement.", ""},
		{"InvalidVariableReferenceWithDrive", "变量引用无效。", "${"},
		{"WhitespaceBeforeHereStringFooter", "不允许在字符串终止符前面使用空格。", "顶格"},
		{"TerminatorExpectedAtEndOfString", "字符串缺少终止符: \"。", "反引号"},
		{"MissingEndCurlyBrace", "语句块或类型定义中缺少右“}”。", "配对"},
		{"RedirectionNotSupported", "The '<' operator is reserved for future use.", "Get-Content"},
		{"SomeOtherErrorId", "随便什么", ""},
	}
	for _, c := range cases {
		got := syntaxHint(c.errorID, c.message)
		if (got == "") != (c.want == "") {
			t.Errorf("syntaxHint(%q, %q) = %q, 期望%s提示", c.errorID, c.message, got, map[bool]string{true: "有", false: "没有"}[c.want != ""])
		}
		if c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("syntaxHint(%q, %q) = %q, 应含 %q", c.errorID, c.message, got, c.want)
		}
	}
}

// TestAddSyntaxHints 提示行紧跟在对应的那条语法错误后面;没有提示的不补;别的行原样;末尾有没有换行不变。
func TestAddSyntaxHints(t *testing.T) {
	const line = "reins syntax error: line 2 col 18 [InvalidEndOfLine] 标记“&&”不是此版本中的有效语句分隔符。\n"
	cases := []struct{ name, in, want string }{
		{"没有语法错误行,原样", "Get-Item : 找不到路径\n", "Get-Item : 找不到路径\n"},
		{"一条错误一条提示", line, line + "reins hint: 目标机是 Windows PowerShell 5.1,不支持 && 与 ||"},
		{"没有配提示的错误不补行", "reins syntax error: line 1 col 5 [SomeId] x\n", "reins syntax error: line 1 col 5 [SomeId] x\n"},
		{"两条错误各自跟提示", "reins syntax error: line 3 col 24 [UnexpectedToken] ?\nreins syntax error: line 3 col 23 [MissingEndParenthesisInExpression] )\n",
			"reins syntax error: line 3 col 24 [UnexpectedToken] ?\nreins hint: "},
		{"像那一行但不是开头的行不动", "x reins syntax error: line 1 col 1 [InvalidEndOfLine] &&\n", "x reins syntax error: line 1 col 1 [InvalidEndOfLine] &&\n"},
		{"末尾没有换行的:补出来的提示行也不断", "reins syntax error: line 1 col 1 [MissingEndCurlyBrace] }", "\nreins hint: "},
	}
	for _, c := range cases {
		got := addSyntaxHints(c.in)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s:\n got=%q\nwant 含=%q", c.name, got, c.want)
		}
		if strings.HasSuffix(c.in, "\n") != strings.HasSuffix(got, "\n") {
			t.Errorf("%s: 末尾有没有换行变了: in=%q got=%q", c.name, c.in, got)
		}
	}
	if got := addSyntaxHints(line + "reins syntax error: line 1 col 1 [SomeId] x\n"); strings.Count(got, "reins hint: ") != 1 {
		t.Errorf("只该补一条提示,得到 %q", got)
	}
	// 不在行首的不算包装脚本报的(哪怕后面那一截长得一模一样)
	for _, in := range []string{
		"x reins syntax error: line 1 col 1 [InvalidEndOfLine] &&\n",
		"    reins syntax error: line 2 col 18 [UnexpectedToken] ??\n",
	} {
		if got := addSyntaxHints(in); got != in {
			t.Errorf("不在行首的不该补提示: in=%q got=%q", in, got)
		}
	}
}
