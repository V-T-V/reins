package executors

import (
	"regexp"
	"strings"
)

// psSyntaxErrorPrefix 包装脚本报语法错误时每一行的开头(行号与列号相对用户脚本自己)。
const psSyntaxErrorPrefix = "reins syntax error: "

// psSyntaxErrorLine 匹配包装脚本报出来的一条语法错误:行、列、ErrorId、原始消息。
// 消息随系统语言变(中文系统上是中文),ErrorId 与行号、列号不变——提示按 ErrorId 配,记号只找原样的 ASCII。
var psSyntaxErrorLine = regexp.MustCompile(`(?m)^reins syntax error: line (\d+) col (\d+) \[([^\]]+)\] (.*)$`)

// addSyntaxHints 在包装脚本报的每条语法错误后面补一行提示(有提示才补);不是包装脚本报的行原样留着。
func addSyntaxHints(stderr string) string {
	if !strings.Contains(stderr, psSyntaxErrorPrefix) {
		return stderr
	}
	var out strings.Builder
	for _, line := range strings.SplitAfter(stderr, "\n") {
		out.WriteString(line)
		m := psSyntaxErrorLine.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
		if m == nil {
			continue
		}
		if hint := syntaxHint(m[3], m[4]); hint != "" {
			// 原来那行有没有换行结尾,补出来的提示行照样(不改 stderr 末尾有没有换行)
			if strings.HasSuffix(line, "\n") {
				out.WriteString("reins hint: " + hint + "\n")
			} else {
				out.WriteString("\nreins hint: " + hint)
			}
		}
	}
	return out.String()
}

// syntaxHint 把目标机解析器报的语法错误翻成一句给调用方看的提示:都是模型写 Windows PowerShell 5.1
// 时最常踩的几处(写成了 PowerShell 7 的语法、把反斜杠当转义符)。ErrorId 是 PowerShell 自己的标识,
// 与系统语言无关;消息里引号随语言变,所以只找记号本身。
func syntaxHint(errorID, message string) string {
	switch errorID {
	case "InvalidEndOfLine":
		if strings.Contains(message, "&&") || strings.Contains(message, "||") {
			return "目标机是 Windows PowerShell 5.1,不支持 && 与 ||(PowerShell 7 才有)。拆成两句顺序执行,或写成 if ($?) { ... }。"
		}
	case "UnexpectedToken":
		if strings.Contains(message, "??") {
			return "目标机是 Windows PowerShell 5.1,不支持 ??(空合并,PowerShell 7 才有)。"
		}
		if strings.Contains(message, "?") {
			return "目标机是 Windows PowerShell 5.1,不支持三元运算符 a ? b : c(PowerShell 7 才有)。写成 if / else。"
		}
	case "InvalidVariableReferenceWithDrive":
		return "双引号字符串里变量后面紧跟冒号,要写成 ${变量名}:路径——否则冒号被当成作用域前缀。"
	case "WhitespaceBeforeHereStringFooter":
		return "here-string 的结束符('@ 或 \"@)必须顶格写,前面不能有空格。"
	case "TerminatorExpectedAtEndOfString":
		return "字符串少了右引号。PowerShell 的转义符是反引号 `,反斜杠不是转义符(\" 不会转义引号)。"
	case "MissingEndCurlyBrace":
		return "大括号 { } 没有配对。"
	case "RedirectionNotSupported":
		return "PowerShell 不支持 < 输入重定向(那是 bash 的写法)。要把文件内容喂给命令:Get-Content 文件 | 命令。"
	}
	return ""
}

