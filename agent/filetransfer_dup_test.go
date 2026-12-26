package main

// 重复的 transferID:同一个 ID 的会话还在,再来一个 init 不能把它顶掉。
// 以前是无条件覆盖:旧会话的文件句柄没人关、它占着的路径要到重连才清。

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/V-T-V/reins/proto"
)

func newDupTestEngine(t *testing.T) (*TransferEngine, string) {
	t.Helper()
	tmp := t.TempDir()
	return &TransferEngine{
		sessions:  make(map[string]*transferSession),
		pathInUse: make(map[string]string),
		policy:    &fileTransferPolicy{check: allowAllPaths},
		workspace: tmp,
	}, tmp
}

func (te *TransferEngine) session(id string) (*transferSession, bool) {
	te.mu.Lock()
	defer te.mu.Unlock()
	s, ok := te.sessions[id]
	return s, ok
}

// 下载方向:同一个 ID 再 init(想换一个文件)→ 拒绝,旧会话原样还在、照常能传完;传完之后这个 ID 才能再用。
func TestTransferInitRejectsDuplicateDownloadID(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	fileA := filepath.Join(tmp, "a.bin")
	fileB := filepath.Join(tmp, "b.bin")
	if err := os.WriteFile(fileA, []byte("CONTENT-A"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("CONTENT-B"), 0644); err != nil {
		t.Fatal(err)
	}

	ready1 := te.HandleInit(proto.FileTransferInit{TransferID: "dup-1", Direction: "download", Path: fileA})
	if !ready1.Accepted {
		t.Fatalf("第一次 init 应成功: %s", ready1.Reason)
	}
	first, _ := te.session("dup-1")
	if first == nil {
		t.Fatal("第一次 init 之后会话表里应有这个会话")
	}

	ready2 := te.HandleInit(proto.FileTransferInit{TransferID: "dup-1", Direction: "download", Path: fileB})
	if ready2.Accepted {
		t.Fatal("同一个 transferID 的第二个 init 应被拒绝")
	}
	if ready2.Reason == "" {
		t.Error("拒绝时应给出 reason")
	}
	if got, ok := te.session("dup-1"); !ok || got != first {
		t.Fatal("第二个 init 把旧会话顶掉了")
	}
	if n := te.ActiveSessions(); n != 1 {
		t.Errorf("会话表里应只有那一个会话,实际 %d 个", n)
	}

	// 旧会话照常可用:把它传完,拿到的是最初那个文件的内容
	var got []byte
	done := make(chan proto.FileTransferComplete, 1)
	go te.streamDownload(t.Context(), "dup-1", func(b []byte) error { got = append(got, b...); return nil }, nil,
		func(proto.FileTransferProgress) {}, func(c proto.FileTransferComplete) { done <- c })
	c := <-done
	if !c.Success || string(got) != "CONTENT-A" {
		t.Fatalf("旧会话应照常传完最初那个文件: success=%v 内容=%q err=%s", c.Success, got, c.Error)
	}
	if _, ok := te.session("dup-1"); ok {
		t.Fatal("传完之后会话应已清掉")
	}

	// 会话结束了,这个 ID 就能再用
	ready3 := te.HandleInit(proto.FileTransferInit{TransferID: "dup-1", Direction: "download", Path: fileB})
	if !ready3.Accepted {
		t.Errorf("旧会话结束后同一个 ID 应能重新 init: %s", ready3.Reason)
	}
	te.Cancel("dup-1")
}

// 上传方向:同一个 ID 换个路径再 init → 拒绝;旧会话结束时它占着的路径要正常放掉
// (以前第二个 init 把会话表里的那一条换成新路径的,旧会话收尾时放的是新路径,旧路径一直占着)。
func TestTransferInitRejectsDuplicateUploadIDAndKeepsThePathClaim(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	targetA := filepath.Join(tmp, "a.bin")
	targetB := filepath.Join(tmp, "b.bin")

	ready1 := te.HandleInit(proto.FileTransferInit{TransferID: "dup-2", Direction: "upload", Path: targetA, Size: 10})
	if !ready1.Accepted {
		t.Fatalf("第一次 init 应成功: %s", ready1.Reason)
	}
	ready2 := te.HandleInit(proto.FileTransferInit{TransferID: "dup-2", Direction: "upload", Path: targetB, Size: 10})
	if ready2.Accepted {
		t.Fatal("同一个 transferID 的第二个 init 应被拒绝")
	}

	te.Cancel("dup-2") // 旧会话结束
	te.mu.Lock()
	_, stuck := te.pathInUse[pathKey(targetA)]
	te.mu.Unlock()
	if stuck {
		t.Error("旧会话结束了,它占着的路径没放掉(以后往这个路径的上传会一直被拒)")
	}

	ready3 := te.HandleInit(proto.FileTransferInit{TransferID: "fresh", Direction: "upload", Path: targetA, Size: 10})
	if !ready3.Accepted {
		t.Errorf("路径放掉之后别的传输应能用它: %s", ready3.Reason)
	}
	te.Cancel("fresh")
}

// 被拒的 init(路径被别的传输占着)不能把 ID 一直占着:下一次同 ID 的 init 该怎样还怎样。
func TestTransferInitReleasesTheIDWhenItIsRefused(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	target := filepath.Join(tmp, "busy.bin")

	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "owner", Direction: "upload", Path: target, Size: 10}); !ready.Accepted {
		t.Fatalf("owner 应成功: %s", ready.Reason)
	}
	ready := te.HandleInit(proto.FileTransferInit{TransferID: "loser", Direction: "upload", Path: target, Size: 10})
	if ready.Accepted {
		t.Fatal("路径被占着应被拒")
	}
	te.Cancel("owner")

	// loser 这次被拒过:同 ID 再来(路径空出来了)应成功
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "loser", Direction: "upload", Path: target, Size: 10}); !ready.Accepted {
		t.Errorf("被拒过的 ID 不该一直占着: %s", ready.Reason)
	}
	te.Cancel("loser")
}
