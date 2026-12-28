package main

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/V-T-V/reins/proto"
)

// maxResultFrame 单条结果帧(序列化后的 Envelope)的上限。
//
// Relay 读 Agent 的帧有读上限(32 MiB,见 relay/server.go 的 SetReadLimit):超了的那一帧读不完,Relay 关掉这条连接。
// 2026-12-27 真机实测:一条 stdout 约 40 MiB 的命令——结果丢了,任务卡在 acknowledged;reaper 5 分钟后回退重投,
// Agent 把幂等缓存里那份超大结果再发一次、又断,直到投递次数用完。执行器已经把 stdout / stderr 各封顶在 8 MiB
// (executors/capped.go);这里是发送前的最后一道:序列化之后仍然放不下的(转义膨胀、截图 / 文件这类结构化 data),
// 按顺序让地方——先截 stdout、再截 stderr,还放不下就放弃 data 并把结果改成失败、说明原因。
const maxResultFrame = 24 << 20

// resultFrameOverhead 信封本身(v / type / from / to / id / ts)与截断说明那几行的余量:量的时候算进去,
// 所以砍完再补说明也不会超。
const resultFrameOverhead = 1024

// frameTruncationNote 这一道截断留在流末尾的说明(执行器那一道有自己的说明,见 executors/capped.go)。
const frameTruncationNote = "\r\n[reins] 结果帧超过上限,已截断(完整长度见 truncated / stdout_bytes / stderr_bytes)\r\n"

// resultRawSize 结果里几个大字段的原始长度之和。
func resultRawSize(r *proto.TaskResult) int {
	return len(r.Stdout) + len(r.Stderr) + len(r.Data)
}

// fitResult 结果序列化后超过 maxResultFrame 时缩小到放得下。放得下的原样返回(changed=false)。
//
// 截断都从末尾截(保留开头),切口落在字符边界上;stdout / stderr 被截时在末尾留一行说明,并把这一道看到的长度
// 记进 StdoutBytes / StderrBytes(执行器已经记过的保留——那是截断前的完整长度)。返回的结果一定满足:
// 序列化后 ≤ maxResultFrame。
func fitResult(r proto.TaskResult) (proto.TaskResult, bool) {
	// 便宜的那一半:各字段加起来不到预算的 1/6 时不可能超——JSON 转义最多 6 倍(一个字节变成 \u00XX)
	if resultRawSize(&r)*6 <= maxResultFrame {
		return r, false
	}
	measure := func() int {
		b, err := json.Marshal(r)
		if err != nil {
			return 0
		}
		return len(b) + resultFrameOverhead
	}
	target := maxResultFrame - resultFrameOverhead
	if measure() <= target {
		return r, false
	}
	seenOut, seenErr := int64(len(r.Stdout)), int64(len(r.Stderr))
	cutOut, cutErr := false, false
	dropData := func() {
		n := len(r.Data)
		r.Data = nil
		r.Success = false
		r.Error = fmt.Sprintf("结果数据(%d 字节)超过单帧上限(%d MiB),没有回传;请缩小范围或改用文件传输", n, maxResultFrame>>20)
		r.Truncated = true
	}
	// 结构化数据(截图 / 文件内容)自己就放不进一帧的,先放弃它——留着它去砍 stdout / stderr 没有意义
	if len(r.Data) != 0 {
		dataOnly, _ := json.Marshal(proto.TaskResult{Data: r.Data})
		if len(dataOnly)+resultFrameOverhead > target {
			dropData()
		}
	}
	// 每次从大的那条流末尾去掉「超出量的两倍再多一点」:转义最多 6 倍,去掉两倍超出量的原文一定够;
	// 不够去的整条清空——每轮至少少一个字节,一定会停
	shrink := func() {
		over := measure() - target
		cut := 2*over + 256
		if len(r.Stdout) >= len(r.Stderr) && r.Stdout != "" {
			if cut >= len(r.Stdout) {
				r.Stdout = ""
			} else {
				r.Stdout = cutTail(r.Stdout, cut)
			}
			cutOut = true
			return
		}
		if r.Stderr == "" {
			return
		}
		if cut >= len(r.Stderr) {
			r.Stderr = ""
		} else {
			r.Stderr = cutTail(r.Stderr, cut)
		}
		cutErr = true
	}
	for measure() > target && (r.Stdout != "" || r.Stderr != "") {
		shrink()
	}
	if cutOut || cutErr {
		if cutOut {
			if r.StdoutBytes == 0 {
				r.StdoutBytes = seenOut
			}
			r.Stdout += frameTruncationNote
		}
		if cutErr {
			if r.StderrBytes == 0 {
				r.StderrBytes = seenErr
			}
			r.Stderr += frameTruncationNote
		}
		r.Truncated = true
	}
	// 流都砍空了还放不下:剩下的是放不进一帧的结构化数据
	if measure() > target && len(r.Data) != 0 {
		dropData()
	}
	return r, true
}

// cutTail 从末尾去掉 cut 字节,切口退到字符边界。
func cutTail(s string, cut int) string {
	end := len(s) - cut
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
