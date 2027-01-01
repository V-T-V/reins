package main

// 投递模块各条路径的编排(2026-12-31 Relay 架构优化 PR 4)。这里三条是变异体跑出来才补的:
// 把对应那一行改坏(上线补投一条失败就停 / 补投不认任务属于谁 / 没被拒也去翻排队清单),重构前就有的用例都没红。

import (
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// countingStore 只数「给 Agent 挑排队任务」(补投挑任务)的次数,别的原样交给背后的存储。
// 挑任务走 PendingTasksForAgent(2027-01-01 下一轮 P1 第二项;此前走 ListTasksByStatus(pending)——接缝跟着挪,
// 不挪的话数不到补投,「不该翻清单」的断言空转成恒真)。
type countingStore struct {
	TaskStore
	mu    sync.Mutex
	scans int
}

func (c *countingStore) PendingTasksForAgent(agentID string) ([]StoredTask, error) {
	c.mu.Lock()
	c.scans++
	c.mu.Unlock()
	return c.TaskStore.PendingTasksForAgent(agentID)
}

func (c *countingStore) scanCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scans
}

// rcTask 一条排队中的任务。
func rcTask(id, agentID string) proto.TaskRequest {
	return proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: agentID, Timeout: 30}
}

// TestReconnectRedispatchSkipsWhatCannotBeDeliveredAndContinues 上线补投遇到投不出去的那一条(投递次数已用完)
// 不能停:它后面的照常补投——否则队首一条 poison task 就让后面的任务在 Agent 频繁闪断时长期饥饿。
// 排队清单按任务 ID 排序(statusKey = 状态 + 任务 ID),所以让投不出去的那条排在最前面。
func TestReconnectRedispatchSkipsWhatCannotBeDeliveredAndContinues(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	a := lcOnline(t, srv, r, "rc-skip", func(string) {})
	dcCreate(t, s, rcTask("rc-a-burned", "rc-skip"), StatusPending, MaxTaskAttempts, "")
	dcCreate(t, s, rcTask("rc-b-second", "rc-skip"), StatusPending, 0, "")
	dcCreate(t, s, rcTask("rc-c-third", "rc-skip"), StatusPending, 0, "")

	r.dispatcher().OnConnect("rc-skip")

	waitBacklog(t, "队首那一条之后的两条没有补投到", 3*time.Second, func() bool {
		return a.received("rc-b-second") == 1 && a.received("rc-c-third") == 1
	})
	time.Sleep(200 * time.Millisecond)
	if st, _ := taskStatus(s, "rc-a-burned"); st != StatusFailed {
		t.Errorf("投不出去的那一条应转 failed:实际 %s", st)
	}
	if n := a.received("rc-a-burned"); n != 0 {
		t.Errorf("投不出去的那一条不该发帧:Agent 收到 %d 次", n)
	}
	for _, id := range []string{"rc-b-second", "rc-c-third"} {
		if st, _ := taskStatus(s, id); st != StatusDispatched {
			t.Errorf("%s 应跟着补投出去(dispatched):实际 %s", id, st)
		}
	}
}

// TestReconnectRedispatchOnlyDeliversTheAgentsOwnTasks 上线补投只投这个 Agent 名下的任务:别的 Agent 的排队任务
// 不能顺着它的连接发出去——帧里的 AgentID 对不上,等于让 A 替 B 执行。
func TestReconnectRedispatchOnlyDeliversTheAgentsOwnTasks(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	own := lcOnline(t, srv, r, "rc-own", func(string) {})
	other := lcOnline(t, srv, r, "rc-other", func(string) {})
	dcCreate(t, s, rcTask("rc-own-task", "rc-own"), StatusPending, 0, "")
	dcCreate(t, s, rcTask("rc-other-task", "rc-other"), StatusPending, 0, "")

	r.dispatcher().OnConnect("rc-own")

	waitBacklog(t, "自己名下的任务没有补投到", 3*time.Second, func() bool { return own.received("rc-own-task") == 1 })
	time.Sleep(200 * time.Millisecond)
	if n := own.received("rc-other-task"); n != 0 {
		t.Errorf("别的 Agent 的任务不该经这条连接发出去:Agent 收到 %d 次", n)
	}
	if st, _ := taskStatus(s, "rc-other-task"); st != StatusPending {
		t.Errorf("别的 Agent 的任务该还在排队中:实际 %s", st)
	}

	r.dispatcher().OnConnect("rc-other")
	waitBacklog(t, "另一个 Agent 上线后自己名下的任务没有补投到", 3*time.Second, func() bool { return other.received("rc-other-task") == 1 })
	if n := other.received("rc-own-task"); n != 0 {
		t.Errorf("已经投出去的任务不该再投一次:Agent 收到 %d 次", n)
	}
}

// TestAResultForAnAgentThatWasNeverRefusedDoesNotScanTheQueue 没被拒过的 Agent 结束一个任务,不去翻排队清单:
// 平时任务在提交路径上直接下发,补投只在被拒状态下替它代劳——每来一个结果就去翻一遍清单是白花的。
func TestAResultForAnAgentThatWasNeverRefusedDoesNotScanTheQueue(t *testing.T) {
	r, srv, s := newBacklogRelay(t)
	cs := &countingStore{TaskStore: s}
	r.WithStore(cs) // 换存储要在 Agent 连上来之前:连接一建立,服务端那头就开始经 r.store 读排队清单
	a := lcOnline(t, srv, r, "rc-calm", func(string) {})
	dcCreate(t, s, rcTask("rc-queued-elsewhere", "rc-absent"), StatusPending, 0, "") // 队列里有别人的任务:翻了清单就有东西可补
	submitBacklogTask(t, r, s, "rc-calm", "rc-calm-1")
	waitInFlight(t, r, "rc-calm", 1, "下发之后")
	before := cs.scanCount()

	a.result("rc-calm-1")

	waitBacklog(t, "任务没有完成", 3*time.Second, func() bool { st, _ := taskStatus(s, "rc-calm-1"); return st == StatusCompleted })
	time.Sleep(150 * time.Millisecond)
	if got := cs.scanCount() - before; got != 0 {
		t.Errorf("没被拒的 Agent 结束任务不该翻排队清单,翻了 %d 次", got)
	}
	// 对照:补投自己来挑的时候数得到——接缝是通的(挑任务换了调用之后,接缝没跟上的话上面那句是恒真的)
	r.dispatcher().Pump("rc-calm")
	waitBacklog(t, "补投挑任务没有被数到(接缝没通)", 3*time.Second, func() bool { return cs.scanCount()-before >= 1 })
}
