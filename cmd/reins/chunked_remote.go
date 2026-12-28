package main

// 分片传输的远端操作——查大小 / 查哈希 / 列已传分片 / 合并——的两种方言。
//
// 分片落在 Agent 的 workspace 里(相对路径)或用户给的绝对路径旁;CLI 不知道 workspace 的绝对路径,
// 所以相对路径时两种方言都在目标机上「自省」:找一个含 probeRel 的候选目录,结果放在 $ws。
//  - PowerShell:按进程名找 Agent(reins-master / reins-slave / reins / reins-agent / agent),读它 exe 旁的
//    config.json 的 workspace,没有就按 exe 目录下的 workspace;再加几个常见安装目录。
//  - sh:本任务的 sh 是 Agent 直接起的,沿父进程链往上找 Agent,看 /proc/<进程>/exe(隔着一层包装 shell
//    也找得到);找不到(非 Linux)看当前目录。
// probeRel 是第一个分片(<base>.ftpart0000,列分片 / 合并用)或目标文件本身(查大小 / 查哈希用——
// 目标文件可能是整文件传上去的,旁边没有分片)。
//
// Windows PowerShell 5.1 里路径带方括号时,Get-Item / Get-FileHash 对不存在的目标不报错,Test-Path 的
// 位置参数(-Path)把方括号当通配符(存在的文件也返回 False):存在性一律 Test-Path -LiteralPath,
// 取属性一律 -LiteralPath;路径一律 psQuote / shQuote 字面量。
// 修前这里只有 PowerShell 一种方言:Linux Agent 不支持 powershell 任务,分片上传在合并那一步失败,
// 分片下载的查大小失败后悄悄退回整文件下载。

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// errRemoteNotFound 远端文件不存在(查大小 / 查哈希的探测结果)。
var errRemoteNotFound = errors.New("远端文件不存在")

// errXferStructural 分片传输里重试也不会变的失败:远端合并脚本报 MERGE_FAIL、Relay 拒收任务。
var errXferStructural = errors.New("结构性失败")

// psCommonWorkspaceDirs 是 PowerShell 侧除进程自省之外还会看的安装目录。
const psCommonWorkspaceDirs = `"$env:ProgramFiles\reins-master","$env:ProgramFiles\reins-slave","$env:ProgramFiles\reins",'C:\reins','C:\reins\master','C:\reins\slave','C:\reins\master-workspace','C:\reins\slave-workspace'`

// workspaceProbePS 是 PowerShell 片段:探测含 probeRel 的 workspace,结果存到 $ws;都不含就退回当前目录。
// 目标机可能同时跑 master + slave 等多个 Agent 进程,不能只取第一个进程的 workspace
// (实测 master 先匹配导致去找 master-workspace):这里收集所有 Agent 进程的 workspace + 常见安装目录,
// 取第一个实际含 probeRel 的。
func workspaceProbePS(probeRel string) string {
	return fmt.Sprintf(`
$wsCandidates = @()
foreach ($n in @('reins-master','reins-slave','reins','reins-agent','agent')) {
    Get-Process $n -ErrorAction SilentlyContinue | Where-Object { $_.Path } | ForEach-Object {
        $exeDir = Split-Path $_.Path
        $f = Join-Path $exeDir 'config.json'
        try { $w = (Get-Content $f -Raw -ErrorAction SilentlyContinue | ConvertFrom-Json).workspace } catch { $w = $null }
        if ($w) { $wsCandidates += $w } else { $wsCandidates += (Join-Path $exeDir 'workspace') }
    }
}
foreach ($d in @(%s)) { $wsCandidates += $d }
$wsCandidates = $wsCandidates | Select-Object -Unique
$ws = $null
foreach ($w in $wsCandidates) {
    if (Test-Path -LiteralPath (Join-Path $w %s)) { $ws = $w; break }
}
if (-not $ws) { $ws = (Get-Location).Path }
`, psCommonWorkspaceDirs, psQuote(probeRel))
}

