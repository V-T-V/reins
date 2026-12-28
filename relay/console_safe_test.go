package main

// 控制台前端(relay/web/app.js)把 Agent / Relay 推来的数据渲染进 innerHTML。这里不靠肉眼审
// 阅源码,而是用 testdata/console_harness.js 把脚本跑在带桩的 DOM 上、喂恶意数据、对每一次
// innerHTML 赋值做属性级解析:任何一处动态插值漏了转义,解析结果里就会多出标签或属性。

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestConsoleAppCopiesIdentical 三份副本必须逐字节相同。relay/web 由 Relay 内嵌(实际生效的
// 那份),根目录 web/ 与 console/web 是随包分发的独立 Console 用的——改了一份没同步,另外两份
// 就带着旧问题继续发出去。
func TestConsoleAppCopiesIdentical(t *testing.T) {
	pairs := [][2]string{
		{"web/app.js", "../web/app.js"},
		{"web/app.js", "../console/web/app.js"},
		{"web/index.html", "../web/index.html"},
		{"web/index.html", "../console/web/index.html"},
	}
	for _, p := range pairs {
		ba, err := os.ReadFile(p[0])
		if err != nil {
			t.Fatal(err)
		}
		bb, err := os.ReadFile(p[1])
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(ba, bb) {
			t.Errorf("%s 与 %s 不一致(改了控制台必须三份同步:cp relay/web/app.js web/app.js && cp relay/web/app.js console/web/app.js)", p[0], p[1])
		}
	}
}

// TestConsoleAppSafeWithHostileData 把恶意数据喂给控制台的每一条渲染路径,断言解析出来的 HTML
// 里没有多出的标签 / 事件属性、img 的 src 只会是内嵌位图、取消按钮走委托监听、重连后监听器
// 齐全。需要 PATH 里有 node(没有就跳过并说明——CI 里由 setup-node 保证)。
func TestConsoleAppSafeWithHostileData(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("PATH 里没有 node,跳过控制台渲染检查(CI 用 actions/setup-node 提供)")
	}
	app, err := filepath.Abs(filepath.Join("web", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, filepath.Join("testdata", "console_harness.js"), app)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("控制台渲染检查不通过(exit=%v):\n%s", err, out)
	}
	t.Logf("控制台渲染检查通过: %s", bytes.TrimSpace(out))
}
