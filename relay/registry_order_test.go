package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 第五轮第三十三批:清单的输出顺序每次都一样。
//
// Registry 把 Agent 存在 map 里,而 Go 的 map 遍历序是故意随机化的——修前下面这些清单每次调用顺序都不同
// (真机:同一个二进制连跑两次 `agent list`,两次的 Agent 先后不同;每台 Agent 的 capabilities 先后也不同):
//   - GET /api/agents 的 agents,以及每台 Agent 的 capabilities(Agent 报上来是什么序就存什么序)
//   - 按标签解析出的目标清单(FindByTag / FindByTagForTenant:批量 / 编排 / exec --tag 的目标)
//   - 批次快照里的 states(GET /api/batch/{id}、batch status / watch 每次轮询都换一种行序)
//   - 智能调度「同分取谁」(候选来自快照,同分时取排在前面的那个——以前等于随机)
//
// 用例的写法:每轮换一种「注册的先后」,连跑多轮都要求升序——修前一轮里总有一份清单是乱序的。

// detShuffle 按 round 做一种确定的乱序(线性同余),不引随机数包。
func detShuffle(xs []string, round int) {
	a, c := uint64(6364136223846793005), uint64(1442695040888963407)
	s := uint64(round)*2654435761 + 12345
	for i := len(xs) - 1; i > 0; i-- {
		s = s*a + c
		j := int((s >> 33) % uint64(i+1))
		xs[i], xs[j] = xs[j], xs[i]
	}
}

// shuffledAgentIDs 生成 n 个 Agent ID(agent-00 … agent-(n-1)),按 round 打乱。
func shuffledAgentIDs(round, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("agent-%02d", i)
	}
	detShuffle(ids, round)
	return ids
}

func assertAscending(t *testing.T, what string, got []string) {
	t.Helper()
	if !slices.IsSorted(got) {
		t.Fatalf("%s 应是升序,实际 %v", what, got)
	}
}

func registerIDs(rs []proto.Register) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.AgentID
	}
	return out
}

// registerShuffled 按打乱的先后注册 n 台 Agent:第 i 台登记在租户 t{i%2} 上(连接上的租户就是服务端认的归属),
// 都带 role=web 标签。返回 Registry 和「每个租户登记了哪些 ID」。
func registerShuffled(round, n int) (*Registry, map[string][]string) {
	r := NewRegistry()
	byTenant := map[string][]string{}
	for i, id := range shuffledAgentIDs(round, n) {
		tenant := "t" + strconv.Itoa(i%2)
		r.Register(proto.Register{AgentID: id, Tags: map[string]string{"role": "web"}},
			&wsConn{id: "c" + strconv.Itoa(i), tenant: tenant})
		byTenant[tenant] = append(byTenant[tenant], id)
	}
	return r, byTenant
}

func TestRegistrySnapshotsSortedByAgentID(t *testing.T) {
	const n, rounds = 12, 20
	for round := 0; round < rounds; round++ {
		r, byTenant := registerShuffled(round, n)
		all := r.Snapshot()
		if len(all) != n {
			t.Fatalf("Snapshot 应有 %d 台,实际 %d", n, len(all))
		}
		assertAscending(t, fmt.Sprintf("Snapshot(第 %d 轮)", round), registerIDs(all))
		assertAscending(t, fmt.Sprintf("SnapshotForTenant(\"\")(第 %d 轮)", round), registerIDs(r.SnapshotForTenant("")))
		for _, tenant := range []string{"t0", "t1"} {
			// 租户隔离不变:恰好是它登记的那几台——并且是升序的
			want := slices.Clone(byTenant[tenant])
			slices.Sort(want)
			if got := registerIDs(r.SnapshotForTenant(tenant)); !slices.Equal(got, want) {
				t.Fatalf("租户 %s 应恰好见它登记的 %v(升序)(第 %d 轮),实际 %v", tenant, want, round, got)
			}
		}
	}
}

