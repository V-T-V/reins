//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/executors"
	"github.com/V-T-V/reins/proto"
)

// tailProbe 在真实执行器上跑 tail 命令,记下每块 stdout(step=stdout)到达的时刻。
type tailProbe struct {
	mu    sync.Mutex
	at    []time.Duration
	chunk []string
	start time.Time
}

func (p *tailProbe) progress(step, msg string, _ int) {
	if step != proto.StepStdout {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.at = append(p.at, time.Since(p.start))
	p.chunk = append(p.chunk, msg)
}

// joined 到现在为止外送的 stdout。
func (p *tailProbe) joined() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.chunk, "")
}

// arrivedInWindow 输出里第一次出现 s 的那一块,是在 notBefore 之后、命令结束前 margin 之外到达的。
func (p *tailProbe) arrivedInWindow(s string, notBefore time.Time, total time.Duration, margin time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := ""
	for i, c := range p.chunk {
		seen += c
		if strings.Contains(seen, s) {
			return p.start.Add(p.at[i]).After(notBefore) && p.at[i] < total-margin
		}
	}
	return false
}

// needTail 没有 tail / sh 的环境跳过真实执行。
func needTail(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("PATH 里没有 sh,跳过")
	}
	if _, err := exec.LookPath("tail"); err != nil {
		t.Skip("PATH 里没有 tail,跳过")
	}
}

// runTail 3 秒后往日志里追加一行,跑 tail 命令直到 ctx 到期,返回外送情况、追加时刻、结果、总耗时。
func runTail(t *testing.T) (*tailProbe, time.Time, proto.TaskResult, time.Duration) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "it's app.log")
	if err := os.WriteFile(log, []byte("old-1\nold-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := logsTailRequest("a1", log, 10, 8, true)
	const budget = 8 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	p := &tailProbe{}
	appended := make(chan time.Time, 1)
	go func() {
		time.Sleep(3 * time.Second)
		if f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
			t.Error(err)
		} else {
			_, _ = f.WriteString("new-1\n")
			f.Close()
		}
		appended <- time.Now()
	}()
	p.start = time.Now()
	res := executors.NewScript().Exec(ctx, body.Payload, p.progress)
	total := time.Since(p.start)
	return p, <-appended, res, total
}

// TestLogsTailCommandFollowsAppends tail 命令真的在跟:已有的行先出来,运行中追加的行在命令被
// 时长上限结束之前就到了;路径带空格和单引号。CLI 靠「结果带超时文案」把这个结束认成正常收尾,
// 这里一并钉住。
func TestLogsTailCommandFollowsAppends(t *testing.T) {
	needTail(t)
	p, appendedAt, res, total := runTail(t)
	if got := p.joined(); got != "old-1\nold-2\nnew-1\n" {
		t.Fatalf("外送的 stdout 应恰为已有两行与追加的一行,实际 %q(stderr=%q)", got, res.Stderr)
	}
	if !p.arrivedInWindow("new-1", appendedAt, total, 500*time.Millisecond) {
		t.Fatalf("追加的行应在命令结束之前就到:各块到达 %v,追加于 %v,总耗时 %v", p.at, appendedAt.Sub(p.start), total)
	}
	if res.Error != "超时或取消" {
		t.Fatalf("到时长上限被结束的结果应带超时文案(CLI 据此认成正常收尾),实际 error=%q exit=%d", res.Error, res.ExitCode)
	}
	if !strings.Contains(res.Stdout, "new-1") {
		t.Fatalf("结果里的 stdout 也应有追加的行: %q", res.Stdout)
	}
}

// TestLogsTailCommandMissingFileFails 文件不存在:立刻以失败结束并说明,不空等到时长上限。
func TestLogsTailCommandMissingFileFails(t *testing.T) {
	needTail(t)
	missing := filepath.Join(t.TempDir(), "nope.log")
	body := logsTailRequest("a1", missing, 10, 40, true)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	start := time.Now()
	res := executors.NewScript().Exec(ctx, body.Payload, nil)
	if res.Success {
		t.Fatalf("文件不存在应失败: stdout=%q", res.Stdout)
	}
	if res.Error == "超时或取消" || time.Since(start) > 20*time.Second {
		t.Fatalf("应立刻失败退出,而不是等到时长上限: 耗时 %v error=%q", time.Since(start), res.Error)
	}
	if !strings.Contains(res.Stderr, "nope.log") {
		t.Fatalf("说明里应带文件名: stderr=%q", res.Stderr)
	}
}
