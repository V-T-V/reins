//go:build windows

package executors

import (
	"context"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 第五轮第四十一批:结果的大小上限(PowerShell 路径)。只用修前就有的字段,可以原样放到修前的代码上跑——修前应当红。
//
// 真机上量到(修前 = 578b338):一条 stdout 约 40 MiB 的命令,Agent 把整个输出放进结果帧,超过 Relay 的 32 MiB 读上限,
// Relay 断开这条 Agent 连接:结果丢了、任务卡在 acknowledged,5 分钟后被重投,Agent 用幂等缓存里那份超大结果再发一次、
// 连接又断,直到投递次数用完。执行器这头先把采集封顶(进程打印多少,Agent 的内存都不跟着涨,结果帧里只留开头一段)。

// b41BigOutputCommand 打印约 12 MiB 的命令(3072 行,每行 4096 个 x)。
const b41BigOutputCommand = "$l = 'x' * 4096; 1..3072 | ForEach-Object { $l }"

// TestPowerShellOutputIsCapped 看长度:结果里的 stdout 必须有上限。修前整个输出都留着。
func TestPowerShellOutputIsCapped(t *testing.T) {
	payload, _ := jsonMarshal(proto.PowerShellTask{Command: b41BigOutputCommand})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r := NewPowerShell().Exec(ctx, payload, nil)
	if !r.Success {
		t.Fatalf("期望成功,失败: %s (stderr=%q)", r.Error, r.Stderr)
	}
	if n := len(r.Stdout); n > 9<<20 {
		t.Errorf("stdout 应当封顶在 8 MiB 出头,实际 %d 字节", n)
	}
}

// TestScriptPS1OutputIsCapped script 执行器(库里的脚本、.ps1 文件)走的是另一段采集代码:同样封顶。
func TestScriptPS1OutputIsCapped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r := NewScript().Exec(ctx, scriptPayload(t, "ps1", b41BigOutputCommand), nil)
	if !r.Success {
		t.Fatalf("期望成功,失败: %s (stderr=%q)", r.Error, r.Stderr)
	}
	if n := len(r.Stdout); n > 9<<20 {
		t.Errorf("stdout 应当封顶在 8 MiB 出头,实际 %d 字节", n)
	}
}
