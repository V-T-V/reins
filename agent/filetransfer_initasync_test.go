package main

// 上传初始化不占读循环(第五轮第二十三批)。
//
// 修前 file_xfer_init 在读循环里同步处理:续传时要把已有的 .part 读一遍喂给 SHA-256(旧版本 Agent 留下的半截没有
// 哈希检查点,整个算一遍)、.part 已满时的快路径也是整文件算一遍——算多久,读循环就卡多久,这个 Agent 上别的
// 隧道、任务、文件传输全排在后面。
//
// 现在:占住 transferID 之后,耗时的部分放到自己的协程里,做完再回 ready。期间到的取消 / 中断记在占位的会话上,
// 初始化做完再照办;断线(CloseAll)的,算到当前这一块就收手——什么都不登记、什么都不回,半截原样留着,路径放掉。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// newInitEngine 建一个带路径策略的引擎,测试收尾时关掉所有会话(留着的文件句柄会让临时目录删不掉)。
func newInitEngine(t *testing.T) (*TransferEngine, string) {
	t.Helper()
	te, tmp := newIntegrityEngine(t)
	t.Cleanup(func() { te.CloseAll() })
	return te, tmp
}

// gateInit 把 id 这一次初始化卡在耗时部分之前,直到 release 被调用;entered 在它卡住的那一刻收到信号。
// 只卡第一次:同一 ID 后来再来的初始化(测试里用来查「ID 腾没腾出来」)不卡,免得把测试自己卡住。
func gateInit(t *testing.T, id string) (release func(), entered <-chan struct{}) {
	t.Helper()
	enteredCh := make(chan struct{}, 4)
	gate := make(chan struct{})
	var once, first sync.Once
	old := xferInitHook
	xferInitHook = func(got string) {
		if got != id {
			return
		}
		block := false
		first.Do(func() { block = true })
		if !block {
			return
		}
		enteredCh <- struct{}{}
		<-gate
	}
	t.Cleanup(func() {
		xferInitHook = old
		once.Do(func() { close(gate) })
	})
	return func() { once.Do(func() { close(gate) }) }, enteredCh
}

// pauseRehashAtFirstChunk 把「算哈希」卡在第一块之前(测试里当作「正在重算半截」的那一刻),直到 release 被调用;
// started 在它卡住的那一刻收到信号。之后每一块照常。
func pauseRehashAtFirstChunk(t *testing.T, te *TransferEngine) (started <-chan struct{}, release func()) {
	t.Helper()
	startedCh := make(chan struct{})
	gate := make(chan struct{})
	var first, openOnce sync.Once
	te.feedFail = func(fed int64) error {
		block := false
		first.Do(func() {
			block = true
			close(startedCh)
		})
		if block {
			<-gate
		}
		return nil
	}
	t.Cleanup(func() {
		te.feedFail = nil
		openOnce.Do(func() { close(gate) })
	})
	return startedCh, func() { openOnce.Do(func() { close(gate) }) }
}

// waitSignal 等一个信号,等不到就失败。
func waitSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s:一直没等到", what)
	}
}

// waitReady 等 ready 回来,等不到就失败。
func waitReady(t *testing.T, what string, ch <-chan proto.FileTransferReady) proto.FileTransferReady {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatalf("%s:一直没回 ready", what)
		return proto.FileTransferReady{}
	}
}

// partOnDisk 在 target.part 放好 content 的前 n 字节,没有哈希检查点(旧版本 Agent 留下的半截)。
func partOnDisk(t *testing.T, target string, content []byte, n int) {
	t.Helper()
	if err := os.WriteFile(target+".part", content[:n], 0o644); err != nil {
		t.Fatalf("放半截: %v", err)
	}
}

// TestUploadInitDoesNotHoldUpTheCaller 初始化卡在耗时部分(重算半截)的时候,调用方(读循环)不被拖住;
// 这会儿别的传输照样能初始化。
func TestUploadInitDoesNotHoldUpTheCaller(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "big.bin")
	partOnDisk(t, target, checkpointContent, 2500)
	release, entered := gateInit(t, "slow")
	init := hashedInit(t, "slow", target, checkpointContent)
	readies := make(chan proto.FileTransferReady, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		te.HandleInitAsync(init, func(r proto.FileTransferReady) { readies <- r })
	}()
	waitSignal(t, "初始化开始", entered)
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("初始化卡在耗时那一步,调用方(读循环)也跟着卡住了")
	}
	if other := te.HandleInit(hashedInit(t, "other", filepath.Join(tmp, "other.bin"), checkpointContent)); !other.Accepted {
		t.Fatalf("别的传输这时应能初始化,实际被拒: %s", other.Reason)
	}
	release()
	r := waitReady(t, "放行之后", readies)
	if !r.Accepted || r.ResumeOffset != 2500 {
		t.Fatalf("初始化做完应回 ready(续传偏移 2500),实际 %+v", r)
	}
}

