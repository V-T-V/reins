package main

// 下载的本地互斥(第五轮第二十七批)。
//
// 同一个本地文件,同一时刻只许一个下载在写。整文件(中继 / 直连)写 <目标>.dlpart 再改名顶替目标,分片下载写
// <目标>.ftpartNNNN 和 <目标>.merging——两个 CLI 同时往同一个本地文件下载,这些临时文件是共用的:分片被两边
// 各写各的(远端哈希查不到时拼出一个错文件也核对不出来),一边清旧分片把另一边正在传的清掉;整文件那一边
// 先截断、再死掉,另一边接着写完——目标位置留的是一个中间挖了洞的文件,还打「下载完成」。
// 命令级:假 Relay + 真命令流程——第一次下载卡在应答里,第二次往同一个本地文件的下载应当立刻被拒。
// 锁本身(不经下载流程):互斥 / 放锁 / 持有者不在了就接管 / 只凭心跳停了才接管 / 接管要排队 / 只删自己那一把。

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// silenceStdout 把 stdout 指到空设备:并发的下载协程都往 stdout 打进度,逐个包 captureStdout 会互相拆台。
func silenceStdout(t *testing.T) {
	t.Helper()
	old := os.Stdout
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("打开空设备失败: %v", err)
	}
	os.Stdout = devnull
	t.Cleanup(func() { os.Stdout = old; _ = devnull.Close() })
}

// blockingDownloads 给假 Relay 登记「到了先卡住」的下载应答(整文件和不带 offset 的分片请求都走它):
// 第一次请求到了就关掉 first,之后每次请求都等到 release 才回数据;数下一共来了几次下载请求。
func blockingDownloads(t *testing.T, fr *fakeRelay, remote []byte) (first <-chan struct{}, release func(), hits func() int) {
	t.Helper()
	firstCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var once sync.Once
	var n atomic.Int32
	fr.on("POST", "/api/transfer/download", func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			close(firstCh)
		}
		<-releaseCh
		q := r.URL.Query()
		off, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
		lim, _ := strconv.ParseInt(q.Get("limit"), 10, 64)
		end := int64(len(remote))
		if lim > 0 && off+lim < end {
			end = off + lim
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(remote[off:end])
	})
	return firstCh, func() { once.Do(func() { close(releaseCh) }) }, func() int { return int(n.Load()) }
}

// soon 等到条件成立为止(最多 timeout)。
func soon(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// runSecondAndFirst 分片 / 整文件两条命令级用例共用的骨架:第一次卡在应答里时起第二次,看它是立刻被拒还是跟着往下走。
// 返回:第二次是不是在第一次结束之前就返回了、两次的结局。
func runSecondAndFirst(t *testing.T, first <-chan struct{}, release func(), hits func() int, run func() error) (refused bool, err1, err2 error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- run() }()
	<-first
	second := make(chan error, 1)
	go func() { second <- run() }()

	select {
	case err2 = <-second:
		refused = true
	case <-time.After(3 * time.Second):
	}
	if soon(500*time.Millisecond, func() bool { return hits() >= 2 }) {
		t.Errorf("第一次下载还在进行,第二次下载也往下走、开始下了(两边的临时文件是共用的)")
	}
	if !refused {
		t.Errorf("第二次下载应立刻被拒,实际它跟着往下跑(第一次不结束它也不返回)")
	}
	release()
	err1 = <-done
	if !refused {
		select {
		case err2 = <-second:
		case <-time.After(10 * time.Second):
			t.Fatal("放行之后第二次下载也没返回")
		}
	}
	return refused, err1, err2
}

