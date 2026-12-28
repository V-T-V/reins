package executors

// stdin 方式的包装脚本。整段只有 ASCII:它经命令行传给 powershell.exe(-Command),不碰编码问题;
// 用户脚本走 stdin(UTF-8 字节),由包装脚本按 UTF-8 解开。
//
// 各段按顺序拼成一段单行程序。包装脚本自己的变量都带 __reins 前缀、放在全局作用域里($global:);用户脚本在
// 一个子作用域里跑(见 psWrapperRun 的 & { … }),包装脚本用完的变量在它开跑之前删掉。
// (实测 2026-12-23:Get-Variable 不带 -Scope 会连父作用域的变量一起列,所以只挪作用域藏不住它们。)

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
)

const (
	// psOutputEncodingPrefix 强制 UTF-8 输出:不设的话中文系统的 PowerShell(5.1 与 7 都是)按 OEM
	// 代码页(GBK)输出,Agent 收到的就是乱码。包在 try/catch 里:无 attached console 的子进程里
	// [Console]::OutputEncoding 可能抛异常。
	psOutputEncodingPrefix = "try { [Console]::OutputEncoding=[Text.Encoding]::UTF8; $OutputEncoding=[Text.Encoding]::UTF8 } catch {}; "

	// psWrapperRead 把 stdin 上的脚本读成文本。
	psWrapperRead = "$global:__reins_mem = New-Object IO.MemoryStream; [Console]::OpenStandardInput().CopyTo($global:__reins_mem); $global:__reins_src = [Text.Encoding]::UTF8.GetString($global:__reins_mem.ToArray()); "

	// psWrapperParse 用目标机自己的解析器过一遍语法:有错就一行一条报到 stderr(行列号、与语言无关的
	// ErrorId、原始消息),然后 exit 1——PowerShell 本来也是整段解析通过才执行,这里只是把行列号补上。
	psWrapperParse = "$global:__reins_tokens = $null; $global:__reins_errors = $null; " +
		"[System.Management.Automation.Language.Parser]::ParseInput($global:__reins_src, [ref]$global:__reins_tokens, [ref]$global:__reins_errors) | Out-Null; " +
		"if ($global:__reins_errors.Count) { foreach ($__reins_err in $global:__reins_errors) { " +
		"[Console]::Error.WriteLine(('" + psSyntaxErrorPrefix + "line {0} col {1} [{2}] {3}' -f $__reins_err.Extent.StartLineNumber, $__reins_err.Extent.StartColumnNumber, $__reins_err.ErrorId, ($__reins_err.Message -replace '[\\r\\n]+', ' '))) }; " +
		"[Console]::Error.WriteLine('reins syntax errors: ' + $global:__reins_errors.Count + ' (nothing was executed)'); exit 1 }; "

	// psWrapperCreate 按文本建脚本块。脚本末尾空一行再追加一句:最后一句失败就以 1 退出。
	// 包装脚本自己看不到用户脚本最后一句的 $?——点源调用这条语句的 $? 只反映「调用有没有出终止性
	// 错误」,非终止错误(末句是退出码非 0 的原生命令、Write-Error、失败的 cmdlet)一律算成功;所以这句
	// 追加在用户脚本的文本里,在脚本块内部读 $?。空一行:脚本最后一行以反引号续行结尾时,追加的这句会
	// 被接成它的参数。
	psWrapperCreate = "$global:__reins_sb = [scriptblock]::Create($global:__reins_src + [char]10 + [char]10 + 'if (-not $?) { exit 1 }') "

	// psWrapperRun 在一个子作用域里点源执行(点源与直接当顶层代码跑是同一种语义)。点源这一句自己也可能
	// 出「语句级终止错误」——脚本在调用时才编译,编译不过就是这种:报错、$? 变假、但不往外抛,后面的语句
	// 照常执行(实测:Defender 把脚本当恶意内容拦下时就是这样,退出码会是 0)——所以点源之后还要按 $? 退出。
	// 脚本里自己 throw 出来的不用管:那会终止脚本块,PowerShell 对没接住的终止性错误自己以 1 退出。
	// 套一层 & { … }、并先把用完的变量删掉:用户脚本运行期间,列变量时只多出一个 $global:__reins_sb
	// (脚本块自己)——Get-Variable 不带 -Scope 会连父作用域的变量一起列,光挪到全局作用域是藏不住的(实测:不删是 6 个)。
	psWrapperRun = "Remove-Variable -Name __reins_mem,__reins_src,__reins_tokens,__reins_errors -Scope Global -ErrorAction SilentlyContinue; " +
		"& { . $global:__reins_sb; if (-not $?) { exit 1 } }"

	// psWrapperUnsupportedMarker / psWrapperUnsupportedExit 包装脚本没法用(受约束语言模式:.NET 调用被
	// 策略拦掉,读不了 stdin)时的标记。此时用户脚本一个字都没执行,Agent 认出「退出码 + 带一次性串的
	// 标记」后改走老方式。
	psWrapperUnsupportedMarker = "REINS_WRAPPER_UNSUPPORTED"
	psWrapperUnsupportedExit   = 97
)

// stdinCommand 新方式的进程:命令行上只有包装脚本。
func (e *PowerShellExecutor) stdinCommand(ctx context.Context, policy, nonce string) *exec.Cmd {
	mode := e.languageMode
	if mode == "" {
		mode = "FullLanguage"
	}
	wrapper := psOutputEncodingPrefix +
		"try { " +
		// 先看语言模式,再看 .NET 调用会不会被拦:两道里任何一道过不去都说明这台机器上包装脚本用不了
		"if ($ExecutionContext.SessionState.LanguageMode -ne '" + mode + "') { throw 'language mode' }; " +
		psWrapperRead + psWrapperParse + psWrapperCreate +
		"} catch { Write-Output '" + psWrapperUnsupportedMarker + " " + nonce + "'; exit " +
		strconv.Itoa(psWrapperUnsupportedExit) + " }; " +
		psWrapperRun
	return exec.CommandContext(ctx, "powershell", psCommonArgs(policy, "-Command", wrapper)...)
}

// wrapperUnsupported 进程的结果是不是「包装脚本没跑起来」。
func wrapperUnsupported(stdout string, err error, nonce string) bool {
	return execExitCode(err) == psWrapperUnsupportedExit &&
		strings.TrimSpace(stdout) == psWrapperUnsupportedMarker+" "+nonce
}
