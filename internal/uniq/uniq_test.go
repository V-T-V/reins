package uniq

import (
	"sync"
	"testing"
	"time"
)

// pinClock 把取时间的函数钉在 clock 上(测试里改 clock 就是拨时钟),收尾还原。
func pinClock(t *testing.T, clock *int64) {
	t.Helper()
	now = func() time.Time { return time.Unix(0, *clock) }
	t.Cleanup(func() { now = time.Now })
}

// TestNanoFollowsTheClockThenKeepsCounting 时钟在走就取时钟的值;时钟不动、回拨时继续往上数,绝不重复。
func TestNanoFollowsTheClockThenKeepsCounting(t *testing.T) {
	// 起点放到「将来」:前面别的用例已经把 last 推到了真实时间附近,取一个一定更大的值
	base := time.Now().Add(time.Hour).UnixNano()
	clock := base
	pinClock(t, &clock)
	if got := Nano(); got != base {
		t.Fatalf("时钟在前进时应取时钟的值:应 %d,实际 %d", base, got)
	}
	// 时钟不动(Windows 上连续调用同值):每个恰好多 1
	for i := int64(1); i <= 10000; i++ {
		if got := Nano(); got != base+i {
			t.Fatalf("时钟不动时第 %d 次应得 %d,实际 %d", i, base+i, got)
		}
	}
	// 时钟回拨:继续往上数
	clock = base - int64(time.Hour)
	for i := int64(1); i <= 100; i++ {
		if got := Nano(); got != base+10000+i {
			t.Fatalf("时钟回拨后第 %d 次应得 %d,实际 %d", i, base+10000+i, got)
		}
	}
	// 时钟重新走到前头:跟着时钟走
	clock = base + 5_000_000_000
	if got := Nano(); got != clock {
		t.Fatalf("时钟超过已发出的最大值时应取时钟的值:应 %d,实际 %d", clock, got)
	}
}

// TestNanoIsUniqueUnderConcurrency 真实时钟下并发调用:每个值都不重复。
func TestNanoIsUniqueUnderConcurrency(t *testing.T) {
	now = time.Now
	const workers, each = 32, 2000
	seen := make(map[int64]bool, workers*each)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]int64, each)
			for i := range local {
				local[i] = Nano()
			}
			mu.Lock()
			for _, v := range local {
				seen[v] = true
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(seen) != workers*each {
		t.Fatalf("%d 次调用应得到 %d 个不同的值,实际 %d 个", workers*each, workers*each, len(seen))
	}
}
