package main

// 整文件下载的完整性(第五轮第十六批)。不超过 50MB 的文件、以及查不到远端大小的下载走这条路
// (超过的走分片,那边逐片对长度、整文件对 SHA256)。
//   1. 应答半截就正常收尾:修前只看「读的时候没报错」——半截文件落盘、打「下载完成」、退出码 0。
//      Relay 从 2026-12-25 起没传完不让应答正常收尾,可中间的代理会把它「理顺」成正常收尾;应答头里的
//      X-Xfer-Size 是第二道,老 Relay 没有它就退而用前面探到的大小。
//   2. 目标位置原有的文件:修前一开始就 os.Create 把它截了——下载再失败,原来的好文件也没了。
//   3. 管道模式(<local-path> 是 -):除了 1,stdout 里还混着一行「下载 … → -」的提示。

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// wholeDL 是假 Relay 一次整文件下载应答的形状。
type wholeDL struct {
	sizeHeader string // 应答头 X-Xfer-Size;空串 = 不带(2026-12-25 之前的 Relay)
	body       []byte // 实际发出的字节
	abort      bool   // 发完 body 掐断连接:Relay 没传完时不让应答正常收尾
}

// fakeWholeDownload 给假 Relay 登记「整文件下载」的应答(带 offset / limit 的分片请求不在内,回 400)。
func fakeWholeDownload(t *testing.T, fr *fakeRelay, dl wholeDL) {
	t.Helper()
	fr.on("POST", "/api/transfer/download", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") != "" {
			http.Error(w, "not a whole-file download", http.StatusBadRequest)
			return
		}
		if dl.sizeHeader != "" {
			w.Header().Set("X-Xfer-Size", dl.sizeHeader)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(dl.body)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if dl.abort {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("假 Relay 的应答没法掐断连接")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("掐断连接失败: %v", err)
				return
			}
			conn.Close()
		}
	})
}

// quietDownload 关掉进度输出,跑一次 file download,返回 stdout 里写的内容与它的错误(提示行都收走,不进测试输出)。
func quietDownload(t *testing.T, fr *fakeRelay, local string) (string, error) {
	t.Helper()
	oldQuiet := syncQuiet.Load()
	syncQuiet.Store(true)
	t.Cleanup(func() { syncQuiet.Store(oldQuiet) })
	var err error
	var stdout string
	_ = captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			err = fileDownload(fr.cfg(), []string{"-a", "a1", "remote.bin", local})
		})
	})
	return stdout, err
}

const wholeOldFile = "目标位置原来的好文件"

func TestWholeDownloadDoesNotPassOffHalfAFile(t *testing.T) {
	full := chunkRemote(1000) // 探到的远端大小是 1000
	half := full[:400]
	for _, c := range []struct {
		name, sizeHeader string
		body             []byte
		abort            bool
	}{
		{"应答半截就收尾(新 Relay:拿 X-Xfer-Size 对)", "1000", half, false},
		{"应答半截就收尾(老 Relay:拿探到的大小对)", "", half, false},
		{"连接中途断掉", "1000", half, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetDirectState(t)
			fr, _ := opsRelay(t, "windows/amd64", opsOK("1000\n"))
			fakeWholeDownload(t, fr, wholeDL{c.sizeHeader, c.body, c.abort})

			dir := t.TempDir()
			local := filepath.Join(dir, "out.bin")
			if err := os.WriteFile(local, []byte(wholeOldFile), 0644); err != nil {
				t.Fatal(err)
			}
			_, err := quietDownload(t, fr, local)
			if err == nil {
				t.Fatalf("应答只有 %d 字节(应为 1000),下载却报了成功", len(c.body))
			}
			if got := exitCodeOf(err); got != exitGeneric {
				t.Errorf("半截下载是普通错误,退出码应 %d,实际 %d(%v)", exitGeneric, got, err)
			}
			got, rerr := os.ReadFile(local)
			if rerr != nil || string(got) != wholeOldFile {
				t.Errorf("下载没成,目标位置原来的文件应原样留着,实际 %q(读: %v)", got, rerr)
			}
			if _, serr := os.Stat(local + ".dlpart"); !os.IsNotExist(serr) {
				t.Errorf("半截的临时文件应清掉: %v", serr)
			}
		})
	}
}

// 对照:完整的应答照常落盘(临时文件改名顶替目标),退出码 0,不留临时文件。
func TestWholeDownloadReplacesTheFileWhenComplete(t *testing.T) {
	full := chunkRemote(1000)
	for _, c := range []struct{ name, probe, sizeHeader string }{
		{"新 Relay:长度以 X-Xfer-Size 为准", "1000\n", "1000"},
		{"老 Relay:长度以探到的大小为准", "1000\n", ""},
		{"两头说法不一致时以 Relay 的应答头为准", "999\n", "1000"},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetDirectState(t)
			fr, _ := opsRelay(t, "windows/amd64", opsOK(c.probe))
			fakeWholeDownload(t, fr, wholeDL{c.sizeHeader, full, false})

			dir := t.TempDir()
			local := filepath.Join(dir, "out.bin")
			if err := os.WriteFile(local, []byte(wholeOldFile), 0644); err != nil {
				t.Fatal(err)
			}
			_, err := quietDownload(t, fr, local)
			if err != nil {
				t.Fatalf("完整的下载不该报错: %v", err)
			}
			got, rerr := os.ReadFile(local)
			if rerr != nil || !bytes.Equal(got, full) {
				t.Errorf("目标文件应换成下载下来的内容,实际 %d 字节(应 1000;读: %v)", len(got), rerr)
			}
			if _, serr := os.Stat(local + ".dlpart"); !os.IsNotExist(serr) {
				t.Errorf("下完之后临时文件应改名走,实际还在: %v", serr)
			}
		})
	}
}

// 管道模式(<local-path> 是 -):已经写出去的收不回来,但退出码得说明没下完;而且 stdout 里只能有文件的内容。
func TestWholeDownloadToStdoutFailsWhenTheBodyIsShort(t *testing.T) {
	resetDirectState(t)
	full := chunkRemote(1000)
	half := full[:400]
	fr := newFakeRelay(t)
	fakeWholeDownload(t, fr, wholeDL{"1000", half, false})

	stdout, err := quietDownload(t, fr, "-")
	if err == nil {
		t.Fatalf("应答只有 400 字节(应为 1000),下载却报了成功")
	}
	if got := exitCodeOf(err); got != exitGeneric {
		t.Errorf("半截下载是普通错误,退出码应 %d,实际 %d(%v)", exitGeneric, got, err)
	}
	if stdout != string(half) {
		t.Errorf("stdout 里应当恰好是已写出的那 %d 字节,实际 %d 字节:开头 %q", len(half), len(stdout), headOf(stdout))
	}
}

// 对照:管道模式下完整的下载退出码 0,stdout 里恰好是文件内容(修前前面多一行「下载 … → -」)。
func TestWholeDownloadToStdoutCarriesOnlyTheFile(t *testing.T) {
	resetDirectState(t)
	full := chunkRemote(1000)
	fr := newFakeRelay(t)
	fakeWholeDownload(t, fr, wholeDL{"1000", full, false})

	stdout, err := quietDownload(t, fr, "-")
	if err != nil {
		t.Fatalf("完整的下载不该报错: %v", err)
	}
	if stdout != string(full) {
		t.Errorf("stdout 里应当恰好是文件内容,实际 %d 字节(应 1000):开头 %q", len(stdout), headOf(stdout))
	}
}

func headOf(s string) string {
	if len(s) > 48 {
		return s[:48]
	}
	return s
}
