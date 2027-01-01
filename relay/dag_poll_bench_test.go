package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// DAG 等终态轮询的基线(2027-01-01 下一轮 P1 第五项的「先量」;只量不改——要不要做、怎么做看数):
//
// 每个 DAG 步投出任务之后每 100 毫秒查一遍它们到没到终态(pollDAGTasks):每条任务整条读一次记录、解码一遍。
// 任务体越大、同一步里任务越多、同时跑着的 DAG 越多,读的解码的越多,而这里只用到 status。
//
// 数记在 CHANGELOG 对应那一节;改了读法之后拿同一组基准对照(B/op 与 allocs/op 最直白)。

// benchmarkDAGPollTasks 一个 DAG 步的 tasks 条任务都还在跑,量一次「把它们全都查一遍」(每 100 毫秒一次)。
func benchmarkDAGPollTasks(b *testing.B, tasks, payloadBytes int) {
	s, err := OpenStore(filepath.Join(b.TempDir(), "dag.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	r := NewRelay(Config{Dev: true}).WithStore(s)
	now := time.Now().UnixMilli()
	script := strings.Repeat("x", payloadBytes)
	ids := make([]string, tasks)
	for i := range ids {
		ids[i] = fmt.Sprintf("dag-bench-%d-%d", payloadBytes, i)
		task := proto.TaskRequest{TaskID: ids[i], Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30,
			Payload: json.RawMessage(`{"script":"` + script + `"}`)}
		if err := s.CreateTask(StoredTask{Request: task, Status: StatusDispatched, Attempt: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			b.Fatal(err)
		}
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		done, err := r.pollDAGTasks(ids)
		if err != nil || done {
			b.Fatalf("都还在跑,应回 (false, nil),实际 (%t, %v)", done, err)
		}
	}
}

// BenchmarkDAGPollTasks10xSmall 10 条任务,常见大小(脚本 512 字节)。
func BenchmarkDAGPollTasks10xSmall(b *testing.B) { benchmarkDAGPollTasks(b, 10, 512) }

// BenchmarkDAGPollTasks10xLarge 10 条任务,大任务(脚本 1 MiB)。
func BenchmarkDAGPollTasks10xLarge(b *testing.B) { benchmarkDAGPollTasks(b, 10, 1<<20) }

// BenchmarkDAGPollTasks100xSmall 100 条任务,常见大小。
func BenchmarkDAGPollTasks100xSmall(b *testing.B) { benchmarkDAGPollTasks(b, 100, 512) }
