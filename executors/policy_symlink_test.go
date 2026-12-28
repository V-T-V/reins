package executors

// 路径策略对「目标还不存在」的写路径:上级目录里的符号链接 / junction 也必须解析。

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// newJunctionCase 布置:root(允许根)里一个指向 root 外目录的符号链接。
func newLinkCase(t *testing.T) (root, outside, link string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("本机无法创建符号链接(需要开发者模式或提权),跳过: %v", err)
		}
		t.Fatal(err)
	}
	return root, outside, link
}

// TestCheckResolvesSymlinkParentForNewFile 实证(修前红):目标文件还不存在时,整条路径
// EvalSymlinks 失败,旧实现退回纯文本白名单——上级目录是指向允许根之外的符号链接 /
// junction 时,写进去的文件落到了根外。
func TestCheckResolvesSymlinkParentForNewFile(t *testing.T) {
	root, outside, link := newLinkCase(t)
	p := FilePolicy{AllowedRoots: []string{root}}

	// 已存在的文件经链接目录访问:旧实现已拒绝(回归)
	existing := filepath.Join(link, "exists.txt")
	if err := os.WriteFile(existing, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := p.Check(existing); err == nil {
		t.Error("经符号链接访问已存在的文件应被拒绝")
	}

	// 目标文件不存在(上传 / 新建的常态):旧实现放行
	target := filepath.Join(link, "new.txt")
	if err := p.Check(target); err == nil {
		t.Errorf("新文件 %s 经符号链接落到允许根之外(%s),应被拒绝", target, outside)
	} else if err := p.Check(filepath.Join(link, "deeper", "new.txt")); err == nil {
		t.Error("链接目录下更深的路径同样应被拒绝")
	}

	// 对照:允许根里普通目录下的新文件照常放行
	for _, ok := range []string{
		filepath.Join(root, "top-new.txt"),
		filepath.Join(root, "sub", "new.txt"),
		filepath.Join(root, "sub", "not", "yet", "new.txt"),
	} {
		if err := p.Check(ok); err != nil {
			t.Errorf("%s 应放行: %v", ok, err)
		}
	}
}

// TestCheckDenylistSeesRealPath:链接目录的名字不含黑名单字样,真实路径才命中——黑名单必须
// 对解析后的真实路径查,不能只看文本。
func TestCheckDenylistSeesRealPath(t *testing.T) {
	root, outside, link := newLinkCase(t)
	secret := filepath.Join(outside, "id_rsa_dir")
	if err := os.MkdirAll(secret, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(link, "innocent")); err != nil {
		t.Fatal(err)
	}
	// outside 也在允许根里:只有黑名单能拦下它
	p := FilePolicy{AllowedRoots: []string{root, outside}, DeniedPaths: []string{"id_rsa_dir"}}
	if err := p.Check(filepath.Join(link, "innocent", "new.txt")); err == nil {
		t.Error("真实路径命中黑名单的新文件应被拒绝")
	}
}

// TestCheckDeepNewPathUnderRootAllowed:允许根内层层不存在的新路径照常放行(解析到已存在的
// 最近一级上级目录后再接回余下部分;写到时才由 open 决定成败)。
func TestCheckDeepNewPathUnderRootAllowed(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0755); err != nil {
		t.Fatal(err)
	}
	p := FilePolicy{AllowedRoots: []string{root}}
	for _, rel := range []string{
		filepath.Join("a", "new.txt"),
		filepath.Join("a", "b", "new.txt"),
		filepath.Join("x", "y", "z", "w", "new.txt"),
	} {
		if err := p.Check(filepath.Join(root, rel)); err != nil {
			t.Errorf("%s 应放行: %v", rel, err)
		}
	}
}
