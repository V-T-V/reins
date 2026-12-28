package main

// 续传不再整文件重算哈希:哈希检查点(第五轮第十九批)。
//
// 续传时 Agent 要把已有的 .part 读一遍喂给 SHA-256,算出来的才是整文件的摘要。修前每次续传都从第 0 个字节算起,
// 而这跑在 Agent 的读循环里:半截大了 Relay 等 ready 等不到(30 秒,回 504),再大 Agent 自己的看门狗把连接掐掉
// (真机:48GiB 的半截算了 60 秒)。现在上传过程中每写满 hashCheckpointEvery 字节就把哈希的中间状态存到
// <目标>.part.hashck,续传时只补算检查点之后的那一截。
//
// 这些用例把 hashCheckpointEvery 调到 1000 字节,看 te.hashFed(续传前重算了多少字节)和最终摘要对不对。

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// checkpointContent 5000 字节;每段 250 字节发,检查点间隔 1000 → 正好落在 1000、2000…处。
var checkpointContent = bytes.Repeat([]byte("0123456789"), 500)

func smallCheckpoints(t *testing.T) {
	t.Helper()
	old := hashCheckpointEvery
	hashCheckpointEvery = 1000
	t.Cleanup(func() { hashCheckpointEvery = old })
}

func fileSizeOr(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("看文件大小 %s: %v", path, err)
	}
	return info.Size()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// hashedInit 带期望摘要的上传 init。
func hashedInit(t *testing.T, id, target string, content []byte) proto.FileTransferInit {
	t.Helper()
	return proto.FileTransferInit{
		TransferID: id, Direction: "upload", Path: target, Size: int64(len(content)), SHA256: computeTestSHA256(t, content),
	}
}

// sendPrefix 像 Relay 那样把 content 的前 n 字节一段一段发过去(每段 250 字节),不发 isLast。
func sendPrefix(te *TransferEngine, id string, content []byte, n int) {
	for off := 0; off < n; off += 250 {
		end := off + 250
		if end > n {
			end = n
		}
		te.ReceiveUploadData(id, content[off:end], false,
			func(proto.FileTransferProgress) {}, func(proto.FileTransferComplete) {})
	}
}

// interruptedUpload 带摘要的上传发到 n 字节之后断了(Relay 发带 keep_partial 的取消):留下半截与检查点。
func interruptedUpload(t *testing.T, te *TransferEngine, id, target string, content []byte, n int) {
	t.Helper()
	ready := te.HandleInit(hashedInit(t, id, target, content))
	if !ready.Accepted {
		t.Fatalf("init 应被接受: %s", ready.Reason)
	}
	sendPrefix(te, id, content, n)
	te.Interrupt(id)
	if got := fileSizeOr(t, target+".part"); got != int64(n) {
		t.Fatalf("半截应已有 %d 字节,实际 %d", n, got)
	}
}

func readCheckpoint(t *testing.T, partPath string) hashCheckpoint {
	t.Helper()
	raw, err := os.ReadFile(hashCheckpointPath(partPath))
	if err != nil {
		t.Fatalf("读检查点: %v", err)
	}
	var ck hashCheckpoint
	if err := json.Unmarshal(raw, &ck); err != nil {
		t.Fatalf("检查点不是 JSON: %v", err)
	}
	return ck
}

// assertNoLeftovers 上传结束(.part 不在了)之后检查点与它的临时文件也不该在。
func assertNoLeftovers(t *testing.T, target, what string) {
	t.Helper()
	part := target + ".part"
	if fileExists(part) {
		t.Errorf("%s:.part 应已不在", what)
	}
	if fileExists(hashCheckpointPath(part)) {
		t.Errorf("%s:.part 已经不在了,检查点应跟着删", what)
	}
	if fileExists(hashCheckpointPath(part) + ".tmp") {
		t.Errorf("%s:检查点的临时文件不该留", what)
	}
}

// 上传到一半断了:检查点停在最后一个写满的间隔上,半截留着。
func TestInterruptedUploadLeavesACheckpointBehindThePart(t *testing.T) {
	smallCheckpoints(t)
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	interruptedUpload(t, te, "ck-1", target, checkpointContent, 2500)

	if ck := readCheckpoint(t, target+".part"); ck.Offset != 2000 {
		t.Errorf("写满两个间隔之后检查点应在 2000 处,实际 %+v", ck)
	}
	if fileExists(hashCheckpointPath(target+".part") + ".tmp") {
		t.Error("检查点落盘之后不该留临时文件")
	}
}

