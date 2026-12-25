package main

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/internal/taskstore"
	"github.com/V-T-V/reins/proto"
)

// gatingStore 在 CreateTask 上拦一道:放行之前节点的动作一直卡在「落盘」上(编排想结束也结束不了),放行之后落盘报错
// (节点当场失败,编排随即结束)。用它把「编排结束的那一刻」掐在测试手里。
type gatingStore struct {
	TaskStore
	gate atomic.Pointer[chan struct{}] // 当前这一轮的闸门;没设就不拦
}

var errGateReleased = errors.New("测试:落盘故意失败")

func (g *gatingStore) CreateTask(t StoredTask) error {
	if p := g.gate.Load(); p != nil {
		<-*p
		return errGateReleased
	}
	return g.TaskStore.CreateTask(t)
}

// dagSnapshotConsistent 一份快照自洽:说「已结束」的时候,每个节点都是终态,而且三种终态的个数和汇总数对得上。
// 说「进行中」的快照不查(节点状态本来就是各种各样的)。
func dagSnapshotConsistent(out map[string]any) bool {
	if out["status"] != "finished" {
		return true
	}
	nodes, _ := out["nodes"].([]dagNodeStatus)
	counts := map[string]int{}
	for _, n := range nodes {
		switch n.Status {
		case "succeeded", "failed", "skipped":
			counts[n.Status]++
		default:
			return false
		}
	}
	return counts["succeeded"] == out["succeeded"] && counts["failed"] == out["failed"] && counts["skipped"] == out["skipped"]
}

// TestDAGStatusSnapshotIsAtomic 状态端点的每一份快照都是自洽的:说「已结束」的时候,节点状态必须已经是编排的权威终态。
// 修前 dagStatusView 先在锁里拷一份节点状态、出锁之后才看「结束了没」——两次观察之间编排收尾(回填终态、记下结果、
// 标记结束),就回出「已结束」配上几毫秒前的旧节点状态(PR #47 的 CI 上真实发生过一次:汇总 1/1/1,deploy 却不是 failed)。
//
// 这一条是压力用例:每一轮把「编排结束的那一刻」掐在闸门上,等到读者都已经盯着这条编排了才放闸。修前每一轮都有相当大的
// 概率撞上(本机 300 轮里通常撞上几十到上百次),修后按构造不可能撞上。
func TestDAGStatusSnapshotIsAtomic(t *testing.T) {
	gs := &gatingStore{TaskStore: taskstore.NewMemoryStore()}
	relay := NewRelay(Config{Token: "t"}).WithStore(gs)
	relay.agents.Register(proto.Register{AgentID: "a-1", Tags: map[string]string{"env": "prod"}}, nil)
	srv := newDAGTestServer(relay)
	defer srv.Close()

	const readers = 8
	var (
		cur      atomic.Pointer[trackedDAG] // 这一轮盯着的编排
		round    atomic.Int64
		watching atomic.Int64 // 已经盯上这一轮的读者数
		hits     atomic.Int64
		firstBad atomic.Pointer[string]
		quit     = make(chan struct{})
	)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seen := int64(-1)
			for {
				select {
				case <-quit:
					return
				default:
				}
				rn := round.Load()
				td := cur.Load()
				if td == nil {
					continue
				}
				if rn != seen {
					seen = rn
					watching.Add(1)
				}
				out := dagStatusView(td)
				if !dagSnapshotConsistent(out) {
					if n := hits.Add(1); n == 1 {
						s := fmt.Sprintf("第 %d 轮: %+v", rn, out)
						firstBad.Store(&s)
					}
				}
			}
		}()
	}

	const rounds = 300
	body := `{"name":"snapshot","max_concurrency":1,"nodes":[
		{"id":"prep"},
		{"id":"deploy","deps":["prep"],"tag":"env=prod","type":"powershell","payload":{"command":"upgrade.ps1"},"timeout":5},
		{"id":"verify","deps":["deploy"],"tag":"env=prod","type":"powershell","payload":{"command":"check.ps1"},"timeout":5}
	]}`
	for i := 0; i < rounds; i++ {
		gate := make(chan struct{})
		gs.gate.Store(&gate)
		code, started := dagDo(t, srv, "POST", "/api/dag", body)
		if code != http.StatusAccepted {
			t.Fatalf("提交应 202,实际 %d: %v", code, started)
		}
		v, ok := relay.dags.Load(started["dag_id"].(string))
		if !ok {
			t.Fatalf("编排 %s 没登记上", started["dag_id"])
		}
		td := v.(*trackedDAG)
		watching.Store(0)
		cur.Store(td)
		round.Add(1)
		// 等所有读者都盯上这一轮,再放闸:编排收尾的那一刻,读者正在不停地取快照
		deadline := time.Now().Add(5 * time.Second)
		for watching.Load() < readers {
			if time.Now().After(deadline) {
				t.Fatalf("读者没都盯上第 %d 轮(只有 %d 个)", i+1, watching.Load())
			}
			time.Sleep(20 * time.Microsecond)
		}
		close(gate)
		select {
		case <-td.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("第 %d 轮的编排放闸之后没结束", i+1)
		}
	}
	close(quit)
	wg.Wait()

	if n := hits.Load(); n != 0 {
		bad := "<没记下>"
		if p := firstBad.Load(); p != nil {
			bad = *p
		}
		t.Fatalf("%d 份快照说「已结束」,节点状态却不是权威终态(或和汇总对不上)。头一份:%s", n, bad)
	}
}
