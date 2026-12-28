package main

// 分片传输的远端 sh 脚本在真实 sh 里执行(`sh <临时文件>`,与 Agent 的 script 执行器是同一种调用;
// Linux 上是 dash,Windows 上是 Git Bash 的 sh)。目录名带单引号、方括号、空格和中文:单引号要按 sh 的
// 规则转义,不加引号的方括号 / 空格会被当通配符 / 拆词。
// 相对路径的 workspace 探测看父进程链上 Agent 的可执行文件(见 workspaceProbeSh),用例进程自己充当
// 「Agent」:在测试程序旁边放一份 config.json(仅 Linux,要用 /proc);探测落空退回当前目录的分支用 cd 来跑。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// trickyChunkDir 目录名带单引号、方括号、空格和中文(PS 与 sh 两份用例共用)。
func trickyChunkDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "it's [x] 目录")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeChunkFile 写文件,失败即致命。
func writeChunkFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
}

// writeChunkParts 在 dir 里造 n 片(每片 4KB,内容按片号可复现),返回拼起来应有的内容。
// partOnly 里的片只有 .part 后缀(Agent 改名没完成的临时文件)。
func writeChunkParts(t *testing.T, dir, base string, n int, partOnly map[int]bool) []byte {
	t.Helper()
	var full []byte
	for i := 0; i < n; i++ {
		chunk := make([]byte, 4096)
		for j := range chunk {
			chunk[j] = byte(i*7 + j%251)
		}
		full = append(full, chunk...)
		name := filepath.Join(dir, base+fmt.Sprintf(".ftpart%04d", i))
		if partOnly[i] {
			name += ".part"
		}
		writeChunkFile(t, name, chunk)
	}
	return full
}

