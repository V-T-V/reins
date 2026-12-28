package main

// 健康自检的回滚(RollbackUpdate)与自更新备份文件(.bak)的用例。
// 回滚挪的是「当前可执行文件」——测试把它换成一个临时目录里的假文件。

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// useFakeExe 把「当前可执行文件」指到一个临时目录里的假文件,旁边放着上一版(.bak)与更新待确认标记。
func useFakeExe(t *testing.T) (exe, bak, marker string) {
	t.Helper()
	dir := t.TempDir()
	exe = filepath.Join(dir, "reins-agent.exe")
	bak = exe + ".bak"
	marker = filepath.Join(dir, ".update-pending")
	for path, content := range map[string]string{exe: "NEW-BINARY", bak: "OLD-BINARY", marker: "v9.9.9"} {
		if err := os.WriteFile(path, []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
	oldExe, oldMarker, oldRename := currentExePath, updateMarkerPath, renameFile
	currentExePath = func() (string, error) { return exe, nil }
	updateMarkerPath = func() string { return marker }
	renameFile = os.Rename
	t.Cleanup(func() { currentExePath, updateMarkerPath, renameFile = oldExe, oldMarker, oldRename })
	return exe, bak, marker
}

func TestRollbackUpdateRestoresThePreviousBinary(t *testing.T) {
	exe, _, marker := useFakeExe(t)

	if err := RollbackUpdate(); err != nil {
		t.Fatalf("回滚应成功: %v", err)
	}
	if got := mustRead(t, exe); got != "OLD-BINARY" {
		t.Errorf("正位上应是上一版,实际: %s", got)
	}
	if got := mustRead(t, exe+".bad"); got != "NEW-BINARY" {
		t.Errorf("换下来的新版本应留作 .bad: %s", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("回滚后应删掉更新待确认标记(否则下次启动还会回滚一次;err=%v)", err)
	}
}

// 没有上一版可回去时不许动正位上的文件。
func TestRollbackUpdateRefusesWithoutABak(t *testing.T) {
	exe, bak, marker := useFakeExe(t)
	if err := os.Remove(bak); err != nil {
		t.Fatal(err)
	}

	if err := RollbackUpdate(); err == nil {
		t.Fatal("没有 .bak 却报回滚成功")
	}
	if got := mustRead(t, exe); got != "NEW-BINARY" {
		t.Errorf("没有 .bak 时正位上的文件不该被动: %s", got)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("标记不该被删: %v", err)
	}
}

// .bak 换不进正位(比如被安全软件拦了):上一步已经把现役的二进制挪成 .bad 了,必须还回去。
func TestRollbackUpdatePutsTheBinaryBackWhenItCannotSwapIn(t *testing.T) {
	exe, bak, _ := useFakeExe(t)

	realRename := renameFile
	renameFile = func(from, to string) error {
		if filepath.Clean(to) == filepath.Clean(exe) && filepath.Clean(from) == filepath.Clean(bak) {
			return errors.New("rename 被拒(模拟安全软件拦截)")
		}
		return realRename(from, to)
	}

	if err := RollbackUpdate(); err == nil {
		t.Fatal(".bak 换不进正位却报回滚成功")
	}
	if got := mustRead(t, exe); got != "NEW-BINARY" {
		t.Errorf("回滚失败后正位上应是原来的二进制,实际: %q", got)
	}
	if _, err := os.Stat(exe + ".bad"); !os.IsNotExist(err) {
		t.Errorf(".bad 应当已经还回正位(还留着: err=%v)", err)
	}
	if got := mustRead(t, bak); got != "OLD-BINARY" {
		t.Errorf(".bak 不该被动: %s", got)
	}
}

// 改名回去也被拒(同一次拦截把「.bad → 正位」也挡了):按字节把原来的二进制拷回正位——正位上必须有一个 exe。
func TestRollbackUpdateCopiesTheBinaryBackWhenRenameIsRefused(t *testing.T) {
	exe, _, _ := useFakeExe(t)

	realRename := renameFile
	renameFile = func(from, to string) error {
		if filepath.Clean(to) == filepath.Clean(exe) {
			return errors.New("rename 被拒(模拟安全软件拦截)")
		}
		return realRename(from, to)
	}

	if err := RollbackUpdate(); err == nil {
		t.Fatal(".bak 换不进正位却报回滚成功")
	}
	if got := mustRead(t, exe); got != "NEW-BINARY" {
		t.Errorf("改名被拒时应按字节把原来的二进制拷回正位,实际: %q", got)
	}
}

// 自更新的备份走原子写:要么是完整的一份,要么还是原来的;不留临时文件。
func TestBackupCopyIsAllOrNothing(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "running.exe")
	bak := filepath.Join(dir, "running.exe.bak")
	if err := os.WriteFile(src, []byte("CURRENT-BINARY"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bak, []byte("PREVIOUS-BINARY"), 0755); err != nil {
		t.Fatal(err)
	}

	// 临时文件写不出来(这里让 .tmp 是个目录):报错,旧的备份原样留着,正位之外的文件不多不少
	if err := os.Mkdir(bak+".tmp", 0755); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, bak); err == nil {
		t.Fatal("临时文件写不出来应报错")
	}
	if got := mustRead(t, bak); got != "PREVIOUS-BINARY" {
		t.Errorf("写失败时不该动旧的备份,实际: %s", got)
	}
	if err := os.Remove(bak + ".tmp"); err != nil {
		t.Fatal(err)
	}

	if err := copyFile(src, bak); err != nil {
		t.Fatalf("备份应成功: %v", err)
	}
	if got := mustRead(t, bak); got != "CURRENT-BINARY" {
		t.Errorf("备份内容不对: %s", got)
	}
	if _, err := os.Stat(bak + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("成功后不该留临时文件(err=%v)", err)
	}
	if got := mustRead(t, src); got != "CURRENT-BINARY" {
		t.Errorf("现役文件不该被动: %s", got)
	}
}
