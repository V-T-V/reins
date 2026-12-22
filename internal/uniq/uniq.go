// Package uniq 提供进程内严格递增的「纳秒戳」,给任务 / 传输 ID 用。
//
// Windows 的 time.Now 连续调用常返回相同时刻(实测同值):裸的 UnixNano 拼出来的 ID 在同一瞬间会撞——
// Relay 上同时提交 40 个电源操作只剩 18 条记录(其余互相覆盖),CLI 上 200 个任务 ID 里 56 个相同。
package uniq

import (
	"sync/atomic"
	"time"
)

// now 取时间的函数;测试把它钉成不动的时钟。
var now = time.Now

// last 已发出的最大值。
var last atomic.Int64

// Nano 返回严格递增的纳秒戳:同进程内每次调用必大于上一次;时钟不动或回拨时退化为 last+1。
func Nano() int64 {
	for {
		n := now().UnixNano()
		prev := last.Load()
		if n > prev && last.CompareAndSwap(prev, n) {
			return n
		}
		if last.CompareAndSwap(prev, prev+1) {
			return prev + 1
		}
	}
}
