package executors

import (
	"bytes"
	"strings"
	"testing"
)

// 第五轮第四十一批:采集封顶的两个零件(cappedBuffer、stdoutTee 的保留上限)。

// TestCappedBufferKeepsTheHeadAndCountsTheRest 保留前 limit 字节、丢弃的只计数;Write 永远回「全收了」。
func TestCappedBufferKeepsTheHeadAndCountsTheRest(t *testing.T) {
	b := newCappedBuffer(10)
	for _, s := range []string{"12345", "678", "90abcd", "ef"} {
		n, err := b.Write([]byte(s))
		if err != nil || n != len(s) {
			t.Fatalf("Write(%q) = %d, %v;必须回「全收了」——短写 / 报错会让 exec 当管道坏了、把子进程杀掉", s, n, err)
		}
	}
	if got := b.String(); got != "1234567890" {
		t.Errorf("保留的应当是开头 10 字节,得到 %q", got)
	}
	if b.Len() != 10 {
		t.Errorf("Len = %d,期望 10", b.Len())
	}
	if b.Dropped() != 6 {
		t.Errorf("丢弃 6 字节(abcd + ef),得到 %d", b.Dropped())
	}
	if b.Total() != 16 {
		t.Errorf("完整长度 16,得到 %d", b.Total())
	}
	if !b.Truncated() {
		t.Errorf("应当标记为截断过")
	}
	small := newCappedBuffer(10)
	_, _ = small.Write([]byte("abc"))
	if small.Truncated() || small.Dropped() != 0 || small.Total() != 3 || small.String() != "abc" {
		t.Errorf("上限以内:truncated=%v dropped=%d total=%d", small.Truncated(), small.Dropped(), small.Total())
	}
	// 一次写就超过上限
	one := newCappedBuffer(4)
	n, err := one.Write([]byte("abcdefgh"))
	if n != 8 || err != nil || one.String() != "abcd" || one.Dropped() != 4 {
		t.Errorf("一次写超上限:n=%d err=%v kept=%q dropped=%d", n, err, one.String(), one.Dropped())
	}
}

// TestTruncationNoteIsOneVisibleLine 说明是一行人看得懂的话,带完整长度与保留长度。
func TestTruncationNoteIsOneVisibleLine(t *testing.T) {
	note := truncationNote(100, 250)
	for _, want := range []string{"[reins]", "截断", "250", "100"} {
		if !strings.Contains(note, want) {
			t.Errorf("说明里应当有 %q:%q", want, note)
		}
	}
	if strings.Count(strings.TrimSpace(note), "\n") != 0 {
		t.Errorf("说明应当是一行:%q", note)
	}
}

// TestStdoutTeeKeepsOnlyTheHeadButStreamsEverything 结果里只留开头 keep 字节;旁路外送(progress)一个字节都不少。
func TestStdoutTeeKeepsOnlyTheHeadButStreamsEverything(t *testing.T) {
	var kept bytes.Buffer
	var streamed strings.Builder
	tee := newStdoutTeeKeeping(&kept, func(_, message string, _ int) { streamed.WriteString(message) }, 8)
	for _, s := range []string{"abcde", "fghij"} {
		if _, err := tee.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	tee.Close()
	if kept.String() != "abcdefgh" {
		t.Errorf("结果里只该留开头 8 字节,得到 %q", kept.String())
	}
	if tee.Dropped() != 2 {
		t.Errorf("丢弃 2 字节,得到 %d", tee.Dropped())
	}
	if streamed.String() != "abcdefghij" {
		t.Errorf("旁路外送应当是完整的 10 字节,得到 %q", streamed.String())
	}
}

// TestStdoutTeeWithoutLimitIsUnchanged 不设上限的 tee 行为不变(既有的调用方与用例)。
func TestStdoutTeeWithoutLimitIsUnchanged(t *testing.T) {
	var buf bytes.Buffer
	tee := newStdoutTee(&buf, nil)
	_, _ = tee.Write([]byte(strings.Repeat("z", 1000)))
	if buf.Len() != 1000 || tee.Dropped() != 0 {
		t.Errorf("不设上限时应当全部保留:kept=%d dropped=%d", buf.Len(), tee.Dropped())
	}
}
