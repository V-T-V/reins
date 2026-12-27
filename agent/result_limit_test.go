package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/V-T-V/reins/executors"
	"github.com/V-T-V/reins/proto"
)

// 第五轮第四十一批:结果帧的最后一道大小闸。
//
// 真机上量到(修前 = 578b338):一条 stdout 约 40 MiB 的命令,结果帧超过 Relay 的 32 MiB 读上限,Relay 断开这条
// Agent 连接——结果丢了、任务卡在 acknowledged,5 分钟后被重投,Agent 把幂等缓存里那份超大结果再发一次、又断,
// 直到投递次数用完。执行器先把 stdout / stderr 各封顶在 8 MiB;fitResult 是发送前的最后一道:序列化之后仍放不下的
// (转义膨胀、截图 / 文件这类结构化 data)按顺序让地方。用到新标识符,只能在修后编译。

const b41MiB = 1 << 20

// b41FrameSize 结果序列化后的长度(与 fitResult 同一口径)。
func b41FrameSize(t *testing.T, r proto.TaskResult) int {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("序列化: %v", err)
	}
	return len(b) + resultFrameOverhead
}

func TestFitResultLeavesSmallResultsAlone(t *testing.T) {
	r := proto.TaskResult{TaskID: "t1", Success: true, ExitCode: 0, Stdout: strings.Repeat("x", 3*b41MiB), Stderr: "err"}
	got, changed := fitResult(r)
	if changed {
		t.Errorf("3 MiB 的结果放得下,不该动")
	}
	if got.Stdout != r.Stdout || got.Stderr != r.Stderr || got.Truncated || got.StdoutBytes != 0 || !got.Success {
		t.Errorf("放得下的结果应当原样返回:truncated=%v stdout_bytes=%d success=%v", got.Truncated, got.StdoutBytes, got.Success)
	}
}

func TestFitResultCutsHugeStdout(t *testing.T) {
	r := proto.TaskResult{TaskID: "t2", Success: true, ExitCode: 0, Stdout: strings.Repeat("x", 30*b41MiB)}
	got, changed := fitResult(r)
	if !changed {
		t.Fatalf("30 MiB 的 stdout 放不下,应当动")
	}
	if n := b41FrameSize(t, got); n > maxResultFrame {
		t.Errorf("截完还超:序列化后 %d 字节,上限 %d", n, maxResultFrame)
	}
	if !got.Truncated || got.StdoutBytes != 30*b41MiB {
		t.Errorf("truncated=%v stdout_bytes=%d(期望 30 MiB)", got.Truncated, got.StdoutBytes)
	}
	// 只去掉放不下的那一部分:保留 15 ~ 22 MiB
	if n := len(got.Stdout); n < 15*b41MiB || n > 22*b41MiB {
		t.Errorf("保留的长度 = %d,期望 15 ~ 22 MiB(去掉超出量的两倍,不是砍到只剩一半)", n)
	}
	if !strings.HasPrefix(got.Stdout, strings.Repeat("x", 4096)) {
		t.Errorf("保留的应当是开头部分")
	}
	if !strings.Contains(got.Stdout, "[reins]") {
		t.Errorf("末尾应当有一行说明: %q", got.Stdout[len(got.Stdout)-120:])
	}
	if !got.Success || got.ExitCode != 0 {
		t.Errorf("截断输出不改变任务成败:success=%v exit=%d", got.Success, got.ExitCode)
	}
}

func TestFitResultHandlesEscapeHeavyOutput(t *testing.T) {
	// 5 MiB 的 \x01:JSON 里每个字节写成 \u0001(6 字节),序列化后 30 MiB
	r := proto.TaskResult{Success: true, Stdout: strings.Repeat("\x01", 5*b41MiB)}
	got, changed := fitResult(r)
	if !changed {
		t.Fatalf("转义后 30 MiB 放不下,应当动")
	}
	if n := b41FrameSize(t, got); n > maxResultFrame {
		t.Errorf("截完还超:序列化后 %d 字节", n)
	}
	if !got.Truncated || got.StdoutBytes != 5*b41MiB {
		t.Errorf("truncated=%v stdout_bytes=%d(期望 5 MiB)", got.Truncated, got.StdoutBytes)
	}
}