// startGatedResume 起一次卡在耗时部分的续传初始化,返回收 ready 的通道和放行函数。
func startGatedResume(t *testing.T, te *TransferEngine, tmp, id string) (readies <-chan proto.FileTransferReady, release func()) {
	t.Helper()
	target := filepath.Join(tmp, id+".bin")
	partOnDisk(t, target, checkpointContent, 2500)
	releaseFn, entered := gateInit(t, id)
	init := hashedInit(t, id, target, checkpointContent)
	ch := make(chan proto.FileTransferReady, 1)
	go func() {
		te.HandleInitAsync(init, func(r proto.FileTransferReady) { ch <- r })
	}()
	waitSignal(t, "初始化开始", entered)
	return ch, releaseFn
}

// assertNothingComes 通道里不该有东西来。
func assertNothingComes(t *testing.T, what string, ch <-chan proto.FileTransferReady) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("%s:不该再回 ready,实际 %+v", what, r)
	case <-time.After(500 * time.Millisecond):
	}
}

// TestCancelDuringUploadInitIsAppliedAfterTheInit 初始化还没做完,取消先到了:这个 ID 先不腾出来(免得两次初始化
// 同时动一个 .part);初始化做完再取消——不回 ready、会话撤掉、.part 删掉、路径放掉。
func TestCancelDuringUploadInitIsAppliedAfterTheInit(t *testing.T) {
	te, tmp := newInitEngine(t)
	readies, release := startGatedResume(t, te, tmp, "cx")

	te.Cancel("cx") // 客户端等不及走了
	if r := te.HandleInit(hashedInit(t, "cx", filepath.Join(tmp, "cx.bin"), checkpointContent)); r.Accepted {
		t.Fatal("初始化还没做完,这个 ID 不该腾出来")
	}
	release()
	assertNothingComes(t, "取消了", readies)
	if te.HasSession("cx") {
		t.Error("取消之后会话应没了")
	}
	if fileExists(filepath.Join(tmp, "cx.bin.part")) {
		t.Error("取消上传应删掉 .part")
	}
	if r := te.HandleInit(hashedInit(t, "cx-next", filepath.Join(tmp, "cx.bin"), checkpointContent)); !r.Accepted {
		t.Fatalf("路径应已放掉,实际被拒: %s", r.Reason)
	}
}

// TestInterruptDuringUploadInitKeepsThePart 初始化还没做完,中断先到了(客户端的数据流断了):做完再中断——
// 不回 ready、会话撤掉,已收到的 .part 留着下次续传,路径放掉。
func TestInterruptDuringUploadInitKeepsThePart(t *testing.T) {
	te, tmp := newInitEngine(t)
	readies, release := startGatedResume(t, te, tmp, "ix")

	te.Interrupt("ix")
	if r := te.HandleInit(hashedInit(t, "ix", filepath.Join(tmp, "ix.bin"), checkpointContent)); r.Accepted {
		t.Fatal("初始化还没做完,这个 ID 不该腾出来")
	}
	release()
	assertNothingComes(t, "中断了", readies)
	if te.HasSession("ix") {
		t.Error("中断之后会话应没了")
	}
	if got := fileSizeOr(t, filepath.Join(tmp, "ix.bin.part")); got != 2500 {
		t.Errorf("中断应留下已收到的 2500 字节,实际 %d", got)
	}
	if r := te.HandleInit(hashedInit(t, "ix-next", filepath.Join(tmp, "ix.bin"), checkpointContent)); !r.Accepted {
		t.Fatalf("路径应已放掉,实际被拒: %s", r.Reason)
	}
}

