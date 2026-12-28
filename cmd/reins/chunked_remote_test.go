package main

// 分片传输(超过 50MB 的 file upload / download)的远端操作:查大小、查哈希、列已传分片、合并。
// 修前只有 PowerShell 一种方言——Linux Agent 不支持 powershell 任务,上传在合并那一步失败(这个错还被
// 当成「可重试」,整文件重传两轮),下载方向的查大小失败后悄悄退回整文件;路径原样拼进单引号;
// Test-Path 用的是位置参数(= -Path,认通配符),路径带方括号的文件会被判成不存在。

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

const fakeSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// 查大小 / 查哈希按目标 Agent 的平台选方言;Linux Agent 上发 powershell 任务从来没成功过。
func TestRemoteFileProbesMatchTheAgentDialect(t *testing.T) {
	for _, c := range []struct{ osName, wantType string }{
		{"linux/amd64", "script"}, {"windows/amd64", "powershell"}, {"darwin/arm64", "script"},
	} {
		fr, tasks := opsRelay(t, c.osName, opsOK("12345\n"), opsOK(fakeSHA+"\n"))
		size, err := remoteFileSize(fr.cfg(), "a1", "big.bin")
		if err != nil || size != 12345 {
			t.Errorf("%s: 查大小应得 12345,实际 size=%d err=%v", c.osName, size, err)
		}
		sha, err := remoteFileSHA256(fr.cfg(), "a1", "big.bin", 0)
		if err != nil || sha != fakeSHA {
			t.Errorf("%s: 查哈希应得 %s,实际 %q err=%v", c.osName, fakeSHA, sha, err)
		}
		got := tasks()
		if len(got) != 2 || got[0].Type != c.wantType || got[1].Type != c.wantType {
			t.Errorf("%s: 两个探测都应发 %s 任务,实际 %+v", c.osName, c.wantType, got)
		}
	}
}

// 路径按字面量:PowerShell 里单引号写两个、Test-Path 一律 -LiteralPath;绝对路径不再 Join-Path $ws。
func TestChunkRemoteCommandsTreatPathsAsLiterals(t *testing.T) {
	const abs = `C:\it's [x]\big.bin`
	const rel = `it's [x]\big.bin`
	fr, tasks := opsRelay(t, "windows/amd64", opsOK("1\n"), opsOK(fakeSHA+"\n"))
	if _, err := remoteFileSize(fr.cfg(), "a1", abs); err != nil {
		t.Fatalf("查大小: %v", err)
	}
	if _, err := remoteFileSHA256(fr.cfg(), "a1", abs, 0); err != nil {
		t.Fatalf("查哈希: %v", err)
	}
	sent := tasks()
	if len(sent) != 2 {
		t.Fatalf("应下发 2 个任务,实际 %d", len(sent))
	}
	cmds := []struct{ name, cmd, path string }{
		{"查大小(绝对路径)", opsCommand(sent[0]), abs},
		{"查哈希(绝对路径)", opsCommand(sent[1]), abs},
		{"列分片(绝对路径)", buildChunkListCommand(abs), abs},
		{"合并(绝对路径)", buildMergeCommand(abs, 3, ""), abs},
		{"列分片(相对路径)", buildChunkListCommand(rel), rel},
		{"合并(相对路径)", buildMergeCommand(rel, 3, ""), rel},
	}
	for _, c := range cmds {
		if strings.Contains(c.cmd, "'"+c.path+"'") {
			t.Errorf("%s: 路径原样拼进了单引号(带单引号即坏、带方括号被当通配符):\n%s", c.name, c.cmd)
		}
		for _, line := range strings.Split(c.cmd, "\n") {
			if strings.Contains(line, "Test-Path") && !strings.Contains(line, "Test-Path -LiteralPath") {
				t.Errorf("%s: Test-Path 要用 -LiteralPath(位置参数是 -Path,认通配符): %s", c.name, strings.TrimSpace(line))
			}
		}
	}
	for _, c := range cmds[:4] {
		if !strings.Contains(c.cmd, psQuote(c.path)) && !strings.Contains(c.cmd, psQuote(remoteDirName(c.path))) && !strings.Contains(c.cmd, psQuote(remoteBaseName(c.path))) {
			t.Errorf("%s: 路径应按 psQuote 字面量出现:\n%s", c.name, c.cmd)
		}
		if strings.Contains(c.cmd, "Join-Path $ws "+psQuote(c.path)) {
			t.Errorf("%s: 绝对路径不能再 Join-Path $ws(拼出「目录\\C:\\…」):\n%s", c.name, c.cmd)
		}
	}
	for _, c := range cmds[4:] {
		base := psQuote(remoteBaseName(c.path))
		if !strings.Contains(c.cmd, base) && !strings.Contains(c.cmd, psQuote(remoteBaseName(c.path)+".ftpart*")) {
			t.Errorf("%s: 分片名应按 psQuote 字面量出现:\n%s", c.name, c.cmd)
		}
	}
}

