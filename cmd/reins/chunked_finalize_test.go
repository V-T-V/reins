package main

// 分片传输的收尾与续传(第五轮第十三批)。
// 上传:远端合并脚本先顶替目标文件、再删分片、最后才算哈希——分片里有坏片时,目标位置换成了一拼接错的
// 文件、分片也没了;断点续传按「名字 + 大小」认片,坏片每一轮都被跳过,重试只是把同样的失败再走一遍。
// 下载:合并直接写目标文件,先删分片、先打「完成」,然后才比哈希——校验失败时目标位置留的是一个错文件;
// 续传同样只按大小认片,远端文件换了版本之后旧片会被拼进去。
// 这里是假 Relay + 真命令流程;远端脚本本身的真实执行见 chunked_remote_*_test.go。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// setChunkArgs 把分片参数调小,收尾时还原。
func setChunkArgs(t *testing.T, size int64, conc, retry int) {
	t.Helper()
	oldS, oldC, oldR := chunkSizeArg, concurrencyArg, chunkMaxRetryArg
	t.Cleanup(func() { chunkSizeArg, concurrencyArg, chunkMaxRetryArg = oldS, oldC, oldR })
	chunkSizeArg, concurrencyArg, chunkMaxRetryArg = size, conc, retry
}

// chunkRemote 造一份可复现的「远端文件」:第 i 字节 = (i*31+7) mod 251。
func chunkRemote(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + 7) % 251)
	}
	return b
}

