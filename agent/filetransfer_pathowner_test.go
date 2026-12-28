package main

// 路径占用只属于占它的那一条上传(第五轮第二十五批)。
//
// 路径占用(pathInUse)只有上传会去占:同一条路径上的第二次上传要被拒,免得两个会话同时往一个 .part 里写。
// 下载不查也不占——它读的是正式文件,上传写的是 .part,两条并行没有关系。
//
// 修前下载会话退出的时候(读完 / 取消 / 中断 / 空闲清扫)照样 delete(pathInUse, 自己的路径):下载自己没占过,
// 删掉的是同一条路径上正在进行的上传占的那一份——之后第二次上传就被接受了,两个会话往一个 .part 里写,
// 最后 SHA-256 对不上、两次都失败。控制通道重连时(CloseAll)反过来:直连下载的路径被当成「还占着」留下。

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// pathFile 建一个已经有一版内容的文件:上传要往它上面写新的一版,下载读的是旧的一版。
func pathFile(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("the file as it is now"), 0o600); err != nil {
		t.Fatalf("建文件: %v", err)
	}
	return path
}

func startHoldingUpload(t *testing.T, te *TransferEngine, id, path string) {
	t.Helper()
	ready := te.HandleInit(proto.FileTransferInit{TransferID: id, Direction: "upload", Path: path, Size: 1 << 20, SHA256: strings.Repeat("a", 64)})
	if !ready.Accepted {
		t.Fatalf("上传 %s 应被接受,实际 %+v", id, ready)
	}
	if !pathLocked(te, path) {
		t.Fatalf("上传 %s 应占着这条路径", id)
	}
}

// secondUploadIsRefused 同一条路径上再来一次上传:应被拒(占用),不能被接受。
func secondUploadIsRefused(t *testing.T, te *TransferEngine, path, why string) {
	t.Helper()
	again := te.HandleInit(proto.FileTransferInit{TransferID: "u-second", Direction: "upload", Path: path, Size: 1 << 20, SHA256: strings.Repeat("b", 64)})
	if again.Accepted || again.Refuse != proto.RefuseBusy {
		t.Fatalf("%s:上传 u-hold 还在进行,同一条路径的第二次上传应被拒(占用),实际 %+v", why, again)
	}
}

// TestADownloadEndingDoesNotFreeThePathAnUploadHolds 同一条路径上,上传进行中、下载退出(读完 / 取消 / 中断 / 被空闲清扫):
// 上传占着的路径要还占着,第二次上传要照旧被拒。
func TestADownloadEndingDoesNotFreeThePathAnUploadHolds(t *testing.T) {
	for _, how := range []string{"读完", "取消", "中断", "空闲清扫"} {
		t.Run(how, func(t *testing.T) {
			te, dir := newInitEngine(t)
			path := pathFile(t, dir, "same.bin")
			startHoldingUpload(t, te, "u-hold", path)

			ready := te.HandleInit(proto.FileTransferInit{TransferID: "d", Direction: "download", Path: path})
			if !ready.Accepted {
				t.Fatalf("同一条路径上的下载应被接受(下载不占路径),实际 %+v", ready)
			}
			switch how {
			case "读完":
				te.SendDownloadData(context.Background(), func(context.Context, []byte) error { return nil }, "d",
					func(proto.FileTransferProgress) {}, func(proto.FileTransferComplete) {})
			case "取消":
				te.Cancel("d")
			case "中断":
				te.Interrupt("d")
			case "空闲清扫":
				te.mu.Lock()
				te.sessions["d"].lastProg = time.Now().Add(-time.Hour) // 只有下载闲着;上传的进度是新的
				te.mu.Unlock()
				if n := te.sweepIdleSessions(time.Minute); n != 1 {
					t.Fatalf("空闲清扫应只清掉那一条下载,实际清了 %d 条", n)
				}
			}
			if te.HasSession("d") {
				t.Fatalf("下载会话应已经退出(%s)", how)
			}
			if !te.HasSession("u-hold") {
				t.Fatalf("上传会话应还在(%s)", how)
			}
			if !pathLocked(te, path) {
				t.Fatalf("下载(%s)退出之后,上传占着的路径应该还占着——被下载的收尾放掉了", how)
			}
			secondUploadIsRefused(t, te, path, how)
		})
	}
}

