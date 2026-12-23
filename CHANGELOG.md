# Changelog

格式遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)。版本单一真相源：git tag。

## [未发布] — 2026-12-24 文档更正：多 Relay / Redis 联邦并没有实现（README、部署指南、站点首页、AGENTS）

只改文档，代码不变。

核对（2026-12-24，所有者问「规模化面建设得如何」时查的）：`go.mod` 里从来没有 Redis 客户端；`relay/redis_store.go` 与 `relay/event_federation.go` 是 v4.1.0（2026-07-28）加进来的两份草稿——文件头自己写着「需引入 Redis 客户端」「默认编译不含此文件」——三天后在 v4.2（2026-07-31，849d92e）删掉了。`TaskStore` 是接口，bbolt 是唯一的持久化实现（另有一份内存实现，给测试用）。Agent 的 `relay_urls` 只是「一个 Relay 连不上时改连下一个」，各 Relay 之间不共享任何状态。

而对外文档一直写着相反的话：

- README 中英文：「多 Relay 通过 Redis 共享 `TaskStore` + Pub/Sub 事件联邦」「Redis TaskStore/EventBus 联邦已实现并有测试」「Redis optional for horizontal scale」；架构图里的「TaskStore(bbolt/Redis)」；特性表里的「水平扩展」一行。
- DEPLOYMENT.md 的规模建议：「200–1000 台：多 Relay + Redis + Nginx LB」「1000+：Helm + Redis + HPA」。
- 站点首页中英文：「Redis 可选水平扩展」。
- 仓库的 AGENTS.md：「水平扩展就绪」「三层抽象化已就绪」「Redis 后端可选」、模块表里的「70% / 生产验证待补」，目录树里还列着两个已经不存在的文件。

现在全部改成实情：单 Relay 是目前唯一的部署形态；横向扩展没有实现；单 Relay 的实际上限没有压测数据；要隔离客户或业务就分开部署 Relay。

### 变更（升级须知）

无（只有文档）。

## [未发布] — 2026-12-23 PowerShell 反馈面：照着报错改命令，拿到的却是 CLIXML、错的行列号、没有行列号的语法错误（测试 1001 → 1033）

第五轮第七批，接 #29。起因是所有者问「大模型对 Windows PowerShell 不熟，有何解法」——先把「模型实际拿到的是什么」量了一遍（Windows PowerShell 5.1.26100 与 PowerShell 7.6.11、中文系统：58 个探针脚本 + 29 个边角脚本在新老两种调用方式下逐条对拍），再动手。对象是 Agent 的 PowerShell 执行器（`executors/powershell*.go`）和三个入口：CLI `task run`、Go SDK 的 `RunCommand`、Go MCP 的 `reins_run_command`。做法与前几批相同：先有红用例再修。

量到的几件事（都是 5.1 在旧调用方式——「UTF-8 前缀 + 用户脚本」整体 `-EncodedCommand`——下的表现）：写错的命令不改变退出码（`export X=1`、`ls -la`、找不到的路径都是「stderr 里一段报错、后面的语句照常执行、退出码 0」）；stderr 被序列化成 `#< CLIXML` 的 XML，没报错时也有一条「正在准备首次使用模块」的进度记录；报错位置的行号列号算的是整段命令（`所在位置 行:1 字符: 148`），回显出来的那一行是 Agent 的前缀；语法错误只有一句消息、没有行列号；脚本超过约 1.2 万字符进程就起不来；脚本全文（含口令）在进程命令行里看得到。

### 修复

- **MCP 的 `reins_run_command` 成功时只回 stdout，stderr 整个丢掉**。非终止错误既然不改变退出码，工具回给模型的就是「成功」加后面语句的输出——写错的那句没人提。现在回 `stdout`、`exit_code`，stderr 有内容时带上 `stderr` 和一句提醒 `note`（stderr 截到 4000 个字符）；失败时错误里带退出码、第一句报错和远端 stderr。
- **SDK 与 MCP 拿到的 stderr 是一坨 CLIXML**。此前只有 CLI 一份解码（`cmd/reins/io.go`）：SDK `RunCommand` 失败时的错误文本是 `exit 127: exit exit status 127; #< CLIXML`（取到的第一行是块开头的标记，报错在后面的 XML 里），`reins_task_run` / `reins_task_get` 把原样的 XML 交给模型。解码挪到 `internal/clixml`，三个入口共用；SDK 新增 `RunCommandFull`（交回整份结果，`err` 只表示没拿到结果）和 `CommandFailureError`。
- **报错位置算的是整段命令，回显的是 Agent 的前缀**。现在行号、列号相对提交的脚本，回显的就是出错的这一句（`At line:1 char:1` + `+ Get-Item -LiteralPath C:/nope/reins-missing`）。
- **语法错误没有行列号**。现在先用目标机自己的解析器（`Parser::ParseInput`）过一遍：有错时每条报一行 `reins syntax error: line L col C [ErrorId] 消息`，后面跟一行 `reins hint: …`（按 ErrorId 配的 9 种：`&&` / `||`、`??`、三元运算符、双引号里变量后面紧跟冒号、here-string 结束符缩进、少了右引号、大括号没配对、`<` 输入重定向），最后一行 `reins syntax errors: N (nothing was executed)`，退出码 1。PowerShell 本来也是整段解析通过才执行，这里只是把行列号补上。
- **没报错时 stderr 里也有一条进度记录；脚本超过约 1.2 万字符进程起不来；脚本全文在进程命令行里看得到。** 三条一起解决：脚本改经 stdin 送进去（见下）。
- **脚本开头的 UTF-8 BOM**：5.1 报「`'<BOM>Write-Output'` 不是命令名」——一个看不见的字符，照着报错改不出来。现在两种调用方式都把开头的 BOM 剥掉；只有 BOM 的命令按空命令拒绝。
- **既有测试把高危命令真的交给 PowerShell 执行**（这一批的全量测试把它照了出来）。`TestDispatcherPolicyBlocksServiceStop` 断言 `Stop-Service -Name WinDefend -Force` 会被策略拦下——默认策略里从来没有这条规则，那条命令每次测试都真的执行，是测试机上的 Defender 把它拦下的（实测：新调用方式下 PowerShell 报「此脚本包含恶意内容，已被你的防病毒软件阻止」，老调用方式下进程根本起不来——`fork/exec powershell.exe: Access is denied`）；`TestDispatcherPolicyNilSkipsCheck` 更是故意把策略设成 nil 之后真的跑 `Format-Volume -DriveLetter C`，靠「没提权 + 系统盘不让格式化」才没出事。在提权的终端里跑 `go test`、或在没有 Defender 的机器上，就是另一回事。现在：默认策略加两条规则——停 / 改 Defender 的服务（`Stop-Service` / `Set-Service` 对 `WinDefend` / `WdNisSvc` / `WdNisDrv`，含经管道的写法）、`Set-MpPreference -DisableRealtimeMonitoring`（及行为 / IOAV / 脚本扫描监控）`$true`，Relay 与 Agent 共用；这五条用例改成登记「只记录、不执行」的执行器，并断言执行器一次都没被调用。全仓逐个查过，会把高危命令交给真执行器的测试只有这两条（其余是 Relay / 策略层的用例，或带 `-WhatIf`）。

做法（Agent 的 PowerShell 执行器）：

- 默认走 stdin：命令行上只有一段固定的包装脚本（`-Command`），用户脚本经 stdin 送进去（UTF-8）。包装脚本依次做：设输出编码、看语言模式、读 stdin、用解析器过语法、按文本建脚本块（末尾空一行追加一句「最后一句失败就以 1 退出」）、在一个子作用域里点源执行。包装脚本自己的变量用完就删，用户脚本运行期间列变量只多出一个 `$global:__reins_sb`（脚本块自己）。
- 两种情况走老方式（stderr 在 Agent 上解 CLIXML）：**受约束语言模式的机器**（包装脚本里的 .NET 调用被策略拦掉——包装脚本打印一行带一次性随机串的标记、退出码 97，Agent 认出「退出码 + 标记」后按老方式再跑一遍；一次性串让用户脚本冒充不了这个标记，脚本不会被跑两遍）；**顶层写了 `return` / `break` / `continue` 的脚本**（这几句让脚本块提前返回，「失败后 return」的退出码会从 1 变成 0；一个只分词的小扫描器认这几种写法，注释、字符串、函数体里的不算，拿不准的往「走老方式」偏）。
- 出错的不一定是脚本里的某一句：「调用脚本块」这一句自己也会出语句级终止错误（报错、`$?` 变假、但不往外抛，后面的语句照常执行）。实测到的一种是脚本在调用时才编译、被 Defender 判成恶意内容——没有「点源之后按 `$?` 退出」的话退出码会是 0。用例用的是不依赖 Defender 的写法：顶层 `param` 带强制参数而没传值。
- 退出码：36 类脚本新老两种方式逐条对拍，全部一致（`exit N` 照旧；最后一句失败 → 1；最后一句是退出码非 0 的原生命令 → 1 而不是那个码——与此前相同，速查表里写了怎么拿到原生命令的码）。

### 文档

- `docs/powershell-notes.md`：一页速查表，每一条都在 5.1 上实测过，标「钉住」的另外写在 `TestPowerShellDialectFacts` 里——说法变了，测试先红。`reins_run_command` 的工具说明里写明目标是 Windows PowerShell 5.1、不支持 `&&` / `||` / `??` / 三元运算符、非终止错误不改变退出码、`exit $LASTEXITCODE`。

### 变更（升级须知）

- Windows Agent 的内联 PowerShell 任务改走 stdin。调用方看得到的差别：stderr 是纯文本（没有 CLIXML、没有进度记录——自己解析过 `#< CLIXML` 的客户端不受影响，块不再出现）；报错位置相对提交的脚本；语法错误的 stderr 是 `reins syntax error: …` / `reins hint: …` / `reins syntax errors: N (nothing was executed)` 三种行（只认 `ParserError` 字样的客户端要认新格式，CLI 已认）；进程命令行上只有包装脚本（脚本里读 `[Environment]::CommandLine` 看不到自己的脚本了；`MyInvocation.Line` 是包装脚本那一行、此前是空串）；用户脚本运行期间列变量多一个 `$global:__reins_sb`。
- **顶层的 `param` 块现在生效**。老调用方式里前缀排在前面，`param` 被当成命令名：报一条非终止错误、退出码还是 0（实测 `param($a = 'default')` → `$a` 是空的）。现在 `$a` 是 `default`。
- 没升级的 Agent 回的 CLIXML 由 CLI / SDK / MCP 解——新旧 Agent 都能用。
- SDK `RunCommand` 失败时的错误文本 `exit <码>: <error>; <stderr 第一句>` 里不再带「exit exit status N」这句通用说明（和开头的退出码说的是同一件事）；有别的含义的 `error`（超时、平台不支持）照旧带着。
- MCP `reins_run_command` 成功时多三个键：`exit_code`，以及 stderr 非空才有 `stderr` 与 `note`。
- 脚本任务（`-t script`、`-File`）没动：最后一句是失败的原生命令、或只是 `Write-Error`，退出码仍是 0（速查表里写了）。
- **默认命令策略从 32 条加到 34 条**（见上）：`Stop-Service -Name WinDefend`、`Set-MpPreference -DisableRealtimeMonitoring $true` 这类命令 Relay 直接拒、Agent 侧也拒，拒绝信息里提示「确有需要请到目标机本地操作」。`Get-Service` / `Start-Service`、`Set-MpPreference -DisableRealtimeMonitoring $false`、停别的服务都不受影响。
- **顶层 `param` 带强制参数、没传值的脚本现在以 1 退出**（非交互下不提示）。老调用方式里 `param` 整个不生效，这种脚本会带着一条非终止错误照常跑完、退出码 0。

### 发现但没动（留所有者）

- **受约束语言模式的回落只在「注入的语言模式」下验过**。本机没法模拟（`__PSLockdownPolicy` 环境变量在这台机器上不生效，5.1 与 7 都还是完整语言模式）。真机上的路径是：包装脚本里第一个 .NET 调用被策略拦掉 → 标记 → 老方式。建议在一台真有限制的机器上跑一次 `reins task run -t powershell -c "Write-Output ok"`。
- **TypeScript 版 `reins-mcp`（另一个仓、npm 包）没动**：它的 `reins_submit_task` / `reins_get_task` 交回去的还是原样的 stderr（新 Agent 是纯文本，没升级的 Agent 是 CLIXML）。
- **`-t script` 的退出码**：改成「失败就是非 0」是行为变化。
- **不替用户设 `$ErrorActionPreference = 'Stop'`**：会和此前不一致，而且 5.1 上 `Stop` + 原生命令 `2>&1` 会在第一行 stderr 处中断脚本。
- **CI 没有 Windows 任务**：这一批新增的用例里 17 条要真的 `powershell.exe`、只在 Windows 上跑，而 CI 的 job 全是 `ubuntu-latest`——它们从没在 CI 上跑过，只在本地门禁跑。加一个 `windows-latest` job（费用、时长）留所有者定。加了的话注意：Windows runner 上 `go test` 是提权运行的——这一批之前，`executors` 里有两条用例会真的执行 `Stop-Service -Name WinDefend` 和 `Format-Volume -DriveLetter C`。
- 其余各项见前几节，不变。

### 验证

- 实测（2026-12-23，不入库）：58 个探针脚本（5.1 与 7 各一遍）+ 29 个边角脚本在新老调用方式下对拍（退出码全部一致）；调用方式比较过四种（整体 `-EncodedCommand`、函数包装、`-Command -` 逐行、stdin + 脚本块），前三种各有硬伤。
- 单元（新增 32 个测试函数：executors 21、client 4、cmd/reins-mcp 5、cmd/reins 1、internal/cmdpolicy 1；CLIXML 的 2 个从 `cmd/reins` 挪到 `internal/clixml`；全仓 1001 → 1033）：
  - 执行器（真的 `powershell.exe`）：没报错时 stderr 为空、报错是文本；回显的是出错的那一句；语法错误带行列号与 ErrorId；9 种语法错误各带提示；3000 行的脚本照常跑；进程命令行上看不到脚本；36 类脚本退出码与老方式逐条对拍；7 类顶层 `return` / `break` / `continue` 的脚本退出码不变；包装脚本用不了时回落且脚本恰好执行一次、4 种「长得像但不重跑」；stdout 分块外送；超时照旧；空命令照旧拒绝；速查表里 15 条说法钉住；一次性串每次不同；开头的 BOM 被忽略；包装脚本的变量不留在用户脚本的作用域里；末尾是反引号、后面没有换行的脚本两种方式都是退出码 1；「调用脚本块」这一句自己出错（顶层 `param` 带强制参数、没传值）也以 1 退出且脚本不执行。分词器与两个提示函数是纯函数（任何平台都跑）：分词器 35 种该认出的写法 / 47 种不该认出的写法，提示按 ErrorId 配的 12 种情形、补提示行的 6 种情形；9 种语法错误的提示另在真的 `powershell.exe` 上各验一遍。
  - 分发器的命令策略（5 条既有用例改写）：执行器只记录、不执行；4 种高危命令都被拦下、说明是策略、执行器 0 次调用；策略为 nil 时命令原样到执行器（1 次调用）。默认策略新用例：7 种「关掉 Defender」的写法都拦、拒绝信息带提示，5 种相近的写法（看服务、起服务、`$false`、停别的服务）不拦。
  - SDK：`RunCommandFull` 交回 stderr 与退出码；任务失败与没拿到结果分开；失败文本不是 `#< CLIXML`；有别的含义的 error 照旧带着。MCP：成功时带 stderr / 退出码 / 提醒；stderr 为空时不带；没升级的 Agent 的 CLIXML 被解掉；工具说明点名 5.1 与三处常踩的写法；`reins_task_run` / `reins_task_get` 解 CLIXML。CLI：通用建议认得新格式、Agent 已给具体提示时不叠。
  - 修前证据（Windows）：执行器 12 条能在老调用方式上取红的里 7 条红（stderr 不是纯文本 / 回显的是前缀 / 语法错误没有行列号 / 没有提示 / 长脚本起不来 / 命令行上看得到脚本 / 退出码对拍）；MCP 4 条红（成功时没有退出码、stderr、提醒；错误文本是 `exit 1: exit exit status 1; #< CLIXML`；任务结果里是 XML）；SDK 1 条红；CLI 1 条红。补量补出来的三条：带 BOM 的脚本退出码 1、`reins-vars-in-scope=6`、`<` 没有提示。分词器的两条（不带括号的 `switch` 里的顶层 `return`）：变异体存活之后补的用例，加规则前红。策略的新用例在加规则前 7 种写法全不拦（红）。
  - 全量测试第一次跑出一条红，查下去是上面「既有测试把高危命令真的交给 PowerShell」那一条：新调用方式下 `Stop-Service WinDefend` 的结果成了成功——Defender 的拦截是「调用脚本块这一句自己出错」，当时包装脚本里管这一类的那句「点源之后按 `$?` 退出」刚被变异实验判成多余删掉了（对拍表里没有这种情形，变异体假活）。那一句恢复，并补了一条不依赖 Defender 的用例钉着。
  - 变异守护 108 处：调用方式的选择 9、包装脚本与回落判定 17、分词器 40、提示 12、SDK 6、MCP 14、CLI 2、CLIXML 解码 2、默认策略的新规则 5、分发器先过策略 1——104 处全部杀死（都在 Windows 上跑：其中 82 处是被与平台无关的用例杀死的，Linux 上同样杀得死；另外 22 处杀死它的是要真 `powershell.exe` 的用例——按跑出来的第一条红算，只在 Windows 上验过）；存活的 4 处逐条定性：「语法错误消息里的换行不压平」（防御性——探针里没遇到带换行的报错消息，压平是为了 Agent 侧按行配提示）、「追加的那句和脚本之间少空一行」（结果等价：末尾是反引号续行的脚本在建脚本块那一步出错、回落到老方式，退出码不变；留着空一行是为了让这类脚本走得到新方式）、「不看语言模式」（本机模拟不了受约束语言模式，杀不死；这道检查之外，包装脚本里的 .NET 调用本身也在 try/catch 里）、「`${名字}` 不整段跳过」（只影响「多走一次老方式」，不影响退出码）。第一轮（103 处）另逮出并改掉：分词器认不出不带括号的 `switch $x { … }` 里的顶层 `return`（会让「失败后 return」的退出码从 1 变成 0）、两条用例断言太弱（`RunCommand` 失败时交回的 stderr 没被断言、不在行首的 `reins syntax error` 没被断言不补提示）、三处多余的代码（老方式里关进度条那行——CLIXML 解码已经把进度记录丢了；分词器进作用域时循环层数的归零与恢复）。
  - 新用例连跑 3 遍，全绿。
- 门禁：Windows 全量测试全绿；gofmt、`go vet`（Windows / linux / darwin 三种目标）、6 个平台交叉编译、golangci-lint v2.12.2（CI 同版本；在 Windows 上对着 LF 副本跑，0 issues）。**Linux 原生的测试与竞态检测这一批没在本地跑**：开发机的 WSL 卡住（`Wsl/Service/ERROR_TIMEOUT`，里面的进程是所有者的，没重启），以 PR 的 CI（ubuntu、`go test -race`）为准。
- 没有另做真机端到端：用例直接调真实的 `powershell.exe`，不经 Relay 与 Agent 之间的传输。

## [未发布] — 2026-12-23 Agent 控制面：执行器 panic 带崩 Agent、畸形票据带崩 Agent、会话最后一段输出丢、数据连接漏协程（测试 990 → 1001）

第五轮第六批，接 #28。对象是 Agent 的控制面：任务从工作池进来到回结果（`pool.go` / `connection.go` 的 `runTask` / `tasks.go` 的取消表）、收循环里几支没隔 panic 的信令（直连票据、传输取消、隧道关闭）、数据面连接的生命周期（`dataconn.go`）、交互式 shell 会话（`session.go` / `recording.go`）。做法与前几批相同：先有红用例再修。「panic 会不会带崩进程」没法在测试进程里直接验——带崩的是整个测试进程——那三条用例的场景在子进程里跑，父进程只看退出码。用例里的 Relay 是一个极简的假 Relay（收注册、按测试下发信令）；shell 会话起的是本机真实的 `cmd.exe` / `sh` / `whoami`。

### 修复

- **执行器里一个 panic 带崩整个 Agent 进程**。任务是在 `WorkerPool.TrySubmit` 起的协程里跑的：`Submit` 有 recover、`TrySubmit` 没有，而任务实际走的是 `TrySubmit`；`Dispatcher.Dispatch` 自己也不 recover。一个执行器 panic，这台机器上全部会话 / 传输 / 隧道一起断，任务没有结果，Relay 那头等到超时。现在 `runTask` 把执行器的 panic 转成这条任务的失败结果（`任务执行 panic: …`）照常回给 Relay；工作池的两条提交路径共用一个带 recover 的入口兜底。panic 出来的失败不进幂等缓存——它多半是偶发的，重投的任务该有机会成功。
- **Relay 推来一条不带载荷的 `xfer_ticket` 就能带崩 Agent**。日志里对票据 ID 定长切片（`TicketID[:8]`），ID 来自 Relay、长度不定；不带载荷的信封 `Decode` 直接返回，ID 是空串，一切片就 panic；这一支（和传输取消、隧道关闭两支）不在收循环的 panic 隔离里，panic 沿 `recvLoop` 一路上去。现在三支都隔住；字段不全的票据（没有 ID / hash / 路径 / 合法的方向 / 有效期）不入库；日志按 ID 的实际长度截取。
- **shell 会话进程退出时，最后一段输出会丢**。进程一退出 `cmd.Wait()` 就返回、立刻发 Exit，不等两个读协程把管道里的输出送完；CLI 的 `reins shell` 收到 Exit 就退出，排在前面的输出在 CLI 里直接丢（录屏也在 Exit 之后被关掉）。`Wait` 还会关掉管道，读协程没来得及读的尾部一起丢——修前取红的那一遍里 Exit 帧发出时一段输出都没送到（顺序只有 `[exit]`）。现在先等读协程读到 EOF 再 `Wait`、再发 Exit；子进程起的后台进程还攥着管道时读不到 EOF，宽限 5 秒后照常收尾。
- **同一个会话 ID 开第二次，旧 shell 进程成了没人管的孤儿**。会话表按 ID 直接覆盖：旧进程从表里消失（断线时的 CloseAll、空闲回收都够不着它），旧会话的 stdout 还会录进新会话的录屏文件，它退出时按 ID 把新会话关掉。现在 ID 已在用就拒绝（回一个 Exit 帧），关掉之后可以再用；进程退出时的收尾只收自己这一条。
- **会话 ID 直接拼成录屏文件名**（`recordings/<ID>.cast`）：带路径分隔符 / `..` 的 ID 会把录屏写到目录外面去。ID 由 Relay 生成、调用方给不了，这一条是加固；现在 Agent 侧只认「字母或数字开头，字母数字与 `. _ -`，最长 128」，空 ID、控制字符、空格一并拒绝，进程都不起。
- **数据面连接每断一次漏一个写协程**。写协程绑的是主连接的 ctx：数据连接自己断了（主连接还在）它不退出，卡在等写入队列上直到主连接断开——连同它攥着的旧连接。现在每条数据连接有自己的 ctx，连接断开就退出。
- **数据面连接的重连退避不复位**。主连接早就是「稳定 60 秒以上的连接断开后退避复位」，数据连接这条循环只翻倍、不复位：长时间运行后每断一次都等满 30 秒，这期间传输全挤回主连接。现在口径与主连接一致；没连上过的断开（拨号失败 / Relay 不握手）照旧翻倍。
- **同一个任务 ID 的两段执行重叠时，后一段取消不了**。断线时被打断的那段还没退出、重连后重投的那段已经开始：前一段结束时把取消表里这个 ID 整个摘掉，后一段从此取消不了。现在摘的时候只摘自己登记的那一条。
- **会话的空闲时间 `lastInput` 写入不加锁**（写 stdin 与空闲回收并发，竞态检测下必报）。现在与读在同一把锁下。

### 变更（升级须知）

- 执行器 panic 的任务现在回 `success=false`、`error` 为 `任务执行 panic: …`（此前 Agent 进程带崩、任务没有结果）。同一个任务 ID 重投会再执行一次（幂等缓存里没有它）。
- 会话 ID 不合法或已在用：Agent 不起进程，回一个 `exit=true, exit_code=-1` 的 `shell_output`（此前不合法的 ID 照常起进程，重复的 ID 覆盖旧会话）。Relay 生成的 ID（`shell-` 加数字）不受影响。
- 会话进程退出到 Exit 帧发出之间多等一段：读协程读到 EOF 为止（通常几毫秒）；子进程起的后台进程还攥着管道时最多 5 秒。
- 数据面连接断开后的重连等待：连上并稳定 60 秒以上的连接断开，从 1 秒重新开始退避（此前一路翻倍到 30 秒）。
- 数据面连接没就绪就断开时，日志里的原因前面多一段「数据连接没有就绪: 」。

### 发现但没动（留所有者）

- **关闭 shell 会话、`monitor`、电源操作取消时只结束直接子进程**：任务进程走的是 `executors.runManaged`（Windows 的 Job Object / 其它平台的进程组击杀），这三处没走它——`procattr` 里「cancel 时 kill 整组」的注释对它们不成立。在交互会话里起一个长驻命令再关掉终端，那个进程会留着。改成整棵树收掉是行为变化，没做。
- **传输取消、隧道关闭两支的 panic 隔离是顺手补的**：两支里没有能注入的 panic 源，没配变异；票据那一支只去掉隔离时对现在的代码是等价变异体（校验与安全截取已经让它没有 panic 源，变异实验里单独跑存活），和定长切片叠在一起（= 修前）则杀死。
- **会话进程的宽限期 5 秒是写死的常量**，没有配置项。
- **`shell_open.shell` 由调用方给，Agent 直接当程序名执行、不校验**（读代码看到的，没实测）：CLI 的默认值是 `powershell`，在没有装 PowerShell 的 Linux Agent 上开会话会直接失败；反过来能开会话的调用方可以让 Agent 起任意一个可执行文件——他们本来就能下发任务，不构成提权。要不要限定成几种已知的 shell，留所有者。
- 其余各项见上一节，不变。

### 验证

- 单元（新增 11 个测试函数，都在 `agent/control_plane_test.go`；全仓 990 → 1001）：
  - 任务：执行器 panic 之后 Agent 进程活着、任务回失败结果并说明原因、同一个任务 ID 重投会再执行一次并成功、池里只有一个位置时下一个任务照常执行；直接交给 `TrySubmit` / `Submit` 的任务 panic 不带崩进程、位置照常还回去。
  - 票据：不带载荷、缺 ID / hash / 路径 / 方向 / 有效期的票据各记一条「不完整」且不入库；完整但 ID 不足 8 个字符的票据照常入库、日志按实际长度；之后任务照常执行。
  - 数据面连接：握手成功后被掐断三次之后写协程数回到原样；重连退避序列在「连上过的连接断开」之后从头来、没连上过的照旧翻倍。
  - 取消表：同一个任务 ID 的两段执行重叠，前一段被取消、走完收尾之后，后一段仍能被取消；两段都结束后表里不留。
  - 会话：重复 ID 被拒且第一条原样留着、关掉后可再用；10 种不安全的 ID 都被拒、进程都不起；登记表直接调（不存在才登记、按会话收尾只收自己）；进程退出时 Exit 帧排在全部输出之后、录屏里的输出与送出去的 stdout 相同；`lastInput` 并发读写（竞态检测下）。
  - 修前证据（Windows）：7 条红——执行器 panic 与票据切片是子进程带崩（退出码 2，栈分别是 `TrySubmit` 协程 → `runTask` → `Dispatch` 与 `recvLoop` → `connectAndServe` → `Run`）；写协程 3 次断开多出 3 个；退避序列 `[1s 2s 4s 8s 16s]`；后一段「没有动静」；重复 ID 开出了第二个会话；10 种不安全 ID 全都开了进程（表里留下 10 条）；Exit 帧发出时输出还压着、之后也没有输出送达。`lastInput` 那条在 Linux 竞态检测下红（`session.go` 的 `WriteInput`）。退避那一条的红取在「基线 + 两个只供用例用的挂点」上（退避等待函数、稳定判据；行为未改）——新用例引用了它们，纯基线编译不过。「池的兜底」「登记表直接调」两条是修后补的，修前修后都绿，各靠变异体打红。
  - 变异守护 35 处：任务（recover 了不转失败结果 / 不 recover / 失败原因不写 panic / 回成功 / 失败结果进幂等缓存 / 池的入口不 recover / `TrySubmit`、`Submit` 绕开它）、取消表（摘的时候不比对〔修前〕/ 永远不摘 / 收尾时拿的不是自己那条）、数据面连接（写协程绑回主连接的 ctx〔修前〕/ 断开不取消自己的 ctx / 退避不复位〔修前〕/ 没连上过也算稳定 / 稳定判反 / 不看保持时长 / 没就绪的断开不带标记）、会话（ID 不校验〔修前〕/ 允许点开头 / 允许斜杠 / 不限长度 / 登记不查有没有人用〔修前〕/ 不登记进表 / 按会话收尾看到是自己不动 / 不比对〔按 ID 摘〕/ 不等读协程读完〔修前〕/ stdout 不录屏）、票据（定长切片〔修前〕/ 缺 ID、hash、路径、方向、有效期各一处照常入库）——34 处在 Windows 与 Linux 上全部杀死；最后 1 处只在竞态检测下看得出（把 `lastInput` 的写入挪出锁），在 Linux `-race` 下单独跑、杀死（Windows 上不带 `-race` 的对照看不出差别）。
  - PR 的 CI 上红过一次（GitHub 的 2 核 runner，`-race` 加覆盖率）：`TestTaskPanic…` 收到第一个结果后立刻重投同一个任务，而 Agent 是先发结果、协程退出时才还工作池的位置——第二个请求比位置还回来早到一步，被 NACK（`pool_full`），第二个结果不再来。生产里 Relay 的补投隔着网络往返，撞不到这个窗口；真撞上也会走「NACK → 回退 pending → 再补投」。用例改成等位置还回来再投（也成了「panic 的任务把位置还回去」的显式断言）。本机（Windows / WSL，含 2 核 `-race` 30 遍）重复不出来；把窗口人为拉长（那之后的一行日志慢 30 毫秒）后确定性地复现了同一条日志序列。
  - 门禁重跑（b9b）时竞态那一步红过一次，红的是与这一批无关的既有用例 `TestAuditQueryFilterAndPaging`（`since=2.5s` 期望 3 条、实得 5 条）：按代码，实得 5 只有在处理器取的墙钟比用例开头取的还早 1.5 秒以上时才可能。拿单调时钟做参照量了跑门禁的这台机器的 WSL：系统时钟比宿主快约 10%，靠每 30 秒一次的回拨（每次约 2.5 秒）纠正——探针前 9 分钟记到 17 次。用例里 `since` 改成绝对毫秒时间戳（接口本来就支持），相对写法另用「1h」验一次；之后门禁（b9c）四步全绿。
  - Linux 竞态检测下这一批的用例各跑 10 遍，0 数据竞争。
- 门禁：Windows 与 Linux 两套测试全绿（Linux `go test -race`，0 数据竞争）、golangci-lint 0、6 个平台交叉编译、文档计数门禁。
- 没有另做真机端到端：用例是假 Relay + 真实本机进程；真 Relay 与真 Agent 之间这一批改的几条路径只有各自的单元用例。

## [未发布] — 2026-12-23 传输与隧道的通道登记表：进行中的 ID 被顶掉、隧道开头的数据被丢、Agent 断线后请求挂到超时（测试 966 → 990）

第五轮第五批，接 #27。对象是 Relay 里文件传输与端口转发隧道的通道登记表（`wsConn` 的 `xferChannels` / `xferReady` / `xferComplete`）和用它的几个 HTTP 处理函数（上传 / 下载；隧道的开、发数据、轮询、关），连带 Agent 侧的隧道会话登记和 CLI 的 `tunnel open`。做法与前几批相同：先有红用例再修。用例是真 Relay + 真 WebSocket + 假 Agent——假 Agent 能把一次传输 / 隧道停在「进行中」（数据没发、ready 没回、校验结果没回），好让用例在这个当口发起第二个请求，或者把 Agent 掐断。

### 修复

- **进行中的 `transfer_id` / `tunnel_id` 会被同 ID 的后到请求顶掉**。登记表按 ID 无条件登记：后到的请求把先到的通道换掉，任一方退出时还把对方的通道一并删掉。下载进行中时用同一个 ID 再上传，上传回 200「成功」，先到的下载等到超时、拿到一个空响应。现在登记通道之前先占住 ID：已在进行中回 409，传输 / 隧道结束才释放。
- **隧道开头的数据被丢**（Relay 与 Agent 各一处）。Relay：隧道的数据通道要到控制台开始轮询（`GET /api/tunnel/poll`）才登记，开隧道之后、第一次轮询之前 Agent 发来的帧找不到通道，直接丢弃——目标是「服务端先说话」的协议（SSH 横幅、SMTP / Redis 问候）时，隧道开头的数据就这么没了。Agent：会话是在回 ready 之后才登记的，控制台拿到 ready 就发来的数据按「隧道不存在」丢弃——对「客户端先说话」的协议，第一个请求就这么没了。现在 Relay 在开隧道时就登记，Agent 先登记再回 ready。
- **隧道开着时用同一个 `tunnel_id` 再开一次，会把正在用的数据通道删掉**：第二次 open 照常 200，而它一返回就把这个 ID 的通道清掉，原来的轮询流从此读不到东西。现在再开回 409；开成功之后会话留到隧道关闭。
- **同一条隧道可以同时有两个轮询流**：每个 poll 都新登记一条通道顶掉前一个——前一个流从此读不到东西，而且它退出时会把后一个的通道删掉。现在轮询流接的是开隧道时登记的那条；同一条隧道同时只能有一个，第二个回 409。
- **轮询没开过 / 已关掉的隧道会挂成一条空流**（登记一条通道然后一直读，直到客户端自己放弃）；现在回 404。`POST /api/tunnel/data` 往不存在的隧道发数据照样回 200「已转发」（Agent 那边丢弃），现在回 404。
- **关隧道不清会话**：`POST /api/tunnel/close` 只通知 Agent，Relay 这边的通道留着，在用的轮询流继续挂着。现在先清会话（在用的轮询流随之结束），再通知 Agent。
- **Agent 断线之后，进行中的下载和隧道轮询要挂到 30 分钟超时**：断线时数据通道只是被标记「结束」，通道本身不关，处理函数也不看那个标记。现在处理函数看它：把缓冲里已有的数据发完就结束。
- **Agent 在回 ready 之前断线，上传 / 下载的处理函数空指针 panic**：等待 ready 的通道被关闭，处理函数对着收到的空指针取字段——panic 被 net/http 接住、连接直接被掐断，客户端只拿到 EOF。上传还有同一个写法的第二处：数据全部发出之后等 Agent 的校验结果，这时断线同样 panic。现在都回 502 并说明原因（上传后断线的那一条带上已发字节数，并写明「是否写入成功未知」）。开隧道的同一种情形此前回 504「agent 返回空 ready」——Agent 没有返回任何东西，它是断线了；一并改成 502。
- **Agent：重复的 `tunnel_id` 照常接受并顶掉原来那条**——第二次 open 再拨一条连接、回 Accepted=true，把第一条会话从表里换掉：第一条连接从此没人管，两个连接共用一个 ID 收数据，第一条的读 goroutine 结束时还会把新的这条删掉。现在同一个 ID 已在用就拒绝（`tunnel_id 已在使用`），连号都不拨；两次并发的 open 都过了拨号前检查的窗口，由登记时的「不存在才登记」兜底。
- **CLI `reins tunnel open` 被 Relay 拒绝时打印「Agent 拒绝: 」加一个空原因**：只看响应体里的 `accepted` 字段，而 Relay 的错误体里没有它。现在打印「Relay 拒绝(HTTP 状态码): 原因」。

