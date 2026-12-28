package main

// 传输被拒绝时带上的种类(第五轮第十二批)。以前拒绝只有一句原因;Relay 与直连监听一律回 403,
// CLI 把 403 当成「策略拦截」的终态退出码——文件不存在、路径被占用、打开失败都被报成策略拦截。

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

func TestTransferRefusalCarriesItsKind(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	src := filepath.Join(tmp, "src.bin")
	if err := os.WriteFile(src, []byte("0123456789"), 0644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(tmp, "missing.bin")
	busy := filepath.Join(tmp, "busy.bin")
	empty := filepath.Join(tmp, "empty.bin")
	if err := os.WriteFile(empty, nil, 0644); err != nil {
		t.Fatal(err)
	}
	allowAll := func(string) error { return nil }

	cases := []struct {
		name   string
		pol    func(string) error
		init   proto.FileTransferInit
		refuse string
	}{
		{"策略拒绝", func(string) error { return errors.New("越界") },
			proto.FileTransferInit{TransferID: "r1", Direction: "upload", Path: filepath.Join(tmp, "x.bin")}, proto.RefusePolicy},
		{"路径被占用", allowAll,
			proto.FileTransferInit{TransferID: "r2", Direction: "upload", Path: busy}, proto.RefuseBusy},
		{"文件不存在", allowAll,
			proto.FileTransferInit{TransferID: "r3", Direction: "download", Path: missing}, proto.RefuseNotFound},
		{"偏移越界", allowAll,
			proto.FileTransferInit{TransferID: "r4", Direction: "download", Path: src, Offset: 10}, proto.RefuseInvalid},
		{"打开失败", allowAll,
			proto.FileTransferInit{TransferID: "r5", Direction: "upload", Path: filepath.Join(tmp, "no-such-dir", "x.bin")}, proto.RefuseIO},
		// 读文件信息失败的另一种:路径里有 NUL——不是「不存在」,是 I/O 那一类
		{"路径非法", allowAll,
			proto.FileTransferInit{TransferID: "r6", Direction: "download", Path: src + "\x00"}, proto.RefuseIO},
		{"空文件上要一段", allowAll,
			proto.FileTransferInit{TransferID: "r7", Direction: "download", Path: empty, Size: 5}, proto.RefuseInvalid},
	}
	// 路径被占用:先有一个同路径的上传在传
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "holder", Direction: "upload", Path: busy, Size: 5}); !ready.Accepted {
		t.Fatalf("占位的 init 应成功: %s", ready.Reason)
	}
	t.Cleanup(func() { te.Cancel("holder") }) // 收尾:它开着 busy.bin.part

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			te.SetPolicy(c.pol)
			defer te.SetPolicy(allowAll)
			ready := te.HandleInit(c.init)
			if ready.Accepted {
				t.Fatalf("应被拒绝")
			}
			if ready.Reason == "" {
				t.Error("拒绝应带原因")
			}
			if ready.Refuse != c.refuse {
				t.Errorf("拒绝的种类 = %q, want %q(原因:%s)", ready.Refuse, c.refuse, ready.Reason)
			}
		})
	}

	// 同一个 ID 的会话还在
	ready := te.HandleInit(proto.FileTransferInit{TransferID: "holder", Direction: "upload", Path: busy, Size: 5})
	if ready.Accepted || ready.Refuse != proto.RefuseBusy {
		t.Errorf("重复的 transferID 应按「占用」拒绝: accepted=%v refuse=%q", ready.Accepted, ready.Refuse)
	}
}

