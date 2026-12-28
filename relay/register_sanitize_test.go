package main

// Agent 注册自报字段的收敛(relay/register_sanitize.go)。

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/V-T-V/reins/proto"
)

// h3DialRaw 拨一条连接并发送任意内容的 register(不走 isoDial 的固定字段)。
func h3DialRaw(t *testing.T, srv *httptest.Server, token string, reg proto.Register) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/agent", &websocket.DialOptions{HTTPHeader: hdr}) //nolint:bodyclose // coder/websocket:成功时 resp.Body 为 nil
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	t.Cleanup(func() { c.CloseNow() })
	c.SetReadLimit(1 << 20)
	regEnv, _ := proto.NewEnvelope(proto.TypeRegister, reg.AgentID, "relay", reg)
	if err := c.Write(ctx, websocket.MessageText, mustJSON(regEnv)); err != nil {
		t.Fatalf("register 发送失败: %v", err)
	}
}

// h3CaptureEvent 以给定凭据订阅事件流,返回第一条 kind 匹配且 data 含 mark 的事件 data。
func h3CaptureEvent(t *testing.T, srv *httptest.Server, token, kind, mark string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req) //nolint:bodyclose // 长连接响应体在函数返回时关闭
	if err != nil {
		t.Fatalf("SSE 订阅失败: %v", err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	event, data := "", ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			data = ""
		case strings.HasPrefix(line, "data:"):
			data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		case line == "":
			if event == kind && strings.Contains(data, mark) {
				return data
			}
			event, data = "", ""
		}
	}
	t.Fatalf("3 秒内没有等到 %s 事件(含 %q)", kind, mark)
	return ""
}

func hasControlOrFormat(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == '\u202e' || r == '\u200b'
	})
}

// TestAgentRegistrationDisplayFieldsSanitized 实证(修前红):注册只校验 agent ID,capabilities /
// hostname / version / tags 原样进注册表、/api/agents 与 agent_online 事件——公开的部署 Token
// 就能注册一个 capabilities 里带 HTML 的 Agent,控制台把能力列表不加转义地拼进 innerHTML,
// 全局管理员一打开页面脚本就执行;hostname 里的 ESC / 换行则进了 CLI 终端与日志。
func TestAgentRegistrationDisplayFieldsSanitized(t *testing.T) {
	r, srv, _ := newIsoRelay(t)
	captured := make(chan string, 1)
	go func() { captured <- h3CaptureEvent(t, srv, isoAdmin, proto.TypeAgentOnline, "agent-evil-01") }()

	h3DialRaw(t, srv, isoDeploy, proto.Register{
		AgentID:  "agent-evil-01",
		Hostname: "h\x1b]0;pwned\x07st\r\n[agent] 伪造的日志行",
		OS:       "windows/amd64",
		Version:  strings.Repeat("9", 300),
		Capabilities: []string{
			"powershell", "<img src=x onerror=boom()>", "powershell", "\x1b[2Jscript", "script",
		},
		Tags: map[string]string{
			"env": "prod", "<b>k</b>": "<script>boom()</script>", "": "x",
			"rl": "a\u202eb", "nl": "a\nb",
		},
	})
	isoWaitOnline(t, r, "agent-evil-01", true)

	var list struct {
		Agents []proto.Register `json:"agents"`
	}
	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/agents", isoAdmin, nil), http.StatusOK, "读 Agent 清单")
	if err := json.Unmarshal([]byte(res.raw), &list); err != nil {
		t.Fatalf("清单不是合法 JSON: %v", err)
	}
	var got *proto.Register
	for i := range list.Agents {
		if list.Agents[i].AgentID == "agent-evil-01" {
			got = &list.Agents[i]
		}
	}
	if got == nil {
		t.Fatalf("清单里没有 agent-evil-01: %.200s", res.raw)
	}
	if strings.Join(got.Capabilities, ",") != "powershell,script" {
		t.Errorf("能力应只剩已知类型且去重,实际 %q", got.Capabilities)
	}
	for name, s := range map[string]string{"hostname": got.Hostname, "version": got.Version, "os": got.OS} {
		if hasControlOrFormat(s) {
			t.Errorf("%s 仍含控制 / 格式字符: %q", name, s)
		}
	}
	if got.Hostname != "h]0;pwnedst[agent] 伪造的日志行" {
		t.Errorf("hostname = %q", got.Hostname)
	}
	if utf8.RuneCountInString(got.Version) != 64 {
		t.Errorf("version 应截到 64 个字符,实际 %d", utf8.RuneCountInString(got.Version))
	}
	if got.Tags["<b>k</b>"] != "<script>boom()</script>" || got.Tags["env"] != "prod" {
		t.Errorf("可打印的标签应保留: %v", got.Tags)
	}
	if _, ok := got.Tags[""]; ok {
		t.Error("空标签键应被丢弃")
	}
	if got.Tags["rl"] != "ab" || got.Tags["nl"] != "ab" {
		t.Errorf("标签值里的格式 / 控制字符应被剥掉: %v", got.Tags)
	}

	// agent_online 事件(推给所有订阅者)同样是收敛后的内容
	select {
	case data := <-captured:
		if strings.Contains(data, "<img") || strings.Contains(data, "\\u001b") || strings.Contains(data, "\\u202e") {
			t.Errorf("agent_online 事件仍带原始的恶意字段: %q", data)
		}
	case <-time.After(4 * time.Second):
		t.Error("没有收到 agent_online 事件")
	}
}