// firstLineWith 输出里第一行以 prefix 开头的行(去掉首尾空白);没有返回空串。
func firstLineWith(out, prefix string) string {
	for _, line := range splitLines(out) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

func TestChunkMergeShRealExecution(t *testing.T) {
	const base = "big data.bin"

	t.Run("绝对路径:第 3 片只有 .part", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := shellPath(filepath.Join(dir, base))
		full := writeChunkParts(t, dir, base, 3, map[int]bool{2: true})
		out, err := runShell(t, buildMergeCommandSh(target, 3, ""))
		if err != nil {
			t.Fatalf("合并脚本执行失败: %v\n输出: %s\n脚本:\n%s", err, out, buildMergeCommandSh(target, 3, ""))
		}
		if got := extractSHAFromOutput(out); got != sha256Hex(full) {
			t.Errorf("MERGE_OK 的 SHA256 不符: got %q want %q\n输出: %s", got, sha256Hex(full), out)
		}
		if b, rerr := os.ReadFile(filepath.Join(dir, base)); rerr != nil || string(b) != string(full) {
			t.Errorf("合并产物不符: err=%v len=%d want=%d", rerr, len(b), len(full))
		}
		for _, left := range []string{base + ".ftpart0000", base + ".ftpart0002.part", base + ".merging"} {
			if _, rerr := os.Stat(filepath.Join(dir, left)); !os.IsNotExist(rerr) {
				t.Errorf("合并后不该留下 %s: %v", left, rerr)
			}
		}
	})

	t.Run("分片不全:报出缺几片,已有的分片不动", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := shellPath(filepath.Join(dir, base))
		writeChunkParts(t, dir, base, 3, nil)
		os.Remove(filepath.Join(dir, base+".ftpart0001"))
		out, err := runShell(t, buildMergeCommandSh(target, 3, ""))
		if err == nil || !strings.Contains(out, "MERGE_FAIL parts=2/3 partsdir="+target[:strings.LastIndex(target, "/")]) {
			t.Fatalf("应报 MERGE_FAIL parts=2/3 并带目录,实际 err=%v\n输出: %s", err, out)
		}
		if _, rerr := os.Stat(filepath.Join(dir, base)); !os.IsNotExist(rerr) {
			t.Errorf("分片不全时不该产出目标文件: %v", rerr)
		}
		for _, left := range []string{base + ".ftpart0000", base + ".ftpart0002"} {
			if _, rerr := os.Stat(filepath.Join(dir, left)); rerr != nil {
				t.Errorf("失败时已有的分片不该被删: %v", rerr)
			}
		}
	})

	t.Run("一片都没有:报出找过的目录", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := shellPath(filepath.Join(dir, base))
		out, err := runShell(t, buildMergeCommandSh(target, 3, ""))
		if err == nil || !strings.Contains(out, "MERGE_FAIL partsdir="+target[:strings.LastIndex(target, "/")]+" notfound") {
			t.Fatalf("应报 MERGE_FAIL partsdir=… notfound,实际 err=%v\n输出: %s", err, out)
		}
	})

	t.Run("相对路径:探测落空退回当前目录", func(t *testing.T) {
		dir := trickyChunkDir(t)
		full := writeChunkParts(t, dir, base, 3, nil)
		out, err := runShell(t, "cd "+shQuote(shellPath(dir))+" || exit 1\n"+buildMergeCommandSh(base, 3, ""))
		if err != nil {
			t.Fatalf("合并脚本执行失败: %v\n输出: %s", err, out)
		}
		if got := extractSHAFromOutput(out); got != sha256Hex(full) {
			t.Errorf("MERGE_OK 的 SHA256 不符: got %q want %q\n输出: %s", got, sha256Hex(full), out)
		}
		if b, rerr := os.ReadFile(filepath.Join(dir, base)); rerr != nil || string(b) != string(full) {
			t.Errorf("合并产物不符: err=%v len=%d want=%d", rerr, len(b), len(full))
		}
	})

	t.Run("相对路径:分片不在当前目录,如实报错", func(t *testing.T) {
		writeChunkParts(t, trickyChunkDir(t), base, 3, nil)
		cwd := t.TempDir()
		out, err := runShell(t, "cd "+shQuote(shellPath(cwd))+" || exit 1\n"+buildMergeCommandSh(base, 3, ""))
		// Git Bash 里 $PWD 是 /c/… 形态,与 Go 给的 C:\… 不同:只认形状,目录非空
		line := firstLineWith(out, "MERGE_FAIL")
		if err == nil || !strings.HasPrefix(line, "MERGE_FAIL partsdir=") || !strings.HasSuffix(line, " notfound") ||
			strings.HasPrefix(line, "MERGE_FAIL partsdir= notfound") {
			t.Fatalf("应报 MERGE_FAIL partsdir=<当前目录> notfound,实际 err=%v\n输出: %s", err, out)
		}
		if ents, _ := os.ReadDir(cwd); len(ents) != 0 {
			t.Errorf("失败时当前目录不该被写入: %v", ents)
		}
	})
}