// TestConnectionLostDuringUploadInitAbandonsIt 初始化还没做完,连接断了(CloseAll):收手——什么都不登记、
// 什么都不回,一个字节都不再算,半截原样留着,路径放掉。以前登记是无条件的,会在已经断掉的连接上留下一个
// 没人管的会话、占着路径。
func TestConnectionLostDuringUploadInitAbandonsIt(t *testing.T) {
	te, tmp := newInitEngine(t)
	readies, release := startGatedResume(t, te, tmp, "lx")

	te.CloseAll()
	release()
	assertNothingComes(t, "断线了", readies)
	if te.HasSession("lx") {
		t.Error("断线之后不该再登记会话")
	}
	if fed := te.hashFed.Load(); fed != 0 {
		t.Errorf("断线之后不该再算哈希,实际算了 %d 字节", fed)
	}
	if got := fileSizeOr(t, filepath.Join(tmp, "lx.bin.part")); got != 2500 {
		t.Errorf("断线时已有的半截应原样留着,实际 %d 字节", got)
	}
	if r := te.HandleInit(hashedInit(t, "lx-next", filepath.Join(tmp, "lx.bin"), checkpointContent)); !r.Accepted {
		t.Fatalf("路径应已放掉,实际被拒: %s", r.Reason)
	}
}

// TestConnectionLostMidRehashStopsAtTheNextChunk 重算半截算到一半连接断了:当前这一块算完就收手,不把剩下的算完;
// 不登记、回「作废」,半截原样留着,路径放掉(重连后的新传输入口是开的)。
func TestConnectionLostMidRehashStopsAtTheNextChunk(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "mid.bin")
	content := bytes.Repeat([]byte("01234567"), 128*1024) // 1MiB
	const partLen = 768 * 1024
	partOnDisk(t, target, content, partLen)
	started, release := pauseRehashAtFirstChunk(t, te)
	init := hashedInit(t, "mid", target, content)
	result := make(chan proto.FileTransferReady, 1)
	go func() { result <- te.HandleInit(init) }()
	waitSignal(t, "开始重算半截", started)

	te.CloseAll()
	// 断了之后、收手之前:半截还在被这次初始化读着,路径不能放——放了重连后的新传输就能来动同一个 .part
	if !pathLocked(te, target) {
		t.Error("断线之后、这次初始化收手之前,路径应还占着")
	}
	release()
	r := waitReady(t, "断线之后", result)
	if r.Accepted || !strings.Contains(r.Reason, "作废") {
		t.Fatalf("断线之后应回「作废」的拒绝,实际 %+v", r)
	}
	if fed := te.hashFed.Load(); fed == 0 || fed >= partLen {
		t.Errorf("断线之后应只多算一块就停,实际算了 %d 字节(半截 %d)", fed, partLen)
	}
	if te.HasSession("mid") {
		t.Error("断线之后不该登记会话")
	}
	if got := fileSizeOr(t, target+".part"); got != partLen {
		t.Errorf("半截应原样留着(%d 字节),实际 %d", partLen, got)
	}
	if pathLocked(te, target) {
		t.Error("收手之后路径应放掉")
	}
	if r := te.HandleInit(hashedInit(t, "mid-next", target, content)); !r.Accepted {
		t.Fatalf("路径应已放掉,实际被拒: %s", r.Reason)
	}
}

// TestFullPartFastPathAbandonedMidHashKeepsThePart .part 已满、整文件算到一半连接断了:收手——.part 原样留着
// (不当成校验失败删掉,也不改名成目标文件),它还是「自己写过的半成品」。
func TestFullPartFastPathAbandonedMidHashKeepsThePart(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "full-mid.bin")
	content := bytes.Repeat([]byte("01234567"), 32*1024) // 256KiB
	partOnDisk(t, target, content, len(content))
	started, release := pauseRehashAtFirstChunk(t, te)
	init := hashedInit(t, "fm", target, content)
	result := make(chan proto.FileTransferReady, 1)
	go func() { result <- te.HandleInit(init) }()
	waitSignal(t, "开始整文件算哈希", started)

	te.CloseAll()
	release()
	r := waitReady(t, "断线之后", result)
	if r.Accepted || !strings.Contains(r.Reason, "作废") {
		t.Fatalf("断线之后应回「作废」的拒绝,实际 %+v", r)
	}
	if got := fileSizeOr(t, target+".part"); got != int64(len(content)) {
		t.Errorf("半路作废应把 .part 原样留着(%d 字节),实际 %d", len(content), got)
	}
	if fileExists(target) {
		t.Error("半路作废不该把 .part 改名成目标文件")
	}
	if fed := te.hashFed.Load(); fed == 0 || fed >= int64(len(content)) {
		t.Errorf("断线之后应只多算一块就停,实际算了 %d 字节(整文件 %d)", fed, len(content))
	}
	// 收手发生在快路径里:没有「打开半截接着收」那一步
	if n := len(te.ownedTemp); n != 0 {
		t.Errorf("半路作废不该把 .part 当成重新打开的在途文件,实际记了 %d 条", n)
	}
}

