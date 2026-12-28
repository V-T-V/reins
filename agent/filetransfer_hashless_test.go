package main

// 不带期望摘要的上传不能续传(第五轮第十七批)。哪些上传不带摘要:网页控制台的文件上传(既不带 size 也不带
// sha256)、CLI 的管道上传(stdin 只能读一遍)、SDK 拿不可定位的 reader 上传。
// 修前 Agent 照样按磁盘上已有的 .part 续传:同一路径上一次传的是别的文件(或同一个文件改过了),这次的内容
// 接在它后面——装上去的是拼接错的文件;`.part` 与这次声明等大的走已满快路径——旧文件整个被当成品。两种都报成功,
// 请求方无从核对。现在不带摘要的上传一律丢掉已有的 .part、从头收;带摘要的照旧续传(最后核对整文件)。

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/V-T-V/reins/proto"
)

const (
	newFile = "THE NEW FILE, UPLOADED INTACT"
	// oldPrefix 上一次(别的文件)传到一半留下的半截:比这次的文件短,修前会被接着传
	oldPrefix = "OLD FILE PREFIX-"
)

// oldFile 与这次的文件等大、内容不同的旧文件:修前不带摘要时整个被当成品。
var oldFile = strings.Repeat("O", len(newFile))

// finishUpload 按请求方的做法把剩下的内容发完:从 ready.ResumeOffset 起的那一段 + isLast;返回完成结果与目标文件的内容。
func finishUpload(t *testing.T, te *TransferEngine, target string, ready proto.FileTransferReady, content []byte) (proto.FileTransferComplete, string) {
	t.Helper()
	rest := content
	if ready.ResumeOffset > 0 {
		if ready.ResumeOffset > int64(len(content)) {
			t.Fatalf("resume=%d 超过了文件大小 %d", ready.ResumeOffset, len(content))
		}
		rest = content[ready.ResumeOffset:]
	}
	result, panicked := sendLast(te, ready.TransferID, rest)
	if panicked != nil {
		t.Fatalf("不该 panic: %v", panicked)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("读目标文件: %v(完成结果 %+v)", err, result)
	}
	return result, string(got)
}

func TestHashlessUploadDoesNotAppendToAnOldPart(t *testing.T) {
	for _, c := range []struct{ name, part string }{
		{"上一次传的是别的文件", oldPrefix},
		{"同一个文件传到一半断了(代价:从头重传)", newFile[:4]},
	} {
		t.Run(c.name, func(t *testing.T) {
			te, tmp := newIntegrityEngine(t)
			target := filepath.Join(tmp, "app.bin")
			if err := os.WriteFile(target+".part", []byte(c.part), 0644); err != nil {
				t.Fatal(err)
			}
			ready := te.HandleInit(proto.FileTransferInit{
				TransferID: "t-old-part", Direction: "upload", Path: target, Size: int64(len(newFile)),
			})
			if !ready.Accepted {
				t.Fatalf("init 应被接受: %s", ready.Reason)
			}
			if strings.HasPrefix(ready.Reason, "ALREADY_COMPLETE") || ready.ResumeOffset != 0 {
				t.Fatalf("不带摘要的上传没法核对已有的 .part,不能接着它传: reason=%q resume=%d", ready.Reason, ready.ResumeOffset)
			}
			result, got := finishUpload(t, te, target, ready, []byte(newFile))
			if !result.Success {
				t.Fatalf("上传应成功: %+v", result)
			}
			if got != newFile {
				t.Errorf("目标文件应是这次上传的内容 %q,实际 %q", newFile, got)
			}
		})
	}
}

func TestHashlessUploadDoesNotPassOffAFullStalePart(t *testing.T) {
	for _, c := range []struct {
		name string
		size int64
	}{
		{"带 size(CLI 的管道上传、SDK 的流式上传)", int64(len(newFile))},
		{"不带 size(网页控制台)", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			te, tmp := newIntegrityEngine(t)
			target := filepath.Join(tmp, "full.bin")
			if err := os.WriteFile(target+".part", []byte(oldFile), 0644); err != nil {
				t.Fatal(err)
			}
			ready := te.HandleInit(proto.FileTransferInit{TransferID: "t-full", Direction: "upload", Path: target, Size: c.size})
			if !ready.Accepted {
				t.Fatalf("init 应被接受: %s", ready.Reason)
			}
			if strings.HasPrefix(ready.Reason, "ALREADY_COMPLETE") {
				t.Fatalf("磁盘上等大的 .part 是别的文件,不能当成这次上传已完成: %s", ready.Reason)
			}
			if ready.ResumeOffset != 0 {
				t.Fatalf("不带摘要的上传应从头收,实际 resume=%d", ready.ResumeOffset)
			}
			result, got := finishUpload(t, te, target, ready, []byte(newFile))
			if !result.Success {
				t.Fatalf("上传应成功: %+v", result)
			}
			if got != newFile {
				t.Errorf("目标文件应是这次上传的内容 %q,实际 %q", newFile, got)
			}
		})
	}
}

// 对照:带期望摘要的上传照旧续传(最后核对整文件,接错了会失败),已满的照旧走快路径。
func TestUploadWithExpectedHashStillResumes(t *testing.T) {
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "resume.bin")
	if err := os.WriteFile(target+".part", []byte(newFile[:4]), 0644); err != nil {
		t.Fatal(err)
	}
	ready := te.HandleInit(proto.FileTransferInit{
		TransferID: "t-resume", Direction: "upload", Path: target, Size: int64(len(newFile)), SHA256: computeTestSHA256(t, []byte(newFile)),
	})
	if !ready.Accepted || ready.ResumeOffset != 4 {
		t.Fatalf("带摘要的上传应从 .part 的长度续传: accepted=%v reason=%q resume=%d", ready.Accepted, ready.Reason, ready.ResumeOffset)
	}
	result, got := finishUpload(t, te, target, ready, []byte(newFile))
	if !result.Success || got != newFile {
		t.Fatalf("续传应成功、内容完整: %+v got=%q", result, got)
	}

	// 带摘要、内容也对的等大 .part:快路径
	te2, tmp2 := newIntegrityEngine(t)
	target2 := filepath.Join(tmp2, "done.bin")
	if err := os.WriteFile(target2+".part", []byte(newFile), 0644); err != nil {
		t.Fatal(err)
	}
	ready2 := te2.HandleInit(proto.FileTransferInit{
		TransferID: "t-done", Direction: "upload", Path: target2, Size: int64(len(newFile)), SHA256: computeTestSHA256(t, []byte(newFile)),
	})
	if !ready2.Accepted || !strings.HasPrefix(ready2.Reason, "ALREADY_COMPLETE:") {
		t.Fatalf("带摘要、内容也对的等大 .part 应走快路径: accepted=%v reason=%q", ready2.Accepted, ready2.Reason)
	}
	if got, err := os.ReadFile(target2); err != nil || !bytes.Equal(got, []byte(newFile)) {
		t.Fatalf("快路径之后目标文件应是 .part 的内容: %v %q", err, got)
	}
}