func TestChunkListStatShaShRealExecution(t *testing.T) {
	const base = "big data.bin"

	t.Run("列分片:名字|字节数|SHA256", func(t *testing.T) {
		dir := trickyChunkDir(t)
		full := writeChunkParts(t, dir, base, 3, map[int]bool{2: true})
		out, err := runShell(t, buildChunkListCommandSh(shellPath(filepath.Join(dir, base))))
		if err != nil {
			t.Fatalf("列分片失败: %v\n输出: %s", err, out)
		}
		want := base + ".ftpart0000|4096|" + sha256Hex(full[:4096]) + "\n" +
			base + ".ftpart0001|4096|" + sha256Hex(full[4096:8192]) + "\n" +
			base + ".ftpart0002.part|4096|" + sha256Hex(full[8192:])
		if got := strings.Join(splitLines(out), "\n"); got != want {
			t.Errorf("列分片输出不符:\n got %q\nwant %q", got, want)
		}
	})

	t.Run("目录不存在:输出为空、退出 0", func(t *testing.T) {
		out, err := runShell(t, buildChunkListCommandSh(shellPath(filepath.Join(t.TempDir(), "no [such] dir", base))))
		if err != nil || strings.TrimSpace(out) != "" {
			t.Errorf("目录不存在应输出为空,实际 err=%v out=%q", err, out)
		}
	})

	t.Run("查大小:存在 / 不存在 / 是目录 / 相对路径", func(t *testing.T) {
		dir := trickyChunkDir(t)
		sub := filepath.Join(dir, "sub it's [y]")
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatal(err)
		}
		file := shellPath(filepath.Join(sub, "size [1].bin"))
		writeChunkFile(t, file, []byte("12345"))
		cd := "cd " + shQuote(shellPath(dir)) + " || exit 1\n"
		for _, c := range []struct{ name, script, want string }{
			{"绝对路径", chunkStatSh(file), "5"},
			{"不存在", chunkStatSh(shellPath(filepath.Join(dir, "no such [f].bin"))), "NOTFOUND"},
			{"是个目录", chunkStatSh(shellPath(sub)), "NOTFILE"},
			{"相对路径(当前目录不是 workspace)", chunkStatSh("size [1].bin"), "NOTFOUND"},
			{"相对路径(当前目录是 workspace)", cd + chunkStatSh(filepath.Join("sub it's [y]", "size [1].bin")), "5"},
		} {
			out, err := runShell(t, c.script)
			if err != nil {
				t.Errorf("%s: 执行失败: %v\n输出: %s", c.name, err, out)
				continue
			}
			if got := strings.TrimSpace(out); got != c.want {
				t.Errorf("%s: 应输出 %s,实际 %q", c.name, c.want, got)
			}
		}
	})

	t.Run("查哈希", func(t *testing.T) {
		dir := trickyChunkDir(t)
		file := shellPath(filepath.Join(dir, "hash [2].bin"))
		writeChunkFile(t, file, []byte("hello"))
		out, err := runShell(t, chunkShaSh(file))
		if err != nil || strings.TrimSpace(out) != sha256Hex([]byte("hello")) {
			t.Errorf("查哈希应得 %s,实际 %q err=%v", sha256Hex([]byte("hello")), out, err)
		}
		out, err = runShell(t, chunkShaSh(shellPath(filepath.Join(dir, "no such [f].bin"))))
		if err != nil || strings.TrimSpace(out) != "NOTFOUND" {
			t.Errorf("文件不存在应输出 NOTFOUND,实际 %q err=%v", out, err)
		}
	})
}

// 目标机上算 SHA256 的工具不一定是 sha256sum(macOS 默认只有 shasum):三种工具各真跑一遍,
// 一个都没有时查哈希任务失败并带原因、合并报 MERGE_FAIL 且不动分片。
func TestChunkShaToolFallbacksShRealExecution(t *testing.T) {
	dir := trickyChunkDir(t)
	file := shellPath(filepath.Join(dir, "hash tool.bin"))
	writeChunkFile(t, file, []byte("hello"))
	want := sha256Hex([]byte("hello"))
	for _, tool := range []string{"sha256sum", "shasum", "openssl"} {
		out, err := runShell(t, "command -v "+tool+" >/dev/null 2>&1 || { echo MISSING; exit 0; }\nsha_tool="+tool+"\n"+chunkShaSh(file))
		switch {
		case strings.TrimSpace(out) == "MISSING":
			t.Logf("本机没有 %s,这个分支没跑到", tool)
		case err != nil || strings.TrimSpace(out) != want:
			t.Errorf("%s: 查哈希应得 %s,实际 %q err=%v", tool, want, out, err)
		}
	}

	parts := trickyChunkDir(t)
	target := shellPath(filepath.Join(parts, "merged.bin"))
	full := writeChunkParts(t, parts, "merged.bin", 2, nil)
	out, err := runShell(t, "command -v shasum >/dev/null 2>&1 || { echo MISSING; exit 0; }\nsha_tool=shasum\n"+buildMergeCommandSh(target, 2, ""))
	if strings.TrimSpace(out) != "MISSING" && (err != nil || extractSHAFromOutput(out) != sha256Hex(full)) {
		t.Errorf("shasum 算合并后的哈希:实际 err=%v\n输出: %s", err, out)
	}

	out, err = runShell(t, "sha_tool=none\n"+chunkShaSh(file))
	if err == nil || !strings.Contains(out, "no sha256 tool") {
		t.Errorf("一个工具都没有:查哈希应失败并说明,实际 err=%v\n输出: %s", err, out)
	}
	parts2 := trickyChunkDir(t)
	target2 := shellPath(filepath.Join(parts2, "merged.bin"))
	writeChunkParts(t, parts2, "merged.bin", 2, nil)
	out, err = runShell(t, "sha_tool=none\n"+buildMergeCommandSh(target2, 2, ""))
	if err == nil || !strings.Contains(out, "MERGE_FAIL no sha256 tool") {
		t.Errorf("一个工具都没有:合并应报 MERGE_FAIL no sha256 tool,实际 err=%v\n输出: %s", err, out)
	}
	if _, rerr := os.Stat(filepath.Join(parts2, "merged.bin")); !os.IsNotExist(rerr) {
		t.Errorf("不该产出目标文件: %v", rerr)
	}
	for _, left := range []string{"merged.bin.ftpart0000", "merged.bin.ftpart0001"} {
		if _, rerr := os.Stat(filepath.Join(parts2, left)); rerr != nil {
			t.Errorf("失败时分片不该被动: %v", rerr)
		}
	}
}