// 同一个文件重传:只补算检查点之后的那一截,算出来的仍是整文件的摘要。
func TestResumedUploadHashesOnlySinceTheCheckpoint(t *testing.T) {
	smallCheckpoints(t)
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	content := checkpointContent
	interruptedUpload(t, te, "ck-1", target, content, 2500)

	te.hashFed.Store(0)
	ready := te.HandleInit(hashedInit(t, "ck-2", target, content))
	if !ready.Accepted || ready.ResumeOffset != 2500 {
		t.Fatalf("重传应从 2500 续: accepted=%v resume=%d reason=%s", ready.Accepted, ready.ResumeOffset, ready.Reason)
	}
	if fed := te.hashFed.Load(); fed != 500 {
		t.Errorf("续传前只该补算检查点(2000)之后的 500 字节,实际重算了 %d 字节", fed)
	}
	result, got := finishUpload(t, te, target, ready, content)
	if !result.Success || got != string(content) {
		t.Errorf("续传之后整文件摘要应核对通过: success=%v err=%s 内容一致=%v", result.Success, result.Error, got == string(content))
	}
	assertNoLeftovers(t, target, "上传完成之后")
}

// 旧版本 Agent 留下的半截没有检查点:这一次还是整个算一遍,但算完把检查点挪到半截的末尾——下一次不用再算。
func TestPartWithoutACheckpointIsHashedWholeAndGetsOne(t *testing.T) {
	smallCheckpoints(t)
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	content := checkpointContent
	if err := os.WriteFile(target+".part", content[:2500], 0644); err != nil {
		t.Fatal(err)
	}

	ready := te.HandleInit(hashedInit(t, "ck-old", target, content))
	if !ready.Accepted || ready.ResumeOffset != 2500 {
		t.Fatalf("应从 2500 续: accepted=%v resume=%d reason=%s", ready.Accepted, ready.ResumeOffset, ready.Reason)
	}
	if fed := te.hashFed.Load(); fed != 2500 {
		t.Errorf("没有检查点时整个半截都要算一遍(2500 字节),实际 %d", fed)
	}
	if ck := readCheckpoint(t, target+".part"); ck.Offset != 2500 {
		t.Errorf("算完之后检查点应在半截的末尾(2500),实际 %+v", ck)
	}
	te.Interrupt("ck-old")
	te.hashFed.Store(0)
	ready2 := te.HandleInit(hashedInit(t, "ck-old-2", target, content))
	if !ready2.Accepted || ready2.ResumeOffset != 2500 {
		t.Fatalf("再续一次应仍从 2500 续: accepted=%v resume=%d reason=%s", ready2.Accepted, ready2.ResumeOffset, ready2.Reason)
	}
	if fed := te.hashFed.Load(); fed != 0 {
		t.Errorf("有了末尾的检查点,再续传不该重算任何字节,实际 %d", fed)
	}
	result, got := finishUpload(t, te, target, ready2, content)
	if !result.Success || got != string(content) {
		t.Errorf("整文件摘要应核对通过: success=%v err=%s", result.Success, result.Error)
	}
}

// Agent 重启之后(新的 TransferEngine、同一个 workspace)半截与检查点都还在:照样只补算检查点之后的。
// 断点不在间隔上(1750):检查点停在 1000,要补算 750。
func TestResumeAfterRestartUsesTheCheckpoint(t *testing.T) {
	smallCheckpoints(t)
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	content := checkpointContent
	interruptedUpload(t, te, "ck-1", target, content, 1750)
	te.CloseAll()

	restarted, _ := newIntegrityEngine(t)
	restarted.workspace = tmp
	restarted.hashFed.Store(0)
	ready := restarted.HandleInit(hashedInit(t, "ck-2", target, content))
	if !ready.Accepted || ready.ResumeOffset != 1750 {
		t.Fatalf("重启后应从 1750 续: accepted=%v resume=%d reason=%s", ready.Accepted, ready.ResumeOffset, ready.Reason)
	}
	if fed := restarted.hashFed.Load(); fed != 750 {
		t.Errorf("只该补算检查点(1000)之后的 750 字节,实际 %d", fed)
	}
	result, got := finishUpload(t, restarted, target, ready, content)
	if !result.Success || got != string(content) {
		t.Errorf("整文件摘要应核对通过: success=%v err=%s", result.Success, result.Error)
	}
}

