package dagflow

// runPolling —— 2026-12-26 之前的调度循环,原样留作参照(等在跑的节点时按 50µs 定时轮询)。
// 现在的 Run 改成「节点到终态才叫醒」(见 dagflow.go),启动顺序和终态必须和它逐位一致:
// TestSchedulerMatchesThePollingReference 拿带种子的随机图两头跑、逐节点比对。
// 这里的代码不再跟着 Run 改——它就是「当时的调度语义」。

import (
	"context"
	"sort"
	"sync"
	"time"
)

func runPolling(ctx context.Context, g *Graph) *Result {
	byID := make(map[string]*Node, len(g.Nodes))
	for i := range g.Nodes {
		byID[g.Nodes[i].ID] = &g.Nodes[i]
	}
	children := g.childrenMap()

	var (
		mu       sync.Mutex
		status   = make(map[string]Status, len(g.Nodes)) // 已终态节点
		errs     = make(map[string]string)               // failed 节点的错误文本
		running  = make(map[string]bool)                 // 已启动未终态
		startOrd []string
	)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// cascadeLocked:根节点已 failed/skipped,递归标记被硬依赖破坏的
	// 下游为 skipped。调用方须持 mu;BFS 队列实现,与图深度无关。
	cascadeLocked := func(root string) {
		queue := append([]string{}, children[root]...)
		for len(queue) > 0 {
			c := queue[0]
			queue = queue[1:]
			if _, done := status[c]; done {
				continue
			}
			broken := false
			if !byID[c].ContinueOnError { // 软节点不级联跳过
				for _, d := range byID[c].Deps {
					if status[d] == StatusFailed || status[d] == StatusSkipped {
						broken = true
						break
					}
				}
			}
			if broken {
				status[c] = StatusSkipped
				queue = append(queue, children[c]...)
			}
		}
	}

	// finish:记录终态并级联下游。
	finish := func(id string, st Status, errText string) {
		mu.Lock()
		defer mu.Unlock()
		delete(running, id)
		status[id] = st
		if errText != "" {
			errs[id] = errText
		}
		if st == StatusFailed || st == StatusSkipped {
			cascadeLocked(id)
		}
	}

	maxC := g.MaxConcurrency
	if maxC < 1 {
		maxC = 1
	}

	for {
		mu.Lock()
		if len(status) == len(g.Nodes) {
			mu.Unlock()
			break
		}
		if ctx.Err() != nil {
			// 取消收尾:未启动节点标 skipped;**在跑节点等它自己的终态落账**。
			for _, n := range g.Nodes {
				if _, done := status[n.ID]; !done && !running[n.ID] {
					status[n.ID] = StatusSkipped
				}
			}
			if len(running) == 0 {
				mu.Unlock()
				break
			}
			mu.Unlock()
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Microsecond):
			}
			continue
		}
		// 就绪 = 未终态、未运行、所有硬依赖 succeeded 且软依赖已终态。
		ready := make([]string, 0)
		for _, n := range g.Nodes {
			if _, done := status[n.ID]; done || running[n.ID] {
				continue
			}
			ok := true
			soft := n.ContinueOnError // 软节点:依赖只须终态,成败不限
			for _, d := range n.Deps {
				ds, depDone := status[d]
				if !depDone { // 依赖还没跑完——等它终态
					ok = false
					break
				}
				if !soft && ds != StatusSucceeded {
					ok = false
					break
				}
			}
			if ok {
				ready = append(ready, n.ID)
			}
		}
		sort.Strings(ready)
		if len(ready) == 0 && len(running) == 0 {
			// 无可启动且无在跑:剩余节点被环/断链卡死(非法图),收尾。
			for _, n := range g.Nodes {
				if _, done := status[n.ID]; !done {
					status[n.ID] = StatusSkipped
				}
			}
			mu.Unlock()
			break
		}
		slots := maxC - len(running)
		launch := ready
		if len(launch) > slots {
			launch = launch[:slots]
		}
		for _, id := range launch {
			running[id] = true
			startOrd = append(startOrd, id)
		}
		mu.Unlock()

		for _, id := range launch {
			go func(n *Node) {
				var err error
				if n.Action != nil {
					err = n.Action(runCtx)
				}
				if err != nil {
					finish(n.ID, StatusFailed, err.Error())
				} else {
					finish(n.ID, StatusSucceeded, "")
				}
			}(byID[id])
		}
		if len(launch) == 0 {
			// 全在跑,等下一个终态事件:轻量轮询(核心库不引 channel
			// 广播,保持实现最小;50µs 粒度对调度语义无影响)。
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Microsecond):
			}
		}
	}

	res := &Result{StartOrder: startOrd}
	for _, n := range g.Nodes {
		st := status[n.ID] // 收尾循环保证全部终态
		nr := NodeResult{ID: n.ID, Status: st, Err: errs[n.ID]}
		res.Nodes = append(res.Nodes, nr)
		switch st {
		case StatusSucceeded:
			res.Succeeded++
		case StatusFailed:
			res.Failed++
		case StatusSkipped:
			res.Skipped++
		}
	}
	return res
}