func TestFitResultCutsBiggerStreamFirstAndKeepsExecutorTotals(t *testing.T) {
	// 执行器已经截过(stdout 8 MiB 带 8 MiB 的 stderr,合计 16 MiB 放得下)→ 不动
	executorCut := proto.TaskResult{Success: true, Stdout: strings.Repeat("x", 8*b41MiB), Stderr: strings.Repeat("e", 8*b41MiB), Truncated: true, StdoutBytes: 40 * b41MiB}
	if got, changed := fitResult(executorCut); changed || got.StdoutBytes != 40*b41MiB {
		t.Errorf("执行器截过之后放得下的不该再动:changed=%v stdout_bytes=%d", changed, got.StdoutBytes)
	}
	// 各 13 MiB(合计 26 MiB):先砍大的那条(一样大先砍 stdout),一刀就放得下——stderr 原样
	both := proto.TaskResult{Success: true, Stdout: strings.Repeat("x", 13*b41MiB), Stderr: strings.Repeat("e", 13*b41MiB), Truncated: true, StdoutBytes: 100 * b41MiB}
	got, changed := fitResult(both)
	if !changed {
		t.Fatalf("26 MiB 放不下,应当动")
	}
	if n := b41FrameSize(t, got); n > maxResultFrame {
		t.Errorf("截完还超:序列化后 %d 字节", n)
	}
	if got.StdoutBytes != 100*b41MiB {
		t.Errorf("执行器记的完整长度(100 MiB)应当保留,得到 %d", got.StdoutBytes)
	}
	if got.Stderr != strings.Repeat("e", 13*b41MiB) || got.StderrBytes != 0 {
		t.Errorf("一刀放得下时 stderr 不该动:stderr_bytes=%d len=%d", got.StderrBytes, len(got.Stderr))
	}
	if !strings.Contains(got.Stdout, "[reins]") || !got.Truncated {
		t.Errorf("stdout 被砍应当有说明与标记")
	}

	// 两条流都是转义重的(各 6 MiB 的控制字符 → 序列化后各 36 MiB):一条砍空了还放不下,另一条也砍
	heavy := proto.TaskResult{Success: true, Stdout: strings.Repeat("\x01", 6*b41MiB), Stderr: strings.Repeat("\x02", 6*b41MiB), Truncated: true, StdoutBytes: 100 * b41MiB}
	got, changed = fitResult(heavy)
	if !changed {
		t.Fatalf("两条流序列化后共 72 MiB 放不下,应当动")
	}
	if n := b41FrameSize(t, got); n > maxResultFrame {
		t.Errorf("截完还超:序列化后 %d 字节", n)
	}
	if got.StdoutBytes != 100*b41MiB {
		t.Errorf("执行器记的完整长度(100 MiB)应当保留,得到 %d", got.StdoutBytes)
	}
	if got.StderrBytes != 6*b41MiB {
		t.Errorf("stderr 这一道截的,记这一道看到的长度 6 MiB,得到 %d", got.StderrBytes)
	}
	if !strings.Contains(got.Stdout, "[reins]") || !strings.Contains(got.Stderr, "[reins]") {
		t.Errorf("两条流末尾都应当有说明")
	}
}

func TestFitResultCutsOnRuneBoundaries(t *testing.T) {
	// 末尾多 0 / 1 / 2 个字节:去掉的量跟着变,切口相对「3 字节一个字」的位置三种余数都轮到——
	// 只取一个长度的话,切口碰巧落在边界上,这条断言就是空的
	for _, extra := range []int{0, 1, 2} {
		r := proto.TaskResult{Success: true, Stdout: strings.Repeat("中", 10*b41MiB) + strings.Repeat("y", extra)} // 每个汉字 3 字节,共 30 MiB
		got, changed := fitResult(r)
		if !changed {
			t.Fatalf("30 MiB 放不下,应当动(末尾 +%d 字节)", extra)
		}
		if !utf8.ValidString(got.Stdout) {
			t.Errorf("切口落在字符中间,结果不是合法 UTF-8(末尾 +%d 字节)", extra)
		}
		if n := b41FrameSize(t, got); n > maxResultFrame {
			t.Errorf("截完还超:序列化后 %d 字节", n)
		}
	}
}

func TestFitResultDropsDataThatCannotFit(t *testing.T) {
	data, _ := json.Marshal(map[string]any{"image": strings.Repeat("A", 30*b41MiB)})
	r := proto.TaskResult{Success: true, ExitCode: 0, Stdout: "ok", Data: data}
	got, changed := fitResult(r)
	if !changed {
		t.Fatalf("30 MiB 的 data 放不进一帧,应当动")
	}
	if got.Data != nil {
		t.Errorf("放不下的 data 应当放弃")
	}
	if got.Success || !strings.Contains(got.Error, "超过单帧上限") {
		t.Errorf("结果应当改成失败并说明原因:success=%v error=%q", got.Success, got.Error)
	}
	if !got.Truncated {
		t.Errorf("应当带 truncated 标记")
	}
	if got.Stdout != "ok" {
		t.Errorf("data 自己放不下时不该去动 stdout,得到 %q", got.Stdout)
	}
	if n := b41FrameSize(t, got); n > maxResultFrame {
		t.Errorf("截完还超:序列化后 %d 字节", n)
	}
}

func TestFitResultKeepsDataThatFitsAndCutsStreamsFirst(t *testing.T) {
	data, _ := json.Marshal(map[string]any{"image": strings.Repeat("A", 20*b41MiB)})
	r := proto.TaskResult{Success: true, Stdout: strings.Repeat("x", 20*b41MiB), Data: data}
	got, changed := fitResult(r)
	if !changed {
		t.Fatalf("40 MiB 放不下,应当动")
	}
	if got.Data == nil {
		t.Errorf("data 自己放得下(20 MiB)就该留着,先砍 stdout")
	}
	if !got.Truncated || got.StdoutBytes != 20*b41MiB {
		t.Errorf("stdout 被砍应当记下来:truncated=%v stdout_bytes=%d", got.Truncated, got.StdoutBytes)
	}
	if n := b41FrameSize(t, got); n > maxResultFrame {
		t.Errorf("截完还超:序列化后 %d 字节", n)
	}
	if !got.Success {
		t.Errorf("data 留住了,任务不该改成失败:error=%q", got.Error)
	}
}