### 变更（升级须知）

- `POST /api/transfer/upload` / `download` 的 `transfer_id`、`POST /api/tunnel/open` 的 `tunnel_id` 已在进行中：回 409（此前 200 且顶掉先到的）。调用方自己给 ID 的，同一个 ID 不能并发复用；一次结束之后可以再用。CLI / SDK 给的 ID 都是每次传输一个，不受影响。
- **隧道的会话从开隧道留到隧道关闭**（此前每次轮询各登记一条通道、轮询流一走就清）。随之而来的三件事：
  - 轮询流断开到下一条接上之间，Agent 发来的帧先攒着（最多 32 帧）；此前这段时间的帧直接丢。
  - 没有轮询流在读时缓冲满了（32 帧）就丢帧（记一次日志），不等；正按背压等着的帧，在轮询流走了的时候被叫醒、重新决定等还是丢。不这么做，没人读的隧道会把 Agent 这条连接的读循环挡住（心跳应答、任务结果都走这条连接）。
  - 隧道开着却 60 秒没有轮询流在读（控制台崩了 / 忘了调 close），Relay 把它关掉并通知 Agent（`TunnelClose`，原因 `idle`）。开隧道到第一次轮询之间、一条轮询流结束到下一条接上之间，都算「没人轮询」。60 秒是取的默认值，没有配置项。
- `GET /api/tunnel/poll`：隧道不存在（没开过 / 已关闭）回 404（此前挂成空流）；这条隧道已有轮询流回 409。轮询流一接上就发出响应头（不必等到第一帧数据）；隧道被关 / Agent 断线时把缓冲里的发完就结束（此前挂到 30 分钟超时）。
- `POST /api/tunnel/data`：隧道不存在或已关闭回 404（此前 200）。
- Agent 在回 ready / 校验结果之前断线：上传 / 下载 / 开隧道回 502（此前客户端拿到 EOF；开隧道是 504）。
- `deploy/openapi.yaml` 补上传输与隧道几个端点此前缺的参数和 409 / 404 / 502 / 504 响应说明。

### 发现但没动（留所有者）

- **下载在 Agent 断线后「正常结束」**：响应头已经是 200，处理函数发完缓冲里的数据就返回——客户端看到的是一个干净结束的短文件，分不清是传完了还是断了（隧道轮询流同理）。HTTP 在发出响应头之后改不了状态码；可以让 Relay 这时掐断连接（`http.ErrAbortHandler`），客户端就会看到意外 EOF——是行为变化，留所有者定。调用方目前能做的是自己核对大小 / 摘要。
- **控制台的 `transfer_id` 是 `"xfer-" + Date.now()`**：同一毫秒发起两次会撞 ID。以前撞了是顶掉通道（这一批修的那条），现在是后到的回 409——不再静默出错，但报错本身还在。建议照 CLI 的写法加一段随机后缀（三份相同的 `app.js` 要一起改）；这一批没动控制台。
- **「没人在读就丢帧」对隧道意味着什么**：轮询流断开到重新接上之间超过 32 帧的部分会丢。隧道里的连接靠上层协议自己重传；想让 Relay 帮忙多攒一会儿就得加大缓冲或加配置项，没做。
- 其余各项见上一节，不变。

### 验证

- 单元（新增 24 个测试函数：Relay 20 个在 `relay/xfer_registry_test.go`，Agent 3 个在 `agent/tunnel_registry_test.go`，CLI 1 个在 `cmd/reins/tunnel_cli_test.go`；全仓 966 → 990）：
  - 通道登记表：同 ID 的上传 / 下载回 409 且先到的下载拿到完整内容、结束后 ID 可再用；两个并发的同 ID 下载恰好一个拿到内容、另一个 409（判定在放行之前做——「两个都 200」是合法的串行情形）。
  - 隧道：轮询开始前 Agent 发来的数据不丢；在用时再开回 409 且原来的流照常；第二个轮询 409 且第一个照常；轮询没开过 / 已关掉的隧道 404、关隧道后在用的流结束、ID 可再开；往不存在的隧道发数据 404；有人在读的隧道过了好几个期限也不关；最后一条轮询流走了之后到期关掉；开成功后一直没人轮询到期关掉并通知 Agent；没人在读时的大量帧不挡这台 Agent 的其它消息；轮询流走了之后 Agent 的帧不挡这台 Agent 的其它消息。
  - 直接调的三条（从 HTTP 外面没法确定地到达的时刻）：有消费者时缓冲满了按背压等、消费者走了等着的帧不再等；到期检查到点时发现有人在读就不关、没人读才关并通知 Agent；Agent 的登记「不存在才登记」兜底与 `cancel` 配置。
  - Agent 断线：下载进行中立即结束；上传 / 下载 / 开隧道在回 ready 之前断线各回 502；上传在校验结果回来之前断线回 502；隧道轮询立即结束。
  - Agent：同一个 `tunnel_id` 开第二次被拒、不再拨连接、不顶掉第一条；ready 刚发出去就到的数据写到远端。
  - CLI：被 Relay 拒绝时打印 Relay 的原因。
  - 修前证据（Windows，把修好的文件换回修前的版本再跑）：Relay 14 条、Agent 2 条、CLI 1 条在修前的代码上红——通道登记表 2 条、轮询开始前的数据、再开隧道、第二个轮询、轮询不存在的隧道、往不存在的隧道发数据、Agent 断线后下载 / 轮询不结束、上传 / 下载 / 开隧道在回 ready 之前断线（客户端拿到 EOF / 504）、上传在校验结果回来之前断线（EOF）、一直没人轮询不关；「等着的帧在轮询流走了之后还接着等」在头一版实现上红（那个窗口是头一版留下的）。其余 6 条（Relay 的有人在读不到期 ×2、没人在读时丢帧、轮询流走了之后帧不挡连接，Agent 的兜底登记）修前修后都绿——它们锁定的是新行为和兜底，每一条都有变异体能把它打红。
  - 变异守护 32 处：登记表（不查占位 / 不释放占位 / 轮询不查并发 / 不标记「有人在读」/ 轮询不存在的隧道时现登记）、隧道处理函数（开隧道不查 ID / 不在开时登记通道 / open 一返回就清会话 / 不开始计「没人轮询」/ 断线回 504 / 发数据不查隧道 / 轮询不看结束信号 / 关隧道不清会话）、传输处理函数（上传不占 ID / 上传与下载等 ready 不防空指针 / 上传等校验结果不防空指针 / 下载循环不看结束信号）、新生命周期的三条保障（不丢帧 / 有消费者也丢 / 不叫醒 / 叫醒了不重看 / 不摘「有人在读」/ 流走了不重新计期限 / 到期不管有没有人都关〔两处一起坏〕/ 到期不通知 Agent）、Agent（拨号前不查 / 登记不查 / 不配 cancel / 先回 ready 后登记）、CLI（被拒时不看状态码）——Windows 与 Linux 上全部杀死。
  - Linux 竞态检测下这一批的用例各跑 10 遍，0 数据竞争。
  - 顺带：测试用的 Relay 服务器收尾加固（`newUploadRelay`）——先掐掉还连着的客户端连接；`Close` 10 秒不返回就记一行、不再让整包测试跟着挂到 go test 的超时（处理函数卡死的回归会直接卡住收尾——这一批一个自己死锁的变异体撞上了）。
- 门禁：Windows 与 Linux 两套测试全绿（Linux `go test -race`，0 数据竞争）、golangci-lint 0、6 个平台交叉编译、文档计数门禁。
- 没有另做真机端到端：用例是真 Relay + 真 WebSocket + 假 Agent；真 Agent 只跑了它自己的单元用例（隧道会话登记）。

## [未发布] — 2026-12-23 任务存储关闭：关库与并发读写是数据竞争、关库不等正在进行的读写（测试 963 → 966）

第五轮第四批，接 #26。对象是 `internal/taskstore.Store`（Relay 的任务库，bbolt）的关闭路径——上一批写存储用例时在竞态检测下撞上过一次，这一批把它查清。做法与前几批相同：先有红用例再修。用例是真 bbolt 文件：第一条要在竞态检测下跑（CI 的 Linux `-race`）才看得出修前的样子，第二条靠接缝在哪个平台上都能确定地验，第三条是行为锁定。

### 修复

- **任务存储关闭时与正在进行的读写是数据竞争，而且关库不等它们返回**。`Store` 里只有 4 个写方法与 `Close` 持同一把互斥锁，其余 20 个方法不加锁读 `s.db`；`Close` 持锁把 `s.db` 置成 nil。三件事：读与写并发是数据竞争（竞态检测下报——每个不持锁的方法各报一次，20 个）；「检查 `s.db` 非 nil → `Close` 把它置成 nil → 调 `s.db.View`」会空指针 panic；`Close` 不等正在跑的读写返回——库在读写进行中被关掉。现在 `Store` 的锁换成读写锁：除了 `Close`，每个方法在用 `s.db` 的整个期间持读锁，`Close` 持写锁等它们都返回再关库。写方法原来持的也是这把锁——它们之间不需要互斥（bbolt 自己把写事务串行、`Batch` 自己合批），所以一律改成读锁：写之间不再排队。关闭之后的行为没变（读方法按 P2-7 回空值，其余报 `ErrStoreClosed`）。

### 变更（升级须知）

- `Store.Close()` 现在要等正在进行的读写返回才关库：一次读写最长多久，Close 就最长等多久（读写都是一次 bbolt 事务的时长，`Store` 的方法里没有在事务中间等外部事件的地方）。Relay 关闭时因此最多多等一个在途事务的时间。
- 任务写入之间不再在 `Store` 这一层排队（改由 bbolt 自己串行）；对调用方不可见。
- 上一批两条「读事务刚结束 store 被关」的用例改成关底层的 bbolt 库：`Store.Close` 现在要等读方法返回，而接缝正是在读方法里被调用的——走 `Store.Close` 会自己等自己。它们验的仍是「解析在读事务里做完」。

### 发现但没动（留所有者）

- 按「同类写法」把全仓扫了一遍（有 `Close`、且别的并发方法读同一个字段的）：Relay 的审计日志（`closed` 标记有单独的读写锁，第四轮修的）、Agent 的会话录制器（关库不改字段，对已关闭文件的写只是报错）、内存版任务库（每个方法都持锁，`Close` 是空操作）——没有同样的写法。
- 其余各项见上一节，不变。

### 验证

- 单元（新增 3 个测试函数，都在 `internal/taskstore/close_race_test.go`；全仓 963 → 966）：
  - `TestStoreCloseRacingWithEveryOperation`：Store 的 24 个公开操作每个单独一轮——8 个协程不停地只调它，另一个协程把 Store 关掉：不 panic；关了之后这个操作如实说「关了」（优雅降级的 7 个回空值，其余报 `ErrStoreClosed`）。
  - `TestCloseWaitsForInFlightRead`：接缝把一次 `GetTask` 卡在「读事务已结束、还没返回」上——这期间 `Close` 不该返回；读取一返回，`Close` 才返回；之后读取优雅回空。
  - `TestStoreOperationsAfterCloseReportClosed`：不带并发的行为锁定——关闭之后哪些方法报错、哪些回空值；重复关闭无事；公开操作登记了 24 个（新加方法要登记）。
  - 修前证据：竞态检测下（Linux）`TestStoreCloseRacingWithEveryOperation` 恰好 20 个子用例红、20 份 `WARNING: DATA RACE`（写都是 `Store.Close` 的 `s.db = nil`，读是各个不持锁的方法），持锁的 4 个写方法的子用例是绿的；`TestCloseWaitsForInFlightRead` 在 Windows 与 Linux 上都红（「读取还没返回，Close 不该先返回」——不需要竞态检测）。行为锁定那条修前修后都绿。
  - 变异守护 7 处：4 个方法各去掉读锁（`GetTask` / `ListTasksByStatus` / `UpdateTaskStatus` / `SaveTask`）、`Close` 改成读锁（两处：拿并发用例和接缝用例各杀一次）、`Close` 完全不持锁——在 Linux 竞态检测下全部杀死（前 5 处连跑两遍都是）；其中靠接缝用例的 2 处在 Windows 上（不带竞态检测）也杀死。上一批「事务外解析」的 2 个变异体（N43 / N44）在改过的关库用例上仍然杀死。
- 门禁：Windows 与 Linux 两套测试全绿（Linux `go test -race`，0 数据竞争）、golangci-lint 0、6 个平台交叉编译、文档计数门禁。
- 没有另做真机端到端：对象是 Relay 进程内的存储层，用例是真 bbolt 文件。

## [未发布] — 2026-12-23 任务 ID：同 ID 并发提交互相覆盖、Relay / CLI 自己生成的 ID 撞号、时钟生成的版本号 / 规则 / 快照名撞了静默覆盖（测试 930 → 963）

第五轮第三批，接 #25（12-22 开工，23 收尾）。上一批在基线日志里看到「一个任务 ID 被下发了 58 次」，这一批把任务 ID 从头到尾查了一遍：调用方指定的 `task_id` 并发重复提交会怎样、Relay 与 CLI 自己生成的 ID 会不会撞。做完之后按「拿时钟当 ID / 名字」把全仓再扫一遍，又找到三类同类的：cron 规则的自动 ID 与新建、更新仓库的自动版本号、CLI 的自动快照名，外加六个用裸时钟戳的 ID（`task run` 的任务 ID、批量 / DAG 作业 ID、shell 会话 ID、上传 / 下载的兜底 `transfer_id`）。做法与前几批相同：每条先用测试复现（红）再修（绿）。对象都在 Relay / CLI 进程内，用例是真 Relay + 真 WebSocket + 真 bbolt / 真文件系统；这一批没有另做真机端到端。

### 修复

- **同一个 `task_id` 并发提交会互相覆盖**。`POST /api/tasks` 的查重是「先 `GetTask`、再 `SaveTask`」，两步之间没有互斥；`SaveTask` 无条件覆盖。用例（存储装饰器把 8 个并发请求全部卡在查重之后、再一起放行）：8 个都回 202，任务列表里只剩最后写入的那一份——其余提交者的命令没了，却以为自己提交成功了；两个租户各给自己的 Agent 提交同一个 `task_id` 也是两个都成功，记录的归属租户跟着后写的翻（这正是查重本来要防的事，只是多了一个并发的窗口）；流式端点 `POST /api/tasks/stream` 与普通端点抢同一个 ID 同理；Agent 离线时的排队分支同理。现在存储层加 `CreateTask`（bbolt 与内存两个实现）：在同一个写事务里「不存在才建」，已存在回 `ErrTaskExists`、什么都不改；两个端点的新建路径都走它，撞上回 409「task_id … 已存在」。
- **Relay 自己生成的任务 ID 会撞号**。电源操作、脚本库运行、更新任务、批量下发的 ID 都是「前缀 + 裸 `time.Now().UnixNano()`」——Windows 上连续调用常拿到同一个值（第四轮在 CLI 上实测 200 个里 56 个撞）：用例里同时提交 40 个电源操作，任务列表里只剩 18 条，互相覆盖。cron 任务的 ID 是「cron-<规则>-<时分秒>」，同一秒里两次触发就是同一条，后一次把还在执行的前一次记录覆盖回 pending、再被投一次。批量端点的 `randSuffix` 名叫随机，其实取的是时钟位——Windows 上同一时刻生成的后缀都一样。现在所有入口共用一个进程内严格递增的纳秒戳（`internal/uniq`，CLI 的任务 ID 也改走它），随机后缀改用系统随机源；cron 任务的 ID 改为「cron-<规则>-<纳秒戳>」。这些入口的新建路径也都走 `CreateTask`：万一还撞号（ID 生成器坏了）是报错而不是静默覆盖（用例把纳秒戳钉住不动，电源操作 / cron / 脚本库运行 / 更新四条路径各验一遍）。
- **其余六个裸时钟戳的 ID**：
  - cron 规则不带 `id` 时是「cron-<毫秒戳>」。Windows 上系统时间隔一阵才走一格，脚本连着建规则会拿到同一个 ID——第二条被当成「规则 ID 已存在」回 409，调用方根本没给过 ID。
  - CLI `task run` 的任务 ID 是「cli-<类型>-<毫秒戳>」。第四轮把其余命令都换成了 `uniqueNano`，这一处漏了：背靠背跑两条 `task run` 会撞号。
  - 批量作业 / DAG 作业的 ID、shell 会话 ID、调用方没带 `transfer_id` 时上传 / 下载的兜底 ID 是「前缀 + 裸纳秒戳」（批量与 DAG 另带 4 位随机后缀）。它们不落盘，撞号不会覆盖任务记录，但会在进程内的登记表里顶掉前一个：前一个批量的进度从此查不到、两个终端会话共用一个 ID（输出串到一起）、两次传输的分片混进同一个文件。
  - 以上全部改走 `internal/uniq`。
- **同步批量端点里有目标落盘失败时，任务照样往下投、审计也记一笔「已提交」**（`POST /api/tasks/batch`；`SaveTask` 的错误此前被整个丢掉）。现在建不出来的目标不投、不记「已提交」、不写审计，其余目标照常。这一条是审读本批自己的 diff 时发现的：第一版只是把落盘失败的目标跳过了，计数和审计还照旧。
- **cron 规则的新建：查重与落盘不原子**。`AddRule` 先查有没有同 ID 的规则、再无条件覆盖落盘，两步不在一把锁里。用例（接缝把两个提交都卡在查重之后）：两个租户同时用同一个规则 ID 建规则，两个都回 201，后写的把先写的覆盖掉（规则划进了另一个租户），而且两条都登记进 cron 引擎——同一规则到点触发两遍。现在落盘走 `CreateCronRule`（同一个写事务里「不存在才建」），`AddRule` 全程持调度器的锁。
- **更新仓库的自动版本号撞了静默覆盖**。不带 `?version=` 上传时版本号是「v<日期>-<时分秒>」：同一秒里再传一次拿到同一个名字，`os.Create` 把上一次的二进制截掉重写，两次都回「上传成功」，仓库里只剩后传的那份——先传的那份回给调用方的 SHA256 对不上磁盘上的文件；并发上传时是几份内容交错写进同一个文件。现在自动版本号不与仓库里已有的版本重名（同一秒里得到 `-2`、`-3` …；只剩 SHA256 旁车或 `.agent` 的名字也跳过），落盘用「不存在才创建」。显式版本号同名覆盖是既有行为，不变。
- **CLI 的自动快照名撞了静默覆盖**。不带 `--name` 时快照名是「snap-<日期>-<时分秒>」：同一秒里再采一次同名覆盖，前一份没了，命令照常回「已保存」。现在撞名时换下一个序号（`snap-…-2`、`-3` …），打印的和之后 `diff` 用的都是最终落盘的名字。显式 `--name` 同名覆盖是既有行为，不变。
- **任务存储：读到任务 / 结果之后才解析，而那段字节在读事务结束时就失效了**（收尾时 Linux 门禁撞出来的既有缺陷——自 7-22 引入 bbolt 持久化起就在，v4.8.0 / v4.9.2 / v5.0.0 都含，不是本批改出来的）。`Store.GetTask` / `GetResult` 在 `View` 返回之后才 `json.Unmarshal`：`bucket.Get` 给的字节直接指向 bbolt 的内存映射，只在这次读事务期间有效。并发写入让库扩容（重新映射、旧地址被解除映射）时，进程段错误退出——门禁在 Linux 上被本批「同时提交 40 个电源操作」的用例撞出来（`fatal error: fault`，调用栈 `json.Unmarshal ← GetTask ← deliverTask ← handlePower`；普通跑与 `-race` 跑都挂，同一份代码在 Windows 上普通测试没有撞出来过）。现在解析在读事务里做。按「同类写法」扫过全仓：bbolt 的读事务只在 `internal/taskstore/store.go` 里有 9 处，其余 7 处本来就在事务里解析或拷贝。

### 变更（升级须知）

- 同一个 `task_id` 并发重复提交：修前全部回 202（互相覆盖），现在恰好一个 202、其余 409「task_id … 已存在」。串行的重复提交修前就是 409，没变。
- cron 任务的 ID 从「cron-<规则 ID>-<时分秒>」变成「cron-<规则 ID>-<纳秒戳>」；不带 `id` 新建的 cron 规则从「cron-<毫秒戳>」变成「cron-<纳秒戳>」。按这两个格式做解析的脚本要改。其余自动生成的 ID 前缀与形态不变，只是其中的纳秒戳改为进程内严格递增。
- Relay 自己生成任务 ID 的入口（电源操作 / 脚本库运行 / 更新 / 批量 / cron）落盘失败时如实报错（500「任务落盘失败」或记日志并跳过该目标），不再静默地继续下发。
- `POST /api/crons` 并发用同一个规则 ID 新建：恰好一个 201、其余 409（修前可能两个都 201，后写的覆盖先写的）。
- `deploy/openapi.yaml` 补上 `POST /api/tasks` 与 `POST /api/tasks/stream` 的 409 响应（`task_id` 已存在）。
- 更新仓库的自动版本号撞名时带序号（`v20260102-150405-2`）；CLI 的自动快照名同理（`snap-20260102-150405-2`）。
- 内部包 `internal/taskstore`：`TaskStore` 接口新增 `CreateTask(task) error`（仓库外实现不了这个接口，不影响外部使用者）；`Store` 新增 `CreateCronRule(rule) error`。
- 测试接缝（生产里都是 nil）：`relay` 包的包级变量 `uniqueNano` / `updateClock` / `beforeCreateBinary` / `beforeCronRuleSaved`；`cmd/reins` 的 `snapshotClock`（`uniqueNano` 在 CLI 里也做成了变量）；`internal/taskstore` 的 `afterReadView`（`GetTask` / `GetResult` 的读事务结束之后）。

### 发现但没动（留所有者）

- **显式版本号同名覆盖**：`POST /api/updates/upload?version=vX` 再传一次会截断重写；上传中途断开时这个版本的二进制已被删掉（同名覆盖的场景下只剩旧的 `.sha256` 旁车）。它既是「把传坏的那份换掉」的便利，也是「同一个版本号底下换了二进制」的风险（已经升到 vX 的 Agent 不会再拉）。
- **上传进行中的版本可以被下载到半个文件**：下载端点直接读落盘文件，上传边写边读；靠 Agent 下载后的 SHA256 校验拦住。根治是先写临时文件、传完再改名。
- **传输与隧道的通道登记表按调用方给的 ID 无条件登记**（2026-12-23 收尾时读代码看到的，没动）：`POST /api/transfer/upload` / `download` 与打开隧道都用请求里的 `transfer_id` / `tunnel_id` 直接登记等待通道与数据通道，ID 已在进行中时不拒绝——后到的请求顶掉前一个的通道，同一个 Agent 上另一个进行中的传输从此收不到自己的帧（等到超时），后到的请求读到的是前一个传输的数据。撞得上的是调用方自己传的 ID（Relay 自己生成的兜底 ID 现在不会撞了）。下一批用测试复现后修（登记时「已在使用」就回 409）。
- 上一节列的其余各项不变：Relay 不知道工作池大小（协议变更）、`POST /api/tasks` 写帧失败回 502 但任务留在 pending、任务存储关闭时的数据竞争（下一批修）、Agent `TrySubmit` 协程没有 recover、`/api/agents` 不暴露在途数、`UploadCompressed` / `DownloadDecompressed`、MCP 同步调用 / `reins_power` 无二次确认、macOS 没有实测、按标签批量部署、`update rollback`、`health-check` 的退出码语义、`allow_all_roots` 的口径、控制台 CSP、Agent 子进程 `CREATE_NO_WINDOW`。

### 验证

- 单元 / 集成（新增 33 个测试函数：relay 22、internal/taskstore 6、internal/uniq 2、cmd/reins 3；全仓 930 → 963）：
  - 同 ID 并发（`task_create_test.go`）5 条：普通端点 8 个并发只有一个成功且 Agent 恰好收到一条、两个租户抢同一个 ID 只有一个成功且记录是赢家的、流式与普通端点抢同一个 ID、cron 任务同一秒两次触发是两条任务、40 个电源操作是 40 个不同的任务。
  - 各入口（`task_id_sources_test.go`）9 条：Agent 离线时并发同 ID 只有一个被排队（普通 / 流式各一条）、流式端点并发同 ID 只有一个成功、纳秒戳钉住不动时电源操作 / cron / 脚本库运行 / 更新四个入口撞号不覆盖先来的那条、各入口确实经过 `uniqueNano`（五个子项）、随机后缀不是时钟位。
  - 其余 ID（`other_id_sources_test.go`）1 条 5 个子项：批量作业 / DAG 作业 / shell 会话（回给调用方的与下发给 Agent 的是同一个）/ 上传 / 下载没带 ID 时，生成的 ID 里的号来自 `uniqueNano`（把序列钉成定值起的递增数逐个验）。
  - cron 规则（`cron_rule_create_test.go`）2 条：不带 id 连建三条是三个不同的 ID、两个租户并发用同一个规则 ID 新建只有一个成功（记录是赢家的、cron 引擎里只登记一条）。
  - 同步批量（`batch_sync_store_test.go`）1 条：有目标的任务建不出来（存储装饰器让它落盘失败）时，那台不投、不记「已提交」、审计里没有它，其余两台照常。
  - 更新仓库（`update_version_test.go`）4 条：同一秒先后上传是两个版本且内容与 SHA256 各对各的、同一秒并发上传 8 个是 8 个版本（接缝 `beforeCreateBinary` 把 8 个上传卡在「查完重、还没创建」的窗口上）、只剩 SHA256 旁车 / `.agent` 的名字也跳过、显式版本号同名仍覆盖（行为锁定）。
  - 存储层：`create_test.go` 2 条（bbolt 与内存两个实现的「不存在才建」：建成 → 列得出 → 再建被拒且原记录不动 → CAS 之后仍被拒 → 删除后可重建；已关闭的 store 报错）、`create_cron_test.go` 1 条（同一段，外加 `SaveCronRule` 仍无条件覆盖）、`remap_test.go` 3 条（读事务刚结束库就扩容——任务与结果读出来完好；读事务刚结束 store 被关——这一次读取照常返回、进程不崩，任务 / 结果各一条。复现的前提是 tasks / results 两个桶大到不能内联：太小的桶被 bbolt 内联在父节点里，只读事务打开时会拷一份到堆上，事务结束之后照样能读）。
  - `internal/uniq` 2 条：跟时钟走、时钟不动接着数；32 个协程各 2000 次不重复。
  - CLI：`snapshot_test.go` 2 条（不带 `--name` 连续采三次是三份、内容各是各的、打印的是最终名字；显式 `--name` 同名仍覆盖）、`task_run_id_test.go` 1 条（`task run` 的任务 ID 里的号来自 `uniqueNano`）。
  - 修前证据：最终版的测试原样放到修前的代码上跑——任务 ID 的 5 条红（8 个并发都回 202 / 两个租户都成功 / 流式与普通都成功 / 同一秒的 cron 只剩 1 条 / 40 个电源操作只剩 18 条）；其余三处是先加不影响行为的时钟缝 / 接缝再跑：cron 规则 2 条红（ID 是毫秒戳 / 两个租户都 201）、其余 ID 6 条红（5 个子项 + `task run`，ID 里都是真实时钟戳）、更新仓库 3 条红（同一个版本号 / 并发撞号 / 旁车被盖）、CLI 快照 1 条红（第二次采集盖掉第一次）。两条「显式同名仍覆盖」修前修后都绿，是行为锁定；「同步批量里落盘失败的目标」那条在本批第一版代码上是红的（「已提交」记了 3）。
  - 存储读事务解析的两条关库用例修前在 Windows 与 Linux 上都是进程段错误退出（不是断言失败）；撞出崩溃的那条电源用例修后在 Linux 上普通跑 30 遍、`-race` 跑 10 遍全过。变异体 N43 / N44 把 `GetTask` / `GetResult` 各改回「事务外解析」，由对应的关库用例杀死——`GetResult` 那个变异体起初拿「扩容」用例去杀、活了下来（扩容之后新映射可能盖回旧地址，失效的那块内存里数据还是对的），换成关库用例才确定地死；「扩容之后读到的内容完好」那一条留作行为锁定。
  - 变异守护：44 处写法逐个改回「想当然的写法」，每一处都有用例变红（Windows 上 44 处；最终代码上全量重跑；与平台语义有关的 11 处另在 Linux 上补跑——10 处杀死，N17「随机后缀用回时钟位」在 Linux 上等价（Linux 的时钟是细粒度的，这个差别只在 Windows 的粗时钟下看得出；Windows 上它由 `TestRandSuffixIsRandomNotTheClock` 杀死））。
- 没有另做真机端到端：这一批的对象都在 Relay / CLI 进程内，用例是真 Relay + 真 WebSocket + 真 bbolt / 真文件系统；真实 Agent 上这一批只改了 Relay 发出的 ID 的取值。
- 门禁：Windows 与 Linux 两套测试全绿（Linux `go test -race`，0 数据竞争）、golangci-lint 0、6 个平台交叉编译、文档计数门禁。

## [未发布] — 2026-12-22 Relay 调度：工作池满之后 pending 的任务没人补投、投递次数记两次、在途计数只增不减（测试 900 → 930）

第五轮第二批，接 #24。上一批的端到端顺带取证的 Relay 调度缺陷，在这一批修：Agent 同时执行的任务数有上限（`max_concurrent_tasks`，默认 4），池满时 Agent 回 NACK（`pool_full`），Relay 把任务回退 pending——之后就没有人管了。做法与前几批相同：每条先用测试复现（红）再修（绿），最后在真实 Relay + 真实 Windows Agent 与 WSL 里的真实 Linux Agent 上各跑一遍（SDK 走仓库外的探针程序）。

### 修复

- **工作池满之后 pending 的任务没人补投**。修前补投只发生在 Agent **重连**时（`dispatchPendingTasks`），reaper 只扫 dispatched / acknowledged。真实 Relay + 真实 Agent 实测（两个平台一致）：60 个并发下发，Windows 上 52 个、Linux 上 48 个一直卡在 pending，直到调用方超时（约 100 秒）；4 个 8 秒的长任务加 1 个短任务，短任务卡 78 秒后超时。CLI 的 `exec` / `task batch`、SDK、MCP、控制台连发都会撞到。现在 Relay 给每台 Agent 记一份「被拒」状态（`relay/backlog.go`）：Agent 每结束一个任务（结果 / 取消）就空出一个位置，立刻补投一个；没有任何结束信号时按退避探测——间隔 1 秒起、连续被拒翻倍、封顶 30 秒；Agent 重连时照旧全量补投；它名下没有待补的任务时退出被拒状态。不在被拒状态时结果不触发补投（任务在提交的那条路径上直接下发，不和提交者抢同一条刚存下的任务）。
- **每次投递 Attempt 被记两次**（`MaxTaskAttempts = 5` 实际只允许投 3 次）。`CASDispatchToPending` 已经把 pending → dispatched 与 Attempt +1 一步记好，下发之后又存了一份 dispatched 快照、再 +1。现在 CAS 之后不再回写。
- **下发之后的回写会盖掉先到的回帧**。Agent 的 ACK / NACK / result 可以快到赶在那份回写之前：任务已被拒收（回退 pending）或已被取消，又被改回 dispatched——被拒的任务要等 reaper 超时才重投，已取消的任务看起来还在跑。和上一条同一个根因，同上修。
- **拒收会烧掉投递次数**。NACK 走的是 `UpdateTaskStatus(pending)`，只改状态不退次数：等空位的任务每被拒一次就少一次机会，第 5 次之后被 `dispatchTask` 判成「达到最大投递次数」转 failed（真实 Relay 上实测连续被拒的任务 Attempt 2 → 4 → 6）。现在走 `NackToPending`（bbolt 与内存两个存储实现都实现）：回退 pending 的同时把这次投递记的次数退回去；重复的拒收帧什么都不改。
- **在途任务计数只增不减**。`dispatchTask` 加一，可任务完成（`onTaskResult`）、被拒（NACK）、取消三条路径都不减，只有 reaper 回退时减；`SelectBestAgent` 的评分里在途数乘 10——每完成一个任务就给这台 Agent 永久加 10 分（用例：跑过几个任务的 Agent 哪怕更闲也选不上）。现在三条路径都减，且只在这次状态转换真的成功时减（结果与取消同时到达只减一次）；加一挪到写帧之前——拒收可以快到赶在收尾之前，先减后加会被钳在 0。
- **并发投递同一条任务时后到的会报错**：补投 / reaper 重投 / 重连补投刚好抢先，`POST /api/tasks` 回 502「转发任务失败」——任务其实在跑。现在 CAS 失败且任务已在途（dispatched / acknowledged）时视为已投递；已终态的仍然报错。
- **补投的三处细节**（第一版自己引入、审读 diff 时发现，各有一条红用例）：
  - 过不了租户中央闸的任务（Agent 被改绑到别的租户之后旧租户留下的 pending）会挡住后面的任务——第一版「一出错、只要任务还是 pending 就停下」把它们每次都排在队首，等于换一种形式把「卡在 pending」带回来。现在挑任务时就滤掉（判据与下发前的检查是同一个函数 `taskPassesGate`），只剩这类任务时退出被拒状态。
  - 两条补投抢同一条任务（结果触发的 / 探测的 / 取消处理的），输掉的那个把凭据白扔了——空着的位置要等下一个任务结束才有信号。现在凭据还回去接着投下一条。
  - 补投时帧写不出去（连接不行了）还接着往下写。现在停下等重连，这一条回到 pending、在途减回去，并按退避再探（连接没断干净、也不重连的时候也有人重试）。

