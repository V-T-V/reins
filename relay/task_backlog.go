package main

import (
	"sync"
	"time"
)

// backlog:Agent 拒收(pool_full)之后,它名下 pending 的任务什么时候补投、补投几个。
//
// Relay 不知道 Agent 的工作池有多大(协议里没有这个数),只能靠信号:
//   - Agent 每结束一个任务(结果 / 取消)就空出一个位置 → 记一个凭据,立刻补投一个;
//   - Agent 说池满 → 凭据清零,过一阵再探一个:间隔 1s 起,连续被拒翻倍,封顶 30s。
//
// 「被拒」状态从 Agent 说池满开始,到它名下已经没有待补的任务为止。不在被拒状态的 Agent,
// 结果不触发补投——平时任务是在提交的那条路径上直接下发的,不需要别人代劳,也就不会和
// 提交者抢同一条刚存下的任务。探测是兜底:没有「结束」信号的时候任务也不会一直卡着。
//
// 修前被拒的任务回退 pending 之后就没下文了:补投只发生在 Agent **重连**的时候。
// 真实 Relay + 真实 Agent 实测:60 个并发下发,52 个一直卡到调用方超时;
// 4 个并发加 1 个还在收尾的任务也会卡 1 个。

const (
	backlogFirstRetry = time.Second      // 第一次探测补投要等多久
	backlogMaxRetry   = 30 * time.Second // 连续被拒时探测间隔的上限
	backlogMaxCredits = 16               // 凭据上限(只是不让它无限累加;真有待补任务时早就会被拒清零)
)

type agentBacklog struct {
	refused bool          // Agent 最近说过池满,而且它名下还有任务没补出去
	credits int           // 自上次被拒以来空出来的位置数:补投一个减一个
	backoff time.Duration // 下一次探测要等多久;0 = 还没被拒过
	timer   *time.Timer
}

// backlogTable 每个 Agent 一份。零值可用;*backlogTable 为 nil 时所有方法都不做任何事
// (测试里有直接字面量构造的 Relay)。
type backlogTable struct {
	mu     sync.Mutex
	agents map[string]*agentBacklog

	// after 生产是 time.AfterFunc;测试换成不真正起定时器的版本。
	after func(d time.Duration, f func()) *time.Timer
}

func newBacklogTable() *backlogTable {
	return &backlogTable{agents: make(map[string]*agentBacklog), after: time.AfterFunc}
}

func (b *backlogTable) entry(agentID string) *agentBacklog {
	a, ok := b.agents[agentID]
	if !ok {
		if b.agents == nil {
			b.agents = make(map[string]*agentBacklog)
		}
		a = &agentBacklog{}
		b.agents[agentID] = a
	}
	return a
}

func (b *backlogTable) stopTimerLocked(a *agentBacklog) {
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
}

func (b *backlogTable) clearLocked(a *agentBacklog) {
	a.refused = false
	a.credits = 0
	a.backoff = 0
	b.stopTimerLocked(a)
}

// isRefused:Agent 是不是在被拒状态(它名下可能还有等着补投的任务)。
func (b *backlogTable) isRefused(agentID string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a, ok := b.agents[agentID] // 没被拒过的 Agent 不在表里
	return ok && a.refused
}

// slotFreed:Agent 结束了一个任务。被拒状态下这才意味着一个位置空出来了——记一个凭据,
// 取消还没到的探测(现在就能补投)。
func (b *backlogTable) slotFreed(agentID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a, ok := b.agents[agentID]
	if !ok || !a.refused {
		return
	}
	if a.credits < backlogMaxCredits {
		a.credits++
	}
	a.backoff = 0
	b.stopTimerLocked(a)
}

// poolFull:Agent 说池满——进入被拒状态,凭据清零,过 backoff 再探一个;连续被拒时 backoff 翻倍。
// retry 在 backoff 之后被调用(新 goroutine),应当先 probe 再补投。
func (b *backlogTable) poolFull(agentID string, retry func()) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.entry(agentID)
	a.refused = true
	a.credits = 0
	switch {
	case a.backoff == 0:
		a.backoff = backlogFirstRetry
	case a.backoff < backlogMaxRetry:
		a.backoff *= 2
		if a.backoff > backlogMaxRetry {
			a.backoff = backlogMaxRetry
		}
	}
	b.stopTimerLocked(a)
	after := b.after
	if after == nil {
		after = time.AfterFunc
	}
	a.timer = after(a.backoff, retry)
}

// take:问一个凭据。没有就返回 false(现在不该补投)。
func (b *backlogTable) take(agentID string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.entry(agentID)
	if a.credits < 1 {
		return false
	}
	a.credits--
	return true
}

// giveBack:取出来的凭据没用上(那个任务被别的路径投走了),还回去。
func (b *backlogTable) giveBack(agentID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.entry(agentID)
	if a.credits < backlogMaxCredits {
		a.credits++
	}
}

// probe:探测的时间到了——按一个凭据补投。
func (b *backlogTable) probe(agentID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.entry(agentID)
	if a.credits < 1 {
		a.credits = 1
	}
}

// settle:它名下已经没有待补的任务了——退出被拒状态。
func (b *backlogTable) settle(agentID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if a, ok := b.agents[agentID]; ok {
		b.clearLocked(a)
	}
}

// reset:Agent(重)连上了——重连时的补投不受凭据限制,之前的状态清掉。
func (b *backlogTable) reset(agentID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clearLocked(b.entry(agentID))
}

// forget:Agent 下线(或被强制断开)——停掉探测。
func (b *backlogTable) forget(agentID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if a, ok := b.agents[agentID]; ok {
		b.stopTimerLocked(a)
		delete(b.agents, agentID)
	}
}
