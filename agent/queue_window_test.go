package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 结果队列:写一条的期间队列被别人动了(2027-01-01 Relay 架构优化·下一轮第三批;复盘 P0 ③)。
//
// flushTo 原来是「看一眼队首 → 写(不持锁)→ 弹出此刻的队首」。写帧的期间(慢链路上一帧能写好几秒)结果还在往队列里进:
//   - 队列满了,上限丢掉「最旧的一条」——正是正在写的那一条;它写成功之后,弹出的是后面那条(没发过,就这么没了);
//   - 这一帧写失败了,失败次数记到「此刻的队首」头上——后面那条一次都没发过,却替别人背了一次;
//     它自己只失败 9 次就会被放弃。
//
// 修后:正在写的那一条单独放着,写成功 / 放弃了才算完;上限只丢排队中的;失败次数记在正在写的那一条上。

// scriptedWriter 可控的假连接:记下每条结果被写的次数;onWrite 给每一条的结论(nil = 写成功),可以先卡住再回答。
type scriptedWriter struct {
	mu       sync.Mutex
	attempts map[string]int
	onWrite  func(taskID string) error
}

func newScriptedWriter(onWrite func(string) error) *scriptedWriter {
	return &scriptedWriter{attempts: map[string]int{}, onWrite: onWrite}
}

func (w *scriptedWriter) writeBytes(_ context.Context, data []byte) error {
	var env proto.Envelope
	var res proto.TaskResult
	if json.Unmarshal(data, &env) != nil || env.Decode(&res) != nil {
		return errors.New("测试:解不开结果帧")
	}
	w.mu.Lock()
	w.attempts[res.TaskID]++
	w.mu.Unlock()
	return w.onWrite(res.TaskID)
}

// tried 某条结果到目前被写过几次。
func (w *scriptedWriter) tried(taskID string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.attempts[taskID]
}

func queueID(i int) string { return fmt.Sprintf("q%04d", i) }

// fillQueue 把队列填到上限(q0000 起)。
func fillQueue(q *rQueue) {
	for i := 0; i < maxQueueSize; i++ {
		q.enqueue(mkEnv(queueID(i)))
	}
}

// TestAResultIsGivenUpOnlyAfterItsOwnTenFailedWrites 写队首的期间队列满了(上限丢掉一条)、这一帧又写失败了:
// 之后没有哪条结果替别人背失败次数——队列里的每一条都只在「它自己连续写失败 10 次」时被放弃。
//
// 修前:上限丢掉的是正在写的 q0000,写失败的次数记到了下一条 q0001 头上(它自己一次都没发过);
// q0001 之后自己只失败 9 次就被放弃了。
func TestAResultIsGivenUpOnlyAfterItsOwnTenFailedWrites(t *testing.T) {
	q := newQueue()
	fillQueue(q)
	entered, verdict := make(chan string, 1), make(chan error, 1)
	var calls atomic.Int32
	w := newScriptedWriter(func(taskID string) error {
		if calls.Add(1) == 1 {
			entered <- taskID // 第一条:卡住,等用例在它写着的期间动队列
			return <-verdict
		}
		return errors.New("连接已断")
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		q.flushTo(w)
	}()
	if first := <-entered; first != queueID(0) {
		t.Fatalf("先写的应是队首 %s,实际 %s", queueID(0), first)
	}
	q.enqueue(mkEnv("late"))      // 队列是满的:上限丢掉最旧的一条
	verdict <- errors.New("连接已断") // 正在写的这一帧失败了
	<-done

	// 排队中的那一条自己一次都没写过:不该带着别人的失败次数
	if head := q.taskIDs(); len(head) == 0 {
		t.Fatal("上限只丢一条,队列里该还有结果")
	}
	if q.results[0].attempt != 0 {
		t.Errorf("队首 %s 自己一次都没写过,失败次数该是 0,实际 %d(替被丢掉的那条背了一次)", q.taskIDs()[0], q.results[0].attempt)
	}

	// 之后每次 flush 写队首一次、都失败。数一数:不见了的那些结果,要么是上限丢的(只有 1 条),要么自己确实写失败了 10 次
	for i := 0; i < maxFlushAttempts; i++ {
		q.flushTo(w)
	}
	overflowDrops := 1
	left := " " + strings.Join(q.taskIDs(), " ") + " "
	unexplained := 0
	for _, id := range append(idsInRange(maxQueueSize), "late") {
		if strings.Contains(left, " "+id+" ") {
			continue // 还在队列里
		}
		if w.tried(id) >= maxFlushAttempts {
			continue // 自己连续 10 次发不出去,放弃:合理
		}
		if overflowDrops > 0 {
			overflowDrops-- // 上限丢的那一条
			continue
		}
		unexplained++
		if unexplained <= 3 {
			t.Errorf("%s 不见了:它自己只写过 %d 次,也不是上限丢的那一条", id, w.tried(id))
		}
	}
	if unexplained > 0 {
		t.Errorf("有 %d 条结果在「没发出去、也没写满 10 次、也不是上限丢的」的情况下没了", unexplained)
	}
}

func idsInRange(n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, queueID(i))
	}
	return out
}
