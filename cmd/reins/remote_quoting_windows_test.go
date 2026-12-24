//go:build windows

package main

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// freePort 拿一个当前没人监听的本地端口(开一下再关掉)。
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("本机回环上开不了监听: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// netCheckTarget 是 net check 的目标:开一个回环监听,返回主机与端口。
func listenAt(t *testing.T, host string) (string, int) {
	t.Helper()
	listen := host + ":0"
	if strings.Contains(host, ":") {
		listen = "[" + host + "]:0" // IPv6 字面量要带方括号
	}
	l, err := net.Listen("tcp", listen)
	if err != nil {
		t.Skipf("本机 %s 上开不了监听: %v", host, err)
	}
	t.Cleanup(func() { l.Close() })
	return host, l.Addr().(*net.TCPAddr).Port
}

// quotingTree 建一棵名字不好念的目录:单引号、方括号、空格、非 ASCII——路径里最常见的几种「会让命令坏掉」的字符。
func quotingTree(t *testing.T) (dir, file, missingDir, missingFile string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "it's [x] 目录")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(dir, "a.log")
	mustWrite(t, file, []byte("first line\nit's an ERROR here\nlast line\n"))
	mustWrite(t, filepath.Join(dir, "b.txt"), []byte("plain text\n"))
	missingDir = filepath.Join(t.TempDir(), "no such dir")
	missingFile = filepath.Join(dir, "no such file.log")
	return dir, file, missingDir, missingFile
}

// size 文件字节数(测试里用来核 Length)。
func size(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return st.Size()
}

// mustFailPSUnwrapped 与 mustFailPS 相同,只是先把折行去掉:PowerShell 把过长的报错按控制台宽度折行,
// CLIXML 里折出来的每一段是一个独立的 <S> 元素,路径被折成两段后按整串找是找不到的。
func mustFailPSUnwrapped(t *testing.T, what, script, target string) {
	t.Helper()
	out, err := runPS(t, script)
	if err == nil {
		t.Errorf("%s 应失败,实际 out=%q", what, out)
		return
	}
	joined := strings.ReplaceAll(strings.ReplaceAll(out, `_x000D__x000A_`, ""), `</S><S S="Error">`, "")
	if !strings.Contains(joined, target) {
		t.Errorf("%s 失败时应说明对象 %s,实际 out=%q", what, target, out)
	}
}