func sha256Of(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeStamp 造一份断点续传的凭据(走产品里的写法),失败即致命。
func writeStamp(t *testing.T, path string, st chunkStamp) {
	t.Helper()
	if err := writeChunkStamp(path, st); err != nil {
		t.Fatal(err)
	}
}

// fakeChunkDownloads 给假 Relay 登记「按 offset/limit 切片」的下载应答,记下每一次请求的偏移。
func fakeChunkDownloads(t *testing.T, fr *fakeRelay, remote []byte) func() []int64 {
	t.Helper()
	return fakeChunkDownloadsWith(t, fr, remote, nil)
}

// fakeChunkDownloadsWith 同上;fail 说这一片要失败时回 500。
func fakeChunkDownloadsWith(t *testing.T, fr *fakeRelay, remote []byte, fail func(off int64) bool) func() []int64 {
	t.Helper()
	var mu sync.Mutex
	var offs []int64
	fr.on("POST", "/api/transfer/download", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		off, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
		lim, _ := strconv.ParseInt(q.Get("limit"), 10, 64)
		mu.Lock()
		offs = append(offs, off)
		mu.Unlock()
		if fail != nil && fail(off) {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		end := int64(len(remote))
		if lim > 0 && off+lim < end {
			end = off + lim
		}
		if off < 0 || off >= int64(len(remote)) {
			http.Error(w, "offset out of range", http.StatusBadRequest)
			return
		}
		_, _ = w.Write(remote[off:end])
	})
	return func() []int64 {
		mu.Lock()
		defer mu.Unlock()
		return append([]int64(nil), offs...)
	}
}

// fakeChunkUploads 给假 Relay 登记「收下分片就算传完」的上传应答,记下每一次请求的分片路径。
func fakeChunkUploads(t *testing.T, fr *fakeRelay) func() []string {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	fr.on("POST", "/api/transfer/upload", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Query().Get("path"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"transfer_id":"x","status":"uploaded"}`))
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// chunkListing 生成「文件名|字节数|SHA256」的列分片应答;bad 里的片给一个对不上的哈希,noHash 里的片不带哈希。
func chunkListing(base string, content []byte, chunkSz int64, bad, noHash map[int]bool) string {
	var sb strings.Builder
	for off := int64(0); off < int64(len(content)); off += chunkSz {
		end := off + chunkSz
		if end > int64(len(content)) {
			end = int64(len(content))
		}
		i := int(off / chunkSz)
		_, _ = fmt.Fprintf(&sb, "%s.ftpart%04d|%d", base, i, end-off)
		if !noHash[i] {
			sum := sha256Of(content[off:end])
			if bad[i] {
				sum = strings.Repeat("0", 64)
			}
			sb.WriteString("|" + sum)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// 断点续传按内容认片:大小对得上、哈希对不上的片不算完成;列表里没有哈希的片也不算(重传一遍比跳过一片坏片便宜)。
func TestCheckCompletedChunksVerifiesPartContent(t *testing.T) {
	setChunkArgs(t, 1024, 1, 1)
	dir := t.TempDir()
	local := filepath.Join(dir, "local.bin")
	content := chunkRemote(3500)
	if err := os.WriteFile(local, content, 0644); err != nil {
		t.Fatal(err)
	}
	other := chunkRemote(3500)
	other[1500] ^= 0xff // 第 1 片里的内容不一样,大小一样
	listing := fmt.Sprintf("%s.ftpart0000|1024|%s\n%s.ftpart0001|1024|%s\n%s.ftpart0002|1024\n",
		"remote.bin", sha256Of(content[0:1024]), "remote.bin", sha256Of(other[1024:2048]), "remote.bin")
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: listing})

	got := checkCompletedChunks(fr.cfg(), "a1", local, "remote.bin", 4, int64(len(content)), 1024)
	if !got[0] {
		t.Errorf("哈希一致的片应算完成: %v", got)
	}
	if got[1] {
		t.Errorf("大小一样、内容不一样的片不该算完成(合并出来一定对不上): %v", got)
	}
	if got[2] {
		t.Errorf("列表里没有哈希的片不该算完成: %v", got)
	}
}

// 远端合并报「哈希不符」是值得重试的:分片还在,下一轮续传只重传坏的那一片。
// 修前 mergeFailure 把所有 MERGE_FAIL 都当成结构性失败,重也不重试。
func TestMergeFailureShaMismatchIsRetryable(t *testing.T) {
	err := mergeFailure("MERGE_FAIL sha got="+strings.Repeat("a", 64)+" want="+strings.Repeat("b", 64)+"\n", errors.New("exit status 1"))
	if err == nil {
		t.Fatal("应报错")
	}
	if !strings.Contains(err.Error(), "MERGE_FAIL sha") {
		t.Errorf("报错应带远端的原因: %v", err)
	}
	if !isRetryableXferErr(err) {
		t.Errorf("哈希不符应可重试(续传只重传坏的那一片),实际被当成结构性失败: %v", err)
	}
}

// 整文件流程:列表里第 2 片的哈希对不上 → 只重传这一片;合并报哈希不符 → 重试一轮;第二轮合并成功。
// 两种方言各走一遍(这里只看下发的脚本,脚本本身的执行见 chunked_remote_*_test.go)。
func TestFileUploadChunkedRetriesWhenMergedHashMismatches(t *testing.T) {
	for _, osName := range []string{"linux/amd64", "windows/amd64"} {
		t.Run(osName, func(t *testing.T) {
			setChunkArgs(t, 1024, 2, 2)
			content := chunkRemote(3500)
			dir := t.TempDir()
			local := filepath.Join(dir, "local.bin")
			if err := os.WriteFile(local, content, 0644); err != nil {
				t.Fatal(err)
			}
			localSHA := sha256Of(content)
			// 任务顺序:列分片 → 合并(哈希不符)→ 列分片(都好了)→ 合并(成功)
			fr, tasks := opsRelay(t, osName,
				opsReply{ok: true, stdout: chunkListing("remote.bin", content, 1024, map[int]bool{1: true}, nil)},
				opsReply{ok: false, stdout: "MERGE_FAIL sha got=" + strings.Repeat("0", 64) + " want=" + localSHA + "\n", errMsg: "exit status 1"},
				opsReply{ok: true, stdout: chunkListing("remote.bin", content, 1024, nil, nil)},
				opsReply{ok: true, stdout: "MERGE_OK " + localSHA + "\n"})
			uploads := fakeChunkUploads(t, fr)
			resetDirectState(t)

			var err error
			out := captureStdout(t, func() {
				err = fileUploadChunked(fr.cfg(), "a1", local, "remote.bin", int64(len(content)))
			})
			if err != nil {
				t.Fatalf("第二轮合并成功,应整体成功,实际: %v\n输出:\n%s", err, out)
			}
			if got := uploads(); len(got) != 1 || !strings.HasSuffix(got[0], ".ftpart0001") {
				t.Errorf("只该重传哈希对不上的那一片,实际的上传: %v", got)
			}
			merges := 0
			for _, task := range tasks() {
				if strings.Contains(opsCommand(task), "MERGE_OK") {
					merges++
					if !strings.Contains(opsCommand(task), localSHA) {
						t.Errorf("合并任务应带上本地算好的 SHA256,让远端在顶替目标文件之前先核对")
					}
				}
			}
			if merges != 2 {
				t.Errorf("应下发 2 次合并任务,实际 %d", merges)
			}
		})
	}
}

// 下载续传:没有凭据说明分片属于哪个版本的远端文件时,已有的分片不该被认。
// 修前只看大小:上一版文件留下的同大小分片被拼进去,整文件哈希对不上,报错之后目标位置留的是拼接错的文件。
func TestChunkedDownloadDoesNotTrustUnstampedParts(t *testing.T) {
	setChunkArgs(t, 1024, 2, 2)
	remote := chunkRemote(3500)
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	stale := make([]byte, 1024)
	for i := range stale {
		stale[i] = 'X'
	}
	writeChunkFile(t, local+".ftpart0001", stale) // 上一版文件留下的第 1 片,大小正好
	writeChunkFile(t, local+".ftpart0007", stale) // 文件变小之后再也用不到的旧片
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: sha256Of(remote) + "\n"})
	offs := fakeChunkDownloads(t, fr, remote)
	resetDirectState(t)

	var err error
	out := captureStdout(t, func() {
		err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, int64(len(remote)))
	})
	if err != nil {
		t.Fatalf("来路不明的分片该整个重下、然后成功,实际: %v\n输出:\n%s", err, out)
	}
	if b, rerr := os.ReadFile(local); rerr != nil || string(b) != string(remote) {
		t.Errorf("下载内容不符: err=%v len=%d", rerr, len(b))
	}
	if n := len(offs()); n != 4 {
		t.Errorf("四片都该重新下载,实际 %d 次: %v", n, offs())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("完成后目录里只该有目标文件,实际: %v", ents)
	}
}

// 下载校验失败:目标位置原有的文件不能被动。修前合并直接写目标文件、先删分片、先打「✅ 分片下载完成」,
// 然后才比哈希——比不上时用户看到的是一句失败,目标位置却已经是一个错文件。
func TestChunkedDownloadKeepsDestinationOnHashMismatch(t *testing.T) {
	setChunkArgs(t, 1024, 2, 2)
	remote := chunkRemote(3500)
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	writeChunkFile(t, local, []byte("OLD"))
	// 查哈希和下载之间远端文件换了:哈希是旧的,内容是新的
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: sha256Of(chunkRemote(3400)) + "\n"})
	fakeChunkDownloads(t, fr, remote)
	resetDirectState(t)

	var err error
	out := captureStdout(t, func() {
		err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, int64(len(remote)))
	})
	if err == nil {
		t.Fatalf("哈希对不上应报错,实际成功;输出:\n%s", out)
	}
	if strings.Contains(out, "✅ 分片下载完成") {
		t.Errorf("校验通过之前不该打「完成」;输出:\n%s", out)
	}
	if b, rerr := os.ReadFile(local); rerr != nil || string(b) != "OLD" {
		t.Errorf("校验失败时目标位置原有的文件不该被动: err=%v len=%d", rerr, len(b))
	}
	for _, left := range []string{local + ".merging", local + ".ftpart0000"} {
		if _, rerr := os.Stat(left); !os.IsNotExist(rerr) {
			t.Errorf("校验失败后不该留下 %s: %v", left, rerr)
		}
	}
}

// 凭据对得上才续传:同一个 Agent、同一个远端文件的同一个版本、同一种切法——只下没下完的片;
// 完成后分片和凭据一起清掉。
func TestChunkedDownloadResumesOnlyWithMatchingStamp(t *testing.T) {
	setChunkArgs(t, 1024, 2, 2)
	remote := chunkRemote(3500)
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	// 上一次下到一半:第 1、3 片是好的,第 2 片只下了一半
	writeChunkFile(t, local+".ftpart0000", remote[0:1024])
	writeChunkFile(t, local+".ftpart0001", remote[1024:1500])
	writeChunkFile(t, local+".ftpart0002", remote[2048:3072])
	writeStamp(t, local+".ftpart.json", chunkStamp{Agent: "a1", Path: "remote.bin", Size: 3500, Chunk: 1024, SHA: sha256Of(remote)})
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: sha256Of(remote) + "\n"})
	offs := fakeChunkDownloads(t, fr, remote)
	resetDirectState(t)

	var err error
	out := captureStdout(t, func() {
		err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, 3500)
	})
	if err != nil {
		t.Fatalf("凭据对得上的续传应成功,实际: %v\n输出:\n%s", err, out)
	}
	got := offs()
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	if fmt.Sprint(got) != "[1024 3072]" {
		t.Errorf("只该下没下完的两片(偏移 1024、3072),实际: %v", got)
	}
	if b, rerr := os.ReadFile(local); rerr != nil || string(b) != string(remote) {
		t.Errorf("下载内容不符: err=%v len=%d", rerr, len(b))
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("完成后目录里只该有目标文件,实际: %v", ents)
	}
}

// 凭据对不上(远端文件换了版本 / 换了分片大小 / 换了个 Agent / 凭据写坏了):已有的分片整个丢掉重下。
func TestChunkedDownloadDiscardsPartsWhenStampDiffers(t *testing.T) {
	good := chunkStamp{Agent: "a1", Path: "remote.bin", Size: 3500, Chunk: 1024, SHA: sha256Of(chunkRemote(3500))}
	cases := []struct {
		name  string
		stamp chunkStamp
		raw   string // 直接写进凭据文件的内容(写坏了的那一格用)
	}{
		{"远端文件换了版本", chunkStamp{Agent: "a1", Path: "remote.bin", Size: 3400, Chunk: 1024, SHA: good.SHA}, ""},
		{"换了分片大小", chunkStamp{Agent: "a1", Path: "remote.bin", Size: 3500, Chunk: 512, SHA: good.SHA}, ""},
		{"换了个 Agent", chunkStamp{Agent: "a2", Path: "remote.bin", Size: 3500, Chunk: 1024, SHA: good.SHA}, ""},
		{"换了远端路径", chunkStamp{Agent: "a1", Path: "other.bin", Size: 3500, Chunk: 1024, SHA: good.SHA}, ""},
		{"凭据写坏了", chunkStamp{}, "{not json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setChunkArgs(t, 1024, 2, 2)
			remote := chunkRemote(3500)
			dir := t.TempDir()
			local := filepath.Join(dir, "out.bin")
			for i := 0; i < 4; i++ {
				writeChunkFile(t, fmt.Sprintf("%s.ftpart%04d", local, i), remote[i*1024:min((i+1)*1024, len(remote))])
			}
			if c.raw != "" {
				writeChunkFile(t, local+".ftpart.json", []byte(c.raw))
			} else {
				writeStamp(t, local+".ftpart.json", c.stamp)
			}
			fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: good.SHA + "\n"})
			offs := fakeChunkDownloads(t, fr, remote)
			resetDirectState(t)

			var err error
			out := captureStdout(t, func() {
				err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, 3500)
			})
			if err != nil {
				t.Fatalf("对不上凭据的分片该整个重下、然后成功,实际: %v\n输出:\n%s", err, out)
			}
			if n := len(offs()); n != 4 {
				t.Errorf("四片都该重新下载,实际 %d 次: %v", n, offs())
			}
		})
	}
}

// 认分片的名字只认「<目标>.ftpart + 数字」和凭据;用户自己的文件、别的文件的分片、目录都不动。
func TestRemoveChunkPartsOnlyTouchesItsOwn(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	for _, n := range []string{"out.bin", "out.bin.ftpart0000", "out.bin.ftpart0012", "out.bin.ftpart.json", "out.bin.ftpart_notes.txt",
		"out.bin.ftpart", "out.bin.ftpartXX", "out.bin.ftpart00", "other.bin.ftpart0000"} {
		writeChunkFile(t, filepath.Join(dir, n), []byte("x"))
	}
	if err := os.Mkdir(filepath.Join(dir, "out.bin.ftpart0001.d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := removeChunkParts(local + ".ftpart"); err != nil {
		t.Fatalf("清分片失败: %v", err)
	}
	ents, _ := os.ReadDir(dir)
	left := make([]string, 0, len(ents))
	for _, e := range ents {
		left = append(left, e.Name())
	}
	sort.Strings(left)
	want := []string{"other.bin.ftpart0000", "out.bin", "out.bin.ftpart", "out.bin.ftpart0001.d", "out.bin.ftpart00", "out.bin.ftpartXX", "out.bin.ftpart_notes.txt"}
	sort.Strings(want)
	if fmt.Sprint(left) != fmt.Sprint(want) {
		t.Errorf("清分片后的目录不符:\n got %v\nwant %v", left, want)
	}
	if err := removeChunkParts(filepath.Join(dir, "no-such.bin") + ".ftpart"); err != nil {
		t.Errorf("目录里什么都没有时不应报错: %v", err)
	}
}

// 续传只认能担保的片:序号在范围内、大小对得上、远端算出了哈希而且与本地那一段相同。
func TestCompletedChunksRejectsWhatItCannotVouchFor(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "local.bin")
	content := chunkRemote(3500)
	if err := os.WriteFile(local, content, 0644); err != nil {
		t.Fatal(err)
	}
	other := chunkRemote(3500)
	other[2100] ^= 0xff
	parts := []remotePart{
		{idx: 0, size: 1024, sha: sha256Of(content[0:1024])},    // 好
		{idx: 1, size: 1024, sha: sha256Of(content[1024:2048])}, // 好
		{idx: 2, size: 1024, sha: "NOHASH"},                     // 远端算不出哈希
		{idx: 2, size: 1000, sha: sha256Of(content[2048:3072])}, // 大小不对
		{idx: 3, size: 428, sha: sha256Of(content[3072:])},      // 最后一片,好
		{idx: 4, size: 1024, sha: sha256Of(other[0:1024])},      // 序号越界
		{idx: 1, size: 1024, sha: sha256Of(other[1024:2048])},   // 同一片的另一次列举行,内容对不上
	}
	got := completedChunks(parts, local, 4, 3500, 1024)
	want := map[int]bool{0: true, 1: true, 3: true}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("认出的片不符:\n got %v\nwant %v", got, want)
	}
	if got := completedChunks(nil, local, 4, 3500, 1024); len(got) != 0 {
		t.Errorf("列表为空不该认任何片: %v", got)
	}
	if got := completedChunks(parts, filepath.Join(dir, "nope.bin"), 4, 3500, 1024); len(got) != 0 {
		t.Errorf("本地文件打不开不该认任何片: %v", got)
	}
	// 文件大小正好是整片时,多列出来的「序号越界、0 字节」那一片大小恰好对得上——也不能认
	if got := completedChunks([]remotePart{{idx: 4, size: 0, sha: sha256Of(nil)}}, local, 4, 4096, 1024); len(got) != 0 {
		t.Errorf("序号越界的片不该认: %v", got)
	}
}

// 下到一半中断、重跑:上一次下好的片要接着用——凭据在第一遍开跑前就写下了,重跑时对得上;
// 只重下没下完的那一片。
func TestChunkedDownloadResumeSurvivesARerun(t *testing.T) {
	setChunkArgs(t, 1024, 1, 1) // 单路:分片按下标顺序下,哪几片下完了是确定的
	remote := chunkRemote(3500)
	dir := t.TempDir()
	local := filepath.Join(dir, "out.bin")
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: sha256Of(remote) + "\n"})
	var failLast atomic.Bool
	failLast.Store(true)
	offs := fakeChunkDownloadsWith(t, fr, remote, func(off int64) bool { return failLast.Load() && off == 3072 })
	resetDirectState(t)

	var err error
	out := captureStdout(t, func() {
		err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, 3500)
	})
	if err == nil {
		t.Fatalf("最后一片传不下来应报错,实际成功;输出:\n%s", out)
	}
	if _, rerr := os.Stat(local); !os.IsNotExist(rerr) {
		t.Errorf("没下完不该有目标文件: %v", rerr)
	}
	if !chunkStampMatches(local+".ftpart.json", chunkStamp{Agent: "a1", Path: "remote.bin", Size: 3500, Chunk: 1024, SHA: sha256Of(remote)}) {
		t.Fatalf("第一遍开跑时就该写下凭据(重跑才知道已有的分片是哪一版文件的)")
	}

	failLast.Store(false)
	offs1 := len(offs())
	out = captureStdout(t, func() {
		err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, 3500)
	})
	if err != nil {
		t.Fatalf("重跑应成功,实际: %v\n输出:\n%s", err, out)
	}
	if again := offs()[offs1:]; fmt.Sprint(again) != "[3072]" {
		t.Errorf("重跑只该下没下完的那一片(偏移 3072),实际: %v", again)
	}
	if b, rerr := os.ReadFile(local); rerr != nil || string(b) != string(remote) {
		t.Errorf("下载内容不符: err=%v len=%d", rerr, len(b))
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("完成后目录里只该有目标文件,实际: %v", ents)
	}
}

// 分片传输被 Agent 明确拒绝(策略拦截 / 要下载的文件不存在)是终态:不逐片重试、不整文件重试,
// 退出码与整文件路径一致(策略拦截 5、资源未找到 4)。整文件路径上一批已经这样了,分片路径没跟上——
// 真机端到端里路径被策略拒绝的一次上传,逐片重试加整文件重试一共发了 36 个请求、走了 3 轮才罢休。
func TestChunkedUploadPolicyRefusalIsFinal(t *testing.T) {
	setChunkArgs(t, 1024, 1, 2) // 单路:请求次序确定;每片重试给到 2 次——被拒绝的片要是还被逐片重试,请求就会变成 2 次
	content := chunkRemote(3500)
	dir := t.TempDir()
	local := filepath.Join(dir, "local.bin")
	writeChunkFile(t, local, content)
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: ""}) // 列分片:目标机上什么都没有
	var mu sync.Mutex
	n := 0
	fr.on("POST", "/api/transfer/upload", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"agent 拒绝: 路径策略拒绝: 越界"}`))
	})
	resetDirectState(t)
	noDirectMode = true // 这里只看中继路径;直连那头的拒绝见 TestChunkedDirectRefusalIsFinal

	var err error
	start := time.Now()
	out := captureStdout(t, func() {
		err = fileUploadChunked(fr.cfg(), "a1", local, "remote.bin", int64(len(content)))
	})
	if err == nil {
		t.Fatalf("被策略拦截应报错,实际成功;输出:\n%s", out)
	}
	if got := exitCodeOf(err); got != exitBlocked {
		t.Errorf("策略拦截的退出码应是 %d,实际 %d(%v)", exitBlocked, got, err)
	}
	mu.Lock()
	got := n
	mu.Unlock()
	if got != 1 {
		t.Errorf("被策略拦截后不该再试(逐片 / 整文件),上传请求应恰好 1 次,实际 %d 次", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("被策略拦截后不该退避等待,耗时 %v", elapsed)
	}
	if isRetryableXferErr(fmt.Errorf("分片 3: %w", errBlocked("x"))) || isRetryableXferErr(fmt.Errorf("分片 3: %w", errNotFound("x"))) {
		t.Errorf("明确的拒绝不该当作可重试的整文件失败")
	}
}

