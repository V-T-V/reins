package taskstore

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 任务存储写路径的基线(2027-01-02 下一轮第四批的「先量」):
//
//   - bbolt 一次写事务提交一次 fsync,同一时刻只许一个写者。走 db.Batch 的写,头一个调用要等满 MaxBatchDelay 的合并窗口
//     才开始提交(bbolt 默认 10 ms)。没有并发可以合并时,这段等待是白等的;有并发时,一起等锁的调用在上一批提交之后
//     同一瞬间回来,几微秒内就凑齐下一批——窗口再长只是多等。
//   - BenchmarkStoreLoneWrite:单调用方连着写。create 新建一条记录;statusUpdate 同一条记录在两个状态间来回改。
//   - BenchmarkStoreCreateConcurrent:几个协程各建 25 条记录,全部建完的耗时(一次 op = 协程数 × 25 条)。
//
// 数记在 CHANGELOG 对应那一节;改了窗口或写路径之后拿同一组基准对照。

func openBenchStore(b *testing.B) *Store {
	b.Helper()
	s, err := OpenStore(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	return s
}

func benchTask(i int, agent string) StoredTask {
	return StoredTask{Request: proto.TaskRequest{
		TaskID: fmt.Sprintf("bench-%d", i), Type: proto.TaskPowerShell, AgentID: agent,
		Payload: []byte(`{"command":"Get-Process"}`),
	}, Status: StatusPending}
}

func BenchmarkStoreLoneWrite(b *testing.B) {
	b.Run("create", func(b *testing.B) {
		s := openBenchStore(b)
		defer s.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := s.CreateTask(benchTask(i, "a")); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("statusUpdate", func(b *testing.B) {
		s := openBenchStore(b)
		defer s.Close()
		if err := s.CreateTask(benchTask(0, "a")); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			target := StatusDispatched
			if i%2 == 1 {
				target = StatusPending
			}
			if err := s.UpdateTaskStatus("bench-0", target); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkStoreCreateConcurrent(b *testing.B) {
	for _, workers := range []int{4, 16} {
		b.Run(fmt.Sprintf("%dx25", workers), func(b *testing.B) {
			s := openBenchStore(b)
			defer s.Close()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var wg sync.WaitGroup
				for w := 0; w < workers; w++ {
					wg.Add(1)
					go func(w int) {
						defer wg.Done()
						for k := 0; k < 25; k++ {
							if err := s.CreateTask(benchTask(i*1000+w*25+k, fmt.Sprintf("a%d", w))); err != nil {
								b.Error(err)
							}
						}
					}(w)
				}
				wg.Wait()
			}
		})
	}
}
