package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/V-T-V/reins/client"
)

// serve(stdin → stdout):通知不回应、空行跳过、请求逐条应答;stdin 上一行超过上限时返回错误并说明上限
// (修前 main 里的循环读到这儿静默结束、退出码 0,宿主只看到进程「正常结束」)。错误之前的请求照常得到响应。
func TestMCPServeReportsOversizedLine(t *testing.T) {
	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	in.WriteString("\n")
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":2,"method":"ping","params":"` + strings.Repeat("x", maxLine) + `"}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":3,"method":"ping"}` + "\n")
	var out bytes.Buffer
	err := serve(&in, &out, client.New("http://127.0.0.1:1", ""))
	if err == nil || !strings.Contains(err.Error(), "8MB") {
		t.Fatalf("超过上限的行应返回带上限说明的错误,实际 %v", err)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("应只有 id=1 的一条响应(通知不回应、超限之后不再读),实际 %d 条:\n%s", len(lines), out.String())
	}
	var resp struct {
		ID     int `json:"id"`
		Result struct{}
	}
	if json.Unmarshal([]byte(lines[0]), &resp) != nil || resp.ID != 1 {
		t.Errorf("响应不对: %s", lines[0])
	}
}

// 正常输入:每条请求一行响应,按顺序;通知没有响应;stdin 关闭后返回 nil。
func TestMCPServeAnswersEachRequestOnce(t *testing.T) {
	var in bytes.Buffer
	for i := 1; i <= 3; i++ {
		in.WriteString(`{"jsonrpc":"2.0","id":` + string(rune('0'+i)) + `,"method":"ping"}` + "\n")
	}
	in.WriteString(`not json at all` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9}}` + "\n")
	var out bytes.Buffer
	if err := serve(&in, &out, client.New("http://127.0.0.1:1", "")); err != nil {
		t.Fatalf("serve: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("应 4 条响应(3 条 ping + 1 条 parse error),实际 %d:\n%s", len(lines), out.String())
	}
	for i := 0; i < 3; i++ {
		var resp struct {
			ID int `json:"id"`
		}
		if json.Unmarshal([]byte(lines[i]), &resp) != nil || resp.ID != i+1 {
			t.Errorf("第 %d 条响应不对: %s", i+1, lines[i])
		}
	}
	if !strings.Contains(lines[3], "-32700") {
		t.Errorf("不是 JSON 的那行应回 parse error,实际 %s", lines[3])
	}
}