// hasTopLevelExitWord 脚本是不是在顶层写了 return,或者写了不在循环里的 break / continue。
//
// 这几句会让包装脚本里的用户脚本块提前返回,追加在末尾、用来记最后一句 $? 的那一行来不及跑——
// 「失败后 return」的退出码会从 1 变成 0,所以这类脚本改走老方式。函数、脚本块字面量自己的大括号里
// 写的 return 只退出那个函数 / 脚本块,不算;if / 循环 / try 这些语句块不开新作用域,里面写的算。
//
// 只分词、不做完整解析,拿不准的往「有」偏(比如 -Return 这样的参数名、switch 条件后面夹了别的写法):
// 多走一次老方式没有损失,少走一次退出码就不对。注释、字符串、here-string 里的不算;成员访问
// ($x.return、[T]::return)不算。
func hasTopLevelExitWord(src string) bool {
	var (
		parens        []psParen // 没闭合的左括号:是不是 switch / 循环的条件
		frames        []byte    // 没闭合的大括号,各是哪种来历(psScopeBrace 等)
		scope, loop   int       // 作用域层数;当前作用域里外面套了几层循环 / switch
		pendingSwitch bool      // 见到 switch 了、本体的大括号还没来(条件可以不加括号,中间可以夹 -Regex 这类选项)
		lastWord      string    // 左括号前面那个词
		prev, prev2   = psTok{}, psTok{}
		found         bool
	)
	i, n := 0, len(src)
	for i < n {
		c := src[i]
		switch {
		case strings.HasPrefix(src[i:], "<#"):
			i = skipBlockComment(src, i+2)
		case c == '#':
			i = skipLineComment(src, i+1)
		case c == '\'':
			i = skipSingleQuoted(src, i+1)
		case c == '"':
			i = skipDoubleQuoted(src, i+1)
		case c == '@' && i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') && hereStringStarts(src, i+2):
			i = skipHereString(src, i+2, src[i+1])
		case c == '$' && i+1 < n && src[i+1] == '{':
			i = skipBracedVariable(src, i+2)
		case isIdentByte(c):
			j := i + 1
			for j < n && isIdentByte(src[j]) {
				j++
			}
			word := strings.ToLower(src[i:j])
			afterDash := i > 0 && src[i-1] == '-'
			i = j
			isVar := word[0] == '$'
			// 紧挨在 - 后面的词是参数名(-Process { … }):不是关键字
			param := afterDash && prev.kind == tokPunct && prev.ch == '-'
			if word != "switch" && !isVar && !param {
				pendingSwitch = false
			}
			if word == "switch" && !param {
				pendingSwitch = true
			}
			lastWord = word
			if scope == 0 && isExitWord(word, loop) && !isMemberAccess(prev, prev2) {
				found = true
			}
			prev2, prev = prev, psTok{kind: tokWord, text: word, param: param}
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++ // 空白不算是记号:大括号的来历看的是它前面最近的那个记号
		default:
			tok := psTok{kind: tokPunct, ch: c}
			switch c {
			case '(':
				parens = append(parens, psParen{switchCond: pendingSwitch, loopCond: isLoopWord(lastWord)})
				pendingSwitch = false
			case ')':
				if len(parens) > 0 {
					p := parens[len(parens)-1]
					parens = parens[:len(parens)-1]
					tok = psTok{kind: tokParen, switchCond: p.switchCond, loopCond: p.loopCond}
				}
			case '{':
				topIsSwitch := len(frames) > 0 && frames[len(frames)-1] == psSwitchBody
				kind := braceKind(prev, topIsSwitch)
				if pendingSwitch && prev.kind == tokWord && !prev.param {
					kind = psSwitchBody // switch $x { … } / switch -Regex $x { … }:条件没加括号
				}
				pendingSwitch = false
				frames = append(frames, kind)
				if kind == 's' {
					scope++
				} else if kind != 'b' {
					loop++
				}
			case '}':
				if len(frames) > 0 {
					k := frames[len(frames)-1]
					frames = frames[:len(frames)-1]
					if k == 's' {
						scope--
					} else if k != 'b' {
						loop--
					}
				}
			}
			prev2, prev = prev, tok
			i++
		}
	}
	return found
}

// 大括号的四种来历。
//
//	's' 开新作用域:函数体、脚本块字面量(赋值、管道、命令实参、哈希表的值……)
//	'b' 普通语句块:if / else / try / catch / finally / trap 的本体,switch 的 case 体
//	'l' 循环:for / foreach / while / do 的本体——break / continue 退出的是它,不是脚本
//	'w' switch 的本体:里面直接套着的大括号都是 case 体
const (
	psScopeBrace = 's'
	psBlockBrace = 'b'
	psLoopBrace  = 'l'
	psSwitchBody = 'w'
)

type psParen struct{ switchCond, loopCond bool }

const (
	tokNone = iota
	tokWord
	tokPunct
	tokParen
)

type psTok struct {
	kind       int
	text       string // tokWord:小写的词
	ch         byte   // tokPunct
	switchCond bool   // tokParen:配对的左括号是 switch 的条件
	loopCond   bool   // tokParen:配对的左括号是 for / foreach / while 的条件
	param      bool   // tokWord:参数名(-Process)
}

