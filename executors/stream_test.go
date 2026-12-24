package executors

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// idleInterval 让 pump 实际上不出手:要外送就显式 Close,断言不依赖时序。
const idleInterval = time.Hour

// streamedChunk 执行器级测试收下的一块外送(step / 内容 / 到达时刻)。
type streamedChunk struct {
	step, msg string
	pct       int
}

func msgs(cs []streamedChunk) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.msg
	}
	return out
}

// recorder 收下外送的块;delay 模拟慢链路(每帧同步写占用的时间)。
type recorder struct {
	mu     sync.Mutex
	chunks []string
	delay  time.Duration
}

func (r *recorder) progress(step, msg string, pct int) {
	time.Sleep(r.delay)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chunks = append(r.chunks, msg)
}

func (r *recorder) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.chunks, "")
}

func (r *recorder) lens() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, len(r.chunks))
	for i, c := range r.chunks {
		out[i] = len(c)
	}
	return out
}

// newTestTee 建 tee 并登记 Cleanup(Close):测试中途失败也停掉 pump。
func newTestTee(t *testing.T, interval, delay time.Duration) (*bytes.Buffer, *stdoutTee, *recorder) {
	t.Helper()
	buf := &bytes.Buffer{}
	rec := &recorder{delay: delay}
	tee := newStdoutTeeEvery(buf, rec.progress, interval)
	t.Cleanup(tee.Close)
	return buf, tee, rec
}

func writeChunks(tee *stdoutTee, input string, step int) {
	for i := 0; i < len(input); i += step {
		end := min(i+step, len(input))
		if _, err := tee.Write([]byte(input[i:end])); err != nil {
			panic(err)
		}
	}
}

// waitFor 每 2ms 轮询一次直到 cond 成立;deadline 之前不成立就 Fatal。
func waitFor(t *testing.T, deadline time.Duration, cond func() bool) {
	t.Helper()
	until := time.Now().Add(deadline)
	for !cond() {
		if time.Now().After(until) {
			t.Fatal("等待条件超时")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestStdoutTeeResultUnchanged 结果里的字节与写进去的逐字节相同——流式外送只是旁路。
func TestStdoutTeeResultUnchanged(t *testing.T) {
	input := "a\r\nbb\n\nccc\x00中\n" // CRLF / 空行 / 无尾换行 / NUL / 多字节
	for _, step := range []int{1, 2, 3, 5, 1000} {
		buf, tee, _ := newTestTee(t, idleInterval, 0)
		writeChunks(tee, input, step)
		tee.Close()
		if got := buf.String(); got != input {
			t.Errorf("step=%d: 结果被改动了\n got=%q\nwant=%q", step, got, input)
		}
	}
}

// TestStdoutTeeSmallWritesWaitForTick 不到一块的输出不由 Write 外送(等下一拍);
// progress 是同步网络写,在 stdout 拷贝 goroutine 里调会拖住子进程。
func TestStdoutTeeSmallWritesWaitForTick(t *testing.T) {
	_, tee, rec := newTestTee(t, idleInterval, 0)
	writeChunks(tee, "short\n", 2)
	time.Sleep(20 * time.Millisecond)
	if n := len(rec.lens()); n != 0 {
		t.Fatalf("tick 之前不应外送,实际 %d 块", n)
	}
	tee.Close()
	if got := rec.all(); got != "short\n" {
		t.Fatalf("Close 应补送全部内容,实际 %q", got)
	}
}

// TestStdoutTeeSlowLinkDoesNotStallWriter 链路慢(每帧 300ms)也不拖住 Write。
func TestStdoutTeeSlowLinkDoesNotStallWriter(t *testing.T) {
	_, tee, _ := newTestTee(t, idleInterval, 300*time.Millisecond)
	tee.budget = 100 * time.Millisecond                 // pump 那一拍早些收手,不让测试多等
	data := bytes.Repeat([]byte("x"), 3*streamMaxChunk) // 超过单块上限,会催 pump 外送
	for i := 0; i < 10; i++ {
		start := time.Now()
		tee.Write(data)
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Fatalf("第 %d 次 Write 耗时 %v:外送不应发生在 Write 里", i, d)
		}
	}
}

// TestStdoutTeePumpDeliversSparseLines 稀疏输出:每一行在 interval 之内到达,不用等下一行。
func TestStdoutTeePumpDeliversSparseLines(t *testing.T) {
	_, tee, rec := newTestTee(t, 5*time.Millisecond, 0)
	tee.Write([]byte("first\n"))
	waitFor(t, time.Second, func() bool { return rec.all() == "first\n" })
	tee.Write([]byte("second\n"))
	waitFor(t, time.Second, func() bool { return rec.all() == "first\nsecond\n" })
}

// TestStdoutTeeCloseFlushesTailInOrder 残片在 Close 时补送;外送内容按顺序拼起来等于输入。
func TestStdoutTeeCloseFlushesTailInOrder(t *testing.T) {
	buf, tee, rec := newTestTee(t, idleInterval, 0)
	input := "one\r\ntwo\n\r\nlast-no-newline"
	writeChunks(tee, input, 3)
	tee.Close()
	if got := rec.all(); got != input {
		t.Fatalf("外送内容拼起来应等于输入:\n got=%q\nwant=%q", got, input)
	}
	if got := buf.String(); got != input {
		t.Fatalf("结果被改动了:\n got=%q\nwant=%q", got, input)
	}
}

// TestStdoutTeeBigOutputCutAtNewlines 攒多了按块切:每块不超过上限,要切就切在换行处。
func TestStdoutTeeBigOutputCutAtNewlines(t *testing.T) {
	line := strings.Repeat("a", 3*1024-1) + "\n"
	input := strings.Repeat(line, 4) // 12KB:一块放得下两行
	_, tee, rec := newTestTee(t, idleInterval, 0)
	tee.Write([]byte(input))
	tee.Close()
	if got := rec.all(); got != input {
		t.Fatalf("外送内容拼起来应等于输入:长度 %d / %d", len(got), len(input))
	}
	want := []int{2 * len(line), 2 * len(line)}
	if lens := rec.lens(); fmt.Sprint(lens) != fmt.Sprint(want) {
		t.Fatalf("应按 [两行, 两行] 切成两块,实际各块长度 %v", lens)
	}
}

// TestStdoutTeeOverlongLineHardCut 单行超过上限:找不到换行就硬切,不憋到最后。
func TestStdoutTeeOverlongLineHardCut(t *testing.T) {
	input := strings.Repeat("x", 2*streamMaxChunk+100)
	_, tee, rec := newTestTee(t, idleInterval, 0)
	tee.Write([]byte(input))
	tee.Close()
	want := []int{streamMaxChunk, streamMaxChunk, 100}
	if lens := rec.lens(); fmt.Sprint(lens) != fmt.Sprint(want) {
		t.Fatalf("应硬切成 %v 三块,实际 %v", want, lens)
	}
}

// TestStdoutTeePendingCappedKeepsNewest 链路卡住时没送出去的封顶:丢最旧的,
// 留下的是输入的最后一段、从整行开始;结果不受影响。
func TestStdoutTeePendingCappedKeepsNewest(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&sb, "line-%05d\n", i) // 约 220KB
	}
	input := sb.String()
	buf, tee, rec := newTestTee(t, idleInterval, 0)
	tee.Write([]byte(input))
	tee.Close()
	got := rec.all()
	if len(got) == 0 || len(got) > streamMaxPending {
		t.Fatalf("留下的应在 (0, %d] 字节之内,实际 %d", streamMaxPending, len(got))
	}
	if !strings.HasSuffix(input, got) {
		t.Fatal("留下的应是输入的最后一段(连续、按序)")
	}
	if !strings.HasPrefix(got, "line-") {
		t.Fatalf("应从整行开始,实际开头 %q", got[:min(len(got), 16)])
	}
	if buf.String() != input {
		t.Fatal("结果里的字节不应受影响")
	}
}

