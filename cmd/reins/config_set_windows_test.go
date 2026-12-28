//go:build windows

package main

// config set 的 PowerShell 脚本在真实 PowerShell 里执行(仅 Windows;CI 是 Linux,不跑这一份,
// 由 sh 版的同名用例覆盖逻辑)。

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf16"
)

// runPS 和 Agent 的 PowerShell 执行器是同一种调用(executors/powershell.go):UTF-8 前缀 +
// -EncodedCommand,不弹窗口,stdout / stderr 分开收。退出码与输出的口径才与线上一致——
// PowerShell 按最后一条语句的 $? 给进程退出码;stderr 上有模块首次加载的进度记录(CLIXML),
// 合并着读会把 stdout 里的 JSON 冲散(Agent 存的是分开的两段,CLI 成功时只打印 stdout)。
// 失败时把 stderr 并进返回值,断言才看得到报错原文。
func runPS(t *testing.T, script string) (string, error) {
	t.Helper()
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		if ps, err = exec.LookPath("powershell"); err != nil {
			t.Skip("找不到 powershell,跳过 PowerShell 脚本的真实执行")
		}
	}
	u16 := utf16.Encode([]rune("try { [Console]::OutputEncoding=[Text.Encoding]::UTF8; $OutputEncoding=[Text.Encoding]::UTF8 } catch {}; " + script))
	b := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	cmd := exec.Command(ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", base64.StdEncoding.EncodeToString(b))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String() + stderr.String(), err
	}
	return stdout.String(), nil
}

func mustWrite(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
}

// TestConfigSetPSRealExecution:UTF-8(带 / 不带 BOM)与 ANSI(本机代码页)三种编码的文件改完后
// 其余字节原样;值里带单引号原样;键不当正则;追加新键;文件不存在时失败且不新建。
func TestConfigSetPSRealExecution(t *testing.T) {
	dir := t.TempDir()
	const head = "a.b=1\r\naxb=2\r\nname=old\r\n"

	t.Run("UTF-8 带 BOM 的中文", func(t *testing.T) {
		file := filepath.Join(dir, "bom.ini")
		mustWrite(t, file, append([]byte{0xEF, 0xBB, 0xBF}, []byte(head+"标题=旧值\r\n")...))
		out, err := runPS(t, configSetPS(file, "标题", "新值 it's"))
		if err != nil || !strings.Contains(out, "updated") {
			t.Fatalf("应成功: %v\n%s", err, out)
		}
		got, _ := os.ReadFile(file)
		want := append([]byte{0xEF, 0xBB, 0xBF}, []byte(head+"标题=新值 it's\r\n")...)
		if string(got) != string(want) {
			t.Errorf("UTF-8(带 BOM)文件改完后内容不符:\n got %q\nwant %q", got, want)
		}
	})

	t.Run("UTF-8 不带 BOM 的中文", func(t *testing.T) {
		file := filepath.Join(dir, "utf8.ini")
		mustWrite(t, file, []byte(head+"标题=旧值\r\n"))
		out, err := runPS(t, configSetPS(file, "port", "8080"))
		if err != nil || !strings.Contains(out, "updated") {
			t.Fatalf("应成功: %v\n%s", err, out)
		}
		got, _ := os.ReadFile(file)
		// WriteAllLines 用当前平台的换行;原有行的 \r\n 被读成一行行文本再写回
		want := head + "标题=旧值\r\nport=8080\r\n"
		if string(got) != want {
			t.Errorf("UTF-8(不带 BOM)文件改完后内容不符:\n got %q\nwant %q", got, want)
		}
	})

	t.Run("键不当正则", func(t *testing.T) {
		file := filepath.Join(dir, "dot.ini")
		mustWrite(t, file, []byte(head))
		if out, err := runPS(t, configSetPS(file, "a.b", "9")); err != nil || !strings.Contains(out, "updated") {
			t.Fatalf("应成功: %v\n%s", err, out)
		}
		if got, _ := os.ReadFile(file); strings.Contains(string(got), "axb=9") || !strings.Contains(string(got), "a.b=9") {
			t.Errorf("a.b 不能匹配到 axb=,实际 %q", got)
		}
	})

	t.Run("ANSI(本机代码页)的中文", func(t *testing.T) {
		// 夹具与校验都在 PowerShell 里做:文件用本机 ANSI 代码页写、读回,测试本身不依赖具体代码页
		file := filepath.Join(dir, "ansi.ini")
		script := "$p='" + strings.ReplaceAll(file, "'", "''") + "'; $cp=[System.Globalization.CultureInfo]::CurrentCulture.TextInfo.ANSICodePage; " +
			"$e=[System.Text.Encoding]::GetEncoding($cp); " +
			"[System.IO.File]::WriteAllText($p, \"a=1`r`n名字=旧值`r`n\", $e); 'fixture-written cp=' + $cp"
		if out, err := runPS(t, script); err != nil || !strings.Contains(out, "fixture-written") {
			t.Skipf("无法用本机 ANSI 代码页写夹具,跳过: %v %s", err, out)
		}
		if out, err := runPS(t, configSetPS(file, "名字", "新值")); err != nil || !strings.Contains(out, "updated") {
			t.Fatalf("应成功: %v\n%s", err, out)
		}
		script = "$p='" + strings.ReplaceAll(file, "'", "''") + "'; $cp=[System.Globalization.CultureInfo]::CurrentCulture.TextInfo.ANSICodePage; " +
			"$e=[System.Text.Encoding]::GetEncoding($cp); $s=[System.IO.File]::ReadAllText($p, $e); " +
			"if($s -eq \"a=1`r`n名字=新值`r`n\"){ 'ANSI-OK' } else { 'ANSI-MISMATCH: ' + $s }"
		out, err := runPS(t, script)
		if err != nil || !strings.Contains(out, "ANSI-OK") {
			t.Fatalf("ANSI 文件改完后中文应原样: %v\n%s", err, out)
		}
	})

	t.Run("备份与缺失文件", func(t *testing.T) {
		file := filepath.Join(dir, "bak.ini")
		mustWrite(t, file, []byte("k=1\r\n"))
		if out, err := runPS(t, configBackupPS(file)); err != nil || !strings.Contains(out, "backed-up") {
			t.Fatalf("备份应成功: %v\n%s", err, out)
		}
		if bak, _ := os.ReadFile(file + ".bak"); string(bak) != "k=1\r\n" {
			t.Errorf("备份内容不符: %q", bak)
		}
		missing := filepath.Join(dir, "missing.ini")
		out, err := runPS(t, configSetPS(missing, "k", "v"))
		if err == nil {
			t.Fatalf("文件不存在应失败,实际成功: %s", out)
		}
		if _, statErr := os.Stat(missing); statErr == nil {
			t.Error("文件不存在时不应新建文件")
		}
	})
}