// workspaceProbeSh 与 workspaceProbePS 同语义。Agent 的 workspace 取它 exe 旁 config.json 的 workspace,
// 没有配置就按 exe 目录下的 workspace(agent/main.go 的 ensureWorkspace)。
// 本任务的 sh 是 Agent 直接起的,父进程就是 Agent;保险起见沿父进程链往上找几层(中间隔着一层包装 shell
// 时也找得到),取第一个含 probeRel 的。父进程链上看得到(非 Linux)就退回当前目录。
func workspaceProbeSh(probeRel string) string {
	return fmt.Sprintf(`probe=%s
ws=''
parent() {
  if [ -r "/proc/$1/stat" ]; then sed 's/^.*) //' "/proc/$1/stat" | cut -d' ' -f2
  else ps -o ppid= -p "$1" 2>/dev/null | tr -d ' '
  fi
}
pid=$$
k=0
while [ -n "$pid" ] && [ "$pid" -gt 1 ] 2>/dev/null && [ "$k" -lt 5 ]; do
  if [ -e "/proc/$pid/exe" ]; then
    d=$(dirname "$(readlink -f "/proc/$pid/exe")")
    w=''
    [ -f "$d/config.json" ] && w=$(sed -n 's/.*"workspace"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$d/config.json" | head -n 1)
    [ -n "$w" ] || w="$d/workspace"
    [ -f "$w/$probe" ] && { ws="$w"; break; }
  fi
  pid=$(parent "$pid")
  k=$((k+1))
done
[ -n "$ws" ] || ws="$PWD"
`, shQuote(probeRel))
}

// chunkFloorBytesPerSec 是给「要把整个文件读一遍」的远端任务估超时时假设的最低读速(16MB/s)。
// 这台开发机上 PowerShell 的 Get-FileHash 是 178 ~ 415MB/s;慢盘、被限速的云盘、网络共享上可能只有几十 MB/s。
// 修前三处都不随文件大小走:查哈希固定 120 秒、合并固定 600 秒,列分片按 64MB/s 估又封顶 600 秒——
// Agent 到点把进程杀掉,下载丢掉整文件校验接着下,上传每一轮重试都死在合并那一步(2026-12-24)。
const chunkFloorBytesPerSec = 16 << 20

// chunkTaskTimeout 给「在目标机上把 totalSize 字节过 passes 遍」的任务算超时(秒):base 加上按
// chunkFloorBytesPerSec 过完数据的时间。只放宽、不收紧:结果不小于 notLess——小文件的余量照旧,
// 免得机器很忙时反而不如以前。远端真卡死时最多也就等这么久(可以 Ctrl+C)。
func chunkTaskTimeout(base, notLess, passes int, totalSize int64) int {
	per := totalSize / chunkFloorBytesPerSec
	if totalSize%chunkFloorBytesPerSec != 0 {
		per++
	}
	secs := int64(base) + int64(passes)*per
	if secs < int64(notLess) {
		return notLess
	}
	const maxInt = int(^uint(0) >> 1) // 32 位平台上 int 装不下天文数字时封在最大值
	if secs > int64(maxInt) {
		return maxInt
	}
	return int(secs)
}

// chunkStatPS / chunkStatSh 输出文件的字节数;不存在输出 NOTFOUND,是个目录输出 NOTFILE。
func chunkStatPS(remotePath string) string {
	head := ""
	if !remoteIsAbs(remotePath) {
		head = workspaceProbePS(remotePath)
	}
	return fmt.Sprintf(`%s
$f = %s
if (-not (Test-Path -LiteralPath $f)) { Write-Output 'NOTFOUND' }
elseif ((Get-Item -LiteralPath $f).PSIsContainer) { Write-Output 'NOTFILE' }
else { (Get-Item -LiteralPath $f).Length }
`, head, psRemoteFileExpr(remotePath))
}

func chunkStatSh(remotePath string) string {
	return fmt.Sprintf(`%s
f=%s
if [ ! -e "$f" ]; then echo NOTFOUND
elif [ -d "$f" ]; then echo NOTFILE
else wc -c < "$f" | tr -d ' '
fi
`, shProbeHead(remotePath), shRemoteFileExpr(remotePath))
}

// shShaFunc 是 sh 脚本里算 SHA256 的函数:目标机上有哪个工具用哪个(Linux 的 sha256sum、macOS 的 shasum、
// 都没有就用 openssl),输出 64 位小写十六进制;一个都没有时返回非零。sha_tool 只留给测试指定用哪个
// (默认自动探测)。
const shShaFunc = `sha256() {
  case "${sha_tool:-auto}" in
    auto)
      if command -v sha256sum >/dev/null 2>&1; then sha_tool=sha256sum
      elif command -v shasum >/dev/null 2>&1; then sha_tool=shasum
      elif command -v openssl >/dev/null 2>&1; then sha_tool=openssl
      else sha_tool=none
      fi ;;
  esac
  case "$sha_tool" in
    sha256sum) sha256sum "$1" | cut -c1-64 ;;
    shasum) shasum -a 256 "$1" | cut -c1-64 ;;
    openssl) openssl dgst -sha256 < "$1" | awk '{print $NF}' | tr -d '\r' ;;
    *) return 1 ;;
  esac
}
`