// 分片下载进行中,往同一个本地文件的第二次分片下载应立刻被拒,不去碰共用的分片;第一次照常传完,内容正确。
func TestChunkedDownloadsToTheSameFileDoNotRunAtOnce(t *testing.T) {
	silenceStdout(t)
	setChunkArgs(t, 1024, 1, 1)
	remote := chunkRemote(3500)
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: sha256Of(remote) + "\n"})
	first, release, hits := blockingDownloads(t, fr, remote)
	resetDirectState(t)
	noDirectMode = true // 只看中继路径

	run := func() error { return fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, int64(len(remote))) }
	refused, err1, err2 := runSecondAndFirst(t, first, release, hits, run)
	if err1 != nil {
		t.Fatalf("第一次下载应照常成功,实际: %v", err1)
	}
	if b, rerr := os.ReadFile(local); rerr != nil || string(b) != string(remote) {
		t.Errorf("第一次下载的内容不符: err=%v len=%d(应为 %d)", rerr, len(b), len(remote))
	}
	if refused {
		if err2 == nil {
			t.Fatal("第二次下载应报错,实际成功了")
		}
		if !isDownloadBusy(err2) {
			t.Errorf("第二次下载的报错应说明「另一个下载正在进行」,实际: %v", err2)
		}
		if got := exitCodeOf(err2); got != exitGeneric {
			t.Errorf("被占是普通错误,退出码应 %d,实际 %d", exitGeneric, got)
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("第一次传完之后目录里只该有目标文件(锁要放掉),实际: %v", ents)
	}
}

// 整文件下载同理:第一次卡在应答里,第二次往同一个本地文件的下载应立刻被拒——修前两边写同一个 <目标>.dlpart。
func TestWholeFileDownloadsToTheSameFileDoNotRunAtOnce(t *testing.T) {
	silenceStdout(t)
	remote := chunkRemote(1000)
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	fr, _ := opsRelay(t, "windows/amd64", opsOK("1000\n"))
	first, release, hits := blockingDownloads(t, fr, remote)
	resetDirectState(t)
	noDirectMode = true
	oldQuiet := syncQuiet.Load()
	syncQuiet.Store(true)
	t.Cleanup(func() { syncQuiet.Store(oldQuiet) })

	run := func() error { return fileDownload(fr.cfg(), []string{"-a", "a1", "remote.bin", local}) }
	refused, err1, err2 := runSecondAndFirst(t, first, release, hits, run)
	if err1 != nil {
		t.Fatalf("第一次下载应照常成功,实际: %v", err1)
	}
	if b, rerr := os.ReadFile(local); rerr != nil || string(b) != string(remote) {
		t.Errorf("第一次下载的内容不符: err=%v len=%d(应为 %d)", rerr, len(b), len(remote))
	}
	if refused && (err2 == nil || !isDownloadBusy(err2)) {
		t.Errorf("第二次下载应报「另一个下载正在进行」,实际: %v", err2)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("第一次传完之后目录里只该有目标文件(锁要放掉),实际: %v", ents)
	}
}

// writeDownloadLock 直接摆一把锁(模拟别的进程留下的,或者接管之后的样子)。
func writeDownloadLock(t *testing.T, lockPath string, mark downloadLockMark) {
	t.Helper()
	b, err := json.Marshal(mark)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// 给 deadPID 用:子进程起来就退出。
func TestDownloadLockHelperProcess(t *testing.T) {
	if os.Getenv("REINS_DOWNLOAD_LOCK_HELPER") != "1" {
		return
	}
	os.Exit(0)
}

// deadPID 起一个子进程、等它退出,返回它用过的 PID(此刻已经不在了)。
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDownloadLockHelperProcess$")
	cmd.Env = append(os.Environ(), "REINS_DOWNLOAD_LOCK_HELPER=1")
	hideChild(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatalf("起子进程: %v", err)
	}
	return cmd.Process.Pid
}

