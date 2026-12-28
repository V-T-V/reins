package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestTransferDownloadRejectsGET 钉住控制台「下载文件」依赖的契约(第五轮第三十七批):/api/transfer/download 只认 POST。
//
// 控制台从上线起用 GET 打这个地址(<a href>、没写 method 的 fetch)——Relay 一律回 405,Chromium 把这个下载取消掉,
// 页面 2 秒后还写「下载已启动」。修法是控制台改成表单 POST,路由不放开 GET(能从 Agent 往管理员机器上
// 拉文件的下载,不做成一个链接就能触发的 GET)。这条用例让「把路由改成也认 GET」在 Relay 这头也有个说法。
func TestTransferDownloadRejectsGET(t *testing.T) {
	_, srv := newUploadRelay(t)
	path := "/api/transfer/download?agent_id=dl-method&path=ws%2Fp.bin"
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req, err := http.NewRequest(method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: 状态码 = %d,期望 405(响应: %.100s)", method, resp.StatusCode, raw)
		}
		if allow := resp.Header.Get("Allow"); !strings.Contains(allow, http.MethodPost) {
			t.Errorf("%s: Allow = %q,应含 POST", method, allow)
		}
	}

	// POST 才进得到处理函数:没有这个 Agent → 404 的 JSON(不是 405 的纯文本)
	posted := isoRequest(t, srv, http.MethodPost, path, "", nil)
	isoWantCode(t, posted, http.StatusNotFound, "POST 进得到处理函数")
	if _, ok := posted.body["error"]; !ok {
		t.Errorf("POST 的应答应是 JSON 报错,实际: %.200s", posted.raw)
	}
}