// 已满快路径(.part 与声明等大、isLast 没到)同样只补算检查点之后的那一截。
// 文件 4900 字节、每段 250:检查点停在 4000,要补算 900。
func TestFullPartIsVerifiedFromItsCheckpoint(t *testing.T) {
	smallCheckpoints(t)
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	content := checkpointContent[:4900]
	ready := te.HandleInit(hashedInit(t, "ck-1", target, content))
	if !ready.Accepted {
		t.Fatalf("init 应被接受: %s", ready.Reason)
	}
	sendPrefix(te, "ck-1", content, len(content)) // 全部写完,但 isLast 没到
	te.Interrupt("ck-1")
	if ck := readCheckpoint(t, target+".part"); ck.Offset != 4000 {
		t.Fatalf("检查点应在 4000 处,实际 %+v", ck)
	}

	te.hashFed.Store(0)
	ready2 := te.HandleInit(hashedInit(t, "ck-2", target, content))
	if !ready2.Accepted || !strings.HasPrefix(ready2.Reason, "ALREADY_COMPLETE:") {
		t.Fatalf("半截已满且摘要对得上,应走已满快路径: accepted=%v reason=%s", ready2.Accepted, ready2.Reason)
	}
	if fed := te.hashFed.Load(); fed != 900 {
		t.Errorf("已满快路径只该补算检查点(4000)之后的 900 字节,实际 %d", fed)
	}
	if got := fileSizeOr(t, target); got != 4900 {
		t.Errorf("快路径应把半截改名成目标文件(4900 字节),实际 %d", got)
	}
	assertNoLeftovers(t, target, "快路径完成之后")
}

