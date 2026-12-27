//go:build !windows

package executors

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 第五轮第四十一批:结果的大小上限——截断了要说清(sh 路径;用到新字段,只能在修后编译)。

// b41Tail 字符串末尾最多 n 字节。
func b41Tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// TestShOutputCapReportsWhatWasDropped truncated 标记、完整字节数、末尾一行说明,保留开头部分。
func TestShOutputCapReportsWhatWasDropped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r := NewScript().Exec(ctx, scriptPayload(t, "sh", b41BigShScript), nil)
	if !r.Success {
		t.Fatalf("期望成功,失败: %s (stderr=%q)", r.Error, r.Stderr)
	}
	if !r.Truncated {
		t.Errorf("结果应当带 truncated 标记")
	}
	if r.StdoutBytes != 12582912 {
		t.Errorf("stdout_bytes 应当是截断前的完整字节数 12582912,得到 %d", r.StdoutBytes)
	}
	if r.StdoutBytes <= int64(len(r.Stdout)) {
		t.Errorf("完整字节数(%d)应当大于保留下来的(%d)", r.StdoutBytes, len(r.Stdout))
	}
	if !strings.Contains(r.Stdout, "[reins]") || !strings.Contains(r.Stdout, "截断") {
		t.Errorf("stdout 末尾应当有一行说明,得到: %q", b41Tail(r.Stdout, 200))
	}
	if !strings.HasPrefix(r.Stdout, strings.Repeat("x", 4096)) {
		t.Errorf("保留的应当是开头部分")
	}
	if r.StderrBytes != 0 {
		t.Errorf("stderr 没有被截,stderr_bytes 应当是 0,得到 %d", r.StderrBytes)
	}
}

// TestShSmallOutputIsUntouched 上限以内的输出一个字节都不动,也不带截断标记。
func TestShSmallOutputIsUntouched(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r := NewScript().Exec(ctx, scriptPayload(t, "sh", "echo small-b41\n"), nil)
	if !r.Success || r.Stdout != "small-b41\n" {
		t.Fatalf("期望原样输出,得到 success=%v stdout=%q err=%s", r.Success, r.Stdout, r.Error)
	}
	if r.Truncated || r.StdoutBytes != 0 || r.StderrBytes != 0 {
		t.Errorf("上限以内不该带截断信息:truncated=%v stdout_bytes=%d stderr_bytes=%d", r.Truncated, r.StdoutBytes, r.StderrBytes)
	}
}
