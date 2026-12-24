package main

// 远端任务的超时随文件大小走(第五轮第十四批)。
//
// 分片传输里有三处任务要在目标机上把整个文件读一遍:下载开跑前查远端哈希、上传续传前列已传分片(每片算一遍哈希)、
// 上传收尾时合并(读一遍分片、写一遍、再读一遍算哈希)。修前查哈希固定 120 秒、合并固定 600 秒、列分片按 64MB/s
// 估算又封顶 600 秒——大文件在慢盘上算不完就被 Agent 按超时杀掉:下载打一句警告、不做整文件校验接着下;
// 上传每一轮重试都在合并那一步被杀,传不完;续传因为列不出分片,每一轮都整文件重传。
//
// 这里对着假 Relay 断言「下发的任务超时够把文件按 16MB/s 读完」,并且不比修前的固定值短。
// 真实的读速没在这里测:这台机器上 PowerShell 的 Get-FileHash 是 178 ~ 415MB/s,慢盘上只能按速率算。

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// readBudget 是测试认定的最低读速(每秒):超时至少要够按它把数据过一遍。
const readBudget = 16 << 20

// readSeconds 是按 readBudget 读完 size 字节要多少秒(向上取整)。
func readSeconds(size int64) int { return int((size + readBudget - 1) / readBudget) }

// chunkTaskTimeout 的算术:向上取整、只放宽不收紧(同样的参数不比修前的值小)、异常大小不溢出成负数。
func TestChunkTaskTimeoutArithmetic(t *testing.T) {
	const floor = int64(chunkFloorBytesPerSec)
	maxInt := int(^uint(0) >> 1)
	huge := int64(60) + 3*(math.MaxInt64/floor+1)
	if huge > int64(maxInt) {
		huge = int64(maxInt)
	}
	for _, c := range []struct {
		name    string
		base    int
		atLeast int
		passes  int
		size    int64
		want    int
	}{
		{"空文件:取修前的下限", 30, 120, 1, 0, 120},
		{"刚好一个速率单位,加完仍不到下限:取下限", 30, 120, 1, floor, 120},
		{"多 1 字节进 1 秒", 30, 0, 1, floor + 1, 32},
		{"2GB 过三遍:算出来 444,仍取修前的 600", 60, 600, 3, 2 << 30, 600},
		{"2GB 过三遍(不设下限):60 + 3 × 128", 60, 0, 3, 2 << 30, 444},
		{"大小是负数:当下限", 60, 600, 3, -1, 600},
		{"大小是天文数字:不溢出、不变成负数", 60, 0, 3, math.MaxInt64, int(huge)},
	} {
		if got := chunkTaskTimeout(c.base, c.atLeast, c.passes, c.size); got != c.want {
			t.Errorf("%s: 应得 %d,实际 %d", c.name, c.want, got)
		}
	}
	// 只放宽、不收紧:列分片修前是「30 + 每 64MB 一秒、封顶 600」,新算法在各个大小上都不能比它小;
	// 查哈希 / 合并修前是固定值,同理。
	for size := int64(0); size <= 1024<<30; size += 7 << 30 {
		oldList := 30 + int(size/(64<<20))
		if oldList > 600 {
			oldList = 600
		}
		if got := chunkTaskTimeout(30, 0, 1, size); got < oldList {
			t.Errorf("列分片 %d 字节:超时 %d 比修前的 %d 短", size, got, oldList)
		}
		if got := chunkTaskTimeout(30, 120, 1, size); got < 120 {
			t.Errorf("查哈希 %d 字节:超时 %d 比修前的 120 短", size, got)
		}
		if got := chunkTaskTimeout(60, 600, 3, size); got < 600 {
			t.Errorf("合并 %d 字节:超时 %d 比修前的 600 短", size, got)
		}
	}
}

// fastOpsPoll 把任务结果的轮询间隔调小(默认 1 秒),收尾时还原。
func fastOpsPoll(t *testing.T) {
	t.Helper()
	old := opsPollInterval
	t.Cleanup(func() { opsPollInterval = old })
	opsPollInterval = 5 * time.Millisecond
}

// 下载开跑前查远端哈希:要把整个文件读一遍,超时得够读完。
func TestChunkHashQueryTimeoutScalesWithFileSize(t *testing.T) {
	fastOpsPoll(t)
	for _, c := range []struct {
		name string
		size int64
	}{
		{"200MB(修前的 120 秒就够,不该变短)", 200 << 20},
		{"8GB", 8 << 30},
		{"40GB", 40 << 30},
	} {
		t.Run(c.name, func(t *testing.T) {
			// 查哈希的任务回「文件不存在」:流程到这里就停,不用真去下
			fr, tasks := opsRelay(t, "windows/amd64", opsOK("NOTFOUND\n"))
			local := filepath.Join(t.TempDir(), "out.bin")
			err := fileDownloadChunked(fr.cfg(), "a1", "big.bin", local, c.size)
			if err == nil || !strings.Contains(err.Error(), "远端文件不存在") {
				t.Fatalf("查哈希回报文件不存在,流程应在这里停下,实际: %v", err)
			}
			sent := tasks()
			if len(sent) != 1 {
				t.Fatalf("应只下发查哈希这一个任务,实际 %d 个", len(sent))
			}
			want := 30 + readSeconds(c.size)
			if sent[0].Timeout < want {
				t.Errorf("%s 的文件按 16MB/s 读完要 %d 秒,查哈希任务的超时只有 %d 秒——算到一半就被杀了,下载会不做整文件校验",
					c.name, want, sent[0].Timeout)
			}
			if sent[0].Timeout < 120 {
				t.Errorf("查哈希任务的超时不该比修前(120 秒)短,实际 %d 秒", sent[0].Timeout)
			}
		})
	}
}

