// Package executors — PowerShell 执行器。
//
// 两种调用方式,退出码是同一个口径(同一批脚本逐条对拍,见 powershell_feedback_test.go):
//
//   - stdin 方式(默认):命令行上只放一段固定的包装脚本(-Command),用户脚本走 stdin(UTF-8)。
//     此前是「UTF-8 前缀 + 用户脚本」整体 -EncodedCommand,调用方——尤其是照着报错改命令的模型——
//     拿不到实话:
//     · Windows PowerShell 5.1 在 -EncodedCommand 下把错误流序列化成 CLIXML;没报错时 stderr 里
//     也有一条「正在准备首次使用模块」的进度记录;
//     · 报错位置的行号、列号算的是整段命令(含前缀),回显出来的那一行是前缀;
//     · 语法错误只有一句消息,没有行列号;
//     · 命令行有长度上限,脚本超过约 1.2 万字符进程就起不来;脚本全文(含口令)在进程命令行里看得到。
//     包装脚本做的事:设输出编码、关进度条、读 stdin、用目标机自己的解析器先过一遍语法(有错就带着
//     行列号退出,不执行)、再按文本建脚本块点源执行——报错位置相对用户脚本。脚本末尾追加一行把最后
//     一句的 $? 记下来:exit N 照旧,最后一句失败 → 1,与此前一致。
//   - 老方式:受约束语言模式的机器上(读 stdin 用的 .NET 调用会被策略拦掉),以及脚本在顶层写了
//     return / break / continue 的(这几句让脚本块提前返回,末尾那一行来不及记 $?,「失败后 return」
//     会从 1 变成 0)——照此前的方式执行,stderr 在 Agent 上解掉 CLIXML。
package executors

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/V-T-V/reins/internal/clixml"
	"github.com/V-T-V/reins/proto"
)

// PowerShellExecutor 执行内联 PowerShell 命令。
type PowerShellExecutor struct {
	// extraEnv 追加给子进程的环境变量(测试用)。
	extraEnv []string
	// languageMode 期望目标机处于的语言模式;不是这个模式就当包装脚本不支持、改走老方式。
	// 默认 FullLanguage;测试里换成别的值来走那条回落分支。
	languageMode string
	// nonce 「包装脚本不支持」标记里的一次性串;默认每次随机,测试里换成固定值。
	nonce func() string
}

func NewPowerShell() *PowerShellExecutor { return &PowerShellExecutor{} }

func (e *PowerShellExecutor) Type() string { return proto.TaskPowerShell }

func (e *PowerShellExecutor) Exec(ctx context.Context, payload []byte, progress ProgressFunc) proto.TaskResult {
	if runtime.GOOS != "windows" {
		return fail("", "powershell 仅在 Windows 上可用")
	}
	var task proto.PowerShellTask
	if err := decode(payload, &task); err != nil {
		return fail("", err.Error())
	}
	// 开头的 UTF-8 BOM 不算内容:5.1 不认它,会报「'<BOM>Write-Output' 不是命令名」——一个看不见的字符,
	// 调用方照着报错改不出来(实测 2026-12-23)。只有 BOM 的命令按空命令处理。
	command := strings.TrimPrefix(task.Command, "\xEF\xBB\xBF")
	if command == "" {
		return fail("", "command 不能为空")
	}

	policy := task.ExecutionPolicy
	if policy == "" {
		policy = "Bypass"
	}
	// 采集封顶(2026-12-27 第五轮第四十一批):进程打印多少,结果里的 stdout / stderr 各最多留 maxCaptureBytes,
	// 截断了在末尾说明、在字段里记完整长度——整帧超过 Relay 读上限的结果会让 Relay 断开这条 Agent 连接。
	drops := captureDrops{}
	stdout, stderr, err := e.execInline(ctx, policy, command, progress, &drops)
	result := exitResult(ctx, stdout, stderr, err)
	applyTruncation(&result, drops)
	return result
}

