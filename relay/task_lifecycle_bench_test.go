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

// 开着持久化(bbolt)处理一条 task_result 时与存储有关的那一段:归属校验读记录 → 落结果 → 改状态 → 在途增减。
// 每次迭代一条新的在途任务(结果只能落一次——第二次起任务已是终态,走的是「重复结果」那条捷径)。
// 记录分两档:脚本几百字节的常见任务,与 1 MiB 的大任务——读一次记录就是一次整条 JSON 解码,
// 一次转换里读了几遍,记录大时才看得出来(B/op 与 allocs/op 不受落盘等待的影响,最直白)。
// 2026-12-30(Relay 架构优化 PR 2)加入:量生命周期模块接入前后有没有多出读操作。
func benchTaskResultStored(b *testing.B, scriptBytes int) {
	s, err := OpenStore(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	r := NewRelay(Config{Dev: true}).WithStore(s)
	r.agents.Register(proto.Register{AgentID: "a1"}, nil)
	script := strings.Repeat("x", scriptBytes)
	frames := make([][]byte, b.N)
	for i := range frames {
		id := "bench-" + strconv.Itoa(i)
		task := proto.TaskRequest{TaskID: id, Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30,
			Payload: json.RawMessage(`{"script":"` + script + `"}`)}
		now := time.Now().UnixMilli()
		if err := s.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now}); err != nil {
			b.Fatal(err)
		}
		if err := s.CASDispatchToPending(id); err != nil {
			b.Fatal(err)
		}
		res := proto.TaskResult{TaskID: id, Success: true, Stdout: strings.Repeat("x", 1024), ExitCode: 0, Duration: 523}
		frames[i] = mustJSON(mustNewEnvelopeBench(proto.TypeTaskResult, "a1", "relay", res))
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var env proto.Envelope
		if err := json.Unmarshal(frames[i], &env); err != nil {
			b.Fatal(err)
		}
		r.results().OnResult("a1", &env)
	}
}

// BenchmarkTaskResultStored 常见大小(脚本 512 字节)的任务。
func BenchmarkTaskResultStored(b *testing.B) { benchTaskResultStored(b, 512) }

// BenchmarkTaskResultStoredLarge 大任务(脚本 1 MiB)。
func BenchmarkTaskResultStoredLarge(b *testing.B) { benchTaskResultStored(b, 1<<20) }