// 检查点对不上半截就不能用:位置超过了半截的长度(写完检查点之后半截被截短过)、文件损坏、状态长度不对——
// 都当作没有检查点,整个半截重算;结果照旧要对。
func TestCheckpointThatCannotBeTrustedIsIgnored(t *testing.T) {
	smallCheckpoints(t)
	for _, c := range []struct {
		name  string
		wreck func(t *testing.T, partPath string)
	}{
		{"位置超过了半截的长度", func(t *testing.T, partPath string) {
			if err := os.Truncate(partPath, 1500); err != nil { // 半截 4000 → 1500,检查点还在 4000 处
				t.Fatal(err)
			}
		}},
		{"文件损坏", func(t *testing.T, partPath string) {
			if err := os.WriteFile(hashCheckpointPath(partPath), []byte("{not json"), 0644); err != nil {
				t.Fatal(err)
			}
		}},
		{"状态长度不对", func(t *testing.T, partPath string) {
			if err := os.WriteFile(hashCheckpointPath(partPath), []byte(`{"v":1,"offset":2000,"state":"AAAA"}`), 0644); err != nil {
				t.Fatal(err)
			}
		}},
		{"版本不认识", func(t *testing.T, partPath string) {
			// 一份完好的检查点,只把版本号改掉:状态是好的也不该用——将来的格式未必向后兼容
			raw, err := os.ReadFile(hashCheckpointPath(partPath))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(raw, []byte(`"v":1`)) {
				t.Fatalf("检查点里找不到版本号: %s", raw)
			}
			patched := bytes.Replace(raw, []byte(`"v":1`), []byte(`"v":2`), 1)
			if err := os.WriteFile(hashCheckpointPath(partPath), patched, 0644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			te, tmp := newIntegrityEngine(t)
			target := filepath.Join(tmp, "app.bin")
			content := checkpointContent
			interruptedUpload(t, te, "ck-1", target, content, 4000)
			c.wreck(t, target+".part")

			te.hashFed.Store(0)
			ready := te.HandleInit(hashedInit(t, "ck-2", target, content))
			want := fileSizeOr(t, target+".part")
			if !ready.Accepted || ready.ResumeOffset != want {
				t.Fatalf("应从 %d 续: accepted=%v resume=%d reason=%s", want, ready.Accepted, ready.ResumeOffset, ready.Reason)
			}
			if fed := te.hashFed.Load(); fed != want {
				t.Errorf("检查点不可信,整个半截(%d 字节)都要重算,实际 %d", want, fed)
			}
			result, got := finishUpload(t, te, target, ready, content)
			if !result.Success || got != string(content) {
				t.Errorf("整文件摘要应核对通过: success=%v err=%s", result.Success, result.Error)
			}
		})
	}
}

// 半截读不了(续传前要把已有内容喂给哈希,读不出来):丢掉它从头收,检查点一起走。
func TestUnreadablePartIsDiscardedWithItsCheckpoint(t *testing.T) {
	smallCheckpoints(t)
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	content := checkpointContent
	interruptedUpload(t, te, "ck-1", target, content, 2500)
	te.feedFail = func(int64) error { return errors.New("注入的读错误") } // 只在测试里设:半截读不了

	ready := te.HandleInit(hashedInit(t, "ck-2", target, content))
	te.feedFail = nil
	if !ready.Accepted || ready.ResumeOffset != 0 {
		t.Fatalf("半截读不了应丢掉它从头收: accepted=%v resume=%d reason=%s", ready.Accepted, ready.ResumeOffset, ready.Reason)
	}
	if fileExists(target+".part") && fileSizeOr(t, target+".part") != 0 {
		t.Errorf("读不了的半截应被丢掉,实际还有 %d 字节", fileSizeOr(t, target+".part"))
	}
	if fileExists(hashCheckpointPath(target + ".part")) {
		t.Error("半截丢掉了,它的检查点应跟着删")
	}
	result, got := finishUpload(t, te, target, ready, content)
	if !result.Success || got != string(content) {
		t.Errorf("从头传完应成功: success=%v err=%s", result.Success, result.Error)
	}
}

// 旧半截整截重算的那一遍要边算边落检查点:算到一半 Agent 被重启、连接被掐,已经算过的部分下一次就不用再算。
// 这里让「喂给哈希」在读满 128KB 之后再停掉(相当于进程在那一步没了),看盘上留下了什么。
// 检查点间隔设成 64KB(喂哈希一块就是 64KB):读满 64KB、128KB 时各落一次。
func TestWholePartRehashLeavesCheckpointsAsItGoes(t *testing.T) {
	old := hashCheckpointEvery
	hashCheckpointEvery = 1 << 16
	t.Cleanup(func() { hashCheckpointEvery = old })
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	content := bytes.Repeat([]byte("0123456789"), 20000) // 200,000 字节
	partLen := 150000
	if err := os.WriteFile(target+".part", content[:partLen], 0644); err != nil {
		t.Fatal(err)
	}
	te.feedFail = func(fed int64) error {
		if fed >= 2<<16 {
			return errors.New("算到一半停了")
		}
		return nil
	}
	if _, err := te.feedPartToHash(target+".part", int64(partLen), sha256.New(), true, nil); err == nil {
		t.Fatal("注入的读错误没有生效")
	}
	te.feedFail = nil
	if ck := readCheckpoint(t, target+".part"); ck.Offset != 2<<16 {
		t.Errorf("停掉之前应已经落了 128KB 处的检查点,实际 %+v", ck)
	}
	// 下一次续传:从 128KB 处接着算,结果照旧要对(文件 200KB、半截 150KB:走的是续传,不是已满快路径)
	te.hashFed.Store(0)
	ready := te.HandleInit(hashedInit(t, "ck-2", target, content))
	if !ready.Accepted || ready.ResumeOffset != int64(partLen) {
		t.Fatalf("应从 %d 续: accepted=%v resume=%d reason=%s", partLen, ready.Accepted, ready.ResumeOffset, ready.Reason)
	}
	if fed := te.hashFed.Load(); fed != int64(partLen)-2<<16 {
		t.Errorf("只该补算检查点之后的 %d 字节,实际 %d", int64(partLen)-2<<16, fed)
	}
	result, got := finishUpload(t, te, target, ready, content)
	if !result.Success || got != string(content) {
		t.Errorf("整文件摘要应核对通过: success=%v err=%s", result.Success, result.Error)
	}
}

// 半截的长度不在间隔上(150,000 字节、间隔 64KB):逐块落检查点的那条路停在 128KB,最后 22KB 全靠「算完在半截末尾
// 补一个」。没有这一补,下一次续传要多算 22KB——生产上间隔是 64MiB,多算的就是最多 64MiB。
func TestWholePartRehashEndsWithACheckpointAtTheEnd(t *testing.T) {
	old := hashCheckpointEvery
	hashCheckpointEvery = 1 << 16
	t.Cleanup(func() { hashCheckpointEvery = old })
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	content := bytes.Repeat([]byte("0123456789"), 20000) // 200,000 字节
	partLen := 150000
	if err := os.WriteFile(target+".part", content[:partLen], 0644); err != nil {
		t.Fatal(err)
	}

	ready := te.HandleInit(hashedInit(t, "ck-1", target, content))
	if !ready.Accepted || ready.ResumeOffset != int64(partLen) {
		t.Fatalf("应从 %d 续: accepted=%v resume=%d reason=%s", partLen, ready.Accepted, ready.ResumeOffset, ready.Reason)
	}
	if ck := readCheckpoint(t, target+".part"); ck.Offset != int64(partLen) {
		t.Fatalf("算完之后检查点应在半截的末尾(%d),实际 %+v", partLen, ck)
	}
	te.Interrupt("ck-1")

	te.hashFed.Store(0)
	ready2 := te.HandleInit(hashedInit(t, "ck-2", target, content))
	if !ready2.Accepted || ready2.ResumeOffset != int64(partLen) {
		t.Fatalf("再续一次应仍从 %d 续: accepted=%v resume=%d reason=%s", partLen, ready2.Accepted, ready2.ResumeOffset, ready2.Reason)
	}
	if fed := te.hashFed.Load(); fed != 0 {
		t.Errorf("检查点就在半截末尾,不该再重算任何字节,实际 %d", fed)
	}
	result, got := finishUpload(t, te, target, ready2, content)
	if !result.Success || got != string(content) {
		t.Errorf("整文件摘要应核对通过: success=%v err=%s", result.Success, result.Error)
	}
}

// 检查点跟着 .part 走:.part 被删掉、改名、丢弃的每一条路上,检查点一起走。
func TestCheckpointDoesNotOutliveThePart(t *testing.T) {
	smallCheckpoints(t)
	content := checkpointContent
	t.Run("校验失败", func(t *testing.T) {
		te, tmp := newIntegrityEngine(t)
		target := filepath.Join(tmp, "app.bin")
		interruptedUpload(t, te, "ck-1", target, content, 2500)
		// 重传的内容与半截不是同一个文件:整文件摘要对不上
		other := append(append([]byte{}, content[:2500]...), bytes.Repeat([]byte("X"), 2500)...)
		ready := te.HandleInit(hashedInit(t, "ck-2", target, other))
		if !ready.Accepted {
			t.Fatalf("init 应被接受(摘要要到传完才核对): %s", ready.Reason)
		}
		result, _ := sendLast(te, "ck-2", content[2500:])
		if result.Success {
			t.Fatal("内容对不上,上传应失败")
		}
		assertNoLeftovers(t, target, "校验失败之后")
	})
	t.Run("取消", func(t *testing.T) {
		te, tmp := newIntegrityEngine(t)
		target := filepath.Join(tmp, "app.bin")
		interruptedUpload(t, te, "ck-1", target, content, 2500)
		ready := te.HandleInit(hashedInit(t, "ck-2", target, content))
		if !ready.Accepted {
			t.Fatalf("init 应被接受: %s", ready.Reason)
		}
		te.Cancel("ck-2")
		assertNoLeftovers(t, target, "取消之后")
	})
	t.Run("不带摘要的上传丢掉半截", func(t *testing.T) {
		te, tmp := newIntegrityEngine(t)
		target := filepath.Join(tmp, "app.bin")
		interruptedUpload(t, te, "ck-1", target, content, 2500)
		ready := te.HandleInit(proto.FileTransferInit{TransferID: "ck-2", Direction: "upload", Path: target, Size: int64(len(content))})
		if !ready.Accepted || ready.ResumeOffset != 0 {
			t.Fatalf("不带摘要的上传应从头收: accepted=%v resume=%d", ready.Accepted, ready.ResumeOffset)
		}
		if fileExists(hashCheckpointPath(target + ".part")) {
			t.Error("半截丢掉了,它的检查点应跟着删")
		}
		result, got := finishUpload(t, te, target, ready, content)
		if !result.Success || got != string(content) {
			t.Errorf("从头传完应成功: success=%v err=%s", result.Success, result.Error)
		}
		assertNoLeftovers(t, target, "从头传完之后")
	})
	t.Run("过大的半截被丢掉", func(t *testing.T) {
		te, tmp := newIntegrityEngine(t)
		target := filepath.Join(tmp, "app.bin")
		interruptedUpload(t, te, "ck-1", target, content, 2500)
		// 这次的文件只有 2000 字节:半截(2500)比它大,不是这次的半成品
		short := content[:2000]
		ready := te.HandleInit(hashedInit(t, "ck-2", target, short))
		if !ready.Accepted || ready.ResumeOffset != 0 {
			t.Fatalf("过大的半截应被丢掉、从头收: accepted=%v resume=%d reason=%s", ready.Accepted, ready.ResumeOffset, ready.Reason)
		}
		if fileExists(hashCheckpointPath(target + ".part")) {
			t.Error("半截丢掉了,它的检查点应跟着删")
		}
		result, got := finishUpload(t, te, target, ready, short)
		if !result.Success || got != string(short) {
			t.Errorf("从头传完应成功: success=%v err=%s", result.Success, result.Error)
		}
	})
	t.Run("孤儿清扫", func(t *testing.T) {
		te, tmp := newIntegrityEngine(t)
		target := filepath.Join(tmp, "app.bin")
		interruptedUpload(t, te, "ck-1", target, content, 2500)
		old := time.Now().Add(-3 * time.Hour)
		for _, p := range []string{target + ".part", hashCheckpointPath(target + ".part")} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		te.sweepOrphanParts(2 * time.Hour)
		if fileExists(target + ".part") {
			t.Fatalf("放了 3 小时的半截应被孤儿清扫删掉")
		}
		if fileExists(hashCheckpointPath(target + ".part")) {
			t.Error("清扫删了半截,它的检查点应跟着删")
		}
	})
}

// 不带期望摘要的上传不落检查点(这种上传不续传);从头收的时候旧检查点一并清掉。
func TestHashlessUploadWritesNoCheckpoint(t *testing.T) {
	smallCheckpoints(t)
	te, tmp := newIntegrityEngine(t)
	target := filepath.Join(tmp, "app.bin")
	content := checkpointContent
	if err := os.WriteFile(hashCheckpointPath(target+".part"), []byte(`{"v":1,"offset":100,"state":"AAAA"}`), 0644); err != nil {
		t.Fatal(err) // 不知谁留下的旧检查点(半截已经不在了)
	}
	ready := te.HandleInit(proto.FileTransferInit{TransferID: "ck-1", Direction: "upload", Path: target, Size: int64(len(content))})
	if !ready.Accepted {
		t.Fatalf("init 应被接受: %s", ready.Reason)
	}
	if fileExists(hashCheckpointPath(target + ".part")) {
		t.Error("从头收的上传用不上旧检查点,应清掉")
	}
	sendPrefix(te, "ck-1", content, 2500)
	if fileExists(hashCheckpointPath(target + ".part")) {
		t.Error("不带摘要的上传不续传,不该落检查点")
	}
	te.Interrupt("ck-1")
	// 半截还在;之后带摘要的上传来续它:没有检查点,整个算一遍(结果照旧要对)
	resumed := te.HandleInit(hashedInit(t, "ck-2", target, content))
	if !resumed.Accepted || resumed.ResumeOffset != 2500 {
		t.Fatalf("带摘要的上传应接着半截续: accepted=%v resume=%d reason=%s", resumed.Accepted, resumed.ResumeOffset, resumed.Reason)
	}
	result, got := finishUpload(t, te, target, resumed, content)
	if !result.Success || got != string(content) {
		t.Errorf("整文件摘要应核对通过: success=%v err=%s", result.Success, result.Error)
	}
}
