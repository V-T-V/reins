//go:build windows

package main

// 分片传输的远端 PowerShell 脚本在真实 PowerShell 5.1 里执行(仅 Windows;CI 是 Linux,由 sh 版的
// 同名用例覆盖逻辑)。目录名带单引号、方括号、空格和中文:单引号不转义即坏;方括号在 -Path(位置参数)
// 里是通配符,存在的文件也会被判成不存在。
// 相对路径的 workspace 探测靠运行中的 Agent 进程,这里没有:探测落空时退回当前目录,用例据此把当前
// 目录设到分片所在目录来跑相对路径分支(真实 Agent 上的探测见 e2e)。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChunkMergePSRealExecution(t *testing.T) {
	const base = "big data.bin"

	t.Run("绝对路径:第 3 片只有 .part", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := filepath.Join(dir, base)
		full := writeChunkParts(t, dir, base, 3, map[int]bool{2: true})
		out, err := runPS(t, buildMergeCommand(target, 3, ""))
		if err != nil {
			t.Fatalf("合并命令执行失败: %v\n输出: %s", err, out)
		}
		if got := extractSHAFromOutput(out); got != sha256Hex(full) {
			t.Errorf("MERGE_OK 的 SHA256 不符: got %q want %q\n输出: %s", got, sha256Hex(full), out)
		}
		if b, rerr := os.ReadFile(target); rerr != nil || string(b) != string(full) {
			t.Errorf("合并产物不符: err=%v len=%d want=%d", rerr, len(b), len(full))
		}
		for _, left := range []string{target + ".ftpart0000", target + ".ftpart0002.part", target + ".merging"} {
			if _, rerr := os.Stat(left); !os.IsNotExist(rerr) {
				t.Errorf("合并后不该留下 %s: %v", left, rerr)
			}
		}
	})

	t.Run("分片不全:报出缺几片,已有的分片不动", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := filepath.Join(dir, base)
		writeChunkParts(t, dir, base, 3, nil)
		os.Remove(target + ".ftpart0001")
		out, err := runPS(t, buildMergeCommand(target, 3, ""))
		if err == nil || !strings.Contains(out, "MERGE_FAIL parts=2/3 partsdir="+dir) {
			t.Fatalf("应报 MERGE_FAIL parts=2/3 并带目录,实际 err=%v\n输出: %s", err, out)
		}
		if _, rerr := os.Stat(target); !os.IsNotExist(rerr) {
			t.Errorf("分片不全时不该产出目标文件: %v", rerr)
		}
		for _, left := range []string{target + ".ftpart0000", target + ".ftpart0002"} {
			if _, rerr := os.Stat(left); rerr != nil {
				t.Errorf("失败时已有的分片不该被删: %v", rerr)
			}
		}
	})

	t.Run("一片都没有:报出找过的目录", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := filepath.Join(dir, base)
		out, err := runPS(t, buildMergeCommand(target, 3, ""))
		if err == nil || !strings.Contains(out, "MERGE_FAIL partsdir="+dir+" notfound") {
			t.Fatalf("应报 MERGE_FAIL partsdir=… notfound,实际 err=%v\n输出: %s", err, out)
		}
	})

	t.Run("相对路径:探测落空退回当前目录", func(t *testing.T) {
		dir := trickyChunkDir(t)
		full := writeChunkParts(t, dir, base, 3, nil)
		script := "Set-Location -LiteralPath " + psQuote(dir) + "\n" + buildMergeCommand(base, 3, "")
		out, err := runPS(t, script)
		if err != nil {
			t.Fatalf("合并命令执行失败: %v\n输出: %s", err, out)
		}
		if got := extractSHAFromOutput(out); got != sha256Hex(full) {
			t.Errorf("MERGE_OK 的 SHA256 不符: got %q want %q\n输出: %s", got, sha256Hex(full), out)
		}
		if b, rerr := os.ReadFile(filepath.Join(dir, base)); rerr != nil || string(b) != string(full) {
			t.Errorf("合并产物不符: err=%v len=%d want=%d", rerr, len(b), len(full))
		}
	})

	t.Run("相对路径:分片不在当前目录,如实报错", func(t *testing.T) {
		parts := trickyChunkDir(t)
		writeChunkParts(t, parts, base, 3, nil)
		cwd := t.TempDir()
		script := "Set-Location -LiteralPath " + psQuote(cwd) + "\n" + buildMergeCommand(base, 3, "")
		out, err := runPS(t, script)
		if err == nil || !strings.Contains(out, "MERGE_FAIL partsdir="+cwd+" notfound") {
			t.Fatalf("应报 MERGE_FAIL partsdir=<当前目录> notfound,实际 err=%v\n输出: %s", err, out)
		}
		if ents, _ := os.ReadDir(cwd); len(ents) != 0 {
			t.Errorf("失败时当前目录不该被写入: %v", ents)
		}
	})
}

