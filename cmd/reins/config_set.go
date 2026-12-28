package main

// config set 下发给 Agent 的脚本(纯函数,便于真实执行验证)。
//
// 约定:
//   - 路径 / 键 / 值一律进单引号字面量(PowerShell 里单引号写两个;POSIX shell 里用 '\''),
//     带单引号、等号、空格、反斜杠都原样;
//   - 键按「行首整串前缀」匹配,不当正则用(a.b 不能匹配到 axb=);
//   - 文件不存在就失败,不悄悄新建一个只有一行的文件;
//   - 先备份,备份失败不动原文件;
//   - 保留原文件的编码与权限:PowerShell 5.1 的 Set-Content 默认按 ANSI 写,UTF-8 配置
//     里的中文会被写成 '?'。

import (
	"fmt"
	"strings"
)

// shQuote 包成 POSIX shell 单引号字面量。值里出现单引号时按 shell 的惯例接回:
//
//	'it'\''s'
//
// PowerShell 侧用既有的 psQuote(见 chunked_upload.go)。
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// configBackupPS / configBackupSh 备份配置文件(改之前):文件不存在就失败,不新建一个空的 .bak。
// PowerShell 侧必须先 Test-Path:Windows PowerShell 5.1 里路径带方括号时,Copy-Item 对不存在的源文件
// 不报错(退出码 0),只靠 Copy-Item 失败的话会打印「backed-up」却什么都没备份。
func configBackupPS(file string) string {
	return fmt.Sprintf(`$ErrorActionPreference='Stop'; $f=%s
if(-not (Test-Path -LiteralPath $f -PathType Leaf)){ Write-Error "file not found: $f"; exit 1 }
Copy-Item -LiteralPath $f -Destination ($f+'.bak') -Force; Write-Output 'backed-up'`, psQuote(file))
}

func configBackupSh(file string) string {
	return fmt.Sprintf(`set -e; f=%s; [ -f "$f" ] || { echo "file not found: $f" >&2; exit 1; }; cp -p "$f" "$f.bak"; echo backed-up`, shQuote(file))
}

// configSetPS 修改 INI(key=value)配置:匹配「键=」开头的行替换值,没有则追加。
// 输出 updated 表示成功;任何一步出错都以非零退出。
func configSetPS(file, key, val string) string {
	return fmt.Sprintf(`$ErrorActionPreference='Stop'
$f=%s
if(-not (Test-Path -LiteralPath $f -PathType Leaf)){ Write-Error "file not found: $f"; exit 1 }
$bytes=[System.IO.File]::ReadAllBytes($f)
$enc=[System.Text.Encoding]::Default
$ansi=$enc
try { [System.Text.Encoding]::RegisterProvider([System.Text.CodePagesEncodingProvider]::Instance); $ansi=[System.Text.Encoding]::GetEncoding([System.Globalization.CultureInfo]::CurrentCulture.TextInfo.ANSICodePage) } catch {}
if($bytes.Length -ge 3 -and $bytes[0] -eq 0xEF -and $bytes[1] -eq 0xBB -and $bytes[2] -eq 0xBF){ $enc=New-Object System.Text.UTF8Encoding($true) }
else { try { $null=(New-Object System.Text.UTF8Encoding($false,$true)).GetString($bytes); $enc=New-Object System.Text.UTF8Encoding($false) } catch { $enc=$ansi } }
$lines=[System.IO.File]::ReadAllLines($f,$enc)
$k=%s; $v=%s; $found=$false
for($i=0;$i -lt $lines.Length;$i++){ if($lines[$i].StartsWith($k+'=')){ $lines[$i]=$k+'='+$v; $found=$true } }
if(-not $found){ $lines+=($k+'='+$v) }
[System.IO.File]::WriteAllLines($f,$lines,$enc)
Write-Output 'updated'`, psQuote(file), psQuote(key), psQuote(val))
}

// configSetSh 与 configSetPS 同语义(POSIX shell + awk)。键值经环境变量传给 awk:
// awk -v 会对值做转义处理(\n 变成换行),ENVIRON 原样。
// 结果先写 .tmp 再 cat 回原文件——mv 会换成新 inode,丢掉原文件的属主 / 权限,
// 原文件是符号链接时还会把链接本身换成普通文件。
func configSetSh(file, key, val string) string {
	return fmt.Sprintf(`set -e
f=%s
[ -f "$f" ] || { echo "file not found: $f" >&2; exit 1; }
REINS_K=%s REINS_V=%s awk 'BEGIN{k=ENVIRON["REINS_K"];v=ENVIRON["REINS_V"];f=0} index($0,k"=")==1{print k"="v; f=1; next} {print} END{if(!f) print k"="v}' "$f" > "$f.tmp"
cat "$f.tmp" > "$f" && rm -f "$f.tmp"
echo updated`, shQuote(file), shQuote(key), shQuote(val))
}
