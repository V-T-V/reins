package main

// 上传与自更新的完整性:请求方给的摘要字段长度不定、不能定长切片;磁盘上的 .part 不一定是
// 这次上传的半成品。

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/V-T-V/reins/proto"
)

func newIntegrityEngine(t *testing.T) (*TransferEngine, string) {
	t.Helper()
	tmp := t.TempDir()
	return &TransferEngine{
		sessions:  make(map[string]*transferSession),
		pathInUse: make(map[string]struct{}),
		policy:    &fileTransferPolicy{check: allowAllPaths},
		workspace: tmp,
	}, tmp
}

func pathLocked(te *TransferEngine, path string) bool {
	te.mu.Lock()
	defer te.mu.Unlock()
	_, ok := te.pathInUse[path]
	return ok
}

func sessionCount(te *TransferEngine) int {
	te.mu.Lock()
	defer te.mu.Unlock()
	return len(te.sessions)
}

// guarded 跑一段代码,把 panic 接住并报出来(被测代码不该 panic)。
func guarded(fn func()) (panicked any) {
	defer func() { panicked = recover() }()
	fn()
	return nil
}

// sendLast 发一帧 isLast,返回完成结果。
func sendLast(te *TransferEngine, id string, content []byte) (result proto.FileTransferComplete, panicked any) {
	panicked = guarded(func() {
		te.ReceiveUploadData(id, content, true,
			func(proto.FileTransferProgress) {}, func(c proto.FileTransferComplete) { result = c })
	})
	return result, panicked
}

// assertCleanState 校验失败后不留会话、不留路径占用。
func assertCleanState(t *testing.T, te *TransferEngine, target string) {
	t.Helper()
	if pathLocked(te, target) || sessionCount(te) != 0 {
		t.Errorf("失败后会话与路径占用都应释放(locked=%v sessions=%d)", pathLocked(te, target), sessionCount(te))
	}
	if _, err := os.Stat(target + ".part"); err == nil {
		t.Error("失败时 .part 应被删除")
	}
}

// TestUploadShortExpectedHashFailsCleanly 实证(修前红):期望摘要短于 16 字符时,校验失败
// 分支的日志切片越界 panic。Relay 把 ?sha256= 原样透传不校验格式,所以任何有该 Agent
// 上传权限的操作员都能触发;panic 发生在收尾之前——会话不结束、路径占用不释放、上传方
// 收不到完成信号。接收循环会 recover,进程不崩,但那条路径此后一直报「被另一个传输占用」。
func TestUploadShortExpectedHashFailsCleanly(t *testing.T) {
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "short.bin")
	content := []byte("payload for the short-hash upload")

	ready := te.HandleInit(proto.FileTransferInit{
		TransferID: "t-short", Direction: "upload", Path: target, Size: int64(len(content)), SHA256: "abc",
	})
	if !ready.Accepted {
		t.Fatalf("init 应被接受: %s", ready.Reason)
	}
	result, panicked := sendLast(te, ready.TransferID, content)
	if panicked != nil {
		t.Fatalf("期望摘要畸形不该 panic: %v", panicked)
	}
	if result.Success {
		t.Fatal("期望摘要对不上应失败")
	}
	if !strings.Contains(result.Error, "SHA256") {
		t.Errorf("报错应说明是摘要校验失败,实际 %q", result.Error)
	}
	assertCleanState(t, te, target)

	// 同一路径立刻重传(正确的摘要)应当成功
	ready2 := te.HandleInit(proto.FileTransferInit{
		TransferID: "t-short-2", Direction: "upload", Path: target, Size: int64(len(content)), SHA256: computeTestSHA256(t, content),
	})
	result2, panicked2 := sendLast(te, ready2.TransferID, content)
	if panicked2 != nil || !ready2.Accepted || !result2.Success {
		t.Fatalf("同路径重传应成功: panicked=%v accepted=%v(%s) result=%+v", panicked2, ready2.Accepted, ready2.Reason, result2)
	}
}

// TestFastPathRejectsStaleOversizedPart 实证(修前红):已满快路径的条件是 .part 大小 >= 声明
// 大小。.part 比声明的大——Agent 崩溃 / 断电前另一个更大的文件传到同一路径留下的半成品——
// 没带期望摘要时会被直接改名成目标文件并报成功,拿到的完全是别的内容。
func TestFastPathRejectsStaleOversizedPart(t *testing.T) {
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "stale.bin")
	if err := os.WriteFile(target+".part", bytes.Repeat([]byte("S"), 100), 0644); err != nil {
		t.Fatal(err)
	}
	content := []byte("the new, smaller file")

	var ready proto.FileTransferReady
	if panicked := guarded(func() {
		ready = te.HandleInit(proto.FileTransferInit{
			TransferID: "t-stale", Direction: "upload", Path: target, Size: int64(len(content)),
		})
	}); panicked != nil {
		t.Fatalf("不该 panic: %v", panicked)
	}
	if !ready.Accepted {
		t.Fatalf("init 应被接受: %s", ready.Reason)
	}
	if strings.HasPrefix(ready.Reason, "ALREADY_COMPLETE") {
		t.Fatalf("比声明更大的 .part 是别的文件的半成品,不能当作已完成: %s", ready.Reason)
	}
	if ready.ResumeOffset != 0 {
		t.Errorf("过大的 .part 应丢弃、从头传,实际 resume=%d", ready.ResumeOffset)
	}
	result, panicked := sendLast(te, ready.TransferID, content)
	if panicked != nil || !result.Success {
		t.Fatalf("重新上传应成功: panicked=%v result=%+v", panicked, result)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("目标文件应是这次上传的内容,实际 %d 字节", len(got))
	}
}

