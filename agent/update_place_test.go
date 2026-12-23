package main

// 自更新「新二进制落位失败」时的回滚:旧 exe 必须回到正位。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 新二进制既改不进正位、也拷不进正位(比如被安全软件拦了):旧 exe 已经挪成 .old-running 了,
// 必须放回去——连「改回去」也被拦时就按字节拷回去。任务结果照实说。
func TestExecUpdatePutsTheOldBinaryBackWhenPlacementFails(t *testing.T) {
	exe, _, marker := useFakeExe(t)
	dir := filepath.Dir(exe)
	newBin := filepath.Join(dir, "new.bin")
	if err := os.WriteFile(newBin, []byte("NEW-BINARY"), 0755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("NEW-BINARY"))

	realRename, realCopy := renameFile, copyBinary
	renameFile = func(from, to string) error {
		if filepath.Clean(to) == filepath.Clean(exe) {
			return errors.New("rename 被拒(模拟安全软件拦截)")
		}
		return realRename(from, to)
	}
	copyBinary = func(src, dst string) error { return errors.New("copy 也被拒") }
	t.Cleanup(func() { renameFile, copyBinary = realRename, realCopy })

	payload, _ := json.Marshal(proto.UpdateTask{
		BinaryPath: newBin,
		SHA256:     hex.EncodeToString(sum[:]),
		Version:    "v9.9.9",
	})
	res := updateExec.execUpdate(payload)

	if res.Success {
		t.Fatalf("落位失败却报成功: %s", res.Stdout)
	}
	if got := mustRead(t, exe); got != "NEW-BINARY" { // useFakeExe 里的现役二进制
		t.Errorf("落位失败后正位上应是原来的二进制,实际: %q", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("更新没成,待确认标记该删掉(否则下次启动会触发回滚;err=%v)", err)
	}
	if pendingRestart {
		t.Error("更新没成就不该标记重启")
		pendingRestart = false
	}
	if _, err := os.Stat(exe + ".bak"); err != nil {
		t.Errorf("备份应已写好(留待下次;err=%v)", err)
	}
}
