package main

// 下载的本地互斥(第五轮第二十七批):同一个本地文件,同一时刻只许一个下载在写。
//
// 整文件(中继 / 直连)写 <目标>.dlpart 再改名顶替目标,分片下载写 <目标>.ftpartNNNN 和 <目标>.merging——
// 两个 CLI 同时往同一个本地文件下载,这些临时文件是共用的:分片被两边各写各的(远端哈希查不到时拼出一个错文件
// 也核对不出来),一边清旧分片把另一边正在传的清掉;整文件那一边先截断、再死掉,另一边接着写完——目标位置留下的
// 是一个中间挖了洞的文件,还打「下载完成」。
//
// 锁是目标文件旁边的一个小文件 <目标>.reins-dl.lock(O_EXCL 建,建不上就是有人持着),里面记着持有者的 PID 和
// 开始时刻;持有期间每 20 秒摸一次它的修改时间(心跳)。撞上锁不排队、立刻报错(和 Agent 那头「路径被占用」
// 同一个口径:普通错误,退出码 1)。锁没人放(持有者被 Ctrl+C / 杀掉)时按两条认「没人持有了」:持有者的进程
// 已经不在了,或者心跳停了 5 分钟以上——接管。接管要排队:删旧锁、建新锁在「正在接管」的标记里一气做完
// (见 downloadLockTakeOver),几个等待者同时判同一把锁时不会两边都以为自己拿着。
//
// 不在范围里:SDK 和别的客户端写同一个本地文件;上传方向(本地文件只读)。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/V-T-V/reins/internal/xferpath"
)

const downloadLockSuffix = ".reins-dl.lock"

// 测试里会调短。
var (
	downloadLockBeat       = 20 * time.Second // 持有期间多久摸一次心跳
	downloadLockStaleAfter = 5 * time.Minute  // 心跳停了多久算没人持有
	downloadLockBreakStale = time.Minute      // 「正在接管」的标记放多久算没人放
)

// 测试用的两个钩子(生产里都是 nil):把两个等待者卡成固定的次序。
var ( //nolint:gochecknoglobals // 测试用
	downloadLockHook           func() // 判出「没人持有」之后、动手接管之前
	downloadLockHookInTakeOver func() // 接管里面:重判完、还没删旧锁
)

var errDownloadBusy = errors.New("另一个下载正在进行")

// isDownloadBusy 这个错误是不是「同一个本地文件上有另一个下载在进行」。
func isDownloadBusy(err error) bool { return errors.Is(err, errDownloadBusy) }

// downloadBusyError 「另一个下载正在进行」的文案。errors.Is 认 errDownloadBusy——不走 %w 包(那样句尾会把这句再念一遍)。
type downloadBusyError struct{ msg string }

func (e *downloadBusyError) Error() string        { return e.msg }
func (e *downloadBusyError) Is(target error) bool { return target == errDownloadBusy }

// downloadLockMark 锁文件里记的:谁、从什么时候开始持有。
type downloadLockMark struct {
	PID     int    `json:"pid"`
	Started string `json:"started"`
}

// downloadLockPath 锁文件的位置:目标文件按解析后的位置算(经由符号链接 / 目录联接的另一种写法落到同一把锁上)。
func downloadLockPath(localPath string) string {
	return xferpath.Canonical(localPath) + downloadLockSuffix
}