// TestAReconnectDoesNotReserveThePathOfADirectDownload 控制通道重连(CloseAll)不关直连会话。直连的下载不占路径,
// 重连之后这条路径也不该被占:之后往这条路径上的上传要能起。
func TestAReconnectDoesNotReserveThePathOfADirectDownload(t *testing.T) {
	te, dir := newInitEngine(t)
	path := pathFile(t, dir, "direct.bin")
	ready := te.HandleInitDirect(proto.FileTransferInit{TransferID: "dx", Direction: "download", Path: path})
	if !ready.Accepted {
		t.Fatalf("直连下载应被接受,实际 %+v", ready)
	}
	t.Cleanup(func() { te.Cancel("dx") }) // 直连会话不归 CloseAll 管:文件句柄要自己关,不然临时目录删不掉
	if pathLocked(te, path) {
		t.Fatal("下载不占路径")
	}

	te.CloseAll()
	if !te.HasSession("dx") {
		t.Fatal("直连会话不该跟着控制通道重连一起关")
	}
	if pathLocked(te, path) {
		t.Fatal("控制通道重连之后,直连下载的路径被当成了「还占着」")
	}
	startHoldingUpload(t, te, "u-after", path)
}

// TestAnUploadStillFreesItsPathWhenItEnds 改了「谁来放路径」之后,上传自己的收尾照旧放:取消、中断、空闲清扫、传完(或失败)都是。
func TestAnUploadStillFreesItsPathWhenItEnds(t *testing.T) {
	for _, how := range []string{"取消", "中断", "空闲清扫", "传完或失败的收尾"} {
		t.Run(how, func(t *testing.T) {
			te, dir := newInitEngine(t)
			path := pathFile(t, dir, "up.bin")
			startHoldingUpload(t, te, "u-1", path)
			switch how {
			case "取消":
				te.Cancel("u-1")
			case "中断":
				te.Interrupt("u-1")
			case "空闲清扫":
				te.mu.Lock()
				te.sessions["u-1"].lastProg = time.Now().Add(-time.Hour)
				te.mu.Unlock()
				if n := te.sweepIdleSessions(time.Minute); n != 1 {
					t.Fatalf("空闲清扫应清掉这一条上传,实际清了 %d 条", n)
				}
			case "传完或失败的收尾":
				te.completeUpload("u-1", false, 0, "测试收尾", func(proto.FileTransferComplete) {})
			}
			if pathLocked(te, path) {
				t.Fatalf("上传(%s)退出之后路径应该放掉", how)
			}
			startHoldingUpload(t, te, "u-2", path)
		})
	}
}

