package main

// sync pull 的路径拼接是跨平台的:CLI 与 Agent 可以不在同一种系统上。

import "testing"

// 远端路径按远端的分隔符拼:在 Windows 上跑 CLI、从 Linux Agent pull 时,
// 用 filepath.Join 会把 /var/log/sub/b.log 变成 \var\log\sub\b.log。
func TestRemoteJoinUsesTheRemoteSeparator(t *testing.T) {
	cases := []struct{ dir, rel, sep, want string }{
		{"/var/log/", "sub/b.log", "/", "/var/log/sub/b.log"},
		{`C:\logs`, "sub/b.log", `\`, `C:\logs\sub\b.log`},
		{`C:\logs\`, "a.log", `\`, `C:\logs\a.log`},
		{"/srv/x", "a.log", "/", "/srv/x/a.log"},
	}
	for _, c := range cases {
		if got := remoteJoin(c.dir, c.rel, c.sep); got != c.want {
			t.Errorf("remoteJoin(%q, %q, %q) = %q,应为 %q", c.dir, c.rel, c.sep, got, c.want)
		}
	}
}

// 只有 Windows Agent 用反斜杠;平台查不到时才看列目录的输出。
func TestRemotePathSep(t *testing.T) {
	cases := []struct {
		osName, listing, want string
	}{
		{"linux/amd64", `sub\b`, "/"},
		{"darwin/arm64", "a.txt", "/"},
		{"windows/amd64", "a.txt", `\`},
		{"", `sub\b`, `\`},
		{"", "a.txt", "/"},
	}
	for _, c := range cases {
		if got := remotePathSep(c.osName, c.listing); got != c.want {
			t.Errorf("remotePathSep(%q, %q) = %q,应为 %q", c.osName, c.listing, got, c.want)
		}
	}
}
