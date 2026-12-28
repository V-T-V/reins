package client

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Relay 的 4xx / 5xx 变成带原因的错误。
//
// 修前只有「POST /api/power: HTTP 403」——凭据、角色、标签白名单、路径策略、任务 ID 重复(409)
// 全是同一个样子,调用方(和 MCP 那头的 AI)无从判断该怎么办。Relay 的错误响应是
// {"error":"<原因>"},现在把原因带上;响应不是 JSON 就带前一段原文。

// relayReasonMax 从错误响应里最多读多少字节(原因在前面,不让一个异常大的响应占内存)。
const relayReasonMax = 2048

// relayReason 取 Relay 错误响应里的原因:JSON 的 error 字段;不是 JSON 就取开头一段原文。
func relayReason(body io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(body, relayReasonMax))
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && strings.TrimSpace(e.Error) != "" {
		return strings.TrimSpace(e.Error)
	}
	text := strings.TrimSpace(string(raw))
	// 按字符截断(响应可能在中途被截,别留下半个多字节字符)
	if r := []rune(text); len(r) > 200 {
		text = string(r[:200]) + "…"
	} else if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "�")
	}
	return text
}

func statusError(method, target string, resp *http.Response) error {
	reason := relayReason(resp.Body)
	// 把剩下的 body 读掉,连接才能复用
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if reason == "" {
		return fmt.Errorf("%s %s: HTTP %d", method, target, resp.StatusCode)
	}
	return fmt.Errorf("%s %s: HTTP %d: %s", method, target, resp.StatusCode, reason)
}

// drainBody 把响应 body 剩下的部分读掉(至多 64KB)——读到 EOF 再关,连接才能复用。
// 关流留在调用点上:bodyclose 只认调用点上的 resp.Body.Close(),包进函数就报「没关」。
func drainBody(body io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
}