// 相对路径的 workspace 探测:沿父进程链找到「Agent」(这里就是测试程序),读它旁边 config.json 的
// workspace,取第一个含探测文件的目录;当前目录与它无关。
func TestChunkWorkspaceProbeShFollowsParentChain(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("看父进程链的可执行文件要用 /proc,仅 Linux")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("取不到测试程序路径: %v", err)
	}
	ws := filepath.Join(t.TempDir(), "the workspace")
	other := filepath.Join(t.TempDir(), "another workspace")
	for _, d := range []string{filepath.Join(ws, "sub"), other} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// another workspace 里放一个同名但不相干的文件:探测的是指定路径,不是目录存在就算
	writeChunkFile(t, filepath.Join(other, "unrelated.txt"), []byte("x"))
	writeChunkFile(t, filepath.Join(ws, "sub", "big.bin.ftpart0000"), []byte("x"))
	writeChunkFile(t, filepath.Join(ws, "whole.bin"), []byte("y"))

	cfg := filepath.Join(filepath.Dir(exe), "config.json")
	if _, err := os.Stat(cfg); err == nil {
		t.Skip("测试程序旁边已经有 config.json,不去动它")
	}
	raw, err := json.Marshal(map[string]string{"workspace": ws})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, append(raw, '\n'), 0644); err != nil {
		t.Skipf("测试程序旁边写不了 config.json(%v),跳过", err)
	}
	t.Cleanup(func() { os.Remove(cfg) })

	// 探测的是分片(列分片 / 合并)或目标文件本身(查大小 / 查哈希——整文件上传的文件旁边没有分片)
	for _, c := range []struct{ probe, want string }{
		{"sub/big.bin.ftpart0000", ws},
		{"whole.bin", ws},
		{"nope.bin", ""}, // 都不含:退回当前目录
	} {
		want := c.want
		if want == "" {
			want = other // 都不含:退回当前目录
		}
		script := "cd " + shQuote(other) + " || exit 1\n" + workspaceProbeSh(c.probe) +
			"\n[ \"$ws\" = " + shQuote(want) + " ] && echo PROBE_OK || echo \"ws=$ws\"\n"
		t.Run("探测 "+c.probe, func(t *testing.T) {
			out, err := runShell(t, script)
			if err != nil || !strings.Contains(out, "PROBE_OK") {
				t.Errorf("workspace 应为 %s,实际 err=%v\n输出: %s", want, err, out)
			}
		})
	}

	// 隔着一层包装 shell:内层 sh 的父进程是外层 sh(可执行文件旁边没有 config.json),要再往上一层
	t.Run("隔着一层包装 shell", func(t *testing.T) {
		script := "cd / || exit 1\nsh -c " + shQuote(workspaceProbeSh("whole.bin")+"\n[ \"$ws\" = "+shQuote(ws)+" ] && echo PROBE_OK || echo \"ws=$ws\"\n")
		out, err := runShell(t, script)
		if err != nil || !strings.Contains(out, "PROBE_OK") {
			t.Errorf("workspace 应为 %s,实际 err=%v\n输出: %s", ws, err, out)
		}
	})
}

