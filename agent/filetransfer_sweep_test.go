package main

// 孤儿分片清扫不能拆掉还在进行的上传,也不能碰用户自己的文件(第五轮第十五批)。
//
// 清扫每 30 分钟一轮,删 workspace 顶层里「2 小时没人动、且不是活跃传输路径」的 *.ftpart* 与 *.part。
// 修前只保护此刻正在接收的那一片:一次上传里早已传完的分片不再占着路径——总时长超过约 2 小时的上传
// (慢链路上传几 GB 很常见),到合并时早期的分片已经被删,合并报「分片不全」、整次失败,重试也传不完。
// 匹配也过宽:名字里只要含 .ftpart、或以 .part 结尾的文件都会被删——workspace 是相对路径上传的默认落点,
// 用户一个叫 xxx.part 的正经文件放满 2 小时就会被 Agent 悄悄删掉。
// 这里直接调清扫函数(可独立测试),文件的时间用 os.Chtimes 摆到 3 小时前。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// sweepEngine 造一个 workspace 在临时目录里的引擎,收尾时把它还挂着的会话收掉。
func sweepEngine(t *testing.T) *TransferEngine {
	t.Helper()
	te := &TransferEngine{
		sessions:  make(map[string]*transferSession),
		pathInUse: make(map[string]struct{}),
		policy:    &fileTransferPolicy{check: allowAllPaths},
		workspace: t.TempDir(),
	}
	t.Cleanup(func() {
		te.mu.Lock()
		ids := make([]string, 0, len(te.sessions))
		for id := range te.sessions {
			ids = append(ids, id)
		}
		te.mu.Unlock()
		for _, id := range ids {
			te.completeUpload(id, false, 0, "cleanup", func(proto.FileTransferComplete) {})
		}
	})
	return te
}

// agedFile 造一个 3 小时前的文件。
func agedFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// startChunk 走产品里的 HandleInit,让 path 成为「正在接收的分片」;返回会话 ID。
func startChunk(t *testing.T, te *TransferEngine, path string) string {
	t.Helper()
	id := "x-" + filepath.Base(path) + fmt.Sprint(time.Now().UnixNano())
	ready := te.HandleInit(proto.FileTransferInit{
		TransferID: id, Direction: "upload", Path: path, Size: 100,
	})
	if !ready.Accepted {
		t.Fatalf("%s 的上传应被接受,实际: %s", filepath.Base(path), ready.Reason)
	}
	return id
}

// earlyParts 造「同一次上传里早已传完的三片」:big.bin.ftpart0000 ~ 0002,都是 3 小时前的。
func earlyParts(t *testing.T, ws string) []string {
	t.Helper()
	var out []string
	for i := 0; i < 3; i++ {
		p := filepath.Join(ws, fmt.Sprintf("big.bin.ftpart%04d", i))
		agedFile(t, p)
		out = append(out, p)
	}
	return out
}

// clientGoesAway 模拟客户端走了:会话被空闲清扫收掉,路径占用释放,.part 留着等续传。
func clientGoesAway(te *TransferEngine) {
	time.Sleep(5 * time.Millisecond)
	te.sweepIdleSessions(time.Millisecond)
}

// 一次上传还在进行(第四片正在接收):早已传完的三片不是孤儿。
func TestSweepKeepsEarlyPartsOfAnUploadInProgress(t *testing.T) {
	te := sweepEngine(t)
	early := earlyParts(t, te.workspace)
	startChunk(t, te, filepath.Join(te.workspace, "big.bin.ftpart0003"))

	te.sweepOrphanParts(2 * time.Hour)

	for _, p := range early {
		if !exists(p) {
			t.Errorf("还在进行的上传里早已传完的分片被当成孤儿删掉了: %s", filepath.Base(p))
		}
	}
}

