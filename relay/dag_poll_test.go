package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// DAG 等终态轮询不整条读任务记录(2027-01-01 下一轮 P1 第五项;基线见 dag_poll_bench_test.go)。
//
// 每个 DAG 步投出任务之后每 100 毫秒查一遍它们到没到终态(pollDAGTasks)。修前每条任务整条读一次记录、解码一遍,
// 而这里只用到「到没到终态、是哪个终态」——任务体 1 MiB 的 10 条任务一次约 78 毫秒,每秒 10 次。

// getTaskCountingStore 数「整条读任务记录」(GetTask)被调了几次——包在真存储外面,别的照旧。
type getTaskCountingStore struct {
	TaskStore
	gets atomic.Int64
}

func (c *getTaskCountingStore) GetTask(taskID string) (*StoredTask, error) {
	c.gets.Add(1)
	return c.TaskStore.GetTask(taskID)
}

// dagRunningTasks 造 tasks 条 a1 名下在跑(dispatched)的任务,任务体 script 长 payloadBytes;返回任务号。
func dagRunningTasks(t testing.TB, s TaskStore, tasks, payloadBytes int) []string {
	t.Helper()
	now := time.Now().UnixMilli()
	script := strings.Repeat("x", payloadBytes)
	ids := make([]string, tasks)
	for i := range ids {
		ids[i] = fmt.Sprintf("dag-poll-%d", i)
		task := proto.TaskRequest{TaskID: ids[i], Type: proto.TaskPowerShell, AgentID: "a1", Timeout: 30,
			Payload: []byte(`{"script":"` + script + `"}`)}
		if err := s.CreateTask(StoredTask{Request: task, Status: StatusDispatched, Attempt: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("新建 %s: %v", ids[i], err)
		}
	}
	return ids
}

// TestWaitingForADagStepDoesNotReadWholeTaskRecords 查一遍 DAG 步的任务到没到终态,不整条读任何一条任务记录。
func TestWaitingForADagStepDoesNotReadWholeTaskRecords(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "dag.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	counting := &getTaskCountingStore{TaskStore: s}
	r := NewRelay(Config{Dev: true}).WithStore(counting)
	ids := dagRunningTasks(t, s, 3, 64<<10)

	counting.gets.Store(0)
	done, err := r.pollDAGTasks(ids)
	if err != nil || done {
		t.Fatalf("都还在跑,应回 (false, nil),实际 (%t, %v)", done, err)
	}
	if n := counting.gets.Load(); n != 0 {
		t.Fatalf("查终态不该整条读任务记录(任务体 1 MiB 的 10 条任务一次约 78 毫秒):GetTask 被调 %d 次", n)
	}
	// 对照:真读记录的路径数得到——接缝是通的
	_, _ = counting.GetTask(ids[0])
	if n := counting.gets.Load(); n != 1 {
		t.Fatalf("读一条任务记录之后应数到 1 次,实际 %d(接缝没通)", n)
	}
}

// failingTerminalStore 查终态时报错的存储(别的照旧)。
type failingTerminalStore struct {
	TaskStore
	err error
}

func (f failingTerminalStore) TerminalTaskStatuses([]string) (map[string]string, error) {
	return nil, f.err
}

// TestDAGPollSurfacesAStoreError 查终态时存储报错,这一轮轮询回错(由 DAG 的等待循环回给调用方)——
// 不能当成「都还没到终态」接着等:修前逐条读时读不出来就被吞掉,一直等到超时才报「等待超时」,原因看不出来。
func TestDAGPollSurfacesAStoreError(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "dag.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	boom := errors.New("库被锁了")
	r := NewRelay(Config{Dev: true}).WithStore(failingTerminalStore{TaskStore: s, err: boom})
	ids := dagRunningTasks(t, s, 2, 16)

	done, err := r.pollDAGTasks(ids)
	if !errors.Is(err, boom) || done {
		t.Fatalf("存储报错应原样回上来,实际 (%t, %v)", done, err)
	}
}

// TestDAGPollWithoutAStoreTreatsTheStepAsDone 没开持久化(测试 / 降级模式)时无从查终态,一步投出去就算完——
// 这是改读法之前就有的口径,改读法时函数整个重写了,钉一下。
func TestDAGPollWithoutAStoreTreatsTheStepAsDone(t *testing.T) {
	r := NewRelay(Config{Dev: true})
	done, err := r.pollDAGTasks([]string{"dag-poll-nostore-1", "dag-poll-nostore-2"})
	if err != nil || !done {
		t.Fatalf("没开持久化时应回 (true, nil),实际 (%t, %v)", done, err)
	}
}

// TestDAGPollSeesEveryTerminalState 查终态看得出三种结局、分得清:全部完成才算完成;有失败 / 被取消的点名那条
// (按投出的顺序,头一个出问题的);还在跑的、没有记录的任务号都不算到终态。
func TestDAGPollSeesEveryTerminalState(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "dag.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := NewRelay(Config{Dev: true}).WithStore(s)
	ids := dagRunningTasks(t, s, 4, 16)
	ids = append(ids, "dag-poll-never-created") // 没有记录的任务号:不算到终态
	set := func(id, status string) {
		t.Helper()
		if err := s.UpdateTaskStatus(id, status); err != nil {
			t.Fatalf("把 %s 改成 %s: %v", id, status, err)
		}
	}

	done, err := r.pollDAGTasks(ids)
	if err != nil || done {
		t.Fatalf("都还在跑:应回 (false, nil),实际 (%t, %v)", done, err)
	}
	set(ids[1], StatusCompleted)
	set(ids[3], StatusAcknowledged) // 认领了但还没完:不算
	done, err = r.pollDAGTasks(ids)
	if err != nil || done {
		t.Fatalf("一条完成、一条认领、别的在跑:应回 (false, nil),实际 (%t, %v)", done, err)
	}
	set(ids[2], StatusFailed)
	done, err = r.pollDAGTasks(ids)
	if err == nil || err.Error() != "任务 "+ids[2]+" 执行失败" {
		t.Fatalf("有失败的应点名那条,实际 (%t, %v)", done, err)
	}
	set(ids[0], StatusCancelled)
	done, err = r.pollDAGTasks(ids)
	if err == nil || err.Error() != "任务 "+ids[0]+" 被取消" {
		t.Fatalf("按投出的顺序,头一个出问题的先点名:应是被取消的 %s,实际 (%t, %v)", ids[0], done, err)
	}

	// 去掉出问题的那两条,其余的都完成才算完成
	set(ids[3], StatusCompleted)
	done, err = r.pollDAGTasks([]string{ids[1], ids[3], ids[3]})
	if err != nil || !done {
		t.Fatalf("都完成了应回 (true, nil),实际 (%t, %v)", done, err)
	}
}