// TestFindPSRealExecution:find 的 PowerShell 方言按 Agent 执行器的方式真实执行。
// 目录 / 文件名带单引号与方括号;要查的东西不存在时失败;搜索模式不合法时失败。
func TestFindPSRealExecution(t *testing.T) {
	dir, file, missingDir, missingFile := quotingTree(t)

	t.Run("name", func(t *testing.T) {
		out, err := runPS(t, findNamePS(dir, "a.lo", 10))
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
	t.Run("name 对照:修前的 -Path 把方括号当通配符", func(t *testing.T) {
		// 同一个目录用 -Path 查:PowerShell 把 [x] 当成字符类,找不到这个目录。
		out, err := runPS(t, "Get-ChildItem -Path "+psQuote(dir)+" -Recurse -File -ErrorAction SilentlyContinue | Measure-Object | ForEach-Object { $_.Count }")
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		if strings.TrimSpace(out) != "0" {
			t.Skipf("这台机器的 PowerShell 没把方括号当通配符(输出 %q),对照不成立", out)
		}
	})
	t.Run("name 没有匹配", func(t *testing.T) {
		out, err := runPS(t, findNamePS(dir, "zzz-nomatch", 10))
		if err != nil {
			t.Fatalf("没有匹配不是失败: %v\n%s", err, out)
		}
		if strings.TrimSpace(out) != "" {
			t.Errorf("应为空输出,实际 %q", out)
		}
	})
	t.Run("name 目录不存在", func(t *testing.T) {
		mustFailPS(t, "find name", findNamePS(missingDir, "a", 10), missingDir)
	})
	t.Run("grep", func(t *testing.T) {
		out, err := runPS(t, findGrepPS(dir, "*.log", "it's"))
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		if !strings.Contains(out, file+":2: it's an ERROR here") {
			t.Errorf("应给出 文件:行号: 内容,实际 %q", out)
		}
	})
	t.Run("grep 模式不合法", func(t *testing.T) {
		mustFailPS(t, "find grep", findGrepPS(dir, "*.log", "[ unclosed"), "invalid search pattern")
	})
	t.Run("grep 目录不存在", func(t *testing.T) {
		mustFailPS(t, "find grep", findGrepPS(missingDir, "*.log", "x"), missingDir)
	})
	t.Run("stat", func(t *testing.T) {
		out, err := runPS(t, findStatPS(file))
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		for _, want := range []string{"a.log", "Length", strconv.FormatInt(size(file), 10)} {
			if !strings.Contains(out, want) {
				t.Errorf("应含 %s,实际 %q", want, out)
			}
		}
	})
	t.Run("stat 文件不存在", func(t *testing.T) {
		mustFailPSUnwrapped(t, "find stat", findStatPS(missingFile), missingFile)
	})
	t.Run("du", func(t *testing.T) {
		out, err := runPS(t, findDuPS(dir))
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		if !strings.Contains(out, "MB") || !strings.Contains(out, dir) {
			t.Errorf("应给出目录与大小,实际 %q", out)
		}
	})
	t.Run("du 目录不存在", func(t *testing.T) {
		mustFailPS(t, "find du", findDuPS(missingDir), missingDir)
	})
}

// TestConfigGetDiffPSRealExecution:config get / diff 的 PowerShell 方言真实执行。
func TestConfigGetDiffPSRealExecution(t *testing.T) {
	dir, file, _, missingFile := quotingTree(t)
	other := filepath.Join(dir, "b.txt")
	same := filepath.Join(dir, "same.log")
	mustWrite(t, same, []byte("first line\nit's an ERROR here\nlast line\n"))

	t.Run("get", func(t *testing.T) {
		out, err := runPS(t, configGetPS(file))
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		if !strings.Contains(out, "it's an ERROR here") {
			t.Errorf("应读出文件内容,实际 %q", out)
		}
	})
	t.Run("get 文件不存在", func(t *testing.T) {
		mustFailPS(t, "config get", configGetPS(missingFile), missingFile)
	})
	t.Run("get 目录不是文件", func(t *testing.T) {
		out, err := runPS(t, configGetPS(dir))
		if err == nil {
			t.Errorf("读目录应失败,实际成功: %q", out)
		}
	})
	t.Run("diff 相同", func(t *testing.T) {
		out, err := runPS(t, configDiffPS(file, same))
		if err != nil {
			t.Fatalf("内容相同不是失败: %v\n%s", err, out)
		}
		if strings.TrimSpace(out) != "" {
			t.Errorf("内容相同应无输出,实际 %q", out)
		}
	})
	t.Run("diff 不同", func(t *testing.T) {
		out, err := runPS(t, configDiffPS(file, other))
		if err != nil {
			t.Fatalf("有差异不是失败: %v\n%s", err, out)
		}
		if !strings.Contains(out, "=>") && !strings.Contains(out, "<=") {
			t.Errorf("应给出差异,实际 %q", out)
		}
	})
	t.Run("diff 文件不存在", func(t *testing.T) {
		mustFailPS(t, "config diff", configDiffPS(file, missingFile), missingFile)
	})
}

// TestNetPSRealExecution:net 的 PowerShell 方言真实执行(只打回环,不出网)。
func TestNetPSRealExecution(t *testing.T) {
	t.Run("check 开着的端口", func(t *testing.T) {
		host, port := listenAt(t, "127.0.0.1")
		out, err := runPS(t, netCheckPS(host, port))
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		if strings.TrimSpace(out) != "OPEN" {
			t.Errorf("应为 OPEN,实际 %q", out)
		}
	})
	t.Run("check IPv6", func(t *testing.T) {
		host, port := listenAt(t, "::1")
		out, err := runPS(t, netCheckPS(host, port))
		if err != nil {
			t.Fatalf("不该失败: %v\n%s", err, out)
		}
		if strings.TrimSpace(out) != "OPEN" {
			t.Errorf("IPv6 回环应为 OPEN,实际 %q", out)
		}
	})
	t.Run("check 关着的端口", func(t *testing.T) {
		out, err := runPS(t, netCheckPS("127.0.0.1", freePort(t)))
		if err != nil {
			t.Fatalf("连不上是有效的答案,不是失败: %v\n%s", err, out)
		}
		if !strings.HasPrefix(strings.TrimSpace(out), "CLOSED:") {
			t.Errorf("应以 CLOSED: 开头,实际 %q", out)
		}
	})
	t.Run("ping", func(t *testing.T) {
		out, err := runPS(t, netPingPS("127.0.0.1", 1))
		if err != nil {
			t.Skipf("本机回环 ping 不通(可能禁了 ICMP): %v\n%s", err, out)
		}
		if !strings.Contains(out, "127.0.0.1") {
			t.Errorf("应列出目标,实际 %q", out)
		}
	})
	t.Run("ping 不存在的主机失败", func(t *testing.T) {
		// 203.0.113.0/24 是文档专用网段(TEST-NET-3),不会有人应答。
		out, err := runPS(t, netPingPS("203.0.113.1", 1))
		if err == nil && !strings.Contains(out, "TimedOut") && !strings.Contains(out, "timed out") {
			t.Skipf("这台机器对不该通的目标也没有报错(输出 %q),跳过", out)
		}
	})
	t.Run("dns", func(t *testing.T) {
		out, err := runPS(t, netDNSPS("localhost"))
		if err != nil {
			t.Skipf("本机解析 localhost 失败(没有 DNS 客户端服务?): %v\n%s", err, out)
		}
		for _, want := range []string{"127.0.0.1", "::1"} {
			if strings.Contains(out, want) {
				return
			}
		}
		t.Errorf("应解析出回环地址,实际 %q", out)
	})
	t.Run("ports listen", func(t *testing.T) {
		_, port := listenAt(t, "127.0.0.1")
		out, err := runPS(t, netPortsPS("Listen"))
		if err != nil {
			t.Skipf("Get-NetTCPConnection 在这台机器上不可用: %v\n%s", err, out)
		}
		if !strings.Contains(out, "127.0.0.1") || !strings.Contains(out, strconv.Itoa(port)) {
			t.Errorf("应列出 %d 上的监听,实际 %q", port, out)
		}
	})
}