### 变更（升级须知）

- 被拒（`pool_full`）的任务现在会自动补投，不再依赖 Agent 重连。**升级重启后 Agent 重连，此前卡在 pending 的任务会被一并下发**（修前重连也是这样）——里面有已经不想执行的旧任务的话，升级前先取消。
- Attempt 的口径变小：一次投递记一次（修前记两次），被拒的投递不计数。按 Attempt 值做监控 / 告警的要看一眼。
- `POST /api/tasks` 写帧失败时的错误文案多了前缀「任务帧没写出去: 」（HTTP 状态码不变，仍是 502）。
- 内部包 `internal/taskstore` 的 `TaskStore` 接口新增 `NackToPending(taskID) (bool, error)`（仓库外实现不了这个接口，不影响外部使用者）。
- `relay` 包里多了两个测试接缝：包级变量 `dispatchWritten` / `dispatchWrite`（nil = 不起作用）。

### 发现但没动（留所有者 / 下一批）

- **Relay 不知道 Agent 的工作池有多大**（协议里没有这个数）：现在全靠信号（空位 / 被拒 / 退避探测），Agent 重连那一下仍是全量补投、超出的会被拒一轮（之后按位置补）。让 Agent 在注册 / 心跳里带上池大小，才能从一开始就按位置投——协议变更，所有者定。
- **`POST /api/tasks` 写帧失败时回 502，但任务留在 pending**（任务列表里看得见），补投要等 Agent 重连。要么回 202「已排队」，要么把任务判失败——所有者定。
- **任务存储关闭时与并发读写有数据竞争**（2026-12-22 竞态检测报的，下一批修）：`Store.Close` 加锁写 `s.db = nil`，各方法不加锁读它——关机时若还有处理 goroutine 在跑会撞上，本批的测试收尾就撞了一次。
- Agent 的 `TrySubmit` 协程没有 recover（`Submit` 有）：任务处理里 panic 会带崩 Agent。
- `/api/agents` 不暴露在途任务数。
- 补投每次列出该 Agent 名下全部 pending 任务再按租户滤：待补任务上万时，每个结果都要扫一遍（毫秒级）；没有做按 Agent 的索引。
- 上一节列的其余各项不变：`UploadCompressed` / `DownloadDecompressed`、MCP 同步调用 / `reins_power` 无二次确认、macOS 没有实测、按标签批量部署、`update rollback`、`health-check` 的退出码语义、`allow_all_roots` 的口径、控制台 CSP、Agent 子进程 `CREATE_NO_WINDOW`。

### 验证

- 单元 / 集成（新增 30 个测试函数：relay 27、internal/taskstore 3；全仓 900 → 930）：
  - 调度表（`backlog_table_test.go`，定时器换成假的）7 条：退避翻倍与封顶、凭据只在被拒状态下记、凭据上限、探测给一个凭据、补完 / 重连 / 下线各清什么、nil 表什么都不做、零值会武装真的定时器。
  - Relay 级（`dispatch_backlog_test.go`，假 Agent 是真 WS 连入的一端）20 条：被拒的任务在有空位之后被补投、没有任何信号也自己重试且不成风暴、连续被拒不耗尽投递次数、一次投递只记一次 Attempt、在途计数回到 0、选最闲的 Agent 不被历史带偏、抢在收尾之前到达的 ACK / NACK / result 不被盖掉（接缝 `dispatchWritten` 把收尾挡住）、并发投递同一条任务后到的视为已投递、取消释放在途 / 给被拒的任务腾位置、重连全量补投、结果不抢刚提交的任务、探测只补一个、在途在写帧之前就加（同一个接缝）、结果与取消同时到达只减一次（存储装饰器排出先后）、过不了闸的任务不挡后面的、输掉竞争不白扔凭据（存储装饰器让两条补投同时拿到清单）、帧没写出去就停下并退避再探（接缝 `dispatchWrite`）、超过最大投递次数的不挡后面的、中央闸判据的 7 种情形。
  - 存储层（`nack_test.go`）3 条：bbolt 与内存两个实现的拒收回退语义（非终态回退并退次数、已是 pending 不动、终态与不存在报错）、状态索引保持一致。
  - 修前证据：最终版的测试文件原样放到修前的代码〔e08881a〕上跑——12 条能编译的 Relay 级用例里 10 条红，2 条是覆盖用例（重连全量补投、结果不抢刚提交的任务——修前也是对的）；其余用到新符号，编译不过。第二版补的 4 条用例里 2 条在第一版代码上是红的（过不了闸的挡住后面的、帧写不出去不退避再探），1 条是覆盖用例（超过最大投递次数的不挡后面的）；「输掉竞争不白扔凭据」那条在第一版代码上的红是假的（用例前提写错了），修前证据由变异体 M31 给。
  - 变异守护：39 处写法逐个改回「想当然的写法」，每一处都有用例变红（Windows 上 39 处；另 3 处在 Linux 上各跑一遍）。
- 端到端（真实 Relay + 真实 Agent + 仓库外的 SDK 探针；只打回环；不发任何电源操作）：Windows 真 Agent 与 WSL 里的真 Linux Agent（dash）各 12 项——60 个并发下发全部完成且每个任务的 Attempt 都是 1、4 个 8 秒的长任务加 1 个短任务都完成且短任务在长任务让出位置之后几秒内返回、「选最闲的 Agent」照常、全程没有任务被判成「达到最大投递次数」。修前同一套脚本两个平台都是 6 过 / 6 不过（Windows 60 个里完成 8 个、Linux 完成 12 个，其余卡到超时）。
- 门禁：Windows 与 Linux 两套测试全绿（Linux `go test -race`，0 数据竞争）、golangci-lint 0、6 个平台交叉编译、文档计数门禁。

## [未发布] — 2026-12-22 Go SDK 与 MCP 服务器：Linux / macOS 的 Agent 上跑不了命令、并发下发撞任务 ID、错误没有原因、上传下载被 60 秒总超时掐断（测试 869 → 900）

第五轮第一批，接 #23。前四轮的对象是 CLI 与 Relay；这一批换到 Go SDK（`github.com/V-T-V/reins/client`）与 MCP 服务器 `reins-mcp`（它就是用这个 SDK 写的）。最要紧的一条：**SDK 的 `RunCommand` / `StreamCommand` / `Sysinfo` 只会发 powershell 任务**——真实 Linux Agent 上 Relay 直接回 400「agent … 不支持任务类型 powershell」，SDK 与 MCP 的 `reins_run_command` 对非 Windows 的机器完全不可用，而 MCP 工具的说明里写着「Linux 走 sh」。其次是 Windows 上并发下发会撞任务 ID（200 个并发只有 12 个不同的 ID），以及所有错误都只有一句「HTTP 403」。

端到端还顺带取证了一条 **Relay 调度的既有缺陷**（工作池满之后 pending 的任务没人补投，见「发现但没动」）——它涉及任务状态机，不在这批里修。做法与前几批相同：每条先用测试复现（红）再修（绿），最后在真实 Relay + 真实 Windows Agent 与 WSL 里的真实 Linux Agent 上各跑一遍（MCP 走 stdio JSON-RPC，SDK 走仓库外的探针程序）。

### 修复

- **`RunCommand` / `StreamCommand` / `Sysinfo` 在 Linux / macOS 的 Agent 上一律失败**。修前三处都只发 powershell 任务；对真实 Linux Agent 实测，Relay 回 400「agent … 不支持任务类型 powershell (能力: [script monitor file browse update shell xfer_offset update_dl])」。现在按目标 Agent 的平台选任务类型（Agent 列表的 `os` 字段是 `runtime.GOOS/runtime.GOARCH`）：Windows 与平台未知的（列表里查不到，或这个凭据看不了列表）维持 powershell——原本能用的调用不因为多出来的这次查询而失败；其余平台发 sh 脚本。**命令要按目标 Agent 的 shell 语法写**（按 PowerShell 写的命令在 Linux 上会按 sh 执行并报错）。平台查询受调用方的 ctx 约束（`StreamCommand` 取消时不被它卡住）。
- **非 Windows 上的 `Sysinfo`**：一段 POSIX sh（Linux 门禁与 CI 上是 dash），输出与 Windows 版同字段的 JSON——`hostname / os / cpu / memTotal / memFree`；`cpu` 取 1 秒内 `/proc/stat` 的忙时间占比（%），没有 `/proc` 的平台是 `null`；内存单位与 Windows 版一致（MB）。
- **任务 ID 撞号**。`Tasks().Run` / `StreamCommand` / 上传的 ID 是 `sdk-<纳秒戳>`：Windows 上 `time.Now` 连续调用常拿到同一个值——200 个并发下发只有 12 个不同的 task_id（单测实测），真实 Relay 上 4 个并发就有 1 个失败。现在纳秒戳之后带进程内递增序号。
- **下载的 transfer_id 写死成 `dl-compress`**。Relay 按 transfer_id 给数据分流（`xferChannels[transferID]`，同 ID 的后一次注册顶掉前一次）——并发下载的第二次会让第一次永远等不到数据。现在每次下载一个 ID。
- **错误没有原因**。`GET /api/agents: HTTP 403`——凭据、角色、标签白名单、路径策略、任务 ID 重复全一个样，SDK 的调用方（和 MCP 那头的 AI）无从判断该怎么办。现在带 Relay 返回的 `error` 字段（响应不是 JSON 就带开头一段原文）：`GET /api/agents: HTTP 403: agent 拒绝: 路径不在 allowed_roots 内`。
- **`Secrets().Delete` 不看 HTTP 状态**：被拒（403）、凭据不存在（404）都当成功返回。
- **任务被取消 → 报「任务超时」**。`Tasks().Run` 只把 completed / failed 当终态，被取消的任务要等超时窗口（timeout + 10 秒）走完才报「任务超时」（真实 Relay 上实测：取消已被受理（202），SDK 30 秒后还没返回）。现在终态里认 cancelled，立刻返回「任务已取消」；终态却没有结果也不再返回 `(nil, nil)`（修前 MCP 的 `reins_task_run` 把它显示成 `null`，看着像成功）。
- **上传 / 下载 / 版本二进制的流被 http 客户端的 60 秒总超时掐断**。`http.Client.Timeout` 连读 body 也算在内：慢链路上大文件传到 60 秒被客户端自己掐断，而 Relay 那头的上限是 30 分钟。现在走流式连接：`Upload` / `Download` 没有 ctx 时上限 30 分钟，`UploadContext` / `DownloadContext` 由调用方的 ctx 决定；`Updates().DownloadStream` 返回的流整次（含读 body）上限 30 分钟。
- **上传不带大小与校验和**：Agent 落盘后无从核对。现在能回退的 reader（`*os.File`、`bytes.Reader` 等）先算出大小与 SHA256 随请求发给 Relay，Agent 据此核对；不可回退但不超过 64MB 的先读进内存算；再大的不带（如实）。
- **SDK 没有公开的下载方法**（只有按 gzip 解压的 `DownloadDecompressed`）→ 新增 `Download` / `DownloadContext`（原样字节）。
- **`SubscribeEvents` 单行上限 256KB**（`bufio.Scanner` 的默认值）：`task_result` 事件带着整段 stdout，超过就「token too long」——整条流悄悄断掉、事件丢了（真实 Relay 上实测：命令输出 2MB，事件一个没收到）。现在用 `StreamExec` 同一个解析器（上限 64MB）；取消订阅返回 ctx 的错误（`errors.Is` 认得出），服务端关流返回 nil。
- **`SubscribeTaskResult` 在事件流提前结束时干等到超时**：修前只有出错才报，流被服务端正常关掉时什么也不报。现在流一结束就返回「事件流结束: 没等到任务 X 的结果」。
- **`Sysinfo` / `RunCommand` 失败不说原因**：「sysinfo 失败」；「exit 127: exit exit status 127」（真实 Linux Agent 上 `Get-Date` 的报错是 `sh: 1: Get-Date: not found`，在 stderr 里，错误里没有）。现在带退出码与 stderr 的第一行；MCP 的 `reins_run_command` 失败时把远端 stderr 全文（至多 4000 字符）附在错误里。
- **MCP 服务器**：
  - **工具参数不校验**：空的 `agent_id` 原样下发（Relay 回 400，AI 看到的是一句 HTTP 错误）、`timeout: -1` 与 `86401`、`limit: 100000`（把整份任务历史倒给 AI）、`delay: -1`、缺必填项报的是一句 JSON 解析错误；`task_type` 对、`payload` 缺的任务被下发并在远端失败（显示成一个结果）。现在按 inputSchema 核对必填项、数值范围在服务器里校验（`timeout` 1 ~ 86400、`limit` 1 ~ 1000、`delay` 0 ~ 86400）：isError 并点名是哪个参数，一个请求都不发给 Relay。
  - **工具处理器 panic 直接冲垮 stdio 循环**（后面的请求全没人处理）→ 变成 isError，服务照常处理下一条。
  - **stdin 上一行超过 8MB：静默退出码 0**（宿主只看到进程「正常结束」）→ 退出码 1 并在 stderr 说明；超限之前的请求照常得到响应。
  - `reins_run_command` 的说明写清「命令按目标 Agent 的 shell 语法写」，其余工具的说明里写上参数范围。

### 变更（升级须知）

- SDK：`RunCommand` / `StreamCommand` / `Sysinfo` 在非 Windows 的 Agent 上现在会真的执行（修前被 Relay 以 400 拒绝）。
- SDK 的错误文案变了：带 Relay 的原因。按旧文案（`…: HTTP 403` 结尾）做匹配的调用方要看一眼。
- `Tasks().Run`：任务被取消立刻返回错误；终态没有结果返回错误（修前 `(nil, nil)`）。
- `Upload` / 下载不再受 60 秒限制（没有 ctx 时上限 30 分钟）；`SubscribeEvents` 在取消时返回 `ctx.Err()`。
- MCP：参数不对不再下发；`limit: 0` 现在报错（修前当 20）；stdin 超长行退出码 1（修前 0）。
- 新增公开方法：`FileService.Download` / `DownloadContext` / `UploadContext`。

### 发现但没动（留所有者 / 下一批）

- ★**Relay 调度：工作池满之后 pending 的任务没人补投**。Agent 同时执行的任务数有上限（`max_concurrent_tasks`，默认 4）；池满时 Agent 回 NACK（`pool_full`），Relay 把任务回退 pending——但补投只在 Agent **重连**时发生（`dispatchPendingTasks`），reaper 只扫 dispatched / acknowledged。真实 Relay + 真实 Agent 实测：60 个并发下发，52 个卡在 pending 直到 SDK 超时；4 个并发加 1 个还在收尾的任务也会卡 1 个。CLI 的 `exec` / `task batch`、SDK、MCP、控制台连发都会撞到。修法涉及任务状态机（按空位补投，同时避免 NACK 风暴与重复投递），单独立项。
- 读代码所见、还没用测试坐实：**Relay 的在途任务计数只增不减**。`dispatchTask` 下发时加一，可任务完成（`onTaskResult`）与被拒（NACK）两条路径都不减，只有 reaper 回退时才减；`SelectBestAgent` 的评分是 `CPU×0.4 + 内存×0.3 + 在途数×10`（注释里写着「任务权重最高」）——照读法，每完成一个任务就给这台 Agent 永久加 10 分，7 个任务之后历史累计就压过任何 CPU / 内存差距。和上一条放在同一批修。
- `UploadCompressed`（发送前 gzip——Agent 落盘的是 gzip 数据，注释里写着「Agent 需在写入前解压」，没有实现）与 `DownloadDecompressed`（假设对端发的是 gzip）这一对名不副实，没动。
- `Tasks().List(limit)` 在 SDK 侧不设上限（Relay 自己夹到 500）；MCP 侧已经校验。
- MCP 一次 `tools/call` 是同步的，`notifications/cancelled` 不打断正在执行的工具。
- `reins_power` 经 MCP 调用没有二次确认（CLI 有 `--yes`）：受标签白名单与审计约束，是设计如此；要不要加确认，所有者定。
- macOS Agent 没有实测（没有机器）：方言选择放宽到了 macOS；sh 版体检在没有 `/proc` 的平台上 `cpu` 是 `null`。
- 上一节列的其余各项不变：按标签批量部署、`update rollback`、`health-check` 的退出码语义、`allow_all_roots` 的口径、控制台 CSP、Agent 子进程 `CREATE_NO_WINDOW`。

### 验证

- 单元 / 集成（新增 31 个测试函数：client 22、cmd/reins-mcp 9；全仓 869 → 900）：
  - 能在修前的代码〔ad70775〕上编译的 27 个里 24 个是红的，另 3 个是覆盖用例（`TestSDKDialectFallsBackWhenThePlatformIsUnknown`、`TestSDKSubscribeEventsReturnsCtxErrOnCancel`、`TestMCPAcceptsGoodArgumentsAndPassesThemThrough`）；4 个用到新符号（`serve` / `maxLine` / `idNow` / `sysinfoShScript`），在修前的代码上编译不过。修前证据是把**最终版**的测试文件原样放到修前的代码上跑的（去掉那 4 个）。
  - 假 Relay（`httptest`）记录每个下发的任务、请求体与 query：`TestSDKRunCommandPicksTheAgentDialect`（Windows / Linux / macOS / 不在列表里四种）、`TestSDKStreamCommandPicksTheAgentDialect`、`TestSDKSysinfoOnNonWindowsAgent`、`TestSDKTaskIDsAreUniqueUnderConcurrency`（200 个并发；修前只有 12 个不同的 ID）、`TestSDKIDsStayUniqueWhenTheClockStandsStill`（把取时间的函数钉成常数——序号那一位在哪个平台上都确定地验到）、`TestSDKSecretDeleteReportsFailure`、`TestSDKErrorsCarryTheRelayReason`（GET / POST / DELETE / 上传）、`TestSDKRunReturnsWhenTheTaskIsCancelled`、`TestSDKRunDoesNotReturnNilWithoutAnError`、`TestSDKUploadSendsSizeAndChecksum`（`bytes.Reader` 与 `*os.File`）、`TestSDKDownloadsUseDistinctTransferIDs`、`TestSDKUpdateDownloadStreamIsNotCutShort`、`TestSDKSubscribeEventsAcceptsLargeEvents`、`TestSDKSubscribeTaskResultReturnsWhenTheStreamEnds`、`TestSDKSysinfoFailureSaysWhy`、`TestSDKRunCommandFailureIncludesStderr`；MCP 侧 `TestMCPRejectsBadArgumentsBeforeCallingTheRelay`（14 种无效参数，一种都不碰 Relay）、`TestMCPRunCommandPicksTheAgentDialect`、`TestMCPTaskWithNoResultIsNotOk`、`TestMCPToolPanicBecomesIsError`、`TestMCPErrorTextCarriesTheRelayReason`、`TestMCPRunCommandFailureShowsStderr`、`TestMCPServeReportsOversizedLine`、`TestMCPServeAnswersEachRequestOnce`。
  - 真实执行：sh 版体检脚本在 Linux 门禁 / CI 上真的跑一遍（dash + 真实的 `/proc`：字段齐全、cpu / 内存是数字）；Windows 上跳过——MSYS 的 `/proc` 是模拟的（`/proc/stat` 全 0），起进程又慢。
  - 白盒三条：把带总超时的 http 客户端的 `Timeout` 调到 200ms、假 Relay 等 600ms 再回——上传、下载、版本二进制的流都不经过它（修前都被掐断）。
  - 变异守护：把这一批的 30 处写法逐个改回「想当然的写法」，每一处都有用例变红（Windows 上 28 处、Linux 上 3 处——体检脚本的两处与任务 ID 的序号那处只在 Linux 上跑得到 / 才有意义；任务 ID 那条把时钟钉死之后两边都杀）。变异抽检逮到两件事：MCP「不追加 stderr」对原有用例存活——SDK 的错误里已经带了 stderr 第一行，同一个断言两处都能满足，把关键信息放到第二行才分得清；任务 ID 的序号在 Linux 上本来就不重复，把取时间的函数做成变量、钉成常数才杀得掉。
