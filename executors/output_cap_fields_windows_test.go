//go:build windows

package executors

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 第五轮第四十一批:结果的大小上限——截断了要说清(PowerShell 路径;用到新字段,只能在修后编译)。

// b41Tail 字符串末尾最多 n 字节。
func b41Tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// TestPowerShellOutputCapReportsWhatWasDropped 结果带 truncated 标记与完整字节数,stdout 末尾有一行人看得懂的说明,保留的是开头部分。
func TestPowerShellOutputCapReportsWhatWasDropped(t *testing.T) {
	payload, _ := jsonMarshal(proto.PowerShellTask{Command: b41BigOutputCommand})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r := NewPowerShell().Exec(ctx, payload, nil)
	if !r.Success {
		t.Fatalf("期望成功,失败: %s (stderr=%q)", r.Error, r.Stderr)
	}
	if !r.Truncated {
		t.Errorf("结果应当带 truncated 标记")
	}
	// 完整输出:3072 行 × (4096 个 x + 行尾),行尾 1 ~ 2 字节
	if r.StdoutBytes < 3072*4096 || r.StdoutBytes > 3072*(4096+2)+64 {
		t.Errorf("stdout_bytes 应当是截断前的完整字节数(约 1258 万),得到 %d", r.StdoutBytes)
	}
	if r.StdoutBytes <= int64(len(r.Stdout)) {
		t.Errorf("完整字节数(%d)应当大于保留下来的(%d)", r.StdoutBytes, len(r.Stdout))
	}
	if !strings.Contains(r.Stdout, "[reins]") || !strings.Contains(r.Stdout, "截断") {
		t.Errorf("stdout 末尾应当有一行说明,得到: %q", b41Tail(r.Stdout, 200))
	}
	if !strings.HasPrefix(r.Stdout, strings.Repeat("x", 4096)) {
		t.Errorf("保留的应当是开头部分,开头是: %q", r.Stdout[:64])
	}
	if r.StderrBytes != 0 {
		t.Errorf("stderr 没有被截,stderr_bytes 应当是 0,得到 %d", r.StderrBytes)
	}
}

// TestPowerShellSmallOutputIsUntouched 上限以内的输出一个字节都不动,也不带截断标记。
func TestPowerShellSmallOutputIsUntouched(t *testing.T) {
	payload, _ := jsonMarshal(proto.PowerShellTask{Command: "Write-Output small-b41"})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r := NewPowerShell().Exec(ctx, payload, nil)
	if !r.Success || r.Stdout != "small-b41\r\n" {
		t.Fatalf("期望原样输出,得到 success=%v stdout=%q err=%s", r.Success, r.Stdout, r.Error)
	}
	if r.Truncated || r.StdoutBytes != 0 || r.StderrBytes != 0 {
		t.Errorf("上限以内不该带截断信息:truncated=%v stdout_bytes=%d stderr_bytes=%d", r.Truncated, r.StdoutBytes, r.StderrBytes)
	}
}

// TestPowerShellStderrIsCappedToo stderr 走的是另一条缓冲,也要封顶、也要说明。
func TestPowerShellStderrIsCappedToo(t *testing.T) {
	payload, _ := jsonMarshal(proto.PowerShellTask{Command: "$l = 'e' * 4096; 1..3072 | ForEach-Object { [Console]::Error.WriteLine($l) }"})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r := NewPowerShell().Exec(ctx, payload, nil)
	if len(r.Stderr) > 9<<20 {
		t.Errorf("stderr 应当封顶在 8 MiB 出头,实际 %d 字节", len(r.Stderr))
	}
	if !r.Truncated || r.StderrBytes < 3072*4096 {
		t.Errorf("stderr 被截应当记下来:truncated=%v stderr_bytes=%d", r.Truncated, r.StderrBytes)
	}
	if !strings.Contains(r.Stderr, "截断") {
		t.Errorf("stderr 末尾应当有一行说明,得到: %q", b41Tail(r.Stderr, 200))
	}
}

// TestScriptPS1OutputCapReportsWhatWasDropped script 路径(库里的脚本、.ps1 文件)的截断信息与命令路径一致。
func TestScriptPS1OutputCapReportsWhatWasDropped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r := NewScript().Exec(ctx, scriptPayload(t, "ps1", b41BigOutputCommand), nil)
	if !r.Success {
		t.Fatalf("期望成功,失败: %s (stderr=%q)", r.Error, r.Stderr)
	}
	if !r.Truncated {
		t.Errorf("结果应当带 truncated 标记")
	}
	if r.StdoutBytes < 3072*4096 || r.StdoutBytes > 3072*(4096+2)+64 {
		t.Errorf("stdout_bytes 应当是截断前的完整字节数(约 1258 万),得到 %d", r.StdoutBytes)
	}
	if !strings.Contains(r.Stdout, "[reins]") || !strings.Contains(r.Stdout, "截断") {
		t.Errorf("stdout 末尾应当有一行说明,得到: %q", b41Tail(r.Stdout, 200))
	}
	if !strings.HasPrefix(r.Stdout, strings.Repeat("x", 4096)) {
		t.Errorf("保留的应当是开头部分,开头是: %q", r.Stdout[:64])
	}
	if r.StderrBytes != 0 {
		t.Errorf("stderr 没有被截,stderr_bytes 应当是 0,得到 %d", r.StderrBytes)
	}
}

// TestScriptPS1StderrIsCappedToo script 路径的 stderr 也封顶。
func TestScriptPS1StderrIsCappedToo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r := NewScript().Exec(ctx, scriptPayload(t, "ps1", "$l = 'e' * 4096; 1..3072 | ForEach-Object { [Console]::Error.WriteLine($l) }"), nil)
	if len(r.Stderr) > 9<<20 {
		t.Errorf("stderr 应当封顶在 8 MiB 出头,实际 %d 字节", len(r.Stderr))
	}
	if !r.Truncated || r.StderrBytes < 3072*4096 {
		t.Errorf("stderr 被截应当记下来:truncated=%v stderr_bytes=%d", r.Truncated, r.StderrBytes)
	}
	if !strings.Contains(r.Stderr, "截断") {
		t.Errorf("stderr 末尾应当有一行说明,得到: %q", b41Tail(r.Stderr, 200))
	}
}