// chunkShaPS / chunkShaSh 输出文件 SHA256(64 位小写十六进制);不存在输出 NOTFOUND。
func chunkShaPS(remotePath string) string {
	head := ""
	if !remoteIsAbs(remotePath) {
		head = workspaceProbePS(remotePath)
	}
	return fmt.Sprintf(`%s
$f = %s
if (-not (Test-Path -LiteralPath $f)) { Write-Output 'NOTFOUND' } else { (Get-FileHash -LiteralPath $f -Algorithm SHA256).Hash.ToLower() }
`, head, psRemoteFileExpr(remotePath))
}

func chunkShaSh(remotePath string) string {
	return fmt.Sprintf(`%s
%s
f=%s
if [ ! -e "$f" ]; then echo NOTFOUND
elif [ -d "$f" ]; then echo NOTFILE
else sha256 "$f" || { echo "no sha256 tool (sha256sum / shasum / openssl)" >&2; exit 1; }
fi
`, shShaFunc, shProbeHead(remotePath), shRemoteFileExpr(remotePath))
}

// buildChunkListCommand / buildChunkListCommandSh 列出目标的已传分片,每行「文件名|字节数|SHA256」。
// 绝对路径:直接列目标目录。相对路径:先探测分片所在的 workspace。
// 目标目录不存在、或读不了时输出为空、退出 0(「没有已传的分片」是正常答案,断点续传按全量上传处理)。
// 哈希算不了(文件被独占打开、目标机上没有 sha256 工具)写 NOHASH:调用方把这样的片当作没传过(2026-12-24。
// 此前只有名字和字节数——上一版文件留下的同大小分片被当成已传完,合并出来一定对不上,重试也只是把同样的
// 失败再走一遍)。列一片算一片的哈希,代价是重读一遍已传的部分,比重传便宜。

// psListPartsBody 列分片的那一段(绝对 / 相对路径只有目录表达式不同)。
const psListPartsBody = `Get-ChildItem -LiteralPath %s -Filter %s -File -ErrorAction SilentlyContinue | ForEach-Object {
    $h = 'NOHASH'
    try { $h = (Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash.ToLower() } catch {}
    $_.Name + '|' + $_.Length + '|' + $h
}
exit 0
`

func buildChunkListCommand(remotePath string) string {
	base := remoteBaseName(remotePath)
	if remoteIsAbs(remotePath) {
		dir := psQuote(remoteDirName(remotePath))
		return fmt.Sprintf(`if (-not (Test-Path -LiteralPath %s)) { exit 0 }
`, dir) + fmt.Sprintf(psListPartsBody, dir, psQuote(base+".ftpart*"))
	}
	return workspaceProbePS(base+".ftpart0000") + fmt.Sprintf(psListPartsBody, "$ws", psQuote(base+".ftpart*"))
}

func buildChunkListCommandSh(remotePath string) string {
	// 基名加引号(通配符只留末尾的 *),目录的写法见 shDirExpr
	base := remoteBaseName(remotePath)
	return fmt.Sprintf(`%s
%s
for f in %s/%s; do
  [ -f "$f" ] || continue
  h=$(sha256 "$f" 2>/dev/null) || h=''
  [ -n "$h" ] || h=NOHASH
  printf '%%s|%%s|%%s\n' "$(basename "$f")" "$(wc -c < "$f" | tr -d ' ')" "$h"
done
exit 0
`, shShaFunc, shDirHead(remotePath, base+".ftpart0000"), shDirExpr(remotePath), shQuote(base)+".ftpart*")
}