- 端到端（真实 Relay + 真实 Agent + 真实 `reins-mcp`〔stdio JSON-RPC〕+ 仓库外的 SDK 探针；只打回环；Agent 不带 `power_allowed` 标签——电源操作 Relay 一律拒绝，本机不可能真的关机）：
  - Windows Agent：36 项全过——MCP 的 initialize / tools/list（14 个工具、没有 `required:null`）、`reins_run_command`、6 种无效调用一个任务都不下发（Relay 的任务计数不变）、`reins_sysinfo`、`reins_task_run`、`reins_power` 被拒且错误带原因、stdin 超长行退出码 1；SDK 的 `RunCommand` / `StreamCommand` / `Sysinfo`、并发下发、上传 3MB（`bytes.Reader`）与 12MB（`*os.File`）后远端 SHA256 一致、`Download` 两份、三个并发 `Download` 各是各的内容、删除不存在的凭据报错、电源被拒带原因、任务被取消后很快返回「已取消」、`SubscribeEvents` 收到 2MB 的 `task_result` 事件、`DownloadStream`（20MB）与上传的一致、不存在的版本 / 错的 token 带原因；全程没有任何电源任务下发。修前同一套脚本：16 过 / 17 不过（另 2 项基线没有对应的 API）。
  - Linux Agent（WSL2 Ubuntu 24.04，dash）：34 项全过——同一批检查，外加「PowerShell 语法的命令按 sh 执行并报找不到命令、错误带 stderr」。修前同一套脚本：11 过 / 20 不过——`reins_run_command` / `RunCommand` / `StreamCommand` / `Sysinfo` 在 Linux Agent 上全是 `POST /api/tasks: HTTP 400`。
  - 修前的表现与红证据留在本机（仓库外的 `D:\Temp\reins-r3\`：`b4-red-base-final.json` 与 `b4-red-base-final-summary.json`〔27 个里 24 红 / 3 绿逐个列名〕、`b4-mutants-win-final2.txt`、`b4-mut-wsl-*-final2.txt`、`tools\e2e-sdkmc-wt.mjs`、`tools\e2e-sdkmc-linux.sh`、`e2e-sdkmc-win-run5.txt`、`e2e-sdkmc-linux-run4.txt` 与它们对基线的 `*-base-run1.txt`、`evidence-poolfull\`）。
- 门禁（数字见 AGENTS「指标」）：测试 869 → 900；Windows 887 PASS + 4 SKIP；Linux 877 PASS + 7 SKIP；golangci-lint 0；`-race` 0 数据竞争；六平台交叉编译；`check-docs.sh` 过。第一遍最终轮 lint 报过 6 条 `bodyclose`（SDK 里「读完再关」包成了辅助函数，linter 只认调用点上的 `resp.Body.Close()`）→ 拆成只负责读的 `drainBody`、关流留在调用点上（行为不变），之后端到端、变异守护、门禁在最终代码上整个重跑了一遍。
- 没量的：macOS Agent；上传 / 下载在真实慢链路上超过 60 秒的情形（用白盒替代）；工作池满时的行为只取证、没修。

### 这一批的方法教训

- ★**端到端里「怎么都过不了」的那一项，先读被测系统的日志再改脚本**：60 个并发 SDK 任务 52 个超时，第一反应是把并发数调小绕过去；翻 Relay 日志才看到一行行 `收到 NACK … reason=pool_full，回退 pending`，再对着代码确认补投只在 Agent 重连时发生。压不上去的不是脚本，是被测系统的一个缺陷。
- ★**变异体对原有用例存活，先问是测试没守、还是两处改动重叠**：MCP「不追加 stderr」那个变异体对刚写的用例存活——不是用例没写，是 SDK 的错误里已经带了 stderr 第一行，同一个断言两处都能满足。重叠的修复要有各自分得开的断言（关键信息放到第二行）。
- ★**时钟相关的用例把时钟钉死**：任务 ID 的序号在 Linux 上杀不掉（纳秒戳本来就不重复）——把取时间的函数做成变量、钉成常数，哪个平台都确定地验；真实时钟那条并发用例留着当复现。
- ★**基线没有对应的 API 时，对照脚本标 n/a，不硬凑**：SDK 修前没有公开的 `Download`，端到端对基线跑时那两项如实标成 n/a，修前证据由客户端单测给（写死 `dl-compress` 的三次下载 ID 相同）。
- **平台分支的用例要在那个平台上跑**：变异脚本的「失效」一栏要当红看——三个变异体因为改完留下没用的 import / 引用了不存在的变量而编译不过，换成能编译的写法才算数；只在 Linux 上跑的用例在 Windows 上是 SKIP，变异体当然「存活」。
- **白盒替代慢链路**：没法在测试里等 60 秒，就把客户端的 Timeout 调小、让假 Relay 等得比它久——测的是「这条路走不走那个带总超时的客户端」，不是 60 秒这个数。
- ★**门禁脚本的退出码必须反映结果**：自己的一条龙门禁只把各步的退出码打印出来、自己永远退出 0——第一遍最终轮 lint 报着 6 条，它照样收尾于「gates exit=0」，是逐行读输出才发现的。改成任一步不过就非零退出，并拿修前那份导出做了红绿对照（旧脚本退出 0、新脚本退出 1）。这和本仓 `check-docs.sh` 在 2026-11-18 修掉的 `set -e` 静默死是同一类病：看门禁要把每一步的结果读到，别只认最后一行的退出码。

## [未发布] — 2026-12-22 其余命令的旧参数解析：exec 崩溃 / 死锁、power --delay 被忽略、参数写错不报错；deploy batch 从未接通（测试 844 → 869）

第四轮第五批，接 #22。前四批把 CLI 里最危险的几组命令（运维命令、net / find / config、分片传输）的参数解析换成了严格解析；这一批把**剩下的全部换完**：还在用 `extractArg` / `posArg` / `fmt.Sscanf` / 标准库 `flag` 的命令（exec、power、monitor、sysinfo、update、diagnose / compare / group、inventory / health-check / history、tag、rescue、deploy、workflow alert、file 的参数入口）统一走 `parseArgs`——flag 写错报错、数值写错报错、flag 的值不算位置参数、写在子命令后面的 `--relay / --token / --cacert / --insecure` 照常生效。其中三条是崩溃或「反向执行」：`exec --parallel -1` 是 panic、`--parallel 0` 是死锁；`power shutdown --delay 60` 的空格写法被整个忽略——本机抓包请求体里 `delay=0`，「延迟 60 秒关机」成了立刻关机。

这一批还顺着真机端到端查出并处理了四件不属于参数解析的事：`deploy batch` 在帮助和 README 里写着、却从来没有接进命令分发；只写 `target_tag` 的 playbook 校验放行、到第一步才失败；`update rollback` 什么都没回滚却显示成功；rescue 的两段脚本与本机 CLI 不管远端成没成功都退出码 0。做法与前几批相同：每条先用测试复现（红）再修（绿），真实执行的脚本在本机真的跑一遍。

### 修复

- **`exec --parallel -1` 崩溃、`--parallel 0` 挂死**。修前 `-1` 直接 `panic: makechan: size out of range`，`0` 是所有 goroutine 卡在容量为 0 的信号量上、命令永远不返回；`--parallel abc` / `--timeout abc` 悄悄用默认值。现在是 1 ~ 1000 / 1 ~ 86400 的整数，写错报错（退出码 1）、一个任务都不下发。
- **`power --delay 60` 被忽略 → 立刻关机**。修前只认 `--delay=60` 一种写法，`--delay 60` 被整个跳过，请求体里 `delay=0`；等号写法下写错的值也不拦（`--delay=abc` 当成 0，负数与超过一天的值原样下发）。现在空格与等号两种写法都认，范围 0 ~ 86400；`--force` / `--yes` / `-y` 是布尔 flag（写了别的值报错）；多出来的位置参数报错。二次确认的提示里回显解析出来的延迟，真机端到端靠这一句确认 `--delay 60` 真的被读到了。
- **`exec -c` 只会发 powershell 任务**。Linux / macOS 的 Agent 没有 PowerShell 执行器，`reins exec -a <linux-agent> -c "df -h"` 一律被拒。现在按每个目标 Agent 的平台选任务类型（Windows 与平台未知的 → powershell，其余 → sh 脚本）；`-s` 在这个命令里是脚本路径（不是全局 `--relay` 的简写——严格解析把它声明成本地 flag，`--relay` 照常生效）；有 Agent 失败时退出码 2（修前全部失败也是 0）。
- **`exec -s <脚本>.sh` 从来没有成功过**。`.sh` 的脚本语言标的是 `bash`，Agent 的脚本执行器只认 `ps1 / bat / sh`——真实 Linux Agent 上实测：「不支持的 lang: bash」（单元测试用假 Relay 看不出来，是 Linux 端到端首轮红的）。现在按扩展名定：`.sh` → sh、`.bat / .cmd` → bat、其余 ps1。
- **`file upload / download` 的分片参数与连接参数**。`--concurrency abc`、`--chunk-size 0`、`--chunk-retry 0` 悄悄用默认值；写在子命令后面的 `--relay / --token` 被丢掉（于是连到默认地址、不带凭据）；多出来的位置参数和不认识的 flag 被忽略。现在全部报错；分片参数范围在解析这一步就校验。
- **`alert add --gt "90); calc;"` 是一段 PowerShell 注入**。阈值原样拼进巡检命令并「告警规则已创建」；`--gt` 与 `--lt` 同时给时 `--lt` 被悄悄丢掉；`--op` 写错了按 gt。现在阈值必须是数字，两个比较方向二选一，`--op` 只认 gt / lt / ge / le。
- **`history -n abc` 悄悄用 100、`-n 0` / `-1` 原样拼进查询**（本机实测 `/api/tasks?limit=-1`）。现在 1 ~ 1000。
- **不认识的参数在 15 个命令上被悄悄忽略**（sysinfo、update push / rollback、diagnose、compare、history、inventory、rescue × 4、deploy run、health-check、group run、tag）：`--force` 拼成 `--forc` 也照常执行。现在一律 `未知参数: X`。
- **`net ping / dns / trace [::1]` 找不到主机**。方括号是 `host:port` 里隔开端点用的写法，`ping` / `tracert` / `Resolve-DnsName` / `dig` 都不认，修前原样下发；现在去掉方括号，方括号里不是 IP 的在本地拒掉。
- **`deploy init node extra` 多出来的名称被悄悄丢掉、文件照样生成**（修前用标准库 `flag` 包，靠一个手写的 `reorderInitArgs` 把 flag 挪到名称前面才认「flag 写在后面」；名称后面多出来的位置参数没人管）。现在统一走 `parseArgsSpec`、重排函数删掉：flag 写在名称前后都行、生成的模板跟着 `--template` 走，名称恰好一个。
- **`deploy run / validate` 的参数**：`--dry-run` 写在文件前面被当成文件名；`deploy run a.json b.json` 的 `b.json` 被忽略、`a.json` 照常部署。现在恰好一个位置参数，`--dry-run` / `-n` 写在前后都行。
- **`update rollback` 什么都没回滚，却显示成功**。修前打印「⚠️ 手动回滚 Agent」，然后下发一句 `Write-Output 'rollback triggered'`——Agent 上什么都没换。现在如实报「尚未实现」、不发任务（Agent 只会在自更新后 60 秒健康检查失败时自己回滚；要手动回滚用 `update push --version <旧版本> --force`，主从部署里用 `rescue rollback`；`DEPLOYMENT.md`「回滚」一节里原来推荐的正是 `reins update rollback -a <agent>`，一并改掉）。
- **`update push -f` 推错版本**。修前传完文件再去拉版本列表、取第一项（列表最新在前——别的版本刚传过就推了别的版本；列表拉失败也不报错）。现在版本号取上传响应里的那个（没给 `--version` 时是 Relay 自动生成的）。
- **rescue：远端失败了，脚本与 CLI 都说成功**。`rescue restart` 的脚本只要最后一句执行了就是退出码 0，服务起不来也一样；`rescue rollback` 改名带 `-ErrorAction SilentlyContinue`，失败了照样往下走并打印「回滚完成」；CLI 这边 `runRescuePS` 等到结果就返回 nil。现在两段脚本都核对服务状态（`RESTART_FAILED` / `ROLLBACK_FAILED` + 非零退出；文件换了但服务没起来时如实说「文件已替换」），CLI 远端失败退出码 2、等不到结果退出码 3；多出来的位置参数与不认识的 flag 报错。
- **通用的 sh 命令只认 linux 前缀**（结束进程、建目录、tail、改配置、脚本语言推断）：macOS 的 Agent 被发 powershell 任务、被拒。现在凡是 PowerShell 执行器没注册的已知平台都走 sh。用到 `/proc` / systemd 的命令（系统体检、服务管理、进程守护、诊断、对比）只认 Linux，macOS 维持原行为（未验证）。
- **`inventory --format xml` 悄悄按 json 输出**；**`health-check --schedule` 在 Linux Agent 上也建 PowerShell 巡检规则**（Linux 的 Agent 没有 PowerShell 执行器，规则建了也跑不了），创建失败时退出码仍是 0；**`compare` 采集失败只说一句「采集失败」**，不说哪个 Agent、为什么。现在分别是：报错；只在 Windows 的 Agent 上建、失败退出码 2；说出是哪几个 Agent、原因是什么。
- **`tag list --tag k=v`**（文件头注释里写的过滤写法）修前碰巧能用：`--tag` 被当成不认识的参数忽略、它的值落成裸的位置参数。换成严格解析后这条写法会断，所以把 `--tag` 正式声明成过滤 flag；裸的 `k=v` 位置参数照旧认，不带 `=` 的位置参数报错。
- **`deploy batch` 在帮助和 README 里写着「多 Agent 并行部署」，却从来没有接进 `cmdDeploy`**——敲下去是「未知 deploy 子命令: batch」。仓里那个 `cmdDeployBatch` 是个半成品（不看步骤的 action、把每一步都当 PowerShell 命令发、永远返回成功），已删除。现在这个子命令如实报「尚未实现」，帮助与 README 改成实际可用的做法（对每个 Agent 各跑一次 `deploy run`，或 `exec --tag`）。
- **只写 `target_tag` 的 playbook 校验放行**：`deploy validate` 打印「校验通过」，`deploy run` 要到第一步才失败（exec 步骤报「target_tag 批量部署暂不支持 exec 步骤」，upload 步骤报 `-a <agent_id> 必填`）。按标签批量部署并没有实现——现在校验这一步就拦下并说明。
- **Relay 回 403 时退出码是 1，不是 help 里写的「5=策略拦截」**。`apiGet` / `apiPost` 对所有 4xx 都回普通 error，退出码 5 只有文件传输被 Agent 拒绝时才会出现。现在命令策略、电源操作的标签白名单、角色 / 租户边界的 403 都是退出码 5；文案不变，其余状态码不变。

### 变更（升级须知）

- **参数写错从「悄悄按默认值 / 忽略」变成报错**（退出码 1）。脚本里如果有拼错的 flag、多出来的位置参数，此前能跑通，现在会停——这是有意的。
- 退出码的变化：`exec` 有 Agent 失败 → 2；`rescue restart / rollback` 远端失败 → 2、等不到结果 → 3；Relay 回 403 → 5（原 1）；`update rollback` → 1（原 0）。`deploy batch` 修前修后都是退出码 1，只是从「未知子命令」变成「尚未实现」与替代做法。
- `exec -c` 在 Linux / macOS 的 Agent 上现在会真的执行（修前被拒）——命令要是按 PowerShell 语法写的，在这些 Agent 上会按 sh 执行并报错。
- `--force`、`--yes`、`-y`、`--dry-run` 这类布尔 flag 写了 `=true` / `=false` 也认，写别的值报错。
- 只写 `target_tag` 的 playbook 现在校验不过；`deploy batch` 报「尚未实现」。
- `deploy batch` 从帮助与 README 里拿掉；README「自动化编排」从 6 条改成 5 条。

### 发现但没动（留所有者 / 下一批）

- **按标签批量部署**（`deploy batch`、playbook 的 `target_tag`）要不要做：要做的话得按 `deploy run` 的步骤语义（upload / exec / script / retry / 规则 ack）对每个 Agent 各跑一遍，是个功能，不是补丁。
- **`update rollback` 没有可用的实现路径**：Agent 只在自更新后 60 秒健康检查失败时自动回滚，没有「回滚」任务类型；手动回滚现在是 `update push --version <旧版本> --force`。要不要加回滚任务类型，留所有者。
- **`diagnose` 与一次性的 `health-check` 在 Agent 有告警 / 诊断失败时退出码仍是 0**（诊断是报告不是检查；定时巡检的 `health-check --schedule` 创建失败已是 2）。要不要让 `health-check` 按健康状况给退出码，是语义决定。
- **`health-check --schedule` 的巡检脚本是 PowerShell，Linux 的 Agent 上没有对应物**（现在如实跳过）。
- **`task run` / `task batch` 仍用标准库 `flag`**（自己的约定：`-tag`、`-t`、`-c`）：写错会报错，只是与其它命令的写法不一致；`task batch -tag` 与 `exec --tag` 是两种拼法。
- **rescue 两段脚本只在「服务不存在」的真机上跑过真的 `sc.exe`**：服务存在时的停 / 起 / 换文件只用桩验证（本机没有 `reins-slave` 服务，端到端里先确认没有才跑）。
- **macOS Agent 没有实测**（没有机器）：通用 sh 命令放宽到了 macOS，Linux 专属命令维持原行为。
- 上一节列的其余各项不变：分片下载的大小以 CLI 探测为准（同一台机器上多个 Agent 的 workspace 探测会撞）、`allow_all_roots` 的文档与实际行为、控制台 CSP / 多语言、Agent 子进程 `CREATE_NO_WINDOW`。

### 验证

- 单元 / 集成（新增 30 个测试函数、删掉 5 个——测的是这一批删掉的辅助函数 `extractArg` / `extractTwoPos` / `stripValueFlags` / `flagVal` / `applyChunkFlags`，净增 25，全在 cmd/reins；两个无标签的测试文件里共 28 个顶层测试：26 个在修前的代码〔5f2e111〕上是红的，另两个是覆盖用例（`TestTagArgsSeparateFlagsFromKeys`、`TestSysinfoDispatch`，修前就是绿的）；真实执行的 `TestRescueScriptsRealExecution` 在修前的代码上编译不过，它的两条对照就是修前的表现）：
  - 假 Relay 记录每个下发的任务与请求体：`TestExecRejectsBadParallelAndTimeout`（panic 与挂死都包在 8 秒超时里）、`TestExecMatchesTheAgentDialectAndKeepsLocalSFlag`、`TestExecReturnsFailureWhenAgentsFail`、`TestPowerHonoursDelayAndValidatesIt`（请求体里的 delay / force）、`TestMonitorValidatesIntervalAndDuration`、`TestFileCommandsValidateChunkFlags` / `ApplyTrailingConnectionFlags` / `RejectUnknownFlagsAndExtraPositionals`、`TestAlertAddValidatesThreshold`（注入串进不了命令）、`TestLegacyCommandsRejectUnknownFlags`（15 个命令）、`TestHistoryLimitIsStrict`、`TestTagArgsSeparateFlagsFromKeys`、`TestDeployInitParsesFlagsOnEitherSideOfTheName`、`TestUpdateRollbackIsHonest`、`TestUpdatePushUsesTheUploadedVersion`、`TestBoolFlagsAreStrict`、`TestInventoryFormatIsValidated`、`TestHealthCheckScheduleSkipsNonWindowsAndReportsFailures`、`TestCompareReportsWhyCollectionFailed`、`TestDeployBatchIsHonest`、`TestDeployTagOnlyPlaybookIsRejectedUpfront`、`TestDeployRunValidateParseArgs`、`TestRescueRejectsExtraPositionals`、`TestRescueReportsRemoteFailure`、`TestRelayForbiddenIsPolicyBlocked`、`TestGenericShCommandsTreatEveryNonWindowsAgentAsSh`、`TestSysinfoDispatch`（钉住「Linux 专属命令没有跟着放宽」）、`TestNetHostCommandsAcceptBracketedIPv6`、`TestFileArgsPositions`。
  - 真实执行（Windows PowerShell 5.1，`-EncodedCommand`，与 Agent 同一种调用方式；`sc.exe` / `Start-Sleep` 换成桩，不碰任何服务）：`TestRescueScriptsRealExecution`（7 项）——重启成功 / 起不来 → `RESTART_FAILED`、回滚成功（临时目录里的假 exe 与 `.bak` 真的换了位置）/ 没有 `.bak` 文件不动 / 文件换了但服务没起来 → 如实说明；**两条对照用修前的脚本原文**（只换服务名与安装目录）：同样的桩下起不来也是退出码 0、照样打印「回滚完成」。
  - 变异守护：把这一批的 29 处写法逐个改回「想当然的写法」，每一处都有用例变红。变异抽检先逮到一个盲区——我原先把「平台判断」一刀切成「非 Windows 都走 sh」，对应用例只测了体检命令、没测通用命令；查下去才分清两类命令（见上），补了用例、两个方向各一个变异体。末遍另有 2 个变异体落不上（一个指向这一批已经删掉的 `cmdDeployBatch`，一个的锚点在代码改成 `switch` 时变了形状）——落不上的不算被杀；换到现存的写法上之后，其中一个对原有的用例是存活的（实测）：`file` 多出来的位置参数「要点名是哪一个」只有端到端在查，单元测试只查报错里有没有「位置参数」。给 `TestFileArgsPositions` 补了两条断言（多出来的要点名、少一个要说清需要哪两个）之后 29 个全部被杀。
- 端到端（真实 Relay + 真实 Agent + 真实 CLI，只打回环；部署目录与脚本路径带单引号 / 方括号 / 中文）：
  - Windows Agent：55 项全过——`exec -c` 成功 / 远端退出码 3 → 2、`--parallel -1` / `0` 报错且不下发、`-s` 脚本 + 尾随 `--relay / --token`、`power --delay 60` 在二次确认的提示里回显「延迟 60s」、`--delay abc` 本地拦下、`--delay 60 --yes` 到了真 Relay 被标签白名单拒绝（退出码 5；Agent 故意不带 `power_allowed` 标签，审计里没有任何电源操作下发记录——本机没有执行任何电源操作）、file 分片参数与尾随连接参数、alert 注入被拦 / 合法写法建成规则并核对命令里的阈值后删掉、history、`net ping [::1]`、`deploy batch` 与只写 `target_tag` 的 playbook 如实报错、`deploy run --dry-run` 写在文件前面、`update rollback` 不发任务、rescue 两段脚本在本机真的执行 `sc.exe`（服务不存在 → `RESTART_FAILED` / `ROLLBACK_FAILED: no backup`，退出码 2；跑之前先确认本机没有 `reins-slave` 服务与安装目录）、Agent 全程只收到 powershell 任务与一次 `exec -s` 的 script 任务、power 任务 0 个。
  - Linux Agent（WSL2 Ubuntu 24.04）：51 项全过——`exec -c` 发的是 script 任务并在远端执行、`exec -s <x>.sh` + 尾随连接参数（修前「不支持的 lang: bash」）、远端失败退出码 2、`net ping [::1]`、`proc kill` / `service list` / `sysinfo` 走 script 任务、Agent 全程 powershell 任务 0 个，以及同一批「参数不对就不下发」的检查。
  - 修前的表现与红证据留在本机（仓库外的 `D:\Temp\reins-r3\`：`b3-red.txt`、`b3-red-all.json`、`b3-mutants.txt`、`tools\e2e-cliargs-wt.mjs`、`tools\e2e-cliargs-linux.sh`、`e2e-cliargs-win-run*.txt`、`e2e-cliargs-linux-run*.txt`）。
- 门禁（数字见 AGENTS「指标」）：测试 844 → 869；Windows 857 PASS + 3 SKIP；Linux 846 PASS + 7 SKIP；golangci-lint 0；`-race` 0 数据竞争；六平台交叉编译；`check-docs.sh` 过。
- 没量的：macOS Agent；`rescue` 在服务真实存在的主从部署上的效果；`deploy run` 的非 dry-run 路径（这一批只动了它的参数解析，执行路径未改、由既有用例守着）。

### 这一批的方法教训

- ★**「参数解析」这个题目会牵出命令本身的问题**：把 15 个命令的参数逐个翻一遍，才看到 `update rollback` 是空操作、`deploy batch` 没接线、rescue 的退出码不看结果、`exec -c` 只会发 powershell——这些都不是解析 bug，但都是在「这条命令到底做了什么」被逐条核对时露出来的。端到端脚本首轮 48 项里 5 项没过，4 项是我预期写错，1 项是 `deploy batch` 真的没接通。
- ★**假 Relay 只看得见「发了什么」，看不见「对面的执行器认不认」**：`exec -s <x>.sh` 把语言标成 `bash`，假 Relay 上的用例一直全绿；真实 Linux Agent 上是「不支持的 lang: bash」。请求体里的枚举值（语言 / 任务类型 / 状态名）要对着执行器的入口校验核一遍（`executors/script.go` 只认 ps1 / bat / sh），不能靠测试自己认定。
- ★**端到端里凡是有破坏性的命令，先让「被测系统拒绝它」**：电源操作给 Agent 故意不带 `power_allowed` 标签——Relay 一律 403，无论 CLI 发出什么本机都不可能真的关机；rescue 脚本会真的执行 `sc.exe`，跑之前先确认本机没有那个服务与安装目录，有就跳过。要验证的量（延迟）改从二次确认的提示里读。
- ★**变异抽检逮到的是「测试没守的那条线」**：把平台判断改回「只认 linux」，对应用例没红——因为我测的是体检命令，而体检命令根本不走这个判断。一个判断被多处调用时，每类调用点至少要有一个用例；改完分清两类命令（通用的 sh、Linux 专属的 `/proc` / systemd）之后，两个方向各一个变异体才算守住。
- ★**变异体「落不上」不是「被杀」**：末遍 29 个里有 2 个锚点找不到（一个指向已删除的 `cmdDeployBatch`，一个的锚点在代码改成 `switch` 时变了形状），脚本如实记成 BROKEN、不计入被杀。换到现存的写法上之后，其中一个对原有的用例是存活的（实测）——「`file` 多出来的位置参数要点名」这一条只有端到端在查。代码改了形状之后变异脚本的锚点要跟着对一遍；「失效」一栏要当红看，别因为「被杀数够多」略过。
- **起名字之前先量它到底做什么**（上一批的教训再犯一次）：`isLinuxAgent` 改名成 `usesShDialect` 时我顺手把语义从「是 Linux」改成「该用 sh」，可它的调用点里有一半是只有 Linux 才有的东西。改名可以，改语义要把每个调用点都看一遍。
- **对照用原文**：rescue 的两条对照用的是修前脚本的原文（只换服务名与安装目录），在同样的桩下退出码 0、打印「回滚完成」——不是凭记忆复述「以前大概是这样」。
- **真机上的 PowerShell 5.1 行为先探一下再写脚本**：`$ErrorActionPreference = 'Stop'` 下原生命令往 stderr 写东西、再 `2>$null` 丢掉，5.1 里不会变成终止性错误（`2>&1` 合流才会）——两段 rescue 脚本靠 `2>$null`，先探针确认过才敢留在 `Stop` 下面。

## [未发布] — 2026-12-22 分片传输：远端操作按平台选方言、路径按字面量；Linux Agent 上 50MB 以上的文件传不了（测试 831 → 844）

第四轮第四批，接 #21。对象是 `file upload / download` 在文件超过 50MB 时在目标机上做的四件事：查已传分片、合并、查大小、查哈希——上一节「发现但没动」里量过，它们全是 powershell 任务，Linux Agent 一律拒收。做法与前几批相同：每条先用测试复现（红）再修（绿），脚本按 Agent 执行器的同一种调用方式真实执行（PowerShell `-EncodedCommand`、`sh <临时文件>`——Linux 门禁上是 dash），最后在真实的 Windows Agent（可执行文件按正式名 `reins-agent.exe` 部署，当前目录不是 workspace）与真实的 Linux Agent（WSL2 Ubuntu 24.04，当前目录同样不是 workspace）上各用 60MB 的文件把分片上传、断点续传、分片下载跑一遍。

### 修复

- **Linux Agent 上分片上传传不了**。查已传分片、合并都是 powershell 任务；合并任务被 Relay 拒收（「agent … 不支持任务类型 powershell」），这个错被当成「可重试」，整文件重试 2 轮——每轮的「查已传分片」同样被拒、于是把整个文件重传一遍——最后退出码 1，分片留在 Agent 上。现在四件远端操作都有 sh 版，按目标 Agent 的平台选方言（macOS 同样走 sh——PowerShell 执行器只在 Windows 的 Agent 上注册；平台查不到时两种都试、两个原因都报）。相对路径时 sh 版在目标机上找 Agent 的 workspace：本任务的 sh 是 Agent 直接起的，沿父进程链看 `/proc/<进程>/exe`（隔着一层包装 shell 也找得到），读它旁边 `config.json` 的 workspace，没有配置就按 exe 目录下的 workspace；都找不到退回当前目录。真实 Linux Agent（Agent 的当前目录不是 workspace）：60MB、6 片，一次成功，远端操作是 2 个 script 任务（列分片 + 合并）、powershell 任务 0 个。
- **Linux Agent 上分片下载与整文件 SHA256 校验从来不会发生**。查大小是 powershell 任务，失败后一声不响退回整文件下载；查哈希同理，失败后「跳过校验」。现在 Linux 上超过 50MB 的下载走分片下载并校验（真实 Linux Agent，60MB：远端操作 2 个 script 任务〔查大小 + 查哈希〕，SHA256 一致）。查不到大小时不再一声不响：说一声为什么没走分片，再按整文件下载、由 Agent 给出真实结果——查不到不等于不存在（相对路径靠目标机上的 workspace 探测，探不到时也算没查到）。
- **路径原样拼进单引号；`Test-Path` 用的是位置参数**。合并脚本里 `$base = '<路径>'`，远端路径带单引号即整段语法错；`Test-Path $part`（位置参数 = `-Path`，认通配符）——本机实测对照：带方括号的目录里**真实存在**的文件，位置参数的 `Test-Path` 返回 False，`-LiteralPath` 才是 True（Windows PowerShell 5.1 与 7.6.11 都如此），所以这种目录下的分片全被判成不存在、合并报 `MERGE_FAIL parts=0/N`。现在路径一律 `psQuote` / `shQuote`，存在性与取属性一律 `-LiteralPath`，列目录是 `Get-ChildItem -LiteralPath <目录> -Filter <基名.ftpart*>`，清理分片用 `Remove-Item -LiteralPath`（修前 `-Path`，路径带方括号时分片删不掉）。
- **查大小 / 查哈希对绝对路径也 `Join-Path $ws`**（2026-09-16 那次只修了列分片与合并）：`Join-Path $ws 'C:\…'` 在 PowerShell 5.1 拼出「目录\C:\…」，绝对路径的大文件永远查不到 → 永远整文件下载、不校验。现在绝对路径就是它自己；合并脚本也改成「目录与文件名各一个字面量、只经 `Join-Path $partsDir` 拼」。
- **合并失败的原因被吞，还被当成可重试**。合并任务失败时只报「合并完成但未获取到 SHA256, raw result: {…}」——不看任务成败、不带 stdout / stderr 里的原因；失败（分片不全、Relay 拒收）一律当成可重试、整文件重传。现在分三类：远端脚本自己报的 `MERGE_FAIL <原因>`（分片不全报 `parts=2/6`、一片都没有报找过的目录、写不了 / 算不了哈希报异常原文）与 Relay 拒收任务是**结构性失败**，不重试、当场带原因退出；网络 / 超时才重试（分片还在目标机上，重试那一轮断点续传）。
- **合并到一半失败会在目标位置留下半个文件**。修前直接往目标文件写；现在先写 `<目标>.merging`、写完再改名顶替，失败时删掉临时文件、已有的分片不动。
- **平台查不到（Agent 不在线）时分片上传照传不误**：6 片全传上去、在合并那一步才失败。现在一开始就报错，一个字节都不传。
- **哈希 / 大小的解析放得太宽**。合并输出里 `MERGE_OK ` 后面的任意文本、查哈希输出里任何 64 个字符的行都当成 SHA256（算出「校验不一致」，或把垃圾当远端哈希报给用户）；查大小只认大于 0 的数。现在只认单独一行的 `MERGE_OK <64 位小写十六进制>` 与同形式的哈希行；0 字节也是合法大小；是个目录时明说。
- **查已传分片失败不出声**：现在打印原因，这一轮全量上传（Linux Agent 上修前每一轮重试都是这样，却看不出来）。
- 顺带：PowerShell 侧 workspace 探测的进程名加上 `agent`（开发构建的默认名）；sh 版算 SHA256 时有哪个工具用哪个（`sha256sum` / `shasum` / `openssl`——macOS 默认只有 `shasum`），一个都没有时合并报 `MERGE_FAIL no sha256 tool …`、不动分片。

### 变更（升级须知）

- 分片上传在合并这一步失败时：Relay 拒收或远端报 `MERGE_FAIL` 不再整文件重试（修前重试 2 轮、每轮重传一遍），直接失败并带原因。
- Linux / macOS Agent 上超过 50MB 的 `file download` 现在走分片下载 + 整文件 SHA256 校验（修前是整文件下载、不校验）；目标机上没有 `sha256sum` / `shasum` / `openssl` 时查哈希失败 → 提示「下载完成后不做整文件校验」，分片下载照做。
- 平台查不到时分片上传直接报错（修前会传完再失败）。
- 查大小 / 查哈希 / 列分片 / 合并的任务失败或超时现在如实报告（退出码 2 / 3），不再是「无法解析文件大小」。
- macOS 没有实测（没有机器）：方言选择与 sh 脚本走的是 Linux 的同一套代码，`shasum` 分支在 Git Bash 与 WSL 上真跑过。

### 发现但没动（留所有者 / 下一批）

- **分片下载的大小以 CLI 探测到的为准**：相对路径时 CLI 在目标机上探测 workspace 来查大小，分片下载却由 Agent 按它自己的 workspace 取。sh 版沿父进程链找，先找到的就是执行这次任务的 Agent，不会认错；PowerShell 版按进程名列出所有 Agent 的 workspace，同一台机器上跑着多个 Agent、各自的 workspace 里恰好有同名文件时可能认错——探到的比真实的大，最后一片大小不符、下载失败；探到的小，下载到的是被截短的真实文件，靠整文件 SHA256 校验拦住（目标机上算不了哈希时拦不住）。要根治得让 Agent 在传输协议里报告文件大小，是协议改动，没做。
- 上传到 workspace 里不存在的子目录（`reins file upload … a/b/c.bin`）不会自动建目录（Agent 的上传执行器不建父目录）——沿用原样。
- 其余命令的旧参数解析（exec / deploy / diagnose / multi_agent / rescue / update / power / monitor / file / sysinfo / workflow）与 `deploy_init` / `rescue` 里剩下的几处 PowerShell 路径——下一批。

### 验证

- 单元 / 集成（新 13 测，全在 cmd/reins）：
  - 假 Relay（记录每个下发的任务）：`TestRemoteFileProbesMatchTheAgentDialect`（Linux / macOS → script、Windows → powershell）、`TestChunkRemoteCommandsTreatPathsAsLiterals`、`TestRemoteFileProbesParseStrictly`、`TestRelayRejectionIsNotRetried`、`TestChunkedUploadStopsWhenPlatformUnknown`——这 5 个在未修代码上红；`TestMergeFailureClassifiesHonestly`（三类失败各自的措辞与「可不可重试」）、`TestExtractSHAFromOutputIsStrict`、`TestParseRemoteProbeOutput`。
  - 真实执行（PowerShell 5.1，`-EncodedCommand` + stdout / stderr 分开收）：`TestChunkMergePSRealExecution`（5 项）、`TestChunkListStatShaPSRealExecution`（5 项，含对照：位置参数的 `Test-Path` 对带方括号目录里真实存在的文件返回 False）。
  - 真实执行（sh，`sh <临时文件>`；Windows 门禁上是 Git Bash，Linux 门禁上是 dash）：`TestChunkMergeShRealExecution`（5 项）、`TestChunkListStatShaShRealExecution`（4 项）、`TestChunkShaToolFallbacksShRealExecution`（sha256sum / shasum / openssl 三种工具各真跑一遍 + 一个都没有时的失败）、`TestChunkWorkspaceProbeShFollowsParentChain`（仅 Linux：用例进程充当「Agent」，在测试程序旁边放 config.json；直接子进程 / 隔着一层包装 shell / 探测目标文件本身 / 都不含时退回当前目录）。
  - 变异守护：把脚本逐个改回「想当然的写法」8 种（绝对路径的分片目录取当前目录、列目录不加 `-LiteralPath`、`Test-Path` 用位置参数、sh 的通配符也加进引号、sh 的绝对路径也在 `$ws` 里找、去掉 `.part` 兜底、清理用 `-Path`、父进程链只看一层），真实执行用例 8/8 全红（最后一种只在 Linux 上跑，拿到 WSL 里杀）。
  - 旧用例 `TestBuildMergeCommandAbsPSExecution` 并入 `TestChunkMergePSRealExecution`（改用与 Agent 同一种调用方式）。
- 端到端（真实 Relay + 真实 Agent + 真实 CLI，只打回环；部署目录、Agent 的当前目录、绝对路径的目标目录都带单引号 / 方括号 / 空格 / 中文）：
  - Windows Agent（`reins-agent.exe`，当前目录不是 workspace）15 项全过：相对路径 / 绝对路径的分片上传（SHA256 一致、分片与 `.merging` 清干净、没有整文件重试）、目标机已有 5/6 片时跳过 5 片、相对路径 / 绝对路径的分片下载（SHA256 一致、本地分片清干净）、不存在的文件如实失败、小文件不受影响、Agent 收到的远端操作任务 powershell 12 个 / script 0 个。
  - Linux Agent（WSL2 Ubuntu 24.04，脚本经 dash，当前目录不是 workspace）18 项全过：同样的清单 +「每次上传的远端操作 script=2、powershell=0」「整文件传上去的大文件（旁边没有分片）也能分片下载」「全程 14 个任务全是 script」。
  - 修前的表现留了证据（同机同文件，本地 `D:\Temp\reins-r3\repro-chunk.txt`）：3 轮各重传 57MB、分片留在 Agent 上、下载报「文件不存在」。红证据、端到端脚本与结果留在本地（仓库外的 `D:\Temp\reins-r3\`：`b2-red.txt`、`tools\e2e-chunked-wt.mjs`、`tools\e2e-chunk-linux.sh`、`e2e-chunk-win-run*.txt`、`e2e-chunk-linux-run*.txt`）。
- 门禁（数字见 AGENTS「指标」）：测试 831 → 844；Windows 832 PASS + 3 SKIP，Linux 822 PASS + 7 SKIP；golangci-lint 0；`-race` 0 数据竞争；六平台交叉编译；`check-docs.sh` 过。
- 没量的：macOS Agent；busybox（Alpine）上的 sh 版（`sed` / `cut` / `wc` / `mv` 都是 busybox 有的，`ps -o ppid=` 那个分支只在没有 `/proc` 的环境才走）；同一台机器上多个 Agent 共用相对路径名的情形。

### 这一批的方法教训

- ★**读代码逮到三处、真实执行又逮到两处**：第一版写完先通读，逮到合并脚本把绝对路径的 `$dst` 拼成了相对当前目录的路径、sh 列分片把通配符一起加了引号（永远列不出分片）、sh 的绝对路径在空的 `$ws` 里找；真实执行测试又逮到两处测试自己的错（Linux 上把 Windows 的反斜杠路径喂给了 sh、探测落空那条的比较对象写错）。新写的远端脚本在跑之前，先对着「绝对路径 / 相对路径 × 两种方言」把四个出口（第一个分片、目标文件、目录、清理）各走一遍。
- ★**变异守护才说得清「这些用例守的是什么」**：真实执行用例全绿只说明「这一版能跑」；把八处写法逐个改回去、每一处都有用例变红，才知道哪条断言在守哪一行。只在 Linux 上跑的用例，它的变异体要拿到 WSL 里再杀一次（在 Windows 上是「存活」的假象）。
- ★**写脚本之前先问「目标机一定有这个命令吗」**：`sha256sum` 在 Linux 上是标配、macOS 上默认没有（只有 `shasum`）——第一版 sh 合并脚本在 macOS 上会直接 `MERGE_FAIL sha256sum not available`。回退链（sha256sum → shasum → openssl）的每一支都放进真实执行用例里跑。
- **端到端要让探测「只能靠对的路」**：Agent 的当前目录故意不是 workspace——探测要是没找到 Agent、退回当前目录，用例就会红；Agent 的可执行文件按正式名部署，PowerShell 侧按进程名的探测才真的被走到。
- **端到端里的路径要落在被测系统的约束之内**：Agent 的文件路径策略默认只允许 workspace 与 exe 目录（`allow_all_roots` 的口径见上一节），绝对路径的用例要把目标目录放在 exe 目录之下。

## [未发布] — 2026-12-22 net / find / config：目标校验、路径按字面量、双方言；PowerShell 路径带方括号时「不存在」被吞（测试 815 → 831）

第四轮第三批，接 #18 / #19 / #20。对象是 CLI 里最后三组还把用户输入原样拼进远端命令的命令：`net`（主机 / 端口 / 状态）、`find`（目录 / 路径 / 模式）、`config get / backup / diff`（路径）。做法与前几批相同：每条先用测试复现（红）再修（绿），脚本按 Agent 执行器的同一种调用方式真实执行（PowerShell `-EncodedCommand`、`sh <临时文件>`——Linux 门禁上是 dash），最后在真实的 Windows Agent 与真实的 Linux Agent（WSL2 Ubuntu 24.04，systemd）上各跑一遍端到端。做的过程中量出一个 Windows PowerShell 自身的行为（「不存在」不报错），已经上线的 `config backup` 也中招，一并修在本节。

### 修复

- **`net` 的主机名 / 端口 / 状态原样拼进远端命令**。`reins net check -a <agent> "it's:80"` 带单引号即注入（PowerShell 侧是 `$c.Connect('it's:80',…)`，sh 侧是 `bash -c 'echo > /dev/tcp/it's:80'`）；端口不是数字、超出 65535、主机以 `-` 开头（被 ping / tracert 当成选项）照传；`--state` 写错只会得到一句远端报错。现在下发前校验：主机名 / IP 只认 ASCII 字母、数字和 `. - _ [ ] % :`，不以 `-` 开头；端口是 1 ~ 65535 的十进制整数；`--state` 只认 `listen / established / timewait / closewait / synsent`（不分大小写），并给出全部可选项。
- **`net check` 的 IPv6**。修前 `strings.Split(target, ":")` 只认恰好两段，`[::1]:8080` 一律被拒。现在 `[地址]:端口` 合法，不带括号的 IPv6 提示怎么写。通起来还差两处（都是真实执行测试逮到的）：Windows 侧 `$c.Connect('::1', 端口)` 把地址当主机名去解析、必然报错——`TcpClient` 的构造函数决定地址族（本机实测：无参构造只走 IPv4、`InterNetworkV6` 只走 IPv6，`DualMode` 都是 False），现在 IP 字面量按自己的地址族建套接字，主机名两种地址族各试一次（修前只解析得到 IPv6 地址的主机名一律报 CLOSED）；Linux 侧 `/dev/tcp/[::1]/端口` 在 Ubuntu 24.04 的 bash 5.2 上报「Name or service not known / Invalid argument」，`/dev/tcp/::1/端口` 才通（Git Bash 里两种写法都通，所以在 Windows 上看不出问题）。
- **Linux `net check` 的输出里混着 bash 自己的报错**（`2>&1`：`bash: connect: Connection refused`，随系统语言变）。现在只有一行结论，按退出码区分：`OPEN` / `CLOSED (连接被拒绝)` / `FILTERED (3 秒内没有响应)`；Agent 上没有 bash 或 `timeout` 时报原因。
- **`find` / `config get` / `config backup` / `config diff` 的路径原样拼进单引号**。路径里带单引号命令就坏（`cat '/etc/it's.ini'`、`Get-Content 'C:\it's\app.ini'`）；PowerShell 侧用的是 `-Path`——路径里的方括号被当通配符，本机实测 `find name --dir "C:\it's [x]"` 找不到这个目录。现在 PowerShell 用 `-LiteralPath` + 单引号写两个，sh 用单引号字面量 + `--`；`config backup` 与 `config set` 改之前的那次备份是同一段脚本。
- **要查的东西不存在，不再是「成功 + 空输出」**。`find name / grep / du` 的目录不存在（PowerShell 侧 `-ErrorAction SilentlyContinue`、Linux 侧 `2>/dev/null`）、`find stat` 的文件不存在、`config diff` 在 Linux 上是 `diff …; true`（文件不存在也退出 0）——现在都是任务失败（退出码 2）并点名对象；目录传的是文件时说明「不是目录」。没有匹配时明说「没有」（`find name` / `find grep` / `net dns` / `net ports` / `config diff` 内容相同）。
- **`find grep` 的模式不合法时报错**。PowerShell 侧先用 .NET 自己的 `Regex` 类验一遍（旧写法里 `Select-String` 的报错被 `SilentlyContinue` 压掉）；sh 侧拿 grep 对空输入跑一遍——合法的模式什么都不打印，不合法的会把原因打到 stderr（GNU grep 退出码 2、busybox 是 1，所以按「有没有报错文字」判断而不是只看退出码）。
- **Windows PowerShell 5.1：路径里有方括号时，`Get-Item` / `Resolve-Path` / `Get-FileHash` / `Copy-Item` 对不存在的目标不报错**——退出码 0、`$?` 为真、`$Error` 里没有记录、返回 null；路径不带方括号时它们照常报错。同一张表里照常报错的：`Get-Content` / `Get-ChildItem` / `Select-String` / `Get-Acl` / `Move-Item` / `[IO.File]::ReadAllBytes`；判断正确的是 `Test-Path -LiteralPath` 与 `[IO.File]::Exists`（本机 Windows 11 26300 实测，Windows PowerShell 5.1.26100，24 种组合，见 `cmd/reins/bracket_paths_windows_test.go`；同一组在 PowerShell 7.6.11 上四个 cmdlet 都照常报错——是 5.1 的问题，Agent 的 PowerShell 执行器调的正是 5.1）。这条是 `find stat` 的真实执行测试逮到的：第一版用 `$ErrorActionPreference = 'Stop'` + `Get-Item`，对带方括号的缺失路径照样退出 0。**已经上线的 `config backup` 也中招**（#18 起）：`Copy-Item` 不报错，脚本接着打印「backed-up」，CLI 显示「✅ 已备份」而什么都没备份。现在这几处的存在性只用 `Test-Path -LiteralPath` 显式判断：`find stat`、`find name / grep / du` 的目录、`config backup`、`sync pull` 的列目录。
- **`find name` / `find grep` 的输出被表格截断**。PowerShell 的 `Format-Table` 按控制台宽度截，路径超出一行就成「…」（而路径正是这条命令要给的东西）。现在每行是「大小  修改时间  路径」/「文件:行号: 内容」，两种方言同一种格式；两侧统一最多 200 行（Linux 侧此前是 50）。
- **`find du` 的脚本语法**：`@{Name='%s'; …}` 里路径带单引号是整段语法错；路径带花括号时后面的 `-f` 格式串抛异常。现在路径只当参数。
- **`find --ext log` 成了 `*log`**（会匹配 `xlog`）。现在 `.log` 与 `log` 都成 `*.log`，`*` 表示不限。
- **`config diff` 在 PowerShell 侧缺 `-ErrorAction`**:两个文件相同时输出一段空——现在明说「内容相同」。
- **#20 的一条测试前提不稳**：`TestWatchRulePSRealExecution` 假设 `w32time` 在运行；它是触发启动的服务，闲一会儿自己停，本机 12-22 上就是 Stopped，测试随机红。改成从几个不会自己停的服务里挑一个此刻在运行的。

### 变更（升级须知）

- `net` / `find` / `config get / backup / diff` 的远端任务失败：退出码 1 → 2（与 #20 的运维命令一致）；参数不对仍是 1。
- 这几条命令现在按目标 Agent 的平台选方言；平台查不到（Agent 不在线）时两种方言都试、两个原因都报（修前 `net` / `find` / `config` 在平台查不到时只发 PowerShell）。
- `net ports --state` 不再接受任意字符串；`net check` 的 target 不再接受多于一个冒号的裸 IPv6（要写 `[地址]:端口`）。
- `find name` / `find grep` 的输出格式变了（不再是表格）；依赖旧表格输出的脚本要跟着改。
- `config backup` 对不存在的文件不再「成功」；Linux `net check` 的输出从 `OPEN` / `CLOSED/FILTERED`（外加 bash 的报错行）变成一行 `OPEN` / `CLOSED (连接被拒绝)` / `FILTERED (3 秒内没有响应)`。

### 发现但没动（留所有者 / 下一批）

- **分片传输（`file upload / download` 超过 50MB）在 Linux Agent 上传不了**：查已传分片、合并、查大小、查哈希全是 powershell 任务。对真实 Linux Agent 实测：60MB 的文件 6 个分片全传上去了，合并任务被 Relay 拒掉（「agent … 不支持任务类型 powershell」）——这个错被当成「可重试」，整文件重试 2 轮，每轮因为「查已传分片」同样被拒而把 57MB 重传一遍，最后退出码 1，分片留在 Agent 上（随后的 `file download` 报「文件不存在」是对的，文件根本没合并出来）。下载方向则是查大小失败后悄悄退回整文件下载，分片下载与 SHA256 校验在 Linux Agent 上从来不会发生。另外 `remoteFileSize` / `remoteFileSHA256` 用的是 `Test-Path $f`（位置参数 = `-Path`，认通配符）——本机实测路径带方括号的**真实存在**的文件也会输出 `NOTFOUND`（5.1 与 7.6.11 都如此）；路径也是 `'%s'` 直拼。下一批做。
- 平台查不到（Agent 不在线）时 CLI 仍两种方言都发、各等一轮超时（`net check` 约 40 秒才报错）——#20 留下的旧行为，没改。
- `net dns` 的 PowerShell 侧输出所有记录类型（含 CNAME / AAAA），Linux 侧 `dig +short … A` 只有 A 记录——沿用原样。
- 主机名只认 ASCII；国际化域名要先转 Punycode。
- 其余命令的旧参数解析（exec / deploy / diagnose / multi_agent / rescue / update / power / monitor / file / sysinfo / workflow）与 `deploy_init` / `rescue` 里剩下的几处 PowerShell 路径——下一批。

### 验证

- 单元 / 集成（新 16 测，全在 cmd/reins）：
  - 假 Relay（记录每个下发的任务）：`TestNetValidatesTargetsBeforeDispatching`（10 种非法目标 × 两个平台，都不下发）、`TestNetCommandsMatchTheAgentDialect`、`TestNetCheckAcceptsBracketedIPv6`、`TestNetCheckHostnameGoesToTheResolver`、`TestNetTriesBothDialectsWhenPlatformUnknown`、`TestFindCommandsTreatPathsAsLiterals`、`TestFindDefaultsFollowThePlatform`、`TestFindRejectsControlCharactersInPaths`、`TestConfigCommandsTreatPathsAsLiterals`。其中 8 个在未修代码上红。
  - 真实执行（PowerShell，`-EncodedCommand` + stdout / stderr 分开收）：`TestFindPSRealExecution`（11 项，含对照：同一个带方括号的目录用 `-Path` 查，`Measure-Object` 数出 0）、`TestConfigGetDiffPSRealExecution`（6 项）、`TestNetPSRealExecution`（7 项，只打回环与文档专用网段）。
  - 真实执行（sh，`sh <临时文件>`；Windows 门禁上是 Git Bash，Linux 门禁上是 dash）：`TestFindShRealExecution`（11 项）、`TestConfigShRealExecution`（8 项）、`TestNetShRealExecution`（3 ~ 8 项，Linux 上多跑 ping / 不通的 ping / dns / ports / trace）。
  - `TestBracketPathsDoNotHideMissingTargetsPS`：带方括号的缺失路径下 `find stat` / `config backup` / `sync` 列目录必须失败，不生成 `.bak`；开头的对照先确认这台机器的 PowerShell 确实静默成功（别的版本会报错的话整条跳过）。未修代码上 4 处红：`find stat` 退出 0、`config backup` 打印「backed-up」×2、列目录对文件退出 0。
- 端到端（真实 Relay + 真实 Agent + 真实 CLI，只打回环，测试目录名带单引号 / 方括号 / 空格 / 中文）：
  - Windows Agent 35 项全过：IPv4 / IPv6 的 `net check`（Open / Closed）、7 种非法目标被拒且不下发、ping / dns / ports / trace 真实执行、find / config 的正反路径。
  - Linux Agent（WSL2 Ubuntu 24.04，脚本经 dash）37 项全过：同样的清单 +「这个 Agent 上的 26 个任务里 powershell 任务 0 个」「本机没装 traceroute / tracepath 时按失败报原因」「`ping` 不通的目标按失败报告」。
  - 红证据、端到端脚本与结果留在了本地（仓库外的 `D:\Temp\reins-r3\`：`b1-red.txt`、`b1-bracket-red.txt`、`tools\e2e-remote-quoting.mjs`、`tools\e2e-linux-rq.sh`、`e2e-rq-run2.txt`、`e2e-linux-rq-run4.txt`）。
- 门禁（数字见 AGENTS「指标」）：测试 815 → 831；Windows 820 PASS + 2 SKIP，Linux 810 PASS + 8 SKIP；golangci-lint 0；`-race` 0 数据竞争；六平台交叉编译；`check-docs.sh` 过。
- 没量的：busybox（Alpine 等）上的 sh 方言；`net trace` / `net ports` 只在装了 traceroute / ss 的机器上量过；`net check` 主机名只解析得到 IPv6 的情况没有构造出来（用的是同一套按地址族建套接字的代码，由 IP 字面量的用例覆盖）；Windows Agent 的 `net check` 对「有去无回」的目标显示的仍是异常原文（`CLOSED: …`），没有像 Linux 侧那样区分 FILTERED。

### 这一批的方法教训

- ★**「不存在」在 PowerShell 里不是一个统一的行为**：同一个文件系统里，`Get-Content` 对缺失文件报错，`Get-Item` / `Copy-Item` 在路径带方括号时不报错。写「失败了就报」的脚本之前，得知道用的那个 cmdlet 对「不存在」到底报不报——这一条是先写了「`$ErrorActionPreference = 'Stop'` 就行」的第一版、真实执行测试红了才量出来的。规则落进代码注释：存在性只用 `Test-Path -LiteralPath` 显式判断。
- ★**探针自己也会骗人**：量报错原文的探针第一版把 stdout / stderr 合并后再滤 CLIXML，滤函数把正常输出一起删了——看起来像「所有脚本都什么都没输出」，差点当成 PowerShell 的又一个怪行为下结论。分开收两路之后才看到真相（脚本照常执行，只是 Get-Item 那一句不报错）。量东西的工具先要能在已知答案上给出已知答案。
- ★**同一个写法在两种 bash 上结果不同**：`/dev/tcp/[::1]/端口` 在 Git Bash 里通、在 Ubuntu 的 bash 5.2 里报错。Windows 门禁里的「sh 真实执行」是 Git Bash——它过了不等于 Linux 上过；Linux 门禁的 WSL 那一遍才逮到。
- ★**「0 个」要配上「总数」才是证据**：端到端里「Linux Agent 上 powershell 任务 0 个」第一版是空转——任务列表的字段在 `request` 下面，解析不到就数出 0。加上「这个 Agent 上任务数 ≥ 20」这条前提才露馅。
- ★**别假设某个系统服务此刻的状态**：`w32time` 是触发启动的，用「它在运行」当前提的测试会随机器状态变红（#20 合并第二天本机就红了）。要「一个在运行的服务」就现找一个。
- 报错原文按控制台宽度折行后，CLIXML 里折出来的每一段是一个独立的 `<S>` 元素——断言「报错里提到路径」要先把元素边界去掉再找整串。
- 端到端脚本自己的期望也会错（grep 输出冒号后有空格、文件大小按 LF 数而文件是 CRLF、端口在表格里是单独一列）：首跑 32/35 里的 3 条红都是脚本的，先读输出再判是谁的问题。

## [未发布] — 2026-12-21 运维命令：参数解析、Linux 方言、失败如实报告、名字按字面量匹配（测试 765 → 815）

第四轮第二批，对象是 CLI 的运维命令（service / proc / logs / sync / snapshot / watch / tag，以及 net / find / config 的参数解析）。做法与上一节相同：每一条先用测试复现（红）再修（绿）；sh / PowerShell 脚本在与 Agent 相同的调用方式下真实执行，最后在真实的 Windows Agent 与真实的 Linux Agent 上各跑一遍端到端——Linux 那一遍又逮到两个问题（Linux 快照的进程列表、Agent 的路径黑名单），一并记在这里。

### 修复

- **服务名 / 进程名被 PowerShell 当成通配符（危险）**。`Get-Service` / `Start-Service` / `Stop-Service` / `Restart-Service` / `Get-Process` / `Stop-Process` 的 `-Name` 都认通配符，CLI 把名字原样拼进去——本机实测 `Get-Service -Name '*'` 匹配 338 个服务、`Get-Process -Name '*'` 匹配 544 个进程，`reins service stop -a <agent> '*'` 会停掉整台机器的服务，`proc kill '*'` 会结束所有能结束的进程；`service start / stop / restart '[a-z]32time'` 操作前查到的「当前状态」是 W32Time 的。现在名字一律按字面量交给 cmdlet（`[WildcardPattern]::Escape`，真名照常可用；用 `-WhatIf` 在真 PowerShell 里验过操作类 cmdlet 也按字面量找不到）。Linux 上 systemctl 把 `* ? [` 当模式，带这些字符的服务名直接拒；`pkill / pgrep -x` 用的是正则，`'a.b'` 会连 `axb` 一起结束——进程名按正则转义。
- **flag 的值被当成了位置参数**。各命令手写的 `extractArg` + `posArg` 只跳过 `-` 开头的 token，flag 的值照数：按文档写法 `service start -a <agent> <name>`，服务名取到的是 agent id；`logs read --limit 5 -a agent file` 的路径是 `5`；`snapshot diff a.json b.json` 取不到第二个文件名。现在带值的 flag 由每个命令自己声明（`parseArgs`），写法（`-a x` / `-a=x`）与顺序随意，不认识的参数报错而不是悄悄当成位置参数；写在子命令后面的 `-s / -t / --insecure / --cacert` 也生效。
- **任务 ID 撞车**。运维任务、分片传输、部署、exec 的 ID 都是 `"前缀-" + time.Now().UnixNano()`。Windows 时钟粒度粗——本机背靠背下发 200 个任务，56 个与前面的 ID 相同；Relay 对重复的 `task_id` 回 409。多步命令（`service` 的「查状态 → 操作 → 再查状态」、`sync pull` 的逐文件查询）因此间歇性失败。全仓 16 处改走 `uniqueNano()`（严格递增）。
- **`service start / stop / restart` 无论成败都打「✅ 操作完成」**：PowerShell 命令不带 `$ErrorActionPreference = 'Stop'`、后面还跟了一句 `Write-Output 'done'`，Linux 的命令以 `2>&1; true` 收尾（输出被丢、退出码被改成 0）。现在：先查状态（服务不存在就停，不下发操作）→ 操作（出错即失败，带上远端 stderr 的原因）→ 再查状态，状态没变成预期按失败报（退出码 2）。
- **Linux 上 `service list --status Running` 一个单元都列不出来**：systemctl 只认小写的 `active / inactive / failed`，Windows 的状态名原样传过去是 `--state=Running`。现在按方言换算。
- **`proc kill` 进程不存在也报「killed」**（命令自己 echo 了一句）。现在出错即失败并说明。
- **运维任务失败只回一句「exit exit status 1」、退出码 1**：远端 stderr 里的原因被丢掉，退出码也不符合约定。现在错误里带上 stderr 原文（CLIXML 解码后），退出码 2；等待超时 3；被取消的任务不再空等到超时。
- **`main` 对包过的 `exitError` 取不到退出码**（类型断言）：`fmt.Errorf("…: %w", err)` 之后退化成 1。
- **Linux Agent 上 `logs read / list / search` 从没工作过**：发的是 powershell 任务。现在按目标 Agent 的平台选方言（平台查不到时两种都试）。
- **`logs read` 文件不存在打出一段空、退出码 0**（`-ErrorAction SilentlyContinue` / `2>/dev/null`），list / search 同理。现在任务失败并带说明；目录下没有日志文件、搜索没有匹配时明说。路径按各方言转义、用 `-LiteralPath`（路径里的方括号不当通配符）。
- **`sync` 有文件失败仍「✅ 同步完成」、退出码 0**。现在逐文件列原因、退出码 2；远端建目录失败就停（此前错误被丢弃，每个文件各自失败一遍）。
- **`sync pull` 的本地路径靠 `strings.TrimPrefix` 猜**：远端给的是绝对路径，源目录写成相对路径、或大小写 / 斜杠写法不同，前缀去不掉，文件就写到别处。现在让远端直接给相对路径；远端给的路径越界（绝对路径、`..`、冒号）不落盘；远端路径按远端的分隔符拼（在 Windows 上跑 CLI、从 Linux Agent pull 时，`filepath.Join` 会把 `/var/log/a.log` 变成 `\var\log\a.log`——Linux 门禁上逮到的）。
- **`snapshot diff` 把坏 JSON 当成空快照**，四个字段全报「无变化」；端口整串算一条差异；输出顺序随机。现在报错并指明文件；条目逐个比较、按名字排序；参数可以是已保存的快照名。
- **`snapshot take` 只打印不保存**：「已安装软件」从没采集过却报「0 个」，`snapshot list` 指着一个永远为空的目录。现在采集已安装软件（Windows 读三个卸载注册表位置，Linux 认 dpkg / rpm / apk / pacman），take 存到用户缓存目录 `reins/snapshots/<agent>/`，list 列得出；Linux 侧 systemd 的表头与脚注不再被算成服务（真实 systemd 上验过）。
- **Linux 快照的「运行进程」字段不稳定**：采集脚本用 `ps -eo comm= | sort | paste` 取样，`ps` 在管道里总把自己数进去、`sort / paste` 时有时无——真实 Linux Agent 上相隔两秒的两份快照 diff 出 `+ paste + sort`。现在按进程组把采集脚本自己的管道排除掉。
- **Agent 的路径黑名单按子串匹配，误伤一整类路径**（`executors/policy.go`，做 Linux 端到端时撞到）：系统目录条目 `/bin /sbin /etc /usr /root /boot` 对整条路径做子串匹配，路径里只要有一段以这些名字开头就拒——`~/bin/…`、`/srv/data/bin/…`、`/opt/etc-tools/…`、`/home/root-work/…` 整棵子树都传不了文件（工作目录放在一个名为 `bin` 的目录下，一个文件都推不上去）。现在系统目录条目在路径边界上做前缀匹配，`.ssh / id_rsa` 这类敏感文件条目保持子串匹配；`/bin/sh`、`/etc/passwd` 照样拒。
- **`watch add` 只会生成 powershell 规则**（Linux Agent 上每分钟失败一次），文档里的 `--restart` 被忽略（打印的「重启命令」是自己拼的），服务不存在也建规则。现在按平台选方言、`--restart` 真的用上、服务不存在不建。另外三种建了就每分钟拉起一次的写法直接拒：`--proc` 给的是 PID（进程重启后 PID 就变）、Linux 上进程名超过 15 个字符（内核里的进程名就这么长，`pgrep -x` 永远匹配不到）、Agent 上没有 `pgrep`（先确认）。`watch list` 靠命令里的标记认规则，sh 规则也列得出。
- **`watch check` 把服务名 / 进程名原样拼进远端命令**（单引号即注入，通配符照样生效），不校验，平台查不到时只试 PowerShell；查不存在的服务输出一段空、退出码 0；查不在的进程报「查询失败」（PowerShell 里 `Get-Process` 找不到进程时 `$?` 为假，进程退出码 1）。现在与 `watch add` 同一套校验和字面量转义、两种方言、服务查不到按失败报、进程不在说明「未运行」。
- **数值参数严格解析**（`-n` / `--limit` / `--max` / `-j` / `--lines` / `--timeout`）：此前 `fmt.Sscanf` 静默吞掉解析错误，`-n abc` 悄悄用默认值、负数一路拼进远端命令。

### 变更（升级须知）

- **`tag add` / `tag remove` 现在如实报错（退出码 1）**。标签存在 Agent 自己的 `config.json` 里、注册时上报，CLI 改不了它——此前的版本只是让 Agent 回显一句「标签已更新」，实际什么都没改。要改标签：在 Agent 上改 `config.json` 的 `tags` 后重启 Agent。由 Relay 侧统一维护标签尚未实现（产品决策）。
- 运维命令里远端任务的失败退出码从 1 变成 2（与 README 的约定一致）；等待超时 3。
- 不认识的参数一律报错（此前被当成位置参数或忽略）。
- 服务名 / 进程名按字面量匹配：以前碰巧靠通配符「能用」的写法（`service stop 'sql*'`、`proc kill 'chrome*'`）现在按字面量找不到、报错——要操作多个服务请逐个写，或用 `service list --status` 查到确切名字。Linux 上带 `* ? [` 的服务名、`watch add --proc` 给 PID 或超长名字，直接拒绝。
- `sync` 有文件失败、`service` 操作后状态没达到预期：退出码 2。
- `snapshot` 存在 `%LocalAppData%\reins\snapshots\<agent>\`（Windows）/ `~/.cache/reins/snapshots/<agent>/`（Linux、macOS）。
- `watch list` 的输出多一列任务类型；`sync` 的逐文件进度各占一行。

### 发现但没动（留所有者）

- **Agent 的 `allow_all_roots: true`（默认值）从来不会生效**。配置注释、`config.example.json`、`docs/AGENT-SETUP.md` 和 Agent 自己的日志都写着「未配置 allowed_roots 时默认放开整盘（带告警）」；实际上 `ensureWorkspace` 在装配执行器之前就把 workspace 与 exe 目录追加进了 `AllowedRoots`，`resolveAllowedRoots` 看到非空就不再走「整盘兜底」——真实的默认策略是**只允许 workspace 与 exe 目录**（Linux Agent 的端到端实测：往 Agent 的工作目录推文件被拒）。现状比文档说的安全，所以没有改行为；要统一口径有两个方向——把文档 / 注释 / 示例配置改成实际行为，或者让这个开关重新有意义——是产品决策。

### 验证

- 单元 / 集成（新增 50 个测试函数，765 → 815；cmd/reins 49 个、executors 1 个）：
  - 参数解析：`parseArgs`（位置参数 / `-a=x` / 单独的 `-` / 写在后面的全局 flag / 未知参数 / 缺值）与数值 flag 的严格解析；net / find / config 各验一组「flag 写在位置参数前面」。
  - 行为（假 Relay 记录每个下发的任务）：service（名字与 flag 顺序、状态没变按失败报、服务不存在不下发操作、名字按字面量、Linux 状态名换算、通配符被拒）、proc（PID 与名字、失败不报 killed、名字按字面量）、logs（Linux 发 script 任务、Windows 发 powershell、文件不存在退出码 2）、sync（失败退出码 2、让远端给相对路径、越界路径不落盘、`-j` 校验、远端分隔符）、snapshot（坏 JSON、端口逐个比较并排序、按名字比较、保存与列出）、watch（双方言、`--restart`、服务不存在不建、PID / 超长名字被拒、Linux 守护进程要 `--restart`、list 认得 sh 规则、check 的转义 / 校验 / 两种方言 / 查不到时的报告）、tag（不再假装成功）、任务下发层（失败带原因、退出码）、任务 ID 背靠背不重复（修前 200 个里 56 个重复）、Agent 路径黑名单（`~/bin` 等放行，`/bin/sh`、`.ssh` 照拒；只在 Linux 上跑——Windows 侧条目是完整前缀，撞不到）。
  - 真实执行，调用方式与 Agent 的执行器一致：PowerShell 用 UTF-8 前缀 + `-EncodedCommand`、stdout / stderr 分开收（`executors/powershell.go` 的做法）；sh 写临时文件、`sh <文件>`（Linux 上是 dash）。此前测试用 `bash -c` 和 `-Command`，与线上不是同一种调用。PowerShell：查服务状态、启动不存在的服务、结束不存在的进程、`'[a-z]32time'` 按字面量找不到、`Stop-Service / Stop-Process` 对转义后的名字按字面量找不到（`-WhatIf`，不动系统）、手动检查、守护规则的检查命令（在运行的服务 / 进程退出 0 且不输出；停着的服务拉起；服务没了失败）、读 / 列 / 搜日志、列相对路径、快照采集。sh：读 / 列 / 搜日志、列目录、结束进程、查服务状态、手动检查与守护规则（`'system.'` 不匹配 systemd；在运行的 systemd 不拉起）、快照采集（含「自己的管道不在进程列表里」）——在 Windows 的 Git Bash（没有 systemctl / pgrep）和 Linux 门禁的 WSL（Ubuntu 24.04，真实的 systemd 与 procps，`/bin/sh` 是 dash）上各跑一遍。
- 真实端到端 · Windows（真实 Relay + 真实 Agent〔Windows〕+ 真实 CLI，46 项全过）：`service list`（含 `--status` 过滤、带引号的值被拒）、不存在的服务退出码 2 并带原因、真实服务（w32time，非管理员 Agent 停不动——如实报失败、状态未变）；`proc list -n 5`、结束不存在的 PID；`logs read --limit 3`（数值 flag 在前、路径带空格）、文件 / 目录不存在、search 有 / 无匹配；`snapshot take`（已安装软件 > 0）/ list / diff 按名字 / 非法名字被拒；`sync push` + `pull`（目录带空格、子目录、中文与二进制内容逐字节一致）、推到 Agent 允许根之外逐文件被拒且退出码 2；`watch add`（不存在的服务不建、真实服务建规则 → list → remove）、`watch check`（真实服务 / 不存在的服务退出码 2 / 不存在的进程「未运行」/ `'[a-z]32time'` 与 `'*'` 按字面量找不到 / 非法名字不下发 / `--proc` 给 PID 被拒）；`tag add` 如实报错；写在后面的 `-s / -t` 生效、名字写在 `-a` 前面、未知参数报错；Relay 日志里没有 `task_id` 重复。
- 真实端到端 · Linux（WSL2 Ubuntu 24.04：真实 Relay + 真实 Linux Agent + 真实 CLI，非 root，systemd，脚本经 dash 执行，62 项全过）：`service list`（systemd 单元、`--status Running / Stopped` 换算成 active / inactive）、不存在的单元退出码 2、`service stop '*'` 被拒、真实单元非 root 停不动时如实报失败（原因来自 systemctl 原文）；`proc list -n 5`、不存在的 PID、`proc kill 'e2eslee.p'` 按字面量找不到且测试进程没被动、按名字 / PID 查得到、`pkill -x` 按名字结束真实进程；`logs read / list / search`（含带空格与方括号的路径、文件 / 目录不存在）；`sync push -j 4` + `pull -j 3`（`diff -r` 逐字节一致、子目录与中文名保持、源目录写成 `./x` 也落对位置）、推到 workspace 之外逐文件被拒；`snapshot take`（dpkg 的已安装软件 810 个、systemd 的自动启动服务 42 个）/ list / diff 按名字 / 坏 JSON 指明文件 / `--name ../evil` 被拒；`watch add --svc`（sh 规则 → list → 两条规则由 Relay 的 cron 真的触发：服务在运行不拉起、进程不在拉起命令执行了）/ `watch check`（真实单元带 `enabled:` 行、不存在的服务退出码 2、pid 1、不存在的进程「未运行」、`'e2eslee.p'` 与 `'syste.md'` 按字面量找不到、15 个字符的名字照查 / 16 个字符的明说查不了）；`tag add` 如实报错；参数解析同 Windows；全程 powershell 任务数 0，Relay 日志里没有 `task_id` 重复。
- 门禁：Windows `go test ./...` 14 包全绿（804 PASS + 2 SKIP）；Linux LF 导出 14 包全绿（798 PASS + 8 SKIP）；CI 同款 `go test -race`（WSL）0 数据竞争,总覆盖率 57.7%(cmd/reins 47.2%、client 48.4%、agent 40.1%、relay 76.6%、executors 62.8%)；golangci-lint v2.12.2 0 issues；gofmt 干净；vet 通过；六平台交叉编译通过。

### 未验证 / 未做

- 服务操作的成功路径（`service start / stop / restart` 真的把服务启停了）没有在端到端里走到：Windows 的 Agent 不是管理员、Linux 的 Agent 不是 root——只有「停不动时如实报失败」和假 Relay 的行为测试。
- Linux 的端到端是在 WSL2（Ubuntu 24.04）上做的，不是另一台真机；systemd 之外的 init（OpenRC / runit）、没有 procps 的发行版没有试。
- `net` / `find` / `config` 的远端命令仍是直接拼字符串（路径、模式带单引号即注入），分片传输里三处 PowerShell 路径同样；`net check` 的主机与端口也没校验——这一批只迁了它们的参数解析，拼串留下一批。
- 其余命令（exec / deploy / diagnose / multi_agent / rescue / update / power / monitor / file / sysinfo 等）还是旧的参数解析（`extractArg` + `posArg` / 标准库 flag），`power --delay`、`monitor --interval / --duration`、`multi_agent history -n` 的数值仍是 `fmt.Sscanf`。
- `watch add --interval` 的合法性交给 Relay 校验，CLI 不预检；`--restart` 是用户给的命令，原样放进规则（这是它的含义）。
- Relay 侧维护标签（让 `tag add / remove` 真正可用）需要定持久化与重注册时的合并规则，留所有者。
- Linux 快照的进程列表含内核线程和随会话来去的进程（`(udev-worker)`、`(sd-pam)`），两份快照的 diff 里会时有时无（其余四个字段是稳定的）；sh 采集脚本用 `printf` 拼 JSON，进程名里带双引号 / 反斜杠时输出不是合法 JSON（CLI 会报「远端返回的不是快照 JSON」）——都极少见，没有处理。

## [未发布] — 2026-12-21 实时输出：stdout 按块上报、CLI 与控制台实时显示、超时如实报告（测试 720 → 765）

第四轮。起点是 `reins logs tail`：它号称实时，实际是一次性提交再每秒轮询、结果出来才整段打印。顺着查下去，**执行器把 `ProgressFunc` 整个丢掉**——流式端点、SDK 的 `StreamExec`、CLI 的 `task stream`、控制台，这条「实时输出」链路上从来没有输出走过。做法不变：每一条先红后绿。

### 新增

- **powershell / script 任务的 stdout 在执行期间按块上报**（Agent → Relay → `/api/tasks/stream` 与控制台事件流）：`task_progress` 事件多了一类 `step=stdout`，`message` 是 stdout 的一块原样字节（含换行、可能切在行中间），`percent` 恒为 0；约定值 `proto.StepStdout`。结果里的 stdout 不变。
  - Agent 侧的外送是旁路：`Write` 从不调用 progress（那是同步网络写，在 stdout 拷贝 goroutine 里调会拖住子进程），只在一个 150ms 一拍的 goroutine 与收尾里进行；单帧 ≤ 8KB、要切就切在换行处；没送出去的最多攒 64KB、超出丢最旧的（链路跟不上时实时输出是尽力而为，完整输出永远在结果里）；收尾有 2 秒时间预算，慢链路不拖住结果。
- **CLI**：`task stream` 把 stdout 块原样写到 stdout（结果块只在收到的块与结果 stdout 逐字相同时才省掉重复）；新增 `-q`（结果摘要进 stderr，重定向 stdout 时只拿到命令输出）；`logs tail --timeout`（跟随时长上限，默认 300 秒，最长 590——Relay 单条流最长 600 秒）。
- **控制台**：执行中的卡片多一个实时输出框（只留最后 32K 字符，自动滚到底），任务结束后换成完整结果。

### 修复

- **`logs tail` 从没实时过**：一次性 `POST /api/tasks` 再每秒轮询，结果出来才整段打印；跟到时长上限被结束时按失败静默（退出码 0、什么都不打）；文件不存在时空等到上限。现在走流式端点、行一到就出；到时长上限算正常收尾；流断了发取消（没人看了）；远端失败退出码 2。路径按各方言转义（此前直接拼进引号里）；`--filter` 改在 CLI 侧按行过滤（此前拼进 PowerShell `-match` / grep，带引号即注入，且两个平台正则方言不同）；`--lines` / `--timeout` 严格解析（此前 `Sscanf` 静默吞掉）。
- **Ctrl+C 中止后远端命令一直跑到超时**：`task stream` 收到 Ctrl+C 直接返回，任务还在 Agent 上跑。现在替用户取消（取消不成会说明任务可能仍在运行、以及怎么手动取消）。流自己断开（Relay 重启、网络抖动）不算中止——命令可能正跑到一半，不取消，退出码 3。
- **超时的命令在 Windows 上一律被记成「exit exit status 1」**：两个执行器只在 `exec.Wait` 报 ctx 的错时才写「超时或取消」，而进程其实是被 Job 对象和 exec 自己的 Cancel 抢着杀的——Windows 上 Job 对象总是先杀到（本机探针 12/12），超时与「命令自己 exit 1 失败」分不开，CLI、审计、统计里看到的都是命令失败。改成按 ctx 判定。
- **失败的命令看不到原因**：PowerShell 把报错序列化在 `#< CLIXML` 块里（每行报错一个 `<S>` 元素），CLI 的 `filterCLIXML` 把整个块删掉——`task run` / `task stream` 打印的 stderr 段是空的，只剩「错误: exit exit status 1」；控制台则原样显示整块 XML。现在两边都把报错行还原成文本、进度对象丢掉（同一套规则，Go 与 JS 各一份，对同一份原始数据输出逐字一致）。实时打印时块会切在几块 stdout 中间，攒到收尾再清理。
- **审计日志关闭与并发 `Log` 的数据竞争**：`Log` 无锁读 `closed`、`Close` 无锁写——Relay 关闭审计时请求 / 定时任务还在记。CI 的 `-race` 在定时任务测试里报了出来；新测试在 WSL 的 `-race` 下对旧代码稳定复现。`Close` 排空也从「睡 100ms 碰运气」改成真的等写入循环退出。
- **事件总线「队列满丢弃」日志刷屏**：stdout 块让 `task_progress` 从偶发变成每秒数帧，一个休眠标签页的订阅队列一满，每个被丢的块都记一行。丢弃仍逐个计数，日志 10 秒最多一行。
- 控制台卡片的数据在第一次追加之后没有存下来：后续的进度 / 结果事件拿到的是空对象，靠结果事件里自带的 task_id 才没露馅。
- `task stream` 的 stderr 只有空白时打出空的「--- stderr ---」段落。

### 变更（升级须知）

- 自己消费 `/api/tasks/stream` 或 `/api/events` 里 `task_progress` 的程序：`step=stdout` 的那一类不是进度文案，按进度展示的要跳过或按输出处理（SDK `StreamExec` 的注释里给了写法）。旧 Agent 不外送 stdout，混用时不会有这类事件。
- `logs tail --filter` 现在是 Go 正则（RE2），逐行匹配，在 CLI 侧过滤。
- 超时的任务结果 `error` 统一为「超时或取消」（Windows 上 `exit_code` 仍是 1）。
- 控制台结果卡片与实时输出里的 CLIXML 块解码显示，不再显示原始 XML。

### 验证

- 单元 / 集成（新增 45 个测试函数，720 → 765）：
  - 执行器：`stdoutTee` 12 项（结果字节不变 / `Write` 不外送 / 慢链路不拖住写 / 稀疏输出一拍内到 / 按 8KB 切在换行处 / 超长行硬切 / 待送封顶丢最旧 / 收尾时间预算 / pump 退出 / 并发写）+ PowerShell（Windows）与 sh（Linux）的真实执行；超时如实报告（`exitResult` 六种组合 + 两个平台的真实执行，修前 Windows 12/12 是「exit exit status 1」）。
  - Relay：stdout 块透传（CRLF / 空行 / 切在行中间的残片 / 中文 / 无尾换行原样、按序、全在 `task_result` 之前，并扇出到控制台事件流）；丢弃日志限速（修前 100 行）；审计日志关闭与并发 Log。
  - CLI：假 Relay 的 SSE 流上 17 项（原样打印 / 不重复 / `-q` / 半行 / CLIXML 攒块与没收尾 / Ctrl+C 取消与取消失败提示 / 断流不杀任务 / `logs tail` 的请求形状、行过滤、参数校验、失败退出码、断流取消 / 时长判定）+ CLIXML 解码 7 例（旧实现 6 例红：输出为空）+ PowerShell 与 sh 的真实 tail（跟到运行中追加的行、文件不存在立刻失败）。
  - 控制台核对脚本新增两个阶段（实时输出 / CLIXML）：对上一版 `app.js` 报 5 条违规，对现在 0 条；三份拷贝逐字节一致。
- 真实端到端（真实 Relay + 真实 Agent〔Windows〕+ 无头 Chromium + 真实 CLI，32 项全过）：控制台执行中的卡片出现实时输出（收到第 3 行、还没到第 8 行时抓到）、仍是执行中且有取消按钮、长输出自动滚到底、结束后换成完整结果；失败命令的卡片与 CLI（`task stream` 与 `logs tail` 各一条）都显示报错原文、没有 CLIXML 壳、行间没有多余空行；`task stream` 第一行比命令结束早约 3 秒到、各行陆续到达、输出不重复；`logs tail` 追加的行约 0.1 ~ 0.2 秒到、到上限退出码 0、文件不存在 1 秒内退出码 2 并带说明；浏览器无脚本错误。截图逐张看过。
- 门禁：Windows `go test ./...` 14 包全绿（756 PASS + 1 SKIP）；Linux LF 导出 14 包全绿（751 PASS + 8 SKIP）；CI 同款 `go test -race`（WSL）0 数据竞争、总覆盖率 52.7%（修审计竞争前报 1 处）；golangci-lint v2.12.2 0 issues；gofmt 干净；vet 通过；六平台交叉编译通过。

### 未验证 / 未做

- 真实的 Ctrl+C 没有在端到端里发（无控制台的环境发不了 Ctrl 事件）；走同一条代码路径的「取消 ctx」单测覆盖了取消逻辑。
- 旧版 Agent（不外送 stdout）配新版 CLI 的 `logs tail`：靠「结果在时长上限前后才回来」认成正常收尾，只有单测。
- Linux 真机 Agent、macOS 没试；Linux 侧只有 WSL 里 sh 的真实执行。
- PowerShell 把长报错行按控制台宽度硬折行（`ItemNotFoundEx` / `ception`），还原后原样保留，没有去折行。
- 控制台的输出框没有指定字体栈（浏览器默认等宽字体）。本机（zh-CN Windows）默认等宽字体把 `~` 画在行框顶部，PowerShell 报错的指针行（`+` + 一串空格 + `~`）看着像两行——数据与排版都是一行（按原始字节、DOM 坐标、像素行三方核对过）。要不要指定字体是观感取舍，没有动。
- 几十 MB 输出下 64KB 待送上限的实际表现没有压测。
- `task stream` 仍只支持 PowerShell 命令，Linux Agent 用不了。

## [未发布] — 2026-12-18 第三轮加固：控制台注入 / 注册字段 / 安装脚本 / 传输完整性 / 路径策略 / 定时任务 / CLI / 流式任务（测试 642 → 720）

v5.0.0 之后对此前没有深审过的面做的一轮缺陷清查：Agent、CLI、Go SDK、Relay 里鉴权链之外的模块、Web 控制台、安装脚本。做法不变——**每一条都先用测试复现（红）再修（绿）**。合入与发版时机由所有者决定。

### 修复

**控制台（`relay/web/app.js`，`web/` 与 `console/web/` 的拷贝同步）**

- **结果里的图片字段可执行脚本**：结果卡片与任务详情把 Agent 上报的 `data.image` / `data.screenshot` 原样放进 `<img src="…">`，值里带一个引号就能撑破属性、塞进 `onerror`。真浏览器实测（无头 Chromium + 真 Relay + 回恶意结果的假 Agent）：修前页面里的全局标记被改写，脚本确实执行了。现在只放行内嵌位图 `data:` URL（截图执行器的输出形态），其余不渲染。
- 同一类未转义插值一并收口：Agent 列表的能力名、指标面板、传输进度的 percent / sha256、上传响应、终端退出码、批量进度里的目标机器报错原文、任务历史与详情。取消按钮的 task_id 原先拼在内联 `onclick` 里——`esc` 把 `'` 转成 `&#39;`，浏览器解码属性值后引号又回来了——改成 `data` 属性 + 委托监听。SSE 监听器对坏帧不再抛异常。
- 顺带修掉同一段代码里的四个功能缺陷（都不是本轮引入的）：
  - `file_xfer_progress` / `file_xfer_complete` / `shell_output` / `shell_close` 四类监听器只挂在脚本加载时的第一个 EventSource 上——SSE 第一次重连之后，终端输出与传输进度悄悄停掉。全部挪进 `subscribeSSE`，每次重连重新挂。
  - 进度事件可能比 `POST /api/tasks` 的响应先到（真浏览器时间线 337ms 对 356ms）：事件先建出一张「执行中」卡片，响应回来又追加一张同 ID 的等待卡片，「执行中 + 取消」的那张永远留着。响应回来时卡片已存在就不再加。
  - 页面刷新后补拉的近期结果、以及别处提交的任务的结果，显示成一串原始 JSON（进度则整个丢掉）。
  - `capabilities` 为 null 的 Agent 点了之后任务表单不出来；批量进度里一个畸形状态项让整张目标列表静默不渲染；历史里一条缺 `request` 的记录让整张表渲染失败；非 JSON 的上传成功响应让进度停在「上传中」。

**Agent 注册字段（Relay）**

- 注册只校验 agent ID：capabilities / hostname / os / version / tags / xfer_addrs 塞什么收什么，原样进 `/api/agents`、`agent_online` 事件、控制台与 CLI 终端——而 `/install.ps1` 里烘焙的部署 Token 就能注册。现在注册时收敛：capabilities 只认已知能力名并去重；字符串去掉控制字符与格式字符（ESC 序列、双向覆盖符、零宽字符）并限长；tags 空键丢弃、数量封顶 64；xfer_addrs 必须是合法 `host:port`（CLI 拿到后原样拼成 `https://<addr>/xfer/…`）。
- 能力名集中到 `proto`（`CapShell` / `CapXferOffset` / `CapUpdateDL` + `IsKnownCapability`），Agent 的 `advertisedCaps` 与 Relay 的注册收敛共用同一出处。**首版白名单只认任务类型，把 `update_dl` 丢了**——`TestUpdateApplyDownloadMode` 当场变红（Relay 判定所有 Agent 不支持下载式更新、全部降级成内联二进制）。为此在 Agent 侧加了一条来回的绊线（`agent/capabilities_test.go`）：真实装配的执行器能力逐项过白名单，以后往 Agent 加能力标记而没登记到 proto 就直接红。

**安装脚本**

- `/install.ps1` 把三个烘焙值放进 PowerShell **双引号**串。没配 `-external-url` 时地址取自请求 Host 头，而 Go 的 HTTP 服务器不拒绝 Host 里的 `$ ( ) ; '`——双引号串里的 `$(…)` 不需要双引号就能执行；端点未鉴权，脚本在目标机器上以管理员权限运行。利用它要中间有一层按 URL 缓存 / 改写 Host 的代理，现实概率低，但请求头不该当可信输入。
- 部署 Token 含 `$` 时被悄悄改掉：真实 PowerShell 实测，`-install-token 'tok$env:USERNAME$o'` 烘焙后目标机器读到的是 `tokQSC`（`$env:USERNAME` 展开成本机用户名、`$o` 展开成空）——装出来的 Agent 带着错的 Token 去鉴权，部署流程却一路显示成功。ExternalURL / Token 含 `"` 时脚本直接语法错误。
- 修法：三个值都放进单引号字面量（单引号串什么都不展开，服务端把值里的单引号写两个）；没配 ExternalURL 时 Host 头只认域名 / IPv4 / 带方括号的 IPv6 / 端口的字符，其余 400 并提示配 `-external-url`。
- `/api/bootstrap` 同一处：`?host=` / `?port=` 不校验就拼进一行安装命令的单引号串（host 带一个单引号就能闭合字面量接任意 PowerShell；端点要鉴权、只回给请求者本人，低危）。非法值 400 并指出是哪个参数；一行命令里的地址与 Token 按单引号字面量转义。

**Agent 传输与自更新**

- 完成校验失败与「已满快路径」两处日志对期望摘要做 `[:16]` 定长切片，而摘要是请求方给的、长度不定；Relay 又把 `?sha256=` 原样透传——任何有该 Agent 上传权限的操作员传个短于 16 字符的 sha256 就能让 Agent 侧 panic。接收循环会 recover，进程不崩，但 panic 发生在收尾之前：会话不结束、路径占用不释放（那条路径此后一直报「被另一个传输占用」，直到 Agent 重启）、上传方收不到完成信号。自更新执行器（`task.SHA256`）与 Relay 上传完成日志（Agent 回报的摘要）有同类切片。
- 已满快路径的条件是 `.part` 大小 `>=` 声明大小。`.part` 比声明的大——Agent 崩溃 / 断电前另一个更大的文件传到同一路径留下的半成品——没带期望摘要时会被整个改名成目标文件并报成功，拿到的完全是别的内容。改成：比声明的大就丢弃从头传；与声明等大才走快路径。
- Relay 上传入口校验 `?sha256=`：非 64 位十六进制一律 400、Agent 不收到 init；大写归一成小写（Agent 比对区分大小写，以前大写摘要一定校验失败）。

**执行器路径策略**

- `Check` 对整条路径做 `EvalSymlinks`，目标文件还不存在（上传 / 新建的常态）时失败，退回纯文本白名单。上级目录若是指向允许根之外的符号链接 / junction，文本路径仍在允许根内——写进去的文件落到了根外。工作区里一个 junction + 以 SYSTEM 运行的 Agent，就是本地用户借特权服务往任意位置写文件的经典形态。读（下载）不受影响：读的文件必然存在，旧逻辑已经会解析。
- 修法：解析「已存在的最近一级上级目录」，再把不存在的余下部分接回去；黑名单与白名单都对解析后的真实路径查（黑名单此前只看文本路径）；一路解析到卷根都不存在则拒绝。

**定时任务（Relay）**

- 新建规则默认禁用、永不触发：`AddRule` 先把 CreatedAt 覆盖成当前时间，再用 `CreatedAt == 0` 判断是不是新规则——判断永远不成立。请求体不带 `enabled` 的规则（CLI 的 `cron add` 就不带）落库即禁用，CLI 照样打印「已创建定时任务」。
- 规则 ID 重复不查、按 ID 直接覆盖：别的租户用同一个 ID 提交（201），就把人家的定时任务换成自己的命令，原主从自己的列表里再也看不到它；旧 cron 条目不摘、新的再加一条，同一规则每次到点触发两遍。现在 ID 已存在一律 409（更新请先删除再建）。
- 规则 ID 进 URL 路径与 bbolt 键却不校验：带斜杠 / 空白的 ID 建出来就删不掉。cron 表达式非法时规则照样落库并返回 201，只是永不触发（错误只进日志）。都在落库前校验。顺带量出：引擎是标准 5 字段解析器，而 CLI 帮助文案举的例子是 6 字段——照着填会被引擎拒绝，文案已改。

**CLI**

- `reins -h` / `--help`（含任何子命令的 `-h`）把 flag 包的 ErrHelp 当成普通解析错误，退出码 1 → 0。
- `reins events` 对 task_id 直接切 `[:12]`：任务 ID 由客户端自选、长度没有下限，同租户任何用户提交一个短 ID 的任务，之后每个开着 `reins events` 的终端一起 panic。`--filter task_result`（文件头用法里的空格写法）此前被静默忽略；`--json` 在 data 为空时拼出坏 JSON、事件名里的引号不转义。
- `deploy`：playbook 的 retry 对 exec / script 步骤形同虚设（`waitResult` 只在失败时置全局失败标记、成功时不清零，重试成功后仍判「任务失败」，部署中止）；`deploy validate` 此前只做 JSON 反序列化就打印「校验通过」——缺 target、未知 action、exec 缺 cmd、upload 缺 src/dst、非法 delay / 负 retry 全放行。现在 validate 与 run 都在动任何步骤之前过一遍。
- `config set`：备份与修改两步的任务错误都被丢弃，Agent 离线 / 路径被策略拒绝 / 脚本报错时 CLI 一律打印「✅ 配置已更新」；Windows 分支把键当正则用（`a.b` 会匹配到 `axb=`，键含 `[` `(` 直接报错然后照样报成功）；PowerShell 5.1 的 `Set-Content` 按 ANSI 回写，带 BOM 的 UTF-8 配置改完后 BOM 丢失、不再是 UTF-8（本机 ANSI 代码页 936 实测：改前 32 字节合法 UTF-8、改后 27 字节非法）；文件不存在时新建一个只有一行的文件并报成功。

**流式任务（Relay `POST /api/tasks/stream` / Go SDK `StreamExec` / CLI `task stream`）**

- SDK：流在 `task_result` 之前结束时，读取循环把 EOF 当成空行、又对空行无限 continue——以 100% CPU 空转永不返回，连 ctx 取消都回不到检查点（error / timeout / 服务端关闭 / 半截事件 / 空流等 6 种情况全部复现）。SSE 单行超过 256KB 被硬截断，截断的 JSON 解码失败被吞掉，调用方拿到 stdout 为空的「结果」（截图 / 浏览器任务的 base64 轻松超过）。复用带 60 秒整体超时的控制面客户端，长任务的流在 60 秒处被自己掐断。
- Relay：流式端点提交与策略拦截都不写审计、不计拦截数、不发 webhook（`POST /api/tasks` 三样都有）——经流式端点执行的任务查不到是谁提交的。Agent 离线时先被能力校验挡成 400「不支持」，偶发走进离线分支时任务已落盘却回 error 事件。订阅在投递之后，Agent 几毫秒就回结果时可能错过终态。
- CLI：任务失败退出码 0 → 2（与 `task run` 一致）；流被掐断 → 3（此前静默 0）；error 事件打印 Relay 的 message（此前原样打印 JSON）。

**文档（`deploy/openapi.yaml`）**

- 严格解析器打不开这份契约：`/api/tasks` 定义了两次（一次 `post`、一次 `get`）——`yaml`、Redoc、openapi-generator 用的 js-yaml 4 这类解析器直接报 `Map keys must be unique`；宽松解析器用后者覆盖前者，`POST /api/tasks` 从契约里消失（基线上实测：严格解析报错，宽松解析只剩 49 个操作）。合并成一个路径后严格解析通过，50 个操作。
- 顺手补上契约里缺的 6 个端点（`POST /api/dag`、`GET /api/dag`、`GET /api/dag/{id}`、`GET /api/agents/bindings`、`POST /api/agents/unbind`、`POST /api/scripts/{name}/run`——各自的路由注册早就在，契约一直没跟上），改正一处写错的（`DELETE /api/crons` 的规则 ID 在契约里写成查询参数，代码只认路径 `/api/crons/{id}`），并补上 `/api/crons`、`/api/tasks/stream`、`/api/transfer/upload` 的请求字段与响应码。现在 50 个路径、56 个操作，严格解析通过。
- `TestOpenAPIContractMatchesRoutes` 守着上面这些：把基线上的契约交给它，报出「路径重复 / 已注册但契约里没有 7 个操作 / 契约里有但没有注册 1 个」；对当前契约通过。路由只认 `HandleFunc` / `Handle` 调用里的字面量，经别的辅助函数注册的路由它看不见。

### 变更（升级须知）

- Agent 注册：未知能力名被丢弃；带控制 / 格式字符或超长的自报字段被清洗；畸形的 `xfer_addrs` 被丢弃。
- 上传：`?sha256=` 非 64 位十六进制一律 400（以前原样透传）。
- `/install.ps1`：Host 头带非常规字符（空白 / 子分隔符 / 百分号编码等）的请求从「照拼」变成 400——经反代 / 改写 Host 的部署请配 `-external-url`；`/api/bootstrap` 的 `?port=` 不再接受非数字与越界值。
- 路径策略：经指向允许根之外的链接目录写入新文件从放行变成拒绝；黑名单开始对真实路径生效。
- 定时任务：规则 ID 已存在一律 409；ID 只允许字母数字与 `. _ -`、最长 64；非法 cron 表达式 400 不落库；省略 `enabled` = 启用（此前 = 禁用）。CLI `cron add --disabled` 改为显式写 `enabled:false`（新旧 Relay 都兼容）。
- `config set` 对不存在的文件从「新建」变成失败。
- 控制台的 `image` 字段只渲染内嵌位图 `data:` URL。
- CI 的 build-test 作业加 `actions/setup-node@v4`（node 20）：控制台核对测试需要 node。

### 验证

- **门禁**：Windows 全量 `go test ./... -count=1` 716 PASS + 1 SKIP，Linux（WSL）711 PASS + 8 SKIP（都是既有的 PowerShell 依赖用例），14 包全绿、`go vet` 干净；golangci-lint v2.12.2（与 CI 同版本，在按仓库原始字节导出的 LF 目录上跑）0 issues；跨平台编译 linux/amd64、linux/arm64、windows/amd64、windows/arm64、darwin/amd64、darwin/arm64 通过。CI 的测试步骤也原样跑过（`go test -race -count=1 -covermode=atomic -coverprofile=… ./...`，WSL + gcc）：14 包全绿、0 数据竞争，总覆盖率 51.6%（cmd/reins 29.5%、client 48.4%、agent 40.1%、relay 76.5%）。
- **每条修复都有修前红的测试**（新增 78 个，642 → 720）：
  - `relay/register_sanitize_test.go`：公开部署 Token 注册的 Agent 带着 HTML 能力 / ESC 主机名 / 300 字符版本 / 空键与双向覆盖符标签 → 清单与 `agent_online` 事件都只剩收敛后的内容（修前红 7 条断言）；直连地址形态与能力标记保留。
  - `relay/installbake_test.go`：13 种非法 Host 全部 400 且响应里不含其内容；4 种合法 Host 照常烘焙；ExternalURL / 部署 Token 含 `' $ "` 时烘焙成正确的单引号字面量（修前四条全红）；bootstrap 的 3 种合法 / 6 种非法参数。
  - `agent/filetransfer_integrity_test.go`：短摘要（完成路径 / 快路径）不 panic、失败后路径与会话释放、`.part` 删除、同路径立刻可重传；过大的 `.part` 被丢弃；等大的 `.part` 照常走快路径（回归）。`relay/transfer_upload_validation_test.go`（真 WS fake Agent 全链路）：5 种畸形摘要 400 且 Agent 收不到 init；64 位大写摘要 200 并以小写透传。
  - `executors/policy_symlink_test.go`：链接目录下的新文件被拒（含更深层级）；经链接访问已存在的文件仍被拒（回归）；允许根内层层不存在的新路径照常放行；真实路径命中黑名单的新文件被拒。
  - `relay/hardening3_test.go`：新规则不带 `enabled` 应启用并在 3 秒内触发；跨租户 / 同租户 / 全局 admin 重复 ID 均 409 且原规则不被改动；非法 ID 与非法表达式 400 且不落库；流式审计 / 离线排队 / viewer 一律拒绝 / 快结果不漏。
  - `client/stream_reliability_test.go`：六种流提前结束都能返回（修前 2 秒内都不返回）、大结果不截断（修前 stdout 被截成 0 字节）、长流不被客户端超时掐断、ctx 取消能返回。
  - `cmd/reins/`：假 Relay 夹具（按「方法 路径」分派 + 记录请求）+ 命令端到端（run 分派 / task run 的轮询·SSE·离线缓存·退出码 / agent list / task result·cancel / cron / revoke·enroll / batch / status / deploy / task stream / config set）。
- **四道常驻门禁**：
  - `relay/testdata/console_harness.js` + `TestConsoleAppSafeWithHostileData`：把 `app.js` 跑在带桩的 DOM 上，按真实使用路径喂恶意数据（Agent 清单、SSE 事件、上传响应、批量进度、任务历史、审计），对每一次 innerHTML 赋值做属性级解析——多出的标签 / 事件属性、没带引号的属性值、不是内嵌位图的 src、style 里的 `url(` 都算违规；另查取消按钮往返、重连后监听器齐全、同一任务只有一张卡片。原版 101 条违规，修后 0 条。没有 node 时跳过并写明原因。
  - `TestConsoleAppCopiesIdentical`：`relay/web`、`web/`、`console/web` 三份 `app.js` 与 `index.html` 逐字节相同（拷贝漂移即红）。
  - `agent/capabilities_test.go`：Agent 的能力标记逐项过 proto 白名单。
  - `relay/openapi_contract_test.go`：`deploy/openapi.yaml` 的路径键不重复，并与源码里注册的 `/api/` 路由按「方法 路径」双向对账（零依赖，按文件排版做结构扫描；在基线契约上报 3 类问题）。
- **真实组件实跑**（不是桩）：真浏览器 A/B——同一份核对脚本跑修前 / 修后两个 Relay 二进制，修前脚本执行、同一任务两张卡片、三条原始 JSON，修后都没有；烘焙后的整份安装脚本过真实 PowerShell 解析器（0 语法错误、含 `$` 的 Token 完好、旧写法同一个 Token 读出 `tokQSC`）；`config set` 的 sh 脚本在真实 bash 里跑（CI 的 Linux 与本机 Git Bash 都会执行）、PowerShell 脚本在真实 PowerShell 里跑（仅 Windows）。
- **真实回路**：仓内 verify 技能 doctor → launch（`-token` 生产模式的真 relay + 前台模式的真 agent）→ probe all（6 断言全 PASS）→ cleanup。另拿真二进制核对了本轮的几个面：真 agent 注册后的能力清单里 `shell` / `xfer_offset` / `update_dl` 都在；7 种恶意 Host 头全部 400、3 种合法照常烘焙且三个值都在单引号里；`/api/bootstrap` 的非法参数 400 并指明是哪个参数；定时任务不带 `enabled` 即启用、同 ID 再提交 409 且原规则未被改动、非法表达式 / ID 400；畸形 sha256 400。
- **控制台流程在真浏览器 + 真 Agent 上 27/27**：与套件 `e2e/cases/01-console-token-flow` 的步骤逐条对应（token 引导、SSE 连接、侧栏 Agent、四 Tab、UI 提交 powershell 任务真执行、结果流、任务历史展开、审计展开），外加「同一任务只有一张卡片」「完成后的卡片不带取消按钮」「hash chain 衔接（页内带凭证 fetch，真断言）」「零未捕获 JS 错误」。没有经 e2e-fusion 平台跑，原因见下一节。
- **这一轮的 lint 教训**：新增代码在 golangci-lint v2.12.2 下有 11 条问题（3 处无效赋值 + 8 条 staticcheck），在收尾时才跑出来。本机工作树是 CRLF 检出，格式化器会把每个文件都报一遍（256 条全是噪声）——要按仓库原始字节导出后再跑，且 `git archive` 默认会按本机的 `core.autocrlf=true` 把输出转回 CRLF，得显式关掉。

### 未验证 / 未做（如实）

- 控制台套件没有经 e2e-fusion 平台跑：平台的进程驱动器用 `detached: true` 起 relay / agent（子进程没有控制台），而 Agent 给自己的子进程只设 `CREATE_NEW_PROCESS_GROUP`——桌面上这样跑，UI 提交的 powershell 任务会新开可见窗口。按标志位推断、未实测（实测就得弹一次窗）。套件第 9 步（hash chain）的 async 脚本交给平台 `waitForCondition` 是空转的，本 PR 没动它。
- 其余运维命令（service / proc / net / logs / find / snapshot / watch / tag / sync）里同样用 `'%s'` 拼 PowerShell / shell 字符串，值里带单引号会出错——属于同一类，这一轮没动。
- 控制台没有加 CSP，`index.html` 里仍有静态内联事件处理器——会改加载方式，留给所有者定。
- `cmd/reins-mcp`、proto 的其余消息、Agent 控制面 / sessions / tunnel / win32 这一轮没有深审。
- `config set` 对「非 CJK 代码页机器上的 ANSI 配置」是按本机代码页 936 的实测外推，没有在别的代码页上量。
- 真实浏览器 A/B 只跑了无头 Chromium；别的内核没跑。
- 用伪造 task_id 回流进度帧这条路 Relay 本来就丢（11-24 租户加固），这一轮确认过、不是这一轮修的。

## [未发布] — 2026-12-03 修复 reins-mcp tools/list 的 `"required":null`（Glama 构建检查实测拒收）

### 修复

- **协议层不合规**：零必填参数的工具（`reins_list_agents` / `reins_status` / `reins_task_list` / `reins_cron_list` / `reins_list_relay_tools` 共 5 个）的 `inputSchema.required` 被序列化成 `null`——`cmd/reins-mcp/tools.go` 的 `schema()` 把 Go 零值 nil slice 直接放进结果 map。MCP 规范里 `required` 是字符串数组（可缺省）；TypeScript SDK 1.32 的 zod 校验对 `null` 直接拒收（`MCP error -32603: Invalid result for tools/list, path tools.0.inputSchema.required`）。修法：`len(required) > 0` 才写键，无必填不带键。
- **发现路径**：Glama 收录页的 Dockerfile 构建检查（2026-12-03 首次跑通，镜像构建 41.1s 成功、服务器启动、mcp-proxy 握手成功）在 introspection 阶段以该错误失败——这是第一个用「TS SDK 真客户端 + zod 校验」逐字段校验 tools/list 的消费方；仓内 83 个测试与 CI 的 `docker-mcp` introspection 检查都只查了键存在性，`null` 形状从眼皮底下过去。
- **门禁补齐**：`cmd/reins-mcp` 新增 `TestMCPToolsListRequiredSchema`（对着线上 JSON 字节断言：不含 `"required":null`、有必填工具仍带数组 `required`、无空数组写法）；`e2e/mcp-image/check.cjs` 的 tools/list 断言同步补上 `required` 必须是字符串数组的检查——CI `docker-mcp` 从此对这类形状回归红。

## [未发布] — 2026-12-01 Glama 收录收尾（`glama.json` 维护者声明 + README 徽章）

### 新增

- 仓库根目录加 `glama.json`，把 `V-T-V` 与 `ModeYapu` 列为 Glama 上的维护者。
- 两个 README 的徽章栏加 Glama 徽章（`glama.ai/mcp/servers/V-T-V/reins/badges/score.svg`）。awesome-mcp-servers 的维护者要求收录的仓库在 README 里回链 Glama 的收录页，并在 PR 里说明。
- 背景：Glama 收录页 <https://glama.ai/mcp/servers/V-T-V/reins> 已于 2026-12-01 提交（这是 [awesome-mcp-servers#20431](https://github.com/punkpeye/awesome-mcp-servers/pull/20431) 的唯一卡点）。Glama 的管理页——指定构建用的 Dockerfile（本仓库有三个：`Dockerfile.mcp` 才是 MCP 服务器）、读构建日志、看分析数据——只对仓库所有者或 `glama.json` 里列出的账号开放，仅有协作者写权限不够。`ModeYapu` 是仓库的写权限协作者（同日添加），用于完成这次收录。
- `glama.json` 的规范只有一个字段（`maintainers`，GitHub 用户名数组），见 <https://glama.ai/mcp/schemas/server.json>。
## [未发布] — 2026-12-01 覆盖率上传 Coveralls（awesome-go 投稿的前置）

### 变更

- CI 的测试步骤把覆盖率落成 profile 文件（`-covermode=atomic -coverprofile=coverage.out`，atomic 是配合 `-race` 的推荐写法），并上传到 Coveralls；两个 README 的徽章栏加 Coverage Status。
- 为什么：给 [awesome-go](https://github.com/avelino/awesome-go) 投稿时，它的自动检查会从 PR 正文里取覆盖率服务链接（coveralls.io 或 codecov.io）并检查可达，缺了打 `needs-coverage` 标签。此前 CI 算了覆盖率但没上传到任何服务。顺带的好处是覆盖率从此有处可查。
- 公开仓库用 GitHub Actions 自带的令牌即可上传，没有申请也不需要任何 Coveralls 的 token；上传步骤设了 `continue-on-error`，Coveralls 自己出故障时不拖红 CI。

### 验证

- 见本 PR 的 CI 实跑与 `https://coveralls.io/github/V-T-V/reins`。

## [未发布] — 2026-11-30 v5.0.0 发版收尾（发版脚本两处缺陷 + bootstrap / install.ps1 端口推导漏修 + goreleaser 配置迁移 + 版本号同步）

v5.0.0 已于 2026-11-30 发布：tag `v5.0.0` → f17bfde（annotated，message 是由 CHANGELOG 各 `[未发布]` 节生成的发版说明 + 四个交付包的 SHA256），Release「reins 5.0.0」含 22 个包 + 22 个 SBOM + `checksums.txt`，并标记为 Latest。本节记发版当天在发版链路上发现并修掉的问题，以及只能在 tag 之后做的版本号同步——**都不在 v5.0.0 的产物里**。

### 发布过程与验证

- **资产完整性**：`checksums.txt` 里 44 个文件的构建时哈希与 GitHub 服务端保存的 sha256 摘要逐条相等（44/44）——不把 67 MB 全部下载下来，也能证明线上资产与构建产物逐字节一致；已下载的 9 个文件本地重算全对。
- **运行冒烟**（发布前，用 Release 附件里的二进制）：Windows CLI `reins version` → `reins 5.0.0`；Windows MCP Server 跑完整的 introspection 会话通过（`reins-mcp@5.0.0`，14 个工具）；Windows Agent `-h` 正常；Linux Relay 在 WSL 里 loopback 真启动——`/healthz` 200、无凭据 401（错误体与 e2e 契约逐字一致）、带凭据 200、启动日志里 token 显示为 `***`，并带着 v5.0.0 的启动校验（无租户的 `:operator:` 凭据、缺证书的 `-mtls` 都拒绝启动，报错不回显 secret）。
- **未验证**：darwin / arm64 的发布二进制没有运行环境，只验证了哈希；容器镜像没有拉取过（本机无 Docker，gh 令牌没有 `read:packages`），只有工作流日志里的推送记录。

### 修复（发版链路：`scripts/release-tag.ps1` 首次真用 `-Apply`）

- **两处缺陷**（dry-run 走不到打 tag 的分支，此前只跑过 dry-run）：
  1. 喂给 `git tag -F` 的 notes 文件带 UTF-8 BOM，BOM 原样进入 tag message 首行（GBK 控制台里 `git tag -n1` 显示成「锘縭eins」）；
  2. `git tag` 默认 `--cleanup=strip` 把以 `#` 开头的行当注释删除——notes 里的 Markdown 标题（升级须知、各节标题、产物校验和）全部丢失，正文首尾相接。dry-run 打印到屏幕的是完整 notes，所以看不出来。
- **修法**：喂给 git 的是「无 BOM + LF 行尾」的副本并显式 `--cleanup=verbatim`；打完把 tag 对象经 `StandardOutput.BaseStream` 读回原始字节，与副本逐字节比对，不一致就删除刚打的本地 tag 并以非零退出。
- v5.0.0 的 tag 是修复后重打的；带 BOM、丢标题的两个中间版本只在本地存在过，从未推送。
- 临时仓验证：修好的脚本打出的 message 与 notes 逐字节一致（41620 字节 = 降级前的 41587 + 33 个 `#`）；去掉 `--cleanup=verbatim` 的变异体被读回校验拦下（tag 里 39895 字节 / notes 41620 字节），tag 被删除、退出码 1。
- notes 里节内的小标题跟着降一级（`###` → `####`，代码围栏内的行不动）：节标题已降为 `###`，小标题不降就与节标题同级。v5.0.0 的 tag message 是修复前生成的，小标题与节标题同级；Release 页面正文已按正确层级整理。

### 修复（bootstrap / install.ps1 的端口推导：10-27 漏修的两处）

- 发版冒烟时用 `-addr 127.0.0.1:17790` 启动 v5.0.0 的 Linux Relay，`/api/bootstrap` 给出的 `server_url` 是 `http://<本机 IP>:127.0.0.1:17790`。原因：`handleBootstrap` 与 `/install.ps1` 烘焙的兜底分支（`externalURLs`）各写了一遍 `strings.TrimPrefix(cfg.Addr, ":")` 取端口，只认 `:7780` 形态。同一个 bug 10-27 在启动横幅上冒烟逮住过一次，当时加了 `addrPort`（`relay/quickstart.go`）并配了测试，但同款的另外两处没有一起改。
- 修法：两处改用已有的 `addrPort`。`":7780"`、`"127.0.0.1:7780"`、`"0.0.0.0:9000"`、`"[::]:7780"`、`"localhost:17890"` 都取对端口。
- 测试（先红后绿）：`TestBootstrapListenAddrForms`（5 种写法 × server_url / relay_url，经真实 HTTP）与 `TestInstallScriptHostlessRequestUsesListenPort`（3 种写法 × 两个 URL，不带 Host 的请求）。修复前带主机名的写法全部报「不是合法 URL」或端口不对，`":7780"` 对照通过；修复后全绿。测试 639 → 641。
- 影响：默认的 `-addr :7780`、容器镜像、compose、systemd 单元、Helm 都不受影响；受影响的是 `-addr` 带主机名又没配 `-external-url` 的部署——DEPLOYMENT.md「方式 B」里的 `-addr 127.0.0.1:7780` 就是这种写法。
- DEPLOYMENT.md 随修复更正两处：
  - 第 6 节（Nginx + HTTPS）补上 `-external-url https://your-domain.com/rmm`。nginx 以 `/rmm/` 前缀反代，转发给 Relay 的请求只带主机名、不带前缀——不配这个参数时，bootstrap 的一行安装命令与 `/install.ps1` 烘焙出来的地址都不是对外可达的那个。文档此前完全没有提到这个参数。
  - 「方式 B」里 `curl /healthz` 的预期输出：不带凭据时是 `{"status":"ok"}`；原文写的 `{"relay":"ok","store":"ok"}` 是带凭据时的形状。

### goreleaser 配置迁移 + CI 预检

- `.goreleaser.yaml`：`archives[].builds` → `ids`，`format_overrides[].format` → `formats`。goreleaser v2.20.3 已把这两个属性标记为 deprecated：`release` 只告警、照常构建（v5.0.0 的 Release 工作流就是这样跑过的，产物不受影响），`check` 则直接失败。
- CI `build-test` 增加 `goreleaser check`：Release 工作流用的 goreleaser 是 `latest`，配置是否仍被最新版接受此前没有任何门禁——这次是发版前手动跑 `check` 才发现的。

### 版本号同步（只能在 tag 之后做）

- CHANGELOG：v4.9.2 之后的 8 个 `[未发布]` 节并为一个 `[v5.0.0]` 节，原节标题降为 `###`、节内小标题降为 `####`。改写用脚本完成并做了往返核对（标题降级可逆，其余行逐字节不变）。11-13 节标题里的「（工作区待审）」去掉——已随版发布。
- AGENTS.md 的版本口径 `(v4.9.2)` → `(v5.0.0)`；落地页下载按钮、`docs/mcp.md` 构建示例、`BENCHMARK.md` 指向的 CHANGELOG 节。

### 发版时发现、不在这个版本里的问题

- **镜像包是私有的**：Release 工作流把 `ghcr.io/v-t-v/reins-relay` / `reins-agent` 推到 ghcr.io，但两个 package 的可见性是 Private——匿名读清单 403（对照：公开 package 匿名 200），`docker pull` 需要登录和读权限。要公开须所有者在 GitHub Packages 设置里改可见性。Release 正文因此不列镜像。
- `deploy/helm/reins/values.yaml` 的默认镜像是 `ghcr.io/qiushichang/reins-relay:2.2.0`（chart 版本 2.2.0）——改名前的旧地址，早已失效。

### 验证

- `scripts/check-docs.sh` 通过；`goreleaser check`（v2.20.3）通过；`.github/workflows/ci.yml` 与 `.goreleaser.yaml` 可解析；`release-tag.ps1` 通过 PowerShell 语法解析，并在临时仓里跑过上面两组对照。
- bootstrap / install.ps1 修复：`go test ./... -count=1` 14 包全绿；`check-docs.sh` 四项 ok（README 徽章 641）。

## [v5.0.0] — 2026-11-30 租户隔离加固(凭据绑定身份 + 对象级授权)+ MCP Server 镜像;含 v4.9.2 之后的全部轮次(11-13 ~ 11-29)

### v5.0.0 升级须知（从 v4.9.2 升级先看这里）

本版包含租户隔离的两轮加固（见下面两节）与 MCP Server 镜像。**以下变更会让旧配置或旧用法失效**，升级前逐条核对；单组织自托管（只有一条 admin token）同样受第 1、2、9 条影响。

#### 为什么建议升级

v4.9.2 及更早版本在**共享 Relay**上没有真正的隔离：知道共享 secret 的人可以自称任意租户 / admin，也没有对象级授权（知道 `agent_id` / `task_id` 就能跨租户操作）。用多凭据部署的请优先升级；只用一条 admin token 的部署不涉及租户问题，但同样受益于启动校验与日志脱敏（此前启动日志会把凭据明文写出）。完整的信任模型与仍然存在的边界见 [SECURITY.md](SECURITY.md)。

#### 凭据配置（`-token` / `REINS_RELAY_TOKEN`）启动即校验，以下写法现在直接拒绝启动

- 含逗号的旧式单 token——逗号现在是凭据分隔符，请更换（不能靠转义保留）。
- secret 含空格或控制字符。
- 含两个冒号的旧式单 token 会被解析成 `tenant:role:secret`，角色名不合法时报错；恰好形如 `x:admin:y` 的会被当成租户 `x` 的 admin 凭据。
- 多凭据列表里：裸 secret（全局 admin 必须写 `:admin:secret`）、空 secret、无租户的 `:operator:` / `:viewer:`（它们是跨租户范围，不受支持）、列表内 secret 含冒号、两条凭据复用同一 secret。
- 单凭据 `tenant:role:secret` 部署下，省略前缀出示裸 secret 得到的不再是 admin——需要 admin 请单独配一条 admin 凭据。

报错只报凭据标签（如 `acme:operator:***`），不回显 secret；secret 短于 8 字符只告警。

#### 其它行为变更

- **`-mtls` 必须同时配 `-tls-cert` / `-tls-key`**，否则拒绝启动（此前静默退回明文 HTTP，而 `/agent` 因 CA 已加载完全跳过鉴权）。
- **viewer 凭据不能接入 Agent 通道**（`/agent` 握手 403），也不能执行任何写操作；只能读、提交 `monitor` 任务。
- **operator 不再能**调用 `/api/updates/upload|apply`，也不能经批量 / DAG / cron / 流式任务下发 `power` / `update` 类型。
- **租户级 admin**（`tenant:admin:s`）的 admin 动作只对自己租户内的对象有效：不能上传更新包（更新仓库是全 Relay 共享的）、不能解绑 Agent、不能操作别家的 Agent / 任务 / 凭据。
- **Agent 归属在首次注册时绑定并持久化**：其它租户、部署 Token 不能再注册已绑定的 `agent_id`，租户凭据也不能认领 admin 域已接入的 Agent。机器转手或绑错时，用全局 admin 调 `POST /api/agents/unbind`（`GET /api/agents/bindings` 可枚举）。全局 admin 不能顶掉正在线的非 admin 连接。
- **HTTP 语义**：跨租户取消任务返回 404；同一个 `task_id` 重复提交返回 409（此前会覆盖已有记录）；取消时 `agent_id` 与任务记录不符返回 400；更新包 `version` 只接受字母数字与 `. _ -`。
- **部署 Token**（`-install-token`）只能注册新 Agent、重连它注册过的 Agent、按 `agent_id` 单机探活；`GET /api/agents` 不带 `agent_id` 返回 403（此前返回全局清单）。`install.ps1` 已适配。
- **`GET /api/bootstrap` 只回显调用者自己的凭据**（此前回显整串 `-token`）。给租户装机器要把该租户的凭据写进 Agent 配置；配了 `-install-token` 时 bootstrap 给出的是零参数安装命令，装出来的 Agent 落在 admin 域。
- **离线排队任务现在真正落盘**并在 Agent 上线后执行（此前返回 202「已缓存」但任务从未落盘）；没有过期时间，不需要的请显式取消。
- Agent 回传的结果只接受目标为本 Agent 的任务；未注册的连接发的帧一律丢弃。

#### 升级步骤

1. 先看上面的凭据规则，必要时改 `-token`，再用新二进制启动——启动失败会说明是哪一条凭据标签有问题。
2. 配了 `-mtls` 的确认证书路径仍然有效。
3. 核对 HTTP 语义变化对自己脚本的影响（尤其是重复使用 `task_id` 的自动化）。
4. 升级后让存量 Agent 重连一次：归属绑定在首次注册时写入，尚未重连的 admin 域 Agent 在此之前仍未绑定（见 SECURITY.md「Known limits」）。
5. 持有 viewer / operator 凭据的同事需要知道自己的权限变了。

### 2026-11-29 MCP Server 镜像(`Dockerfile.mcp`)+ CI introspection 检查

MCP 目录站点(Glama 等)收录时要求仓库里有一份能把服务以 stdio 形态跑起来的 Dockerfile,由站点自己构建、启动、投递 introspection 请求。此前仓库只有 Relay 与 Agent 的 Dockerfile,没有 MCP Server 的。

#### 新增

- **`Dockerfile.mcp`**:两阶段构建(`golang:1.26-alpine` → `alpine:3.22`),`CGO_ENABLED=0` 静态二进制,非 root 用户运行,`ENTRYPOINT` 即 `reins-mcp`(不监听端口,stdio 即协议通道)。版本号走构建参数 `REINS_MCP_VERSION`(默认 `dev`)——`.git/` 在 `.dockerignore` 里,构建阶段取不到 `git describe`。
- **CI `docker-mcp` 任务**:真的 `docker build`,再把 `e2e/mcp-image/introspect.jsonl`(`initialize` / `initialized` 通知 / 三个 list / 一次 `tools/call`)喂进容器,用 `e2e/mcp-image/check.cjs` 断言——stdout 恰 5 条带 id 的 JSON-RPC 响应、`initialize` 带 `protocolVersion` + `serverInfo.name`、`tools/list` 非空且每个工具 `name` / `description` / `inputSchema` 齐全、`resources/list` 与 `prompts/list` 以数组应答、无 Relay 时 `tools/call` 以 `isError:true` 或 JSON-RPC error 作答、stderr 无崩溃迹象。断言脚本零第三方依赖。
- `docs/mcp.md`「Docker」节:构建 / 运行、`-i` 必带、容器内 `host.docker.internal` 的含义、在 Claude Desktop 配置里直接用容器。

#### 变更

- **`reins-mcp` 的 `resources/list` / `prompts/list` 回空数组**(`{"resources":[]}` / `{"prompts":[]}`),不再回 `-32601 method not found`。目录站点的 introspection 会把三个 list 逐个调一遍;回 `-32601` 虽然合规,却把「检查能不能过」押在对方实现如何处理 method not found 上。`initialize` 的 `capabilities` 仍只声明 `tools`。原 `TestMCPPingAndUnknownMethod` 改为 `TestMCPProtocolBasics`(未知方法样本换成 `no/such_method`;没有新增 `func Test`,README 徽章口径不变)。

#### 其他

- `.dockerignore` 补两类规则:
  - 本地产物与测试用大文件——`*.bin` / `*.test.exe` / `dist/` / `deploy-out/` / `dl/` / `.zcode/`,三个 Dockerfile 的 Go 构建与 `go:embed` 都用不到,本机构建上下文因此多出 GB 级;
  - 本机凭据与配置——`.env` / `config.json` / `*.pem` / `*.key`(仅仓库根目录下)。构建上下文会整体发给 Docker daemon,用远程 builder 即外发。

#### 验证

- 本机没有 Docker,镜像构建与容器内 introspection 由 CI 的 `docker-mcp` 任务验证。本地侧:按 `.dockerignore` 规则裁出约 330 个文件的构建上下文,用 Dockerfile 同样的参数交叉编译出静态二进制,在 WSL 干净环境(`env -i`)下跑 `introspect.jsonl`,`check.cjs` 通过(14 个工具,三个 list 全部应答,无 Relay 的 `tools/call` 回 `isError`)。
- `check.cjs` 变异守护:用真会话派生 15 个坏输出——缺响应 / stdout 混入日志 / 通知回包 / 重复 id / 调用被答成成功 / 空工具表 / 缺 `inputSchema` / 缺 `serverInfo` / `resources/list` 回 `-32601` / 缺 `prompts` 键 / `resources` 为 null / `prompts` 为对象 / stderr 崩溃迹象 / 空 stdout——全部被拒;真会话通过;缺参数退出码 2。
- `resources/list` 红绿锚定:旧 `main.go` 上新测试报 `-32601 method not found: resources/list` 失败,改后 `cmd/reins-mcp` 8 个测试全过。
- 如实边界:CI 断言的是「不配 Relay 也能启动并应答 introspection」,不覆盖容器内连接真实 Relay 的工具调用。Glama 的构建 / 检查流程没有公开到能逐条对齐的程度——其方法页只说明用的是「维护者签入仓库的 Dockerfile,或 Glama 推断的 Dockerfile」,镜像在隔离的 microVM 里跑三个 list——本镜像按这几点准备,是否收录以站点的实际结果为准。

#### 审查后补充(合并前独立审查:可合并,两处应修)

- **`.dockerignore` 的凭据规则改为递归**(`**/.env` / `**/.env.*` / `**/*.local.json` / `**/*.pem` / `**/*.key`):此前只挡仓库根目录,`.gitignore` 里列为「本地配置(含 token/key)」的 `*.local.json`、`.env.local` 照样进构建上下文。最终镜像只 COPY 二进制,不受影响;但上下文会整体发给 Docker daemon 并留在 builder 层缓存里。
- **镜像平台与二进制一致**:构建阶段 `FROM --platform=$BUILDPLATFORM`,交叉编译目标由 `TARGETOS` / `TARGETARCH` 决定(buildx 自动注入;经典 `docker build` 回退 `linux/amd64`)。此前 `GOARCH=amd64` 写死,在 arm64 主机上不带 `--platform` 构建会得到「平台标签 linux/arm64、里面是 x86-64 二进制」的镜像——交给目录站点在自己的基础设施上构建,架构未知。需要 BuildKit(Docker 23+ 默认启用);CI 只在 amd64 runner 上验证过。
- `resources/templates/list` 也回空数组(与另两个 list 同理);introspection 输入增为七行、六条响应,断言同步。
- CI:`docker run` 带 `--network none`(introspection 不需要网络);`timeout -k 5 30`;失败路径也打印容器的 stdout / stderr(此前 `set -e` 在非零退出时直接终止,两份输出文件都不打印)。
- `TestMCPProtocolBasics` 对 JSON 往返后的形状断言(不再耦合 `[]any` 这个实现类型)。
- `docs/mcp.md`:多行构建命令注明仅限 POSIX shell,补 PowerShell / cmd 的单行写法;对第三方检查流程的表述由「用的就是这一点」改为「通常要求」。
- 验证:本地按 Dockerfile 参数交叉编译 + WSL `env -i` 跑新的 `introspect.jsonl`,`check.cjs` 通过(`tools=14; resources=0 prompts=0 templates=0`);变异守护 16 个坏输出全部被拒(新增 `templates/list` 回 `-32601`、`templates` 为对象两例);`cmd/reins-mcp` 8 个测试全过。

### 2026-11-29 合并前深度审查的第二轮加固

对 2026-11-24 那一轮租户隔离加固做了合并前审查:四路独立只读审查 + 13 组探针在真实 HTTP / WebSocket / bbolt 栈上以攻击者身份逐条实测 + 把 95 处守卫逐个失效跑验收测试(35 处无测试变红)。查出 5 条严重、十余条重要问题,**全部先实测复现再修**。回归 `relay/tenant_hardening2_test.go`(29 个测试):在修复前的 `de7e348` 上 19 个失败,修复后全绿。

#### 严重(合并前必须修)

- **未注册的 Agent 连接可向全租户注入事件、伪造任务结果**。握手后不发 `register` 直接发 `shell_output` / `shell_close` / `task_result`,别租户的控制台原样收到、受害任务的结果被替换——只读 viewer 乃至烘焙在公开 `install.ps1` 里的部署 Token 都能做。现在注册前的帧一律丢弃;`task_result` / `task_ack` / `task_nack` / `task_progress` 只接受目标为本连接注册 Agent 的任务(此前任何 Agent 连接——租户 operator 自己就能起一条——可以给别家任务回伪造结果、覆盖已完成任务的输出);心跳只作用于本连接的 Agent(此前按载荷里自报的 `agent_id` 更新注册表);SSE 对租户不投空 `AgentID` 的事件。
- **admin 域的 Agent 可被任意租户凭据认领、顶替,且不可逆**。只有租户凭据注册的 Agent 才落绑定,全局 admin 凭据 / 部署 Token / 仅证书注册的全部机器永远「未绑定」:任何租户凭据(含 viewer)注册同一个 ID 即可接走 admin 下发的任务并回假结果;用部署 Token 装的真机被认领一次后永久被拒。现在多租户部署下**任何身份首次注册都落绑定**,admin 域按凭据类别区分(`@admin` / `@mtls` / 部署 Token)且互不通用——公开部署 Token 也不能顶替 admin 凭据接入的 Agent。单 admin 部署不写绑定,行为不变。
- **全局 `:viewer:` / `:operator:` 被当作 admin**:注册入口的 `adminCred` 只看「租户为空」不看角色,一个只读的全局 viewer 能注册任意租户**已绑定**的 Agent,租户随即被锁在自己的 Agent 之外(给自己的 Agent 下发任务得 403)。现在只认全局 admin;viewer 不能接入 Agent 通道(握手 403);admin 不得顶掉在线的非 admin 连接;注册表条目的租户以绑定为准。
- **数据面连接不校验归属**:任何有效凭据或公开部署 Token 连 `/agent?data=N` 发 `data_join` 即可挂进任意在线 Agent 的传输池。实测受害者上传 300031 字节返回 200,全部字节写到攻击者连接,真 Agent 收到 0 帧。现在数据面连接须与主连接同凭据类别、同租户。
- **更新包 `version` 可带路径**:`POST /api/updates/upload?version=..\..\x` 把 `.exe` 写到仓库目录之外(包括公开下发、被 `install.ps1` 无校验下载执行的 `/dl/`),下载端点同理可读主机上任意 `.exe`。现在 `version` 白名单 `[A-Za-z0-9._-]`;上传再收窄到**全局 admin**(租户级 admin 的角色虽是 admin,但更新仓库是全 Relay 共享的)。
- **空 secret 条目通过启动校验**:`:admin:` 这类手滑条目被接受后,出示 `x:y:` 时 Secret 段也是空串、常量时间比较相等——等于一条谁都能用的全局 admin。现在空 secret、凭据列表为空一律启动 Fatal;匹配环节对空出示串也直接拒。

#### 重要

- **以 `task_id` 为键的写操作以存储记录为准**:此前取消任务校验的是请求体自带的 `agent_id`、改状态却用自带的 `task_id`——填自己的 agent + 他人的 task_id 即可取消别家任务;`SaveTask` 无条件覆盖,用他人的 task_id 提交一次就把对方记录划进自己租户、随后读到对方的任务输出。现在跨租户取消 404、`agent_id` 须与记录相符(否则 400)、同 `task_id` 再提交 409;`/api/tasks/stream` 的事件匹配加上报 Agent。
- **高危任务类型(`power` / `update`)的 admin 门槛覆盖全部入口**:此前只有 `POST /api/tasks` 检查,同步批量、异步批量、DAG 节点、cron、stream 五个入口对 operator 放行(Agent 实际收到 update / power 任务)。脚本库运行此前也绕过 Relay 命令策略。
- **`DELETE /api/secrets/{ref}` 无归属、无审计**:租户级 admin 按 ref 可删任何租户的 secret。
- **异步批量的任务落盘不带 Tenant / Submitted**:租户查不到自己的任务,这些任务也不在投递中央闸的范围内。
- **审计归属不全**:35 处审计条目有 14 处没带操作者——文件上传/下载、直连票据、更新包上传、全部策略拦截事件。`task_result` 现在带任务的租户(租户在自己的审计里看得到任务结果)。
- **`install.ps1` 零参数部署回归**:2026-11-24 那一轮写的「已适配」只对带 `-AgentId` 的分支成立;预检不带 `agent_id` 得 403、上线确认立即返回无权限,主推的零参数路径永远到不了成功横幅。现在部署 Token 下从 Agent 的 `config.json` 读出生成的 `agent_id` 再单机探活;读不到时给「部署完成、未能自动确认上线」而不是五条排查步骤。
- **启动失败报错回显凭据原文**:2026-11-24 那一轮引导的迁移写法「旧 secret,新条目」正好触发,旧 admin secret 被写进日志。现在报错只报凭据标签。横幅与 `Config.String()` 也不再回显 token 前缀(短 secret 等于整串)。
- **`-mtls` 没配证书时退回明文 HTTP,而 `/agent` 因 CA 已加载完全跳过鉴权**;`Config.Validate()` 从未被启动路径调用。现在启动即校验(`-mtls` 缺证书拒绝启动);短 secret 只告警不阻断。
- **无租户的 `:operator:` / `:viewer:` 是跨租户凭据**:`operator` 能看到全部 Agent / 任务 / 审计,经审计里的 ref 读出任意租户的 secret 明文,对任意 Agent 开 shell。现在启动即拒:租户用户一律写 `tenant:role:secret`。
- **绑定只增不删**:绑错租户、机器转手只能停机手改 bbolt。新增 `GET /api/agents/bindings`(枚举)与 `POST /api/agents/unbind`(解除),仅全局 admin。
- **agent ID 无字符校验 + CEF/Syslog 只转义 Detail**:注册一个含 `|` 或换行的 ID 就能往 SIEM 的全局导出里塞伪造记录。现在注册时校验(字母数字与 `-_.:@`,≤128 字符),导出全字段转义。
- 隧道四个端点此前完全没有审计(补 open / close)。

#### 行为变更

- `viewer` 凭据不能接入 `/agent`(握手 403);租户级 admin 不能上传更新包、不能解绑。
- 跨租户取消任务 404(原 403);同 `task_id` 重复提交 409;取消时 `agent_id` 与任务记录不符 400。
- 以下配置启动即 Fatal:空 secret 条目、凭据列表为空、无租户的 `operator` / `viewer`、列表里含冒号的 secret、`-mtls` 缺证书。
- 含空格或含两个冒号的**旧式单 token** 升级后启动即 Fatal(空格规则本就适用于单凭据,此前未在行为变更里写明;请更换)。
- `power.restart` 这条没有任何端点使用的禁用项删除(电源操作统一由 `power.shutdown` 把关)。
- 审计新增事件:`task_frame_rejected`、`data_join_rejected`、`secret_deleted`、`tunnel_opened` / `tunnel_closed`、`agent_unbound`。

#### 仍然存在的边界(SECURITY.md「Known limits」)

- 升级后尚未重连的存量 admin 域 Agent,在首次重连前仍未绑定。
- 审计链无外部锚点:截尾后重启、整体替换发现不了。
- 没有运行期禁用组织的 HTTP 接口。
- Windows 上 `Acme` 与 `acme` 两个租户共用脚本库目录。

#### 验证

- `go test ./... -count=1` 14 包全绿:634 PASS + 1 既有 SKIP(函数口径 610 → 639);`go test -race` relay + taskstore 零竞争;`go vet ./...` 干净;golangci-lint v2.12.2 对 relay / taskstore 0 issues(本机 CRLF 检出造成的 gofmt 假红除外);`scripts/check-docs.sh` 四项 ok。
- 红绿锚定:新回归测试在修复前的 `de7e348` 上 19 / 29 失败(其余 10 个是给变异实验暴露的缺口补的守卫,旧代码本就通过)。
- 变异实验重跑:修复后的树上 113 个变异体(每处租户 / 归属 / 角色守卫逐个失效)。第一轮暴露的 15 处真实缺口现已全部有断言,并逐处做了定向验证(关掉守卫 → 对应测试变红);定向验证还逮出两例「因别的原因碰巧同码」的断言——电源端点的跨租户 403 原先来自 `power_allowed` 标签白名单而不是归属检查(换成带标签的目标 Agent),越界下载的 404 原先只是文件碰巧不存在(先把文件真实放到越界位置再断言)。仍存活的变异体均为等价变异(日志行、空值防护、被后一道检查兜住的双保险),逐条核对过。
- 真实二进制回路(第二轮之后重跑,单凭据旧格式部署):仓内 verify 技能 6/6——Relay 在启动校验接入后正常启动、`/healthz` 深浅双形状、错 token 401 错误体逐字段、Agent 经反向 WS 上线、真实 PowerShell 任务执行、审计链衔接;Relay 自己的日志与启动横幅里 token 为 `***`(0 处出现)。多凭据真实实例(第一轮的 37/37)本轮没有重跑,多租户路径由回归测试在真实 HTTP / WS / bbolt 栈上覆盖。

### 2026-11-24 租户隔离加固(凭据绑定身份 + 对象级授权)

起因:一次外部只读安全审查(针对 `d739e85`)的结论——**共享 Relay 的租户隔离没有贯穿实际接口**。本条把隔离做成真的,并如实列出顺带修掉的既有缺陷。信任模型的权威表述见 [SECURITY.md](SECURITY.md)。

#### 变更前的问题(源码确认,验收测试在旧代码上逐条跑红)

- **凭据与身份脱钩(P0)**:`authorize` 只比较 secret,tenant/role 取请求方**自称**的前缀。知道共享 secret 的低权限用户省略前缀即得全局 admin(旧代码上裸 secret 调 `secret.put` 返回 201)。
- **cookie 路径恒 admin(P1)**:角色守卫只读 Authorization 头,经 cookie 过鉴权的请求一律被当成 admin。
- **对象级授权缺席(P0)**:Agent 清单全局可见;任务详情/历史、取消、批量与 DAG 的目标解析都没有归属校验。
- **审计查询/导出/SSE 跨租户可见(P1)**;**Secret 引用无归属校验**,部署 Token 可拉全局 Agent 清单。
- 角色矩阵形同虚设:只有 6 个端点调用 `CanPerform`,viewer 能开 shell、建 cron,`/api/updates/apply` 绕过 update.push。

#### 安全

- **凭据绑定身份**:Relay 维护「凭据 → 固定身份」索引,身份一律取服务端配置条目;出示时的前缀不参与判定。Bearer 与 cookie 走同一套鉴权与授权(cookie 补 URL 解码)。
- **多凭据**:`-token` 支持逗号分隔列表。**语法无歧义**:不含逗号 = 单凭据(旧格式纯 secret 行为不变);含逗号 = 列表,**每条必须写全** `[:tenant:]role:secret`,全局 admin 写 `:admin:secret`。角色/租户 ID 非法、secret 复用、列表里出现裸条目 → 启动即报错。
- **Agent 归属由服务端维护**:注册时按连接凭据写入并持久化(`agent_tenants`)。自报标签(含 `tenant` 标签)只是展示数据。其它租户、部署 Token、仅证书的连接都**不能顶替**已绑定的 agent ID(否则顶替者可接走缓存任务)。
- **对象级授权**覆盖:Agent 清单、任务(下发/详情/列表/取消/流式)、同步与异步批量、DAG(提交/列表/状态)、shell、传输(含直连票据)、隧道、自更新、脚本库(按租户分命名空间)、cron(派生任务继承租户)、智能调度、电源、审计查询与导出、SSE 事件流、Secret、签发注册令牌、吊销证书。拒绝码约定:动作 403、详情 404、列表直接滤掉。
- **投递中央闸**:租户任务只经同租户连接投递——全部 11 条投递路径汇于 `dispatchTask` 一处,任何路径的目标解析有疏漏也出不了本租户。
- **离线归属**:已绑定的 Agent 离线后其租户仍可寻址(给自己离线的机器缓存任务);未知 Agent 对租户 fail-closed。
- **组织自动供给**:凭据里的租户在启动时建组织(此前生产没有任何建组织的途径,租户凭据会永远 401)。禁用是运行期闸门,跨重启保持。
- **viewer 真只读**(默认拒绝,新增端点对 viewer 自动不可见);只能提交 `monitor` 类型任务。`/api/updates/upload`、`/api/updates/apply` 归入 `update.push`(admin-only)。
- **部署 Token** 收窄为 `GET /api/agents?agent_id=X` 单机探活,只回 `agent_id`;`install.ps1` 已适配。
- **Secret 归属**:绑定创建者租户,读取须 operator 及以上;归属校验在消费 one-time 之前(被拒不烧)。admin 可在创建时指定 `tenant` 把凭据放进某租户作用域。

#### 修复(加固过程中发现的既有缺陷,均非本次引入)

- **启动日志明文写出全部凭据**:`slog.Info(..., "config", cfg)` 把 Config **结构体**交给 JSON handler,`Token`/`InstallToken`/`MetricsToken` 原样序列化进日志。现由 `Config.LogValue` 在类型层面脱敏。
- **`GET /api/bootstrap` 回显整个 `cfg.Token`**(单凭据时代无害;多凭据下等于任何低权限凭据都能换走 admin secret)。现只回显调用者自己那条。
- **离线任务从未落盘**:给离线 Agent 提交任务回 202「已缓存待投递」,但该分支直接返回,CLI 还会打印「已缓存,上线后自动投递」——实际被静默丢弃且无审计。现真正落盘;未启用持久化时如实返回 503。
- **审计 hash chain 每次重启自断**:`OpenAuditLog` 以追加模式打开却不回放末条哈希,重启后首条记录 `prev_hash` 为空。现打开时回放尾部续链(已断的旧链不掩盖)。
- `/metrics` 的凭据比较改为常量时间;多凭据下接受任一无租户条目。

#### 行为变更(升级前请看)

- 含逗号的旧式单 token **不再合法**(会被当成凭据列表)。请更换,或写成列表语法。
- 单凭据 `tenant:role:secret` 部署下,省略前缀出示 secret 得到的是该条目的租户身份,**不再是 admin**。需要 admin 请单独配一条 admin 凭据。
- `viewer` 凭据不再能执行写操作;`operator` 不再能调用 `/api/updates/*`。
- 部署 Token 无 `agent_id` 访问 `/api/agents` 由 200 变为 403。
- 离线提交的任务现在会真正排队并在 Agent 上线后执行(无过期时间;不需要请显式取消)。

#### 验证

- 新增验收 `relay/tenant_isolation_test.go`:真实 WS Agent + bbolt + HTTP,双租户 × admin/operator/viewer 共 15 个场景。该文件只用加固前后都存在的 API——**在旧代码(`1e1d265`)上原样运行 7/7 失败,加固后全绿**(红绿锚定)。
- 单元断言 `relay/tenant_units_test.go`、`internal/taskstore/tenant_store_test.go`:bbolt 与内存两个存储实现逐条对拍(租户过滤、绑定 insert-if-absent、并发首注册)、注册准入规则(三种存储形态)、投递中央闸、审计旧格式链兼容与跨重启续链、脚本库命名空间、配置守卫、结构化日志脱敏。
- `go test ./... -count=1` 14 包全绿;`go test -race` relay + taskstore 零数据竞争;`go vet ./...` 干净;golangci-lint v2.12.2 对 relay/taskstore 0 issues;CI 矩阵(linux/amd64、windows/amd64、darwin/arm64)及另外 3 个目标交叉编译通过。
- 真实二进制回路(loopback):仓内 verify 技能 6/6(单凭据旧格式部署零回归:401 错误体逐字段保留、真实 PowerShell 任务执行、审计链衔接);另起真实 Relay + 两个真实 Agent 的多凭据实例 37/37(启动日志无 secret、清单隔离、伪造前缀提不了权、跨租户拒绝、bootstrap 不泄漏、部署 Token 收窄、顶替被拒并入审计)。
- 测试函数口径 `^func Test`:585 → 610。

#### 文档

- SECURITY.md:新增「信任模型」(一个 Relay = 一个信任域;硬隔离请分部署)、凭据语法、角色、Agent 归属、部署 Token、已知边界。
- DEPLOYMENT.md:多凭据与租户配置;README 双语安全表述改为与实际强制行为一致。

### 2026-11-18 债务收口战役(文档口径 + 门禁修复 + 补账)

#### 补账(v4.9.2 之后三笔提交未入 CHANGELOG)

- **F5 批 C 真死收口**(6ad06a7,2026-11-17):删 win32 三对零消费输入 API——`MoveTo`/`GetCursorPos`/`TypeText`(Windows 实现+非 Windows stub 两份),guiclick 执行器只消费 `ClickAt`;连带收走其私用机械(sendKeys/keyboardInput/inputKeyboard/keyeventf* 常量/两 proc 变量/inputUnion)。**修正下方 2026-11-16 节的「未动(产品裁决留所有者)」口径**——三件套已于次日按 owner 裁决删除,textinput 半成品能力位一并消失。
- docs/mcp.md 顶部「另见」行指向 TypeScript 参考实现 reins-mcp(41159ff,2026-11-17)。
- verify-go-rmm 仓内验证技能入库(bd1c2ac,2026-11-17):loopback relay+agent 真实回路探针,doctor/launch/probe all/cleanup 四步自证。

#### 修复(本轮)

- **check-docs.sh 门禁静默死**:`set -e` 下裸 `grep -qF`/`[ ]` 失败会在 `check` 打印 FAIL **之前**杀掉脚本——徽章漂移被逮住时表现为 exit 1 且**零输出**,门禁形同虚设还误导排查。判失败一律改走 if/else 收集退出码再交 `check` 汇总。
- **README 双语 tests 徽章漂移 13**:569 → 582(门禁 grep `^func Test` 全仓实测口径;运行口径 577 PASS + 1 既有 SKIP=非 Windows 守卫,见下)。v4.9.2 后四轮(商业化深推 +13/性能优化轮 +4/死码收口/F5 批 C)只记提交未回写徽章——正是 B8 门禁要防的「README 停在旧测试数」事故复发,而门禁自身静默死没拦住。
- AGENTS.md 口径刷新:Go 文件 256→264、测试 569→582、代码行 49K→50.8K、各包测试分布表重测、BENCHMARK.md 头部补「最新一轮见 CHANGELOG」指针(本文停在 v3.9.0 仅作历史基线)。

#### 验证

- `go test ./... -count=1` 14 包全绿:577 PASS + 1 SKIP(`TestScriptNonWindowsGuard` 非 Windows 守卫,既有)+ 0 FAIL;`go vet ./...` 全清;`gofmt -l` 仅既有 CRLF 假红,本轮编辑文件全干净。
- `scripts/check-docs.sh` 修复后四项全 ok、exit 0(修复前:exit 1 零输出)。
- `scripts/release-tag.ps1 -Version v5.0.0` dry-run 验证:CHANGELOG 多节 `[未发布]` 全量并入 notes(脚本对每个未发布头 continue、只在版本化头 break——多轮堆叠不丢节),零 git 写操作。

### 2026-11-16 死码收口(agent-census 首扫真死桶)

出处:`AGENT_CENSUS_SWEEP_2026-11-16.md`(工作区根,agent-census v0.1.0 首扫)——go-rmm F5 真死 11 处发现/7 函数,本轮收口 4 函数:

- 删 `executors.WithFilePolicy`(file.go):functional option,生产+测试零引用;成对的 `WithAllowedRoots` 有 9 处测试引用保留。
- 删 `executors.IsGatedTaskType`(rulesgate.go):谓词零引用——门禁本体 rulesgate.go:180 直接读 `gatedTaskTypes` map(走别路),map 本体保留。
- 删 `proto.IsCommandTask`(payload_policy.go):判型谓词零引用;注册表 map/ExtractCommand/init 注册链不动。
- 删 `win32.FindWindow`(windows_windows.go+stub_other.go 平台孪生一对):精确 hwnd 查找零引用,消费者全走 ByProcess/ByTitle;其私有辅助 getWindowText/getClassName/getPid/getRect 均有 EnumWindows/screenshot 消费,不孤儿化。
- **未动(产品裁决留所有者)**:win32 输入注入三件套 `MoveTo`/`GetCursorPos`/`TypeText`(真死但属"能力在库不在链"裁决面——textinput 任务类型半成品能力位,接线或删待定)。
- 验证:`go build ./...`+`go vet ./...` 清;`go test ./... -count=1` 14 包全绿(577 PASS/0 FAIL/1 SKIP——SKIP 为非 Windows 守卫平台条件跳过,既有)。gofmt -l 告警均为既有 CRLF 假红(AGENTS 已有坑位实录),本轮 5 个编辑文件全 LF 干净。

### 2026-11-14 性能优化轮(基准驱动 5 热路径)

前兵遗留 `relay/perf_bench_test.go`(写到一半)续跑收口:修复编译(`ackCtx` declared-and-not-used)后成套。基准落盘 `build/perf/`(baseline/opt1..5/A-B/final)。

#### 基准套件(9 基准 × 5 热路径,全真实代码路径)

1. **WS 中继转发吞吐**(真实环回:httptest+websocket.Dial,agent→serveAgent→EventBus;预 marshal 单帧重复发送剥离 agent 侧噪声;事件丢失即 Fatal 防假绿)
2. **心跳全路径环回 RTT**(agent→TouchWithStats→ack 回读)+ **纯管线**(marshal 口径)两口径
3. **task_result 处理管线**(直调真实 `onTaskResult`,非镜像)
4. **审计 hash chain 追加**(writeEntry 全工作量:双 marshal+sha256+落盘)
5. **tasks/audit 查询过滤分页**(handler 全路径,2000 任务/20000 审计规模)

#### 基准表(前=首轮基线,后=收尾轮;allocs/B 确定性,ns 受环境噪声见坑位)

| 基准 | ns/op 前→后 | B/op 前→后 | allocs/op 前→后 |
|---|---|---|---|
| WSForwardLoopback(对照,路径未改) | 171µs→178µs | 1890→1890 | 28→28 |
| HeartbeatLoopback | 2.02ms→1.37ms | 3877→**3766** | 55→**54** |
| TaskResultPipeline | 127µs→(净轮 74µs) | 4281→**2952** | 22→**18** |
| AuditHashChainAppend | 78µs→(A/B min 341→84µs) | 897→**609** | 8→**7** |
| TasksQueryFilterPage | 43.0ms→**12.4ms** | 2.77MB→**226KB** | 26082→**2645** |
| TasksQueryStatusPage | 54.3ms→噪声带内 | 2.99MB→2.98MB | 31758→31751 |
| AuditQueryFilterPage | 421ms→**225ms** | 46.8MB→**13.9MB** | 280131→**52113** |
| AuditQueryNoFilter | 574ms→噪声带内 | 57.0MB→**23.9MB** | 280115→**260091** |
| HeartbeatPipeline(对照,路径未改) | 35µs→62µs | 1603→1603 | 27→27 |

#### 优化账(5 项全部实测保留,无回退)

1. **审计查询单遍扫描** `queryAuditFile`(audit_query.go):旧 readAuditFile 三宗罪——`strings.Split(string(data))` 整文件转 string+逐行 `[]byte(line)` 双拷贝、无过滤也全量 unmarshal(profile:checkValid+decode ~45% CPU)、append 无预分配。新路径 splitLines 零切分行+**必要条件子串预筛**(精确匹配 agent_id/event 的行必含该值子串→子串不命中免整行 unmarshal,20000 条只解 4000)+结果预分配。**FilterPage allocs -81%/B -70%**;NoFilter B -58%(纯拷贝消除)。**预筛只对 JSON 安全串生效**(可打印 ASCII 无引号反斜杠)——等价性测试当场逮住首版 bug:混合安全/不安全 event 值时,不安全值的行必不含安全 needle,整体禁用该维预筛才是正确回退。
2. **task_result 重复 marshal 消除**(server.go):广播载荷 `mustMarshal(res)` 改 `env.Payload` 原始字节(与 TaskProgress 同语义)——Decode 后不必再全量 marshal 一遍 stdout。顺带把 case 体抽成 `onTaskResult` 单入口,**基准从镜像改直调真实代码**(防基准与实现漂移的假绿)。B/op -31%(4281→2952),allocs 22→18。
3. **tasks 查询下推存储层** `ListTasksQuery`(taskstore 接口+bbolt/MemoryStore 双实现+handler):agent/type 过滤在存储层用同款必要条件子串预筛——非命中记录免 json.Unmarshal,handler 内存过滤块删除。**FilterPage allocs -90%(26k→2.6k)/B -92%/ns -78%(43ms→9-12ms)**。Limit 语义按"已收录匹配数"计(与 ListTasks 的解析成功数上限同义,内存上界不变)。顺带修 MemoryStore.ListTasks(0) 返回 1 条的口径漂移(与 bbolt "0=不限"对齐;生产无调用方,仅测试口径)。
4. **wsx done channel 池化**(internal/wsx):WriteControl/WriteData 每消息 `make(chan error,1)` 改 sync.Pool 复用。**池化纪律:取→投递→收→还;ctx 先到期未收到不还池**(writer goroutine 迟到写入会污染下一个使用者——宁可丢给 GC);投递失败(writer 没见过)安全还池。心跳 RTT allocs 55→54、-111B/op(任务分发路径同受益,基准未覆盖如实注明)。
5. **审计 writeEntry 锁整合+缓冲复用**(audit.go):两段锁(读 prev→算 hash→写 prev)合并整条单锁——**修复理论链分叉**(两并发 writeEntry 可读到同一 prev 各自成链;现唯一调用方 writeLoop 串行不触发,单锁后并发也不可能分叉);sha256 实例+行编码缓冲(持久 json.Encoder,输出与 Marshal+`\n` 逐字节一致,hash 输入不变链校验兼容)复用。B/op -32%(897→609),allocs 8→7;同会话 A/B min 341µs→84µs。

#### 调查不修(如实)

- **心跳环回 RTT 1.3-2ms**:profile 56% runtime.cgocall(websocket writeFrame 的写 syscall)——OS/库层延迟,应用侧无可修项(coder/websocket 依赖不动)。alloc 侧已由 wsx 池化收 1。
- **TasksQueryStatusPage allocs 持平(31.7k)**:status 索引路径 1980 条全命中,预筛无从跳过,unmarshal bound——该路径的优化(F1 状态索引)是前一轮的功,本轮如实记"无增量"。
- **NoFilter 审计查询 ns 带内**:无过滤时预筛不生效,剩余成本=全量 unmarshal+文件读,方向性优化已到"换缓存架构"的门槛(mtime 缓存),收益/风险比不划算,未做。

#### 坑位实录

- **本机 ns/op 噪声 ±2-5x**(Ryzen 4750U/Win11,疑似 Defender/文件系统):两条**未改代码的对照基准**同会话波动 2.3x(WSForward min 389µs vs 169µs)。对策:结论以 allocs/op·B/op(确定性)为准;ns 只报同会话 A/B(git stash 定向回退 audit.go/wsx.go 同状态对拍)的 min-of-5;跨时段基线 ns 仅参考。
- git stash 往返把工作区改写 CRLF→gofmt 全线假红,`gofmt -w` 收口;stash -u 会把未跟踪的基准文件一并收走,定向 A/B 用 `git checkout HEAD -- <path>` 替代。
- **并发跑测试+基准互相污染**:全套测试曾假绿红(executors PowerShell 10s 超时×2)——重跑即绿;本机验证必须串行。
- 临时备份 .go 副本放进 build/ 会让 `go vet ./...` 报"两 package main"(vet 扫全部目录)——备份要么删要么改非 .go 后缀。

#### 测试

- +4 测试:审计单遍扫描等价性(9 组过滤器×含 JSON 非安全值回退)+截断语义;ListTasksQuery 等价性(bbolt/MemoryStore×9 组)+Limit 口径。
- `go test ./... -count=1` **14 包全绿**;`go vet ./...` 全清;relay -race 28s 绿、wsx/taskstore -race 绿。

### 2026-11-13 UI 打磨与打包分发 + 发布纪律收口

完整推进实录见 `docs/UI-PACKAGING-2026-11-13.md`。

#### 发布纪律收口:checksum + Linux agent 包 + tag 脚本(收掉 UI 轮诚实清单 ③④)

- **SHA256SUMS.txt 随产物自动生成**:`release-package.ps1` 打包完成后对全部 zip/tar.gz 出校验和(小写十六进制+双空格,`sha256sum -c` 兼容;ASCII 落盘防 BOM/宽字符破坏校验)。INSTALL.md 增"第零步:校验产物完整性"(PowerShell Get-FileHash 逐行比对 / certutil / sha256sum -c 三环境)。
- **Linux Agent 交付包** `reins-agent-linux-<ver>.tar.gz`:GOOS=linux GOARCH=amd64 CGO=0 交叉编译,内含 reins-agent + `reins-agent-linux.service`(systemd 单元样例)+ `AGENT-LINUX-SETUP.md`(一页安装+**能力分账表**)+ config.example.json。能力分账如实标注:script(sh)/file/monitor(/proc)/update/shell(bash)/传输全链在 Linux 可用;powershell/screenshot/guiclick/watchdog 不可用(执行器按平台注册,Relay 据能力路由不误派);**power 执行器代码内有 Linux 分支但注册仅 Windows——如实标注不硬编**,Linux 电源操作走 script。验证边界如实声明:交叉编译+SHA256+WSL2 Ubuntu-24.04 真机 loopback 冒烟,未做裸机发行版矩阵端到端。
- **`scripts/release-tag.ps1` tag 纪律脚本**:CHANGELOG `[未发布]` 节 → release notes(不另写一份,防两处漂移)+ 产物 SHA256SUMS 并入 → annotated tag(`git tag -a -F`)。**默认 dry-run 零 git 写操作**,所有者加 `-Apply` 才真打;即使 -Apply 也只打本地 tag 绝不 push。tag 冲突/版本号形状/工作区脏三项前置检查。
- **`scripts/tarpack.go` 交付 tar 打包辅助(根治执行位坑)**:Windows 侧 tar 打出的 Linux 包所有条目 0644——二进制解压后无执行位,`systemctl start` 直接 permission denied(上轮 relay 包靠 deploy 脚本 chmod 兜住,agent 包无此层)。System32 bsdtar 不支持 `--mode`,Git Bash GNU tar 又有 `D:\` 冒号坑——tarpack 纯标准库 archive/tar,模式位定死(二进制/.sh 0755,其余 0644,ustar 最广兼容,gzip 零 mtime 重打包字节稳定)。两个 linux tar 全部改走 tarpack,WSL 解压实测:无需 chmod,`./reins-agent version` 直接执行。
- `release-package.ps1` 七步化:Linux relay/agent 同块交叉编译;tar 失败由 WARN 升级为 ERROR(防"静默半套产物"过 checksum 关);汇总清单含 SHA256SUMS.txt 并指路 release-tag.ps1。

#### 修复(UI 打磨轮)
- **Web 控制台在 `-token` 模式下完全不可用**(生产标准形态即灭):前端从未实现凭证传递,所有 API/SSE 401 静默。修复:URL `?token=` 引导(消费后从地址栏抹掉)+ localStorage + 401 提示重试;SSE/下载/导出走新增的**同源 cookie `reins_token` 鉴权回退**——EventSource 无法带 Authorization header,而 query token 已被 H4 有意拒绝(防日志/Referer 泄漏);`authorize` 与 `authorizeRBAC` 两处统一为 header > cookie,后者顺带移除遗留的 query 回退泄漏面。+2 测试(含"header 错误时不得回落 cookie");原 H4 锚定测试保持通过。
- 审计注释承诺的 `/api/audit/tail` SSE 从未注册(文档承诺未兑现)——注释修正,由新查询端点接棒。
- 侧栏版本号双 v 显示;三份 web 拷贝漂移(`web/`、`console/web/` 落后 `relay/web/`)统一同步。

#### 新增
- **任务历史/审计日志控制台页**:Tab 布局(概览/任务执行/任务历史/审计日志),任务历史支持状态/类型/Agent 筛选+分页+行展开详情(结果按类型渲染:screenshot 出图/file 解内容/命令出 stdout·stderr);审计日志支持时间范围/事件/Agent 筛选+分页+行展开(hash chain 字段可核对)+SIEM 导出;侧栏 Agent 增 tags/在线时长。
- **`GET /api/audit/query`**:审计 JSON 查询端点(过滤+分页+新的在前+hash chain 透出);**`GET /api/tasks` 增强**:status(状态索引)/agent_id/type 过滤+offset 分页+total。OpenAPI 同步。+4 测试。
- **打包分发**:`scripts/release-package.ps1`(版本化构建+打包前全量测试门禁→server/agent zip+linux tar.gz)、`scripts/start-relay.ps1`(前台/开机自启计划任务+防火墙+-UseTLS 自签 HTTPS)、`scripts/service-install.ps1`(Agent 服务 install/uninstall/start/stop/restart/status/**upgrade 探活回滚**/rollback)、`cmd/reins-gencert`(纯标准库自签证书工具,SAN 自动枚举网卡,+3 测试)、`docs/INSTALL.md`+`docs/AGENT-SETUP.md`(客户从零到能用一页说明,随包分发)。
- 打包产物验收:zip 原样解压→relay 起服务→agent 连上→CLI 任务真实执行→审计 hash chain 完整(2026-11-13 本机 loopback 实录)。

#### 已知坑位(打包脚本实录)
- Windows PowerShell 5.1 把无 BOM UTF-8 .ps1 按 GBK 解析,中文字符串切碎致命令解析错误——三个 .ps1 加 UTF-8 BOM(与 installscript.go 记录的 PS 5.1 双坑同源)。
- Git Bash GNU tar 把 `D:\…` 解析为远程主机(host:file 语法)——Windows 下显式调用 System32 bsdtar。
- **`WriteAllLines` 在 Windows 写 CRLF,GNU `sha256sum -c` 不剥 `\r`——首版 SHA256SUMS.txt 四条全 "FAILED open or read"**(声称"sha256sum -c 兼容"实为假绿,真机校验逮住);改 `WriteAllText` 显式 LF。
- System32 bsdtar(Windows 自带)不支持 `--mode`,Windows 打的 tar 全条目 0644(见 tarpack 条目);WSL `systemd-analyze verify` 对 /mnt/d(DrvFs)上的 unit 会误报 executable/world-writable(挂载属性,非文件真实属性,拷到 Linux 文件系统即消失)。

## [v4.9.2] — 2026-10-27 dagflow 取消竞态根治 + 发布树净化

- **引擎修复(CI 两次 flake 的根因)**:Run 的取消清扫曾把 running 中、Action 已返回但 finish() 未落账的节点一并埋成 skipped——Action 内 cancel() 先于返回时,轮询循环在 ctx.Done 立即醒来抢先清扫,取消前已成功的动作被误标。修复:清扫只埋未启动节点,在跑节点等自身终态(Action 收已取消 ctx 会尽快返回,等待有界)。+50 次取消竞态回归锚,5 连跑 250 次全绿。
- 发布树净化:docs/launch(发帖剧本)与 PROMOTION_PLAN(增长策略)移出公开树,私存仓外。

## [v4.9.1] — 2026-10-27 task run 脚本语言按目标 OS 自动选择

- **改进(2026-10-27 WSL 实测发现)**:裸 `task run -t script -s <文件>` 此前恒默认 `lang=ps1`,发给 linux agent 被 Agent 拒绝("lang=ps1 仅在 Windows 上可用")才知要手动传 lang——现在 CLI 查询目标 Agent OS 自动选 `sh`(linux/macOS),失败回退 ps1 旧行为(向后兼容)。
- 优先级:显式 `-lang` flag > 目标 OS 推断 > 文件扩展名(.bat/.cmd) > ps1 默认。
- 新增 `-lang` flag(此前只能靠 `-f` payload JSON 显式指定);+1 测试(五分支优先级表);WSL 真机验收:同一裸命令从报错变 19ms 成功。

## [v4.9.0] — 2026-10-27 MCP Server(stdio)

### 新增:cmd/reins-mcp——AI 代理的原生接入层
- **MCP(Model Context Protocol)stdio 传输**:JSON-RPC 2.0 换行分隔帧,零新依赖(纯标准库),Claude Desktop/Cursor/ZCode 等客户端直接配置即用。
- **curated 14 工具**:list_agents/status/run_command/task_run/task_get/task_list/batch_run/sysinfo/power/cron_list/cron_add/cron_delete/enroll_token/list_relay_tools——逐个映射 client SDK 导出方法,带 JSON Schema 输入描述。
- 工具内部错误按 MCP 语义回 `isError:true`(协议层成功);日志一律走 stderr(stdout 是协议通道)。
- 配置:`REINS_RELAY`/`REINS_TOKEN` 环境变量(与 CLI 同名);goreleaser 增发 `reins-mcp` 六平台产物。
- +8 测试:握手/tools-list schema 校验/ping/未知方法 -32601/通知无响应/run_command 成败两路(假 relay 完整投递链)/list_agents。

### 与规则门禁的关系
MCP 是接入层,门禁仍在执行层:`.reins/rules.md` 的 ack 校验在 Agent 侧(变更类任务无 ack/过期 ack 拒绝),换任何客户端(CLI/SDK/MCP)同一道闸。

## [v4.8.0] — 2026-10-27 品牌重命名 go-rmm → reins

### 为什么改名
- `reins`(缰绳)与产品叙事同构:**缰绳在你手里**——零入站端口的反向连接、每设备证书可吊销、防篡改审计链,以及给 AI 代理的规则门禁(先读规则再动手)。`go-rmm` 缩写难念、无记忆点,且与"远控"品类词汇距离过近。
- 撞名核查(GitHub/域名/知名产品/恶意软件联想四项)全绿;`go-rmm` 时代未公开发布,改名零迁移成本。

### 重命名范围(全量机械清扫 + 语义修正)
- module path:`github.com/QiuShichang/go-rmm` → `github.com/V-T-V/reins`(148 处 import)。
- 二进制:CLI `reins` / `reins-relay` / `reins-agent`;目录 `cmd/reins`、`deploy/helm/reins`;`nginx-reins.conf`。
- 环境变量:`GO_RMM_*` → `REINS_*`(105 处);规则门禁目录 `.go-rmm/` → `.reins/`;bash 补全函数 `_reins`。
- Prometheus 指标前缀:`gormmm_` → `reins_`(90 处,含测试断言);回归测试改写为"旧前缀(gormm_/gormmm_)零残留"断言。
- 全部文档(README 双语/AGENTS/DEPLOYMENT/docs)同步;历史条目中 CLI 示例一并更新为新名。

### 不变的兼容性承诺
- 协议(Envelope/消息类型)、API 路径(/api/*)、bbolt 存储结构、配置文件字段均未变——仅命名空间换装。

## [v4.7.8] — 2026-10-24 sync pull 并行化

### sync pull 并行下载(-j,与 push 同语义)
- worker 池并行下载远端目录:直连/数据面下多文件天然多流;`-j` flag 剥离与 push 共用代码路径。
- 下载侧 syncQuiet 守卫补齐(progressWriter.maybePrint/直连下载完成/中继下载完成三组打印点),并行时静默逐文件输出只留汇总+失败清单。
- E2E:32 文件×1MB push(-j=4)+pull(-j=4)全 32/32,逐文件字节对拍 ALL_IDENTICAL。

## [v4.7.7] — 2026-10-23 sync 并行化 + 数据面 isLast 赛跑修复

### sync push 并行化(-j,默认 1=串行不变)
- worker 池并行上传部署目录:直连/数据面下多文件天然多流;`-j N` flag(与 --concurrency 同风格,-j=N/-j N 双形态,剥离防位置参数误吞)。
- 并行时静默 fileUpload 逐文件输出(syncQuiet 全局,progressReader/直连/中继三组打印点守卫),只留汇总+失败清单;子目录预建(串行幂等,免 worker 竞争 mkdir 任务)。
- E2E:32 文件×1MB,-j=4 直连/中继各 3 轮全绿(2.5s vs 2.0s 串行,公网多流收益更大)。

### 真 bug:数据面 isLast 帧赛跑(E2E 并行上传逮住)
- `handleTransferUpload` 数据帧走 writeFrame(按 transferID 绑数据连接),但 isLast 帧仍走主连接——主连接 recvLoop 比数据连接队列快时 isLast 先到,Agent 对不完整数据算 hash → SHA 不匹配(data_conns=2 下 32 文件并行,直连/中继两路均 2~5 个失败,nondeterministic)。
- 修复:isLast 帧走同一 writeFrame(同 transferID 恒绑同一条连接,端到端保序)。修复后 data_conns=2 + -j=4 六轮压力(直连×3+中继×3)全 32/32。

## [v4.7.6] — 2026-10-23 SDK Update 服务 + 文档同步

### SDK 补齐(第三方消费者可驱动自动更新链路)
- 新增 `UpdateService`:List(仓库列表)/Latest(auto_update 同款轮询)/Push(默认 download 模式,binaryPath 非空自动切 path 引用模式)/DownloadStream(流式下载+X-Xfer-SHA256 头返回)。
- 新增 `Client.Version()`(/api/version,部署漂移观测)。SDK 此前有 Batch/Shell/Power/Cron/Secrets 五服务,唯独缺 Update。
- +4 测(httptest 假 relay:Version/List+Latest/Push 双模式/DownloadStream 含 404)。

### 文档同步
- openapi.yaml 补 v4.7.1 三端点(/api/updates/latest、/api/updates/download、/api/version)。
- config.example.json 补 data_conns 示例与语义说明。
- fuzz 种子语料经 Go 1.18+ 语义已被 CI 的 go test -race 自动覆盖(核实,无需新增任务)。

## [v4.7.5] — 2026-09-18 正确性加固 + 实测调优

### Race 检测(本机 mingw64 编译器首次启用)
四核心包(relay/agent/proto/cmd)`-race` 全清——v4.7.0~4 新增并发代码(数据面池/直连服务器/票据库/共享 client)零竞争;顺带修测试自身 6 处竞争(裸指针写读改带锁 sink)。

### Fuzz(帧解析器,面向远端输入的安全面)
三引擎 1200 万次执行零 panic:**逮住并修复一个真协议缺陷**——旧格式帧首字节是 id_len,≥0x80(长 ID)且 ID 首字节恰为 0x10/0x11 时被误判为隧道帧(往返失实,恶意对端可构造歧义帧)。修复:首字节 ≥0x80 划为隧道格式专用命名空间,旧格式 id_len 上限 255→127,Build/Parse 双侧对齐,歧义帧显式拒绝。隧道帧/Envelope 宽容解码同步 fuzz 覆盖。

### 传输基准(实测驱动的调优决策)
帧构造 2.0~3.3GB/s、SHA256 1.29GB/s、下载流核心 843MB/s、落盘 202MB/s——引擎各环节均远超千兆线速,**256KB 帧尺寸保持不变**(瓶颈在网络层,已由 Phase1/2 架构性解决),数据入档 BENCHMARK.md。

### 路径级指标
Agent 新增 `reins_agent_xfer_direct_bytes_total/direct_total`(直连命中率/回落频率观测);Relay 上传统计增加 `dataconn_frames`(数据面分流量)。

### 测试
+3(直连计量断言/127 命名空间契约三锚/fuzz 种子),总数 548→551 全绿。

## [v4.7.4] — 2026-09-18 Phase 2 数据面分离 + CLI 即时性

### Phase 2 数据面分离(吞吐架构续章)
- **结构**:Agent 配置 `data_conns`(默认 0=关,建议 2~4)后额外建立 N 条数据 WS(同端点 `?data=<i>`),`data_join→data_join_ack` 握手绑定;此后文件传输二进制帧走数据面,心跳/任务/隧道留控制连接——**根治"传输挤死心跳"**(单 TCP 时代生产实证:P2-12 被迫加发送限速)并突破单流吞吐天花板。
- **按 transferID 稳定绑连接**:同一传输恒走同一条 TCP(保字节流顺序——逐帧轮转的乱序落盘被 E2E SHA 对拍逮住后修正),跨传输天然分散:CLI 分片并发 N 片 = N 条 TCP 并行。双侧同款 fnv32 规则。
- **滚动升级零风险**:旧 Relay 不回 ack → 握手超时回落单连接(行为与旧版一致);数据连接断开退避重连,主连接重连全池重铸。
- E2E 实证(data_conns=2):30MB 单发 2.2s SHA 一致 / 60MB 分片+断点续传+合并全过 / 下载逐位一致。

### CLI 即时性(日志驱动续)
- **waitResult SSE 即时通道**:结果事件推送到达即返回(快任务省去最长 1s 轮询周期),1s 轮询兜底保留(SSE 断连/取消类终态仍可靠)。
- **`-s` 自动推断 script 类型**:不带 `-t` 直接 `-s x.ps1` 不再报"powershell 任务需要 -c"(日志实证高频误用);script 类默认超时 60→120s(与 deploy PlayStep 对齐,日志 15 次超时多为 script 类)。

### 测试
+4(数据面 E2E:join/ack/入池/数据连接帧路由到主连接通道/离线拒绝;池稳定绑定;inferScriptDefaults 六分支),总数 544→548 全绿。

## [v4.7.3] — 2026-09-18 使用日志驱动的 CLI 深度优化

### 分析方法与证据
从 ZCode 会话库(sqlite part 表)提取全部 reins 真实调用:1535 条命令提及、508 条严格 CLI 调用、**12% 失败率**;错误分类:PS 语法 20/超时 15/远端退出码 14/路径策略 7/占用 3。UX 摩擦:500/508 条手敲 `--relay --token` 前缀(平均 72 字符,累计 3.6 万字符);327 次上传 .ps1 却只有 30 次用 `-t script -s` 正解通道。

### 优化(按证据权重)
- **-File 反模式实时引导**:`task run -t powershell -c "powershell -File x.ps1"`(日志最大失败源:四层引号转义 ParserError + 路径 403 + 60s 默认超时三连坑)——CLI 检测到该模式时 stderr 提示正解(本地文件→`-t script -s <路径>` 一步到位;远端路径→确认已上传允许根)。不阻断,仅引导。
- **结果失败 hint**:printResult 按失败特征(PS 语法/路径策略/占用/超时)追加"--- 建议 ---"段,给出可执行的下一步。
- **env 补齐与曝光**:`REINS_INSECURE`/`REINS_CACERT` 补齐(relay/token/output 原已支持但无人知晓);usage 新增"环境变量"段(一次 export 终身有效)。
- 占用冲突类已由 v4.7.0 sweepIdleSessions 修复;上传/合并类已由 v4.7.0 绝对路径分流修复——本版本针对的是日志中仍在发生的坑。

### 测试
+3(反模式检测七分支/失败 hint 六分支/env 布尔语义),总数 541→544 全绿。

## [v4.7.2] — 2026-09-18 深度审计 + 三处修复

### 审计定位的三处真问题(全部修复)
- **自更新 rename 无回退(Defender 根治)**:`execUpdate` 的 rename 舞步被安全软件确定性拦截"未签名新文件顶替服务 exe"(4060 生产 4 次复现)后直接失败——现 `placeBinary` rename 被拒即回退**流式 copy 落位**(copy 通道畅通是生产实证),4060 两台恢复标准自更新/auto_update 能力,不再依赖人工 copy 舞步。renameFn 参数化,三路径测试注入覆盖。
- **probe 超时泄漏**:直连选址的手动 goroutine+select 超时路径会泄漏等待中的请求与响应体——改请求级 context 超时,超时即中断连接,零游离 goroutine。
- **直连 client 每调用新建**:分片传输每片 ticket/probe/begin/data 四次调用各自新建 client(四次 TLS 握手)——改进程级共享 client 连接复用;票据请求同步改走 `controlClient`(尊重 --insecure/--cacert,不再对持有效证书的 relay 无条件降级校验)。

### 测试
+6(placeBinary rename 直走/回退 copy/双失败聚合 + copyBinaryStream 跨缓冲保真 + client 单例 + probe 黑洞快速失败),总数 535→541 全绿;gofmt 全清。

## [v4.7.1] — 2026-09-17 自动更新链路(深度排查 + 优化)

### 排查结论(生产实证:http://203.0.113.99)
- 更新链路是**纯推送制**——Agent 无任何自主升级路径,仓库最新停在 v4.5.7(8/16)后无人推送,线上 agent 永远停在旧版;线上 relay 早于 v4.6.0(/api/dag 404 实锤),在线 agent 跑 dev 构建。
- CLI `update push -f` 默认走 base64 内联——代码注释自认公网 7MB+ 必超时(2026-08-18 实证),最顺手的用法恰恰是坏用法。
- 重启时序(U2)与健康回滚(60s+.bak)核实健壮,未发现问题。

### 新能力
- **Agent 自动更新**(`auto_update` 配置,默认关):周期查 `GET /api/updates/latest` → 数值比较(dev 当前版本按 0.0.0 处理,线上 dev 构建可被拉正)→ HTTP 流式下载+SHA256 校验 → 复用 execUpdate 统一收尾(防降级/.bak/两步 rename/pendingRestart/60s 健康回滚全套安全网)。仅 slave 角色;首轮延迟 90s 避开健康自检窗口;与推送式更新 updateMu 互斥。
- **Relay 版本分发端点**:`GET /api/updates/latest`(Agent 轮询)+ `GET /api/updates/download?version=`(流式二进制,带 X-Xfer-SHA256 头)+ `GET /api/version`(部署漂移一眼可辨)。
- **apply download 模式**:update 任务只带 download_url(Agent 自己 HTTP 拉取,零内联零 WS 帧);CLI `update push` 默认请求此模式,`--path` 显式引用优先。
- **update_dl 能力协商**:新 Agent 注册该能力;Relay 只对有能力的 Agent 走 download,旧 Agent 自动降级 legacy 内联(滚动升级安全:先升 relay/CLI,agent 逐台跟上)。
- **dev 版本拒收**:仓库 Save 拒绝显式 dev 版本(未版本化构建推上生产=版本比较/防降级全失效)。

### E2E 实证(本地三组件)
旧版 agent(v4.7.0-old,auto_update=1m)→ 上传 v4.7.1-new → 61s 后自动发现→下载→更新→进程退出 → 重启后 agent list 显示 v4.7.1-new,健康标记确认清除,.bak 就位,.old-running 自动清理。

### 测试
+13 测(relay 7:latest 数值感知/空仓库/download 404+内容+sha 头/dev 拒收/apply download 零内联/能力门降级内联/URL 推导三态;agent 4:HTTP 基地址推导表/升级决策表含 dev 拉正/下载 sha 校验+失败清理/间隔校验;CLI 2:push 默认 download/--path 模式),另修 config.example.json heartbeat "15s" 文档 bug(Duration 只认纳秒数字)。

## [v4.7.0] — 2026-09-16 内网直连传输(Phase 1) + 分片绝对路径修复

### Phase 1 内网直连传输(吞吐数量级提升)
- **架构**:CLI ↔ Agent 字节流不再绕道云端 Relay——Agent 配置 `xfer_listen`(如 `:7783`,默认关)后监听本网段直传端口,CLI 自动探测直连可达性(Relay 只做信令/授权面),千兆内网从几 MB/s(出口上行瓶颈)提到线速;不可达/未开启时**静默回落**中继路径,零配置成本。
- **票据授权(零信任姿态不变)**:Relay 新端点 `POST /api/transfer/direct` 签发一次性票据(32B 随机 secret,明文只回 CLI,SHA256 hash 经控制 WS 推给 Agent)——60s 过期、路径(含 .ftpart 分片前缀)+方向绑定、用后即焚、恒时比对、consume 失败也消费防在线穷举;Agent 侧 begin 再签发 data_token 防会话劫持。
- **Agent 直连端点**:自签 ECDSA P256 TLS(票据不落明文)+ `/xfer/probe|begin|data|fetch` 四端点;`begin` 复用 `HandleInit`(路径策略/续传偏移/ALREADY_COMPLETE 快路径全套中继语义);`SendDownloadData` 重构抽出 `streamDownload` 共核(限速/分片/进度/计数两路同语义)。
- **CLI 直连优先**:`file upload/download` 单发与分片每片先试直连;`--no-direct`/`REINS_NO_DIRECT` 显式关闭;直连熔断(首个 probe 失败/Agent 未开启即进程级禁用,后续分片零探测开销);路径策略 403 映射 blocked 终态不回落(中继同样会被拒)。
- **本地三组件 E2E 五场景实证**:5MB 单发直连 0.6s / 60MB 绝对路径分片(4 路并发+PowerShell 合并)5.3s SHA 一致 / 60MB 直连下载字节逐位一致 / `--no-direct` 中继 / 黑洞直连地址静默回落。

### 分片上传绝对路径修复(sess_8d55d252 复盘)
- **根因**:列目录/合并的 PowerShell 胶水假设 remotePath 为相对路径,绝对路径时 `Join-Path` 拼出 `dir\C:\...` 非法路径(PS 5.1 实证),回退 CWD=`C:\Windows\system32` 后必然 `MERGE_FAIL notfound`,断点续传同病根失效(会话实证 3 轮重传 3×159MB 全废)。
- **修复**:按绝对/相对分流(绝对路径直接 `-LiteralPath` 完整路径,跳过 workspace 自省;`remoteIsAbs` 兼容 Windows 盘符——CLI 可能跑在 Linux 控制 Windows Agent);解析前缀用 base name;`MERGE_FAIL` 判不可重试;含 Windows 真实 PowerShell 执行闭环测试(含 `"$($base).ftpart"` 插值陷阱锚——裸 `$base.ftpart` 会被 PS 解析为属性访问变空串)。

### E2E 逮住的 6 处真 bug(同轮修复)
- CLI `ds.begin`/Agent `handleBegin` 双端 UnixNano transferID 并发撞车(4 worker 同纳秒 → sessions/dataTk 相互覆盖 → data_token 401 + pathInUse 泄漏级联"路径被占用"),双端改 uuid。
- 直连失败后 section 已部分消费未回卷,中继收到残缺流(`Seek(0)` 回卷)。
- 直连分片成功误用 `continue` 留在重试循环(每片白传 3 次,改 `break`)。
- `--no-direct` 布尔 flag 被 `stripValueFlags` 当值型 flag 吞掉后参(纯 token 过滤)。
- 悬空会话(begin 后 data 永不到达)pathInUse 永久泄漏(`sweepIdleSessions` 2min 空闲清扫)。
- `handleData` EOF 后死循环读 body(上传成功但永不回响应,goroutine dump 定位)。

### 测试
+26 测(分片绝对路径 9/proto 票据 2/relay 票据端点 E2E 4/agent 直连 5/CLI 直连 5),总数 496→522,12 包全绿。

## [Unreleased] — 2026-08 深度推进（22 轮迭代重建）

### 稳定性（S0 修复）
- **mTLS 证书续签字塔（W7）**：新增 `/api/renew`（mTLS 客户端证书自鉴权 + `SignAgentCSRNoRevoke` 不撤销旧证不断连）+ Agent 后台 `certRenewLoop`（每小时检查）+ 证书三件套原子写（temp+rename）。原续签复用一次性 token → 24h 必 401 → Agent 永久离线。
- **服务模式自更新激活（U1）**：成功路径补 `os.Exit(0)` 触发 SCM 重启。原实现新二进制永不生效（所有服务模式自更新都是假象）。
- **更新原子替换（U2）**：备份改 copy（exe 保留原位），rename 失败/断电不再"砖"。
- **ca-state fail-closed（CRL1）**：状态文件损坏拒绝启动（原静默清空撤销集→已撤销 Agent 重新放行）+ saveState 原子写。

### 连接可靠性（W1-W5）
- **多 Relay 故障切换（W1）**：候选列表轮询（主→备用→…→回主）。原 relayIdx 仅在主 URL 为空时生效，故障切换形同虚设。
- **CAS 原子化（W2）**：`CASDispatchToPending` 单事务完成 pending→dispatched+Attempt++，dispatchTask 删 SaveTask 裸覆盖（原快任务 completed 可被覆盖回 dispatched→重复执行）。
- **panic 隔离（W3）**：recvLoop 全 handler safeCall + pool recover（原单任务 panic 崩整个 Agent）。
- **隧道/下载写超时（W4）**：SetWriteDeadline + 下载写 15s（原无限持锁拖垮心跳）。
- **退避重置（W5）**：健康连接(≥60s)断开后 backoff 归位（原永不重置，抖动后每次断线等 30s）。

### 弱网韧性
- **写优先级双侧（A1/A2）**：wsConn 从无优先级 writeMu 重构为 P0(control:心跳/ack)/P1(data) 双 channel + 单 writer goroutine + done 同步——弱网大传输不再饿死心跳致反复重连。
- watchdog 2×→3×、排队超时兜底、resultQueue 硬上限 1000、幂等 TTL 1h→2h。

### 安全
- **RBAC 执行（短1）**：RequireRole 守卫高危端点（revoke/enroll-token/power/secrets）+ power/update 任务类型守卫 + authorize 按 Secret 部分比较（支持 tenant:role:secret；原 viewer 格式 token 连鉴权都过不了）。
- **browse SSRF 防护（H3）**、token query 移除（H4）、登录限流 XFF 白名单（M1）、审计丢弃可观测（M3+audit_dropped 指标）。
- **命令策略统一（短2）**：internal/cmdpolicy 32 条单一真相源（原 Relay 15 条/Agent 32 条漂移）。

### 深层风险
- **离线任务契约（H-2）**：离线+曾注册+不支持→400；从未上线/支持→202 缓存（原 API 400 但落库→上线补投→非幂等命令延迟执行）。
- **in-flight 计数（H2/H-3）**：atomic ±1 + CAS 钳 0（防负漂移→调度失衡）。
- **isLast 写错检查（H-5）**：上传/下载终态帧写失败立即收尾（原悬挂至 30 分钟）。
- **关停顺序（H-1）**：Agent 连接先于 store 关闭。

### 架构
- **internal/ 共享域包**：ca（PKI）/cmdpolicy（命令策略）/taskstore（存储域+状态机+CAS+Batch）/wsx（优先级写引擎）——relay main 包减重 ~1400 行。
- **ExtractCommand 注册表**（proto 层）：命令提取单点化，加新命令类零遗漏。
- **update 纳入 Dispatcher**：能力协商修复+统一分发。
- **db.Batch**（taskstore 全部写事务）。

### 可观测性
- 任务延迟直方图（reins_task_duration_ms histogram）、tasks_acked/nacked、audit_dropped 进 /metrics；转发透传 env.Payload（省 re-marshal）。

### 修复（其他）
- PowerShell exit code（try/catch 前缀 + -NonInteractive + TestMain 预热）、GetCronRule O(1)、H-4 payload 透传、make dist 所需 install 脚本、quickstart 去硬编码、openapi 重复键。

### 部署与治理
- docker-compose（Relay+可选 Agent）、.env.example、config.example.json、release.yml（ghcr+goreleaser）、install.sh/ps1、LICENSE、CONTRIBUTING。

## [4.5.0] — relay 架构梳理 v4.5.0

## [历史] — 4.x 及之前
反向 WebSocket 中继穿透 NAT + Windows Agent 服务化 + 9 类任务执行器；
mTLS + 内置 CA + CRL + RBAC + hash chain 审计 + SIEM 导出；
Web 控制台 + Go SDK + Helm chart + goreleaser。