// 列分片带每片的 SHA256(第五轮第十三批):断点续传按内容认片——只看大小时,上一版文件留下的同大小分片
// 会被跳过,合并出来一定对不上。
func TestChunkListPrintsPartHashShRealExecution(t *testing.T) {
	const base = "big data.bin"
	dir := trickyChunkDir(t)
	full := writeChunkParts(t, dir, base, 2, map[int]bool{1: true}) // 第 2 片只有 .part
	out, err := runShell(t, buildChunkListCommandSh(shellPath(filepath.Join(dir, base))))
	if err != nil {
		t.Fatalf("列分片脚本执行失败: %v\n输出: %s", err, out)
	}
	want := base + ".ftpart0000|4096|" + sha256Hex(full[:4096]) + "\n" + base + ".ftpart0001.part|4096|" + sha256Hex(full[4096:])
	if strings.TrimSpace(out) != want {
		t.Errorf("列分片输出不符:\n got %q\nwant %q", out, want)
	}
}

// 合并脚本先核对、后顶替(第五轮第十三批)。修前先 mv 顶替目标、再删分片、最后才算哈希:分片里有坏片时,
// 目标位置换成了一拼接错的文件、分片也没了,CLI 比对不上也只能干看着。
func TestChunkMergeVerifiesBeforeReplacingShRealExecution(t *testing.T) {
	const base = "big data.bin"

	t.Run("哈希不符:目标不动、分片不删、报 MERGE_FAIL sha", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := shellPath(filepath.Join(dir, base))
		full := writeChunkParts(t, dir, base, 3, nil)
		bad := append([]byte(nil), full[4096:8192]...)
		bad[0] ^= 0xff // 第 2 片:大小一样、内容不一样
		writeChunkFile(t, filepath.Join(dir, base+".ftpart0001"), bad)
		writeChunkFile(t, filepath.Join(dir, base), []byte("OLD"))

		out, err := runShell(t, buildMergeCommandSh(target, 3, sha256Hex(full)))
		if err == nil || !strings.Contains(out, "MERGE_FAIL sha") {
			t.Fatalf("应报 MERGE_FAIL sha 并以非零退出,实际 err=%v\n输出: %s", err, out)
		}
		if b, rerr := os.ReadFile(filepath.Join(dir, base)); rerr != nil || string(b) != "OLD" {
			t.Errorf("哈希不符时目标文件不该被动: err=%v len=%d", rerr, len(b))
		}
		for i := 0; i < 3; i++ {
			if _, rerr := os.Stat(filepath.Join(dir, fmt.Sprintf("%s.ftpart%04d", base, i))); rerr != nil {
				t.Errorf("哈希不符时分片不该被删(%d): %v", i, rerr)
			}
		}
		if _, rerr := os.Stat(filepath.Join(dir, base+".merging")); !os.IsNotExist(rerr) {
			t.Errorf("不该留下 .merging: %v", rerr)
		}
	})

	t.Run("哈希相符:顶替目标、清掉分片", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := shellPath(filepath.Join(dir, base))
		full := writeChunkParts(t, dir, base, 3, nil)
		writeChunkFile(t, filepath.Join(dir, base), []byte("OLD"))
		out, err := runShell(t, buildMergeCommandSh(target, 3, sha256Hex(full)))
		if err != nil {
			t.Fatalf("合并脚本执行失败: %v\n输出: %s", err, out)
		}
		if got := extractSHAFromOutput(out); got != sha256Hex(full) {
			t.Errorf("MERGE_OK 的 SHA256 不符: got %q want %q\n输出: %s", got, sha256Hex(full), out)
		}
		if b, rerr := os.ReadFile(filepath.Join(dir, base)); rerr != nil || string(b) != string(full) {
			t.Errorf("合并产物不符: err=%v len=%d want=%d", rerr, len(b), len(full))
		}
		for i := 0; i < 3; i++ {
			if _, rerr := os.Stat(filepath.Join(dir, fmt.Sprintf("%s.ftpart%04d", base, i))); !os.IsNotExist(rerr) {
				t.Errorf("合并后不该留下分片(%d): %v", i, rerr)
			}
		}
	})

	t.Run("不给预期哈希:只合并不核对(照旧)", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := shellPath(filepath.Join(dir, base))
		full := writeChunkParts(t, dir, base, 3, nil)
		out, err := runShell(t, buildMergeCommandSh(target, 3, ""))
		if err != nil || extractSHAFromOutput(out) != sha256Hex(full) {
			t.Errorf("不给预期哈希应照旧合并: err=%v\n输出: %s", err, out)
		}
	})
}