// 最后一片刚传完、已经没有「正在接收」的传输了:合并、列分片、重试退避那几分钟里,早期的分片同样不是孤儿。
func TestSweepKeepsEarlyPartsWhenNoChunkIsInFlight(t *testing.T) {
	te := sweepEngine(t)
	early := earlyParts(t, te.workspace)
	last := filepath.Join(te.workspace, "big.bin.ftpart0003")
	startChunk(t, te, last)
	// 客户端把这一片发完了:会话结束、临时名换成正式名(这里直接摆出结果)
	clientGoesAway(te)
	if err := os.Rename(last+".part", last); err != nil {
		t.Fatal(err)
	}

	te.sweepOrphanParts(2 * time.Hour)

	for _, p := range early {
		if !exists(p) {
			t.Errorf("最后一片刚传完,早期的分片不该被当成孤儿删掉: %s", filepath.Base(p))
		}
	}
}

// 真没人要的分片照旧要清:进程启动以来这个家族没见过任何分片,文件又放了 3 小时(控制组,修前修后都该过)。
func TestSweepStillRemovesOrphanParts(t *testing.T) {
	te := sweepEngine(t)
	done := filepath.Join(te.workspace, "old.bin.ftpart0000")
	half := filepath.Join(te.workspace, "old.bin.ftpart0001.part")
	agedFile(t, done)
	agedFile(t, half)

	te.sweepOrphanParts(2 * time.Hour)

	for _, p := range []string{done, half} {
		if exists(p) {
			t.Errorf("没人要的分片应被清掉: %s", filepath.Base(p))
		}
	}
}

// 用户自己的文件不碰:workspace 是相对路径上传的默认落点,名字像分片、或以 .part 结尾的文件未必是 Agent 写的。
// Agent 自己这一次写的半成品(整文件上传开了头、客户端走了)照旧要清。
func TestSweepLeavesFilesItDidNotWrite(t *testing.T) {
	te := sweepEngine(t)
	ws := te.workspace
	user := []string{"notes.part", "report.ftpart", "a.ftpart.bin"}
	for _, n := range user {
		agedFile(t, filepath.Join(ws, n))
	}
	target := filepath.Join(ws, "tool.zip")
	startChunk(t, te, target)
	clientGoesAway(te) // 客户端走了:空闲清扫收掉会话,.part 留着等续传
	if !exists(target + ".part") {
		t.Fatal("整文件上传开了头之后 .part 应还在")
	}
	agedFile(t, target+".part")

	te.sweepOrphanParts(2 * time.Hour)

	for _, n := range user {
		if !exists(filepath.Join(ws, n)) {
			t.Errorf("用户自己的文件被当成孤儿删掉了: %s", n)
		}
	}
	if exists(target + ".part") {
		t.Errorf("Agent 自己写的半成品放了 3 小时,应被清掉")
	}
}

// 分片名的认法:<基名>.ftpart<序号>[.part];别的都不算。
func TestPartFamilyRecognizesOnlyChunkParts(t *testing.T) {
	for _, c := range []struct {
		name, family string
		ok           bool
	}{
		{"big.bin.ftpart0003", "big.bin", true},
		{"big.bin.ftpart0003.part", "big.bin", true},
		{"a.b.ftpart12", "a.b", true},
		{"archive.ftpart00001.part", "archive", true},
		{"a.ftpart1.bin.ftpart0003", "a.ftpart1.bin", true}, // 基名自己带 .ftpart:认最后一个
		{"report.ftpart", "", false},
		{"x.ftpart.bin", "", false},
		{"a.ftpart1.bin", "", false},
		{"notes.part", "", false},
		{"ftpart0001", "", false},
		{"big.bin.ftpart00a", "", false},
	} {
		family, ok := partFamily(c.name)
		if ok != c.ok || family != c.family {
			t.Errorf("%q: 应得 (%q, %v),实际 (%q, %v)", c.name, c.family, c.ok, family, ok)
		}
	}
}