func TestChunkListStatShaPSRealExecution(t *testing.T) {
	const base = "big data.bin"

	t.Run("列分片:名字|字节数|SHA256", func(t *testing.T) {
		dir := trickyChunkDir(t)
		full := writeChunkParts(t, dir, base, 3, map[int]bool{2: true})
		out, err := runPS(t, buildChunkListCommand(filepath.Join(dir, base)))
		if err != nil {
			t.Fatalf("列分片失败: %v\n输出: %s", err, out)
		}
		want := base + ".ftpart0000|4096|" + sha256Hex(full[:4096]) + "\r\n" +
			base + ".ftpart0001|4096|" + sha256Hex(full[4096:8192]) + "\r\n" +
			base + ".ftpart0002.part|4096|" + sha256Hex(full[8192:])
		if strings.TrimSpace(out) != want {
			t.Errorf("列分片输出不符:\n got %q\nwant %q", out, want)
		}
	})

	t.Run("目录不存在:输出为空、退出 0", func(t *testing.T) {
		out, err := runPS(t, buildChunkListCommand(filepath.Join(t.TempDir(), "no [such] dir", base)))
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
		file := filepath.Join(sub, "size [1].bin")
		writeChunkFile(t, file, []byte("12345"))
		for _, c := range []struct{ name, script, want string }{
			{"绝对路径", chunkStatPS(file), "5"},
			{"不存在", chunkStatPS(filepath.Join(dir, "no such [f].bin")), "NOTFOUND"},
			{"是个目录", chunkStatPS(sub), "NOTFILE"},
			{"相对路径(当前目录落空)", chunkStatPS("size [1].bin"), "NOTFOUND"},
			{"相对路径(当前目录是 workspace)", "Set-Location -LiteralPath " + psQuote(dir) + "\n" + chunkStatPS(`sub it's [y]\size [1].bin`), "5"},
		} {
			out, err := runPS(t, c.script)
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
		file := filepath.Join(dir, "hash [2].bin")
		writeChunkFile(t, file, []byte("hello"))
		out, err := runPS(t, chunkShaPS(file))
		if err != nil || strings.TrimSpace(out) != sha256Hex([]byte("hello")) {
			t.Errorf("查哈希应得 %s,实际 %q err=%v", sha256Hex([]byte("hello")), out, err)
		}
		out, err = runPS(t, chunkShaPS(filepath.Join(dir, "no such [f].bin")))
		if err != nil || strings.TrimSpace(out) != "NOTFOUND" {
			t.Errorf("文件不存在应输出 NOTFOUND,实际 %q err=%v", out, err)
		}
	})

	// 对照,说明为什么存在性一律用 -LiteralPath:位置参数(-Path)把方括号当通配符,
	// 存在的文件也返回 False;修前的探测与合并用的都是位置参数。
	t.Run("对照:位置参数的 Test-Path 对存在的文件也返回 False", func(t *testing.T) {
		dir := trickyChunkDir(t)
		file := filepath.Join(dir, base)
		writeChunkFile(t, file, []byte("x"))
		out, err := runPS(t, "Write-Output (Test-Path "+psQuote(file)+")\nWrite-Output (Test-Path -LiteralPath "+psQuote(file)+")")
		if err != nil || strings.TrimSpace(out) != "False\r\nTrue" {
			t.Errorf("对照不成立(环境与实测不同?): %q err=%v", out, err)
		}
	})
}

// 列分片带每片的 SHA256(第五轮第十三批):断点续传按内容认片,详见 sh 版的同名用例。
func TestChunkListPrintsPartHashPSRealExecution(t *testing.T) {
	const base = "big data.bin"
	dir := trickyChunkDir(t)
	full := writeChunkParts(t, dir, base, 2, map[int]bool{1: true}) // 第 2 片只有 .part
	out, err := runPS(t, buildChunkListCommand(filepath.Join(dir, base)))
	if err != nil {
		t.Fatalf("列分片脚本执行失败: %v\n输出: %s", err, out)
	}
	want := base + ".ftpart0000|4096|" + sha256Hex(full[:4096]) + "\n" + base + ".ftpart0001.part|4096|" + sha256Hex(full[4096:])
	if got := strings.TrimSpace(strings.ReplaceAll(out, "\r\n", "\n")); got != want {
		t.Errorf("列分片输出不符:\n got %q\nwant %q", got, want)
	}
}

// 合并脚本先核对、后顶替(第五轮第十三批)。修前先 Move-Item 顶替目标、再删分片、最后才算哈希。
func TestChunkMergeVerifiesBeforeReplacingPSRealExecution(t *testing.T) {
	const base = "big data.bin"

	t.Run("哈希不符:目标不动、分片不删、报 MERGE_FAIL sha", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := filepath.Join(dir, base)
		full := writeChunkParts(t, dir, base, 3, nil)
		bad := append([]byte(nil), full[4096:8192]...)
		bad[0] ^= 0xff // 第 2 片:大小一样、内容不一样
		writeChunkFile(t, target+".ftpart0001", bad)
		writeChunkFile(t, target, []byte("OLD"))

		out, err := runPS(t, buildMergeCommand(target, 3, sha256Hex(full)))
		if err == nil || !strings.Contains(out, "MERGE_FAIL sha") {
			t.Fatalf("应报 MERGE_FAIL sha 并以非零退出,实际 err=%v\n输出: %s", err, out)
		}
		if b, rerr := os.ReadFile(target); rerr != nil || string(b) != "OLD" {
			t.Errorf("哈希不符时目标文件不该被动: err=%v len=%d", rerr, len(b))
		}
		for i := 0; i < 3; i++ {
			if _, rerr := os.Stat(fmt.Sprintf("%s.ftpart%04d", target, i)); rerr != nil {
				t.Errorf("哈希不符时分片不该被删(%d): %v", i, rerr)
			}
		}
		if _, rerr := os.Stat(target + ".merging"); !os.IsNotExist(rerr) {
			t.Errorf("不该留下 .merging: %v", rerr)
		}
	})

	t.Run("哈希相符:顶替目标、清掉分片", func(t *testing.T) {
		dir := trickyChunkDir(t)
		target := filepath.Join(dir, base)
		full := writeChunkParts(t, dir, base, 3, nil)
		writeChunkFile(t, target, []byte("OLD"))
		out, err := runPS(t, buildMergeCommand(target, 3, sha256Hex(full)))
		if err != nil {
			t.Fatalf("合并脚本执行失败: %v\n输出: %s", err, out)
		}
		if got := extractSHAFromOutput(out); got != sha256Hex(full) {
			t.Errorf("MERGE_OK 的 SHA256 不符: got %q want %q\n输出: %s", got, sha256Hex(full), out)
		}
		if b, rerr := os.ReadFile(target); rerr != nil || string(b) != string(full) {
			t.Errorf("合并产物不符: err=%v len=%d want=%d", rerr, len(b), len(full))
		}
		for i := 0; i < 3; i++ {
			if _, rerr := os.Stat(fmt.Sprintf("%s.ftpart%04d", target, i)); !os.IsNotExist(rerr) {
				t.Errorf("合并后不该留下分片(%d): %v", i, rerr)
			}
		}
	})
}
