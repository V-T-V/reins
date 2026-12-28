package clixml

import "testing"

// 下面两个测试原先在 cmd/reins/cli_unit_test.go(解码只有 CLI 一份的时候),随实现一起搬过来。

func TestFilterCLIXML(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"hello", "hello"},
		{"#< CLIXML\n<Objs><Obj S=\"progress\" /></Objs>", ""},
		{"#< CLIXML\n<Objs>没有结束标记", ""},
		{"before\n#< CLIXML\n<Objs>x</Objs>\nafter", "before\n\nafter"},
		{"a#< CLIXML<Objs>x</Objs>b", "ab"},
		{"a_x000D__x000A_b", "ab"},
		{"  spaced  ", "spaced"},
	}
	for _, c := range cases {
		if got := Filter(c.in); got != c.want {
			t.Errorf("Filter(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestFilterCLIXMLKeepsErrorLines PowerShell 把报错序列化在 CLIXML 块里:每行报错是一个
// <S> 元素,进度是 <Obj>。此前整个块被删掉——Windows 上任何失败的命令,CLI 打印的 stderr 段
// 都是空的,只剩「错误: exit exit status 1」(真实执行 logs tail 的不存在的文件时发现)。
func TestFilterCLIXMLKeepsErrorLines(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"报错行还原成文本,进度对象丢掉",
			"#< CLIXML\r\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\">" +
				"<Obj S=\"progress\" RefId=\"0\"><AV>正在准备首次使用模块。</AV></Obj>" +
				"<S S=\"Error\">Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。</S>" +
				"<S S=\"Error\">所在位置 行:1 字符: 139</S>" +
				"<S S=\"Error\">    + FullyQualifiedErrorId : PathNotFound,Microsoft.PowerShell.Commands.GetContentCommand</S></Objs>",
			"Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。\n所在位置 行:1 字符: 139\n" +
				"    + FullyQualifiedErrorId : PathNotFound,Microsoft.PowerShell.Commands.GetContentCommand"},
		{"块里的一条报错被按控制台宽度折成几段(_x000D__x000A_ 是它里面的换行)",
			"#< CLIXML\r\n<Objs><S S=\"Error\">ItemNotFoundEx_x000D__x000A_ception</S></Objs>",
			"ItemNotFoundEx\nception"},
		{"实体转义还原",
			"#< CLIXML\r\n<Objs><S S=\"Error\">a &lt; b &amp; c &quot;d&quot;</S></Objs>",
			"a < b & c \"d\""},
		{"块被截断(没有收尾):已收到的报错行照样还原",
			"#< CLIXML\r\n<Objs><S S=\"Error\">partial</S><S S=\"Error\">cut",
			"partial\ncut"},
		{"块前后的普通文本保留(行尾原样)",
			"before\r\n#< CLIXML\r\n<Objs><S S=\"Error\">err</S></Objs>\r\nafter",
			"before\r\nerr\r\nafter"},
		{"原生程序的每一行 stderr 也是 <S>",
			"#< CLIXML\r\n<Objs><S S=\"Error\">cmd : 不是内部或外部命令</S><S S=\"Error\">    + CategoryInfo          : NotSpecified: (:String) [], RemoteException</S></Objs>",
			"cmd : 不是内部或外部命令\n    + CategoryInfo          : NotSpecified: (:String) [], RemoteException"},
		{"真实样本:每行报错自带换行编码——行与行之间不能再多出空行",
			"#< CLIXML\r\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\">" +
				"<Obj S=\"progress\" RefId=\"0\"><AV>正在准备首次使用模块。</AV></Obj>" +
				"<S S=\"Error\">Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。_x000D__x000A_</S>" +
				"<S S=\"Error\">所在位置 行:1 字符: 139_x000D__x000A_</S>" +
				"<S S=\"Error\"> _x000D__x000A_</S></Objs>",
			"Get-Content : 找不到路径“C:\\nope.log”,因为该路径不存在。\n所在位置 行:1 字符: 139"},
	}
	for _, c := range cases {
		if got := Filter(c.in); got != c.want {
			t.Errorf("%s:\n got=%q\nwant=%q", c.name, got, c.want)
		}
	}
}
