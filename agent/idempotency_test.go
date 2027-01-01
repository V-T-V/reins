package main

import (
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// TestIdempotencyCacheHitMiss 验证幂等缓存命中/未命中。
func TestIdempotencyCacheHitMiss(t *testing.T) {
	c := &idemCache{ttl: 60e9} // 60s
	task := proto.TaskRequest{TaskID: "t1", IdempotencyKey: "key-abc"}

	// 未命中
	if state, _, _ := c.claim(keyFor(task)); state != idemExecute {
		t.Fatal("初始应是「由认领的那一帧执行」")
	}

	// 存入
	c.put(keyFor(task), proto.TaskResult{Success: true, Stdout: "done"})

	// 命中
	state, r, _ := c.claim(keyFor(task))
	if state != idemReplay {
		t.Fatal("存入后应命中")
	}
	if r.Stdout != "done" {
		t.Fatalf("结果不符: %+v", r)
	}

	// 不同 key 未命中
	if state, _, _ := c.claim("other-key"); state != idemExecute {
		t.Fatal("其他 key 应是「由认领的那一帧执行」")
	}
}

// TestIdemCacheARunningEntryIsWaitedOnThenReplayed 执行中的条目:再认领拿到的是「正在执行」和它的 done,
// 结果存进去之后 done 关闭、再认领拿到结果。
func TestIdemCacheARunningEntryIsWaitedOnThenReplayed(t *testing.T) {
	c := &idemCache{ttl: time.Minute}
	if state, _, _ := c.claim("k"); state != idemExecute {
		t.Fatalf("第一次认领应是执行,实际 %v", state)
	}
	state, _, done := c.claim("k")
	if state != idemRunning || done == nil {
		t.Fatalf("执行中再认领应是「正在执行」并拿到 done,实际 %v", state)
	}
	select {
	case <-done:
		t.Fatal("还在执行,done 不该关")
	default:
	}
	c.put("k", proto.TaskResult{Success: true, Stdout: "done"})
	select {
	case <-done:
	default:
		t.Fatal("存入结果之后 done 该关了")
	}
	state, got, _ := c.claim("k")
	if state != idemReplay || got.Stdout != "done" {
		t.Fatalf("done 关了之后认领应拿到结果,实际 %v %+v", state, got)
	}
}

// TestIdemCacheAbandonLetsTheNextClaimExecute 放弃(panic 出来的失败不存)之后:done 关闭、再认领轮到自己执行;
// 已经写上结果的条目不被放弃动掉。
func TestIdemCacheAbandonLetsTheNextClaimExecute(t *testing.T) {
	c := &idemCache{ttl: time.Minute}
	c.claim("k")
	_, _, done := c.claim("k")
	c.abandon("k")
	select {
	case <-done:
	default:
		t.Fatal("放弃之后 done 该关了")
	}
	if state, _, _ := c.claim("k"); state != idemExecute {
		t.Fatalf("放弃之后认领应是执行,实际 %v", state)
	}
	c.put("k", proto.TaskResult{Success: true, Stdout: "done"})
	c.abandon("k")
	if state, _, _ := c.claim("k"); state != idemReplay {
		t.Fatalf("有结果的条目不该被放弃动掉,实际 %v", state)
	}
}

// TestIdemCacheSweepKeepsRunningEntries 过期清理只清有结果的:执行中的不过期(它执行完自己会换成结果或者让出位子)。
func TestIdemCacheSweepKeepsRunningEntries(t *testing.T) {
	c := &idemCache{ttl: 50 * time.Millisecond}
	c.claim("running")
	c.put("done", proto.TaskResult{})
	time.Sleep(60 * time.Millisecond)
	c.sweep()
	if _, ok := c.m["running"]; !ok {
		t.Error("执行中的不该被过期清掉")
	}
	if _, ok := c.m["done"]; ok {
		t.Error("过期的结果该被清掉")
	}
}

// TestIdempotencyFallbackToTaskID 验证无 IdempotencyKey 时用 TaskID。
func TestIdempotencyFallbackToTaskID(t *testing.T) {
	task := proto.TaskRequest{TaskID: "fallback-id"} // 无 IdempotencyKey
	if keyFor(task) != "fallback-id" {
		t.Fatalf("应 fallback 到 TaskID，得到 %s", keyFor(task))
	}

	task2 := proto.TaskRequest{TaskID: "x", IdempotencyKey: "explicit"}
	if keyFor(task2) != "explicit" {
		t.Fatalf("应优先用 IdempotencyKey，得到 %s", keyFor(task2))
	}
}
