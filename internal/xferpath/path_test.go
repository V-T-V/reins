package xferpath

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 同一个文件的几种写法归到同一个键;Canonical 保留磁盘上的大小写(不转小写)。
// 目录联接、悬空的链接、目标自己是符号链接这些边角由 agent 的用例守着——那边走的是真的引擎。
func TestEverySpellingOfOneFileHasOneKey(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "data", "deep", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "data", "deep", "same.bin")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	spelled := map[string]string{
		"绕一层 ..": filepath.Join(dir, "data") + sep + "deep" + sep + "x" + sep + ".." + sep + "same.bin",
	}
	if err := os.Symlink(filepath.Join(dir, "data"), filepath.Join(dir, "link")); err == nil {
		spelled["经由符号链接"] = filepath.Join(dir, "link") + sep + "deep" + sep + "same.bin"
	} else {
		t.Logf("这台机器上建不了符号链接(%v),经由符号链接的写法跳过", err)
	}
	if runtime.GOOS == "windows" {
		spelled["全部大写"] = strings.ToUpper(file)
		spelled["正斜杠"] = filepath.ToSlash(file)
		spelled["长路径前缀"] = `\\?\` + file
	}
	want := Key(file)
	for name, p := range spelled {
		if got := Key(p); got != want {
			t.Errorf("%s 是同一个文件的另一种写法,键应相同: %q ≠ %q", name, got, want)
		}
	}
	if runtime.GOOS == "windows" {
		if got := Canonical(strings.ToUpper(file)); !strings.HasSuffix(got, "same.bin") {
			t.Errorf("Canonical 应保留磁盘上的大小写,实际: %q", got)
		}
	}
}

// 目标还不存在:解析它所在的目录,目录里的名字照抄——经由链接的写法和大写的写法归到同一个键。
func TestANotYetExistingTargetIsPlacedByItsDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "data", "deep"), 0o700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "data", "deep", "new.bin")
	sep := string(filepath.Separator)
	spelled := map[string]string{
		"绕一层 ..": filepath.Join(dir, "data") + sep + "deep" + sep + ".." + sep + "deep" + sep + "new.bin",
	}
	if err := os.Symlink(filepath.Join(dir, "data"), filepath.Join(dir, "link")); err == nil {
		spelled["经由符号链接"] = filepath.Join(dir, "link") + sep + "deep" + sep + "new.bin"
	} else {
		t.Logf("这台机器上建不了符号链接(%v),经由符号链接的写法跳过", err)
	}
	if runtime.GOOS == "windows" {
		spelled["全部大写"] = strings.ToUpper(missing)
	}
	want := Key(missing)
	for name, p := range spelled {
		if got := Key(p); got != want {
			t.Errorf("%s 是同一个位置的另一种写法,键应相同: %q ≠ %q", name, got, want)
		}
	}
	if want == "" {
		t.Fatal("键不该是空的")
	}
}