// isIdentByte 标识符与变量名里会出现的字节(非 ASCII 一并算:反正关键字都是 ASCII)。
func isIdentByte(c byte) bool {
	return c >= 0x80 || c == '_' || c == '$' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isLoopWord(word string) bool {
	return word == "for" || word == "foreach" || word == "while"
}

// isExitWord 这一句会不会让脚本块提前返回:顶层任何位置写的 return;顶层、不在循环里的 break / continue。
func isExitWord(word string, loop int) bool {
	return word == "return" || (loop == 0 && (word == "break" || word == "continue"))
}

// isMemberAccess 词前面紧挨着 . 或 ::($x.return、[T]::return):不是语句。
func isMemberAccess(prev, prev2 psTok) bool {
	return prev.kind == tokPunct && (prev.ch == '.' || (prev.ch == ':' && prev2.kind == tokPunct && prev2.ch == ':'))
}

// braceKind 这个左大括号是哪种来历。拿不准的按普通语句块算:那样里面的 return 会被当成顶层的,
// 多走一次老方式;反过来按作用域算才会漏。
func braceKind(prev psTok, topIsSwitch bool) byte {
	if topIsSwitch {
		return psBlockBrace
	}
	switch prev.kind {
	case tokParen:
		switch {
		case prev.switchCond:
			return psSwitchBody
		case prev.loopCond:
			return psLoopBrace
		}
		return psBlockBrace
	case tokWord:
		if prev.param {
			return psScopeBrace // -Process { ... } 这类参数后面跟的是脚本块字面量
		}
		switch prev.text {
		case "do":
			return psLoopBrace
		case "switch":
			return psSwitchBody
		case "else", "try", "catch", "finally", "trap", "begin", "process", "end", "clean", "default",
			"dynamicparam", "if", "elseif", "while", "for", "foreach":
			return psBlockBrace
		}
		return psScopeBrace // 命令名 / 函数名后面:脚本块实参,或函数体
	case tokPunct:
		if strings.ContainsRune("=|,([&@.", rune(prev.ch)) {
			return psScopeBrace
		}
	}
	return psBlockBrace
}

// 下面几个 skip* 只是把注释、字符串、here-string 整段跳过去,返回跳到哪。i 都从「开头的记号之后」起数。

func skipBlockComment(src string, i int) int {
	for depth := 1; i < len(src) && depth > 0; {
		switch {
		case strings.HasPrefix(src[i:], "<#"): // 块注释可以嵌套
			depth++
			i += 2
		case strings.HasPrefix(src[i:], "#>"):
			depth--
			i += 2
		default:
			i++
		}
	}
	return i
}

func skipLineComment(src string, i int) int {
	for i < len(src) && src[i] != '\n' {
		i++
	}
	return i
}

func skipSingleQuoted(src string, i int) int {
	for i < len(src) {
		if src[i] == '\'' {
			if strings.HasPrefix(src[i:], "''") { // 两个单引号是一个单引号
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return i
}

// skipDoubleQuoted 双引号字符串:反引号转义、"" 是一个引号;$(...) 里面按代码数括号(里面还可以再有字符串)。
func skipDoubleQuoted(src string, i int) int {
	for i < len(src) {
		switch src[i] {
		case '`':
			i += 2
		case '$':
			if strings.HasPrefix(src[i:], "$(") {
				i = skipSubExpression(src, i+2)
			} else {
				i++
			}
		case '"':
			if strings.HasPrefix(src[i:], `""`) {
				i += 2
				continue
			}
			return i + 1
		default:
			i++
		}
	}
	return i
}

// skipSubExpression 从 $( 之后数到配对的右括号之后。
func skipSubExpression(src string, i int) int {
	for depth := 1; i < len(src) && depth > 0; {
		switch src[i] {
		case '(':
			depth++
		case ')':
			depth--
		case '\'':
			i = skipSingleQuoted(src, i+1)
			continue
		case '"':
			i = skipDoubleQuoted(src, i+1)
			continue
		}
		i++
	}
	return i
}

// hereStringStarts @' / @" 之后直到行尾只许有空白,才算 here-string 的开头(否则 @ 只是个普通记号)。
func hereStringStarts(src string, i int) bool {
	for ; i < len(src); i++ {
		switch src[i] {
		case '\n', '\r':
			return true
		case ' ', '\t':
		default:
			return false
		}
	}
	return true
}

// skipHereString 逐行找顶格的结束符('@ 或 "@);找不到就到末尾。
func skipHereString(src string, i int, quote byte) int {
	for i < len(src) {
		if src[i] == '\n' {
			i++
			if i+1 < len(src) && src[i] == quote && src[i+1] == '@' {
				return i + 2
			}
			continue
		}
		i++
	}
	return i
}

// skipBracedVariable ${名字} 的右大括号不算语句块的大括号。
func skipBracedVariable(src string, i int) int {
	for i < len(src) && src[i] != '}' {
		i++
	}
	return i + 1
}
