package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestAuditCloseWhileLogging 关闭审计日志时别的 goroutine 还在记:closed 标志的读写要有同步。
// CI 的 -race 在定时任务测试里报过这一处(Scheduler 的 goroutine 在 Log、测试清理在 Close)——
// Log 无锁读 closed、Close 无锁写,是生产代码里的竞争:Relay 关闭审计时请求 / 定时任务还在记。
// 修前(本机 WSL -race):WARNING: DATA RACE,Write at audit.go Close / Previous read at audit.go Log。
//
// 顺带钉住关闭的语义:Close 返回时写入循环已经退出、队列排空——此前是「睡 100ms 碰运气」。
func TestAuditCloseWhileLogging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	al, err := OpenAuditLog(path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				al.Log(AuditEntry{Event: "task_submitted", TaskID: fmt.Sprintf("t-%d-%d", g, i)})
			}
		}(g)
	}
	time.Sleep(2 * time.Millisecond) // 让它们先记几条
	if err := al.Close(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	// Close 返回之后文件不再变(写入循环没等排空就关了文件的话,这里会读到还在增长的条数)
	count := func() int {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Count(b, []byte("\n"))
	}
	n := count()
	time.Sleep(300 * time.Millisecond)
	if n2 := count(); n2 != n {
		t.Fatalf("Close 返回之后文件还在变: %d → %d", n, n2)
	}
	if n == 0 {
		t.Fatal("一条都没写进去")
	}
	if bad, err := VerifyChain(path); err != nil || bad != -1 {
		t.Fatalf("关闭后链应完整: 首个坏行=%d err=%v", bad, err)
	}
}
