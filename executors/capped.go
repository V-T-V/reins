package executors

import (
	"bytes"
	"fmt"

	"github.com/V-T-V/reins/proto"
)

// maxCaptureBytes 单条流(stdout / stderr 各算)在结果里最多保留的字节数。
//
// 结果帧要经 Agent → Relay 的控制连接,Relay 读它有上限(32 MiB);进程打印多少,结果帧就多大——
// 一条 stdout 40 MiB 的命令会让 Relay 断开这条连接(2026-12-27 真机实测:结果丢了,任务卡在 acknowledged,
// 5 分钟后被重投,Agent 把缓存里那份超大结果再发一次、又断,直到投递次数用完)。先在这里封顶:Agent 的内存
// 不跟着输出涨,结果里只留开头一段,末尾一行说明。序列化之后仍可能超上限的(转义膨胀、截图 / 文件这类
// 结构化数据)由 Agent 发送前的 fitResult 兜底。
const maxCaptureBytes = 8 << 20

// cappedBuffer bytes.Buffer 的带上限版本:保留前 limit 字节,之后的只计数。
// Write 永远回「全收了」——短写 / 报错会被 exec 当成管道坏了,把子进程杀掉。
type cappedBuffer struct {
	buf     bytes.Buffer
	limit   int
	dropped int64
}

func newCappedBuffer(limit int) *cappedBuffer { return &cappedBuffer{limit: limit} }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	room := b.limit - b.buf.Len()
	switch {
	case room <= 0:
		b.dropped += int64(len(p))
	case len(p) > room:
		b.buf.Write(p[:room])
		b.dropped += int64(len(p) - room)
	default:
		b.buf.Write(p)
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }
func (b *cappedBuffer) Len() int       { return b.buf.Len() }

// Dropped 丢掉了多少字节;Total 完整长度(保留 + 丢弃)。
func (b *cappedBuffer) Dropped() int64  { return b.dropped }
func (b *cappedBuffer) Total() int64    { return int64(b.buf.Len()) + b.dropped }
func (b *cappedBuffer) Truncated() bool { return b.dropped > 0 }

// truncationNote 追加在被截的那条流末尾的一行说明(人看得见的那一半;机器看的那一半是 TaskResult 的
// truncated / stdout_bytes / stderr_bytes)。
func truncationNote(kept, total int64) string {
	return fmt.Sprintf("\r\n[reins] 输出超过 %d MiB,已截断:只保留开头 %d 字节(完整输出 %d 字节)\r\n", maxCaptureBytes>>20, kept, total)
}

// captureDrops 一次执行里 stdout / stderr 各丢掉了多少字节。
type captureDrops struct {
	stdout int64
	stderr int64
}

// applyTruncation 把采集时丢掉的字节写进结果:末尾一行说明 + truncated / *_bytes 字段(完整长度;没截的不写)。
func applyTruncation(r *proto.TaskResult, drops captureDrops) {
	if drops.stdout > 0 {
		total := int64(len(r.Stdout)) + drops.stdout
		r.Stdout += truncationNote(int64(len(r.Stdout)), total)
		r.StdoutBytes = total
	}
	if drops.stderr > 0 {
		total := int64(len(r.Stderr)) + drops.stderr
		r.Stderr += truncationNote(int64(len(r.Stderr)), total)
		r.StderrBytes = total
	}
	r.Truncated = drops.stdout > 0 || drops.stderr > 0
}
