package main

// net / find / config 的 sh 方言在真实的 sh 里执行(调用方式与 Agent 的 script 执行器一致:
// 写临时文件、`sh <文件>`——Linux 上那是 dash)。路径里的单引号、方括号、空格、非 ASCII;
// 要查的东西不存在时失败;搜索模式不合法时失败;连通性检测分 IPv4 / IPv6。
// Windows 门禁里 sh 是 Git Bash(ping / ss 不是 Linux 的那两个,对应的几条跳过),Linux 门禁的 WSL 上全跑。

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func writeFileSh(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// quotingTreeSh 建一棵名字不好念的目录,路径按 sh 的写法给(Windows 上正斜杠)。
func quotingTreeSh(t *testing.T) (dir, file, same, other, missingDir, missingFile string) {
	t.Helper()
	root := t.TempDir()
	rawDir := filepath.Join(root, "it's [x] 目录")
	if err := os.MkdirAll(rawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const content = "first line\nit's an ERROR here\nlast line\n"
	rawFile := filepath.Join(rawDir, "a.log")
	rawSame := filepath.Join(rawDir, "same.log")
	rawOther := filepath.Join(rawDir, "b.txt")
	writeFileSh(t, rawFile, content)
	writeFileSh(t, rawSame, content)
	writeFileSh(t, rawOther, "plain text\n")
	return shellPath(rawDir), shellPath(rawFile), shellPath(rawSame), shellPath(rawOther),
		shellPath(filepath.Join(root, "no such dir")), shellPath(filepath.Join(rawDir, "no such file.log"))
}

// listenAtSh 在 host 上开一个回环监听(测试期间一直开着),返回端口。
func listenAtSh(t *testing.T, host string) int {
	t.Helper()
	l, err := net.Listen("tcp", host+":0")
	if strings.Contains(host, ":") {
		l, err = net.Listen("tcp", "["+host+"]:0") // IPv6 字面量要带方括号
	}
	if err != nil {
		t.Skipf("本机 %s 上开不了监听: %v", host, err)
	}
	t.Cleanup(func() { l.Close() })
	return l.Addr().(*net.TCPAddr).Port
}

func freePortSh(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("本机回环上开不了监听: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

func TestFindShRealExecution(t *testing.T) {
	dir, file, _, other, missingDir, missingFile := quotingTreeSh(t)
	if _, err := runShell(t, "true"); err != nil {
		t.Skipf("sh 不可用,跳过 sh 脚本的真实执行: %v", err)
	}

	t.Run("name", func(t *testing.T) {
		out, err := runShell(t, findNameSh(dir, "a.lo", 10))
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		if !strings.Contains(out, file) {
			t.Errorf("应列出 %s,实际 %q", file, out)
		}
		if strings.Contains(out, "b.txt") {
			t.Errorf("不该列出不匹配的文件: %q", out)
		}
	})
	t.Run("name 没有匹配", func(t *testing.T) {
		out, err := runShell(t, findNameSh(dir, "zzz-nomatch", 10))
		if err != nil || strings.TrimSpace(out) != "" {
			t.Errorf("没有匹配不是失败、输出为空,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("name 目录不存在", func(t *testing.T) {
		out, err := runShell(t, findNameSh(missingDir, "a", 10))
		if err == nil || !strings.Contains(out, "directory not found") {
			t.Errorf("应失败并说明,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("grep", func(t *testing.T) {
		out, err := runShell(t, findGrepSh(dir, "*.log", "it's"))
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		if !strings.Contains(out, file+":2:it's an ERROR here") {
			t.Errorf("应给出 文件:行号: 内容,实际 %q", out)
		}
		if strings.Contains(out, "plain text") {
			t.Errorf("不该搜 .txt 文件: %q", out)
		}
	})
	t.Run("grep 模式不合法", func(t *testing.T) {
		out, err := runShell(t, findGrepSh(dir, "*.log", "[ unclosed"))
		if err == nil || !strings.Contains(out, "invalid search pattern") {
			t.Errorf("应失败并说明模式不合法,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("grep 目录不存在", func(t *testing.T) {
		out, err := runShell(t, findGrepSh(missingDir, "*.log", "x"))
		if err == nil || !strings.Contains(out, "directory not found") {
			t.Errorf("应失败并说明,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("stat", func(t *testing.T) {
		out, err := runShell(t, findStatSh(file))
		if err != nil || !strings.Contains(out, "a.log") {
			t.Errorf("应给出文件属性,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("stat 文件不存在", func(t *testing.T) {
		out, err := runShell(t, findStatSh(missingFile))
		if err == nil || !strings.Contains(out, "no such file.log") {
			t.Errorf("应失败并点名文件,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("du", func(t *testing.T) {
		out, err := runShell(t, findDuSh(dir))
		if err != nil || !strings.Contains(out, dir) {
			t.Errorf("应给出目录与大小,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("du 目录不存在", func(t *testing.T) {
		out, err := runShell(t, findDuSh(missingDir))
		if err == nil || !strings.Contains(out, "directory not found") {
			t.Errorf("应失败并说明,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("du 目标是文件", func(t *testing.T) {
		out, err := runShell(t, findDuSh(other))
		if err == nil || !strings.Contains(out, "directory not found") {
			t.Errorf("目标是文件应失败,实际 err=%v out=%q", err, out)
		}
	})
}

func TestConfigShRealExecution(t *testing.T) {
	dir, file, same, other, _, missingFile := quotingTreeSh(t)
	if _, err := runShell(t, "true"); err != nil {
		t.Skipf("sh 不可用,跳过 sh 脚本的真实执行: %v", err)
	}

	t.Run("get", func(t *testing.T) {
		out, err := runShell(t, configGetSh(file))
		if err != nil || !strings.Contains(out, "it's an ERROR here") {
			t.Errorf("应读出文件内容,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("get 文件不存在", func(t *testing.T) {
		out, err := runShell(t, configGetSh(missingFile))
		if err == nil || !strings.Contains(out, "no such file.log") {
			t.Errorf("应失败并点名文件,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("get 目录不是文件", func(t *testing.T) {
		if out, err := runShell(t, configGetSh(dir)); err == nil {
			t.Errorf("读目录应失败,实际 out=%q", out)
		}
	})
	t.Run("backup", func(t *testing.T) {
		if out, err := runShell(t, configBackupSh(file)); err != nil || !strings.Contains(out, "backed-up") {
			t.Fatalf("应备份成功: err=%v out=%q", err, out)
		}
		if b, err := os.ReadFile(file + ".bak"); err != nil || !strings.Contains(string(b), "it's an ERROR here") {
			t.Errorf("备份内容应与原文件一致: err=%v content=%q", err, b)
		}
	})
	t.Run("backup 文件不存在", func(t *testing.T) {
		out, err := runShell(t, configBackupSh(missingFile))
		if err == nil || !strings.Contains(out, "file not found") {
			t.Errorf("应失败且不新建 .bak,实际 err=%v out=%q", err, out)
		}
		if _, err := os.Stat(missingFile + ".bak"); !os.IsNotExist(err) {
			t.Errorf("对不存在的文件不应生成 .bak,err=%v", err)
		}
	})
	t.Run("diff 相同", func(t *testing.T) {
		out, err := runShell(t, configDiffSh(file, same))
		if err != nil || strings.TrimSpace(out) != "" {
			t.Errorf("内容相同:成功且无输出,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("diff 不同", func(t *testing.T) {
		out, err := runShell(t, configDiffSh(file, other))
		// 修前是 `diff …; true`:有差异 / 文件不存在都退出 0。
		if err != nil || !strings.Contains(out, "plain text") {
			t.Errorf("有差异不是失败、应给出差异,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("diff 文件不存在", func(t *testing.T) {
		out, err := runShell(t, configDiffSh(file, missingFile))
		if err == nil || !strings.Contains(out, "no such file.log") {
			t.Errorf("文件不存在应失败并点名,实际 err=%v out=%q", err, out)
		}
	})
}

func TestNetShRealExecution(t *testing.T) {
	if _, err := runShell(t, "true"); err != nil {
		t.Skipf("sh 不可用,跳过 sh 脚本的真实执行: %v", err)
	}
	linux := runtime.GOOS != "windows"

	t.Run("check 开着的端口", func(t *testing.T) {
		out, err := runShell(t, netCheckSh("127.0.0.1", listenAtSh(t, "127.0.0.1")))
		if err != nil || strings.TrimSpace(out) != "OPEN" {
			t.Errorf("应为 OPEN,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("check IPv6", func(t *testing.T) {
		port := listenAtSh(t, "::1")
		out, err := runShell(t, netCheckSh("::1", port))
		if err != nil || strings.TrimSpace(out) != "OPEN" {
			t.Errorf("IPv6 回环应为 OPEN,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("check 关着的端口", func(t *testing.T) {
		out, err := runShell(t, netCheckSh("127.0.0.1", freePortSh(t)))
		// 修前 bash 的报错(「Connection refused」,随系统语言变)混在输出里。
		if err != nil || strings.TrimSpace(out) != "CLOSED (连接被拒绝)" {
			t.Errorf("连不上是有效的答案,应只有一行结论,实际 err=%v out=%q", err, out)
		}
	})
	if !linux {
		return // 下面几条用的是 Linux 的 ping / ss / dig(Git Bash 里没有)
	}
	t.Run("ping", func(t *testing.T) {
		out, err := runShell(t, netPingSh("127.0.0.1", 1))
		if err != nil || !strings.Contains(out, "ttl=") {
			t.Errorf("回环 ping 应成功,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("ping 不通的目标是失败", func(t *testing.T) {
		// 203.0.113.0/24 是文档专用网段(TEST-NET-3),不会有人应答;127.0.0.0/8 整段都是本机,不能拿来当「不通」。
		out, err := runShell(t, netPingSh("203.0.113.1", 1))
		if err == nil && !strings.Contains(out, "100% packet loss") {
			t.Skipf("这台机器上 203.0.113.1 居然应答了(输出 %q),跳过", out)
		}
	})
	t.Run("dns", func(t *testing.T) {
		if out, err := runShell(t, "command -v dig >/dev/null 2>&1 || command -v nslookup >/dev/null 2>&1"); err != nil {
			t.Skipf("没有 dig / nslookup: %q", out)
		}
		out, err := runShell(t, netDNSSh("localhost"))
		if err != nil || !strings.Contains(strings.TrimSpace(out), "127.0.0.1") {
			t.Errorf("应解析出回环地址,实际 err=%v out=%q", err, out)
		}
	})
	t.Run("ports listen", func(t *testing.T) {
		if out, err := runShell(t, "command -v ss >/dev/null 2>&1 || command -v netstat >/dev/null 2>&1"); err != nil {
			t.Skipf("没有 ss / netstat: %q", out)
		}
		port := listenAtSh(t, "127.0.0.1")
		out, err := runShell(t, netPortsSh(""))
		if err != nil || !strings.Contains(out, ":"+strconv.Itoa(port)+" ") {
			t.Errorf("应列出 %d 上的监听,实际 err=%v out=%q", port, err, out)
		}
	})
	t.Run("trace", func(t *testing.T) {
		if out, err := runShell(t, "command -v traceroute >/dev/null 2>&1 || command -v tracepath >/dev/null 2>&1"); err != nil {
			t.Skipf("没有 traceroute / tracepath: %q", out)
		}
		if out, err := runShell(t, netTraceSh("127.0.0.1")); err != nil || !strings.Contains(out, "127.0.0.1") {
			t.Errorf("回环 traceroute 应成功,实际 err=%v out=%q", err, out)
		}
	})
}