// TestUploadDataArrivingBeforeReadyIsNotWritten 数据赶在 ready 之前到了(只有不守规矩的 Relay 才会这样):
// 这会儿会话只是「初始化中」的占位,文件还没打开——什么都不写、不发终态、回 false。
// 以前读循环被初始化占着,这种帧根本处理不到;现在处理得到,而占位的 file 是 nil:不拦的话 os.File 对 nil 写
// 回 invalid argument,被当成「写文件失败」——发一条终态、撤掉占位(初始化还在跑),还会去删一个叫 .part 的
// 相对路径文件。
func TestUploadDataArrivingBeforeReadyIsNotWritten(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "early.bin")
	release, entered := gateInit(t, "early")
	init := hashedInit(t, "early", target, checkpointContent)
	readies := make(chan proto.FileTransferReady, 1)
	go func() {
		te.HandleInitAsync(init, func(r proto.FileTransferReady) { readies <- r })
	}()
	waitSignal(t, "初始化开始", entered)

	var written bool
	terminals := 0
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("数据赶在 ready 之前到了,占位会话的文件还没打开: panic: %v", r)
			}
		}()
		written = te.ReceiveUploadData("early", checkpointContent[:100], false,
			func(proto.FileTransferProgress) {}, func(proto.FileTransferComplete) { terminals++ })
	}()
	if written || terminals != 0 {
		t.Fatalf("初始化还没做完,这一段什么都没写、不该发终态;实际 written=%v,终态 %d 条", written, terminals)
	}
	if !te.HasSession("early") {
		t.Error("来早的数据不该把初始化中的会话撤掉")
	}
	if fileExists(target + ".part") {
		t.Error("不该为来早的数据建出 .part")
	}
	release()
	if r := waitReady(t, "放行之后", readies); !r.Accepted {
		t.Fatalf("初始化做完应回 ready,实际 %+v", r)
	}
	if got := fileSizeOr(t, target+".part"); got != 0 {
		t.Errorf("来早的那一段不该写进 .part,实际 %d 字节", got)
	}
}

// TestIdleSweepLeavesAnInitInProgressAlone 初始化(重算半截)还没有进度可记,空闲清扫不能把它当空闲掐掉——
// 掐掉的话这次初始化白做,它占着的路径也没人放。
func TestIdleSweepLeavesAnInitInProgressAlone(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "sweep.bin")
	content := bytes.Repeat([]byte("01234567"), 128*1024) // 1MiB
	const partLen = 256 * 1024
	partOnDisk(t, target, content, partLen)
	started, release := pauseRehashAtFirstChunk(t, te)
	init := hashedInit(t, "sw", target, content)
	readies := make(chan proto.FileTransferReady, 1)
	go func() {
		te.HandleInitAsync(init, func(r proto.FileTransferReady) { readies <- r })
	}()
	waitSignal(t, "开始重算半截", started)

	if n := te.sweepIdleSessions(0); n != 0 {
		t.Errorf("初始化中的会话不算空闲,实际清掉了 %d 个", n)
	}
	release()
	r := waitReady(t, "清扫之后", readies)
	if !r.Accepted || r.ResumeOffset != partLen {
		t.Fatalf("初始化做完应回 ready(续传偏移 %d),实际 %+v", partLen, r)
	}
	if !te.HasSession("sw") {
		t.Fatal("初始化做完会话应在")
	}
	te.Cancel("sw")
	if r := te.HandleInit(hashedInit(t, "sw-next", target, content)); !r.Accepted {
		t.Fatalf("取消之后路径应放掉,实际被拒: %s", r.Reason)
	}
}