// buildMergeCommand / buildMergeCommandSh 在目标机上合并分片:按序号拼成一个文件、清掉分片、
// 输出「MERGE_OK <sha256>」;分片不全、写不了都输出「MERGE_FAIL <原因>」并以非零退出。
// 内容先写到 <目标>.merging 再改名顶替目标文件——合并到一半失败时目标位置不会留下半个文件。
// 正式名不存在时退而用 .part(Agent 改名没完成的临时文件;整文件的 SHA256 校验兜底)。
// expectSHA(调用方本地算好的整文件哈希)给了就先核对、后顶替:拼出来的哈希对不上时输出「MERGE_FAIL sha …」、
// 不动目标文件、不删分片(2026-12-24。修前先顶替目标、再删分片、最后才算哈希——分片里有一片坏的时候,
// 目标位置换成了一拼接错的文件、分片也没了,CLI 比对不上也只能干看着)。
func buildMergeCommand(remotePath string, totalChunks int, expectSHA string) string {
	base := remoteBaseName(remotePath)
	if remoteIsAbs(remotePath) {
		return mergePSBody(fmt.Sprintf("$partsDir = %s\n$base = %s", psQuote(remoteDirName(remotePath)), psQuote(base)), base, totalChunks, expectSHA)
	}
	return workspaceProbePS(base+".ftpart0000") + mergePSBody(fmt.Sprintf("$partsDir = $ws\n$base = %s", psQuote(base)), base, totalChunks, expectSHA)
}

// mergePSBody 是合并的主体。setup 先给出 $partsDir(分片所在目录:绝对路径取目录部分,相对路径取探测到的
// workspace)与 $base(只是文件名);两者一律经 Join-Path $partsDir 拼——PS 5.1 的 Join-Path 遇到绝对
// 路径的子项会拼出「目录\C:\…」,所以 $base 不带目录;不带目录的 $base 直接当路径用则是相对当前目录的。
func mergePSBody(setup, base string, totalChunks int, expectSHA string) string {
	part := "Join-Path $partsDir ($base + '.ftpart' + $i.ToString('0000'))"
	dst := "Join-Path $partsDir $base"
	want := mergeExpectSHA(expectSHA)
	return fmt.Sprintf(`%s
$ErrorActionPreference = 'Stop'
$first = Join-Path $partsDir ($base + '.ftpart0000')
if (-not (Test-Path -LiteralPath $first)) { Write-Output "MERGE_FAIL partsdir=$partsDir notfound"; exit 1 }
$parts = @()
for ($i = 0; $i -lt %d; $i++) {
    $part = %s
    if (-not (Test-Path -LiteralPath $part)) { $part = $part + '.part' }
    if (Test-Path -LiteralPath $part) { $parts += $part }
}
if ($parts.Count -lt %d) { Write-Output "MERGE_FAIL parts=$($parts.Count)/%d partsdir=$partsDir"; exit 1 }
$dst = %s
$tmp = $dst + '.merging'
try {
    $fs = [System.IO.File]::Create($tmp)
    try {
        foreach ($p in $parts) {
            $inStream = [System.IO.File]::OpenRead($p)
            try { $inStream.CopyTo($fs) } finally { $inStream.Close() }
        }
    } finally { $fs.Close() }
    $hash = (Get-FileHash -LiteralPath $tmp -Algorithm SHA256).Hash.ToLower()
} catch {
    Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
    Write-Output "MERGE_FAIL write $($_.Exception.Message)"; exit 1
}
if ('%s' -ne '' -and $hash -ne '%s') {
    Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
    Write-Output "MERGE_FAIL sha got=$hash want=%s"; exit 1
}
try {
    Move-Item -LiteralPath $tmp -Destination $dst -Force
} catch {
    Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
    Write-Output "MERGE_FAIL move $($_.Exception.Message)"; exit 1
}
Get-ChildItem -LiteralPath $partsDir -Filter %s -File | ForEach-Object { Remove-Item -LiteralPath $_.FullName -Force -ErrorAction SilentlyContinue }
Write-Output "MERGE_OK $hash"
`, setup, totalChunks, part, totalChunks, totalChunks, dst, want, want, want, psQuote(base+".ftpart*"))
}

// mergeExpectSHA 预期哈希只认 64 位小写十六进制,别的(空的、拼错的)一律当作「不核对」——它要原样拼进脚本。
func mergeExpectSHA(expectSHA string) string {
	if isLowerHex64(expectSHA) {
		return expectSHA
	}
	return ""
}

