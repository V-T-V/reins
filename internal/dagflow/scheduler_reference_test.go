package dagflow

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"
)

// seededGraph 带种子的随机图:节点 ID 是打乱的十六进制(考字典序)、依赖只指向前面的节点(无环)、
// 约四分之一的节点对有依赖、三成节点失败、有依赖的节点里四成是软依赖、Action 里随机睡 0 ~ 600µs(打乱并发模式下的完成先后)。
// 同一个种子每次造出来的图一模一样。
func seededGraph(seed int64, maxConcurrency int) *Graph {
	rng := rand.New(rand.NewSource(seed))
	n := 6 + rng.Intn(23)
	perm := rng.Perm(1 << 16)
	g := &Graph{MaxConcurrency: maxConcurrency}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("n%04x", perm[i])
		node := Node{ID: id}
		for p := 0; p < i; p++ {
			if rng.Intn(4) == 0 {
				node.Deps = append(node.Deps, fmt.Sprintf("n%04x", perm[p]))
			}
		}
		node.ContinueOnError = len(node.Deps) > 0 && rng.Intn(5) == 0
		fails := rng.Intn(10) < 3
		sleep := time.Duration(rng.Int63n(int64(600 * time.Microsecond)))
		node.Action = func(context.Context) error {
			time.Sleep(sleep)
			if fails {
				return errors.New("boom " + id)
			}
			return nil
		}
		g.Nodes = append(g.Nodes, node)
	}
	return g
}

// TestSchedulerMatchesThePollingReference 现在的 Run(终态叫醒)和 2026-12-26 之前的调度循环(轮询版,原样留在
// run_reference_test.go)在带种子的随机图上逐节点对得上:终态、失败原因、统计;串行模式下启动顺序逐位一致,
// 并发模式下启动的是同一批(先后随完成时序波动,和以前一样)。
func TestSchedulerMatchesThePollingReference(t *testing.T) {
	ctx := context.Background()
	for seed := int64(1); seed <= 60; seed++ {
		for _, mc := range []int{1, 3} {
			g := seededGraph(seed, mc)
			want := runPolling(ctx, g)
			got := g.Run(ctx)
			if got.Succeeded != want.Succeeded || got.Failed != want.Failed || got.Skipped != want.Skipped {
				t.Fatalf("种子 %d 并发 %d:统计不一致\n现在 %+v\n参照 %+v", seed, mc, got, want)
			}
			for i := range want.Nodes {
				if got.Nodes[i] != want.Nodes[i] {
					t.Fatalf("种子 %d 并发 %d:节点 %s 不一致\n现在 %+v\n参照 %+v", seed, mc, want.Nodes[i].ID, got.Nodes[i], want.Nodes[i])
				}
			}
			if mc == 1 {
				assertSeq(t, got.StartOrder, want.StartOrder)
				continue
			}
			a := append([]string{}, got.StartOrder...)
			b := append([]string{}, want.StartOrder...)
			sort.Strings(a)
			sort.Strings(b)
			if fmt.Sprint(a) != fmt.Sprint(b) {
				t.Fatalf("种子 %d 并发 %d:启动的节点不是同一批\n现在 %v\n参照 %v", seed, mc, a, b)
			}
		}
	}
}