// TestDirectInitIsNotAbandonedWhenTheRelayConnectionDrops 直连上传的初始化做到一半,控制通道断了(重连):
// 直连的数据走另一条连接,这次初始化不该跟着作废——做完照样回 ready、会话留着,之后的 CloseAll 也不撤它。
func TestDirectInitIsNotAbandonedWhenTheRelayConnectionDrops(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "direct.bin")
	release, entered := gateInit(t, "dr")
	init := hashedInit(t, "dr", target, checkpointContent)
	result := make(chan proto.FileTransferReady, 1)
	go func() { result <- te.HandleInitDirect(init) }()
	waitSignal(t, "初始化开始", entered)

	te.CloseAll()
	release()
	if r := waitReady(t, "控制通道断开之后", result); !r.Accepted {
		t.Fatalf("直连的初始化不该跟着控制通道作废,实际 %+v", r)
	}
	te.CloseAll() // 再断一次(重连又失败):直连的会话照样留着
	if !te.HasSession("dr") {
		t.Fatal("控制通道再断,直连的会话不该被撤")
	}
	te.Cancel("dr")
	if r := te.HandleInit(hashedInit(t, "dr-next", target, checkpointContent)); !r.Accepted {
		t.Fatalf("取消之后路径应放掉,实际被拒: %s", r.Reason)
	}
}

// TestDownloadInitAsyncReportsReadyAndRegisters 下载的初始化经异步这条路:ready 照回、会话照登记。
func TestDownloadInitAsyncReportsReadyAndRegisters(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "dl.bin")
	if err := os.WriteFile(target, checkpointContent, 0o644); err != nil {
		t.Fatal(err)
	}
	readies := make(chan proto.FileTransferReady, 1)
	te.HandleInitAsync(proto.FileTransferInit{TransferID: "dl", Direction: "download", Path: target}, func(r proto.FileTransferReady) { readies <- r })
	r := waitReady(t, "下载初始化", readies)
	if !r.Accepted || r.Size != int64(len(checkpointContent)) {
		t.Fatalf("下载初始化应回 ready(带文件大小),实际 %+v", r)
	}
	if !te.HasSession("dl") {
		t.Error("下载会话应已登记")
	}
}

// TestFullPartFastPathAsyncReportsComplete .part 已满:快路径照走,ready 带 ALREADY_COMPLETE,文件改名到位。
func TestFullPartFastPathAsyncReportsComplete(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "full.bin")
	partOnDisk(t, target, checkpointContent, len(checkpointContent))
	readies := make(chan proto.FileTransferReady, 1)
	te.HandleInitAsync(hashedInit(t, "full", target, checkpointContent), func(r proto.FileTransferReady) { readies <- r })
	r := waitReady(t, "快路径", readies)
	if !r.Accepted || !strings.HasPrefix(r.Reason, "ALREADY_COMPLETE:") {
		t.Fatalf("已满快路径应回带 ALREADY_COMPLETE 的 ready,实际 %+v", r)
	}
	if fileExists(target+".part") || fileSizeOr(t, target) != int64(len(checkpointContent)) {
		t.Error(".part 应已改名为目标文件")
	}
	if te.HasSession("full") {
		t.Error("快路径不建会话")
	}
}

// TestConnectionLostDuringAShortInitAbandonsIt 没有耗时步骤的初始化(新上传没有半截可算、下载只是打开文件)做到
// 一半连接断了:登记那一关同样收手——不登记、不回 ready,路径放掉。
func TestConnectionLostDuringAShortInitAbandonsIt(t *testing.T) {
	cases := []struct {
		name   string
		noPart bool // 断线之后不该再建出 .part(收手发生在建文件之前)
		make   func(t *testing.T, tmp string) (proto.FileTransferInit, string)
	}{
		{"新上传", true, func(t *testing.T, tmp string) (proto.FileTransferInit, string) {
			target := filepath.Join(tmp, "fresh.bin")
			return hashedInit(t, "fx", target, checkpointContent), target
		}},
		{"下载", false, func(t *testing.T, tmp string) (proto.FileTransferInit, string) {
			target := filepath.Join(tmp, "dl-lost.bin")
			if err := os.WriteFile(target, checkpointContent, 0o644); err != nil {
				t.Fatal(err)
			}
			return proto.FileTransferInit{TransferID: "dx", Direction: "download", Path: target}, target
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			te, tmp := newInitEngine(t)
			init, target := tc.make(t, tmp)
			release, entered := gateInit(t, init.TransferID)
			readies := make(chan proto.FileTransferReady, 1)
			go func() {
				te.HandleInitAsync(init, func(r proto.FileTransferReady) { readies <- r })
			}()
			waitSignal(t, "初始化开始", entered)
			te.CloseAll()
			release()
			assertNothingComes(t, "断线了", readies)
			if te.HasSession(init.TransferID) {
				t.Error("断线之后不该登记会话")
			}
			if pathLocked(te, target) {
				t.Error("断线之后路径应放掉")
			}
			if tc.noPart && fileExists(target+".part") {
				t.Error("已经断了的初始化不该再去建 .part")
			}
		})
	}
}

