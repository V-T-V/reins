//go:build !windows

package executors

import "testing"

// 系统目录条目(/bin /sbin /etc /usr /root /boot)只在路径边界上匹配。此前对所有条目都用子串匹配:
// 路径里只要有一段以这些名字开头就拒——~/bin、/srv/data/bin、/opt/etc-tools、/home/root-work 整棵子树都传不了
// 文件(真实 Linux Agent 的端到端里撞到:工作目录放在一个名为 bin 的目录下,一个文件都推不上去)。
func TestFilePolicySystemDirsMatchOnPathBoundary(t *testing.T) {
	p := DefaultFilePolicy()
	p.AllowedRoots = []string{"/home", "/srv", "/opt", "/var"}
	for _, path := range []string{
		"/home/alice/bin/tool.sh", "/srv/data/bin/x.so", "/home/alice/usr-local/x",
		"/opt/etc-tools/cfg.ini", "/home/root-work/x", "/var/www/boot-imgs/vmlinuz", "/home/alice/sbin-tools/ip",
	} {
		if err := p.Check(path); err != nil {
			t.Errorf("%s 不在系统目录下,应放行,实际: %v", path, err)
		}
	}
	for _, path := range []string{"/bin", "/bin/sh", "/sbin/ip", "/etc/passwd", "/usr/lib/x.so", "/boot/vmlinuz", "/root/.bashrc"} {
		if err := p.Check(path); err == nil {
			t.Errorf("%s 在系统目录下,应拒绝", path)
		}
	}
	// 片段类条目(敏感文件)仍然是子串匹配
	for _, path := range []string{"/home/alice/.ssh/config", "/home/alice/backup-id_rsa-old", "/home/alice/.aws/credentials"} {
		if err := p.Check(path); err == nil {
			t.Errorf("%s 是敏感文件,应拒绝", path)
		}
	}
}