// 探测结果严格解析:0 字节的文件也是文件;64 个字符的垃圾不是 SHA256;任务失败要带原因。
func TestRemoteFileProbesParseStrictly(t *testing.T) {
	fr, _ := opsRelay(t, "windows/amd64", opsOK("0\n"), opsOK(strings.Repeat("z", 64)+"\n"))
	if size, err := remoteFileSize(fr.cfg(), "a1", "empty.bin"); err != nil || size != 0 {
		t.Errorf("0 字节的文件大小应为 0,实际 size=%d err=%v", size, err)
	}
	if sha, err := remoteFileSHA256(fr.cfg(), "a1", "empty.bin", 0); err == nil || sha != "" {
		t.Errorf("64 个非十六进制字符不应被当成 SHA256,实际 %q err=%v", sha, err)
	}

	fr, _ = opsRelay(t, "windows/amd64", opsReply{errMsg: "merge boom", stderr: "disk full"}, opsReply{errMsg: "sha boom"})
	if _, err := remoteFileSize(fr.cfg(), "a1", "big.bin"); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("任务失败应带远端原因,实际 err=%v", err)
	}
	if _, err := remoteFileSHA256(fr.cfg(), "a1", "big.bin", 0); err == nil || !strings.Contains(err.Error(), "sha boom") {
		t.Errorf("任务失败应带远端原因,实际 err=%v", err)
	}

	fr, _ = opsRelay(t, "windows/amd64", opsOK("NOTFOUND\r\n"), opsOK("NOTFOUND\r\n"))
	if _, err := remoteFileSize(fr.cfg(), "a1", "nope.bin"); !errors.Is(err, errRemoteNotFound) {
		t.Errorf("远端文件不存在应是 errRemoteNotFound,实际 err=%v", err)
	}
	if _, err := remoteFileSHA256(fr.cfg(), "a1", "nope.bin", 0); !errors.Is(err, errRemoteNotFound) {
		t.Errorf("远端文件不存在应是 errRemoteNotFound,实际 err=%v", err)
	}
}

// Relay 拒收任务(类型不支持之类)是结构性失败,不该整文件重传——修前对真实 Linux Agent 重传了两轮 57MB。
func TestRelayRejectionIsNotRetried(t *testing.T) {
	err := fmt.Errorf("下发合并命令失败: %w", errors.New("/api/tasks: agent a1 不支持任务类型 powershell"))
	if isRetryableXferErr(err) {
		t.Errorf("Relay 拒收任务不应重试(重传一遍还是会被拒)")
	}
	err = fmt.Errorf("合并失败: %s%w", "MERGE_FAIL partsdir=/x notfound", errXferStructural)
	if isRetryableXferErr(err) {
		t.Errorf("MERGE_FAIL 不应重试")
	}
	if !isRetryableXferErr(errors.New("HTTP 502: WS写失败 connection reset")) {
		t.Errorf("网络类错误仍应可重试")
	}
}

// 平台查不到(Agent 不在线)时不在上传开始后才失败:一开始就停,一个字节都不传。
func TestChunkedUploadStopsWhenPlatformUnknown(t *testing.T) {
	fr, _ := opsRelay(t, "", opsOK("x"))
	err := fileUploadChunked(fr.cfg(), "ghost", "testdata/none.bin", "big.bin", 60*1024*1024)
	if err == nil || !strings.Contains(err.Error(), "平台") {
		t.Errorf("平台查不到应在开头就报错,实际 err=%v", err)
	}
}