func TestSanitizeRegisterUnit(t *testing.T) {
	reg := proto.Register{
		AgentID: "a1",
		XferAddrs: []string{
			"10.0.0.5:7783", "host.example:1", "[::1]:7783",
			// 其余逐一丢弃:带 scheme / 空白 / 不带括号的 IPv6(三个以上冒号)/ 路径与查询
			// 字符 / 缺一段 / 用户信息符 / 端口越界
			"http://169.254.169.254/x", "a b:1", "::1:7783", "nohost:1:2", "slash/x:1",
			":7783", "host:", "q?x:1", "h#f:1", "a@b:1", "host:0", "host:65536", "[zz]:1",
			// 控制字符先剥掉再校验:剥掉后是合法 host:port,保留为 a:1
			"a\x1b:1",
		},
		Capabilities: []string{
			proto.TaskPowerShell, proto.CapShell, proto.CapXferOffset, proto.CapUpdateDL, proto.TaskUpdate,
			"update_dl2", "SHELL", proto.TaskPowerShell,
		},
		Tags: map[string]string{},
	}
	for i := 0; i < 100; i++ {
		reg.Tags["k"+strings.Repeat("0", i)] = "v"
	}
	sanitizeRegister(&reg)
	if strings.Join(reg.XferAddrs, ",") != "10.0.0.5:7783,host.example:1,[::1]:7783,a:1" {
		t.Errorf("直连地址应只留 host:port 形态,实际 %q", reg.XferAddrs)
	}
	if len(reg.Tags) != maxTags {
		t.Errorf("标签数量应封顶 %d,实际 %d", maxTags, len(reg.Tags))
	}
	// 能力标记(update_dl / xfer_offset / shell)不是任务类型,但必须原样保留——Relay 靠它们
	// 决定下载式更新与分片下载;只认任务类型的白名单会把它们丢掉(首版就犯了这个错)。
	if strings.Join(reg.Capabilities, ",") != strings.Join([]string{
		proto.TaskPowerShell, proto.CapShell, proto.CapXferOffset, proto.CapUpdateDL, proto.TaskUpdate,
	}, ",") {
		t.Errorf("能力列表应只剩已知能力名且去重,实际 %q", reg.Capabilities)
	}
	// 零宽空格 / 双向覆盖符 / NEL 剥掉,补充平面字符(emoji)原样保留
	if got := displayString("a\u200bb\u202ec\u0085d\U0001F600", 10); got != "abcd\U0001F600" {
		t.Errorf("displayString = %q", got)
	}
	if got := displayString("abcdef", 3); got != "abc" {
		t.Errorf("displayString 应按字符截断,实际 %q", got)
	}
	if got := displayString("\U0001F600\U0001F600\U0001F600", 2); utf8.RuneCountInString(got) != 2 {
		t.Errorf("截断不得切坏多字节字符,实际 %q", got)
	}
	if displayString("", 5) != "" {
		t.Error("空串应原样返回")
	}
}
