// Package clixml 解 PowerShell 的 CLIXML 输出。
//
// Windows PowerShell 5.1 用 -EncodedCommand 启动、stderr 又被父进程接管时,会把错误流序列化成
// 「#< CLIXML」块:报错一行一个 <S> 元素,进度之类的对象是 <Obj>。此前只有 CLI 一份解码
// (cmd/reins/io.go);经 SDK、MCP 拿到的任务结果里 stderr 就是一坨 XML,所以挪到这里共用。
// Agent 的 PowerShell 执行器改走 stdin 之后不再产生 CLIXML;老调用方式(受约束语言模式的机器、
// 顶层写了 return 的脚本)和没升级的 Agent 产生的还是由它解。
package clixml

import (
	"html"
	"regexp"
	"strings"
)

// Filter 清理 PowerShell 的 CLIXML 输出。
//
// PowerShell 在 stderr / stdout 被重定向时,把报错与进度记录序列化成 #< CLIXML 块:
//
//	#< CLIXML
//	<Objs Version="1.1.0.1" xmlns="…">
//	  <Obj S="progress" RefId="0">…</Obj>
//	  <S S="Error">Get-Content : 找不到路径“…”,因为该路径不存在。</S>
//	  <S S="Error">所在位置 行:1 字符: 139</S>
//	</Objs>
//
// 进度对象是噪音,丢掉;报错是用户要看的,还原成文本行。此前整个块被删掉——Windows 上任何
// 失败的命令,CLI 打印的 stderr 段都是空的,只剩「错误: exit exit status 1」。
func Filter(s string) string {
	if s == "" {
		return s
	}
	var out strings.Builder
	for {
		idx := strings.Index(s, Header)
		if idx < 0 {
			out.WriteString(s)
			break
		}
		out.WriteString(s[:idx])
		rest := s[idx+len(Header):]
		end := strings.Index(rest, "</Objs>")
		if end < 0 { // 块没有收尾(输出被截断):到末尾都算块内容
			out.WriteString(text(rest))
			break
		}
		out.WriteString(text(rest[:end]))
		s = rest[end+len("</Objs>"):]
	}
	return strings.TrimSpace(strings.ReplaceAll(out.String(), "_x000D__x000A_", ""))
}

// Header CLIXML 块的开头。流式输出要靠它认出块从哪里开始(块会切在几块 stdout 中间)。
const Header = "#< CLIXML"

// sElement 匹配 CLIXML 块里的文本元素 <S …>文本(文本里的 < > 已被转义,不会提前出现)。
var sElement = regexp.MustCompile(`<S(?:\s[^>]*)?>([^<]*)`)

// text 取出 CLIXML 块里的文本行;<Obj>(进度之类的对象)连同内容丢掉。
// 行里的 _x000D__x000A_ 是 PowerShell 的换行编码(它按控制台宽度折行)。
func text(block string) string {
	for {
		// <Obj > / <Obj …>(不能只查 "<Obj":根元素 <Objs> 也以它开头)
		i := strings.Index(block, "<Obj ")
		if i < 0 {
			i = strings.Index(block, "<Obj>")
		}
		if i < 0 {
			break
		}
		j := strings.Index(block[i:], "</Obj>")
		if j < 0 {
			block = block[:i]
			break
		}
		block = block[:i] + block[i+j+len("</Obj>"):]
	}
	var out strings.Builder
	for _, m := range sElement.FindAllStringSubmatch(block, -1) {
		line := strings.ReplaceAll(html.UnescapeString(m[1]), "_x000D__x000A_", "\n")
		if line == "" {
			continue
		}
		// PowerShell 写出来的每行报错自带换行编码,直接接上;没有自带换行的另起一行
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
		out.WriteString(line)
	}
	return out.String()
}
