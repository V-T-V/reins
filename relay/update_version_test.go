package main

// 自动版本号不与仓库里已有的版本重名(第五轮第三批连带:时钟生成的名字撞了就静默覆盖)。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pinUpdateClock 把自动版本号用的时钟钉在某一秒(收尾恢复)。
func pinUpdateClock(t *testing.T, sec time.Time) {
	t.Helper()
	saved := updateClock
	updateClock = func() time.Time { return sec }
	t.Cleanup(func() { updateClock = saved })
}

// checkVersion 读回某个版本的二进制:内容与旁车 sha256 都要跟上传时回给调用方的一致。
func checkVersion(t *testing.T, repo *UpdateRepo, version, sha, body string) {
	t.Helper()
	data, err := os.ReadFile(repo.BinPath(version))
	if err != nil {
		t.Fatalf("版本 %s 的二进制读不出来: %v", version, err)
	}
	if string(data) != body {
		t.Fatalf("版本 %s 的内容是 %q,上传的是 %q", version, data, body)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != sha {
		t.Fatalf("版本 %s 回给调用方的 sha256 是 %s,磁盘上文件的是 %s", version, sha, hex.EncodeToString(sum[:]))
	}
	side, err := os.ReadFile(filepath.Join(repo.dir, version+".sha256"))
	if err != nil || strings.TrimSpace(string(side)) != sha {
		t.Fatalf("版本 %s 的 sha256 旁车是 %q (err=%v),应是 %s", version, side, err, sha)
	}
}

// TestUpdateRepoSaveAutoVersionDoesNotReuseAnExistingVersion 同一秒里先后上传两次:两个版本,各自的内容与 sha256 都对得上。
//
// 修前:自动版本号是「v<日期>-<时分秒>」,第二次拿到同一个名字,os.Create 把第一次的二进制截掉重写;
// 两次都回「上传成功」,仓库里只剩后传的那份——先传的那份没了,它回给调用方的 sha256 对不上磁盘上的文件。
func TestUpdateRepoSaveAutoVersionDoesNotReuseAnExistingVersion(t *testing.T) {
	repo, err := NewUpdateRepo(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pinUpdateClock(t, time.Date(2026, 1, 2, 15, 4, 5, 0, time.Local))

	v1, sha1, err := repo.Save("", strings.NewReader("first-build"))
	if err != nil {
		t.Fatal(err)
	}
	v2, sha2, err := repo.Save("", strings.NewReader("second-build"))
	if err != nil {
		t.Fatal(err)
	}
	if v1 == v2 {
		t.Fatalf("同一秒里的两次上传拿到同一个版本号 %q", v1)
	}
	if v1 != "v20260102-150405" || v2 != "v20260102-150405-2" {
		t.Fatalf("自动版本号:第一个应是时间戳 %q、撞名后接序号,实际 %q / %q", "v20260102-150405", v1, v2)
	}
	checkVersion(t, repo, v1, sha1, "first-build")
	checkVersion(t, repo, v2, sha2, "second-build")

	// 列表里两个都在,后传的排前面(带序号的比不带的「新」)
	infos := repo.List()
	got := make([]string, 0, len(infos))
	for _, info := range infos {
		got = append(got, info.Version)
	}
	if fmt.Sprint(got) != fmt.Sprint([]string{v2, v1}) {
		t.Fatalf("列表应是 %v,实际 %v", []string{v2, v1}, got)
	}
}

// TestUpdateRepoSaveAutoVersionConcurrentUploadsGetDistinctVersions 同一秒里并发上传 N 次:N 个版本,文件内容都完整。
//
// 修前:N 个都拿到同一个版本号、同时往同一个文件里写(Windows 上 os.Create 允许共享写),文件是几份内容交错出来的,
// 谁的 sha256 都对不上。
func TestUpdateRepoSaveAutoVersionConcurrentUploadsGetDistinctVersions(t *testing.T) {
	const N = 8
	repo, err := NewUpdateRepo(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pinUpdateClock(t, time.Date(2026, 1, 2, 15, 4, 5, 0, time.Local))

	// 把 N 个上传全部卡在「查完重、还没创建文件」的窗口上再一起放行:创建若不是「不存在才创建」,它们会落到同一个文件
	// (重试的回合不再卡——重试时别的上传早已建好文件)。
	var arrivals sync.WaitGroup
	arrivals.Add(N)
	release := make(chan struct{})
	var hookHits atomic.Int32
	savedHook := beforeCreateBinary
	beforeCreateBinary = func() {
		if hookHits.Add(1) <= N {
			arrivals.Done()
			<-release
		}
	}
	t.Cleanup(func() { beforeCreateBinary = savedHook })

	type saved struct{ version, sha, body string }
	results := make([]saved, N)
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf("build-%d", i)
			v, sha, err := repo.Save("", strings.NewReader(body))
			if err != nil {
				t.Errorf("第 %d 个上传失败: %v", i, err)
				return
			}
			results[i] = saved{version: v, sha: sha, body: body}
		}(i)
	}
	allArrived := make(chan struct{})
	go func() { arrivals.Wait(); close(allArrived) }()
	select {
	case <-allArrived:
	case <-time.After(5 * time.Second):
		// 没到齐也放行:后面的断言会说明谁没做成
	}
	close(release)
	wg.Wait()

	seen := map[string]bool{}
	for i, r := range results {
		if r.version == "" {
			t.Fatalf("第 %d 个上传没有结果", i)
		}
		if seen[r.version] {
			t.Fatalf("第 %d 个上传与别的上传拿到同一个版本号 %q", i, r.version)
		}
		seen[r.version] = true
	}
	if len(seen) != N {
		t.Fatalf("同一秒里并发上传 %d 次应有 %d 个版本,实际 %d 个", N, N, len(seen))
	}
	for _, r := range results {
		checkVersion(t, repo, r.version, r.sha, r.body)
	}
}

// TestUpdateRepoSaveExplicitVersionStillOverwrites 显式版本号同名覆盖是既有行为(「把传坏的那份换掉」),不变。
func TestUpdateRepoSaveExplicitVersionStillOverwrites(t *testing.T) {
	repo, err := NewUpdateRepo(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	v1, sha1, err := repo.Save("v9.9.9", strings.NewReader("old-build"))
	if err != nil {
		t.Fatal(err)
	}
	checkVersion(t, repo, v1, sha1, "old-build")

	v2, sha2, err := repo.Save("v9.9.9", strings.NewReader("fixed-build"))
	if err != nil {
		t.Fatalf("显式版本号同名再传一次不该报错: %v", err)
	}
	if v2 != "v9.9.9" {
		t.Fatalf("显式版本号应原样回显,实际 %q", v2)
	}
	checkVersion(t, repo, v2, sha2, "fixed-build")
	if n := len(repo.List()); n != 1 {
		t.Fatalf("同名覆盖后仓库里应只有一个版本,实际 %d 个", n)
	}
}

// TestUpdateRepoSaveAutoVersionSkipsNamesWithOnlyALeftover 仓库里只剩某个自动版本名的 sha256 旁车 / 另一种扩展名的二进制
// (上次没传完、别的平台传的):自动版本号也跳过它,不往这个名字底下再写一份。
func TestUpdateRepoSaveAutoVersionSkipsNamesWithOnlyALeftover(t *testing.T) {
	for _, leftover := range []string{"v20260102-150405.sha256", "v20260102-150405.agent"} {
		t.Run(leftover, func(t *testing.T) {
			repo, err := NewUpdateRepo(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			pinUpdateClock(t, time.Date(2026, 1, 2, 15, 4, 5, 0, time.Local))
			if err := os.WriteFile(filepath.Join(repo.dir, leftover), []byte("stale"), 0o644); err != nil {
				t.Fatal(err)
			}

			v, _, err := repo.Save("", strings.NewReader("new"))
			if err != nil {
				t.Fatal(err)
			}
			if v == "v20260102-150405" {
				t.Fatalf("自动版本号落在已有文件的名字上: %q", v)
			}
			if data, err := os.ReadFile(filepath.Join(repo.dir, leftover)); err != nil || string(data) != "stale" {
				t.Fatalf("名字底下的原有文件被改了: %q (err=%v)", data, err)
			}
		})
	}
}
