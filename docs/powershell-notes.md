# Windows PowerShell 速查:给写远程命令的模型和人

reins 的 Windows 目标机上跑的是 **Windows PowerShell 5.1**(`powershell.exe`,系统自带),不是 PowerShell 7。
下面每一条都在 5.1 上实测过(2026-12-23,Windows PowerShell 5.1.26100 与 PowerShell 7.6.11,中文系统),
标「钉住」的另外写在 `executors/powershell_feedback_test.go` 的测试里:说法变了,测试先红。

## 先看 stderr,别只看退出码

- **写错的命令不改变退出码。** `export X=1`、`ls -la`、找不到的路径,报的都是「非终止错误」:stderr 里有一段报错,后面的语句照常执行,退出码还是 0。(钉住)
- **原生命令的退出码在 `$LASTEXITCODE` 里**,`$ErrorActionPreference = 'Stop'` 也管不到它。(钉住)
- 命令作为一段代码跑(`task run -t powershell -c`、MCP 的 `reins_run_command`):最后一句失败 → 退出码 1(不是原生命令自己的那个码)。想让它是那个码,末尾写 `exit $LASTEXITCODE`。
- `.ps1` 当脚本任务跑(`-t script`,Agent 用 `-File` 启动):最后一句是失败的原生命令、或只是 `Write-Error`,退出码都是 0。脚本末尾同样写 `exit $LASTEXITCODE`。
- 5.1 里设了 `$ErrorActionPreference = 'Stop'` 之后,原生命令只要往 stderr 写一行、又加了 `2>&1`,脚本就在那一行中断。

## 5.1 不认的 PowerShell 7 语法

- `a && b`、`a || b` 是语法错误。写成两句顺序执行,或 `a; if ($?) { b }`。
- 三元 `a ? b : c`、空合并 `a ?? b` 是语法错误。写 `if / else`。
- `$o?.Name` 在 5.1 **不报错也不做事**(`$o?` 被当成一个变量名),这类错误只能靠看输出发现。
- `ForEach-Object -Parallel` 之类 7 才有的参数,5.1 报的是一句参数绑定错误,而且退出码是 0。

reins 会先用目标机自己的解析器过一遍语法:有错时 stderr 里是

```
reins syntax error: line 2 col 18 [InvalidEndOfLine] 标记“&&”不是此版本中的有效语句分隔符。
reins hint: 目标机是 Windows PowerShell 5.1,不支持 && 与 ||(PowerShell 7 才有)。拆成两句顺序执行,或写成 if ($?) { ... }。
reins syntax errors: 1 (nothing was executed)
```

行号、列号相对你提交的那段脚本;方括号里是与系统语言无关的 `ErrorId`。

## 别把 bash 的写法带进来

| bash | Windows PowerShell 5.1 |
|---|---|
| `export X=1` | `$env:X = '1'` |
| `cmd 2>/dev/null` | `cmd 2>$null`(`2>/dev/null` 会被当成往 `D:\dev\null` 写文件而报错) |
| `ls -la` | `Get-ChildItem`(`ls` 是它的别名,但没有 `-la` 这种参数) |
| `which git` | `Get-Command git` |
| `grep` / `sed` | `Select-String` / `-replace`(没装 Git 的机器上没有 `grep`、`sed`) |
| `touch f` | `New-Item -ItemType File f` |
| `curl` / `wget` | 5.1 里这两个名字是 `Invoke-WebRequest` 的别名,参数完全不同;要原样的 curl 用 `curl.exe` |
| `cmd < file` | `Get-Content file | cmd`(`<` 在 PowerShell 里是语法错误,提示是「留作将来使用」;钉住) |

## 字符串

- 转义符是反引号 `` ` ``,不是反斜杠:`"say \"hi\""` 不报错,输出却是 `say \` 和 `hi\` 两行;换行写 `` `n ``,`\n` 原样输出。
- 双引号里 `"$o.Name"` 不展开属性,写 `"$($o.Name)"`;变量后面紧跟冒号要写 `"${drive}:\temp"`(`"$drive:\temp"` 是语法错误)。
- here-string(`@' … '@`)的结束符必须顶格,前面不能有空格。
- 命令开头的 UTF-8 BOM 不算内容(reins 会忽略;钉住)。5.1 自己不认它:会报「`'<BOM>Write-Output'` 不是命令名」——一个看不见的字符。脚本中间的 BOM 照旧是内容。
- `.ps1` 文件存成 UTF-8 带 BOM:5.1 把不带 BOM 的 UTF-8 当 ANSI 读,中文变乱码。reins 的 script 任务会自动加 BOM;自己往远端写 `.ps1` 时要留意。

## 比较与类型

- `-eq`、`-like`、`-match`、哈希表的键都**不分大小写**;`.Contains()`、`.Equals()`、`.Replace()` 分。要分大小写用 `-ceq`。(钉住)
- 对集合用 `-eq` 是**筛选**:`@(80, 443) -eq 80` 得到 `80`,`@() -eq 'x'` 得到空。条件里比较单个值先把 `$null` 放左边:`$null -eq $x`。(钉住)
- `[bool]'false'` 是 `True`(非空字符串都是真);`'5' + 3` 是 `'53'`,`'5' - 3` 才是 `2`;整数相加溢出会变成 Double,精度悄悄丢掉。(钉住)
- `-not $a -eq $b` 是 `(-not $a) -eq $b`,要写 `-not ($a -eq $b)`。

## 输出与编码

- 命令的输出编码 reins 已经设成 UTF-8,中文输出不会乱。但**脚本自己写文件**时:5.1 的 `Out-File`(`>`)写 UTF-16,`Set-Content` / `Add-Content` 写 ANSI(中文系统上是 GBK),`Get-Content` 把不带 BOM 的 UTF-8 读成乱码。要 UTF-8:`[IO.File]::WriteAllText($p, $s, (New-Object Text.UTF8Encoding $false))`,读用 `[IO.File]::ReadAllText($p, [Text.Encoding]::UTF8)`。
- 表格输出被重定向时按控制台宽度截断(常见是 80 或 120 列,截掉的地方是 `…`)。要完整内容:`| Out-String -Width 4096` 或 `ConvertTo-Json`。5.1 的 `ConvertTo-Json` 把 `<` `>` 写成 `\u003c` `\u003e`、日期写成 `\/Date(毫秒)\/`;`ConvertFrom-Json` 解顶层数组时 5.1 把它当一个对象、7 拆成多个。

## 路径与作用域

- 路径里有方括号(`a[1].txt`)时 `-Path` 把它当通配符,要用 `-LiteralPath`。(钉住)
- 函数里给外层变量赋值只改函数里的副本,要写 `$script:x`。
- 函数里没接住的输出都会混进返回值:`Get-Date` 这类调用后接 `| Out-Null`。
- 命令作为一段代码跑时,顶层可以写 `param($a = '默认值')`,默认值照常生效(钉住)。脚本运行期间列变量(`Get-Variable`)会多一个 `$global:__reins_sb`——reins 的包装脚本自己的,不用管。

## 报错怎么读、一次调用多贵

- 报错文字随系统语言(中文 Windows 上是中文),别按英文关键字匹配;位置在「所在位置 行:N 字符: M」或「At line:N char:M」那一行,出错的那一行会原样回显。
- 每次 PowerShell 调用光是启动就要 0.5 ~ 0.7 秒(7 要 0.9 ~ 1.1 秒)。批量操作写成一个脚本,别一条一条发。
