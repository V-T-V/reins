package main

// 文件传输被 Relay 拒绝时的退出码(第五轮第十二批)。
// 只有 403 是「策略拦截」(退出码 5)。以前 Relay 对 Agent 的任何拒绝都回 403——文件不存在、路径被占用
// 也被报成策略拦截。Relay 那头已经按拒绝的种类回状态码,这里钉住 CLI 的映射。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileTransferRefusalsByHTTPStatus(t *testing.T) {
	for _, c := range []struct {
		name           string
		status         int
		dlWant, upWant int
	}{
		{"策略拦截", http.StatusForbidden, exitBlocked, exitBlocked},
		{"文件不存在 / Agent 不在线", http.StatusNotFound, exitNotFound, exitGeneric},
		{"路径被占用", http.StatusConflict, exitGeneric, exitGeneric},
		{"请求不对", http.StatusBadRequest, exitGeneric, exitGeneric},
		{"Agent 那头打开失败", http.StatusInternalServerError, exitGeneric, exitGeneric},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetDirectState(t)
			fr := newFakeRelay(t)
			fr.on("POST", "/api/transfer/download", jsonHandler(c.status, `{"error":"agent 拒绝: 测试拒绝"}`))
			fr.on("POST", "/api/transfer/upload", jsonHandler(c.status, `{"error":"agent 拒绝: 测试拒绝"}`))

			var err error
			_ = captureStdout(t, func() {
				err = fileDownload(fr.cfg(), []string{"-a", "a1", "remote.bin", filepath.Join(t.TempDir(), "out.bin")})
			})
			if err == nil {
				t.Fatal("下载应报错")
			}
			if got := exitCodeOf(err); got != c.dlWant {
				t.Errorf("下载被回 %d:退出码应是 %d,实际 %d(%v)", c.status, c.dlWant, got, err)
			}

			local := filepath.Join(t.TempDir(), "up.bin")
			if err := os.WriteFile(local, []byte("payload"), 0644); err != nil {
				t.Fatal(err)
			}
			_ = captureStdout(t, func() {
				err = fileUpload(fr.cfg(), []string{"-a", "a1", local, "remote.bin"})
			})
			if err == nil {
				t.Fatal("上传应报错")
			}
			if got := exitCodeOf(err); got != c.upWant {
				t.Errorf("上传被回 %d:退出码应是 %d,实际 %d(%v)", c.status, c.upWant, got, err)
			}
		})
	}
}

// 直连 begin 的状态码同样映射:404 是「资源未找到」,409 是普通错误(回落中继,那边多半也忙)。
// 「路径被占用」「请求不对」「打开失败」没有专门的退出码,都是普通错误(1)。
func TestDirectBeginMapsRefusalsToExitKinds(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		want   int
	}{
		{"策略拦截", http.StatusForbidden, exitBlocked},
		{"文件不存在", http.StatusNotFound, exitNotFound},
		{"路径被占用", http.StatusConflict, exitGeneric},
		{"请求不对", http.StatusBadRequest, exitGeneric},
		{"打开失败", http.StatusInternalServerError, exitGeneric},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetDirectState(t)
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(`{"accepted":false,"reason":"测试拒绝"}`))
			}))
			t.Cleanup(stub.Close)
			ds := &directSession{ticketID: "t", secret: "s", baseURL: stub.URL}

			_, err := ds.begin("x.bin", "upload", nil)
			if err == nil {
				t.Fatal("begin 被拒应报错")
			}
			if got := exitCodeOf(err); got != c.want {
				t.Errorf("直连 begin 回 %d:退出码应是 %d,实际 %d(%v)", c.status, c.want, got, err)
			}
		})
	}
}

// 直连被 Agent 明确拒绝(策略拦截 / 文件不存在)是终态:中继路径问的是同一个 Agent、同样会被拒,
// 不该回落再跑一趟。上传方向一直如此;下载方向漏了——回落之后退出码没错,只是多一趟请求,
// 外加一行误导人的「回落中继路径」。(上传不会因为「文件不存在」被拒,所以那一格没有。)
func TestDirectRefusalDoesNotFallBack(t *testing.T) {
	oldQuiet := syncQuiet.Load()
	syncQuiet.Store(true) // 进度条不往测试输出里打
	t.Cleanup(func() { syncQuiet.Store(oldQuiet) })

	const (
		download, upload = "download", "upload"
	)
	for _, c := range []struct {
		name, dir string
		status    int
		want      int
	}{
		{"下载被策略拦截", download, http.StatusForbidden, exitBlocked},
		{"下载的文件不存在", download, http.StatusNotFound, exitNotFound},
		{"上传被策略拦截", upload, http.StatusForbidden, exitBlocked},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetDirectState(t)
			agent := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/xfer/probe":
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "agent": "a1"})
				case "/xfer/begin":
					w.WriteHeader(c.status)
					_, _ = w.Write([]byte(`{"accepted":false,"reason":"测试拒绝"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(agent.Close)

			fr := newFakeRelay(t)
			fr.on("POST", "/api/transfer/direct", jsonHandler(http.StatusOK,
				`{"direct":true,"ticket_id":"tid-1","secret":"sec-1","addrs":["`+agent.Listener.Addr().String()+`"],"expiry_unix":4102444800}`))
			// 中继路径:同一个 Agent,同样拒绝
			relayPath := "/api/transfer/" + c.dir
			fr.on("POST", relayPath, jsonHandler(c.status, `{"error":"agent 拒绝: 测试拒绝"}`))

			local := filepath.Join(t.TempDir(), "local.bin")
			var err error
			stderr := captureStderr(t, func() {
				_ = captureStdout(t, func() {
					if c.dir == download {
						err = fileDownload(fr.cfg(), []string{"-a", "a1", "remote.bin", local})
					} else {
						if werr := os.WriteFile(local, []byte("payload"), 0644); werr != nil {
							t.Fatal(werr)
						}
						err = fileUpload(fr.cfg(), []string{"-a", "a1", local, "remote.bin"})
					}
				})
			})
			if err == nil {
				t.Fatal("被拒应报错")
			}
			if got := exitCodeOf(err); got != c.want {
				t.Errorf("直连被回 %d:退出码应是 %d,实际 %d(%v)", c.status, c.want, got, err)
			}
			if n := len(fr.requests("POST", relayPath)); n != 0 {
				t.Errorf("直连已经被 Agent 拒绝(%d),却又回落中继跑了 %d 趟", c.status, n)
			}
			if strings.Contains(stderr, "回落中继路径") {
				t.Errorf("被 Agent 明确拒绝不该再提「回落中继路径」: %q", stderr)
			}
		})
	}
}