func TestChunkedDownloadRefusalsAreFinal(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		want   int
	}{
		{"策略拦截", http.StatusForbidden, exitBlocked},
		{"文件不存在", http.StatusNotFound, exitNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			setChunkArgs(t, 1024, 1, 2) // 单路:请求次序确定;每片重试 2 次(同上)
			remote := chunkRemote(3500)
			dir := t.TempDir()
			local := filepath.Join(dir, "out.bin")
			fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: sha256Of(remote) + "\n"})
			var mu sync.Mutex
			n := 0
			fr.on("POST", "/api/transfer/download", func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				n++
				mu.Unlock()
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(`{"error":"agent 拒绝: 测试拒绝"}`))
			})
			resetDirectState(t)
			noDirectMode = true // 只看中继路径(同上)

			var err error
			out := captureStdout(t, func() {
				err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, int64(len(remote)))
			})
			if err == nil {
				t.Fatalf("被拒绝应报错,实际成功;输出:\n%s", out)
			}
			if got := exitCodeOf(err); got != c.want {
				t.Errorf("被回 %d:退出码应是 %d,实际 %d(%v)", c.status, c.want, got, err)
			}
			mu.Lock()
			got := n
			mu.Unlock()
			if got != 1 {
				t.Errorf("被拒绝后不该逐片重试,下载请求应恰好 1 次,实际 %d 次", got)
			}
		})
	}
}