// 上传收尾的远端合并:读一遍分片、写一遍、再读一遍算哈希——数据量过三遍。
func TestChunkMergeTimeoutScalesWithFileSize(t *testing.T) {
	fastOpsPoll(t)
	const chunkSz = 64 << 10
	for _, osName := range []string{"windows/amd64", "linux/amd64"} {
		t.Run(osName, func(t *testing.T) {
			setChunkArgs(t, chunkSz, 1, 1)
			content := chunkRemote(chunkSz)
			local := filepath.Join(t.TempDir(), "local.bin")
			if err := os.WriteFile(local, content, 0644); err != nil {
				t.Fatal(err)
			}
			localSHA := sha256Of(content)
			const totalSize = 40 << 30 // 名义大小:合并要过多久看它,不用真造这么大的文件
			// 分片已经全在目标机上(列表说第 0 片传完了)→ 不上传,直接合并
			fr, tasks := opsRelay(t, osName,
				opsOK(fmt.Sprintf("remote.bin.ftpart0000|%d|%s\n", len(content), localSHA)),
				opsOK("MERGE_OK "+localSHA+"\n"))

			var err error
			out := captureStdout(t, func() {
				err = uploadOnce(fr.cfg(), "a1", local, "remote.bin", totalSize, 1, chunkSz, 1, localSHA, &xferStats{})
			})
			if err != nil {
				t.Fatalf("合并回报成功,应整体成功,实际: %v\n输出:\n%s", err, out)
			}
			sent := tasks()
			if len(sent) != 2 {
				t.Fatalf("应下发「列分片 → 合并」两个任务,实际 %d 个", len(sent))
			}
			want := 60 + 3*readSeconds(totalSize)
			if sent[1].Timeout < want {
				t.Errorf("40GB 过三遍、按 16MB/s 算要 %d 秒,合并任务的超时只有 %d 秒——合并到一半被杀,每一轮重试都死在这一步",
					want, sent[1].Timeout)
			}
			if sent[1].Timeout < 600 {
				t.Errorf("合并任务的超时不该比修前(600 秒)短,实际 %d 秒", sent[1].Timeout)
			}
		})
	}
}

// 上传续传前列已传分片:每片都要重读一遍算哈希,耗时与已传的字节成正比;不该封顶。
func TestChunkListTimeoutIsNotCapped(t *testing.T) {
	fastOpsPoll(t)
	const size = 400 << 30
	fr, tasks := opsRelay(t, "windows/amd64", opsOK(""))
	if _, err := listRemoteChunks(fr.cfg(), "a1", "big.bin", size); err != nil {
		t.Fatalf("列分片: %v", err)
	}
	sent := tasks()
	if len(sent) != 1 {
		t.Fatalf("应只下发列分片这一个任务,实际 %d 个", len(sent))
	}
	want := 30 + readSeconds(size)
	if sent[0].Timeout < want {
		t.Errorf("400GB 已传的分片按 16MB/s 重读一遍要 %d 秒,列分片任务的超时只有 %d 秒——列不出来就丢掉续传、整文件重传",
			want, sent[0].Timeout)
	}
}

// 下载查不到远端哈希时:开头的警告会被后面的进度输出冲走,收尾要再说一遍「没有做整文件校验」。
// 修前收尾只打「✅ 分片下载完成」和本地哈希,「SHA256 一致」那一行不出现——看上去和校验过的一样。
func TestChunkedDownloadSaysWhenItSkippedVerification(t *testing.T) {
	fastOpsPoll(t)
	setChunkArgs(t, 1024, 2, 1)
	remote := chunkRemote(3500)
	for _, c := range []struct {
		name    string
		shaRepl opsReply
		warns   bool
	}{
		{"查得到哈希", opsOK(sha256Of(remote) + "\n"), false},
		{"查不到哈希(超时)", opsReply{ok: false, errMsg: "超时或取消"}, true},
		{"查不到哈希(没有 sha256 工具)", opsReply{ok: false, errMsg: "exit status 1", stderr: "no sha256 tool"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			local := filepath.Join(t.TempDir(), "out.bin")
			fr, _ := opsRelay(t, "linux/amd64", c.shaRepl)
			fakeChunkDownloads(t, fr, remote)

			var err error
			out := captureStdout(t, func() {
				err = fileDownloadChunked(fr.cfg(), "a1", "remote.bin", local, int64(len(remote)))
			})
			if err != nil {
				t.Fatalf("下载应成功(查不到哈希只是不校验),实际: %v\n输出:\n%s", err, out)
			}
			got, err := os.ReadFile(local)
			if err != nil || string(got) != string(remote) {
				t.Fatalf("下载下来的内容应与远端一致(err=%v,len=%d)", err, len(got))
			}
			const caveat = "没有做整文件校验"
			at := strings.Index(out, caveat)
			if c.warns && at < 0 {
				t.Errorf("没查到远端哈希,收尾应明说「%s」,实际输出里没有:\n%s", caveat, out)
			}
			if !c.warns && at >= 0 {
				t.Errorf("查到了远端哈希并校验过,不该说「%s」:\n%s", caveat, out)
			}
			// 要说就放在「完成」之后:用户最后看到的是这一句
			if done := strings.Index(out, "分片下载完成"); c.warns && done >= 0 && at < done {
				t.Errorf("「%s」应出现在「分片下载完成」之后:\n%s", caveat, out)
			}
		})
	}
}