func buildMergeCommandSh(remotePath string, totalChunks int, expectSHA string) string {
	base := remoteBaseName(remotePath)
	want := mergeExpectSHA(expectSHA)
	return fmt.Sprintf(`%s
%s
d=%s
base=%s
first="$d/$base.ftpart0000"
[ -f "$first" ] || { echo "MERGE_FAIL partsdir=$d notfound"; exit 1; }
n=0; i=0
while [ "$i" -lt %d ]; do
  p="$d/$(printf '%%s.ftpart%%04d' "$base" "$i")"
  [ -f "$p" ] || p="$p.part"
  [ -f "$p" ] && n=$((n+1))
  i=$((i+1))
done
if [ "$n" -lt %d ]; then echo "MERGE_FAIL parts=$n/%d partsdir=$d"; exit 1; fi
sha256 /dev/null >/dev/null 2>&1 || { echo "MERGE_FAIL no sha256 tool (sha256sum / shasum / openssl)"; exit 1; }
out="$d/$base"; tmp="$out.merging"
: > "$tmp" || { echo "MERGE_FAIL write $tmp"; exit 1; }
i=0
while [ "$i" -lt %d ]; do
  p="$d/$(printf '%%s.ftpart%%04d' "$base" "$i")"
  [ -f "$p" ] || p="$p.part"
  cat "$p" >> "$tmp" || { rm -f "$tmp"; echo "MERGE_FAIL write $p"; exit 1; }
  i=$((i+1))
done
got=$(sha256 "$tmp") || { rm -f "$tmp"; echo "MERGE_FAIL hash $tmp"; exit 1; }
if [ -n '%s' ] && [ "$got" != '%s' ]; then rm -f "$tmp"; echo "MERGE_FAIL sha got=$got want=%s"; exit 1; fi
mv -f "$tmp" "$out" || { rm -f "$tmp"; echo "MERGE_FAIL rename $out"; exit 1; }
rm -f "$d/$base".ftpart*
echo "MERGE_OK $got"
`, shShaFunc, shDirHead(remotePath, base+".ftpart0000"), shDirExpr(remotePath), shQuote(base), totalChunks, totalChunks, totalChunks, totalChunks,
		want, want, want)
}

// psRemoteFileExpr / shRemoteFileExpr 目标文件在脚本里的写法:绝对路径就是它自己,相对路径接在 $ws 后面
// (修前查大小 / 查哈希对绝对路径也 Join-Path $ws,拼出「目录\C:\…」)。
func psRemoteFileExpr(remotePath string) string {
	if remoteIsAbs(remotePath) {
		return psQuote(remotePath)
	}
	return "Join-Path $ws " + psQuote(remotePath)
}

func shRemoteFileExpr(remotePath string) string {
	if remoteIsAbs(remotePath) {
		return shQuote(remotePath)
	}
	return `"$ws/"` + shQuote(remotePath)
}

// shProbeHead 相对路径时先探测 workspace;绝对路径不需要。
func shProbeHead(remotePath string) string {
	if remoteIsAbs(remotePath) {
		return "ws=''"
	}
	return workspaceProbeSh(remotePath)
}

// shDirExpr 分片所在目录的写法:绝对路径取目录部分,相对路径就是探测到的 $ws。
func shDirExpr(remotePath string) string {
	if remoteIsAbs(remotePath) {
		return shQuote(remoteDirName(remotePath))
	}
	return `"$ws"`
}

// shDirHead 列分片 / 合并用的目录探测:相对路径按第一个分片找 workspace。
func shDirHead(remotePath, probeRel string) string {
	if remoteIsAbs(remotePath) {
		return "ws=''"
	}
	return workspaceProbeSh(probeRel)
}

// parseRemoteSize 解析 chunkStat 的输出。
func parseRemoteSize(stdout string) (int64, error) {
	for _, line := range splitLines(stdout) {
		line = strings.TrimSpace(line)
		switch {
		case line == "NOTFOUND":
			return 0, errRemoteNotFound
		case line == "NOTFILE":
			return 0, fmt.Errorf("远端路径不是文件(是个目录)")
		case isAllDigit(line):
			if n, err := strconv.ParseInt(line, 10, 64); err == nil {
				return n, nil
			}
		}
	}
	return 0, fmt.Errorf("无法解析文件大小: %q", strings.TrimSpace(stdout))
}

// parseRemoteSHA 解析 chunkSha 的输出:只认 64 位小写十六进制(修前任何 64 个字符的行都当成哈希)。
func parseRemoteSHA(stdout string) (string, error) {
	for _, line := range splitLines(stdout) {
		line = strings.TrimSpace(line)
		switch {
		case line == "NOTFOUND":
			return "", errRemoteNotFound
		case line == "NOTFILE":
			return "", fmt.Errorf("远端路径不是文件(是个目录)")
		case isLowerHex64(line):
			return line, nil
		}
	}
	return "", fmt.Errorf("无法解析 SHA256: %q", strings.TrimSpace(stdout))
}

// isLowerHex64 s 是否恰好 64 个小写十六进制字符。
func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
