package main

// 第五轮第四十五批(2026-12-28)顺带:上传到一半客户端断开,版本仓库里不该留下半截的文件。
//
// Windows 上打开着的文件删不掉:修前 UpdateRepo.Save 在落盘的文件还开着的时候删它,删不掉也不看结果——上传到一半断了
// (客户端断线),半截的 .exe 就留在版本仓库里,List() 把它当一个版本列出来;显式版本号重传失败时,半截的还会顶掉原来的那个版本
// (创建时是截断重写)。Linux 上打开着的文件能删,所以只在 Windows 上出得来。
// 只用到修前修后都有的入口,可以原样放到修前的代码上跑——修前在 Windows 上应当红。

import (
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

// b45AbortMidBody 发请求头 + 一小段请求体,然后立刻关掉连接(客户端断线)。
func b45AbortMidBody(t *testing.T, addr, path string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("连 %s: %v", addr, err)
	}
	defer conn.Close()
	_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: reins.test\r\nAuthorization: Bearer %s\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\n\r\n%s",
		path, isoAdmin, 100000, "MZ-halfway")
	if err != nil {
		t.Fatalf("发请求头: %v", err)
	}
}

// TestAnInterruptedUpdateUploadLeavesNoHalfFile 上传到一半断开:新版本号不留下文件;重传已有版本号失败时,不拿半截的文件
// 顶掉原来的那个版本。
func TestAnInterruptedUpdateUploadLeavesNoHalfFile(t *testing.T) {
	h := newB44Harness(t)
	const good = "GOOD-BINARY-0123456789-0123456789"
	res := b44Request(t, h.srv, "POST", "/api/updates/upload?version=b45-good", isoAdmin, good)
	if res.code != 200 {
		t.Fatalf("先放一个好版本:状态码 = %d,期望 200(响应: %.200s)", res.code, res.raw)
	}
	addr := h.srv.Listener.Addr().String()
	b45AbortMidBody(t, addr, "/api/updates/upload?version=b45-broken")
	b45AbortMidBody(t, addr, "/api/updates/upload?version=b45-good")
	time.Sleep(500 * time.Millisecond) // 服务端读到断开、走完出错的那条路

	if p := h.r.updateRepo.BinPath("b45-broken"); p != "" {
		st, _ := os.Stat(p)
		size := int64(-1)
		if st != nil {
			size = st.Size()
		}
		t.Errorf("上传到一半断开,不该在版本仓库里留下半截的文件: %s(%d 字节)", p, size)
	}
	for _, v := range h.r.updateRepo.List() {
		if v.Version == "b45-broken" {
			t.Errorf("半截的文件不该被 List() 当成一个版本列出来: %+v", v)
		}
	}
	if p := h.r.updateRepo.BinPath("b45-good"); p != "" {
		if got, _ := os.ReadFile(p); string(got) != good {
			t.Errorf("重传已有版本号失败,半截的文件(%d 字节)顶掉了原来的版本", len(got))
		}
	}
}
