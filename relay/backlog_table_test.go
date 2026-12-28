package main

import (
	"testing"
	"time"
)

// backlog 表的单元用例。定时器换成假的:记下要等多久、到点做什么,由测试决定什么时候触发。

// fakeTimers 不真正起定时器:按顺序记下每次武装的时长与回调。
type fakeTimers struct {
	armed []time.Duration
	fns   []func()
}

func (f *fakeTimers) after(d time.Duration, fn func()) *time.Timer {
	f.armed = append(f.armed, d)
	f.fns = append(f.fns, fn)
	return nil
}

// fireLast 触发最近一次武装的回调(更早的被 Stop 掉了,不该再跑)。
func (f *fakeTimers) fireLast() {
	if len(f.fns) == 0 {
		panic("没有武装过定时器")
	}
	f.fns[len(f.fns)-1]()
}

func newFakeBacklog() (*backlogTable, *fakeTimers) {
	b := newBacklogTable()
	ft := &fakeTimers{}
	b.after = ft.after
	return b, ft
}

func TestBacklogTableBackoffDoublesAndCaps(t *testing.T) {
	b, ft := newFakeBacklog()
	for i := 0; i < 7; i++ {
		b.poolFull("a", func() {})
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	for i := range want {
		if ft.armed[i] != want[i] {
			t.Fatalf("第 %d 次连续被拒之后应等 %v,实际 %v(全部:%v)", i+1, want[i], ft.armed[i], ft.armed)
		}
	}
	if !b.isRefused("a") || b.isRefused("b") {
		t.Fatal("只有 a 在被拒状态")
	}

	// 空出一个位置:退避归零——下一次再被拒又从 1s 起
	b.slotFreed("a")
	b.poolFull("a", func() {})
	if last := ft.armed[len(ft.armed)-1]; last != time.Second {
		t.Fatalf("有过空位之后再被拒,应重新从 1s 起,实际 %v", last)
	}
}

func TestBacklogTableCreditsAreOnlyEarnedWhileRefused(t *testing.T) {
	b, _ := newFakeBacklog()
	b.slotFreed("a")
	if b.take("a") {
		t.Fatal("没被拒过的 Agent 不该有凭据")
	}
	b.poolFull("a", func() {})
	if b.take("a") {
		t.Fatal("刚被拒:凭据应清零")
	}
	b.slotFreed("a")
	b.slotFreed("a")
	first, second := b.take("a"), b.take("a")
	if !first || !second {
		t.Fatal("空出两个位置应有两个凭据")
	}
	if b.take("a") {
		t.Fatal("凭据用完了还让投")
	}
	b.giveBack("a")
	if !b.take("a") {
		t.Fatal("还回去的凭据应能再用")
	}

	// 手上还有凭据的时候又被拒:凭据要清零(池子是满的,之前的空位已经被别人占了)
	b.slotFreed("a")
	b.slotFreed("a")
	b.poolFull("a", func() {})
	if b.take("a") {
		t.Fatal("被拒的时候凭据应清零")
	}
}

func TestBacklogTableCreditsAreCapped(t *testing.T) {
	b, _ := newFakeBacklog()
	b.poolFull("a", func() {})
	for i := 0; i < backlogMaxCredits+10; i++ {
		b.slotFreed("a")
	}
	n := 0
	for b.take("a") {
		n++
	}
	if n != backlogMaxCredits {
		t.Fatalf("凭据应封顶在 %d,实际拿了 %d 个", backlogMaxCredits, n)
	}
}

func TestBacklogTableProbeGrantsOneCredit(t *testing.T) {
	b, _ := newFakeBacklog()
	b.poolFull("a", func() {})
	b.probe("a")
	if !b.take("a") {
		t.Fatal("探测到点应有一个凭据")
	}
	if b.take("a") {
		t.Fatal("探测只给一个")
	}
}

func TestBacklogTableSettleResetForget(t *testing.T) {
	b, ft := newFakeBacklog()
	b.poolFull("a", func() {})
	b.slotFreed("a")
	b.settle("a") // 待补的都补完了
	if b.isRefused("a") || b.take("a") {
		t.Fatal("退出被拒状态之后不该再有凭据")
	}

	b.poolFull("a", func() {})
	b.reset("a") // 重连
	if b.isRefused("a") || b.take("a") {
		t.Fatal("重连之后应清掉被拒状态")
	}
	b.poolFull("a", func() {})
	if last := ft.armed[len(ft.armed)-1]; last != time.Second {
		t.Fatalf("重连之后再被拒,应从 1s 起,实际 %v", last)
	}

	b.forget("a") // 下线
	if b.isRefused("a") {
		t.Fatal("下线之后不该留在表里")
	}
	b.mu.Lock()
	left := len(b.agents)
	b.mu.Unlock()
	if left != 0 {
		t.Fatalf("下线的 Agent 应从表里删掉,还剩 %d 条", left)
	}
}

func TestBacklogTableNilIsInert(t *testing.T) {
	var b *backlogTable
	b.slotFreed("a")
	b.poolFull("a", func() { t.Fatal("nil 表不该武装定时器") })
	if b.take("a") || b.isRefused("a") {
		t.Fatal("nil 表不该给凭据 / 不该说被拒")
	}
	b.giveBack("a")
	b.probe("a")
	b.settle("a")
	b.reset("a")
	b.forget("a")
}

func TestBacklogTableZeroValueArmsARealTimer(t *testing.T) {
	// 零值(after 为 nil)也要能工作:回落到 time.AfterFunc
	b := &backlogTable{}
	fired := make(chan struct{}, 1)
	b.poolFull("a", func() { fired <- struct{}{} })
	b.mu.Lock()
	armed := b.agents["a"].timer != nil
	b.mu.Unlock()
	if !armed {
		t.Fatal("零值的表也应武装真实定时器")
	}
	select {
	case <-fired:
	case <-time.After(3 * time.Second):
		t.Fatal("真实定时器没有触发")
	}
}