// 拿住了再拿:被拒,报错认得出、说得出是谁、指得出锁文件;锁文件没被动。放了之后再拿就拿得到;放两次不多做任何事。
func TestDownloadLockIsExclusiveUntilReleased(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix
	release, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatalf("第一次应拿得到: %v", err)
	}
	before, _ := os.ReadFile(lockPath)

	_, err = acquireDownloadLock(local)
	if !isDownloadBusy(err) {
		t.Fatalf("拿住了再拿应被拒,实际: %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"另一个下载", strconv.Itoa(os.Getpid()), lockPath} {
		if !strings.Contains(msg, want) {
			t.Errorf("报错里应说到 %q,实际: %s", want, msg)
		}
	}
	if got := exitCodeOf(err); got != exitGeneric {
		t.Errorf("被占是普通错误,退出码应 %d,实际 %d", exitGeneric, got)
	}
	if after, _ := os.ReadFile(lockPath); string(after) != string(before) {
		t.Errorf("被拒的那一次不该动锁文件")
	}

	release()
	release() // 正好执行一次
	if _, serr := os.Stat(lockPath); !os.IsNotExist(serr) {
		t.Fatalf("放掉之后锁文件应删掉: %v", serr)
	}
	release2, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatalf("放掉之后再拿应拿得到: %v", err)
	}
	release2()
}

// 持有者被 Ctrl+C / 杀掉之后锁没人放:它的进程已经不在了,下一次下载直接接管,锁里换成自己的。心跳是新的也接管——
// 只凭「进程不在了」这一条。
func TestDownloadLockIsTakenOverWhenTheHolderIsGone(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix
	writeDownloadLock(t, lockPath, downloadLockMark{PID: deadPID(t), Started: "2026-12-26 10:00:00"})

	release, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatalf("持有者的进程已经不在了,应接管,实际: %v", err)
	}
	mark, rerr := readDownloadLockMark(lockPath)
	if rerr != nil || mark.PID != os.Getpid() {
		t.Errorf("接管之后锁里记的应是自己的 PID,实际 %+v(%v)", mark, rerr)
	}
	release()
	if _, serr := os.Stat(lockPath); !os.IsNotExist(serr) {
		t.Errorf("放掉之后锁文件应删掉: %v", serr)
	}
}

// 持有者还在(就是自己)、心跳是新的:不接管——哪怕 PID 这一条查不出所以然(锁文件是空的)也只认心跳。
// 心跳停了太久才接管。进程不在了、PID 被别的进程复用(查出来是「在」)时,靠的就是这一条。
func TestDownloadLockIsTakenOverWhenTheHeartbeatStops(t *testing.T) {
	oldStale := downloadLockStaleAfter
	t.Cleanup(func() { downloadLockStaleAfter = oldStale })
	downloadLockStaleAfter = time.Hour
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix

	writeDownloadLock(t, lockPath, downloadLockMark{PID: os.Getpid(), Started: "x"})
	if _, err := acquireDownloadLock(local); !isDownloadBusy(err) {
		t.Fatalf("持有者还在、心跳是新的,不应接管,实际: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	release, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatalf("心跳停了太久应接管,实际: %v", err)
	}
	release()

	if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireDownloadLock(local); !isDownloadBusy(err) {
		t.Fatalf("读不出持有者、心跳是新的,不应接管,实际: %v", err)
	}
	old = time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	release, err = acquireDownloadLock(local)
	if err != nil {
		t.Fatalf("读不出持有者、心跳停了太久,应接管,实际: %v", err)
	}
	release()
}

// 持有期间打心跳(摸锁文件的修改时间):没有心跳,一次长下载过了 5 分钟就会被别的进程当成没人持有。
func TestDownloadLockHeartbeatKeepsItFresh(t *testing.T) {
	oldBeat := downloadLockBeat
	t.Cleanup(func() { downloadLockBeat = oldBeat })
	downloadLockBeat = 10 * time.Millisecond
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix
	release, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	fresh := func() bool {
		info, serr := os.Stat(lockPath)
		return serr == nil && time.Since(info.ModTime()) < time.Minute
	}
	if !soon(3*time.Second, fresh) {
		t.Fatal("持有期间应打心跳(锁文件的修改时间该被摸新)")
	}
}

// 接管要排队:两个等待者同时判一把旧锁「没人持有」。前一个接管完、把锁换成自己的之后,后一个不能把它删了——
// 它要重判一次,然后被拒。把后一个卡在「判完、还没动手」的位置上,让次序固定下来。
func TestDownloadLockLatecomerDoesNotRemoveTheNewHoldersLock(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix
	writeDownloadLock(t, lockPath, downloadLockMark{PID: deadPID(t), Started: "x"})

	reached := make(chan struct{})
	resume := make(chan struct{})
	oldHook := downloadLockHook
	t.Cleanup(func() { downloadLockHook = oldHook })
	downloadLockHook = func() {
		close(reached)
		<-resume
	}
	type outcome struct {
		release func()
		err     error
	}
	lateCh := make(chan outcome, 1)
	go func() {
		release, err := acquireDownloadLock(local)
		lateCh <- outcome{release, err}
	}()
	// 等后一个走到钩子里。它要是没走到钩子就返回了(判的是「有人持有」),这里立刻失败,别干等
	select {
	case <-reached: // 后一个已经判完「没人持有」,卡在动手之前
	case o := <-lateCh:
		if o.release != nil {
			o.release()
		}
		t.Fatalf("后一个没走到「判完、还没动手」这一步就返回了: %v", o.err)
	case <-time.After(10 * time.Second):
		t.Fatal("后一个 10 秒内没走到钩子里")
	}

	downloadLockHook = nil // 前一个不走钩子(后一个已经在钩子里了,不受影响)
	first, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatalf("前一个应接管成功: %v", err)
	}
	close(resume)
	late := <-lateCh
	if late.release != nil {
		late.release()
	}
	if !isDownloadBusy(late.err) {
		t.Errorf("前一个已经接管,后一个应被拒,实际: %v", late.err)
	}
	if _, serr := os.Stat(lockPath); serr != nil {
		t.Errorf("后一个不该把前一个的锁删掉: %v", serr)
	}
	first()
	if _, serr := os.Stat(lockPath); !os.IsNotExist(serr) {
		t.Errorf("前一个放锁之后锁文件应删掉(「正在接管」的标记也不该留),实际: %v", serr)
	}
	if _, serr := os.Stat(lockPath + ".breaking"); !os.IsNotExist(serr) {
		t.Errorf("「正在接管」的标记不该留下: %v", serr)
	}
}