// TestFullPartFastPathAbandonedWithACheckpointKeepsBoth 半截上留着检查点(只补算后一半)、算到一半连接断了:收手,
// .part 和检查点都留着——检查点说的是半截的真实内容,下一次续传还用得上。
func TestFullPartFastPathAbandonedWithACheckpointKeepsBoth(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "full-ck.bin")
	content := bytes.Repeat([]byte("01234567"), 32*1024) // 256KiB
	partOnDisk(t, target, content, len(content))
	const ckAt = 128 * 1024
	checkpointAt(t, target+".part", content, ckAt)
	started, release := pauseRehashAtFirstChunk(t, te)
	init := hashedInit(t, "fck", target, content)
	result := make(chan proto.FileTransferReady, 1)
	go func() { result <- te.HandleInit(init) }()
	waitSignal(t, "开始补算", started)

	te.CloseAll()
	release()
	r := waitReady(t, "断线之后", result)
	if r.Accepted || !strings.Contains(r.Reason, "作废") {
		t.Fatalf("断线之后应回「作废」的拒绝,实际 %+v", r)
	}
	if got := fileSizeOr(t, target+".part"); got != int64(len(content)) {
		t.Errorf("半路作废应把 .part 原样留着(%d 字节),实际 %d", len(content), got)
	}
	if fileExists(target) {
		t.Error("半路作废不该把 .part 改名成目标文件")
	}
	if ck := readCheckpoint(t, target+".part"); ck.Offset < ckAt || ck.Offset >= int64(len(content)) {
		t.Errorf("检查点应留着且不超过已算到的位置,实际 %+v", ck)
	}
	// 留下的检查点还准:从它接着算,摘要等于整文件的
	if got := hashFromCheckpoint(t, target+".part", int64(len(content))); got != computeTestSHA256(t, content) {
		t.Errorf("从留下的检查点接着算,摘要应等于整文件的,实际 %s", got)
	}
}

// checkpointAt 在 partPath 上留一个「算到了第 off 个字节」的哈希检查点(内容是 content 的前 off 字节)。
func checkpointAt(t *testing.T, partPath string, content []byte, off int64) {
	t.Helper()
	h := sha256.New()
	h.Write(content[:off])
	if err := writeHashCheckpoint(hashCheckpointPath(partPath), off, h); err != nil {
		t.Fatalf("落检查点: %v", err)
	}
}

// hashFromCheckpoint 像续传那样从半截留下的检查点接着算到末尾,返回整段半截的摘要。
func hashFromCheckpoint(t *testing.T, partPath string, n int64) string {
	t.Helper()
	h := sha256.New()
	from, used := loadHashCheckpoint(partPath, n, h)
	if !used {
		t.Fatalf("%s 上没有可用的检查点", partPath)
	}
	rest, err := os.ReadFile(partPath)
	if err != nil {
		t.Fatal(err)
	}
	h.Write(rest[from:])
	return hex.EncodeToString(h.Sum(nil))
}