// TestStdoutTeeCloseRespectsSendBudget 慢链路:收尾送几块就到时间预算,不再拖住结果;
// 没送出的不影响结果。直接构造不带 pump 的 tee,块数不与 pump 的那一拍抢。
func TestStdoutTeeCloseRespectsSendBudget(t *testing.T) {
	buf := &bytes.Buffer{}
	rec := &recorder{delay: 40 * time.Millisecond}
	tee := &stdoutTee{buf: buf, progress: rec.progress, interval: idleInterval, budget: 250 * time.Millisecond}
	input := bytes.Repeat([]byte("x"), streamMaxPending) // 8 块
	tee.Write(input)
	tee.Close()
	// 每块 40ms:正常是第 7 块之后(280ms)超出 250ms;机器再忙也不该一块都不送或全部送完
	if n := len(rec.lens()); n < 3 || n > 7 {
		t.Fatalf("预算 250ms、每块 40ms:应在第 3 ~ 7 块之间停,实际送了 %d 块", n)
	}
	if buf.String() != string(input) {
		t.Fatal("结果里的字节不应受影响")
	}
}

// TestStdoutTeePumpStopsOnClose Close 之后 pump goroutine 退出。
func TestStdoutTeePumpStopsOnClose(t *testing.T) {
	_, tee, _ := newTestTee(t, time.Millisecond, 0)
	tee.Close()
	select {
	case <-tee.stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Close 之后 pump 没有退出")
	}
}

// TestStdoutTeeNoProgressIsPlainBuffer 没有 progress 回调时就是普通缓冲。
func TestStdoutTeeNoProgressIsPlainBuffer(t *testing.T) {
	var buf bytes.Buffer
	tee := newStdoutTee(&buf, nil)
	tee.Write([]byte("a\nb"))
	tee.Close()
	if buf.String() != "a\nb" || tee.pending != nil || tee.wake != nil {
		t.Fatalf("无回调时不应缓存任何待外送内容、也不该起 pump: buf=%q pending=%q", buf.String(), tee.pending)
	}
}

// TestStdoutTeeConcurrentWrites 多个写者 + 高频 pump:外送内容始终是结果的连续后缀
// (只可能从最旧处丢,不会乱序);给 -race 跑。
func TestStdoutTeeConcurrentWrites(t *testing.T) {
	buf, tee, rec := newTestTee(t, time.Millisecond, 0)
	data := bytes.Repeat([]byte("z"), 25*1024)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				tee.Write(data)
			}
		}()
	}
	wg.Wait()
	tee.Close()
	got := rec.all()
	if len(got) == 0 || !strings.HasSuffix(buf.String(), got) {
		t.Fatalf("外送内容应是结果的连续后缀:结果 %d 字节,外送 %d 字节", buf.Len(), len(got))
	}
}