// sameFileUnder 这台机器上,probe 用另一种写法(write)写出来还是不是同一个文件:是,这种写法就是别名。
func sameFileUnder(t *testing.T, probe string, write func(string) string) bool {
	t.Helper()
	if err := os.WriteFile(probe, []byte("probe"), 0o600); err != nil {
		t.Fatalf("建探针文件: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(probe) })
	_, err := os.Stat(write(probe))
	return err == nil
}

// TestAnotherSpellingOfTheSameFileIsStillHeld 上传互斥按「文件」算,不按字符串算:同一个文件的另一种写法
// (大小写不同 / 斜杠方向不同 / 绕一层 .. / 带长路径前缀 / 经由指向同一目录的符号链接或目录联接)占的是同一份。
// 文件系统不认这种别名时跳过(大小写敏感的机器上的大小写;不是 Windows 的目录联接)。
// 目标已经在和目标还没有各摆一遍:目标已经在时,解析符号链接那一步在 Windows 上本来就会把大小写
// 归到磁盘上的那一个;目标还没有时只能靠统一小写——上传的目标多半正是还没有的。
// 目录联接在 Windows 上不算符号链接,filepath.EvalSymlinks 不跟它——要在它之外单独解析。
func TestAnotherSpellingOfTheSameFileIsStillHeld(t *testing.T) {
	for _, state := range []string{"目标已经在", "目标还没有"} {
		t.Run(state, func(t *testing.T) {
			te, dir := newInitEngine(t)
			// 正式文件在 data\deep 下面:经由链接的写法里,链接在文件上面两层——换成目标的时候,链接下面那几层要原样带上
			if err := os.MkdirAll(filepath.Join(dir, "data", "deep", "x"), 0o700); err != nil {
				t.Fatalf("建目录: %v", err)
			}
			path := filepath.Join(dir, "data", "deep", "same.bin")
			if state == "目标已经在" {
				pathFile(t, dir, filepath.Join("data", "deep", "same.bin"))
			}
			startHoldingUpload(t, te, "u-hold", path)
			probe := filepath.Join(dir, "data", "deep", "probe.txt")
			cases := []struct {
				name  string
				write func(string) string
			}{
				{"大小写不同", strings.ToUpper},
				{"斜杠方向不同", filepath.ToSlash},
				{"绕一层 ..", func(p string) string { // 手拼:filepath.Join 会把 x\.. 清掉
					return filepath.Dir(p) + string(filepath.Separator) + "x" + string(filepath.Separator) + ".." + string(filepath.Separator) + filepath.Base(p)
				}},
			}
			if runtime.GOOS == "windows" {
				cases = append(cases, struct {
					name  string
					write func(string) string
				}{"长路径前缀", func(p string) string { return `\\?\` + p }})
			}
			dataDir := filepath.Join(dir, "data")
			via := func(linkDir string) func(string) string {
				return func(p string) string {
					return linkDir + string(filepath.Separator) + "deep" + string(filepath.Separator) + filepath.Base(p)
				}
			}
			linkDir := filepath.Join(dir, "link")
			if err := os.Symlink(dataDir, linkDir); err == nil {
				cases = append(cases, struct {
					name  string
					write func(string) string
				}{"经由符号链接", via(linkDir)})
			} else {
				t.Logf("这台机器上建不了符号链接(%v),「经由符号链接」跳过", err)
			}
			junctionDir := filepath.Join(dir, "jlink")
			if err := makeJunction(t, junctionDir, dataDir); err == nil {
				cases = append(cases, struct {
					name  string
					write func(string) string
				}{"经由目录联接", via(junctionDir)})
			} else {
				t.Logf("这台机器上建不了目录联接(%v),「经由目录联接」跳过", err)
			}
			for i, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					if !sameFileUnder(t, probe, c.write) {
						t.Skipf("这台机器上%s的两个写法是两个文件", c.name)
					}
					// 每个子用例用自己的 transferID:上一个子用例要是漏放进来了一个,不能靠「ID 重复」让这个子用例假绿
					again := te.HandleInit(proto.FileTransferInit{TransferID: "u-second-" + strconv.Itoa(i), Direction: "upload", Path: c.write(path), Size: 1 << 20, SHA256: strings.Repeat("b", 64)})
					if again.Accepted || again.Refuse != proto.RefuseBusy || !strings.Contains(again.Reason, "占用") {
						t.Fatalf("%s(%s)是同一个文件的另一种写法:上传 u-hold 还在进行,它应被拒(路径占用),实际 %+v", state, c.name, again)
					}
				})
			}
		})
	}
}

// TestAnUploadOntoAFileSymlinkHoldsTheFileItPointsTo 目标自己是个符号链接时,占的是它指向的那个文件的键:
// 往「链接」的上传进行中,往「它指向的文件」的上传也要被拒。解析符号链接要连最后一段一起解析——
// 目录联接那条路(pastJunctions)只看祖先目录,替不了它。
func TestAnUploadOntoAFileSymlinkHoldsTheFileItPointsTo(t *testing.T) {
	te, dir := newInitEngine(t)
	real := pathFile(t, dir, "real.bin")
	link := filepath.Join(dir, "link.bin")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("这台机器上建不了符号链接: %v", err)
	}
	startHoldingUpload(t, te, "u-link", link)
	secondUploadIsRefused(t, te, real, "目标是个符号链接")
}

// TestALinkToAMissingTargetIsLeftAsSpelled 换成链接的目标之前先看目标在不在:悬空的目录链接(目标已经不在)保留原来的写法,
// 不换到一个到不了的位置。卷挂载点读出来的「目标」不是路径,靠的也是这一道检查(这台机器上建不了,没实测)。
func TestALinkToAMissingTargetIsLeftAsSpelled(t *testing.T) {
	_, dir := newInitEngine(t)
	gone := filepath.Join(dir, "gone")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), gone); err != nil {
		t.Skipf("这台机器上建不了符号链接: %v", err)
	}
	spelled := filepath.Join(gone, "file.bin")
	abs, err := filepath.Abs(spelled)
	if err != nil {
		t.Fatalf("绝对路径: %v", err)
	}
	want := abs
	if runtime.GOOS == "windows" {
		want = strings.ToLower(abs)
	}
	if got := pathKey(spelled); got != want {
		t.Fatalf("链接的目标不在:键应保留原来的写法 %q,实际 %q", want, got)
	}
}

// TestThePathIsFreedAfterAnUploadOntoASymlink 目标自己是个符号链接时,占的键是它指向的那个文件的键;上传收尾是
// 先把 .part 改名顶替目标(符号链接被普通文件取代)、再放路径——放的时候要按占的时候记下的键放。
// 现算一个会算出另一个键,这份占用就永远放不掉:之后往「符号链接原来指向的那个文件」上传永远被拒。
func TestThePathIsFreedAfterAnUploadOntoASymlink(t *testing.T) {
	te, dir := newInitEngine(t)
	real := pathFile(t, dir, "real.bin")
	link := filepath.Join(dir, "link.bin")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("这台机器上建不了符号链接: %v", err)
	}
	startHoldingUpload(t, te, "u-1", link)
	// 上传收尾的次序(和 ReceiveUploadData 一样):关文件 → .part 改名顶替目标(符号链接被普通文件取代)→ 放路径
	te.mu.Lock()
	sess := te.sessions["u-1"]
	te.mu.Unlock()
	sess.mu.Lock()
	_ = sess.file.Close()
	sess.file = nil
	sess.mu.Unlock()
	if err := os.Rename(link+".part", link); err != nil {
		t.Fatalf("把 .part 改名顶替目标: %v", err)
	}
	te.completeUpload("u-1", true, 0, strings.Repeat("a", 64), func(proto.FileTransferComplete) {})
	te.mu.Lock()
	n := len(te.pathInUse)
	te.mu.Unlock()
	if n != 0 {
		t.Fatalf("上传结束了,路径占用应放干净,实际还剩 %d 份(放的时候现算键,算出的和占的时候不是一个)", n)
	}
	startHoldingUpload(t, te, "u-2", real)
}

// TestTheSweepStillLeavesThePartOfAnActiveUploadAlone 占用表的值是原始路径:孤儿清扫拿它和目录里的文件名比对。
// 键在 Windows 上是小写的——拿键去比,大小写混写的文件名就对不上,正在传的上传的 .part 会被当成孤儿删掉。
func TestTheSweepStillLeavesThePartOfAnActiveUploadAlone(t *testing.T) {
	te, dir := newInitEngine(t)
	path := filepath.Join(dir, "Mixed Case.bin") // 还没有正式文件:上传进行中,只有 .part
	startHoldingUpload(t, te, "u-1", path)
	part := path + ".part"
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(part, old, old); err != nil {
		t.Fatalf("把 .part 的时间拨回: %v", err)
	}
	te.mu.Lock()
	te.ownedTemp[part] = old // 「自己写过的 .part」记录也是旧的
	te.mu.Unlock()

	te.sweepOrphanParts(2 * time.Hour)
	if _, err := os.Stat(part); err != nil {
		t.Fatalf("正在传的上传的 .part 被孤儿清扫删了: %v", err)
	}
	// 会话的文件关了、路径还占着(分片上传两片之间就是这样)。Windows 上打开着的文件本来就删不掉——
	// 「拿什么去比对」要到这里才看得出:拿键(小写的)去比,大小写混写的文件名就对不上了
	te.mu.Lock()
	sess := te.sessions["u-1"]
	te.mu.Unlock()
	sess.mu.Lock()
	_ = sess.file.Close()
	sess.file = nil
	sess.mu.Unlock()
	te.sweepOrphanParts(2 * time.Hour)
	if _, err := os.Stat(part); err != nil {
		t.Fatalf("路径还占着,关了文件的 .part 被孤儿清扫删了: %v", err)
	}
}