// TestFastPathExactPartStillCompletes:回归——.part 与声明等大(带摘要时内容也对)照常走快路径。
func TestFastPathExactPartStillCompletes(t *testing.T) {
	for _, tc := range []struct{ name, sha string }{
		{"带正确摘要", "sha"}, {"不带摘要", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te, tmp := newIntegrityEngine(t)
			target := filepath.Join(tmp, "exact.bin")
			content := []byte("complete file content")
			if err := os.WriteFile(target+".part", content, 0644); err != nil {
				t.Fatal(err)
			}
			sha := ""
			if tc.sha == "sha" {
				sha = computeTestSHA256(t, content)
			}
			var ready proto.FileTransferReady
			if panicked := guarded(func() {
				ready = te.HandleInit(proto.FileTransferInit{
					TransferID: "t-exact", Direction: "upload", Path: target, Size: int64(len(content)), SHA256: sha,
				})
			}); panicked != nil {
				t.Fatalf("不该 panic: %v", panicked)
			}
			if !ready.Accepted || !strings.HasPrefix(ready.Reason, "ALREADY_COMPLETE:") {
				t.Fatalf("等大的 .part 应走快路径: accepted=%v reason=%q", ready.Accepted, ready.Reason)
			}
			if pathLocked(te, target) || sessionCount(te) != 0 {
				t.Errorf("快路径不建会话,也不应留路径占用(locked=%v sessions=%d)", pathLocked(te, target), sessionCount(te))
			}
		})
	}
}

// TestFastPathMalformedHashFailsCleanly:快路径里摘要对不上时的日志切片——期望摘要畸形
// (短于 16 字符)不该 panic;.part 删掉从头传,路径占用不泄漏。
func TestFastPathMalformedHashFailsCleanly(t *testing.T) {
	for _, sha := range []string{"x", "0123456789abcde", strings.Repeat("0", 64)} {
		te, tmp := newIntegrityEngine(t)
		target := filepath.Join(tmp, "mal.bin")
		content := []byte("the real content of this upload")
		if err := os.WriteFile(target+".part", bytes.Repeat([]byte("Q"), len(content)), 0644); err != nil {
			t.Fatal(err)
		}
		var ready proto.FileTransferReady
		if panicked := guarded(func() {
			ready = te.HandleInit(proto.FileTransferInit{
				TransferID: "t-mal", Direction: "upload", Path: target, Size: int64(len(content)), SHA256: sha,
			})
		}); panicked != nil {
			t.Fatalf("sha=%q: 期望摘要畸形不该 panic: %v", sha, panicked)
		}
		if !ready.Accepted || strings.HasPrefix(ready.Reason, "ALREADY_COMPLETE") {
			t.Fatalf("sha=%q: 内容对不上不能当作已完成,应接受并从头传: accepted=%v reason=%q", sha, ready.Accepted, ready.Reason)
		}
		if ready.ResumeOffset != 0 {
			t.Errorf("sha=%q: .part 应清掉从头传,实际 resume=%d", sha, ready.ResumeOffset)
		}
		// 从头传完:期望摘要本来就对不上,应当干净地失败
		result, panicked := sendLast(te, ready.TransferID, content)
		if panicked != nil {
			t.Fatalf("sha=%q: 完成校验不该 panic: %v", sha, panicked)
		}
		if result.Success {
			t.Fatalf("sha=%q: 摘要对不上的上传必须失败: %+v", sha, result)
		}
		assertCleanState(t, te, target)
	}
}

// TestUpdateExecutorShortHashFailsCleanly:自更新任务带的摘要畸形时不该 panic(任务池会 recover,
// 但结果是一个看不出原因的失败)。
func TestUpdateExecutorShortHashFailsCleanly(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "fake-agent.bin")
	if err := os.WriteFile(bin, []byte("not a real agent binary"), 0755); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(proto.UpdateTask{Version: "9.9.9", BinaryPath: bin, SHA256: "abc"})
	var result proto.TaskResult
	if panicked := guarded(func() { result = (&UpdateExecutor{}).execUpdate(payload) }); panicked != nil {
		t.Fatalf("摘要畸形不该 panic: %v", panicked)
	}
	if result.Success {
		t.Fatal("摘要对不上应失败")
	}
	if !strings.Contains(result.Error, "SHA256") {
		t.Errorf("报错应说明是摘要校验失败,实际 %q", result.Error)
	}
}