// execInline 选调用方式并执行;交回去的 stderr 一律是纯文本。drops 记采集时丢掉了多少字节(nil = 不记)。
func (e *PowerShellExecutor) execInline(ctx context.Context, policy, command string, progress ProgressFunc, drops *captureDrops) (stdout, stderr string, err error) {
	if hasTopLevelExitWord(command) {
		return e.execLegacyDropping(ctx, policy, command, progress, drops)
	}
	nonce := e.nonceFunc()()
	stdout, stderr, err = e.run(ctx, e.stdinCommand(ctx, policy, nonce), command, progress, drops)
	if wrapperUnsupported(stdout, err, nonce) {
		// 包装脚本没跑起来(受约束语言模式):用户脚本一个字都没执行,按老方式再来一遍。
		// 上一次的 stdout 只有那个标记,不算截断。
		if drops != nil {
			*drops = captureDrops{}
		}
		return e.execLegacyDropping(ctx, policy, command, progress, drops)
	}
	return stdout, addSyntaxHints(stderr), err
}

// execLegacy 此前的调用方式:「UTF-8 前缀 + 用户脚本」整体 -EncodedCommand。stderr 上的 CLIXML 在这里解掉
// (没报错时 5.1 也会写一条进度记录,解码时一并丢掉)。
func (e *PowerShellExecutor) execLegacy(ctx context.Context, policy, command string, progress ProgressFunc) (stdout, stderr string, err error) {
	return e.execLegacyDropping(ctx, policy, command, progress, nil)
}

func (e *PowerShellExecutor) execLegacyDropping(ctx context.Context, policy, command string, progress ProgressFunc, drops *captureDrops) (stdout, stderr string, err error) {
	fullCmd := psOutputEncodingPrefix + command
	encoded := encodePowerShellCommand(fullCmd)
	cmd := exec.CommandContext(ctx, "powershell", psCommonArgs(policy, "-EncodedCommand", encoded)...)
	stdout, stderr, err = e.run(ctx, cmd, "", progress, drops)
	return stdout, clixml.Filter(stderr), err
}

// run 起进程、接好三条流、放进 Job 对象跑完。stdin 非空时经管道送进去;stdout 接旁路(收到的字节
// 分块经 progress 外送,结果里的字节不变——只是超过 maxCaptureBytes 的部分不留在结果里,见 capped.go)。
func (e *PowerShellExecutor) run(ctx context.Context, cmd *exec.Cmd, stdin string, progress ProgressFunc, drops *captureDrops) (stdout, stderr string, err error) {
	setProcAttr(cmd) // P1-A1:进程组,防孙进程孤儿
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	if len(e.extraEnv) > 0 {
		cmd.Env = append(os.Environ(), e.extraEnv...)
	}
	var out bytes.Buffer
	errb := newCappedBuffer(maxCaptureBytes)
	tee := newStdoutTeeKeeping(&out, progress, maxCaptureBytes)
	defer tee.Close() // 残片送完之后才把结果交回去
	cmd.Stdout = tee
	cmd.Stderr = errb

	err = runManaged(ctx, cmd)
	if drops != nil {
		drops.stdout, drops.stderr = tee.Dropped(), errb.Dropped()
	}
	return out.String(), errb.String(), err
}

func psCommonArgs(policy, mode string, value string) []string {
	return []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", policy, mode, value}
}

// execExitCode 进程的退出码;没起来 / 被信号杀掉等拿不到退出码时返回 -1。
func execExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func (e *PowerShellExecutor) nonceFunc() func() string {
	if e.nonce != nil {
		return e.nonce
	}
	return psWrapperNonce
}

// psWrapperNonce 每次调用都不一样的一次性串。标记里带上它:用户脚本跑过之后才可能打印东西,
// Agent 靠「退出码 + 标记」认出「包装脚本没跑起来」——带上一次性串,脚本自己打印同样的话也冒充不了,
// 不会被执行两遍。
func psWrapperNonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// encodePowerShellCommand 把命令文本编码为 PowerShell -EncodedCommand 格式
// (UTF16LE + Base64)。
func encodePowerShellCommand(s string) string {
	// string → []rune → []uint16(UTF16LE)
	runes := []rune(s)
	u16 := utf16.Encode(runes)
	// []uint16 → []byte(little-endian)
	b := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// decode 反序列化 JSON 载荷的辅助。
func decode(payload []byte, v any) error {
	return jsonUnmarshal(payload, v)
}
