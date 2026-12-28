package main

import (
	"errors"
	"log"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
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

// inFlightStatus 任务算不算在途:发出去了、还没结束。
func inFlightStatus(status string) bool {
	return status == StatusDispatched || status == StatusAcknowledged
}

// pendingTasksFor 某 Agent 名下 pending 的任务。
func (r *Relay) pendingTasksFor(agentID string) []StoredTask {
	if r.store == nil {
		return nil
	}
	pending, err := r.store.ListTasksByStatus(StatusPending)
	if err != nil {
		log.Printf("[task] 查询 pending 任务失败: %v", err)
		return nil
	}
	var mine []StoredTask
	for _, t := range pending {
		if t.Request.AgentID == agentID {
			mine = append(mine, t)
		}
	}
	return mine
}

// taskPassesGate 租户中央闸的判据:租户任务只经同租户连接投递;admin 域(没有租户)的任务不受限。
// 下发前的检查(deliverTask)与补投挑任务(pumpPending)共用这一条——写两份的话,滤掉的和放行的会对不上。
func taskPassesGate(t StoredTask, conn *wsConn) bool {
	return t.Tenant == "" || (conn != nil && conn.tenant == t.Tenant)
}

// errTaskNotWritten 任务帧没写出去(连接不行了)。补投据此区分两种失败:这种该停下等重连
// (后面的同样写不出去),别的(这一条任务过不了这条连接)该跳过去看下一个。
var errTaskNotWritten = errors.New("任务帧没写出去")

// undoDispatch 帧没写出去:这次投递不算——状态回 pending,在途减回去(在途是在写帧之前加的)。
func (r *Relay) undoDispatch(task proto.TaskRequest) {
	if r.store == nil {
		return
	}
	r.store.UpdateTaskStatus(task.TaskID, StatusPending)
	r.agents.DecInFlight(task.AgentID)
}

// pumpPending 给被拒的 Agent 补投 pending 的任务:有凭据才投,一个凭据投一个。
//   - 租户与这条连接不符的任务(Agent 被改绑之后旧租户留下的)过不了中央闸:挑任务时就滤掉,
//     不占凭据、也不拿它反复地试;滤完没有要补的就退出被拒状态——否则它永远挡在队首;
//   - 帧没写出去(连接不行了):停下等重连,退避探测兜底(连接没断干净、也不重连的情况);
//   - 别的失败(超过最大投递次数 / 已终态):这一条不再挡后面的,凭据还回去;
//   - 输给了并发的另一条投递路径(结果触发的补投 / 探测 / 取消处理):凭据没花出去,还回去接着看下一个。
//
// 并发安全:deliverTask 里的 CAS 只放一个调用方投同一条任务。
func (r *Relay) pumpPending(agentID string) {
	if r.store == nil {
		return
	}
	conn := r.agents.Conn(agentID)
	if conn == nil {
		return // 离线:等它重连时 dispatchPendingTasks
	}
	var mine []StoredTask
	for _, t := range r.pendingTasksFor(agentID) {
		if !taskPassesGate(t, conn) {
			continue
		}
		mine = append(mine, t)
	}
	if len(mine) == 0 {
		r.backlog.settle(agentID)
		return
	}
	for _, t := range mine {
		if !r.backlog.take(agentID) {
			return
		}
		delivered, err := r.deliverTask(conn, t.Request)
		if err == nil {
			if !delivered {
				r.backlog.giveBack(agentID)
			}
			continue
		}
		if errors.Is(err, errTaskNotWritten) {
			log.Printf("[task] 补投 task=%s 没写出去,先停: %v", t.Request.TaskID, err)
			r.backlog.poolFull(agentID, func() { r.retryPending(agentID) })
			return
		}
		r.backlog.giveBack(agentID)
	}
}

// pumpIfRefused 只有被拒状态的 Agent 才需要别人替它补投(平时任务在提交路径上直接下发)。
func (r *Relay) pumpIfRefused(agentID string) {
	if r.backlog.isRefused(agentID) {
		r.pumpPending(agentID)
	}
}

// retryPending 探测到点了:按一个凭据补投。
func (r *Relay) retryPending(agentID string) {
	r.backlog.probe(agentID)
	r.pumpPending(agentID)
}
