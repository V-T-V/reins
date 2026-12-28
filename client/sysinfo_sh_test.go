package client

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// 体检的 sh 脚本在本机真的跑一遍:输出必须是 JSON、字段齐全;有 /proc 的平台上 cpu / 内存必须是数字。
// 只在非 Windows 上跑——MSYS 的 /proc 是模拟的(/proc/stat 全 0),起进程又慢(一遍十几秒);
// 真的检验在 Linux 门禁 / CI 上(dash + 真实的 /proc)。
func TestSDKSysinfoShScriptRunsOnThisHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上的 sh 是 MSYS,/proc 是模拟的;这条在 Linux 上跑")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("没有 sh")
	}
	p := filepath.Join(t.TempDir(), "sysinfo.sh")
	if err := os.WriteFile(p, []byte(sysinfoShScript), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(sh, p).CombinedOutput()
	if err != nil {
		t.Fatalf("体检脚本失败: %v\n%s", err, out)
	}
	var info map[string]any
	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatalf("输出不是 JSON: %v\n%s", err, out)
	}
	for _, k := range []string{"hostname", "os"} {
		if s, _ := info[k].(string); s == "" {
			t.Errorf("字段 %s 为空: %+v", k, info)
		}
	}
	if _, err := os.Stat("/proc/stat"); err == nil {
		for _, k := range []string{"cpu", "memTotal", "memFree"} {
			if _, isNum := info[k].(float64); !isNum {
				t.Errorf("有 /proc 的平台上字段 %s 应是数字: %+v", k, info)
			}
		}
	}
}