func TestRegistryFindByTagSorted(t *testing.T) {
	const n, rounds = 12, 20
	for round := 0; round < rounds; round++ {
		r, byTenant := registerShuffled(round, n)
		got := r.FindByTag("role=web")
		if len(got) != n {
			t.Fatalf("role=web 应匹配 %d 台,实际 %d", n, len(got))
		}
		assertAscending(t, fmt.Sprintf("FindByTag(第 %d 轮)", round), got)
		want := slices.Clone(byTenant["t0"])
		slices.Sort(want)
		if got := r.FindByTagForTenant("role=web", "t0"); !slices.Equal(got, want) {
			t.Fatalf("租户 t0 的 role=web 应恰好是它登记的 %v(升序)(第 %d 轮),实际 %v", want, round, got)
		}
	}
}

// TestListAgentsResponseIsOrdered 端点层:agents 按 agent_id 升序,每台的 capabilities 也升序——
// 不管 Agent 报上来时是什么序(注册帧先过 sanitizeRegister,再进 Registry;这里照同一条路走)。
func TestListAgentsResponseIsOrdered(t *testing.T) {
	const n, rounds = 12, 20
	caps := []string{"update_dl", "powershell", "file", "monitor", "shell", "script", "xfer_offset", "browse", "update", "screenshot", "power"}
	for round := 0; round < rounds; round++ {
		relay := NewRelay(Config{Token: "t"})
		for i, id := range shuffledAgentIDs(round, n) {
			c := slices.Clone(caps)
			detShuffle(c, round*100+i)
			reg := proto.Register{AgentID: id, Hostname: "h-" + id, Capabilities: c}
			sanitizeRegister(&reg)
			relay.agents.Register(reg, nil)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
		req.Header.Set("Authorization", "Bearer t")
		rec := httptest.NewRecorder()
		relay.handleListAgents(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Agents []struct {
				AgentID      string   `json:"agent_id"`
				Capabilities []string `json:"capabilities"`
			} `json:"agents"`
			Count int `json:"count"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("应答不是 JSON: %v", err)
		}
		if resp.Count != n || len(resp.Agents) != n {
			t.Fatalf("应返回 %d 台,实际 count=%d len=%d", n, resp.Count, len(resp.Agents))
		}
		ids := make([]string, n)
		for i, a := range resp.Agents {
			ids[i] = a.AgentID
			if len(a.Capabilities) != len(caps) {
				t.Fatalf("%s 的 capabilities 应有 %d 项,实际 %d: %v", a.AgentID, len(caps), len(a.Capabilities), a.Capabilities)
			}
			assertAscending(t, a.AgentID+" 的 capabilities", a.Capabilities)
		}
		assertAscending(t, fmt.Sprintf("GET /api/agents 的 agents(第 %d 轮)", round), ids)
	}
}

func TestBatchProgressSnapshotStatesSorted(t *testing.T) {
	const n, rounds = 12, 20
	for round := 0; round < rounds; round++ {
		p := newBatchProgress("b1", n)
		for i, id := range shuffledAgentIDs(round, n) {
			p.markRunning(id, "task-"+id, 1)
			// 三种结局都有:成功 / 失败 / 还在跑(每三个留一个在跑)
			switch i % 3 {
			case 0:
				p.markFailed(id, 1, "boom")
			case 1:
				p.markSucceeded(id, "task-"+id, 1)
			}
		}
		snap := p.Snapshot()
		if len(snap.States) != n {
			t.Fatalf("快照应有 %d 条状态,实际 %d", n, len(snap.States))
		}
		ids := make([]string, n)
		for i, st := range snap.States {
			ids[i] = st.AgentID
		}
		assertAscending(t, fmt.Sprintf("批次快照的 states(第 %d 轮)", round), ids)
	}
}

// TestSelectBestAgentTieGoesToLowestID 候选都没有负载采样时同分:取 ID 最小的那台(修前等于随机挑一台)。
func TestSelectBestAgentTieGoesToLowestID(t *testing.T) {
	const n, rounds = 12, 20
	for round := 0; round < rounds; round++ {
		r := smartRelay()
		for _, id := range shuffledAgentIDs(round, n) {
			regAgent(r, id, []string{"powershell"}, map[string]string{"env": "prod"})
		}
		got, err := r.SelectBestAgent("env=prod", "powershell")
		if err != nil || got != "agent-00" {
			t.Fatalf("同分应取 ID 最小的 agent-00(第 %d 轮),实际 %q err=%v", round, got, err)
		}
	}
}
