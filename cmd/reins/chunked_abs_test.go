package main

// 2026-09-16 绝对路径分片修复测试(sess_8d55d252 MERGE_FAIL 复盘):
//
// remotePath 为绝对路径时(如 C:\reins\slave-workspace\eval-dataset.tar):
//   - 列分片命令:直接 Get-ChildItem 目标目录,不得经过 Join-Path
//   - 合并命令:目录与文件名各一个字面量($partsDir / $base)+ -LiteralPath,不得包含 workspace 自省
//   - 解析前缀:用 base name(Get-ChildItem 返回裸文件名)
//   - MERGE_FAIL 结构性错误不触发整文件重试
// 相对路径行为不变(回归锚)。脚本在真实 PowerShell / sh 里的执行见 chunked_remote_windows_test.go /
// chunked_remote_sh_test.go。

import (
	"errors"
	"strings"
	"testing"
)

func TestRemoteIsAbs(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{`C:\reins\slave-workspace\big.tar`, true},
		{"C:/reins/big.tar", true},
		{"/opt/data/big.tar", true},
		{`\srv\share\big.tar`, true},
		{"DigitalHuman.zip", false},
		{"sub/dir/file.zip", false},
		{"", false},
		{"CON", false},
	}
	for _, c := range cases {
		if got := remoteIsAbs(c.path); got != c.want {
			t.Errorf("remoteIsAbs(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestRemoteBaseAndDir(t *testing.T) {
	cases := []struct {
		path, base, dir string
	}{
		{`C:\reins\ws\big.tar`, "big.tar", `C:\reins\ws`},
		{"C:/reins/big.tar", "big.tar", "C:/reins"},
		{"/opt/big.tar", "big.tar", "/opt"},
		{"/big.tar", "big.tar", "/"},
		{"big.tar", "big.tar", "."},
	}
	for _, c := range cases {
		if got := remoteBaseName(c.path); got != c.base {
			t.Errorf("remoteBaseName(%q) = %q, want %q", c.path, got, c.base)
		}
		if got := remoteDirName(c.path); got != c.dir {
			t.Errorf("remoteDirName(%q) = %q, want %q", c.path, got, c.dir)
		}
	}
}

func TestBuildChunkListCommandAbs(t *testing.T) {
	cmd := buildChunkListCommand(`C:\reins\slave-workspace\eval-dataset.tar`)
	// 绝对路径:直接列目录,不经过 Join-Path / workspace 探测
	if !strings.Contains(cmd, `Get-ChildItem -LiteralPath 'C:\reins\slave-workspace'`) {
		t.Errorf("绝对路径应直接 Get-ChildItem -LiteralPath 目标目录:\n%s", cmd)
	}
	if !strings.Contains(cmd, `-Filter 'eval-dataset.tar.ftpart*'`) {
		t.Errorf("Filter 应为 base name + .ftpart*:\n%s", cmd)
	}
	if strings.Contains(cmd, "Join-Path") || strings.Contains(cmd, "$wsCandidates") {
		t.Errorf("绝对路径不应包含 Join-Path/workspace 探测:\n%s", cmd)
	}
}

func TestBuildChunkListCommandRel(t *testing.T) {
	cmd := buildChunkListCommand("DigitalHuman.zip")
	// 相对路径:回归锚——workspace 探测流程保持不变;探测的是第一个分片,目录与过滤串都按字面量
	if !strings.Contains(cmd, "$wsCandidates") {
		t.Errorf("相对路径应保留 workspaceProbePS 探测:\n%s", cmd)
	}
	if !strings.Contains(cmd, `Test-Path -LiteralPath (Join-Path $w 'DigitalHuman.zip.ftpart0000')`) {
		t.Errorf("相对路径应按第一个分片探测 workspace:\n%s", cmd)
	}
	if !strings.Contains(cmd, `Get-ChildItem -LiteralPath $ws -Filter 'DigitalHuman.zip.ftpart*'`) {
		t.Errorf("相对路径应在探测到的 $ws 里列分片:\n%s", cmd)
	}
}

func TestBuildMergeCommandAbs(t *testing.T) {
	cmd := buildMergeCommand(`C:\reins\slave-workspace\eval-dataset.tar`, 4, "")
	// 1. 不得包含 workspace 自省(绝对路径下分片就在 remotePath 旁)
	if strings.Contains(cmd, "$wsCandidates") {
		t.Errorf("绝对路径合并不应包含 workspace 自省:\n%s", cmd)
	}
	// 2. 目录与文件名各一个字面量(PS 单引号包裹)
	if !strings.Contains(cmd, "$partsDir = 'C:\\reins\\slave-workspace'\n$base = 'eval-dataset.tar'") {
		t.Errorf("$partsDir / $base 应为目录与文件名的字面量:\n%s", cmd)
	}
	// 3. 路径一律 Join-Path $partsDir …:绝对路径不能当 Join-Path 的子项(PS 5.1 会拼出
	//    「目录\C:\…」,2026-09-16 首版就栽在这里);裸 $base.ftpart0000 是相对当前目录的路径
	for _, want := range []string{
		"$first = Join-Path $partsDir ($base + '.ftpart0000')",
		"$part = Join-Path $partsDir ($base + '.ftpart' + $i.ToString('0000'))",
		"$dst = Join-Path $partsDir $base",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("合并命令应含 %s:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, `Join-Path $partsDir 'C:\`) || strings.Contains(cmd, `$dst = 'C:\`) {
		t.Errorf("绝对路径不能当 Join-Path 的子项 / 直接当 $dst:\n%s", cmd)
	}
	// 4. -LiteralPath 用于 Test-Path(防路径含 [ ] 等通配符字符)
	if !strings.Contains(cmd, "Test-Path -LiteralPath $first") {
		t.Errorf("Test-Path 应用 -LiteralPath:\n%s", cmd)
	}
	// 5. MERGE_FAIL 诊断带目录名 + MERGE_OK 成功标记
	if !strings.Contains(cmd, `MERGE_FAIL partsdir=$partsDir notfound`) {
		t.Errorf("MERGE_FAIL 诊断应带目标目录:\n%s", cmd)
	}
	if !strings.Contains(cmd, "MERGE_OK") {
		t.Errorf("合并成功标记 MERGE_OK 必须存在:\n%s", cmd)
	}
	// 6. 分片数正确展开
	if !strings.Contains(cmd, "$i -lt 4") {
		t.Errorf("totalChunks 应展开为 4:\n%s", cmd)
	}
}

func TestBuildMergeCommandRel(t *testing.T) {
	cmd := buildMergeCommand("DigitalHuman.zip", 16, "")
	// 回归锚:相对路径保持 workspace 探测 + Join-Path 流程
	if !strings.Contains(cmd, "$wsCandidates") {
		t.Errorf("相对路径应保留 workspaceProbePS:\n%s", cmd)
	}
	if !strings.Contains(cmd, "$partsDir = $ws\n$base = 'DigitalHuman.zip'") {
		t.Errorf("相对路径的分片目录应是探测到的 $ws:\n%s", cmd)
	}
	if !strings.Contains(cmd, "Join-Path $partsDir ($base + '.ftpart' + $i.ToString('0000'))") {
		t.Errorf("相对路径应保留原 Join-Path 合并流程:\n%s", cmd)
	}
}

func TestBuildMergeCommandAbsQuotesEscaped(t *testing.T) {
	// 路径含单引号时 PS 字面量转义(' 翻倍)
	cmd := buildMergeCommand(`C:\tmp\it's big.tar`, 1, "")
	if !strings.Contains(cmd, "$partsDir = 'C:\\tmp'\n$base = 'it''s big.tar'") {
		t.Errorf("单引号应翻倍转义:\n%s", cmd)
	}
}

func TestIsRetryableXferErrMergeFail(t *testing.T) {
	// MERGE_FAIL 结构性失败:不重试(sess 实证 3 轮重传 3×159MB 全废)
	if isRetryableXferErr(errors.New("合并完成但未获取到 SHA256, raw result: ... stdout:MERGE_FAIL partsdir=C:\\Windows\\system32 notfound")) {
		t.Error("MERGE_FAIL 应判为不可重试")
	}
	// 网络类错误:可重试
	if !isRetryableXferErr(errors.New("HTTP 502: WS写失败 connection reset")) {
		t.Error("网络错误应可重试")
	}
	// 用户取消:不重试
	if isRetryableXferErr(errors.New("context canceled")) {
		t.Error("context canceled 应不重试")
	}
}
