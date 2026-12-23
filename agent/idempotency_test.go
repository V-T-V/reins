package main

import (
	"testing"

	"github.com/V-T-V/reins/proto"
)

// TestIdempotencyCacheHitMiss 验证幂等缓存命中/未命中。
func TestIdempotencyCacheHitMiss(t *testing.T) {
	c := &idemCache{ttl: 60e9} // 60s
	task := proto.TaskRequest{TaskID: "t1", IdempotencyKey: "key-abc"}

	// 未命中
	if _, hit := c.get(keyFor(task)); hit {
		t.Fatal("初始应未命中")
	}

	// 存入
	c.put(keyFor(task), proto.TaskResult{Success: true, Stdout: "done"})

	// 命中
	r, hit := c.get(keyFor(task))
	if !hit {
		t.Fatal("存入后应命中")
	}
	if r.Stdout != "done" {
		t.Fatalf("结果不符: %+v", r)
	}

	// 不同 key 未命中
	if _, hit := c.get("other-key"); hit {
		t.Fatal("其他 key 应未命中")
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
