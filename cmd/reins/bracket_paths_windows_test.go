//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Windows PowerShell 5.1:路径里有方括号时,Get-Item / Resolve-Path / Get-FileHash / Copy-Item 对不存在
// 的路径不报错(退出码 0、$? 为真、不出错误记录),Get-Content / Get-ChildItem / Select-String 则照常报错。
// 「文件不存在」只能靠 Test-Path -LiteralPath 显式判断——见 CHANGELOG 这一节的对照表。
func TestBracketPathsDoNotHideMissingTargetsPS(t *testing.T) {
	root := t.TempDir()
	br := filepath.Join(root, "[x]")
	if err := os.MkdirAll(br, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(br, "app.ini")
	mustWrite(t, existing, []byte("a=1\r\n"))
	missing := filepath.Join(br, "no such.ini")
	missingDir := filepath.Join(root, "no [such]")

	// 对照:这台机器的 PowerShell 确实静默成功。别的版本 / 别的机器会报错的话,下面几条天然成立,
	// 整个测试跳过(说明这台机器上量不出这个问题,不代表别处没有)。
	out, err := runPS(t, `$ErrorActionPreference = 'Stop'; Get-Item -LiteralPath `+psQuote(missing)+` | Out-String; Write-Output 'after'`)
	if err != nil || !strings.Contains(out, "after") {
		t.Skipf("这台机器的 PowerShell 对带方括号的缺失路径会报错,本条守卫在这里量不出来: err=%v out=%q", err, out)
	}

	mustFailPS(t, "find stat", findStatPS(missing), "no such.ini")
	mustFailPS(t, "config backup", configBackupPS(missing), "no such.ini")
	mustFailPS(t, "config set 的备份", configBackupPS(missing), "no such.ini")
	mustFailPS(t, "sync 列目录", syncListRelPS(missingDir), "no [such]")
	if _, err := os.Stat(missing + ".bak"); !os.IsNotExist(err) {
		t.Errorf("对不存在的文件不应生成 .bak,err=%v", err)
	}

	// 存在的文件照常:备份真的落盘、内容一致。
	out, err = runPS(t, configBackupPS(existing))
	if err != nil || !strings.Contains(out, "backed-up") {
		t.Fatalf("存在的文件备份应成功: err=%v out=%q", err, out)
	}
	bak, err := os.ReadFile(existing + ".bak")
	if err != nil || string(bak) != "a=1\r\n" {
		t.Errorf("备份内容应与原文件一致: err=%v content=%q", err, bak)
	}
	if out, err := runPS(t, findStatPS(existing)); err != nil || !strings.Contains(out, "app.ini") {
		t.Errorf("存在的文件应能读到属性: err=%v out=%q", err, out)
	}
	// 传的是文件而不是目录:find du / sync 要说明白。
	if out, err := runPS(t, findDuPS(existing)); err == nil || !strings.Contains(out, "app.ini") {
		t.Errorf("du 的目标不是目录应失败并点名对象: err=%v out=%q", err, out)
	}
	if out, err := runPS(t, syncListRelPS(existing)); err == nil || !strings.Contains(out, "app.ini") {
		t.Errorf("列目录的目标不是目录应失败并点名对象: err=%v out=%q", err, out)
	}
}
