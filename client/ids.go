package client

import (
	"fmt"
	"sync/atomic"
	"time"
)

var idSeq atomic.Uint64

// idNow 取纳秒戳;单独成变量是为了能测「时钟不走」的情形(见 TestSDKIDsStayUniqueWhenTheClockStandsStill)。
var idNow = func() int64 { return time.Now().UnixNano() }

// newID 进程内唯一的 ID:纳秒戳 + 递增序号。
//
// 只用纳秒戳不行——Windows 上 time.Now 连续调用常拿到同一个值:实测 200 个并发下发的任务
// 只有 12 个不同的 task_id,Relay 对重复的 task_id 回 409。序号保证同一个纳秒里的调用也各不相同。
func newID(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, idNow(), idSeq.Add(1))
}
