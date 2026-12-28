package main

import (
	"context"
	"sync"
)

// activeTasks 维护当前正在执行的任务的取消句柄。
//
// 用于 task_cancel：Relay→Agent 下发取消时，按 taskID 找到并触发对应 context 的 cancel。
// 线程安全：多个 handleTask goroutine 并发读写。
var activeTasks = &taskTable{}

type taskTable struct {
	mu   sync.RWMutex
	jobs map[string]*taskHandle
}

// taskHandle 一段执行登记进取消表的那一条。
// 摘的时候按它比对,不按 ID 无条件删:同一个任务 ID 的两段执行会重叠(断线时被打断的那段还没退出、
// 重连后重投的那段已经开始),先结束的一段要是把 ID 整个摘掉,后一段从此就取消不了了。
type taskHandle struct {
	cancel context.CancelFunc
}

func (t *taskTable) store(id string, cancel context.CancelFunc) *taskHandle {
	h := &taskHandle{cancel: cancel}
	t.mu.Lock()
	if t.jobs == nil {
		t.jobs = make(map[string]*taskHandle)
	}
	t.jobs[id] = h
	t.mu.Unlock()
	return h
}

func (t *taskTable) load(id string) (context.CancelFunc, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	h, ok := t.jobs[id]
	if !ok {
		return nil, false
	}
	return h.cancel, true
}

// deleteIf 表里登记的还是 h 时才摘掉它。
func (t *taskTable) deleteIf(id string, h *taskHandle) {
	t.mu.Lock()
	if t.jobs[id] == h {
		delete(t.jobs, id)
	}
	t.mu.Unlock()
}

// count 返回当前活跃任务数（供 worker pool 限流 C6 用）。
func (t *taskTable) count() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.jobs)
}
