package main

// Agent 拒绝一次传输时 Relay 回什么状态码(第五轮第十二批)。
// 以前一律 403——CLI 把 403 当成「策略拦截」的终态退出码,文件不存在、路径被占用都被报成策略拦截。
// 真 Relay + 真 WebSocket + 假 Agent。

import (
	"strings"
	"testing"

	"github.com/V-T-V/reins/proto"
)

func TestAgentRefusalMapsToItsHTTPStatus(t *testing.T) {
	busy := "该路径正在被另一个传输占用,请稍后重试"
	cases := []struct {
		name  string
		ready proto.FileTransferReady
		want  int
	}{
		{"文件不存在(带种类)", proto.FileTransferReady{Reason: "文件不存在: open x: no such file", Refuse: proto.RefuseNotFound}, 404},
		{"路径被占用(带种类)", proto.FileTransferReady{Reason: busy, Refuse: proto.RefuseBusy}, 409},
		{"请求不对(带种类)", proto.FileTransferReady{Reason: "offset 9 超过或等于文件大小 3(无数据可读)", Refuse: proto.RefuseInvalid}, 400},
		{"打开失败(带种类)", proto.FileTransferReady{Reason: "打开文件失败: access is denied.", Refuse: proto.RefuseIO}, 500},
		{"策略拦截(带种类)", proto.FileTransferReady{Reason: "路径策略拒绝: 越界", Refuse: proto.RefusePolicy}, 403},
		// 带了种类就以种类为准:原因不一定是 Agent 自己的那几句固定说法
		{"种类与原因说法不一致", proto.FileTransferReady{Reason: "busy now, try later", Refuse: proto.RefuseBusy}, 409},
		{"种类与原因说法不一致(文件不存在)", proto.FileTransferReady{Reason: "gone", Refuse: proto.RefuseNotFound}, 404},
		{"旧 Agent:文件不存在", proto.FileTransferReady{Reason: "文件不存在: open x: no such file"}, 404},
		{"旧 Agent:路径被占用", proto.FileTransferReady{Reason: busy}, 409},
		{"旧 Agent:策略拦截", proto.FileTransferReady{Reason: "路径策略拒绝: 越界"}, 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, srv := newUploadRelay(t)
			agent := startHoldingAgent(t, srv, "refuse-agent", nil, nil, nil)
			waitAgentsOnline(t, srv, "refuse-agent")
			agent.setRefuse(c.ready)

			dl := postDownload(srv, "refuse-agent", "refuse-dl")
			if dl.err != nil {
				t.Fatalf("下载请求出错: %v", dl.err)
			}
			if dl.code != c.want {
				t.Errorf("下载被 Agent 拒绝(%q / %q):HTTP %d,应为 %d;body=%s", c.ready.Refuse, c.ready.Reason, dl.code, c.want, dl.body)
			}
			if !strings.Contains(dl.body, c.ready.Reason) {
				t.Errorf("应答里应带 Agent 的原因: body=%s", dl.body)
			}

			up := postUploadResult(srv, "refuse-agent", "refuse-up", []byte("payload"))
			if up.err != nil {
				t.Fatalf("上传请求出错: %v", up.err)
			}
			if up.code != c.want {
				t.Errorf("上传被 Agent 拒绝(%q / %q):HTTP %d,应为 %d;body=%s", c.ready.Refuse, c.ready.Reason, up.code, c.want, up.body)
			}
		})
	}
}