// 合并那一步的失败分三类:远端脚本报 MERGE_FAIL(结构性,重传一遍还是这样)、任务发出去了但失败 /
// 超时(可重试——分片还在目标机上,重试那一轮断点续传)、任务没发出去(Relay 拒收之类,结构性)。
// 修前不看任务成败,失败一律报「合并完成但未获取到 SHA256」并被当成可重试。
func TestMergeFailureClassifiesHonestly(t *testing.T) {
	for _, c := range []struct {
		name, stdout, want string
		err                error
		structural         bool
	}{
		{"远端脚本报 MERGE_FAIL", "noise\r\nMERGE_FAIL parts=2/5 partsdir=/x\r\n", "MERGE_FAIL parts=2/5 partsdir=/x",
			errTaskFailed("MERGE_FAIL parts=2/5 partsdir=/x: exit exit status 1"), true},
		{"任务超时", "", "等待任务 t1 的结果超时", errWaitTimeout("等待任务 t1 的结果超时"), false},
		{"任务失败但没有 MERGE_FAIL", "boom", "boom", errTaskFailed("boom"), false},
		{"Relay 拒收", "", "不支持任务类型", fmt.Errorf("/api/tasks: agent a1 不支持任务类型 script"), true},
	} {
		err := mergeFailure(c.stdout, c.err)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 错误应带「%s」,实际 %v", c.name, c.want, err)
			continue
		}
		if got := errors.Is(err, errXferStructural); got != c.structural {
			t.Errorf("%s: 结构性失败应为 %v,实际 %v(%v)", c.name, c.structural, got, err)
		}
		if got := isRetryableXferErr(err); got == c.structural {
			t.Errorf("%s: 可重试应为 %v,实际 %v(%v)", c.name, !c.structural, got, err)
		}
	}
}

// 只认单独一行的「MERGE_OK <64 位小写十六进制>」(修前取 MERGE_OK 后面的任意文本当远端哈希)。
func TestExtractSHAFromOutputIsStrict(t *testing.T) {
	if got := extractSHAFromOutput("merging\r\nMERGE_OK " + fakeSHA + "\r\n"); got != fakeSHA {
		t.Errorf("应取到 %s,实际 %q", fakeSHA, got)
	}
	for _, bad := range []string{
		"MERGE_OK not-a-hash", "MERGE_OK " + strings.ToUpper(fakeSHA), "MERGE_OK  " + fakeSHA + " extra",
		"x MERGE_OK " + fakeSHA, fakeSHA, "MERGE_FAIL parts=1/3", "",
	} {
		if got := extractSHAFromOutput(bad); got != "" {
			t.Errorf("%q 不含合格的 MERGE_OK 行,应返回空串,实际 %q", bad, got)
		}
	}
}

// 探测输出的解析:取第一行有效的;是目录 / 不是哈希都不是「成功」。
func TestParseRemoteProbeOutput(t *testing.T) {
	if n, err := parseRemoteSize("12\r\n34\r\n"); err != nil || n != 12 {
		t.Errorf("应取第一行有效的大小 12,实际 %d %v", n, err)
	}
	if _, err := parseRemoteSize("NOTFILE\r\n"); err == nil || errors.Is(err, errRemoteNotFound) {
		t.Errorf("是个目录应报错且不是「不存在」,实际 %v", err)
	}
	if _, err := parseRemoteSize(""); err == nil {
		t.Error("空输出不应解析成功")
	}
	if s, err := parseRemoteSHA("  " + fakeSHA + "\r\n"); err != nil || s != fakeSHA {
		t.Errorf("应取到 %s,实际 %q %v", fakeSHA, s, err)
	}
	if _, err := parseRemoteSHA(strings.ToUpper(fakeSHA) + "\r\n"); err == nil {
		t.Error("大写的 64 位十六进制不是脚本会输出的形式,不应被接受")
	}
}