// 家族安静超过阈值之后(再没有这一家的分片开始接收),早期的分片重新变成可清的孤儿——
// 否则一次没人管的半截上传永远占着盘。没过期的新分片照旧不碰。
func TestSweepReclaimsPartsOnceTheirUploadGoesQuiet(t *testing.T) {
	te := sweepEngine(t)
	early := earlyParts(t, te.workspace)
	last := filepath.Join(te.workspace, "big.bin.ftpart0003")
	startChunk(t, te, last)
	clientGoesAway(te)
	if err := os.Rename(last+".part", last); err != nil {
		t.Fatal(err)
	}
	te.mu.Lock()
	te.familySeen["big.bin"] = time.Now().Add(-3 * time.Hour)
	te.mu.Unlock()

	te.sweepOrphanParts(2 * time.Hour)

	for _, p := range early {
		if exists(p) {
			t.Errorf("家族 3 小时没动静,早期的分片应被清掉: %s", filepath.Base(p))
		}
	}
	if !exists(last) {
		t.Errorf("没过期的新分片不该被删")
	}
}

// 保护只认同一家族:别的文件在传,不保护这一家的旧分片。
func TestSweepProtectsOnlyTheFamilyInFlight(t *testing.T) {
	te := sweepEngine(t)
	early := earlyParts(t, te.workspace)
	startChunk(t, te, filepath.Join(te.workspace, "other.bin.ftpart0003"))

	te.sweepOrphanParts(2 * time.Hour)

	for _, p := range early {
		if exists(p) {
			t.Errorf("别的家族在传,这一家的孤儿分片应被清掉: %s", filepath.Base(p))
		}
	}
}

// 上传收尾(成功、失败都一样)之后,「自己写过的半成品」的记录要划掉,免得长跑的进程越攒越多。
func TestOwnedTempRecordIsDroppedWhenTheUploadEnds(t *testing.T) {
	te := sweepEngine(t)
	target := filepath.Join(te.workspace, "tool.zip")
	id := startChunk(t, te, target)
	te.mu.Lock()
	n := len(te.ownedTemp)
	te.mu.Unlock()
	if n != 1 {
		t.Fatalf("开了头的 .part 应记下 1 条,实际 %d 条", n)
	}
	te.completeUpload(id, false, 0, "cleanup", func(proto.FileTransferComplete) {})
	te.mu.Lock()
	n = len(te.ownedTemp)
	te.mu.Unlock()
	if n != 0 {
		t.Errorf("上传收尾之后记录应划掉,实际还剩 %d 条", n)
	}
}

// 已满快路径(.part 已满、直接改名完成)同样要划掉记录——它不建会话,不走 completeUpload。
func TestOwnedTempRecordIsDroppedByTheFastPath(t *testing.T) {
	te := sweepEngine(t)
	target := filepath.Join(te.workspace, "tool.zip")
	if err := os.WriteFile(target+".part", []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	// 上一回的会话开着这个半成品(客户端走了):记录还在
	te.mu.Lock()
	te.noteLocked(&te.ownedTemp, target+".part")
	te.mu.Unlock()
	// 带上期望摘要:不带摘要的上传不认磁盘上的 .part(第五轮第十七批),走不到快路径
	ready := te.HandleInit(proto.FileTransferInit{TransferID: "x-fast", Direction: "upload", Path: target, Size: 5,
		SHA256: computeTestSHA256(t, []byte("hello"))})
	if !ready.Accepted || !strings.HasPrefix(ready.Reason, "ALREADY_COMPLETE:") {
		t.Fatalf(".part 已满应走快路径直接完成,实际: accepted=%v reason=%q", ready.Accepted, ready.Reason)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "hello" {
		t.Fatalf("快路径应把 .part 改名成目标文件,实际 err=%v content=%q", err, got)
	}
	te.mu.Lock()
	n := len(te.ownedTemp)
	te.mu.Unlock()
	if n != 0 {
		t.Errorf("快路径完成之后记录应划掉,实际还剩 %d 条", n)
	}
}