// TestFullPartFastPathAbandonedAfterTheLastChunkKeepsThePart 检查点离末尾只差一块:补算这一块的时候连接断了。
// 循环里的检查已经问不到(这是最后一块),改名之前那一看得拦住——不把 .part 改名成目标文件,
// 没有人等这次结果了,留给重连后的那一次去完成。
func TestFullPartFastPathAbandonedAfterTheLastChunkKeepsThePart(t *testing.T) {
	te, tmp := newInitEngine(t)
	target := filepath.Join(tmp, "full-ck-end.bin")
	content := bytes.Repeat([]byte("01234567"), 32*1024) // 256KiB
	partOnDisk(t, target, content, len(content))
	const chunk = 64 * 1024
	checkpointAt(t, target+".part", content, int64(len(content)-chunk))
	started, release := pauseRehashAtFirstChunk(t, te)
	init := hashedInit(t, "fend", target, content)
	result := make(chan proto.FileTransferReady, 1)
	go func() { result <- te.HandleInit(init) }()
	waitSignal(t, "开始补算最后一块", started)

	te.CloseAll()
	release()
	r := waitReady(t, "断线之后", result)
	if r.Accepted || !strings.Contains(r.Reason, "作废") {
		t.Fatalf("断线之后应回「作废」的拒绝,实际 %+v", r)
	}
	if got := fileSizeOr(t, target+".part"); got != int64(len(content)) || fileExists(target) {
		t.Errorf("半路作废应把 .part 原样留着(%d 字节)、不改名,实际 %d 字节、目标文件在不在 = %v", len(content), got, fileExists(target))
	}
	if ck := readCheckpoint(t, target+".part"); ck.Offset != int64(len(content)-chunk) {
		t.Errorf("检查点应原样留着,实际 %+v", ck)
	}
	// 对照:没断的时候同样一处检查点,快路径照常走完
	te2, tmp2 := newInitEngine(t)
	target2 := filepath.Join(tmp2, "full-ck-end.bin")
	partOnDisk(t, target2, content, len(content))
	checkpointAt(t, target2+".part", content, int64(len(content)-chunk))
	if r := te2.HandleInit(hashedInit(t, "fend-ok", target2, content)); !r.Accepted || !strings.HasPrefix(r.Reason, "ALREADY_COMPLETE:") {
		t.Fatalf("对照:没断线时快路径应走完,实际 %+v", r)
	}
	if !fileExists(target2) || fileExists(target2+".part") {
		t.Error("对照:.part 应已改名为目标文件")
	}
}

// TestRefusedInitAsyncReportsTheRefusal 同一个 ID 还在初始化,又来一次:立刻回拒绝,不等前一次做完。
func TestRefusedInitAsyncReportsTheRefusal(t *testing.T) {
	te, tmp := newInitEngine(t)
	first, release := startGatedResume(t, te, tmp, "dup")
	second := make(chan proto.FileTransferReady, 1)
	te.HandleInitAsync(hashedInit(t, "dup", filepath.Join(tmp, "dup.bin"), checkpointContent),
		func(r proto.FileTransferReady) { second <- r })
	r := waitReady(t, "重复的 ID", second)
	if r.Accepted || r.Refuse != proto.RefuseBusy {
		t.Fatalf("重复的 ID 应立刻回「忙」的拒绝,实际 %+v", r)
	}
	release()
	if r := waitReady(t, "前一次", first); !r.Accepted {
		t.Fatalf("前一次做完应回 ready,实际 %+v", r)
	}
}