// 接受的 ready 不带种类。
func TestAcceptedReadyCarriesNoKind(t *testing.T) {
	te, tmp := newDupTestEngine(t)
	src := filepath.Join(tmp, "ok.bin")
	if err := os.WriteFile(src, []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	if ready := te.HandleInit(proto.FileTransferInit{TransferID: "ok-1", Direction: "download", Path: src}); !ready.Accepted || ready.Refuse != "" {
		t.Errorf("接受的 ready 不该带种类: %+v", ready)
	}
	te.CloseAll() // 收尾:下载会话开着文件
}

// directBeginRaw 经直连 begin 发一次 init,返回状态码与应答。
func directBeginRaw(t *testing.T, srv *httptest.Server, ticketID, path, direction string, extra map[string]any) (int, map[string]any) {
	t.Helper()
	secret := "5eed5eed5eed5eed5eed5eed5eed5eed5eed5eed5eed5eed5eed5eed5eed"
	xferTickets.Add(proto.XferTicketGrant{
		TicketID: ticketID, SecretHash: ticketSecretHash(secret),
		Path: path, Direction: direction, ExpiryUnix: time.Now().Add(time.Minute).Unix(),
	})
	body := map[string]any{"path": path, "direction": direction, "transfer_id": ticketID}
	for k, v := range extra {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", srv.URL+"/xfer/begin", bytes.NewReader(raw))
	req.Header.Set("X-Reins-Ticket", ticketID+":"+secret)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("begin 失败: %v", err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// 直连 begin 被拒时按种类回状态码。以前一律 403——CLI 把 403 当成「策略拦截」的终态退出码。
func TestXferDirectRefusalMapsToItsHTTPStatus(t *testing.T) {
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	src := filepath.Join(ws, "src.bin")
	if err := os.WriteFile(src, []byte("0123456789"), 0644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(ws, "missing.bin")
	busy := filepath.Join(ws, "busy.bin")

	// 先有一个同路径的上传在传
	if code, out := directBeginRaw(t, srv, "busy-hold", busy, "upload", map[string]any{"size": 5}); code != http.StatusOK {
		t.Fatalf("占位的 begin 应成功: HTTP %d %v", code, out)
	}
	t.Cleanup(func() { transfers.Cancel("busy-hold") }) // 收尾:直连会话不归 CloseAll 管,它开着 busy.bin.part

	cases := []struct {
		name     string
		id       string
		path     string
		dir      string
		extra    map[string]any
		want     int
		wantKind string
	}{
		{"文件不存在", "gone-1", missing, "download", nil, http.StatusNotFound, proto.RefuseNotFound},
		{"路径被占用", "busy-2", busy, "upload", map[string]any{"size": 5}, http.StatusConflict, proto.RefuseBusy},
		{"偏移越界", "off-1", src, "download", map[string]any{"offset": 10}, http.StatusBadRequest, proto.RefuseInvalid},
		{"打开失败", "io-1", filepath.Join(ws, "no-such-dir", "x.bin"), "upload", map[string]any{"size": 5},
			http.StatusInternalServerError, proto.RefuseIO},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := directBeginRaw(t, srv, c.id, c.path, c.dir, c.extra)
			if code != c.want {
				t.Errorf("HTTP %d,应为 %d;应答 %v", code, c.want, out)
			}
			if out["accepted"] != false {
				t.Errorf("应答应带 accepted=false: %v", out)
			}
			if out["refuse"] != c.wantKind {
				t.Errorf("应答应带种类 %q,实际 %v", c.wantKind, out["refuse"])
			}
		})
	}
}

// 策略拦截还是 403。
func TestXferDirectPolicyRefusalStaysForbidden(t *testing.T) {
	ws := t.TempDir()
	srv := startTestDirectServer(t, ws)
	orig := transfers.policy
	transfers.SetPolicy(func(string) error { return errors.New("测试拒绝") })
	t.Cleanup(func() { transfers.policy = orig })

	code, out := directBeginRaw(t, srv, "deny-1", filepath.Join(ws, "x.bin"), "upload", map[string]any{"size": 5})
	if code != http.StatusForbidden {
		t.Errorf("策略拦截应 403,实际 HTTP %d;应答 %v", code, out)
	}
}
