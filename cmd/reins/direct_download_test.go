package main

// 直连下载的长度对账(第五轮第十一批):Agent 报的文件大小是 CLI 手里唯一可靠的依据——
// trailer 经代理可能被剥;Agent 那头下载流到点被掐断时,响应也会正常收尾。
// 以前只看「读的时候没报错」:半截文件被 rename 成正式文件。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDirectDownloadRejectsTruncatedBody(t *testing.T) {
	oldQuiet := syncQuiet.Load()
	syncQuiet.Store(true) // 进度条不往测试输出里打
	t.Cleanup(func() { syncQuiet.Store(oldQuiet) })

	cases := []struct {
		name          string
		declared, got int
		withTrailer   bool
	}{
		{"没有 trailer、少了", 1000, 400, false},
		{"有 trailer、少了", 1000, 400, true},
		{"多出来", 1000, 1200, false},
		{"正好", 1000, 1000, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resetDirectState(t)
			full := bytes.Repeat([]byte("D"), c.declared)
			agent := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/xfer/probe":
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "agent": "ag-1"})
				case "/xfer/begin":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"accepted": true, "transfer_id": "dl-1", "size": c.declared, "data_token": "tok-1",
					})
				case "/xfer/fetch":
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Trailer", "X-Xfer-Sha256")
					w.WriteHeader(http.StatusOK)
					if c.got <= c.declared {
						_, _ = w.Write(full[:c.got])
					} else {
						_, _ = w.Write(append(append([]byte(nil), full...), bytes.Repeat([]byte("X"), c.got-c.declared)...))
					}
					if c.withTrailer {
						sum := sha256.Sum256(full[:c.got])
						w.Header().Set(http.TrailerPrefix+"X-Xfer-Sha256", hex.EncodeToString(sum[:]))
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(agent.Close)
			relay := fakeRelayDirect(t, true, []string{agent.Listener.Addr().String()}, "sec-1")

			dir := t.TempDir()
			local := filepath.Join(dir, "out.bin")
			err := tryDirectDownloadFile(config{relay: relay.URL}, "ag-1", "remote.bin", local)

			if c.got == c.declared {
				if err != nil {
					t.Fatalf("长度正好应成功: %v", err)
				}
				if got, _ := os.ReadFile(local); !bytes.Equal(got, full) {
					t.Errorf("落盘内容不符: %d bytes", len(got))
				}
				return
			}
			if err == nil {
				t.Errorf("声明 %d 字节、只拿到 %d 字节却报了成功:半截文件被 rename 成 %s", c.declared, c.got, local)
			}
			if _, statErr := os.Stat(local); statErr == nil {
				t.Errorf("不完整的下载不该留下正式文件 %s", local)
			}
			if _, statErr := os.Stat(local + ".dlpart"); statErr == nil {
				t.Errorf("不完整的下载应清掉 .dlpart")
			}
		})
	}
}