// startInitOnTheWire 像读循环那样把一条 file_xfer_init 交给处理函数(初始化卡在耗时部分),返回放行函数和
// 「处理函数返回了」的信号。用的是进程级的 transfers——别的用例可能把它的路径策略改成了拒绝一切,这里先放开、退出还原。
func startInitOnTheWire(t *testing.T, a *Agent, rec *wsRecorder, id string) (release func(), returned <-chan struct{}) {
	t.Helper()
	origPolicy := transfers.policy
	transfers.SetPolicy(allowAllPaths)
	t.Cleanup(func() { transfers.policy = origPolicy })
	target := filepath.Join(t.TempDir(), id+".bin")
	partOnDisk(t, target, checkpointContent, 2500)
	releaseFn, entered := gateInit(t, id)
	env, err := proto.NewEnvelope(proto.TypeFileTransferInit, "relay", agentBizID, hashedInit(t, id, target, checkpointContent))
	if err != nil {
		t.Fatalf("造 file_xfer_init: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.handleTransferInit(t.Context(), rec.wc, env)
	}()
	waitSignal(t, "初始化开始", entered)
	// 收尾:先放行、等处理函数退出,再撤会话(留着的文件句柄会让临时目录删不掉)
	t.Cleanup(func() {
		releaseFn()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		transfers.Cancel(id)
	})
	return releaseFn, done
}

// noEnvelopeOnTheWire 500ms 内对面不该收到任何信令。
func noEnvelopeOnTheWire(t *testing.T, what string, got <-chan proto.Envelope) {
	t.Helper()
	select {
	case env := <-got:
		t.Fatalf("%s:不该给 Relay 发信令,实际收到 %s", what, env.Type)
	case <-time.After(500 * time.Millisecond):
	}
}

// TestInitHandlerReturnsBeforeTheSlowPartFinishes 读循环调的那个入口(connection.go):file_xfer_init 一到就返回,
// 准备文件(卡在重算半截)的时候读循环能接着处理别的消息;做完 ready 才发出去。
func TestInitHandlerReturnsBeforeTheSlowPartFinishes(t *testing.T) {
	rec := newWSRecorder(t)
	defer resultQueue.drain()
	release, returned := startInitOnTheWire(t, &Agent{}, rec, "conn-slow")
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("初始化卡在耗时那一步,读循环也跟着卡住了")
	}
	noEnvelopeOnTheWire(t, "还没做完", rec.got)
	release()
	select {
	case env := <-rec.got:
		var ready proto.FileTransferReady
		if err := env.Decode(&ready); err != nil || env.Type != proto.TypeFileTransferReady {
			t.Fatalf("应收到 file_xfer_ready: type=%s err=%v", env.Type, err)
		}
		if ready.TransferID != "conn-slow" || !ready.Accepted || ready.ResumeOffset != 2500 {
			t.Errorf("ready 应带续传偏移 2500,实际 %+v", ready)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("初始化做完应发出 ready")
	}
}

// TestCancelOrDisconnectDuringInitSendsNoReady 初始化卡在耗时部分,取消信令 / 断线先到:做完之后不给 Relay 发 ready。
func TestCancelOrDisconnectDuringInitSendsNoReady(t *testing.T) {
	cases := []struct {
		name string
		hit  func(t *testing.T)
	}{
		{"取消信令", func(t *testing.T) {
			env, err := proto.NewEnvelope(proto.TypeFileTransferCancel, "relay", agentBizID, proto.FileTransferCancel{TransferID: "wire"})
			if err != nil {
				t.Fatal(err)
			}
			handleTransferCancel(env)
		}},
		{"断线", func(t *testing.T) { transfers.CloseAll() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newWSRecorder(t)
			defer resultQueue.drain()
			release, returned := startInitOnTheWire(t, &Agent{}, rec, "wire")
			tc.hit(t)
			release()
			select {
			case <-returned:
			case <-time.After(5 * time.Second):
				t.Fatal("放行之后处理函数应返回")
			}
			noEnvelopeOnTheWire(t, tc.name+"之后", rec.got)
			if transfers.HasSession("wire") {
				t.Errorf("%s之后会话应没了", tc.name)
			}
		})
	}
}

// TestXferDirectBeginSurvivesARelayReconnectDuringInit 直连的 begin 做到一半(重算半截)赶上控制通道重连:照样接受——
// 直连的数据走另一条连接,这次初始化不跟着作废;之后的 CloseAll 也不撤它的会话。
func TestXferDirectBeginSurvivesARelayReconnectDuringInit(t *testing.T) {
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	// 直连的会话 CloseAll 不关:收尾自己撤(留着的文件句柄会让临时目录删不掉)
	t.Cleanup(func() { transfers.Cancel("dx-dr") })
	target := filepath.Join(ws, "dr.bin")
	partOnDisk(t, target, checkpointContent, 2500)
	secret := "feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
	xferTickets.Add(proto.XferTicketGrant{
		TicketID: "dr-reconnect", SecretHash: ticketSecretHash(secret),
		Path: target, Direction: "upload",
		ExpiryUnix: time.Now().Add(time.Minute).Unix(),
	})
	release, entered := gateInit(t, "dx-dr")
	body, _ := json.Marshal(map[string]any{
		"path": target, "direction": "upload", "transfer_id": "dx-dr",
		"size": int64(len(checkpointContent)), "sha256": computeTestSHA256(t, checkpointContent),
	})
	type outcome struct {
		status int
		out    map[string]any
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		req, _ := http.NewRequest("POST", srv.URL+"/xfer/begin", bytes.NewReader(body))
		req.Header.Set("X-Reins-Ticket", "dr-reconnect:"+secret)
		resp, err := srv.Client().Do(req)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		defer resp.Body.Close()
		out := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		done <- outcome{status: resp.StatusCode, out: out}
	}()
	waitSignal(t, "初始化开始", entered)
	transfers.CloseAll() // 控制通道断了
	release()
	select {
	case o := <-done:
		if o.err != nil {
			t.Fatalf("begin 失败: %v", o.err)
		}
		if o.status != http.StatusOK || o.out["accepted"] != true {
			t.Fatalf("直连的初始化不该跟着控制通道作废,实际 HTTP %d: %v", o.status, o.out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("begin 应返回")
	}
	transfers.CloseAll() // 再断一次(重连又失败)
	if !transfers.HasSession("dx-dr") {
		t.Error("控制通道再断,直连的会话不该被撤")
	}
}
