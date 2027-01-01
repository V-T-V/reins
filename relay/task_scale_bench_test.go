package main

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 规模化的两个候选点(2027-01-01 Relay 架构优化 PR 7 收尾时加的基线,只量不改;同一天下一轮 P1 的一、二两项照着数做了):
//
//   - BenchmarkPendingTasksFor:上线补投挑任务。此前每个 Agent 上线 / 补投,都把全部 pending 任务读出来(bbolt 上每条一次
//     整条 JSON 解码)再筛出自己的——同时重连的 Agent 越多、队列越长,扫描量越是成倍地涨。现在走存储的「排队中」按 Agent 索引。
//   - BenchmarkHealthProbe:/healthz 的存储探测。此前同样是整条列 pending;现在只取 1 条。
//   - BenchmarkProgressOwnership:进度帧的归属校验。此前 Agent 每送一块 stdout(约 150 毫秒一块)就整条读一次任务记录;
//     任务体大时每帧一次整条 JSON 解码。现在走「任务 → 归属 Agent」索引。
//
// 数记在 CHANGELOG 对应的那几节;改了存储布局 / 加了索引之后拿同一组基准对照(B/op 与 allocs/op 最直白)。

// seedPendingQueue 存储里 total 条 pending,其中前 10 条属于 agent mine,其余属于别的 Agent。
func seedPendingQueue(b *testing.B, total int) *Store {
	b.Helper()
	s, err := OpenStore(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for i := 0; i < total; i++ {
		agent := "other-" + strconv.Itoa(i)
		if i < 10 {
			agent = "mine"
		}
		task := proto.TaskRequest{TaskID: "pending-" + strconv.Itoa(i), Type: proto.TaskPowerShell, AgentID: agent, Timeout: 30,
			Payload: json.RawMessage(`{"command":"Get-Date"}`)}
		if err := s.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
			b.Fatal(err)
		}
	}
	return s
}

// benchPendingTasksFor 量一次「挑出 mine 的」。
func benchPendingTasksFor(b *testing.B, total int) {
	s := seedPendingQueue(b, total)
	defer s.Close()
	r := NewRelay(Config{Dev: true}).WithStore(s)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if got := len(r.dispatcher().pendingTasksFor("mine")); got != 10 {
			b.Fatalf("应挑出 10 条,实际 %d", got)
		}
	}
}

// BenchmarkPendingTasksFor1k 队列里 1 千条 pending。
func BenchmarkPendingTasksFor1k(b *testing.B) { benchPendingTasksFor(b, 1_000) }

// BenchmarkPendingTasksFor10k 队列里 1 万条 pending。
func BenchmarkPendingTasksFor10k(b *testing.B) { benchPendingTasksFor(b, 10_000) }

// BenchmarkHealthProbe10k /healthz 的一次存储探测,队列 1 万条 pending。加索引之前它调的是 ListTasksByStatus(pending)——
// 和 BenchmarkPendingTasksFor10k 修前是同一个调用;现在只取 1 条。
func BenchmarkHealthProbe10k(b *testing.B) {
	s := seedPendingQueue(b, 10_000)
	defer s.Close()

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		got, err := s.ListTasksQuery(TaskQuery{Statuses: []string{StatusPending}, Limit: 1})
		if err != nil || len(got) != 1 {
			b.Fatalf("探测应取到 1 条,实际 %d err=%v", len(got), err)
		}
	}
}

// benchProgressOwnership 八条任务体一样大的在途任务轮流校验归属(每轮一条新的,不撞上同一条)。
func benchProgressOwnership(b *testing.B, payloadBytes int) {
	s, err := OpenStore(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	r := NewRelay(Config{Dev: true}).WithStore(s)
	r.agents.Register(proto.Register{AgentID: "a1"}, nil)
	script := strings.Repeat("x", payloadBytes)
	now := time.Now().UnixMilli()
	const n = 8
	ids := make([]string, n)
	for i := range ids {
		ids[i] = "progress-" + strconv.Itoa(i)
		task := proto.TaskRequest{TaskID: ids[i], Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30,
			Payload: json.RawMessage(`{"script":"` + script + `"}`)}
		if err := s.CreateTask(StoredTask{Request: task, Status: StatusDispatched, Attempt: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			b.Fatal(err)
		}
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if !r.results().owns("a1", ids[i%n]) {
			b.Fatal("自己的任务应认得")
		}
	}
}

// BenchmarkProgressOwnershipSmall 常见大小(脚本 512 字节)的任务,一帧进度。
// 量的是进度帧真正走的那一道(owns):加归属索引之前它就是 owned != nil,所以和此前记的数可以直接对照。
func BenchmarkProgressOwnershipSmall(b *testing.B) { benchProgressOwnership(b, 512) }

// BenchmarkProgressOwnershipMedium 大一点(脚本 64 KiB)的任务,一帧进度。
func BenchmarkProgressOwnershipMedium(b *testing.B) { benchProgressOwnership(b, 64<<10) }

// BenchmarkProgressOwnershipLarge 大任务(脚本 1 MiB),一帧进度。
func BenchmarkProgressOwnershipLarge(b *testing.B) { benchProgressOwnership(b, 1<<20) }