func TestFitResultDropsDataWhenTheResultStillDoesNotFit(t *testing.T) {
	// data 自己刚好放得下(离上限一个字节不差);结果里再有成败 / 退出码这些字段就超了——流砍空之后还是放不下,data 也得放弃
	target := maxResultFrame - resultFrameOverhead
	probe, err := json.Marshal(proto.TaskResult{Data: json.RawMessage(`{"image":""}`)})
	if err != nil {
		t.Fatal(err)
	}
	data := json.RawMessage(`{"image":"` + strings.Repeat("A", target-resultFrameOverhead-len(probe)) + `"}`)
	r := proto.TaskResult{Success: true, ExitCode: 0, Stdout: "x", Data: data}
	got, changed := fitResult(r)
	if !changed {
		t.Fatalf("放不下,应当动")
	}
	if got.Data != nil {
		t.Errorf("流砍空了还放不下的 data 应当放弃(留着 %d 字节)", len(got.Data))
	}
	if got.Success || !strings.Contains(got.Error, "超过单帧上限") {
		t.Errorf("结果应当改成失败并说明原因:success=%v error=%q", got.Success, got.Error)
	}
	if !got.Truncated {
		t.Errorf("应当带 truncated 标记")
	}
	if n := b41FrameSize(t, got); n > maxResultFrame {
		t.Errorf("截完还超:序列化后 %d 字节", n)
	}
}

// hugeExecutor 交回 30 MiB 的 stdout。不经过真实执行器——这里考的是「执行之后、发送之前」这一道接线。
type hugeExecutor struct{}

func (hugeExecutor) Type() string { return "huge_test" }
func (hugeExecutor) Exec(context.Context, []byte, executors.ProgressFunc) proto.TaskResult {
	return proto.TaskResult{Success: true, Stdout: strings.Repeat("x", 30*b41MiB)}
}

// TestOversizedResultReachesTheRelayShrunk 端到端走一遍「执行 → 发结果」:执行器交回 30 MiB,假 Relay(与真 Relay
// 同一个 32 MiB 读上限)收到的结果帧必须在上限以内、带截断标记;同一个任务重投时回放的那一份也一样。
func TestOversizedResultReachesTheRelayShrunk(t *testing.T) {
	sr := newScriptedRelay(t)
	sr.readLimit = 32 << 20
	disp := executors.New()
	disp.Register(hugeExecutor{})
	a := startAgent(t, sr, "size-agent", 1, disp)
	task := proto.TaskRequest{TaskID: "t-huge", Type: "huge_test", AgentID: "size-agent"}

	for i := 0; i < 2; i++ { // 第 1 遍是执行,第 2 遍是幂等缓存回放
		sr.sendEnvelope(t, mustEnvelope(t, proto.TypeTaskRequest, task))
		env := sr.wait(t, proto.TypeTaskResult, "t-huge", 20*time.Second)
		if n := len(env.Payload); n > maxResultFrame {
			t.Errorf("第 %d 遍:发出去的结果 %d 字节,上限 %d——这一帧 Relay 读不完,连接会断", i+1, n, maxResultFrame)
		}
		got := decodeResult(t, env)
		if !got.Truncated || !got.Success || got.StdoutBytes != 30*b41MiB {
			t.Errorf("第 %d 遍:结果应当带截断标记与完整长度:truncated=%v success=%v stdout_bytes=%d", i+1, got.Truncated, got.Success, got.StdoutBytes)
		}
		waitPoolIdle(t, a)
	}
}

// TestOversizedFrameFromAnOldRelayIsExplainedInTheLog 旧版 Relay(入口没有大小闸)发来超大的任务帧:Agent 这头读不完、连接断——
// 读上限的行为,拦不住。日志里得说清是哪回事、该怎么办(光一行「read limited at 33554433 bytes」看不出来)。
func TestOversizedFrameFromAnOldRelayIsExplainedInTheLog(t *testing.T) {
	sr := newScriptedRelay(t)
	startAgent(t, sr, "size-oldrelay-agent", 1, executors.New())

	var logs syncBuffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)

	sr.send <- bytes.Repeat([]byte("x"), agentReadLimit+(1<<20)) // 读上限一过就断,内容无所谓
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs.String(), "超过读上限") {
		time.Sleep(20 * time.Millisecond)
	}
	got := logs.String()
	if !strings.Contains(got, "message too big") {
		t.Errorf("照旧要有连接断开的那一行日志,得到: %q", b41AgentTail(got, 300))
	}
	if !strings.Contains(got, "Relay 发来的帧超过读上限 32 MiB") || !strings.Contains(got, "升级") {
		t.Errorf("超过读上限时应当再说一行:是哪回事、该怎么办。得到: %q", b41AgentTail(got, 400))
	}
}

// b41AgentTail 字符串末尾最多 n 字节。
func b41AgentTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
