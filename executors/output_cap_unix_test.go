//go:build !windows

package executors

import (
	"context"
	"testing"
	"time"
)

// 第五轮第四十一批:结果的大小上限(sh 路径,Linux / macOS 的 Agent)。只用修前就有的字段,可以原样放到修前的代码上跑——修前应当红。
//
// 真机上量到(修前 = 578b338,Windows):一条 stdout 约 40 MiB 的命令,Agent 把整个输出放进结果帧,超过 Relay 的 32 MiB 读上限,
// Relay 断开这条 Agent 连接。这里用 sh 脚本走同一条路:执行器先把采集封顶。

// b41BigShScript 打印约 12 MiB 的 sh 脚本(全是 x,没有换行)。
const b41BigShScript = "head -c 12582912 /dev/zero | tr '\\0' x\n"

// TestShOutputIsCapped 看长度:结果里的 stdout 必须有上限。修前整个输出都留着。
func TestShOutputIsCapped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r := NewScript().Exec(ctx, scriptPayload(t, "sh", b41BigShScript), nil)
	if !r.Success {
		t.Fatalf("期望成功,失败: %s (stderr=%q)", r.Error, r.Stderr)
	}
	if n := len(r.Stdout); n > 9<<20 {
		t.Errorf("stdout 应当封顶在 8 MiB 出头,实际 %d 字节", n)
	}
}