// acquireDownloadLock 拿住 localPath 上的下载锁,返回放锁的函数(正好执行一次)。拿不到时返回的错误用
// isDownloadBusy 认。目标文件所在的目录不在就建出来(整文件路径本来也会建)。
func acquireDownloadLock(localPath string) (release func(), err error) {
	lockPath := downloadLockPath(localPath)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("创建目录失败: %w", err)
	}
	mark, err := json.Marshal(downloadLockMark{PID: os.Getpid(), Started: time.Now().Format("2006-01-02 15:04:05")})
	if err != nil {
		return nil, err
	}
	// 拿锁 = 独占建出锁文件、写上自己的记号。锁已经在了就返回 taken=false(调用方去看持有者还在不在)。
	take := func() (release func(), taken bool, err error) {
		f, cerr := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if cerr != nil {
			if errors.Is(cerr, fs.ErrExist) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("建不了下载锁: %s: %w", lockPath, cerr)
		}
		_, werr := f.Write(append(mark, '\n'))
		f.Close()
		if werr != nil {
			os.Remove(lockPath)
			return nil, false, fmt.Errorf("写下载锁失败: %s: %w", lockPath, werr)
		}
		return holdDownloadLock(lockPath), true, nil
	}
	for attempt := 0; attempt < 4; attempt++ {
		release, taken, terr := take()
		if terr != nil || taken {
			return release, terr
		}
		// 锁已经在了:看持有者还在不在
		holder, herr := readDownloadLockMark(lockPath)
		if !downloadLockAbandoned(lockPath, holder, herr) {
			return nil, busyDownloadError(lockPath, holder, herr)
		}
		if downloadLockHook != nil {
			downloadLockHook()
		}
		// 没人持有了:接管。别人正好也在接管的话这一次拿不到,稍等回去再试(拿不到就是它接管成功了)
		release, taken, terr = downloadLockTakeOver(lockPath, take)
		if terr != nil || taken {
			return release, terr
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil, &downloadBusyError{fmt.Sprintf("下载锁 %s 反复接管不成,等一下再试", lockPath)}
}

// downloadLockTakeOver 接管一把没人持有的锁。
//
// 删旧锁、建新锁在「正在接管」的标记(<锁>.breaking)里一气做完:几个等待者同时判同一把锁没人持有时,只让一个进来;
// 它进来之后重判一次(排到这儿的时候前一个可能已经接管完了,那就什么都不动),确实是没人要的才删,删完马上建自己的,
// 建完才放标记。这样别的等待者不可能插在「删旧的」和「建新的」之间:它们要么在标记外面等,回来重试时看到的是新锁;
// 要么进来之后重判,发现已经不是那把没人要的旧锁了。
// 标记本身也可能没人放(拿着它的进程恰好死在这几毫秒里):放了超过 downloadLockBreakStale 的标记当没有。
func downloadLockTakeOver(lockPath string, take func() (release func(), taken bool, err error)) (release func(), taken bool, err error) {
	breakPath := lockPath + ".breaking"
	bf, berr := os.OpenFile(breakPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if berr != nil {
		if info, serr := os.Stat(breakPath); serr == nil && time.Since(info.ModTime()) > downloadLockBreakStale {
			os.Remove(breakPath)
		}
		return nil, false, nil // 别人正在接管
	}
	bf.Close()
	defer os.Remove(breakPath)
	holder, herr := readDownloadLockMark(lockPath)
	if !downloadLockAbandoned(lockPath, holder, herr) {
		return nil, false, nil // 前一个已经接管完了
	}
	if downloadLockHookInTakeOver != nil {
		downloadLockHookInTakeOver()
	}
	os.Remove(lockPath)
	return take()
}

// readDownloadLockMark 读锁里记的持有者。
func readDownloadLockMark(lockPath string) (downloadLockMark, error) {
	var mark downloadLockMark
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return mark, err
	}
	err = json.Unmarshal(b, &mark)
	return mark, err
}

// downloadLockAbandoned 这把锁是不是已经没人持有了:锁文件不在了;心跳停了太久;或者持有者的进程已经不在了。
// 读不出持有者(文件是空的 / 写坏了)只认心跳。
func downloadLockAbandoned(lockPath string, mark downloadLockMark, err error) bool {
	info, serr := os.Stat(lockPath)
	if serr != nil {
		return true // 锁已经不在了(刚被别人放掉或接管)
	}
	if time.Since(info.ModTime()) > downloadLockStaleAfter {
		return true
	}
	if err != nil || mark.PID <= 0 {
		return false
	}
	return !downloadLockPidAlive(mark.PID)
}

// busyDownloadError 「另一个下载正在进行」:说得出是谁(PID、开始时间),读不出就不说是谁。
func busyDownloadError(lockPath string, mark downloadLockMark, err error) error {
	who := ""
	if err == nil && mark.PID > 0 {
		who = fmt.Sprintf("PID %d", mark.PID)
		if mark.Started != "" {
			who += ",开始于 " + mark.Started
		}
		who = "(" + who + ")"
	}
	return &downloadBusyError{fmt.Sprintf("另一个下载正在往这个本地文件写%s。等它结束;确认它已经不在了,就删掉 %s 再试", who, lockPath)}
}

// holdDownloadLock 持有期间打心跳(摸锁文件的修改时间);放的时候停心跳、删锁文件——只删自己那一把
// (锁里记的还是自己的 PID 才删:万一这把锁已经被别人接管了,别把人家的锁删了)。
func holdDownloadLock(lockPath string) (release func()) {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(downloadLockBeat)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				now := time.Now()
				_ = os.Chtimes(lockPath, now, now)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
			if mark, err := readDownloadLockMark(lockPath); err == nil && mark.PID == os.Getpid() {
				os.Remove(lockPath)
			}
		})
	}
}
