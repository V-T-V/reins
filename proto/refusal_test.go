package proto

// 拒绝的种类 → HTTP 状态码。种类是 Agent 自报的;旧 Agent 不带种类,只能按原因里的说法认。

import "testing"

func TestRefusalHTTPStatus(t *testing.T) {
	cases := []struct {
		refuse, reason string
		want           int
	}{
		// 带种类:只看种类
		{RefusePolicy, "", 403},
		{RefuseBusy, "", 409},
		{RefuseNotFound, "", 404},
		{RefuseIO, "", 500},
		{RefuseInvalid, "", 400},
		// 旧 Agent 不带种类:按原因里的固定说法认
		{"", "路径策略拒绝: 越界", 403},
		{"", "文件不存在: open C:\\nope: The system cannot find the file specified.", 404},
		{"", "该路径正在被另一个传输占用,请稍后重试", 409},
		{"", "传输 ID 已在进行中", 409},
		{"", "offset 10 超过或等于文件大小 3(无数据可读)", 400},
		{"", "offset 2 + limit 8 越界(文件大小 3),无可读数据", 400},
		{"", "打开文件失败: access is denied.", 500},
		{"", "重置续传文件失败: x", 500},
		{"", "Seek 失败: x", 500},
		// 认不出的种类:退回按原因认;原因也说不上来 → 不是策略拦截
		{"weird", "路径策略拒绝: x", 403},
		{"weird", "文件不存在: x", 404},
		{"weird", "", 500},
		{"", "", 500},
	}
	for _, c := range cases {
		if got := RefusalHTTPStatus(c.refuse, c.reason); got != c.want {
			t.Errorf("RefusalHTTPStatus(%q, %q) = %d, want %d", c.refuse, c.reason, got, c.want)
		}
	}
}

// 认不出的拒绝绝不能落到 403:403 在 CLI 那头是「策略拦截」的终态退出码。
func TestRefusalHTTPStatusNeverCallsUnknownAPolicyBlock(t *testing.T) {
	for _, reason := range []string{"", "x", "路径策略", "文件不存在", "anything else"} {
		for _, refuse := range []string{"", "unknown", "POLICY", "policy "} {
			if got := RefusalHTTPStatus(refuse, reason); got == 403 {
				t.Errorf("RefusalHTTPStatus(%q, %q) 不该是 403", refuse, reason)
			}
		}
	}
}
