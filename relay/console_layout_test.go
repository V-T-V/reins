package main

// 控制台页面布局的一条契约(第五轮第三十九批):「实时结果流」(#result-stream)必须在「任务执行」页签
// (#page-ops)里,排在「下发任务」表单之后。
//
// 此前它在「概览」页签:在「任务执行」里点「下发任务」,卡片画在另一个看不见的页签上——当前页没有任何反馈,
// 执行中卡片上的取消按钮尺寸是 0 也点不到(真 Relay + 真 Agent + 无头 Chromium 里量的)。
// 三份副本由 TestConsoleAppCopiesIdentical 钉成逐字节相同,这里三份都看一眼。

import (
	"os"
	"strings"
	"testing"
)

func TestConsoleResultStreamOnOpsPage(t *testing.T) {
	files := []string{"web/index.html", "../web/index.html", "../console/web/index.html"}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		html := string(b)
		at := func(what, needle string, from int) int {
			i := strings.Index(html[from:], needle)
			if i < 0 {
				t.Fatalf("%s: 从 %d 起找不到 %s(%q)", f, from, what, needle)
			}
			return from + i
		}
		if strings.Count(html, `id="result-stream"`) != 1 {
			t.Errorf("%s: #result-stream 应恰好出现 1 次,实际 %d 次", f, strings.Count(html, `id="result-stream"`))
		}
		opsOpen := at("「任务执行」页签的开头", `<section class="tab-page" id="page-ops">`, 0)
		opsClose := at("「任务执行」之后下一个页签的开头", `<section class="tab-page`, opsOpen+1)
		form := at("「下发任务」表单", `id="task-form-host"`, 0)
		stream := at("「实时结果流」", `id="result-stream"`, 0)
		if stream < opsOpen || stream > opsClose {
			t.Errorf("%s: #result-stream(偏移 %d)不在「任务执行」页签里(%d ~ %d)——在「任务执行」里下发任务后当前页看不到结果", f, stream, opsOpen, opsClose)
			continue
		}
		if form > stream {
			t.Errorf("%s: #result-stream(偏移 %d)排在「下发任务」表单(%d)前面", f, stream, form)
		}
	}
}
