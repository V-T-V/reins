package client

// 整文件下载的长度对账(第五轮第十六批)。Relay 在整文件下载的应答头里带文件大小(X-Xfer-Size,2026-12-25 起)。
// 应答正常收尾了、字节却不够的事是有的:Agent 断线之后 Relay 掐断连接,中间的代理可能把它「理顺」成正常收尾。
// 修前 SDK 的 Download 只看「读的时候没报错」——半截文件当完整的交给调用方、返回 nil。

import (
	"bytes"
	"net/http"
	"testing"
)

func TestSDKDownloadRejectsAShortBody(t *testing.T) {
	for _, c := range []struct {
		name, sizeHeader, body string
		wantErr                bool
	}{
		{"应答头说 20 字节、只来了 8 个", "20", "payload-", true},
		{"长度对得上", "8", "payload-", false},
		{"没有应答头(老 Relay):没法对,照旧", "", "payload-", false},
		{"应答头不是数字:没法对,照旧", "abc", "payload-", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSDKRelay(t, nil)
			r.other = func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != http.MethodPost || req.URL.Path != "/api/transfer/download" {
					return false
				}
				if c.sizeHeader != "" {
					w.Header().Set("X-Xfer-Size", c.sizeHeader)
				}
				_, _ = w.Write([]byte(c.body))
				return true
			}
			var buf bytes.Buffer
			err := r.client().Files().Download("a1", "/ws/a.bin", &buf)
			if c.wantErr && err == nil {
				t.Fatalf("应答只有 %d 字节(X-Xfer-Size 说 %s),Download 却把半截当完整的交出去了", buf.Len(), c.sizeHeader)
			}
			if !c.wantErr && (err != nil || buf.String() != c.body) {
				t.Fatalf("应原样交出 %d 字节,实际 err=%v、%d 字节", len(c.body), err, buf.Len())
			}
		})
	}
}