// 接管是「删旧锁、建新锁」一气做完的:另一个等待者不能插在中间。把前一个卡在「重判完、还没删旧锁」的位置上
// (它这时拿着「正在接管」的标记),后一个这时来拿锁——它既拿不到标记、旧锁又还在,只能被拒;
// 前一个删旧建新之后,标记放掉,锁是前一个的。
// (要是后一个能在这时候进来,它重判看到的还是那把旧锁;删掉之后再各建各的,就可能两边都以为自己拿着。)
func TestDownloadLockTakeoverHoldsTheMarkerFromRemoveToCreate(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix
	writeDownloadLock(t, lockPath, downloadLockMark{PID: deadPID(t), Started: "x"})

	reached := make(chan struct{})
	resume := make(chan struct{})
	oldHook := downloadLockHookInTakeOver
	t.Cleanup(func() { downloadLockHookInTakeOver = oldHook })
	var first atomic.Bool
	first.Store(true)
	downloadLockHookInTakeOver = func() {
		// 只卡第一个进来的(用 CAS 不用 sync.Once:Once 会把后来的一直挡到第一个返回为止,那就成了测试自己把自己锁死)
		if first.CompareAndSwap(true, false) {
			close(reached)
			<-resume
		}
	}
	type outcome struct {
		release func()
		err     error
	}
	earlyCh := make(chan outcome, 1)
	go func() {
		release, err := acquireDownloadLock(local)
		earlyCh <- outcome{release, err}
	}()
	// 等前一个走到钩子里。它要是没走到钩子就返回了,这里立刻失败,别干等
	select {
	case <-reached: // 前一个:重判完了,拿着标记,还没删旧锁
	case o := <-earlyCh:
		if o.release != nil {
			o.release()
		}
		t.Fatalf("前一个没走到「重判完、还没删旧锁」这一步就返回了: %v", o.err)
	case <-time.After(10 * time.Second):
		t.Fatal("前一个 10 秒内没走到钩子里")
	}

	_, err := acquireDownloadLock(local) // 后一个(钩子对它不起作用:只卡第一个)
	if !isDownloadBusy(err) {
		t.Errorf("前一个正在接管,后一个应被拒,实际: %v", err)
	}
	if _, serr := os.Stat(lockPath); serr != nil {
		t.Errorf("前一个还没动手,旧锁不该没了: %v", serr)
	}

	close(resume)
	early := <-earlyCh
	if early.err != nil {
		t.Fatalf("前一个应接管成功: %v", early.err)
	}
	early.release()
	if _, serr := os.Stat(lockPath + ".breaking"); !os.IsNotExist(serr) {
		t.Errorf("接管完「正在接管」的标记应放掉: %v", serr)
	}
	if _, serr := os.Stat(lockPath); !os.IsNotExist(serr) {
		t.Errorf("前一个放锁之后锁文件应删掉: %v", serr)
	}
}