// 分片走直连时被 Agent 明确拒绝,同样不该再问一遍中继(整文件路径上一批已经这样了,分片路径没跟上)。
func TestChunkedDirectRefusalIsFinal(t *testing.T) {
	const download, upload = "download", "upload"
	for _, c := range []struct {
		name, dir string
		status    int
		want      int
	}{
		{"上传被策略拦截", upload, http.StatusForbidden, exitBlocked},
		{"下载被策略拦截", download, http.StatusForbidden, exitBlocked},
		{"下载的文件不存在", download, http.StatusNotFound, exitNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			setChunkArgs(t, 1024, 1, 2) // 单路:请求次序确定;每片重试 2 次
			content := chunkRemote(3500)
			var begins, relayHits atomic.Int32
			agent := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/xfer/probe":
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "agent": "a1"})
				case "/xfer/begin":
					begins.Add(1)
					w.WriteHeader(c.status)
					_, _ = w.Write([]byte(`{"accepted":false,"reason":"测试拒绝"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(agent.Close)

			opsOut := "" // 上传:列分片,目标机上什么都没有
			if c.dir == download {
				opsOut = sha256Of(content) + "\n"
			}
			fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: opsOut})
			fr.on("POST", "/api/transfer/direct", jsonHandler(http.StatusOK,
				`{"direct":true,"ticket_id":"tid-1","secret":"sec-1","addrs":["`+agent.Listener.Addr().String()+`"],"expiry_unix":4102444800}`))
			relayPath := "/api/transfer/" + c.dir
			fr.on("POST", relayPath, func(w http.ResponseWriter, _ *http.Request) {
				relayHits.Add(1)
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(`{"error":"agent 拒绝: 测试拒绝"}`))
			})
			resetDirectState(t)

			dir := t.TempDir()
			local := filepath.Join(dir, "out.bin")
			var err error
			_ = captureStdout(t, func() {
				if c.dir == download {
					err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, int64(len(content)))
					return
				}
				local = filepath.Join(dir, "local.bin")
				writeChunkFile(t, local, content)
				err = fileUploadChunked(fr.cfg(), "a1", local, "remote.bin", int64(len(content)))
			})
			if err == nil {
				t.Fatal("被拒应报错")
			}
			if got := exitCodeOf(err); got != c.want {
				t.Errorf("直连被回 %d:退出码应是 %d,实际 %d(%v)", c.status, c.want, got, err)
			}
			if n := begins.Load(); n != 1 {
				t.Errorf("直连已经被拒绝(%d),不该再试:begin 应恰好 1 次,实际 %d 次", c.status, n)
			}
			if n := relayHits.Load(); n != 0 {
				t.Errorf("直连已经被 Agent 拒绝(%d),却又回落中继跑了 %d 趟", c.status, n)
			}
		})
	}
}

func TestMergeExpectSHAOnlyTakesLowerHex64(t *testing.T) {
	ok := sha256Of([]byte("x"))
	for _, c := range []struct{ in, want string }{
		{ok, ok}, {"", ""}, {strings.ToUpper(ok), ""}, {"abc", ""}, {ok[:63], ""},
	} {
		if got := mergeExpectSHA(c.in); got != c.want {
			t.Errorf("mergeExpectSHA(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// 某一片失败时要「先让等待方拿得到错误、再叫停其余分片」。等待方(进度循环)是被取消唤醒的,
// 醒来后只看一眼错误通道——先取消的话,两个动作在两台核上各走各的,等待方可能先醒、看到通道是空的,
// 当成「全部分片都完成了」接着往下合并。
// 真机端到端里撞上过一次(2026-12-24):路径被策略拒绝的一次上传,最后报的是「MERGE_FAIL partsdir=… notfound」、
// 退出码 1;单独复现 12 遍没撞上。时序窗口只有一个函数调用,靠复现守不住——这里直接盯着「叫停的那一刻错误在不在」。
func TestChunkAbortReportsBeforeStopping(t *testing.T) {
	var stop *chunkAbort
	var seenAtStop []error // 叫停的那一刻从错误通道里取到的(fail 在同一个 goroutine 里同步调用它)
	stops := 0
	stop = newChunkAbort(func() {
		stops++
		if err, ok := stop.take(); ok {
			seenAtStop = append(seenAtStop, err)
		}
	})

	want := errors.New("分片 3: 分片 3 被拒绝")
	stop.fail(want)
	if len(seenAtStop) != 1 || seenAtStop[0] != want {
		t.Errorf("叫停其余分片的那一刻错误必须已经取得到,实际取到 %v——等待方被取消唤醒后可能看到一个空的错误通道", seenAtStop)
	}
	if stops != 1 {
		t.Errorf("失败一次应叫停一次,实际 %d 次", stops)
	}

	// 后面的失败不再生效:第一个错误不被覆盖,也不再叫停
	stop.fail(errors.New("分片 7: 后来的错"))
	if stops != 1 || len(seenAtStop) != 1 {
		t.Errorf("第一片失败的说了算:叫停 %d 次、取到 %v", stops, seenAtStop)
	}
	if err, ok := stop.take(); ok {
		t.Errorf("错误只该有一份,又取到 %v", err)
	}
}

// 多路 worker 同时失败:只认一个,而且叫停之前它一定已经在了。
func TestChunkAbortConcurrentFailuresKeepOne(t *testing.T) {
	errs := []error{errors.New("a"), errors.New("b"), errors.New("c"), errors.New("d")}
	oneOf := func(err error) bool {
		for _, e := range errs {
			if e == err {
				return true
			}
		}
		return false
	}
	for round := 0; round < 200; round++ {
		var stop *chunkAbort
		var mu sync.Mutex
		var taken []error // 叫停那一刻取到的 + 事后补取的,合计应恰好一份
		stops := 0
		stop = newChunkAbort(func() {
			mu.Lock()
			defer mu.Unlock()
			stops++
			if err, ok := stop.take(); ok {
				taken = append(taken, err)
			}
		})

		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				stop.fail(errs[i])
			}(i)
		}
		close(start)
		wg.Wait()
		mu.Lock()
		if err, ok := stop.take(); ok {
			taken = append(taken, err)
		}
		mu.Unlock()

		if len(taken) != 1 {
			t.Fatalf("第 %d 轮:四路都失败了,错误应恰好一份,实际 %v", round, taken)
		}
		if !oneOf(taken[0]) {
			t.Fatalf("第 %d 轮:取到了不该有的错误 %v", round, taken[0])
		}
		if stops != 1 {
			t.Fatalf("第 %d 轮:只该叫停一次,实际 %d 次", round, stops)
		}
	}
}

// 一片怎么都传不上去:报的是这一片的错,不去合并,后面的片也不再传。
// 这条路径一直有,只是没有测试盯着——真机端到端里「错误被丢、照样去合并」就是在这里露出来的
// (见 chunkAbort):合并缺着一片,最后报的是一句不相干的 MERGE_FAIL。
func TestChunkedUploadStopsWhenAChunkKeepsFailing(t *testing.T) {
	setChunkArgs(t, 1024, 1, 2) // 单路:请求次序确定;每片重试 2 次
	oldFileRetry := fileMaxRetryArg
	t.Cleanup(func() { fileMaxRetryArg = oldFileRetry })
	fileMaxRetryArg = 0          // 不整文件重试:只看一轮
	content := chunkRemote(3500) // 4 片
	local := filepath.Join(t.TempDir(), "local.bin")
	writeChunkFile(t, local, content)
	fr, opsTasks := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: ""}) // 远端只该有「列分片」这一步
	var mu sync.Mutex
	var paths []string
	fr.on("POST", "/api/transfer/upload", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		mu.Lock()
		paths = append(paths, p)
		mu.Unlock()
		if strings.HasSuffix(p, "ftpart0001") {
			http.Error(w, "disk full", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"transfer_id":"x","status":"uploaded"}`))
	})
	resetDirectState(t)
	noDirectMode = true

	var err error
	out := captureStdout(t, func() {
		err = fileUploadChunked(fr.cfg(), "a1", local, "remote.bin", int64(len(content)))
	})
	if err == nil {
		t.Fatalf("有一片传不上去应报错,实际成功;输出:\n%s", out)
	}
	for _, want := range []string{"分片 1 传 2 次均失败", "disk full"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("应原样报这一片的错(含 %q),实际: %v", want, err)
		}
	}
	mu.Lock()
	counts := map[string]int{}
	for _, p := range paths {
		counts[p]++
	}
	mu.Unlock()
	if len(counts) != 2 || counts["remote.bin.ftpart0000"] != 1 || counts["remote.bin.ftpart0001"] != 2 {
		t.Errorf("第 0 片传 1 次、第 1 片试 2 次,第 2、3 片不再传;实际各片请求次数 %v", counts)
	}
	if n := len(opsTasks()); n != 1 {
		t.Errorf("有分片没传完就不该下发合并任务:远端任务应只有列分片 1 个,实际 %d 个", n)
	}
}

