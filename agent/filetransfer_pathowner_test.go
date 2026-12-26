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
