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

// TestQueueOverflowDropsTheOldestQueued 队列满了再入队:丢掉排队中最旧的一条,总数还是上限那一条。
func TestQueueOverflowDropsTheOldestQueued(t *testing.T) {
	q := newQueue()
	fillQueue(q)
	q.enqueue(mkEnv("late"))
	if got := q.len(); got != maxQueueSize {
		t.Fatalf("满了之后再入队,总数应还是 %d,实际 %d", maxQueueSize, got)
	}
	ids := q.taskIDs()
	if first, last := ids[0], ids[len(ids)-1]; first != queueID(1) || last != "late" {
		t.Fatalf("丢了最旧的一条之后队首应是 %s、队尾是 late,实际 [%s … %s]", queueID(1), first, last)
	}
}

// TestAResultIsGivenUpOnlyAfterItsOwnTenFailedWrites 写队首的期间队列又满了(上限丢掉一条)、这一帧又写失败了:
// 正在写的那一条留在队首;上限丢掉的是排队中最旧的一条;之后没有哪条结果替别人背失败次数——
// 队列里的每一条都只在「它自己连续写失败 10 次」时被放弃。
//
// 修前:上限丢掉的是正在写的 q0000,写失败的次数记到了此刻的队首头上(它自己一次都没发过);
// 那一条之后自己只失败 9 次就被放弃了。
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
	q.enqueue(mkEnv("late1"))
	q.enqueue(mkEnv("late2"))     // 队列是满的:上限丢掉排队中最旧的一条
	verdict <- errors.New("连接已断") // 正在写的这一帧失败了
	<-done

	// 正在写的 q0000 留在队首;上限丢掉的是排队中最旧的 q0001(它一次都没写过)
	if got := strings.Join(q.taskIDs()[:4], ","); got != queueID(0)+","+queueID(2)+","+queueID(3)+","+queueID(4) {
		t.Errorf("写失败之后队列开头是 [%s],期望 [%s %s %s %s]:正在写的留着,上限丢的是排队中最旧的",
			got, queueID(0), queueID(2), queueID(3), queueID(4))
	}
	// 排队中的队首自己一次都没写过:不该带着别人的失败次数
	if a := q.results[0].attempt; a != 0 {
		t.Errorf("排队中的队首 %s 自己一次都没写过,失败次数该是 0,实际 %d(替别人背了一次)", q.taskIDs()[1], a)
	}

	// 之后每次 flush 写队首一次、都失败。数一数:不见了的那些结果,要么是上限丢的(只有 1 条),要么自己确实写失败了 10 次
	for i := 0; i < maxFlushAttempts; i++ {
		q.flushTo(w)
	}
	overflowDrops := 1
	left := " " + strings.Join(q.taskIDs(), " ") + " "
	unexplained := 0
	for _, id := range append(idsInRange(maxQueueSize), "late1", "late2") {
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