// 「正在接管」的标记也可能没人放(拿着它的进程恰好死在里面):放了太久的标记当没有,照样接管。
func TestDownloadLockIgnoresAnAbandonedBreakingMarker(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix
	writeDownloadLock(t, lockPath, downloadLockMark{PID: deadPID(t), Started: "x"})
	breakPath := lockPath + ".breaking"
	if err := os.WriteFile(breakPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, p := range []string{lockPath, breakPath} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	release, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatalf("标记早就没人放了,应接管,实际: %v", err)
	}
	release()
	for _, p := range []string{lockPath, breakPath} {
		if _, serr := os.Stat(p); !os.IsNotExist(serr) {
			t.Errorf("接管并放锁之后 %s 不该留下: %v", p, serr)
		}
	}
}

// 标记是新的 = 有人正在接管:不抢,回去重试几次之后按「被占」报错;标记和那把旧锁都不动。
func TestDownloadLockDoesNotFightABreakInProgress(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix
	breakPath := lockPath + ".breaking"
	stale := downloadLockMark{PID: deadPID(t), Started: "x"}
	writeDownloadLock(t, lockPath, stale)
	if err := os.WriteFile(breakPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := acquireDownloadLock(local)
	if !isDownloadBusy(err) {
		t.Errorf("别人正在接管,应按「被占」报错,实际: %v", err)
	}
	if mark, rerr := readDownloadLockMark(lockPath); rerr != nil || mark != stale {
		t.Errorf("别人正在接管时不该动那把旧锁,实际 %+v(%v)", mark, rerr)
	}
	if _, serr := os.Stat(breakPath); serr != nil {
		t.Errorf("别人正在接管时不该动标记: %v", serr)
	}
}

// 放的时候只删自己那一把:这把锁已经被别人接管了(里面记的不是自己的 PID),不能把它删掉。
func TestDownloadLockReleaseOnlyRemovesItsOwnLock(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	lockPath := local + downloadLockSuffix
	release, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatal(err)
	}
	const other = 2147483000
	writeDownloadLock(t, lockPath, downloadLockMark{PID: other, Started: "别的进程接管了"})
	release()
	mark, rerr := readDownloadLockMark(lockPath)
	if rerr != nil || mark.PID != other {
		t.Errorf("放锁不该把别人接管过去的锁删掉(或改掉),实际 %+v(%v)", mark, rerr)
	}
}

// 同一个本地文件的另一种写法是同一把锁:相对路径、多绕一层 ..、(Windows 上)大小写不同。
func TestDownloadLockSeesEverySpellingOfTheFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "out.bin")
	spelled := []string{
		filepath.Join(dir, "sub", "..", "out.bin"),
		dir + string(filepath.Separator) + "sub" + string(filepath.Separator) + ".." + string(filepath.Separator) + "out.bin",
	}
	if runtime.GOOS == "windows" {
		spelled = append(spelled, strings.ToUpper(local))
	}
	release, err := acquireDownloadLock(local)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, p := range spelled {
		if _, err := acquireDownloadLock(p); !isDownloadBusy(err) {
			t.Errorf("%s 是同一个文件的另一种写法,应撞上同一把锁,实际: %v", p, err)
		}
	}
}
