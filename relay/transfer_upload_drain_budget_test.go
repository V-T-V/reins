package main

// 上传被拒时替客户端读请求体的两条预算(第三十八批):时间(请求体发不完)与字节(请求体比预算大)。

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// TestUploadRefusalDrainHasTimeBudget 请求体一直不发完(慢客户端 / 卡住的客户端):到时间预算就应答,不陪着等。
func TestUploadRefusalDrainHasTimeBudget(t *testing.T) {
	oldTimeout := uploadDrainTimeout
	uploadDrainTimeout = 300 * time.Millisecond
	t.Cleanup(func() { uploadDrainTimeout = oldTimeout })

	srv, results := newDrainRelay(t, Config{Dev: true, Addr: ":0"})
	startRefusingUploadSpy(t, srv, "spy-slow", proto.RefuseIO, "打开文件失败: 目标目录不存在")
	waitAgentsOnline(t, srv, "spy-slow")

	pr, pw := io.Pipe()
	go func() {
		// 慢客户端:每 150ms 才发一块 64 KB——时间预算(300ms)里最多到两三块,离字节预算(64 MB)远得很,
		// 所以能让替读停下来的只有时间(变异体试出来的:写得快时字节预算先到,「没有时间预算」的变异体杀不掉)。
		chunk := make([]byte, 64<<10)
		for {
			if _, err := pw.Write(chunk); err != nil {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/transfer/upload?agent_id=spy-slow&path=ws%2Fblob.bin&transfer_id=ref-slow", pr)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp, derr := (&http.Client{}).Do(req.WithContext(ctx))
	elapsed := time.Since(start)
	_ = pw.Close()
	cancel()
	if derr != nil {
		t.Fatalf("请求体发不完时也应拿到应答: %v", derr)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(raw), "目标目录不存在") {
		t.Errorf("应答应是 Agent 的拒绝(500 + 原因),实际 %d: %.200s", resp.StatusCode, raw)
	}
	if elapsed > 5*time.Second {
		t.Errorf("等了 %s 才应答:时间预算(300ms)没生效", elapsed.Truncate(time.Millisecond))
	}
	got := <-results
	if got.eof {
		t.Errorf("请求体本来发不完,却读到了 EOF(读数 %d)", got.n)
	}
	if got.n > 8*(64<<10) {
		t.Errorf("时间预算到了还在读:读了 %d 字节(每 150ms 一块 64 KB,300ms 的预算里不该超过 8 块)", got.n)
	}
}

// TestUploadRefusalDrainHasByteBudget 请求体比字节预算大:读到预算就应答。
func TestUploadRefusalDrainHasByteBudget(t *testing.T) {
	oldMax, oldTimeout := uploadDrainMaxBytes, uploadDrainTimeout
	uploadDrainMaxBytes, uploadDrainTimeout = 100<<10, 5*time.Second
	t.Cleanup(func() { uploadDrainMaxBytes, uploadDrainTimeout = oldMax, oldTimeout })

	srv, results := newDrainRelay(t, Config{Dev: true, Addr: ":0"})
	startRefusingUploadSpy(t, srv, "spy-cap", proto.RefuseIO, "打开文件失败: 目标目录不存在")
	waitAgentsOnline(t, srv, "spy-cap")
	body := bytes.Repeat([]byte("x"), 600<<10)
	code, respBody := postUploadRaw(t, srv, "agent_id=spy-cap&path=ws%2Fblob.bin&transfer_id=ref-cap", "", body)
	if code != http.StatusInternalServerError || !strings.Contains(respBody, "目标目录不存在") {
		t.Errorf("应答应是 Agent 的拒绝(500 + 原因),实际 %d: %.200s", code, respBody)
	}
	got := <-results
	if got.eof || got.n > uploadDrainMaxBytes+256<<10 {
		t.Errorf("超出字节预算还在读:读了 %d 字节(预算 %d)", got.n, uploadDrainMaxBytes)
	}
}