// recordBackoff 把分片重试之间的等待换成不真等的,记下每一次要等多久。
func recordBackoff(t *testing.T) func() []time.Duration {
	t.Helper()
	old := waitBackoff
	t.Cleanup(func() { waitBackoff = old })
	var mu sync.Mutex
	var waits []time.Duration
	waitBackoff = func(_ context.Context, d time.Duration) bool {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		return true
	}
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), waits...)
	}
}

// 一片的最后一次重试也失败之后,不再白等一个退避才报错。修前默认的 3 次重试要在第 3 次失败后再等 4 秒,
// 6 次是 30 秒——那之后没有下一次尝试,等的这几秒到头只会换来一句「传 N 次均失败」。上传、下载都这样。
func TestChunkedUploadDoesNotWaitAfterTheLastAttempt(t *testing.T) {
	setChunkArgs(t, 1024, 1, 3) // 一片,重试 3 次
	oldFileRetry := fileMaxRetryArg
	t.Cleanup(func() { fileMaxRetryArg = oldFileRetry })
	fileMaxRetryArg = 0
	waits := recordBackoff(t)
	content := chunkRemote(1024)
	local := filepath.Join(t.TempDir(), "local.bin")
	writeChunkFile(t, local, content)
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: ""})
	fr.on("POST", "/api/transfer/upload", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "disk full", http.StatusInternalServerError)
	})
	resetDirectState(t)
	noDirectMode = true

	var err error
	out := captureStdout(t, func() {
		err = fileUploadChunked(fr.cfg(), "a1", local, "remote.bin", int64(len(content)))
	})
	if err == nil || !strings.Contains(err.Error(), "传 3 次均失败") {
		t.Fatalf("重试 3 次都失败应报「传 3 次均失败」,实际: %v\n输出:\n%s", err, out)
	}
	if got := waits(); fmt.Sprint(got) != "[1s 2s]" {
		t.Errorf("3 次尝试之间等 2 次(1 秒、2 秒);最后一次失败之后没有下一次可等,不该再等。实际等了 %v", got)
	}
}

func TestChunkedDownloadDoesNotWaitAfterTheLastAttempt(t *testing.T) {
	setChunkArgs(t, 1024, 1, 3) // 一片,重试 3 次
	waits := recordBackoff(t)
	local := filepath.Join(t.TempDir(), "out.bin")
	fr, _ := opsRelay(t, "linux/amd64", opsReply{ok: true, stdout: sha256Of(chunkRemote(1024)) + "\n"})
	fr.on("POST", "/api/transfer/download", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	resetDirectState(t)
	noDirectMode = true

	var err error
	out := captureStdout(t, func() {
		err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, 1024)
	})
	if err == nil || !strings.Contains(err.Error(), "下载 3 次均失败") {
		t.Fatalf("重试 3 次都失败应报「下载 3 次均失败」,实际: %v\n输出:\n%s", err, out)
	}
	if got := waits(); fmt.Sprint(got) != "[1s 2s]" {
		t.Errorf("3 次尝试之间等 2 次(1 秒、2 秒);最后一次失败之后没有下一次可等,不该再等。实际等了 %v", got)
	}
}
