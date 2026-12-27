# Changelog

格式遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)。版本单一真相源：git tag。

## [未发布] — 2026-12-27 定时任务与排队中的任务：禁用的规则没有启用入口、删规则不清攒下的任务、到点执行会复活已删规则；离线时排队的任务取消不了、上线照跑（测试 1320 → 1347）

第五轮第四十批，接第三十九批。前一批把控制台的入口逐个在真机上过了一遍；这一批过定时任务（cron）：真 Relay + 真 Agent（前台模式）+ 真 CLI，从建规则、按点触发、禁用、Agent 离线、删规则到 Relay 重启一步一步走，每项给 PASS / FAIL / NOTE。同一份脚本在修前（d33f64c）与修后各跑一遍，逐项对照。

### 真机量到的（修前 = d33f64c，与主线相同）

1. **排队中的任务取消不了。** Agent 离线时下发的任务回 202「已缓存待投递」；随后取消，Relay 回 404「agent … 不在线」，任务一直 pending，Agent 一上线照样执行（输出 `queued-ran`）。取消一律先找 Agent 的连接——可这条任务根本没投出去过。取消也不进审计（这条任务在审计里只有 `task_submitted` 与 `task_result`）。
2. **规则删了，离线期间攒下的任务照跑。** `@every 2s` 的规则在 Agent 离线的 7 秒里攒了 3 条 pending；删规则；Agent 上线后 3 条全部执行。给不存在的 Agent 建的规则同理：9 秒攒 4 条，删规则之后 4 条原样留着，取消回 404。
3. **`cron add -disabled` 建出来的规则没有启用入口。** CLI 回「未知 cron 子命令: enable (可用: list add delete)」；REST 的 `POST /api/crons/{id}/enable`、`PUT` / `PATCH /api/crons/{id}` 一律 405；同一个 ID 再建 409——只能删了重建。
4. **`next_run` 字段恒为 0**（从来没算过）；CLI 的 `cron list` 只有 ID / CRON / TYPE / AGENT / ENABLED 五列，看不出上次什么时候跑的、下次什么时候跑，`-o json` 里也没有 `last_run`。
5. **`@every 100ms`、`@every 1ms` 建得出来**（201），实际每秒触发一次（3.2 秒 4 条任务，与 `@every 1s` 相同）。
6. **删一条不存在的规则：** admin 回 200 `deleted:true`，CLI 打印「✅ 已删除」；租户凭据那条路本来就回 404，两边不一致。

另有一处是策略、没动：Agent 离线时规则照常每次到点攒一条任务，上线后全部补跑（11 秒攒 5 条，上线后连同新触发的 8 条全部执行）。见「边界」。

### 修复

- **排队中的任务由 Relay 直接作废。** 存储（bbolt 与内存两个实现）加 `CancelIfPending`：原子 CAS pending → cancelled；它与投递前的 `CASDispatchToPending` 抢同一个前置状态，谁先到谁赢（作废先到，投递占不到坑；投递先到，作废返回 false）。`POST /api/tasks/cancel` 先走这条路；任务已经投递出去时照旧把取消转发给 Agent，行为不变。两条路都记审计 `task_cancelled`（谁、哪条任务、走的是哪条路、原因）。
- **删规则 = 这个规则不再执行。** `DELETE /api/crons/{id}` 把这条规则攒下的、还没投递的任务（提交者是 `cron:<规则 ID>`）一并作废，应答多一个 `cancelled_pending`（条数）；审计的 `cron_deleted` 写明一并作废了几条，每条任务各有一条 `task_cancelled`。已经投递出去的不动（那些是规则还在的时候开始的）。删不存在的规则回 404。
- **到点执行先确认规则还在。** 回调读到规则之后规则可能已经被删：建任务这一步拿调度器的锁再看一眼，规则不在了就不建；写 `last_run` 时同样拿锁确认——修前无条件把手里的规则整条写回，删掉的规则躺在库里，下次启动时复活。
- **启用 / 禁用。** `POST /api/crons/{id}/enable`、`POST /api/crons/{id}/disable`：幂等；不存在的规则 404，非本租户的规则按不存在处理。启用 = 今后会定时执行，所以与新建规则走同一道闸——目标 Agent 归属、任务类型的角色（power / update 是 admin 专属）、命令策略（规则建好之后策略可能收紧过）。审计 `cron_enabled` / `cron_disabled`。禁用的规则不登记进 cron 引擎（与启动时一致），启用时登记。
- **CLI。** `reins cron enable|disable <rule-id>`；`cron list` 多两列 LAST RUN / NEXT RUN（本地时间；不是今年的带年份；没有的显示「—」），`-o json` 带 `last_run` / `next_run`（`cron add` 的请求体不带这两个字段）；`cron delete` 说明一并作废了几条排队任务（`-o json` 多一个 `cancelled_pending`），删不存在的规则如实报错；补全脚本跟上。
- **`next_run`。** 从 cron 引擎的条目里取（`Scheduler.NextRun`），列表与单条都带。
- **`@every` 不足 1 秒的表达式回 400**（引擎按秒调度）。
- `GET /api/tools` 多 `cron_enable` / `cron_disable`；`deploy/openapi.yaml` 补两个端点与删除的 404。

### 验证

- 新增 27 个测试函数：relay 18（接口 13 + 调度器 5；relay 455 → 473，测试文件 83 → 85）、cmd/reins 6（319 → 325）、internal/taskstore 3（31 → 34）；全仓 1320 → 1347。
- **修前红**：relay 的接口用例 13 条与 CLI 里只用既有接口的 5 条，原样放到修前的代码上跑——18 条全红（relay 13 / CLI 5），每条红的原因都是这个批要修的那一处；修后全绿。调度器单元 5 条、`formatCronRun` 1 条与存储 3 条用到新标识符，只能在修后编译。
- 变异体 30 个全部被杀：relay 19（取消不走近路 / 两条取消各不记审计 / 删规则不撤回、把谁的都撤回 / 删不存在回 200 / 启用不查归属、不过策略、不查角色、不记审计 / 到点不确认规则还在、写回时复活 / 禁用也登记、启用不登记、禁用不摘、不改规则、`next_run` 置 0、`@every` 放行、不存在不报错）、存储 4（bbolt 与内存各「不分状态就作废」、不在排队中也报成功、索引的旧键不删）、CLI 7。
- **真机**：修前 26 项过、29 项红；修后 55 项全过、0 红、27 条记录（两边的 NOTE 数相同）。其余两边都过：按点触发（相邻任务的创建时刻相隔约 3 秒）、任务结果、审计的 `cron_added` / `cron_triggered` / `cron_deleted`、参数校验（表达式写错 / 缺 `-a` / 类型写错 / 同 ID 409）、Relay 重启后规则还在并照常触发。
- 稳定性：relay 接口 13 条 × 30、CLI 7 条 × 30（共 20 条 × 30 = 600），存储 3 条 × 10（30）。
- 门禁：Windows 全量 1334 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。
- 顺带一：把可能 panic 的算术静态扫了一遍（非测试 Go 文件，AST 扫描）——整数除法 / 取余 52 处、按非常量大小分配 95 处、从末尾切片 15 处，分母可能来自请求的都挡了 0，没有缺陷。
- 顺带二：三条既有用例拿一条没建过的规则直接调 `executeRule`；到点执行现在会确认规则还在，改成先建规则再执行，断言没变。

### 行为变更

- 新端点两个（`enable` / `disable`）；`GET /api/tools`、`deploy/openapi.yaml` 同步。
- `DELETE /api/crons/{id}`：admin 删不存在的规则从 200 变 404（CLI 跟着如实报错）；应答多 `cancelled_pending`；这条规则攒下的排队任务一并作废。
- `POST /api/tasks/cancel`：排队中的任务不经 Agent 直接作废（应答形状不变）；在途任务照旧转发。
- 审计多三种事件：`task_cancelled`、`cron_enabled`、`cron_disabled`。
- `cron list` 多两列，`-o json` 多 `last_run` / `next_run`。
- `@every` 不足 1 秒：201 → 400。
- `last_run`：Agent 离线时到点也记（任务已建、在排队）；修前离线时不记。
- 禁用的规则不再登记进 cron 引擎（修前登记了、靠回调里的检查不执行），对外的表现不变。

### 边界（如实）

- Agent 离线时规则照常每次到点攒一条任务，上线后全部补跑——at-least-once 的既有语义（普通任务也是这样），间隔型规则离线久了会攒很多。这一批只给出出口（取消得了、删规则清得掉）；「合并成一条 / 跳过错过的 / 加 TTL」是策略，留给所有者。
- admin 仍可给不存在的 Agent 建规则（与下发任务一致；租户凭据只能对本租户已绑定的 Agent 建）。写错 ID 的规则每次到点攒一条、没人执行——删掉规则即可一并清掉。
- 已投递出去、Agent 又掉线的任务，取消仍回 404（它可能在 Agent 上正在跑，Relay 不能替它作废）；reaper 超时把它退回 pending 之后可以取消。
- MCP 服务器（Go）里的 cron 工具还是 list / add / delete 三个，没有 enable / disable（它的 add 不带禁用选项，建不出需要启用的规则）。
- Go SDK 的 `CronService` 也还是 `List` / `Add` / `Delete` 三个方法：没有 `Enable` / `Disable`，`Delete` 不返回一并作废的条数，`CronRule` 不带 `last_run` / `next_run`（服务端应答里有，结构体没接）。这一批没动，下一批补。
- REST 建规则的 `timeout` 不限范围（≤ 0 按 60 秒；MCP 工具限 1 ~ 86400）——没动。
- 只在一台 Windows 机器上量过；Linux 的路径（`/proc`、方言）没量。

### 顺带：做这一批时自己撞到的几件事

- ★**bbolt 的 `Batch` 闭包可能被调用多次。** `CancelIfPending` 第一版把「改没改成」记在闭包里；与投递并发的用例第三轮就报「作废成功 1 次、投递成功 1 次」——同一批里别的调用报错时整批回滚、去掉出错的那个再跑一遍，第一次调用里改成了、事务却回滚了，记下的成功是假的。结果只能看 `Batch` 返回的 error，闭包每次按当下的事务重算。
- ★**改了函数的前置条件，先 grep 全部调用点。** `executeRule` 现在要求规则在库里；三条既有用例拿没建过的规则直接调它——全量跑了一遍才看到。
- **编辑工具的锚点是模糊匹配的**：把 `entryMap` 写成 `entrymap` 它也替换成功了（替换文本是对的）——锚点拼错不报错，别拿「替换成功」当「锚点写对了」。
- **多行 `node -e` 在这个执行环境里静默不跑**（又撞两次）：没有输出、后面用 `;` 分隔的命令照常执行，看起来像什么都没发生。脚本一律落文件。
- **grep 的模式以 `/` 开头会被当成选项**（本机的 grep 是 ugrep）：`'/api/crons'` 既不输出也不报错——用 `-e`。
- **真机脚本对修前 / 修后要同一份、判定同一套**：第一版把策略问题也判成 FAIL（修后也不会过）；改成 NOTE 记录数字、只对修得掉的判 FAIL，修前 / 修后用同一份脚本各跑一遍。第一遍最终对照里修前还多了一条「校验用的规则没删干净」——脚本拿文本模式的输出找规则 ID（不是 JSON），修前的 CLI 建出来的那条规则没删掉；改成 `-o json` 取 ID，两边各重跑一遍。
- ★**门禁脚本自己的判定也会错**：存储稳定性那一步数的是「PASS 10 FAIL 0 SKIP 0」结尾的行，把并发用例的两条子用例行（`/bolt`、`/memory`）也数了进去——「恰好 3 条」数出 5 条、判 BAD，而那一遍本身 exit 0、3 条 × 10 遍全过。判定改成只数顶层用例行，这一步单跑重跑是绿的；整条链其余每一步都是 ok。数行数的判定，先看一眼被数的行长什么样。
- **机器可用内存被占光时 Go 链接器直接 fatal error: out of memory allocating heap arena map**（当时可用 0 MB、提交 50 GB / 61 GB，都是别的会话与应用）：不是代码问题；等内存回来再跑（等内存的脚本每 30 秒量一次，≥ 2.5 GB 才继续），不动别人的进程。

## [未发布] — 2026-12-27 控制台六处：结果流在「概览」页签、Agent 掉线后仍显示在线、终端按 Enter 不换行、输入被拦没有提示、file（读）内容乱码、取消被拒没有提示（测试 1319 → 1320）

第五轮第三十九批，接第三十八批。前两批把控制台的「下载」「上传」各过了一遍；这一批把其余入口逐个在真机上过：概览指标、任务下发（powershell / script / file / screenshot）、取消、批量、交互式终端、任务历史、审计。真 Relay + 真实 Agent（前台模式）+ 无头 Chromium，在页面上点、填、看——脚本按用户会走的路一步一步走，每项给 PASS / FAIL（`D:/Temp/reins-r3/tools/b39-sweep.mjs`）。

### 真机量到的六处（修前 = ba23acf，与主线相同）

1. **在「任务执行」里点「下发任务」，当前页没有任何反馈。**「实时结果流」面板在「概览」页签里，卡片画在看不见的地方（实验：执行中卡片上取消按钮的尺寸是 0×0，父链是 `#result-stream → … → #page-overview（display:none）`）。要看结果得自己切回「概览」，「取消」也在那里。
2. **Agent 掉线之后，左侧列表一直显示它在线。** Relay 已记「离线」、指标面板「在线 Agent 0」，17 秒后左侧仍是「在线 Agent (1) · ● 在线」；选着它下发任务只会得到「agent 不在线」。两条路各缺一半：SSE 的 `agent_offline` 帧把 `agent_id` 放在顶层（这一帧没有 data），页面只在 `data.agent_id` 里找，整帧被丢掉；每 10 秒的兜底轮询 `refreshAgents` 里 `onlineIds` 算好了却从没用它删过任何东西（注释写着「列表里没有的视为离线」）。
3. **终端里按 Enter 不执行命令。** Enter 是输入框上的内联 `onkeydown`，只发文本不带换行：输出区停在 `PS …> Write-Output a`，下一条命令粘在同一行上（点「发送」执行的成了 `Write-Output aWrite-Output b`）。「发送」按钮自己补了换行，所以只有 Enter 是坏的。
4. **终端输入被 Relay 拦下时页面没有一句话。** 输入 `Format-Volume` → `/api/shell/input` 回 403，页面不看应答也不看异常，输入就这么没了。
5. **file（读）任务的内容是乱码。** `atob` 给的是「一个字符一个字节」的二进制串，直接当文本显示：含「第二行」的文件在卡片与历史详情里都是 `ç¬¬äºè¡`；GBK 的文件（中文 Windows 上 `Set-Content` / cmd 的重定向写出来的）是一串 `¼òÌåÖÐÎÄ`。
6. **取消被拒时没有下文。** Agent 掉线后点卡片上的「取消」，Relay 回 404「agent 不在线」，页面什么都不说，卡片继续挂着「执行中」。

### 修复（`relay/web/app.js`、`relay/web/index.html`，三份副本同步；Relay / Agent 的 Go 代码没动）

- 「实时结果流」面板从「概览」挪到「任务执行」，排在「下发任务」正下方；「概览」只剩「运行指标」，下面留一句指路（下发任务、结果流、批量、终端、文件传输都在「任务执行」——原来靠结果流的空状态提示「去任务执行页下发」）。
- `refreshAgents`：应答正常（2xx 且带 `agents` 数组）时，把列表里没有的 Agent 从 `state.agents` 里删掉；选中的那个没了就清掉选中、表单回到「请先选择 Agent」。应答比最近一次 agent 事件旧时这一轮不删（否则刚上线的事件会被晚到的旧应答抹掉，下一轮才回来）。
- `agent_offline`：`agent_id` 从帧的顶层或 `data` 里取（`eventAgentID`）。
- 终端：输入框与「发送」「关闭」按钮的事件改用 `addEventListener`（`attachShellControls`），Enter 与「发送」是同一个函数，发「输入框里的内容 + 换行」；空输入发一个换行。`__sendInput` 看应答：Relay 拒绝（403 / 404 / 502）或网络错误时，在终端里写一行红字 `[发送失败: <原因>]`（文本节点）。
- `decodeB64Text`：base64 → 字节 → 纯 ASCII 原样；带 BOM 的按 BOM（UTF-8 / UTF-16LE / UTF-16BE）；其余按 UTF-8；解出来带替换符、又不是合法 UTF-8 的按 GBK 再解一次（GBK 也解不出替换符才采用）。结果卡片与历史详情共用。
- `__cancelTask`：应答不是 2xx 时弹出「取消失败: <Relay 给的原因>」。

### 验证

- 新增 1 个测试函数（relay 454 → 455，测试文件 82 → 83），全仓 1319 → 1320。`TestConsoleResultStreamOnOpsPage`：三份 `index.html` 里 `#result-stream` 都在「任务执行」页签内、「下发任务」表单之后——**修前红**（`b39-red-layout.txt`）。
- 控制台检查工具（`relay/testdata/console_harness.js`）加五个阶段：`agent_offline` 的真实帧形状（`{"agent_id":…,"data":null}`）、取消被拒（404）后的提示、file（读）内容（UTF-8 / UTF-16LE 带 BOM / GBK 不带 BOM / 纯 ASCII；结果卡片与历史详情）、终端（Enter 发「内容 + 换行」并清空输入框、普通按键不发送、空输入点「发送」发一个换行、关闭按钮、输入被拒 403 与网络错误时终端里的说明）、轮询剪枝（应答里没有的拿掉、选中的没了表单复位、应答比事件旧时不删而下一轮才删、出错的应答不清空列表）。**新工具 + 旧 `app.js` = 13 条违规，全部落在这五个阶段；新 `app.js` = 0 条**（`b39-harness-old.json` / `b39-harness-new.json`）。
- 变异体 15 个全部被杀：「轮询不拿掉不在线的 Agent」「不看应答是不是比事件旧」「出错的应答也拿来删」「`agent_offline` 只认 `data.agent_id`」「取消被拒不提示」「Enter / 发送不带换行」「输入框不挂 keydown」「输入被拒时不写原因」「还是把 `atob` 的二进制串当文本」「不认 UTF-16LE 的 BOM」「不按 GBK 再解一次」「结果流挪回「概览」」「任何按键都发送」「选中的 Agent 掉线后表单不复位」「输入遇到网络错误时不说明」。页面文件的三份副本一起变异——否则「三份逐字节一致」那条用例会替所有变异体挨刀。
- 真机端到端：同一份脚本跑两遍（修前 = ba23acf；修后 = 工作树编出来的 Relay）。修前 39 项过、8 项红（就是上面六处：结果区看不见 1、乱码 4、Enter 1、被拦没提示 1、掉线不消失 1）；修后 47 项全过、0 项红、32 条记录。其余入口两边都过：概览指标、powershell / script / file（写）/ screenshot 下发、取消成功后的卡片（「✗ 失败 · 错误: 任务被取消」，Relay 里状态 cancelled）、批量按标签（1/1、成功率 100%）、任务历史的筛选与行详情、审计的筛选 / 翻页 / 行详情、页面没有脚本错误与 `net::` 错误。关键截图逐张看过。
- 控制台三条用例连跑 30 遍全绿（3 条 × 30 = 90）。
- 门禁：Windows 全量测试 1307 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。
- 顺带（既有用例的竞态）：本批门禁第一遍在 relay 全量处红了一条与这批无关的用例 `TestPowerTaskWithACollidingIDDoesNotOverwriteTheFirstOne`（“Agent 应只收到一条电源任务，实际 0 条”）——电源任务是受理之后异步投递的，用例发完请求立刻数 Agent 收到几条，没等到就判了 0 条。同文件的 cron 撞 ID 用例是同一个写法。两条都改成先等投递到达（3 秒上限）再数；断言本身没变。

### 行为变更（只有控制台页面；没有 API 变化）

- 「实时结果流」从「概览」挪到「任务执行」；「概览」只剩「运行指标」和一句指路。
- Agent 掉线后从列表里消失（收到事件就消失；丢了事件时最迟下一轮轮询，10 秒）；选中它的表单回到「请先选择 Agent」。
- 终端里按 Enter 执行命令（与「发送」相同）；空输入发一个换行。
- 终端输入被 Relay 拒绝或遇到网络错误时，终端里多一行红字说明。
- file（读）任务的内容按 UTF-8 / BOM / GBK 解码显示。
- 取消被拒时弹出原因。

### 边界（如实）

- Agent 掉线后，它没跑完的任务卡片仍显示「执行中」（卡片上没有 Agent 信息；Relay 那边由超时回收），点取消会得到「agent 不在线」。
- 取消成功后的卡片是「✗ 失败 · 错误: 任务被取消」，任务历史里是「已取消」——两处叫法不一样，没动。
- 失败任务的 stderr 头一行带着 Agent 包装器的尾巴（`if (-not $?) { exit 1 }`）、位置指向包装器而不是用户的命令（Windows PowerShell 5.1 的默认错误视图），没动。
- 轮询剪枝只在应答正常时做；Relay 回 5xx 时列表保持上一次的样子。
- file（读）的 GBK 回退由「UTF-8 解出替换符」触发：别的本地编码（Shift-JIS 等）的文本会按 GBK 解成不相干的汉字；二进制文件照旧是不可读的字符。
- 只在无头 Chromium 里量过；Firefox / Safari 没量。

### 顺带：做这一批的验证时自己撞到的几件事

- ★**「按钮点不到」先量尺寸，再读代码。** 取消按钮 Playwright 说「不可见」，我以为是选择器写错，改了两遍脚本；直到把按钮的父链逐层打印出来才看到 `#page-overview（display:none）`——结果区根本不在当前页签上。「尺寸是 0」这一个数比读十遍代码管用。
- ★**兜底逻辑要单独量「兜底」的那一半。** 掉线有两条路（SSE 事件 / 轮询），两条各缺一半，合起来的表现是「从不消失」；只读其中一条会以为另一条是好的。
- **断言要盯住失败时的那个样子。**「按 Enter 后出现新提示符」在修前也过了（第一个提示符出得晚）；改成看第二条命令有没有粘在同一行才对。第一次写的「乱码」判定连方向都反了。
- **界面文字分两次读，会各拿到前后两轮的快照。** 批量进度那条一次读成「0/1」对「完成 100%」，改成一次 `evaluate` 里读。
- **页面文件有三份副本，变异体要三份一起改。** 否则「三份逐字节一致」那条用例替所有变异体挨刀，「全被杀」是假的。
- ★**变异体杀不掉，先怀疑测试自己的桩（第三十八批的教训，这一批又用上一次）。**「轮询不看应答是不是比事件旧」第一遍存活：桩里的 fetch 立刻就有应答，事件到的时候剪枝已经做完了——要逼的那个先后顺序根本没发生。改成让那份应答晚 30ms 到、事件在 5ms 时到，才杀掉。
- ★**停掉后台的门禁，不等于门禁停了。**中途停一遍门禁（任务面板显示「已停止」）再启动新一遍：新那遍被「已有门禁在跑」的守卫拦下，旧那遍的 bash / node / go 链还在跑、日志被两遍混写；更要紧的是变异体那一步正写在工作树里——`mut-orig-b39` 里留着 3 份备份，三份 `app.js` 当时带着变异体。停掉之后要：列进程 → 连树杀掉（`taskkill /T`、`stopgate --kill`）→ 确认 `mut-orig-*` 目录为空 → 核对三份副本的 sha 与停之前相同，再启动下一遍。

## [未发布] — 2026-12-27 上传被拒时的应答：Relay 没读完请求体，大于 256 KB 的文件在浏览器里只看到「网络错误」（测试 1315 → 1319）

第五轮第三十八批，接第三十七批。第三十七批的边界里写着「上传按钮这一批没在真机上过」；这一批开头把它过了：控制台「大文件传输」的「上传」本身是好的（真实 Agent、目标目录存在时，Agent 那头的文件与源文件 sha256 相同）。但目标目录不存在、Agent 拒绝的时候，页面只有一行红字「网络错误」。

原因在 Relay：上传在请求体读完之前被拒（入口的 4xx / 5xx、Agent 回 ready 不接受、没通过鉴权）时，`handleTransferUpload` 一个字节都不读就回错误应答。`net/http` 在处理函数返回之后最多只替它读 256 KB 的请求体；多出来的还在路上时，连接被带 RST 关掉——浏览器里的 XHR / fetch 只看到「网络错误」，读不到 Relay 给的状态码和原因。Go 写的客户端与 curl 对这种「应答先到、连接后关」宽容，所以 CLI 和包内用例一直是绿的。

真机复现（修前 = 4751aff，与主线相同；修后 = 工作树；Windows；两边各起一个真实 Relay + 真实 Agent（前台模式）+ 无头 Chromium，在页面上选文件、点「上传」）：

- 300 KB、目标目录不存在：修前页面只有「网络错误」（Chromium 控制台 `net::ERR_CONNECTION_RESET`）；修后「上传失败: agent 拒绝: 打开文件失败: open …\up\hello.bin.part: The system cannot find the path specified.」。
- 同一个请求用 curl 发：修前 `http=500 sent=262144 recv=169`（Relay 只读了 256 KB 就关了连接，curl 仍拿得到 JSON）；修后 `http=500 sent=307200 recv=169`（整个请求体读完再应答）。
- 1 KB（对照）：两边都显示拒绝的原因（请求体小，Relay 不读也发得完）。
- 目录建好之后（对照）：两边都「✓ 上传成功 307200 bytes」，Agent 那头 sha256 与源文件相同。

### 修复（`relay/router.go`；控制台没改）

- `handleTransferUpload` 外面包一层，原来的处理函数改名 `handleTransferUploadInner`。外层记下处理函数写的状态码，并给请求体套一个读到 EOF / 读出错就记下的探针。
- 处理函数返回时：**应答 ≥ 400 且请求体还没读完** → 替客户端把剩下的请求体读完再返回（`drainUploadBody`，读到的内容丢掉）。错误应答还留在缓冲里，读完了才发出去——客户端先发完、再读到它。
- 两个预算：字节 64 MB、时间 30 秒（`http.ResponseController.SetReadDeadline` 设在连接上），到了就应答；没通过鉴权的请求只给 1 MB / 5 秒。预算的取舍按**出处**记（`markUploadAuthDenied`：401 与归属校验的 403 发生在到 Agent 之前），不按状态码猜——Agent 的路径策略拒绝也是 403，但那是用户自己的上传，给完整预算。
- 请求体已经读完（顺利上传、转发到一半客户端断开）、客户端已经走了、或者请求没有体时不动。

### 验证

- 新增 4 个测试函数（relay 450 → 454，测试文件 80 → 82），全仓 1315 → 1319。
  - `TestUploadRefusalDrainsRequestBodyBeforeAnswering`（`transfer_upload_drain_test.go`）：请求体 600 KB；Agent 不接受（500）、Agent 不在线（404）、sha256 写错（400）、缺 path（400）、错 token（401）、跨租户（403）——每一条都断言「处理函数返回时请求体读到了 EOF」，状态码与原因照旧。**修前红**（`b38-red1.txt`：五条路径上处理函数自己读了 0 / 614400 字节）。外加两条钉预算取舍的：正确 token + Agent 路径策略拒绝 + 2 MB → 读完（完整预算）；跨租户 + 2 MB → 只替读 1 MB 就应答（小预算）。
  - `TestUploadRefusalDrainHasTimeBudget`：请求体发不完（每 150ms 一块 64 KB）→ 300ms 的时间预算到了就应答，读数不超过 8 块。
  - `TestUploadRefusalDrainHasByteBudget`：预算 100 KB、请求体 600 KB → 读完 100 KB 就应答。
  - `TestUploadAcceptedStillStreamsToAgent`（对照）：顺利的上传不受影响，Agent 收到全部 600 KB。
- 变异体 8 个全部被杀：「不替读」「只有 5xx 才替读」「所有拒绝都只给小预算」「鉴权 / 归属校验的拒绝不记」「替读没有时间预算」「替读没有字节预算」「归属校验的 403 不记」「状态码没记下来」。
- 真机端到端（`D:/Temp/reins-r3/tools/e2e-b38.mjs`；修前 = 4751aff）：7 项全过、0 项红、2 条记录（curl 的数与「页面脚本错误」）——上面三组各成断言。状态行的截图逐张看过。
- 本批 14 条上传用例（新 4 + 既有的 10；其中两条各带 2 个子用例）连跑 30 遍全绿（连子用例 18 条结果行 × 30 = 540）：Agent 在 ready 之前 / 校验之前掉线、转发到一半写不出去、等 ready 超时、客户端中途走开——替读这一层没有让任何一条变慢或挂住。
- 门禁：Windows 全量测试 1306 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- 没有 API 变化。被拒的上传在请求体大于 256 KB 时，客户端也能拿到 4xx / 5xx 与原因（此前浏览器里是「网络错误」）。
- 代价：Relay 为每个被拒的上传多读最多 64 MB（没通过鉴权的 1 MB）、最多 30 秒（没通过鉴权的 5 秒）的请求体。

### 边界（如实）

- 预算用完就应答；此时请求体还没发完的客户端仍可能看到连接被关——比预算大的被拒上传没量。
- `SetReadDeadline` 设不上时（ResponseWriter 背后不是 TCP 连接）只剩字节预算，不记日志。
- 转发到一半失败（Agent 掉线）的 5xx 也走同一条替读：最多多读 64 MB 才应答。
- 只在无头 Chromium 里量过；Firefox / Safari 没量。
- 控制台的提示文字没动：被拒时显示「上传失败: <Relay 给的原因>」（页面本来就写好了，只是以前读不到）。

### 顺带：做这一批的验证时自己撞到的几件事

- ★**变异体杀不掉，先怀疑测试自己的桩。**「替读没有时间预算」的变异体第一遍存活：时间预算用例里，我自己的状态码记录器（测试用的 ResponseWriter 包装）没写 `Unwrap`，生产代码的读超时设不到连接上——用例照样绿，因为请求体写得快，字节预算先到。补上 `Unwrap` 之后才看到第二层：时间预算根本没被逼出来。请求体改成每 150ms 一块，变异体才被杀。一条用例过了两次绿，才真的盯住了它要盯的东西。
- ★**「客户端读不到应答」的根因在服务端的读法，不在页面的写法。**浏览器报「网络错误」时，先用 curl 发同一个请求：curl 拿得到 500 的 JSON、浏览器拿不到，差的就是那 256 KB 之后连接怎么关。
- **上一批的边界是这一批的入口。**「上传按钮没在真机上过」是上一批如实写下的；开头只打算把它过了，顺手就撞上了这个。
- **派生脚本别用 sed 猜上一次的文案。**从上一批的门禁脚本派生时，sed 没匹配上标题那一行（措辞和我记的不一样），注释留着上上批的名字，门禁照样跑绿；改成每处替换都断言恰好命中。
- **状态码记录器要放行底层能力。**包装 `ResponseWriter` 的桩，`Unwrap` / `Flush` 少一个，被测代码调到底层的能力就静默失效。

## [未发布] — 2026-12-27 控制台「下载文件」：从上线起就没成功过——GET 打在只认 POST 的路由上，下载被浏览器取消、页面还写「下载已启动」（测试 1314 → 1315）

第五轮第三十七批，接第三十六批。控制台「任务执行」页底部「大文件传输」里的「从 Agent 下载」：

- 路由 `/api/transfer/download` 从 J2（`bc3e200`）起注册的就是 `POST /api/transfer/download`——GET 一律 405。
- 控制台的按钮从首版（`73ddbbd`，内嵌 Web UI）起发的是 GET：先是没写 method 的 `fetch()`；Q3（`ee9bae5`，v4.8.0 起）为了不把大文件读进内存，改成隐藏的 `<a download>`——还是 GET。
- 结果：点「下载」，浏览器里出现一个被取消的下载（Chromium 里 `failure = canceled`，没有文件），页面 2 秒后写「✓ 下载已启动（浏览器原生下载管理器）」。Relay 拒绝（Agent 不在线、路径策略、凭证丢了）与顺利下载在页面上长得一模一样。
- 没被发现的原因：控制台的下载没进过任何真机验证；夹具（`console_harness.js`）的阶段里有「上传」没有「下载」；Relay 侧的下载用例都是 POST，没人问页面上那个按钮发的什么。

真机复现（修前 = 4a1a4a6，与主线相同；修后 = 工作树；Windows；两边各起一个真实 Relay + 真实 Agent（前台模式）+ 无头 Chromium，选中 Agent、填路径、点「下载」，用 `page.on("download")` 把文件真的下下来）：

- 文本文件：修后下到的 32 字节与 Agent 上的文件逐字节相同，文件名 `hello-1.txt`（取自 Relay 的 `Content-Disposition`），页面写「✓ 下载已交给浏览器」；修前下载项 `canceled`、没有文件，页面写「✓ 下载已启动」。
- 3 MB 随机文件：修后 sha256 与源文件相同；修前同样 `canceled`。
- 路径不在 Agent 的允许根目录里：修后不落盘，页面红字「下载失败: agent 拒绝: 路径策略拒绝: 路径 … 不在任何允许根目录内([…\workspace …])」；修前照样 `canceled` + 「下载已启动」。
- 清掉同源 cookie 再点：修后不落盘，页面「下载失败: 无效的鉴权 token」；修前照样 `canceled` + 「下载已启动」。
- 审计：修后 `file_download` 两条（文本 + 3 MB）；修前 0 条（405 在鉴权之前就回了）。
- 两边页面脚本错误都是 0；状态行的截图逐张看过。

### 修复（控制台三份副本的 `app.js`；Relay 的代码没动）

- `__downloadFile` 改成**隐藏表单 POST 到隐藏 iframe**：`<form method="post" action="/api/transfer/download?…">`、`target` 指向一个 `display:none` 的 iframe（`#xfer-dl-frame`，第一次下载时创建、之后复用）。
  - 为什么是表单：这个路由只认 POST；凭证走同源 cookie（`reins_token`），`Authorization` 头设不了；浏览器原生流式落盘，不把文件读进内存（保住 Q3 的初衷）；文件名取 Relay 的 `Content-Disposition`。
  - 为什么是 iframe：Relay 拒绝时回的是 JSON——能在 iframe 里显示的应答才会触发 `load`；真正的附件下载不会让 iframe 导航。`load` 里读 `contentDocument.body.innerText`，把 Relay 的 `error`（转义）写进 `#xfer-progress`；不是 JSON（网关的 HTML 错误页）就给前 200 字。
  - 被拒之后定时器不再把提示翻成成功；顺利时 2 秒后只说「已交给浏览器（进度与保存位置看浏览器的下载管理器）」——不说「已启动」，更不说「成功」。
  - 表单 `submit()` 之后立刻拿掉不影响下载（真机试过：立刻拿掉 / 不拿掉 / 100ms 后拿掉，三种都下到了完整文件）。
- 路由不放开 GET：新增 `TestTransferDownloadRejectsGET`（GET / HEAD → 405 + `Allow: POST`；POST 进得到处理函数）。能从 Agent 往管理员机器上拉文件的下载，不做成一个链接就能触发的 GET。

### 验证

- 控制台夹具（`relay/testdata/console_harness.js`）多一个「下载」阶段：提交的是 `method=post` 的表单、地址 / 路径 / `transfer_id` 对、指向 `#xfer-dl-frame`；不点隐藏 `<a>`；Relay 拒绝（JSON）时提示里有「下载失败」和 Relay 给的原因（转义后原样出现）、之后定时器不翻成成功；非 JSON 应答也要显示；顺利时定时器之后是「已交给浏览器」。桩 DOM 补了 `submit()` / `removeChild()` / `contentDocument`。**修前的 `app.js` 上红**（`b37-console-red.txt`，四条：没提交表单、点了隐藏 `<a>`、提示是「下载已启动」、两次下载零次表单）；修后绿。
- 新增 1 个测试函数（relay 449 → 450，测试文件 79 → 80），全仓 1314 → 1315。`TestTransferDownloadRejectsGET` 是契约钉子——Relay 这一批没改，修前修后都绿；红在夹具。
- 变异体 12 个全部被杀：控制台「表单用 GET」「不指向隐藏 iframe」「不提交表单」「被拒不记状态」「失败原因不转义」「被拒之后定时器照样写成功」「改点隐藏 `<a>`」「地址不带 transfer_id」「iframe 不登记 id」「iframe 载入了应答也不报」「不显示 Relay 给的原因、写死一句」（三份副本一起改）；Relay「下载路由也认 GET」（被新用例杀）。
- 真机端到端（`D:/Temp/reins-r3/tools/e2e-b37.mjs`；修前 = 4a1a4a6）：11 项全过、0 项红、2 条记录（「弹出来的 alert」与「页面脚本错误」各一条）——上面五行各成断言。
- 本批 13 条用例（新 1 + 控制台 2 + 既有的下载用例 10）连跑 30 遍全绿（13 × 30 = 390）。
- 门禁：Windows 全量测试 1302 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- 没有 API 变化。控制台「下载」从 GET 改成 POST（同源 cookie 带凭证），不再写「下载已启动」这种没根据的话。

### 边界（如实）

- 页面只能说「已交给浏览器」：进度、保存位置、成没成，页面看不到（浏览器原生下载管理器的事）。
- 新控制台对旧 Relay 照样能用（Relay 这一批没改）。
- 只在无头 Chromium 里量过；Firefox / Safari 的「表单 POST 到 iframe」与 `<a download>` 拿到 405 时的表现没量。
- Agent 掉线的情形在页面里造不出来（列表里没了这个 Agent，按钮只会弹「请先选择 Agent」）；Relay 侧「不在线 → 404」有包内用例。
- 上传按钮（XHR POST）这一批没在真机上过。
- 文件名取自 Relay 的 `Content-Disposition`（`filepath.Base(path)` 原样放进引号里）；非 ASCII 文件名靠浏览器自己解，没单独验。

### 顺带：做这一批的验证时自己撞到的几件事

- ★**动手前写下的「浏览器把 Method Not Allowed 存成目标文件」是错的。**真机量到的是 Chromium 把这个下载取消（`failure = canceled`，把 `<a>` 留在 DOM 里也一样）。注释、用例说明、夹具提示都按量到的改了。没量之前别写结论。
- ★**首版其实更诚实。**`fetch()`（GET）拿到 405，应答不是 JSON、`resp.json()` 抛错，页面显示「错误: …」；Q3 为了不占内存换成 `<a download>`，从此点下去什么都看不出来。改调用方式时要确认请求本身（method / 鉴权 / 应答怎么读）没变。
- **Agent 前台模式只允许 `[exe 目录\workspace, exe 目录]` 里的路径**：第一次真机把文件放在别的目录，两边都被路径策略拒绝——「拒绝的原因能显示出来」倒是先看到了。
- **「Agent 掉线」那一步走不通**：列表里没了这个 Agent，`selected` 被清空，点「下载」只弹 alert，两边都到不了 Relay，证不了任何东西 → 去掉。
- **截图里状态行在首屏以下**：先把 `#xfer-progress` 滚进视口再截。
- **工具的小坑**：Bash 工具的 heredoc 会吃掉反斜杠（JS 正则里的 `\(`、路径里的 `\\` 到了文件里只剩一个）——要留反斜杠的脚本用编辑器写；多行的 `node -e` 会静默不执行——写成脚本文件。
- **门禁被自己的启动命令挡了一下**：启动命令里带了工作树路径，`stopgate` 把启动器自己数成了「另一个门禁」→ 启动命令里不要带工作树路径。

## [未发布] — 2026-12-27 控制台的「SIEM 导出」：看不到截断、出错只有一串 JSON、默认只给 1000 条、没有文件名（测试 1313 → 1314）

第五轮第三十六批，接第三十五批。控制台「审计日志」页的「SIEM 导出」走的是 `window.open("/api/audit/export?format=json&since=…")`：

- 不带 `limit`，一次只拿到默认的 1000 条；第三十四批给导出加了 `X-Audit-Truncated`，可新标签页里没人读这个头——窗口里超过 1000 条时拿到的就是最早的 1000 条，没有任何提示。
- Relay 回 400 / 503（参数写错、审计没启用）时，新标签页里只有一串 JSON（`{"error":"since 不认识 …"}`），审计页上什么都不显示。
- Relay 没给文件名，浏览器拿地址的最后一段当文件名——一个没有扩展名的 `export`。

真机复现（修前 = ab1b017，与主线相同；修后 = 工作树；Windows；真实 Relay + 无头 Chromium，在各自的「审计日志」页选「全部」后点「SIEM 导出」，把文件真的下下来数行数）：

- 30 条：两边都下到 30 行；文件名修前是 `export`，修后是 `audit-<YYYYMMDD-HHMMSS>.ndjson`；修前页面上没有提示，修后有「✓ 已导出 audit-….ndjson」。
- 20050 条：修前下到 **1000 行**、页面上没有任何提示；修后下到 **20000 行**（上限），页面上提示「这个范围里的记录超过 20000 条,文件里是最早的 20000 条;更新的记录请缩小时间范围,或按事件 / Agent 筛选后再导(文件名)」。
- `since` 写成 `7x`：修前弹出一个新标签页、里面是 `{"error":"since 不认识 \"7x\":…"}`、审计页没有提示；修后不落盘、不弹页，审计页上红字「导出失败 HTTP 400: since 不认识 "7x":写成 30m / 24h / 7d 这样的时长,或毫秒时间戳;0s = 不限」。

### 修复（`relay/audit_siem.go` + 控制台三份副本的 `app.js`）

- **Relay**：导出应答带 `Content-Disposition: attachment; filename="audit-<YYYYMMDD-HHMMSS>.<ext>"`（json → `.ndjson`、cef → `.cef`、syslog → `.log`；只用 ASCII；`auditExportFileName`）。浏览器另存、`curl -J`、别的下载方都读它。头在写正文之前设，参数错（400）时不带。
- **控制台**：`__exportAudit` 改成 `apiFetch` 取 → blob → 隐藏的 `<a download>` 落盘：
  - 带 `limit=20000`（与 Relay 的导出上限一致）。
  - 读 `X-Audit-Truncated`：截断时在筛选栏下面（第三十五批加的 `#audit-note`）给黄色提示，说清「文件里是最早的 20000 条、更新的请缩小时间范围或筛选后再导」；成功时给绿色「✓ 已导出 <文件名>」。
  - Relay 回 4xx / 5xx：不落盘，红色提示「导出失败 HTTP <状态码>: <Relay 给的原因>」（原因经 `esc` 转义）；应答不是 JSON 时只显示状态码。
  - 文件名从 `Content-Disposition` 取（只留安全字符），没有这个头（新控制台对着旧 Relay）时退回 `audit-<since>.ndjson`。
  - 导出中显示「⏳ 导出中…」；blob 地址 60 秒后释放。
- `deploy/openapi.yaml`：`/api/audit/export` 的 200 应答多一个 `Content-Disposition` 头。

### 验证

- 新增 1 个测试函数（relay 448 → 449，测试文件 78 → 79），全仓 1313 → 1314。
  - `TestAuditExportContentDisposition`（`relay/audit_export_name_test.go`，只用修前代码上就有的东西）：json / cef / syslog 三种格式的文件名与扩展名；截断的导出也带；`format=xml`（400）不带。**修前红**（`b36-red1.txt`）。
  - 控制台夹具（`relay/testdata/console_harness.js`）多一个「导出」阶段：断言请求带 `limit=20000` 与 since / event / agent_id；隐藏链接的地址是 `blob:`、`download` 是 Relay 给的文件名；截断时提示里有「超过 20000 条」；成功时提示「已导出」且只点一次；400 时提示里有「导出失败 HTTP 400」与转义后的原因、不落盘；全程不调 `window.open`。**修前的 `app.js` 上红**（`b36-console-red.txt`，七条）；修后绿。夹具的桩 DOM 多了 `click()` / `remove()`、`headers.get` / `blob()`、`URL.createObjectURL` / `revokeObjectURL`。
- 变异体 11 个全部被杀：Relay「不带 Content-Disposition」「cef 的扩展名写成 log」「文件名不带时刻」；控制台「只要 1000 条」「不看截断头」「失败时不显示原因」「失败原因不转义」「不用 Relay 给的文件名」「不触发落盘」「400 也当成功」「没截断也说截断」（三份副本一起改）。
- 真机端到端（`D:/Temp/reins-r3/tools/e2e-b36.mjs`；修前 = ab1b017；真实 Relay + 无头 Chromium；两边审计文件各 20050 条；`page.on("download")` 真的把文件下下来）：11 项全过、0 项红、2 条记录——上面三组数共 9 条断言（修后 6 + 修前 3），外加窄屏（820 × 620）下截断提示折成三行（63 px 高）、右边在视口内、下沿不压表头、页面没有横向溢出（两边都没有）；页面脚本错误两边都是 0。截图（1280 × 900 下的三种提示、窄屏）逐张看过。
- 本批 5 条用例（新 1 + 控制台 2 + 既有的导出用例 2）连跑 30 遍全绿（5 条 × 30 = 150）。
- 门禁：Windows 全量测试 1301 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- `GET /api/audit/export` 的 200 应答多一个 `Content-Disposition: attachment; filename="audit-<YYYYMMDD-HHMMSS>.<ext>"`。`curl` / 脚本照旧读正文；按地址最后一段起名的下载方现在会拿到带时间戳的文件名（`curl -O` 仍用地址里的名字）。
- 控制台「SIEM 导出」不再开新标签页：在原页面里下载，一次最多 20000 条（此前 1000），截断 / 失败都在页面上提示。

### 边界（如实）

- 导出是文件顺序、旧的在前，截断时留下的是**最早**的 20000 条——「一段一段接着导」仍要靠调用方拿上一批最后一条的 `ts` 当 `since`；控制台不自动接着导，只提示。
- 新控制台对着旧 Relay：拿得到正文与 `X-Audit-Truncated`（第三十四批起），但没有 `Content-Disposition`，文件名退回 `audit-<since>.ndjson`；旧控制台对新 Relay 没有变化（仍是新标签页下载，文件名来自新的头）。
- 导出的文件先整个读进浏览器内存再落盘（最多 20000 条；本机 20050 条种子记录的审计文件是 2.3 MB，真实记录带详情会更长）；更多的要分次导。
- 失败原因取自 Relay 的 JSON 应答（`error` 字段）；应答不是 JSON（网关的错误页）时只显示状态码。
- reins-mcp（TS）没动；它不走这个页面。
- 留所有者（此前列的没动）：截断时 `total` 不是实数、查询仍整读审计文件（改前就是这样）。

### 顺带：做这一批的验证时自己撞到的几件事

- ★**加了应答头，要顺着查每个调用方拿不拿得到。**第三十四批给导出加了 `X-Audit-Truncated`，可控制台上唯一的调用方走 `window.open`——响应头对新标签页不可见，这个头页面上从来没读到过。给「会被浏览器直接打开」的端点加头时，页面上那个入口要一起改。
- ★**真机要下到文件才算数。**夹具里的桩 `click()` 只记一笔「点过了」；落不落盘、落几行、文件名是什么，只有真浏览器知道——修前的文件名是 `export`（地址的最后一段、没有扩展名）就是下下来才看到的。
- **真机脚本三处小错**（都是脚本的问题，产品行为是对的）：先等表格里出现行、后才种数据（等 20 秒超时）；取证文件的路径多拼了一层目录；种子的序号两边共用一个计数器（修后那一边从 20050 起种，判定里写的 `t-0 … t-29` 对不上）。每处改完重跑。
- **桩 DOM 少 `remove()`**：控制台落盘后用 `a.remove()` 把隐藏链接拿掉，夹具的桩元素没有这个方法——第一遍里有「`remove is not a function`」，给桩补上。
- **变异体的锚点撞了 5 次**：`if (!r.ok) {` 这一行在 `app.js` 里出现 5 次，锚点改成三行。

## [未发布] — 2026-12-27 审计查询的上限：超过 20000 条时，最新的记录翻不到（测试 1308 → 1313）

第五轮第三十五批。`GET /api/audit/query`（控制台「审计日志」页、reins-mcp 的 `reins_query_audit` / `reins_audit_tail` / `reins_verify_audit_chain` 都走它）有一条单次查询的上限 `auditQueryCap = 20000`。修前的扫描是从文件头开始、数到第 20000 条匹配就停——审计文件是旧的在前，留下的是**最早**的 20000 条；再按新的在前排序、分页。窗口里的记录一超过 20000 条，最新的那些就永远翻不到：应答里 `total` 就写 20000，没有任何「被截断」的标记。

真机复现（修前 = 1c65f2e，与主线相同；修后 = 工作树；Windows；真实 Relay，往审计文件里种 20050 条、`task_id = t-<序号>`、越大越新）：

- `/api/audit/query?since=0s&limit=3`：修前第一页是 `t-19999, t-19998, t-19997`（最早那 20000 条里最新的三条），修后是 `t-20049, t-20048, t-20047`。
- 可翻范围的最后一页：修前 `t-2, t-1, t-0`，修后 `t-52, t-51, t-50`。
- 控制台「审计日志」页时间范围选「全部」（第三十四批才修好的那个选项）：修前第一行是 `seed_19999`、没有提示、分页条写「共 20000 条」；修后第一行是 `seed_20049`、提示「匹配的记录超过 20000 条,只能翻看最新的 20000 条」、分页条写「共 20000+ 条」。无头 Chromium 里截图逐张看过。

### 修复（`relay/audit_query.go` + 控制台三份副本）

- **从文件末尾往前扫**（`queryAuditFile`；两步路径 `filterAuditEntries` 同一个语义，仍是逐位等价的参照）：审计文件的末尾就是最新的记录——留满 `auditQueryCap` 条再碰到一条匹配就停，`truncated = true`；返回前还原成文件顺序（同一毫秒里的记录先后不变）。留满之前不会提前停，所以 `truncated = false` 是确定的「没超」。
- 应答多一个 `truncated`：`true` 表示匹配的记录超过上限、只能翻最新的 20000 条、`offset ≥ 20000` 是空页、`total` 只是下限（= 20000）；`false` 时 `total` 是实数。
- 结果切片的预留容量从「整个文件的行数」收到「最多 `auditQueryCap`」。
- 控制台：应答带 `truncated = true` 时在筛选栏下面给一行提示，分页条的总数写成「共 20000+ 条」（`#audit-note` 元素进了三份 `index.html`，`app.js` 三份同步）。
- `deploy/openapi.yaml` 的 `/api/audit/query` 应答说明同步。

### 验证

- 新增 5 个测试函数（relay 443 → 448，测试文件 75 → 78），全仓 1308 → 1313。
  - 端点级（`audit_cap_test.go`，只用修前代码上就有的东西）：超过上限时第一页是最新的 5 条、可翻范围的最后一页是序号 54 … 50、`offset = 上限` 是空页；`truncated` 与 `total` 的约定（过滤之后不够上限时不截断、`total` 是实数）；没超过上限时照旧；同一毫秒里的记录保持文件顺序。
  - 函数级（`audit_cap_unit_test.go`，和修复一起加）：两条扫描路径在截断带上的语义——8 组过滤（全部 / 租户 / Agent / 事件 + 租户 / 时间下界 / 互斥）与一个照着写一遍的参照实现逐位相同，截断看的是过滤之后的匹配数。
  - 既有的 `TestQueryAuditFileCapTruncation` 改成同时核对「留下的是最新的那一头」与截断标记（此前只数条数——条数对、留的是哪一头，没人管）。
  - **修前红**（`b35-red2.txt`：把修复与改过的旧用例暂存起来、只留新用例对着修前代码跑）：端点级 3 个里 2 个红（第一页 `t-19999 …`、没有 `truncated`），对照组 1 个绿。
- 控制台夹具（`relay/testdata/console_harness.js`）多一个「审计查询被截断」阶段：截断时要有提示、分页条带「+」；不截断时没有提示；`total` 被写成带标记的串时提示里只能出现转义后的文本。**修前的 `app.js` 上红**（`b35-console-red.txt`，三条）；修后绿。
- 变异体 12 个全部被杀：两条路径各自「超过上限不报截断」「不还原成文件顺序」「改回从开头扫」，上限多留一条，应答里不带截断标记；控制台「被截断时不给提示」「总数不带 +」「提示里的 total 不转义」「没截断也给提示」（三份副本一起改）。
- 真机端到端（`D:/Temp/reins-r3/tools/e2e-b35.mjs`；修前 = 1c65f2e；真实 Relay + 无头 Chromium；两边审计文件各 20050 条）：19 项全过、0 项红、2 条记录。API：第一页、可翻范围的最后一页、`truncated` / `total`、`offset = 上限`、过滤之后不超上限（两边相同）、导出（两边相同、仍是文件顺序最早的 3 条）。控制台：两边各自打开「审计日志」页选「全部」，第一行 / 提示 / 分页条如上；页面脚本错误两边都是 0；窄屏（820 × 620）下提示行折成两行、两边页面都没有横向溢出（截图另行目检）。
- 基准对拍（同一台机器、同一份 20 万条的文件、每项 3 遍；结论以 allocs 与字节数为准，本机纳秒噪声大）：不过滤 —— allocs/op 两边都是约 26.0 万，B/op 修前 132.8 MB → 修后 105.5 MB（结果切片不再按整个文件的行数预留），ns/op 中位 223 → 228 ms（噪声里）；按 Agent 过滤（四万条匹配）—— 同样 132.8 → 105.5 MB，中位 226 → 236 ms。恰好两万条的文件两边都是 24.5 MB / 26.0 万次。新增两个基准 `BenchmarkAuditQueryOverCapNoFilter` / `BenchmarkAuditQueryOverCapSparse` 留在仓里。
- 本批 10 条用例（新 5 + 改过的既有 3 + 控制台 2）连跑 30 遍全绿（10 条 × 30 = 300）。
- 门禁：Windows 全量测试 1300 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- `GET /api/audit/query` 匹配的记录超过 20000 条时，可翻的是**最新的** 20000 条（此前是最早的 20000 条）。靠「翻到最后一页拿最早的记录」的脚本，在超过上限的结果集上现在拿到的是空页（`offset ≥ 20000`）。
- 应答多一个 `truncated`（不截断时是 `false`）；截断时 `total` 是下限（= 20000），不是匹配总数。要知道确切总数得把时间窗收窄（`since` 传毫秒时间戳）或按事件 / Agent 筛选；要整段拿用 `GET /api/audit/export`。
- 控制台「审计日志」页被截断时多一行提示，分页条写「共 20000+ 条」。
- `queryAuditFile` / `filterAuditEntries` 多返回一个 `truncated`（包内函数，调用点与用例一并改了）。

### 边界（如实）

- 截断时 `total` 不是实数：确切总数要把整个文件解析完才知道，没做（从末尾扫、扫够就停是为了不让大文件上的每次翻页都变慢）。
- 查询仍把整个审计文件读进内存（`os.ReadFile`，改前就是这样）；几百 MB 的审计文件每次翻页仍是一次整读。
- 控制台的提示要控制台与 Relay 都升级才有：新控制台对着旧 Relay 看不到 `truncated`、不提示，页面上仍是最早的那 20000 条。
- 导出没动（文件顺序、旧的在前、`limit` 截断带 `X-Audit-Truncated`）——「一段一段接着导」与「翻最新的」是两种用途，各走各的端点。
- 真机的截图在 1280 × 900 与 820 × 620 两种尺寸下看过：窄屏下提示行折成两行（42 px 高），仍在面板内、不压表头，两边页面都没有横向溢出。
- 留所有者（此前列的没动）：控制台「SIEM 导出」走 `window.open`、看不到截断头；reins-mcp（TS）没动——它的 `reins_verify_audit_chain`（`limit=500`）这一批之后拿到的才真是最新的 500 条。

### 顺带：做这一批的验证时自己撞到的几件事

- ★**上限截断要留下哪一头，没人定过。**当初加这条上限时只写了「防超大审计文件撑爆内存」，扫描方向照着文件顺序来，留的就是最早的那头；钉着它的用例只数了条数（`len == cap`），没问留下的是哪一头。给「新的在前」的视图加上限，要留的是最新的一头。
- ★**「total 如实反映截断值」不是可验证的话。**`total = 20000` 与「恰好 20000 条」在应答里长得一模一样；客户端要的是一个明确的标记。顺手查了调用方：reins-mcp 的工具说明里写的「默认校验最近 500 条」在这一批之前、超过上限的窗口里校验的是旧记录。
- **用例改了期望，红要重新确认。**`TestAuditQueryOverCapShowsNewest` 里「可翻范围的最后一页」我一开始写成序号 4 … 0（把「最新的 20000 条」和「最早的 20000 条」想混了），更正成 54 … 50 之后把修复暂存起来、只留新用例对着修前代码重跑了一遍红。
- **真机截图被「部署向导」遮罩盖住。**Relay 上没有 Agent 时控制台弹部署引导，第一遍截图整个审计页被压暗；先点「进入控制台」再截。DOM 断言不受影响（它读的是文本），但要看版式就得截干净的那一张。
- **两处脚本小错**：正则文件里用 `printf 'A\nB\n'` 写进去的是换行不是「或」（go test 报「no tests to run」、退出码 0）；把路径用反斜杠拼进 `bash -c`，`tar` 打不开目录。变异体 M8 首版把 `truncated` 整个拿掉，编译不过（变量声明未使用），改成 `truncated && false`。

## [未发布] — 2026-12-27 审计查询 / 导出的参数：控制台「全部」查不出东西，写错的参数悄悄按别的值算（测试 1297 → 1308）

第五轮第三十四批。控制台「审计日志」页的时间下拉选「全部」，发出去的是 `since=0s`——Relay 把它算成「此刻以后」，一条都查不出来。同一页点「导出」，带出去的 `event` / `agent_id` 被忽略：界面上筛了「被拦截」，导出的还是全部。这一批把 `GET /api/audit/query` 与 `GET /api/audit/export` 的参数契约收紧：写错回 400 并说明怎么写，不再悄悄按别的值算。

盘点（修前，每条都有用例与真机对照）：

- `since=0s`：两个端点都算成「此刻以后」（查询 `total=0`、导出 0 行）。查询端点自己的注释写的是「0s=不限」，reins-mcp（TS）的工具说明里也写着 `0s=不限`——在 Relay 上从没成立过。控制台「全部」那个选项发的就是它。
- `since` 写错（`7x`）：查询悄悄不限时间、导出悄悄按 1 小时——同一个值，两个端点两种悄悄。
- `since=7d`：Go 的 `time.ParseDuration` 不认 `d`。导出端点的注释一直写着 `since=1h|24h|7d`，实际 `7d` 落进「写错」那一档、悄悄按 1 小时。
- 导出的 `limit` 用不查错的 `fmt.Sscanf`：`-1` 只给 1 条、`20001` 照收（没有上限）、`abc` 悄悄用默认的 1000。
- 查询的 `limit` 越界（0 / 501 / 非整数）悄悄按 50，`offset` 非法悄悄按 0。
- 导出忽略 `event` / `agent_id`；控制台的「导出」一直带着这两个参数，源码里的注释写着「export 未实现 event 过滤时被忽略，行为无损」。
- 导出的 `format` 写错（`xml`）悄悄按 json；`CEF`（大写）也按 json。
- 导出被 `limit` 截断时没有任何标记——SIEM 拿到一个看着完整的文件。

真机复现（修前 = 862a417，与主线相同；修后 = 工作树；Windows；真实 Relay + 2 台 Agent + CLI；两边各起一套，用真操作造出 8 条记录——3 次任务提交 + 3 次结果 + 建 / 删各一条定时任务——再往审计文件末尾种 2 条 3 小时前的记录，然后对两个端点各打 21 组参数）：

- 查询：`since=0s` → `total=0`；`since=7x` → 200、`total=10`（悄悄不限）；`since=7d` → 200、`total=10`（同上，碰巧结果一样）；`limit=501` → 200，应答里 `limit=50`；`offset=-1` → 200，应答里 `offset=0`。
- 导出：`since=0s` → 0 行；`since=7d` → 8 行（只有最近 1 小时的，3 小时前种下的 2 条没出来）；`since=7x` → 200、8 行；`limit=-1` → 1 行；`limit=abc` → 10 行（默认 1000）；`limit=20001` → 200；`limit=2` → 2 行、没有任何标记；`event=cron_added,cron_deleted` → 10 行（被忽略）；`agent_id=e2e-agent-02` → 10 行（被忽略，这台只有 4 条）；`format=xml` → JSON Lines；`format=CEF` → JSON Lines。

### 修复（`relay/` 2 个文件 + `deploy/openapi.yaml` + 控制台三份副本的一条注释）

- **`since` 两个端点共用一个解析（`parseAuditSince`）**：Go duration（`30m` / `24h` / `168h`）；天数 `7d`、`1d12h`（天数后面可以再接一段 duration；上限 100 年——再大 `time.Duration` 会溢出成负的，「最近」就变成「此刻以后」）；毫秒时间戳；`0` / `0s` / `0d` = 不限时间。写错一律 400，说明怎么写。查询端点不传 `since` 仍是不限、导出不传仍是最近 1 小时（两个默认都没动）。
- **查询的 `limit` 只认 1 ~ 500 的整数、`offset` 只认 ≥ 0 的整数**，写错 400 并带上原值。
- **导出**：`format` 只认 `cef` / `syslog` / `json`（不分大小写，默认 json），写错 400；`limit` 只认 1 ~ 20000 的整数（默认 1000）；`event`（逗号分隔多值）与 `agent_id` 生效，语义与查询端点相同（精确匹配；租户范围照旧由服务端绑定身份决定）；导出被 `limit` 截断时应答头带 `X-Audit-Truncated: 1`。导出读的文件改成 `r.audit.Path()`（与查询端点同一个来源；生产里就是 `dataDir()/audit.log`）。
- `deploy/openapi.yaml`：`/api/audit/export` 补全参数与 400 / 503 应答、`X-Audit-Truncated` 头；`/api/audit/query` 的 `since` 说明更正、补 400。控制台三份 `app.js`（`relay/web/`、`console/web/`、根目录 `web/`）里那条「export 未实现 event 过滤时被忽略」的注释同步改掉（只改注释，三份仍逐字节相同）。

### 验证

- 新增 11 个测试函数（relay 432 → 443，测试文件 73 → 75），全仓 1297 → 1308。
  - 端点级 9 个（`audit_params_test.go`，只用修前代码上就有的东西）：`since=0s` 两个端点都是不限；`7d` 两个端点都认、导出不传 `since` 仍只有最近 1 小时；7 种写错的 `since` 两个端点都 400 且说明 `since`；导出 `limit` 的 7 种非法值 400、上限 20000 通过；截断头（`limit=2` 给最早的 2 条 + 头；没截断不带；cef / syslog 也带）；`event` / `agent_id` 过滤 6 组（过滤之后再算 limit）；`format` 写错 400、`CEF` 大写按 cef 导出；查询分页 8 种非法值 400、`limit=500` 与超过总数的 `offset` 照常。
  - 函数级 2 个（`audit_params_unit_test.go`，和修复一起加、在修前代码上编译不过）：`parseAuditSince` 26 组（时刻钉住，含天数上限的三组）；`exportAuditEntries` 的租户范围与「截断看过滤之后」。
  - **修前红**（`b34-red1.txt`）：端点级 9 个全红。其中导出那几个在修前红的原因是「0 行」——修前的导出处理函数读的是 `dataDir()/audit.log`（测试 Relay 的审计文件在别处），所以导出这一侧每个缺陷的实物证据是真机对照（修前的二进制读真实文件），不是单测。
- 变异体 17 个全部被杀：时长为 0 按「此刻」算、不认识的写法当不限、不认 `7d`、天数不设上限、查询 / 导出各自「`since` 写错悄悄按默认」、查询 `limit` / `offset` 不校验、导出 `limit` 不查范围、`format` 不校验、`format` 不分大小写、截断不带标记、截断了不报、`event` / `agent_id` / 租户 / 时间下界四个过滤各被忽略。
- 真机端到端（脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b34.sh`，探测清单 `probes-b34.txt`，判定 `judge-b34.js`）：47 项全过、0 项红、3 条记录。修后每一组参数都有硬断言；修前的基线逐条成立（见上面的数）。两边合法的请求（`limit=500&offset=0`、`event=` 过滤、不传 `since` 的导出、cef / syslog）结果相同。
- 新用例连跑 30 遍全绿（11 条 × 30 = 330）。
- 门禁：Windows 全量测试 1295 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- `GET /api/audit/query`：`since=0s` / `0` 从「此刻以后」变成**不限时间**（查询端点注释与 reins-mcp 工具说明里写的一直是这个）；`since` 写错、`limit` 不在 1 ~ 500、`offset` 不是非负整数 → 400（此前 200，悄悄用默认值）。
- `GET /api/audit/export`：`since=7d` 从「悄悄按 1 小时」变成**最近 7 天**；`since=0s` 是不限；`event` / `agent_id` 生效（此前被忽略）；`format=CEF` 这类大写按 cef 导出（此前悄悄按 json）；`since` / `limit` / `format` 写错 → 400（此前 200）；截断时多一个 `X-Audit-Truncated: 1` 头。
- 靠「写错也有人接」的脚本（比如给查询传 `limit=1000`）现在会拿到 400。
- 导出仍是文件顺序（旧的在前），`limit` 截断时留下的是**最早**的 limit 条；要接着导，把上一批最后一条的 `ts`（毫秒）当 `since` 再请求一次——同一毫秒里的记录会重复出现，不会丢。

### 边界（如实）

- 控制台的「导出」走 `window.open` 下载，看不到 `X-Audit-Truncated`；它也不传 `limit`（默认 1000）——窗口里超过 1000 条时，控制台用户拿到的仍是最早的 1000 条、没有提示。改成 fetch + 提示留作下一批的候选。
- 导出「最早的在前 + 截断」适合一段一段接着导，不适合「只要最新的 N 条」；没有 newest-first 的参数。
- reins-mcp（TS）没动：`reins_query_audit` 说明里的 `0s=不限` 这一批之后才在 Relay 上成立；它把 `limit` 原样透传，超出范围现在会得到 400 的说明（此前悄悄按 50）。
- 真机只在 Windows 上跑过；控制台没在真浏览器里点（两个端点的调用点逐个核对过：查询 `limit=20&offset=…&since=<下拉>`、导出 `format=json&since=<下拉>&event=…&agent_id=…`，下拉的四个值 `1h` / `24h` / `168h` / `0s` 都在契约内）。
- 种进审计文件的 2 条旧记录没有重算 hash chain（只用来区分窗口），真机脚本不核对那两条的链。
- 留所有者（此前列的没动）：`power …` / `proc kill` 的二次确认在非交互下按「已取消」收尾、退出码 0；`task run` 等结果期间任务被取消的退出码；专门的退出码。

### 顺带：做这一批的验证时自己撞到的几件事

- ★**真机对照第一遍 11 条红全是脚本的**，三处错叠在一起：(1) 探测名 `ECEF` 与 `Ecef` 在 NTFS 上是同一个文件（大小写不敏感），后一个把前一个的结果覆盖——判定读到的「修前 `format=CEF` 是 text/plain」其实是 `format=cef` 的结果，差点当成「修前已经不分大小写」去改结论；(2) 给修前基线的 limit / 过滤探测都带了 `since=0s`，而修前 `0s` 本身就是「此刻以后」，修前恒为 0 行，量不到 limit / 过滤的行为；(3) `cron add -o json` 的 id 字段叫 `id`，按 `cron_id` 取没取到，删除那一步没发生。修前一侧「不该成立」的断言红了，先怀疑探测、再怀疑产品——这次是两侧的数对不上（修后 `format=cef` 给 1 行，修前 0 行却标着 text/plain）才看出来的。探测清单抽成单独文件，判定开头自检「名字不能只差大小写」。
- **端点级用例在修前红，未必红在缺陷上**：导出那几个在修前红是因为 0 行（修前读的是另一个路径）。红的证据要能指向缺陷本身——所以导出这一侧的实物证据用真机（修前的二进制读真实文件），再用变异体逐条把修复「改回去」。
- **文档写了不等于成立**：查询端点的注释和 reins-mcp 的工具说明都写着 `0s=不限`，查调用点时才看到——这个契约从来没在 Relay 上实现过，是这一批才做成的。
- **控制台 `app.js` 有三份。**改注释时只同步了 `relay/web/` 与 `console/web/` 两份，门禁里的 relay 全量被 `TestConsoleAppCopiesIdentical` 拦下（根目录还有一份 `web/app.js`）——改注释之前单独跑的那一遍 443 / 0 是在改之前跑的，不算。

## [未发布] — 2026-12-26 清单的顺序：Agent 列表、capabilities、批次进度每次运行的先后都不一样（测试 1286 → 1297）

第五轮第三十三批。`reins agent list` 这一次是 `01,02`、下一次是 `02,01`；同一台 Agent 的 capabilities 先后每次都换；`batch watch` 每次轮询行的先后都重排；`agent list` 文本里 `[env=e2e,role=slave]` 的标签先后也在换。这些清单没有一个说得出「第几行是谁」。第三十二批的真机对照把它们记成「Relay 既有的不确定」、留作候选，这一批把它做掉。

盘点（源头）：

- Relay 的 Agent 注册表是 map。`Snapshot()` / `SnapshotForTenant()` / `FindByTag()` / `FindByTagForTenant()` 按遍历序返回——`GET /api/agents` 与跟着它的 `agent list` / `inventory` / `tag list` / `topology` / `diagnose --tag` / `exec --tag` 的目标顺序都从这里来。
- 每台 Agent 的 `capabilities` 按 Agent 上报时的顺序存。Agent 那头（`executors.Dispatcher.Types()`）也是 map 序，同一台 Agent 两次注册的先后不同。
- 批次进度 `BatchProgress.Snapshot().States` 是 map——`batch status` / `batch watch` 每次轮询行序都换一遍。
- 智能调度 `SelectBestAgentForTenant`：候选来自 map 序的快照，同分时稳定排序保留遍历序——等于随机挑一台。
- CLI 自己拼输出的五处：`agent list` 文本模式每台的标签（`for k, v := range a.Tags`）、`inventory --format csv` 的 tags 列、`history` 文本的三段统计（按状态 / 类型 / Agent）、批量诊断 `diagnose`（连带一次性的 `health-check`）把并行结果放进 map 再按遍历序打印、`workflow run` 的变量替换（按 map 序逐个 `ReplaceAll`——一个变量的值里含另一个变量的占位符时，展得开展不开看哪个先被替换；`deploy run` 早就是单遍扫描的 `substituteVars`）。
- 本来就有序、没动的：任务列表（时间倒序，再按 TaskID）、DAG 列表与节点、cron 规则（bbolt 游标）、Agent 归属绑定（JSON 的 map 键）、`tag list` 的标签（`formatTags` 排了序）、`exec` 的结果（第三十二批排的）、CLI 其余本地的 map 遍历（diagnose 的对比 / `net ports` 的状态表 / snapshot 的集合都排了序，sync 走通道）。

真机复现（修前 = 54eb3c0，与主线 6de3a4d 的树相同；真实 Relay + 2 台 Agent + CLI；同一个二进制连跑多遍数有几种顺序）：

- `GET /api/agents` 连拉 60 遍：57 遍是同一种顺序，3 遍是另一种。
- `batch status -o json` 连查 60 遍：`states` 的行序 54 遍是一种，6 遍反过来。
- `agent list` 文本 10 遍：行序 3 遍反过来。每台的标签只有两个（两个元素的 map，7/8 的次数同序）：四遍真机里各有一两遍不是 `[env=e2e,role=slave]` 这个先后（2 / 2 / 2 / 1 遍）；`inventory --format csv` 的 tags 列三遍里是 3 / 1 / 0 遍。
- `inventory` 10 遍、`tag list` 12 遍、`topology` 12 遍里行序反过来的是 0 / 1 / 2 遍——这几条只跑十来遍、只当基线（两个元素的 map 7/8 的次数是同一种顺序，有一遍修前的 `inventory` 和 `topology` 是 10 遍、12 遍全同）。
- `diagnose -a e2e-agent-01,e2e-agent-02`（真在两台 Agent 上跑体检命令）10 遍：结果块 5 遍是一种顺序，5 遍反过来。
- 每台 Agent 的 capabilities：11 项，两台各自报上来的先后不一样；同一个 Relay 进程里每台的顺序固定不变（注册那一刻存下来的）。

★ Go 遍历小 map 是从一个随机的槽起绕一圈：两个元素时 7/8 的次数是插入序。所以「跑两次看着一样」不代表稳定——修前的 `topology` 在其中一遍真机里 12 遍全是同一种顺序，而 60 遍的序列里另一种顺序也只占一成多。

### 修复（`relay/` 3 个文件 + `cmd/reins/` 5 个文件）

- **Relay：排序落在出口。**`Snapshot()` / `SnapshotForTenant()` 按 Agent ID 升序，`FindByTag()` / `FindByTagForTenant()` 按 Agent ID 升序；`Register()` 时给 `capabilities` 排一次序（Agent 不动——它上报的仍是 map 序，Relay 收下来就规范化）；批次快照的 `States` 按 Agent ID 升序；智能调度的候选因此是 ID 升序，稳定排序下同分取 ID 最小的那台。
- **CLI：**`agent list` 文本里的标签、`inventory --format csv` 的 tags 列共用一个 `sortedTagPairs`（按名字排序），`history` 三段统计和 `diagnose` 的结果块共用 `sortedKeys`；`workflow run` 的变量替换直接用 `deploy run` 的 `substituteVars`（单遍扫描、值里的占位符不展开）。CLI 不重排 Agent 行，照 Relay 给的顺序出。

### 验证

- 新增 5 + 6 个测试函数（relay 427 → 432，测试文件 72 → 73；cmd/reins 313 → 319，测试文件 57 → 58），全仓 1286 → 1297。
  - relay（`registry_order_test.go`）：每轮用线性同余做一种确定的乱序、不引随机数包，20 轮——两个快照按租户核对成员、按标签查找、`/api/agents` 的行序与 capabilities 升序、批次 states 升序、调度同分每轮都取 `agent-00`。
  - cmd/reins（`list_order_test.go`）：夹具里 map 的插入顺序选成「排好序的排列不是它的任何一个循环移位」（标签 z,a,m,b；状态 / 类型 / Agent / 诊断结果各四个同样），修前永远排不好；`workflow run` 的用例把 `zz` 写在 `aa` 前面，连跑 40 遍查下发的命令；`TestListOutputsRepeatable` 让 9 种清单输出各连跑 30 遍逐字节相同（回潮守护）。
  - **修前红**（`b33-red1.txt` / `b33-red-cli.txt` / `b33-red-cli2.txt`）：5 + 6 个全红。history 那条两次红得不一样（一次 `[running failed completed queued]`、一次 `[failed completed queued running]`）——就是 map 从不同槽起绕的那一圈。
- 变异体 16 个全部被杀（relay 8 + CLI 8）：四个快照各不排序、注册时不排 capabilities、批次 states 不排序、批次 states 降序、`byAgentID` 降序、`agent list` 标签按 map 序、csv tags 按 map 序、history 三段各不排序、`workflow run` 按 map 序逐个替换、`sortedKeys` 降序、`diagnose` 结果块按 map 序。
- 真机端到端（修前 = 54eb3c0，修后 = 工作树；Windows；真实 Relay + 2 台 Agent + CLI；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b33.sh`）：24 项全过、0 项红、12 条记录。
  - 修后 12 个序列每个都只有 1 种顺序且是升序：`agent list`（文本 / JSON 各 10 遍）、标签（`agent list` 文本 / `inventory --format csv` 各 10 遍）、`inventory` 10 遍、`tag list` 12 遍、`topology` 12 遍、`diagnose` 10 遍、`GET /api/agents` 60 遍（Agent 行序 + capabilities）、`batch status` 60 遍。
  - 修前（基线）：见上面的数。
  - 跨边数据不认顺序后相同：`agent list`（JSON）、`inventory`（JSON 与 csv）、`GET /api/agents`——Agent 按 ID、capabilities 与 tags 各自排序后逐字节相同；`tag list` / `topology` 文本抹平时间后相同。两边批次都是两台执行成功，所有 CLI 命令退出码 0。
- 两包新用例各连跑 30 遍，全绿（11 条 × 30 = 330）。
- 门禁：Windows 全量测试 1284 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- `GET /api/agents`、`agent list`、`inventory`、`tag list`、`topology` 按 Agent ID 升序（此前是注册表 map 的遍历序）；每台的 `capabilities` 按名字排序。
- `batch status` / `batch watch` 的 `states` 按 Agent ID 升序；`GET /api/scheduler/best`（智能调度）同分时取 Agent ID 最小的那台。
- `agent list` 文本里每台的标签、`inventory --format csv` 的 tags 列、`history` 文本的三段统计按名字排序；`diagnose` / 一次性 `health-check` 的每台结果块按 Agent ID 排序。
- **`workflow run` 的 `${var}` 改成单遍替换**：变量值里再出现 `${…}` 不再展开（与 `deploy run` 一致）。此前写在前面的变量被先替换时，它值里的占位符会被接着展开——大约 7/8 的次数是「展开」、1/8 的次数是「原样留下」；要嵌套引用，把值直接写全。
- 靠「后注册的排在后面」之类顺序假设的脚本要改。

### 边界（如实）

- CLI 不重排 Agent 行：CLI 新、Relay 旧时 Agent 的先后与 capabilities 先后仍随 Relay；两边都升级才是确定的。
- Agent 上报的 capabilities 仍是 map 序（没动 Agent 的协议与代码），只有 Relay 存下来和吐出来的顺序是排好的。
- CLI 这边没有静态守护：靠每处各自的用例和 `TestListOutputsRepeatable` 拦回潮；新写一个按 map 序拼输出的地方，要等到它的输出出现在那 9 条命令里才会被拦——`diagnose` 那处就不在这 9 条里（它要对每台 Agent 真跑体检命令，夹具里没有）。
- `history` 与 `workflow run` 只有单元用例（真机上没有四种状态的任务可看，也没为变量替换跑真实工作流）；`diagnose` 的真机对照看的是结果块的先后，CPU / 内存这些数本身每次都变。
- 真机只在 Windows 上跑过；控制台走的是同一个 `/api/agents`，顺序随之稳定，没在真浏览器里看。
- 留所有者（第三十二批列的其余几条没动）：`power …` / `proc kill` 的二次确认在非交互下按「已取消」收尾、退出码 0；`task run` 等结果期间任务被取消：轮询路径退出 0、SSE 路径退出 2；专门的退出码。

### 顺带：做这一批的验证时自己撞到的几件事

- **普查只看外层循环，漏了一多半。**开工前的 map 遍历普查按 `range resp.Agents` 这类外层循环找，把拼在里层的 `range a.Tags`、`history` 的三段统计、`workflow run` 的替换全漏了——是真机对照逮出来的（Relay 侧修完之后，修后那一遍 `agent list` 第 2 遍的标签先后就换了）。`diagnose` 那处更晚：写这份盘点、逐条核对「顺序都从哪里来」时才看到 `results := make(map[string]*diagResult)` 后面跟着两个 `range results`（和 `exec` 第三十二批修过的那处同一种写法）。查「输出随 map 序变」要过两层——谁在遍历 map、结果去了哪（打印 / 拼字符串 / 替换）。
- **「跑两次看着一样」。**上一批真机对照的 4 条清单命令改成「不认顺序」就过了；这一批先量有几种顺序，才发现 Go 遍历小 map 的偏斜（两台 Agent 时 7/8 同序）。第一版脚本把「修前 ≥2 种顺序」当成 12 遍的硬断言——`topology` 12 遍全同让它红了，这不是产品的问题，是遍数不够；改成 60 遍。
- **用例的夹具要选插入顺序。**两个元素的 map，修前 7/8 的次数就是插入序；插入序恰好等于排好序的夹具，修前也多半是绿的。选成「排好序不是它的任何一个循环移位」（z,a,m,b 对 a,b,m,z），修前永远排不好。
- **变异体自己也要能编译。**M6 首版把结构体当有序类型实例化 `slices.Sort`，编译不过——运行器记成 BUILD-FAILED（不是被杀）；改成「排序语句还在、只是永不执行」。运行器只跑子集时不再拿 expect 对个数。
- **真机脚本的三处错**（第一遍 4 条红全是脚本的）：`inventory` 文本模式打的是多行 JSON，逐行排序比对被「最后一项不带逗号」搅了——改成解析后的规范形比；批次状态的字段名是小写的 `done` / `total` / `succeeded`；标签顺序的签名不能按「;」切（csv 的标签列自己就用分号）。

## [未发布] — 2026-12-26 -o json：69 个子命令的 stdout 不是 JSON，给人看的文字和 JSON 拼在同一个流里（测试 1270 → 1286）

第五轮第三十二批。`reins -o json`（`--output json`、`REINS_OUTPUT=json`）的承诺是「输出 JSON」。此前只有二十来个子命令兑现：其余的在这个模式下照旧往 stdout 打横幅、表格、提示，`-o json` 的实际含义成了「别打 JSON」；兑现的那几个也有把文字和文档拼在同一个流里的（`task result --watch` 那一处第三十批修过，这次是剩下的）。

盘点：91 个子命令，逐个在 `-o json` 下跑一遍（假 Relay + 真实的 `run()`，全局 flag 照常解析）。修前 = 6eba02d，第三十一批的最后一笔。

- **69 个子命令的 stdout 不是纯 JSON**：67 个以文字开头（`status`、`tag list`、`topology`、`version`、`service list`、`find *`、`config *`、`logs read`……多数只有文字，一部分后面还拼着 JSON 文档），`deploy run` 是「🚀 部署」横幅 + 每一步各一份结果文档 + 收尾文字，`events` 的 JSON 行后面跟着彩色文字。本来只有 22 个是纯的。
- 真机（真实 Relay + Agent + CLI，34 条命令各带 `-o json` 跑一遍）：修前 7 条给恰好一份 JSON（`agent list` / `inventory` / `task run` / `task list` / `net check` / `sysinfo` / `snapshot take`），4 条文字和 JSON 拼在一起（`exec`、`diagnose`、`health-check`、`deploy run`），22 条只有文字，1 条是失败命令（`task cancel`，stdout 为空是对的）。

真机复现（修前）：

- `reins -o json version` → `reins dev`。
- `reins -o json status` → `=== reins Relay 状态 ===` 加一张文字表。
- `reins -o json exec -a e2e-agent-01 -c "Write-Output hi"` → 先是两行「🚀 批量执行」横幅，然后才是结果文档。
- `reins -o json deploy run p2.json`（两步）→ 32 行：横幅、每步一份文档、收尾。
- `reins -o json events` → `20:25:55 ⏳ [cli-powershe] evt` 这样的彩色行，不是 JSON。
- `reins -o json snapshot take -a e2e-agent-01 --name e2e-snap` 之后 `snapshot list`：修前「还没有快照」——JSON 模式下它只打印、不落盘。

### 修复（`cmd/reins/`，31 个文件 + 3 个新文件）

- **约定落成代码。**JSON 模式下 stdout 只归 `outputJSON`：空的、恰好一份文档，或一行一份的流（`events` / `monitor`）。给人看的文字一律走 `textf` / `textln` / `textp`（`io.go`）——文本模式写 stdout（和以前逐字节一样），JSON 模式写 stderr。命令代码里 408 处直接往 stdout 打印（28 个文件）全部换掉；`printUsage` 在 JSON 模式下也走 stderr。静态守护 `TestNoDirectStdoutPrints` 拦回潮（只放行 `io.go` 的 `outputJSON` 和 `completion`——它的 stdout 就是补全脚本本身）。
- **没有 JSON 分支的命令补上。**原则是 JSON 模式只换输出格式、不改副作用：该发的请求、该写的文件、该返回的错误和退出码都不变。非测试代码里带 `outputJSON(` 的行从 16 行到 58 行。
- **「在 Agent 上跑一段脚本、看它输出什么」的命令**（`service list`、`proc list`、`net ping / dns / trace / ports`、`find *`、`config get / diff`、`logs read / list / search`、`watch check`）：给 `{stdout, stderr, exit_code, success}`（`error` 只在失败时出现）。脚本自己输出 JSON 对象 / 数组的（`sysinfo`、`snapshot take` 等）原样给出来（带 BOM、前后夹空白都认），不是对象的照样包起来。
- **`file upload` / `download`** 给传输结局：`{direction, mode, agent_id, remote_path, local_path, bytes, sha256, sha256_verified, resumed_chunks}`（中继 / 直连 / 分片三条路都记；`sha256` 是比对过的那一个哈希，没有可比的就不出现，`sha256_verified` 是「比过了并且相等」；`download … -` 往 stdout 写文件内容，不给）。
- **`deploy run`** 整条命令只给一份文档：`{name, target, dry_run, status, steps: [{index, name, action, status, attempts, task_id, stdout, stderr, error}], duration_ms}`（中途失败是 `status: aborted`，带着已经跑过的步骤；每一步的任务输出由等结果的路径交给它——SSE 和轮询两条路各有一处——不再各打一份）。
- **顺带修掉三处连带的旧缺陷**（都是做这一批时撞出来的，各有用例）：`snapshot take -o json` 不落盘；`compare` 的「N 个服务」把整张清单算成一项（永远「1 个服务」，「独有」那一栏也只能列出整张清单；真机修后「117 个服务」）；`exec` 的结果按 map 的随机顺序打印（真机两个 Agent 写成「02,01」，5 遍里 4 遍是逆序）、长输出按字节截断（中文被切掉半个字）。

各命令在 JSON 模式下给的文档（stdout）：

| 命令 | 文档 |
|------|------|
| `version` | `{name, version}` |
| `status` | `{relay, health, metrics, agents_online}` |
| `agent enroll-token` / `agent revoke` / `task cancel` / `task batch` / `cron list` / `update list` / `bootstrap` | Relay 的应答原样 |
| `cron add` / `cron delete` / `watch add` / `watch list` / `alert add` / `alert list` | 建出来的规则（`cron_id` / `agent_id` / …）；`{id, status: "deleted"}`；`{cron_id, agent_id, desc, interval}`；`{rules, count, enabled}`；`{cron_id, agent_id, metric, operator, threshold, cron_expr}`；`{alerts, count}` |
| `service start / stop / restart` / `proc kill` / `power …` | `{agent_id, service, action, status}` / `{agent_id, target, status: "killed"}` / 成功是 Relay 的应答，确认被拒是 `{agent_id, op, cancelled: true}` |
| `config set` / `config backup` | `{agent_id, file, key, value, backup}` / `{agent_id, file, backup}` |
| `deploy validate` / `deploy init` / `workflow validate` / `workflow run` | `{valid, playbook}` / `{path, template, steps, playbook}` / `{valid, name, target, steps}` / `{name, target, steps, variables}` |
| `update upload` / `update push` | `{version, sha256, message}` / 应答加上 `force` / `mode` / `file` |
| `snapshot list` / `snapshot diff` | `{agent_id, snapshots: […], count}` / `{a, b, changes: {字段: {added, removed}}}` |
| `tag list` / `topology` / `compare` | `{agents, count}` / `{count, groups, ungrouped}` / `{agents, info, services, services_only}` |
| `history` / `health-check --schedule` / `sync push / pull` | `{total, by_status, by_type, by_agent, succeeded, finished, success_rate}`（后三个只在有跑完的任务时才有）/ `{schedule, created, failed}` / `{success, failed, files, parallel, errors}` |
| `exec` / `diagnose` / `health-check` / `group run` / `inventory` 等 | 文档不变；横幅、「等待结果」、提示改去 stderr |
| `events` / `monitor` | 一行一份的 JSON 流；`-o json events` 等同于 `--json` |

### 验证

- 新增 16 个测试函数（cmd/reins：297 → 313；测试文件 55 → 57），全仓 1270 → 1286。
  - 普查两条（`TestJSONModeStdoutPurity` / `TestJSONModeOutputsJSON`）：91 个子命令各跑一遍。前者查 stdout 是空的 / 恰好一份 / 一行一份；后者查成功的命令都给了 JSON（失败的只看纯净度：错误照旧在 stderr + 退出码，不出 JSON 错误文档）。
  - `TestJSONModeTextGoesToStderr`：`exec` / `diagnose` / `task run` 两头都查——stdout 上没有横幅，stderr 上找得到它（只查「stdout 上没有」的话，横幅根本没打出来也能过）。
  - 传输结局（哈希对得上 / 对不上 / 没给哈希 / 下载 / 下载到 stdout）、`deploy run` 的 SSE 与轮询两条等结果路径、`snapshot take` 落盘、`task stream`、`version`、`compare` 按服务计数、`exec` 排序与按字符截断（各跑 8 遍）、`outputOpsJSON` 的 8 种输出、静态守护。
  - **修前红**（`b32-red3.txt`，做法记在 `mk-red-base-b32.js`）：把 6eba02d 的命令代码摊开，放进本批最终的测试文件，只补三个不改行为的辅助定义（`io.go` 的 `textf / textln / textp`、`xfer_outcome.go`、`resultSink` 变量）。能跑的 13 个里 11 个红：纯净度 69/91、成功的命令要给 JSON 69/91、「文字去 stderr」3 条里 2 条红（`task run` 修前只在等结果时才打提示，夹具里结果立刻到，所以是绿的）、`version`、`deploy run` 两条路径、`snapshot take` 落盘、`task stream`、传输结局、`compare`、`exec`、静态守护。绿的两个是只查辅助函数自身的。另有 3 个用例直接调用本批新增的函数（`outputOpsJSON` / `splitServiceList` / `truncateRunes`），在修前代码上编译不过，它们的修前证据是「改回去」的变异体。
- 变异体 22 个全部被杀：文字在 JSON 模式下照旧写 stdout（修前的样子）/ 文本模式下文字写 stderr（改坏文本模式）/ `textln`、`textf`、`textp` 各自绕过 `textOut` / 脚本自己出的 JSON 也包起来 / 脚本输出不是 JSON 也原样打印（修前的样子）/ 不认带 BOM 的 JSON / 服务清单按换行拆（修前的样子）/ 长输出按字节截断（修前的样子）/ `exec` 结果不排序 / 上传下载不给结局 / 没比对过也报 `sha256_verified: true` / `-o json events` 照旧打彩色文字 / 等结果的两条路径不把结果交给 `deploy`（轮询 / SSE 各一个）/ `snapshot take` 在 JSON 模式下不落盘（修前的样子）/ `task stream` 把摘要打回 stdout / `-o json version` 照旧打文字 / `deploy` 的文档不带每一步的输出 / 整文件下载不记结局 / 命令代码里又直接 `fmt.Println`（静态守护）。
- 真机端到端（修前 = 6eba02d，修后 = 工作树；Windows；真实 Relay + 2 台 Agent + CLI；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b32.sh`）：132 项全过、0 项红、47 条记录。
  - 文本模式：17 条内容稳定的命令修前修后的 stdout 抹平时间后逐字节相同、退出码相同；`agent list` / `inventory` / `topology` / `tag list` 4 条抹平时间、不认 Agent 顺序后相同；5 条内容易变的（`proc list` / `sysinfo` / `diagnose` / `health-check` / `net ports`）行数与开头相同。
  - JSON 模式：34 条里 31 条 stdout 是恰好一份 JSON，`events` 每行都是 JSON，`task stream` 只有命令输出，`task cancel`（失败）为空、错误在 stderr。「跑脚本看输出」的 4 条（`find name` / `config get` / `logs read` / `service list`）：JSON 里的 `stdout` 字段就是文本模式打出来的内容。
  - 专项：`deploy run` 两步——修前 32 行横幅 + 文档，修后一份 27 行的文档；`snapshot take`——修前事后查「还没有快照」，修后有 1 个；`task stream`——修前 stdout 里混着「=== 结果 ===」，修后只有 `a`；`exec` 两个 Agent——修前 5 遍里 4 遍逆序，修后 5 遍都按 ID 排；`compare`——修前「1 个服务」，修后「117 个服务」。
  - `agent list` / `inventory` / `topology` / `tag list` 的文本输出只做「不认顺序」的对照：Relay 的 `/api/agents` 按 map 的遍历序返回，Agent 的先后、每个 Agent 的 capabilities 先后每次都不一样。同一个二进制连跑两次（文本模式 / JSON 模式）顺序也不同，记录在案。
- 新用例连跑 30 遍，全绿（211 条（用例连同子用例）× 30 = 6330）。
- 门禁：Windows 全量测试 1273 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- **JSON 模式下给人看的文字从 stdout 挪到 stderr**（横幅、提示、进度点、表格、`help` 与用法说明）。靠 `2>&1` 把 stderr 并进 stdout 再解析 JSON 的脚本要改——不并流本来就不该出问题。PowerShell 5.1 里 `$ErrorActionPreference = 'Stop'` 配 `2>&1` 会把原生命令写到 stderr 的行当成错误，这种写法下本来成功的命令会变成报错（这条是按它已知的语义写的，本批没有专门实测）。
- 69 个子命令在 JSON 模式下从「文字 / 没有」变成 JSON 文档，字段见上表。此前解析这些命令的「JSON 输出」的脚本并不存在可解析的东西，但如果有脚本靠「`-o json` 也不打 JSON」的文字做匹配，要改。
- `-o json snapshot take` 现在真的会保存快照（以前只打印）。
- `-o json events` 等同于 `--json`；`-o json task stream` 等同于 `-q`（stdout 只有命令输出，结果摘要在 stderr）。
- `-o json deploy run` 从「横幅 + 每步一份文档」变成整条命令一份文档；`-o json file upload / download` 多出一份传输结局。
- 文本模式：`compare` 的「N 个服务」按服务逐个数（以前恒为 1），并列出两边各自独有的服务；`exec` 的结果按 Agent ID 排序；长输出按字符截断到 500 个字（以前按字节，中文会被切掉半个字）。

### 边界（如实）

- 失败时不出 JSON 错误文档：stdout 为空，错误在 stderr，退出码照旧（0 / 1 / 2 / 3 / 4 / 5）。
- stdout 是数据本身的命令不在这个约定里：`file download … -`、`task stream`、`logs tail`、`inventory --format csv`、`completion`；`shell` / `tunnel` 本来就不在 stdout 上打东西。
- 「跑脚本看输出」的命令给的是包起来的文本（`stdout` 字段里是脚本原样的输出），不是结构化数据——要结构化得逐个脚本改，留所有者。
- 真机只在 Windows 的 Agent 上跑过（PowerShell 脚本）；sh 那一侧的脚本输出只有单元用例。
- 普查用假 Relay 的应答，验的是 CLI 这一侧的输出；没有逐个命令对着真实 Relay 的应答核对字段。
- 留所有者的几条（都是做这一批时看到的，没动）：
  - `GET /api/agents` 返回的 Agent 顺序、每个 Agent 的 `capabilities` 顺序每次都不一样（Relay 按 map 遍历），`agent list` / `inventory` / `tag list` / `topology` 的输出跟着变。CLI 这边只有 `exec` 排了序。
  - `power …` / `proc kill` 的二次确认在非交互下读不到 `yes`，一律按「已取消」收尾、退出码 0——和「操作成功」分不出来。
  - `task run` 等结果期间任务被别人取消：轮询路径退出 0（既有设计，有用例钉着），SSE 路径拿到 `success=false` 退出 2，两条路径不一致。
  - 要不要给「非交互下确认被拒」「任务被取消」「下载没做校验」这类情形各分一个专门的退出码（现有的 0 ~ 5 各有含义，可能要复用）。

### 顺带：做这一批的验证时自己撞到的几件事（仓外脚本）

- **「停掉」的门禁其实还在跑。**中途从任务面板停掉门禁链，只有外层包装 shell 被结束，脚本和它下面的 node / go / 测试进程照常往下跑。上一遍正在跑变异体（往源码里临时写变异体），新一遍恰好在编译测试：两条用例红得莫名其妙（`task stream` 的摘要跑到 stdout、`version` 没有 JSON——正是变异体 M15 / M16 的样子），两遍还写进了同一份日志。对进程列表才对上。现在门禁开跑之前先查这个工作树上有没有别的门禁 / 测试脚本在跑（`stopgate.js`），停的时候连整棵树一起停、停完再列一遍。
- **用例往进程的 stderr 写了不带换行的东西，go test 的结果行被粘走了。**三个新用例在 JSON 模式下把文字写到了真的 stderr 上（`textp("c")`、`power` 的「确认? 输入 yes 继续: 」），后面那条 `--- PASS: …` 接在了它后面，按行首数结果的脚本少数了它们：新用例数出来 15 而不是 16，`cmd/reins` 全量少数 3 条。改成在用例里把 stderr 接住（`captureStderr`），门禁链另加一道「没有结果行没顶格」。剩 1 条是既有的（`TestFileUploadAgentRejectBubblesUp` 自己的上传进度条，第三十一批就是这样），如实入档没动。
- **期望值有两处是记错的。**「新用例恰好 13 个」——普查那 3 个用例名以 `TestJSONMode` 开头，本来就在正则里，实际 16 个 = 297 → 313；「变异体 24 个」——运行器里是 22 个（M1 ~ M19 + M22 ~ M24）。门禁链按数拦下之后才量准：现在每一步的数（16 / 308 + 2 + 1 = 311 / 22 / 211 / 1273 + 4）都是量过一遍再写进去的。
- **函数口径不等于顶层用例数。**`cmd/reins` 的 `^func Test` 是 313，一次运行里的顶层用例是 311：`logs tail` 的两条在 Windows / `!windows` 两份文件里同名。
- 另：既有用例 `TestNetShRealExecution` 的「关着的端口」复跑时红过一次（Git Bash 里连本机关着的端口要 3 秒上下才被拒，贴着脚本里 `timeout 3` 的上限，超了就报「FILTERED」）。红的那一遍机器上正有没停干净的 go test 在跑；单独重跑 3 遍全过，每遍这一条 3.0 ~ 3.4 秒。余量薄是它自己的问题，不是这一批改的，记在这里。

## [未发布] — 2026-12-26 批次进度按执行结果计数：命令全都失败了，批次也报「成功率 100%」（测试 1261 → 1270）

第五轮第三十一批，接 #54（第三十批做真机对照时撞出来的）。`POST /api/batch` 异步批次的进度——`succeeded / failed / success_rate / status`、SSE 的 `done` 事件、CLI 的「✅ 完成 … 成功率」、控制台的「✓ 成功 · ✗ 失败 · 完成 · 成功率」——说的全是**投递**：批次引擎在投递函数（落盘 + 把任务帧写给 Agent）不报错时就把目标记成 `succeeded`，投递循环一返回就 `finished`。任务后来的执行结果从没回流到批次。

真机复现（修前 = e22c617，第三十批的最后一笔；真实 Relay + Agent + CLI，全 loopback）：

- **命令全都失败了，批次报「成功率 100%」。**批次里唯一的目标跑 `Start-Sleep 2; exit 3`：`batch watch` 182 毫秒就退出 0，打「✅ 完成 1/1 成功 1 | 失败 0 … 成功率 100%」；那个任务四秒后的记录是 `task=failed success=false exit_code=3`。
- **两台 Agent、同一条命令在一台上失败**（给其中一台的环境变量控制）：164 毫秒退出 0，「2/2 成功 2 | 失败 0 … 成功率 100%」。
- **命令要跑 4 秒，提交 1 秒后 `batch status` 已经是 `status=finished succeeded=1`。**
- 这件事文档里从没写过（只有 `batch_endpoint.go` 里一行注释）；README 写的是「结果聚合」「实时跟踪到终态」。同步端点 `POST /api/tasks/batch` 没有这个问题——它如实返回 `dispatched` 列表和任务 ID。

### 修复（`relay/batchdispatch.go`、`relay/batch_endpoint.go`、`relay/server.go`、`relay/router.go`）

- 目标状态机多一格 `executing`：投递成功 → `executing`（已投递、等结果）；Agent 把结果送回来 → `succeeded` / `failed`。`succeeded / failed / done / percent / eta / success_rate` 全按执行结局算。
- `onTaskResult` 里挂钩：批次里的任务有了结局，记到批次进度并叫醒等结果的那个 goroutine。任务在**投递之前**就登记到 `Relay.batchTasks`——结果可能比投递函数返回还早。登记项取走即删、批次收尾时清空：重复的、迟到的结果自然被忽略。
- 批次在每个目标都有了结局之后才 `finished`、才发 SSE `done`。等待上限 = 2 × 任务超时 + 30 秒（Agent 掉线后 reaper 可能补投一次）：到了还没结果的按失败收尾、写明「超时没有结果」；任务本身不动，之后迟到的结果照常落盘但不改写批次。
- 任务被取消（`POST /api/tasks/cancel`）→ 批次不再等它，按失败收尾、写明「任务已取消」。
- 投递失败的重试逻辑不变（只重投投递失败的目标；任务跑失败了不重投——重跑执行过的命令未必幂等）。
- 快照新增 `executing`（在跑数）；CLI 进度行多「已出结果 X/Y」「在跑 N」两段；控制台的配色与汇总行跟上；OpenAPI 说明写明口径。
- 引擎的同步入口（`Dispatch / DispatchWithRetry / DispatchTracked`，投递函数是假的）没动：那里的「成功」仍等于投递成功；`TargetResult` 多了 `Delivered` 字段把两者分开。

### 验证

- 新增 8 + 1 = 9 个测试函数（relay：419 → 427；cmd/reins：296 → 297），全仓 1261 → 1270。
  - 5 个走真实链路（真 WebSocket 连入的假 Agent + 真 store + Relay 的完整路由；结果帧从 WS 上送回、经生产的 `onTaskResult`）：两个目标等结果（成功 1 / 失败 1 / 成功率 0.5，终态聚合同口径，登记项清空）/ 超时兜底（任务本身不动，迟到的结果照常落盘但不改写批次）/ 取消 / 同一条任务送回两次结局只认第一个 / 一个投递失败一个执行成功。
  - 3 个用接缝（「把任务帧写进 WS」恒成功）：等结果 / 命令失败不是成功 / 结果抢在投递返回之前。CLI 1 个：进度行分段、没到终态不打成功率。
  - 修前（未改的 Relay）：「等结果」「命令失败不是成功」两条红——两个命令都没出结果，批次已经 `finished`、`succeeded=2`；失败结果回来之后仍是 `succeeded=1 success_rate=1`。「结果抢在投递返回之前」修前是绿的（旧代码投递即成功，和结果无关），修后才真正有牙齿。
- 改了两个按旧口径写的既有用例（`TestDispatchWithRetryTrackedInjectedProgress`、`TestBatchProgressRetryRecovers`）：它们断言「投递函数一返回就 `SuccessRate()==1`、`IsDone()`」——现在断言投递结束后在跑 2 / 成功 0 / 没完，喂进执行结果才是成功 2。
- 真机端到端 10 轮（修前 = e22c617，修后 = 工作树；Windows；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b31.sh`）：
  - 命令失败：修前 182 毫秒退出 0、「成功率 100%」；修后等了 3.1 秒（命令真跑完）退出 2、「成功率 0%」，stderr 写明失败 1。
  - 两台 Agent、一台失败：修前 164 毫秒退出 0、「2/2 成功 2 … 成功率 100%」；修后 2.2 秒退出 2、「成功 1 | 失败 1 … 成功率 50%」。
  - 命令跑 4 秒、提交 1 秒后查快照：修前 `status=finished succeeded=1`；修后 `status=running executing=1 succeeded=0`，`batch watch` 跟到 4.2 秒跑完才退出 0。
  - 命令成功：两边都退出 0。`-o json` + 失败命令：修前退出 0、`succeeded:1`；修后退出 2、恰好一份文档 `succeeded:0 failed:1 executing:0`。
  - 修后硬断言 13 项全过；修前带 11 项基线断言（把旧样子各记一遍），也都过。
- 变异体 14 个：13 个被杀、1 个等价。被杀的：投递成功直接记成功（修前的样子）/ 执行结果到了失败也算成功 / 到了上限也不收尾 / 结果回流时不告诉批次 / 收尾后不清登记项 / 先投递后登记 / 投递完就收尾不等结果（修前的样子）/ 取消时不告诉批次 / 终态聚合按投递计成败 / 快照的 `executing` 报成 `pending`；CLI——批次里有目标失败照常退出 0（修前的样子）/「在跑」报成待投数 / 没到终态也打「完成 · 成功率」。等价的：「结果到了、目标状态还没建时不认」——投递路径上 `markRunning` 总在投递之前，那条分支是防御、走不到（如实入档，不硬凑击杀）。
- relay 新增的 8 条 + CLI 的 batch 用例各连跑 30 遍，全绿（13 条（用例连同子用例）× 30 = 390）。
- 门禁：Windows 全量测试 1257 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- **`status: finished`、SSE 的 `done`、`batch watch` 的收尾，从「投递完」变成「每个目标都有了执行结局」。**命令跑多久跟多久；Agent 掉线又没回来时最多再等 2 × 任务超时 + 30 秒（此前立刻 finished）。靠「finished = 都投出去了」的脚本要改。
- `succeeded / failed / success_rate` 从投递口径变成执行口径（投递失败、执行失败、被取消、超时没有结果都算 `failed`，原因在 `states[].Error`）。
- `batch watch` 在有目标执行失败 / 被取消 / 超时没有结果时退出码 2。
- 快照多一个字段 `executing`；目标状态多一个值 `executing`；CLI 进度行多「已出结果 X/Y」「在跑 N」。

### 边界（如实）

- 每个在跑的批次有一个 goroutine，叫醒信号之外每 500 毫秒兜底看一眼。
- 等待上限是写死的公式（2 × 任务超时 + 30 秒；任务超时为 0 按 60 秒算），不是配置项。
- 迟到的结果不改写批次：上限之后才回来的成功，在批次里仍是「超时没有结果」（任务自己的记录是完成的）。
- 执行失败不自动重试（只重投投递失败的）。
- 控制台只改了配色和汇总行，没有在真浏览器里点过（`TestConsoleAppCopiesIdentical` 守着三份副本一致；这一批先改错了副本、被它拦下）。
- `markExecuted` 里「已是终态就不改」「状态还没建就建」两道在现有路径上走不到（`markRunning` 总在投递之前；登记项取走即删，重复结果进不来），留着是防御。

### 顺带：门禁工具自己的两个洞（仓外脚本，已修）

- `lint-win.sh` 的退出码取的是日志分组最后一条 `echo` 的——恒为 0。这一批 lint 真报了一个错（测试里一个没用的赋值），门禁链照样打出 `gate-chain-exit=0`。此前几批的报告里都是 `failed-steps=0`，没有漏过东西，但洞一直在。修完拿故意写坏的探针文件做红绿对照：修前 `failed-steps=1` / 退出 0，修后退出 1。
- 门禁链只看退出码：正则文件把 `TestBatch` 写成 `TaskBatch`，11 个变异体「存活」、每个退出码 0——用例根本没跑。现在每一步还核对数（新用例恰好 8 / 1 个、变异体 13 杀 1 等价、稳定性恰好 13 条、Windows 全量 1257 + 4）。

## [未发布] — 2026-12-26 task result --watch / batch watch：失败和中断都退出 0，JSON 里混着一行文本（测试 1251 → 1261）

第五轮第三十批，接 #53。CLI 里「等结果」的命令有四个：`task run`、`dag status -w`、`task result <id> --watch`、`batch watch <id>`。前两个早已按结局定退出码（任务失败 2「任务执行失败」、等待被中断或超时 3），后两个一直是「不管结局如何都退出 0」。真机复现（修前 = 主线 290396c 的 CLI）：

- **任务失败了，`task result --watch` 退出 0。** 任务以 `exit 3` 收尾，命令照样返回 0、stderr 是空的。脚本里 `reins task result <id> --watch && 下一步` 接不住失败的任务。
- **跟踪被 Ctrl+C 中断（或等到 1 小时上限），也是退出 0。** 任务可能还在跑，调用方无从知道没等到结局。
- **`-o json` 下 stdout 不是合法 JSON。** JSON 模式先打一行 `跟踪 task=… (Ctrl+C 中止)...`，再输出结果文档——整段交给 `jq` / `ConvertFrom-Json` 直接报错（真机：`Unexpected token '跟'`）。
- **`batch watch` 同样一律退出 0。** 批次里有目标投递失败也返回 0。

### 修复（`cmd/reins/main.go`、`cmd/reins/batch.go`）

- `task result <id> --watch`：任务失败 → 报错「任务执行失败」、退出码 2；跟踪被中断或超时 → 退出码 3，错误里写明任务可能仍在运行、可用 `reins task result <id>` 稍后查询；成功 → 0。和 `task run` 等同一个任务时逐条一致（任务被取消仍退出 0）。
- `task result --watch -o json`：stdout 只留结果文档（「跟踪 …」那一行只在文本模式打）。
- `batch watch <id>`：批次终态里有目标投递失败 → 退出码 2，错误是「批次 <id> 有目标投递失败:投递成功 X / 投递失败 Y / 共 Z(批次只统计投递,执行结果要另查 task result)」；跟踪被中断 → 退出码 3；否则 0。
- 不带 `--watch` 的单次查询、`batch status <id>` 仍只是查询，不评判成败。文本照常打印完，错误在 stderr；JSON 模式 stdout 仍是那一份文档。
- `batch watch` 的 JSON 模式没变——它本来就不打「跟踪」那一行。

### ★ 真机对照时撞出来的：批次的「成功率」数的是投递，不是执行结果

脚本按「批次里的命令失败 → 批次失败 → 退出码 2」写的预期，五项全红。查下去才发现：Relay 的批次引擎在 `dispatchFn` 不报错时就把目标记成 `succeeded`——`dispatchFn` 做的是「落盘 + 把任务帧写给 Agent」，任务后来的执行结果从没回流到批次。真机（修前修后一样）：批次里唯一的目标跑 `Start-Sleep 2; exit 3`，Relay 在**下发它的同一毫秒**就记了「批次结束：成功率 100%」，`GET /api/batch/{id}` 是 `status=finished succeeded=1 failed=0`，`batch watch` 打印「✅ 完成 1/1 成功 1 | 失败 0 … 成功率 100%」并退出 0；四秒后问同一个任务，Relay 的记录是 `task=failed success=false exit_code=3`。

这件事文档里从没写过，只有 `batch_endpoint.go` 里一行注释（「投递层聚合;任务执行结果经 task result 查询」）；而 `succeeded / failed / success_rate`、CLI 的「✅ 完成」「成功率」、README 的「结果聚合」「实时跟踪到终态」读起来全都是执行结果。

这一批没有动它——所以 `batch watch` 的退出码 2 只对「投递失败」生效，报错文案里写明了。让批次按任务的执行结果计数（含超时兜底、控制台与 CLI 文案）改动面在 Relay，单独立一批（第三十一批）。

### 验证

- 新增 10 个测试函数（`task_result_watch_test.go`、`batch_watch_test.go`；cmd/reins：286 → 296），全仓 1251 → 1261。
  - `task result --watch`：任务失败退出码 2 / 成功 0 / 被中断退出码 3 / JSON 模式恰是一份文档且退出码 2 / 不带 `--watch` 不评判。
  - `batch watch`：有目标投递失败退出码 2 / 全部成功 0 / 被中断退出码 3 / JSON 模式一份文档且退出码 2 / `batch status` 单次快照不评判。
  - 修前（只把两个命令的主体抽成带 ctx 的函数、行为不动）：六条红——两个命令的失败 / 中断 / JSON 三条都返回 nil、退出码 0；另外四条修前就是绿的，是守卫。
- 真机端到端（修前 = 主线 290396c 的 CLI，修后 = 工作树；Windows，真实 Relay + Agent + CLI，全 loopback；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b30.sh`；12 轮）：
  - `task result --watch`、任务 `Start-Sleep 2; exit 3`：修前退出 0、stderr 是空的；修后退出 2，stderr 是 `reins: 任务执行失败`。成功任务两边都退出 0。
  - `task result --watch -o json`、失败任务：修前退出 0，stdout 第一行是「跟踪 task=…」，不是合法 JSON；修后退出 2，stdout 是一份 `status=failed` 的结果文档。
  - `batch watch`、批次里的命令失败：修前修后都退出 0，批次都报 `succeeded=1 failed=0`，而同一个任务四秒后的记录是 `task=failed success=false exit_code=3`（上面那一段的证据，两边各记一遍）。
  - `batch watch` 全部成功：两边都退出 0；`-o json` 两边都是恰好一份文档。
  - 修后硬断言 13 项全过；修前带 10 项基线断言（把旧样子各记一遍），也都过。
- 变异体 14 个全部被杀：`task result --watch`——被中断照常退出 0（修前的样子）/ 任务失败也退出 0（修前的样子）/ 任务失败用退出码 1 而不是 2 / 被中断用退出码 1 而不是 3 / JSON 模式也打「跟踪」那一行（修前的样子）/ 不带 `--watch` 的单次查询也跟踪并评判；`batch watch`——投递失败照常退出 0（修前的样子）/ 被中断照常退出 0（修前的样子）/ 投递失败用退出码 1 而不是 2 / 被中断用退出码 1 而不是 3 / JSON 模式也打「跟踪」那一行 / 全部投递成功也按失败收尾 / JSON 模式每次轮询都输出 / 批次还在跑就收尾。其中「不带 `--watch` 也跟踪」是靠用例超时被逮的（变异后既有用例里查一个不存在的任务变成死等，2 分钟超时）。
- 两个命令的用例连跑 30 遍，全绿（11 条（用例连同子用例）× 30 = 330）。
- 门禁：Windows 全量测试 1248 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- `task result <id> --watch`：任务失败时退出码 0 → 2；跟踪被中断或超时时 0 → 3。`-o json` 的 stdout 少了开头那一行文本。
- `batch watch <id>`：有目标投递失败时退出码 0 → 2；跟踪被中断时 0 → 3。
- 靠「失败也退出 0」的脚本要改。

### 边界（如实）

- **批次只数投递**（见上）——命令在目标上执行失败，`batch watch` 仍退出 0。第三十一批去修。
- 中断（退出码 3）只在包内用例里验过（带一个已取消的 ctx）；真机没有发 Ctrl+C。「投递失败 → 退出码 2」同样只有包内用例（真机里没法确定性地造出来：要 Agent 在选出目标之后、下发之前掉线）。
- `task result --watch` 的等待上限写死 1 小时，到了按超时退出 3；`batch watch` 没有上限（批次由 Relay 在下发完的那一刻标成 finished）。
- 任务被取消时 `task result --watch` 仍退出 0（和 `task run` 一致，没动）。

## [未发布] — 2026-12-26 dag status -w：文档里的写法以前根本不等，编排失败也退出 0（测试 1244 → 1251）

第五轮第二十九批，接 #52。`reins dag status <dag_id> -w` 是「提交编排之后等它跑完」的命令——README、CLI 的用法说明、`dag apply` 打印的提示（`跟踪: reins dag status <id> -w`）全是这个写法。三条问题，都在真机上复现了（修前 = 主线 e498f88 的 CLI）：

- **文档里的写法根本不等。**`-w` 写在 ID 后面时被悄悄忽略：Go 的 flag 包遇到第一个不是 flag 的参数就停，后面的 `-w` 没人看。命令打出第一张「进行中」的快照就退出 0——看起来像编排已经结束。只有 `reins dag status -w <id>`（`-w` 在前面）才会等，可哪儿都没写这个写法。
- **编排失败了也退出 0。**就算 `-w` 写对了，节点失败、下游被跳过，命令照样返回 0。脚本里 `reins dag status -w <id> && 下一步` 接不住失败的编排。`task run` 对失败的任务是以非零退出码收尾的，这里不一致。
- **等的时候每秒把整张节点表重打一遍。**节点多的编排跑几分钟，屏幕上就是几百张一样的表。

### 修复（`cmd/reins/dag.go`）

- `-w` 写在 ID 前后都认；ID 后面跟了别的 flag（拼错的 `-W`、`--wait`）报「未知参数」，不再悄悄忽略。
- `-w` 等到终态之后评判结果：有节点失败或被跳过 → 报错 `编排 <id> 没有全部成功:成功 X / 失败 Y / 跳过 Z`，退出码 2「任务执行失败」（和 `task run` 同一个；和编排状态里的 `success` 字段同一个口径：无失败且无跳过才算成功）。不带 `-w` 仍然只是一次状态查询，不评判成败。
- 文本模式只在上一次打印之后有节点变了状态时才重打；终态那一回一定打。JSON 模式没变（本来就只在终态输出一份文档）——重写打印逻辑之后拿用例守着。

### 验证

- 新增 7 个测试函数（cmd/reins：279 → 286），全仓 1244 → 1251。
  - 文档写法要等到终态 / 编排没全部成功要以错误收尾（`-w` 在 ID 前后 × 有节点失败 × 只有节点被跳过，四个子用例）/ 全部成功返回 0 / 不带 `-w` 不评判 / ID 后面的未知 flag 报错 / 轮询时状态没变不重打（7 次查询打 3 遍）/ JSON 模式恰好一份文档。
  - 修前（只把轮询间隔抽成变量、行为不动）：文档写法那条红（只打了第一张就返回 nil）、失败那条四个子用例全红（返回 nil）、重打那条红（打了 7 遍）；另外三条修前就是绿的，是守卫。
- 真机端到端（修前 = 主线 e498f88 的 CLI，修后 = 工作树；Windows，真实 Relay + Agent + CLI，全 loopback；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b29.sh`）：
  - 文档写法 `dag status <id> -w`、编排要跑 6 秒：修前 781 毫秒就退出 0、只打 1 张表——CLI 退出那一刻 Relay 那头的编排还在跑（判「有没有等」看这个，不掐时间：机器忙时进程起得慢）；修后等到终态（7.7 秒）退出 0，打 2 张（第一张 / 终态）。
  - `-w` 放前面、编排失败：修前退出 0；修后退出 2，stderr 是 `编排 <id> 没有全部成功:成功 0 / 失败 1 / 跳过 1`，终态汇总行照常打印。
  - `-w` 放前面、等 6 秒：修前节点表打了 8 遍，修后 2 遍。
  - JSON + 文档写法、编排失败：修前 467 毫秒退出 0，stdout 是一张「进行中」的快照；修后退出 2，stdout 是一份终态文档（`failed=1 skipped=1`）。
  - 修后硬断言 14 项全过；修前带 8 项基线断言（把三条旧样子各记一遍），也都过。
- 变异体 10 个全部被杀：ID 后面的 `-w` 不认（修前的样子）/ 编排没成功也退出 0（修前的样子）/ 只看失败不看跳过 / 不带 `-w` 也评判 / 文本模式轮询时每次都重打（修前的样子）/ JSON 模式每次轮询都输出 / JSON 模式也按「有没有变化」输出 / ID 后面的未知参数悄悄忽略 / 终态那一回也按「有没有变化」省掉 / 编排没全部成功用退出码 1 而不是 2。
- dag status 的用例连跑 30 遍，全绿（12 条（用例连同子用例）× 30 = 360）。
- 门禁：Windows 全量测试 1238 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 行为变更

- `dag status -w` 在编排没全部成功时退出码从 0 变成 2（文本照常打印完，错误在 stderr；JSON 模式 stdout 仍是那一份终态文档）。靠「失败也退出 0」的脚本要改。
- `dag status <id>` 后面跟了 `-w` 以外的 flag，以前被忽略，现在报错。

### 顺带

- 普查了「flag 写在位置参数后面」这个毛病（两份 README 里 63 条命令行 + CLI 自己的用法说明）：只有 `dag status` 中招。`task result <task-id> [--watch]`、`task cancel <task-id> [-a agent_id]` 是先把 ID 取走再解析剩下的参数，没事；`group run <group> -c <cmd>`（源文件头注释里的写法）会明确报「不接位置参数」，注释已改成 `--tag <group>`。

### 边界（如实）

- 只有 `-w` 这一个 flag，所以是手工把位置参数里的 `-w` 认下来；没有换成「flag 可以写在任意位置」的通用解析器。
- 「节点变了状态」按逐节点的 ID 和状态比；别的字段（错误文本、任务 ID）变了不算。
- 别的不接位置参数的子命令没有逐一检查（普查只看了文档和用法说明里写出来的命令行）。

## [未发布] — 2026-12-26 编排调度不再空转：等节点的时候只在终态时醒（测试 1239 → 1244）

第五轮第二十八批，接 #51。`internal/dagflow` 是编排的调度核心（relay 的 `POST /api/dag` 用它）。它的调度循环此前是定时轮询：有节点在跑、又没有能启动的，就每 50µs 醒一次，把整张图扫一遍（算一遍谁就绪、排一次序），再看一眼有没有变化。编排里只要有一个节点在跑——节点里跑的是任务，动辄几秒到几分钟，这是任何一张图的常态——Relay 就一直这样醒着。

### 修前的数（本机 Windows）

- 包内直接调 `Run`（临时探针，不入库）：图里 2 个 / 100 个 / 1000 个节点、其中一个跑着，等 1.5 秒，调度循环自己做了约 8000 次堆分配（每秒醒五千多遍——Windows 上 `time.After(50µs)` 实际睡 190µs 上下），占一个核的 3% ~ 7%，图越大越贵。
- 取消收尾更糟：`select` 的两个分支「ctx 已取消」和「50µs 到了」都就绪，Go 随机挑一个，一半的次数立刻返回再扫一遍。在跑的节点收尾 0.5 秒，它烧了 0.59 秒 CPU（一个核的 118%）。
- 真实 Relay 里（见下面「真机端到端」）：2 个节点的编排，等 15 秒 Relay 进程用了 1.25 CPU 秒（一个核的 8.3%）；1000 个节点 1.812 秒（12.1%）。
- 红用例（先只加计数器、行为不动，再跑）：没有节点到终态的 400ms 里，调度循环扫了 707 遍图；取消后在跑的节点收尾的 500ms 里，扫了 1,294,212 遍。

### 修复

- **调度循环改成「节点到终态才叫醒」（`internal/dagflow/dagflow.go`）。**`Run` 里加一个容量 1 的通知通道：节点落账之后发一次（发了不等人；连着几个终态并成一次）；调度循环扫完发现没有能启动的，就睡在「通知到了 / ctx 取消」上，不再挂定时器。取消收尾那一处只等通知——ctx 已经关了，不能再把它放进 `select`。
- **调度语义没动。**就绪集合怎么算、按 ID 字典序取前 N 个、失败级联、取消时只埋没启动的节点，都是原来的代码；变的只是「什么时候再扫一遍」。

### 验证

- 新增 5 个测试函数（`internal/dagflow`：14 → 19），全仓 1239 → 1244。
  - 等在跑的节点时不重扫（400ms 里至多 1 遍）、取消收尾时不空转（500ms 里至多 3 遍）——两条在只加了计数器的旧循环上是红的（707 遍 / 1,294,212 遍）。
  - 每个终态都叫得醒：300 个节点的串行链、60 个节点扇入（并发 8），各带 10 秒上限——丢了通知的 `Run` 不会失败、只会挂着，用例要报「没回来」，不是等到 go test 超时。
  - 通知不阻塞：最后一拨 16 个节点几乎同时到终态，跑 5 轮，`Run` 返回之后按栈数还卡在 Action 里的 goroutine，必须是 0（不看全进程的 goroutine 数——运行时自己的后台 goroutine 会涨落）。
  - 和修前的调度循环对照：修前的 `Run` 原样留在测试里（`run_reference_test.go`），带种子的随机图两头跑、逐节点比对——60 个种子 × 串行 / 并发（3）两种模式，6 ~ 28 个节点、约三成失败、两成软依赖、Action 里随机睡 0 ~ 600µs；逐节点的终态和失败原因一致，串行模式启动顺序逐位一致，并发模式启动的是同一批。
- 修后的数（同一个探针）：等 1.5 秒，CPU 0.000 秒、堆分配 0 ~ 2 次；取消收尾 0.5 秒，CPU 0.000 秒。
- 真机端到端（修前 = 主线 ec8c608 的 Relay，修后 = 工作树；Windows，真实 Relay + Agent，全 loopback；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b28.sh`）：提交一张编排，节点 `hold` 在 Agent 上跑 `Start-Sleep 25`，后面挂 1 个 / 999 个占位节点；等它跑起来 3 秒之后，量 Relay 进程接下来 15 秒用的 CPU 秒（这段时间里图没有任何变化）。修前 1.25（2 个节点）/ 1.812（1000 个节点），修后 0.016 / 0.031。修后硬断言 6 项全过（两种大小各：编排收尾 / 全部成功 / 等待期间 Relay 的 CPU < 0.2 秒）；修前带 2 项基线断言（轮询确实在烧 CPU），也都过。
- 变异体 6 个全部被杀：节点到终态叫不醒调度循环 / 取消收尾改回「ctx 已关 + 定时器」两个都就绪的 select / 取消收尾的等待里留着已经关了的 ctx.Done / 等在跑的节点时改回定时轮询 / 通知是阻塞发送（没人收就一直卡着）/ 取消收尾根本不等。
- 调度循环的用例连跑 30 遍，全绿（5 条 × 30 = 150）。
- 门禁：Windows 全量测试 1231 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 边界（如实）

- **每来一个终态还是要把全图扫一遍**（O(节点数)，没做成增量的）。现在扫的次数等于「终态数 + 启动数」——一张 1000 个节点的图整个生命周期里扫两千遍上下，不再按时间扫。
- **Linux 上的修前数没量**（WSL 卡着）。Windows 上定时器实际睡 190µs 上下，Linux 上更接近 50µs，修前的空转应当比这里记的更重；修后两头都不扫。
- **Relay 里取消那条路平时走不到**（编排用的是 `context.Background()`）。取消收尾的修复只对会取消 `Run` 的调用方有意义。
- **计数器 `schedulePasses` 是给测试量「扫了几遍」用的**（包级、每遍一次原子自增），它自己没有变异体——改它等于改尺子。
- **relay 收尾时回填节点状态仍是嵌套循环、持锁**（O(N²)）：量过，100 个节点以内不到 0.1 毫秒、1000 个节点 2.08 毫秒、5000 个节点 53.5 毫秒，每张图收尾时发生一次；先建索引能到 0.2 毫秒以内，核对后没动（图要到上千个节点才值得）。

## [未发布] — 2026-12-26 下载的本地互斥：两个 CLI 不再同时往同一个本地文件下载（测试 1224 → 1239）

第五轮第二十七批，接 #50。CLI 的三条下载路径都往本地落临时文件、再改名顶替目标：整文件（中继 / 直连）写 `<目标>.dlpart`，分片下载写 `<目标>.ftpartNNNN` 和 `<目标>.merging`。两个 CLI 同时往同一个本地文件下载，这些临时文件是共用的。

真机上（修前 = 主线 a91aaa5，Windows，真实 Relay + Agent + CLI，全 loopback；600MB 的远端文件、4MB 一片、1 路；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b27.sh`）：CLI-A 下到一半，CLI-B 往同一个本地文件下载——B 跟着往下走，两边各写各的分片。A 最后报「分片 84 大小不匹配: 期望 4194304 实际 65536」（B 截了它正在写的分片），B 把 A 传完的 54 片当成自己的「断点续传」拼完了。哈希查得到的时候是这样（一边失败）；哈希查不到的时候分片那头没有整文件校验，拼出什么算什么。整文件那头更安静：一边先截断 `<目标>.dlpart`、再死掉，另一边接着写完——目标位置留的是一个中间挖了洞的文件，还打「下载完成」（按代码推演；假 Relay 上的用例里看到的是另一面：一边 rename 时报「另一个程序正在使用此文件」）。

### 修复

- **CLI：下载的本地互斥（`downloadlock.go`）。**`file download` 往本地文件写之前先拿锁。锁是目标文件旁边的一个小文件 `<目标>.reins-dl.lock`（`O_EXCL` 建，建不上就是有人持着），里面记着持有者的 PID 和开始时刻；分片那条路和整文件那条路（直连回落中继也在内）拿的是同一把。撞上锁不排队、立刻报错：`另一个下载正在往这个本地文件写(PID 1234,开始于 …)。等它结束;确认它已经不在了,就删掉 <锁文件> 再试`——和 Agent 那头「路径被占用」同一个口径，普通错误、退出码 1。管道模式（`-`）没有本地文件，不拿。
- **没人放的锁认得出。**持有者被 Ctrl+C / 杀掉时锁文件会留下（Go 的默认行为不走 defer）。按两条认「没人持有了」，接管：持有者的进程已经不在了（按 PID 查；Windows 看 `OpenProcess` 加退出码，Unix 发 0 号信号），或者心跳停了 5 分钟以上（持有期间每 20 秒摸一次锁文件的修改时间）。PID 被别的进程复用、或者锁在网络共享那头（PID 没有意义）时靠的是心跳那一条。
- **接管要排队。**几个等待者同时判同一把旧锁「没人持有」时，删旧锁、建新锁在「正在接管」的标记（`<锁>.breaking`）里一气做完：只让一个进来，它进来之后重判一次（前一个可能已经接管完了），建完才放标记。这样没有人能插在「删旧的」和「建新的」之间——否则后来的会把前一个刚建的新锁删掉，两边都以为自己拿着。放锁只删自己那一把（锁里记的还是自己的 PID 才删）。
- **顺带：`pathKey` 搬到 `internal/xferpath`。**Agent 的路径占用键和 CLI 的锁文件位置用的是同一套「把一条路径归到磁盘上的那一个」（`Canonical` 保留磁盘上的大小写；`Key` 在 Windows 上再统一小写）。Agent 的行为没变，第二十六批的那些用例原样守着。

### 验证

- 新增 13 个测试函数（cmd/reins：266 → 279；其中 1 个是给「进程已经退出」造 PID 的子进程入口，自己不断言），和 `internal/xferpath` 的 2 个（新包），全仓 1224 → 1239。
  - 命令级（假 Relay + 真命令流程；两条在接线之前是红的）：第一次下载卡在应答里，第二次往同一个本地文件的下载。分片那条，修前第二次跟着往下走，第一次最后报「SHA256 校验失败」（两边共写分片）；整文件那条，修前第一次报「落盘失败: rename … 另一个程序正在使用此文件」。修后第二次立刻被拒（认得出是「另一个下载正在进行」，退出码 1），第一次照常传完、内容正确、目录里只剩目标文件。
  - 锁本身 10 条：互斥到放掉为止 / 持有者的进程不在了就接管 / 只凭心跳停了才接管（持有者还在、锁文件是空的都不接管）/ 持有期间打心跳 / 接管要排队（两个钩子把等待者卡成固定次序：晚到的不会删掉新持有者的锁；「删旧建新」中间插不进人）/ 没人放的「正在接管」标记当没有 / 标记是新的不抢 / 只删自己那一把 / 另一种写法是同一把锁。
- 真机端到端（修前修后）：修后 B 立刻退出码 1，stderr 是上面那句；A 退出码 0、SHA256 与源文件一致；传完目录里只剩 `out.bin`；之后再下载一次照常成功。修后硬断言 8 项全过；修前带 2 项基线断言（B 没有被拒、B 也走了分片流程），也都过。
- 变异体 12 个全部被杀：建锁不独占 / 进程不在了也不算没人持有 / 读得出持有者就一律当没人持有 / 心跳停了多久都不算 / 不打心跳 / 放锁不删锁文件 / 放锁不看是不是自己那一把 / 接管不拿标记 / 接管不重判 / 没人放的标记永远当有人在接管 / 分片下载不拿锁 / 整文件下载不拿锁。
- 下载锁的用例连跑 30 遍，全绿（13 条（用例连同子用例）× 30 = 390）。
- 门禁：Windows 全量测试 1226 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 边界（如实）

- **只管 CLI 自己。**SDK（`client` 的下载）、MCP 和别的客户端往同一个本地文件写，这里不知道；上传方向本地文件只读，不需要。
- **心跳停了 5 分钟以上的持有者会被接管。**持有者要是只是被冻住（机器休眠、进程被挂起）超过 5 分钟又缓过来，两边都在写——放锁时它会发现自己那把已经不是自己的、不去删别人的，但这次下载本身没有作废。5 分钟是阈值，没做成配置项。
- **PID 被复用、锁在网络共享上**：那头查不出「进程不在了」，只能等心跳那一条（5 分钟）。
- **Ctrl+C 之后锁文件会留下**（一个几十字节的小文件）。下一次往这个文件下载时看到 PID 已经不在了就直接接管、传完顺手删掉；不再往这个文件下载的话它就一直在。
- **分片下载往还不存在的目录里下，现在目录会建出来**（锁要先落在那个目录里；整文件路径本来就会建）。以前是下完第一片之后才报「找不到路径」。
- **整文件下载的锁是在查完远端大小之后才拿的**：两边同时起的时候都要先查一次大小，谁先拿到锁谁下，另一个被拒。
- **真机只验了分片那条路**（整文件在 loopback 上不到一秒就传完，插不进去）；整文件那条路只有假 Relay 上的用例。直连路径同样只有用例（真机走的中继）。
- **「删旧锁、建新锁」之间插不进人这一条，靠的是用例 + 代码结构**：把「建新锁」挪到标记外面那种改法，用例抓不到（竞争窗口只有几十微秒）。

## [未发布] — 2026-12-26 上传互斥按文件算：同一个文件的另一种写法不再绕过（测试 1219 → 1224）

第五轮第二十六批，接 #49。上一批把「谁来放路径」修对之后留下的那道缝：Agent 的路径占用按路径字符串算（只做了 `filepath.Clean` 和相对路径解析）。在 Windows 上同一个文件有好几种写法——大小写不同、经由指向同一目录的符号链接或目录联接——各算各的键：上传 A 进行中，往同一个文件的另一种写法再起一次上传 B，B 被接受，还被当成 A 的续传。

真机上（修前 = 主线 aad4ca7，Windows，真实 Relay + Agent，全 loopback；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b26.sh`）：上传 A 限速进行中（占着 `workspace\same.bin`），上传 B 的路径写成全部大写的 `WORKSPACE\SAME.BIN`——B 被接受并当成 A 的续传（Agent 日志：`续传 u-B: 从 offset=65536 继续`）；B 的路径经由指向 `workspace` 的目录联接（`mklink /J`）也是一样。两个会话接着往同一个 `.part` 里写。

### 修复

- **Agent：路径占用的键按解析出来的文件算（`pathKey`）。**绝对路径 → 解析符号链接（目标还不存在就解析它所在的目录、目录里的名字照抄）→ Windows 上解析目录联接（`pastJunctions`）→ 去掉长路径前缀 `\\?\` → Windows 上统一小写。斜杠方向、多余的点和 `..` 由 `filepath.Clean` 归一。
- **目录联接要另外解析。**Windows 的目录联接（mount point）是「名字替代」的重解析点，Go 的标准库默认不把它当符号链接（`GODEBUG=winsymlink` 的非 0 档，Go 1.23 起）：`os.Lstat` 不给 `ModeSymlink` 位，`filepath.EvalSymlinks` 不跟它——经由它的路径，连下面的文件都已经在了，也整条解析不了（实测，Go 1.26.11）。`os.Readlink` 读得出它的目标：从里往外找祖先里的联接，换成目标再解析一遍，最多 32 次（联接互相指成环时到顶就停）。换之前先看目标在不在——卷挂载点也是这种重解析点，读出来的「目标」是 `Volume{…}\`、不是路径；悬空的链接也一样，都不换。没动 `GODEBUG`——那是整个进程里 `os.Lstat` 的行为。
- **占用表的值改成原始路径，会话记下占的时候用的键。**键不再等于客户端写出来的路径（小写、解析过）：孤儿清扫按值和目录里的文件名比对；放路径只认占的时候记下的键（`heldKey`），不现算——收尾是持着锁做的，现算要在锁里做几次 stat；而且目标自己是个符号链接时，上传收尾把 `.part` 改名顶替了链接之后再算，会算出另一个键。

### 验证

- 新增 5 个测试函数（agent：222 → 227），全仓 1219 → 1224。
  - 「另一种写法」：目标已经在 / 目标还没有两遍 × 六种写法（大小写 / 斜杠方向 / 绕一层 `..` / 长路径前缀 / 经由符号链接 / 经由目录联接），文件系统不认的写法跳过；链接在文件上面两层——换成目标的时候，链接下面那几层目录要原样带上。第一版用例在主线上红（大小写不同、经由符号链接的写法被接受）；「经由目录联接」在补上解析之前也是红的（实测）。
  - 「目标是符号链接本身」：往链接的上传进行中，往它指向的文件的上传也被拒。这条是变异体逼出来的——目录联接那条路也会把祖先里的符号链接顺手解析掉，「不解析符号链接」的变异体差一点就没人杀了。
  - 「链接的目标已经不在」：悬空的目录链接保留原来的写法，不换到一个到不了的位置（去掉「先看目标在不在」那道检查，这条就红）。
  - 「经由符号链接的上传收尾后路径放干净」「孤儿清扫不删在传的 .part」：守着键和原始路径分家之后的两个去处。
- 真机端到端（两种写法 × 修前修后）：修后 B 被拒——HTTP 409「agent 拒绝: 该路径正在被另一个传输占用,请稍后重试」，Agent 日志「拒绝并发同 path」1 条，A 照常进行；硬断言每组 4 项、两组共 8 项全过。修前两组各带 2 项基线断言（B 被接受还在传、B 也就绪了），也都过。
- 探针（仓外，不进仓；程序由工作树源码生成）：同一个文件的写法各算出什么键——修后「目标已经在」的 8 种写法、「目标还没有」的 5 种写法，各归到 1 个键（两组都含末尾带点的写法：`filepath.Abs` 在 Windows 上把它归一掉了，实测）。
- 变异体 10 个全部被杀：不统一小写 / 不解析符号链接 / 放的时候现算键 / 孤儿清扫拿键去比 / 按原始字符串当键 / 会话不继承占位记下的键 / 占位不记键 / 不解析目录联接 / 换成联接的目标时丢了下面几层目录 / 换之前不看目标在不在。
- 新用例与既有的传输、隧道用例连跑 30 遍，全绿（161 条（用例连同子用例）× 30 = 4830）。
- 门禁：Windows 全量测试 1211 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 边界（如实）

- **8.3 短名没处理，也没法在这台机器上验证**：系统盘和 D 盘上新目录都不生成短名（`dir /x` 实测）。开着 8.3 生成的卷上，`PROGRA~1` 这类写法仍是另一个键。
- **映射盘符和它背后的 UNC 路径各算各的**（`Z:\dir\f` 对 `\\server\share\dir\f`）：要查盘符映射才能对上，没做。
- **卷挂载点没实测**：读出来的「目标」不是路径，靠「只换成真实存在的目标」那道检查挡着——这台机器上建不了，按代码推的；悬空的链接走的是同一道检查，有实测。
- **解析符号链接、目录联接是在占路径的那一刻做的**：占着期间有人把链接改指别处，键不会跟着变（放的时候按记下的键放，不会放错别人）。
- **目标是符号链接时偏保守**：往链接的上传进行中，往它指向的文件的上传也被拒（409），尽管两者写的是各自的 `.part`——上传收尾是把 `.part` 改名顶替目标，链接会被普通文件取代。等前一个传完再试就好。
- **`pathKey` 会做几次 stat**（解析时每层祖先一次 `Lstat`，找联接时每层一次 `Readlink`）：不持 `te.mu`，每次上传初始化一次；没单独计时。
- **上传的最终摘要仍是对收到的字节算的，不重读磁盘核对**（既有取舍）。

## [未发布] — 2026-12-26 路径占用只属于占它的那条上传：下载退出不再放掉同一路径上传的占用（测试 1216 → 1219）

第五轮第二十五批，接 #48。Agent 用「路径占用」挡住同一条路径上的第二次上传。这个占用只有上传会去占；可下载会话退出的时候照样 `delete(pathInUse, 自己的路径)`——删掉的是同一条路径上正在进行的上传占的那一份。

真机上（修前）：上传 A 正在慢慢传 `same.bin`，下载同一个文件（读到的是现在那一版），再起一次上传 B——B 不只是被接受，还被当成 A 的续传（Agent 日志：`续传 u-B: 从 offset=65536 继续`）：两个会话接着往同一个 `.part` 里写。按代码推演（没在真机上跑到底）：上传的最终摘要是对各自收到的字节算的、不重读磁盘，两边都可能报成功，落盘的却是两边交错写出来的内容。「同一条路径一边下载、一边上传」在双向同步、边下边更新的场景里会出现；这之后同一文件上的第二次上传（本来该被拒）就进来了。

### 修复

- **Agent：会话退出时只放自己占过的路径。**`sessionHoldsPath`：路径非空、且不是下载（上传，和替上传占位的初始化占位）。取消 / 中断 / 空闲清扫 / 上传收尾 / 下载读完，一律走它。
- **控制通道重连（`CloseAll`）不再把直连下载的路径记成「还占着」。**修前重连之后这条路径凭空多出一个占用（直连下载还在，没人会放它），这期间往这条路径的上传被拒；这个凭空的占用此前靠「下载退出时顺手删」自己消化，上一条修掉之后就没人放了——所以两条要一起改。

### 验证

- 新增 3 个测试函数（agent：219 → 222），全仓 1216 → 1219。其中两条在主线上是红的：下载读完 / 取消 / 中断 / 被空闲清扫四种退出，上传占着的路径都被放掉、第二次上传被接受；重连之后直连下载的路径被当成「还占着」。第三条守着不能变的既有行为：上传自己的收尾（取消 / 中断 / 空闲清扫 / 传完或失败）照旧放路径。
- 真机端到端（Windows，真实 Relay + Agent，全 loopback；修前 = 主线 0a2bc7c，修后 = 工作树；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b25.sh`）：
  - 修前：上传 A 限速进行中，下载同一文件 200（1,048,576 字节，0.02 秒），再起上传 B——B 被接受并当成 A 的续传（`从 offset=65536 继续`），之后两个会话都在传。
  - 修后：同样的下载 200；B 被拒——HTTP 409「agent 拒绝: 该路径正在被另一个传输占用,请稍后重试」，Agent 日志「拒绝并发同 path」1 条；A 照常进行。
  - 修后硬断言 6 项全过；修前带 3 项基线断言（下载 200、B 被接受还在传、B 也就绪了），也都过。
- 顺带量了「被占用」的拒绝要多久回到客户端（修前修后各一遍，不夹下载）：探针（只发请求头、马上读应答）0.2 ~ 0.7 秒；curl 限速整文件上传 4.0 秒——两头一样，是 curl 自己的行为（正文没发完不去读应答），不是这一批改出来的。
- 变异体 7 个全部被杀：不分方向（修前的样子）/ 重连时把直连下载的路径也记成占用（修前的样子）/ 谁都不算占路径 / 空闲清扫不放 / 中断不放 / 取消不放 / 上传收尾不放——每一个至少被这一批的新用例杀一次。
- 新用例与既有的传输、隧道用例连跑 30 遍，全绿（142 条（用例连同子用例）× 30 = 4260）。
- 门禁：Windows 全量测试 1206 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

### 边界（如实）

- **同一条路径「一边上传、一边下载」仍然允许。**下载读的是正式文件，上传写的是 `.part`，传完才改名顶替；下载读到的是旧的一版。
- **路径占用按路径字符串算**（只做了 `filepath.Clean` 和相对路径解析）：大小写不同、斜杠方向不同、经由符号链接 / 目录联接的另一条写法，在 Windows 上可能指向同一个文件却各算各的——既有，没动，记为下一批的候选。
- **上传的最终摘要是对收到的字节算的，不重读磁盘核对**（既有取舍：省一遍读）。任何让两个会话写到同一个文件的情形，都可能报成功而文件是坏的——路径占用就是挡这个的；上一条说的是这道闸还有缝。

## [未发布] — 2026-12-26 编排状态快照是自洽的：说「已结束」时，节点状态就是权威终态（测试 1215 → 1216）

第五轮第二十四批，接 #47。`GET /api/dag/{id}` 的快照是分两次看的：先在锁里拷一份节点状态，出锁之后才看「结束了没」；编排收尾那一头也是分两次——先回填权威终态、出锁之后才标记结束（结果还是在锁外写的）。两头之间的空档里查状态，就回出「已结束」配上几毫秒前的旧节点状态：被跳过的节点还显示未启动，`succeeded / failed / skipped` 的汇总数却已经是终态的。`reins dag status -w` 每秒查一次、拿到第一张「已结束」就打印退出——打印出来的节点表就可能是这张旧的。#47 的 CI 上真实发生过一次（`TestDAGEndpointE2EFailCascade`：汇总 1 / 1 / 1，deploy 却不是 failed）；这条用例在 CI 上跑了这么多次，是第一次红。

### 修复

- **Relay：节点状态和结果一次锁里一起取，「已结束」以结果在不在为准。**收尾把回填和结果放在同一把锁里一起落地（结果此前在锁外写，本来就是数据竞态）；`dagStatusView` 一次加锁里拷节点、取结果。两样要么都是收尾之前的，要么都是收尾之后的。
- **「结束」标记只给列表和清理看**（它们不读这条编排的别的状态）；状态端点不再看它。列表里的 running / finished 比状态端点晚几纳秒，无妨。

### 验证

- 新增 1 条压力用例 `TestDAGStatusSnapshotIsAtomic`（relay：418 → 419），全仓 1215 → 1216：每一轮把「编排结束的那一刻」掐在一道闸门上（任务落盘故意卡住），等 8 个读者都盯上这条编排了才放闸；每一份说「已结束」的快照里，节点都必须是终态、三种终态的个数要和汇总数对得上。**修前在主线上跑 6 遍红 6 遍，每遍 300 轮里有 253 ~ 269 轮不自洽**（头一份：verify 的状态是空的，本该是 skipped）；修后按构造不可能不自洽，跑 10 遍全绿。
- 这条用例是统计性的（修前靠撞窗口）：修后不会误报；修前每轮撞上的概率在这台机器上约八成五，300 轮里一次都不撞的概率可以忽略。
- 变异体 3 个，各跑 10 遍全部被杀：读的一头出锁之后才取结果；读的一头分两次加锁；写的一头在加锁之前就写结果。另有两种写法这条用例杀不掉、也不造成不自洽（写的一头出锁之后才写结果；先单独回填、再单独写结果）——只会让「已结束」晚几纳秒，或者节点已是终态却还显示进行中；其中「结果不在锁里写」要靠 CI 的竞态检测，本地没带检测跑过。
- DAG 用例连跑 30 遍全绿（5 条 × 30 = 150）；relay 全量跑 2 遍全绿。
- 门禁：Windows 全量测试 1203 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。
- 真机没有量：空档是纳秒级的，真实的 HTTP 轮询很少撞上（CI 上是 100 毫秒一次的轮询撞上了一回）。

### 边界（如实）

- **回填是 O(节点数²)，而且在这把锁里做**（`for` 套 `for`）：几千个节点的编排，收尾那一下状态查询要等几毫秒到几十毫秒。没动。
- **别的异步端点没逐个核对有没有同款「分两次看」。**批量作业（`/api/batch`）没有这个问题：结果在关 `done` 之前写，读的一头等到 `done` 才读。

## [未发布] — 2026-12-26 上传初始化不占读循环：重算半截的那几秒，这个 Agent 上别的隧道、任务不再排队（测试 1194 → 1215）

第五轮第二十三批，接 #46。Agent 收到 `file_xfer_init`（上传 / 下载的初始化）时在读循环里同步做准备：续传要把已有的 `.part` 读一遍喂给 SHA-256——没有哈希检查点的半截（第十九批之前留下的）整个算一遍；`.part` 已满时的快路径也是整文件算一遍。算多久，读循环就卡多久，这个 Agent 上别的隧道、任务、文件传输全排在后面。真机上（修前）4GiB 没有检查点的半截续传，重算开始后连发三条 `echo` 任务，第一条三轮都要等 5.02 / 4.57 / 5.00 秒（对照 0.7 ~ 1.0 秒）；32GiB 的半截重算 33.1 秒，两条任务 33.59 / 1.07 秒。这是「读循环里的耗时动作」的第三处（第二十批拨号、第二十二批写远端）。

### 修复

- **Agent：初始化挪出自己的协程。**`HandleInitAsync` 占住 transferID 就返回，准备文件（路径策略、续传、打开文件、登记会话）在自己的协程里做，做完再发 ready（`connection.go` 的 `transferReady`）。读循环调的入口走这条路；直连监听的 `begin` 本来就在自己的协程里，仍是同步的。
- **初始化做到一半，别的消息照样处理得到——三类「先到」各有安排：**
  - **取消 / 中断先到**（Relay 等 ready 30 秒等不到、或者客户端走了）：记在占位会话上，做完再照办——取消删 `.part`，中断留着续传；不回 ready（没有人等它了）。做完之前 transferID 一直占着，同一个 ID 的另一次初始化挤不进来（否则两次初始化同时动一个 `.part`）。
  - **断线先到**（`CloseAll`）：算到当前这一块就收手——关掉打开的文件、放掉路径、什么都不登记、什么都不回，半截原样留着。已满快路径半路作废的，不删 `.part`、不改名、不动检查点。
  - **上传数据先到**（只有不守规矩的 Relay 才会这样）：这会儿会话还只是占位、文件没打开，当作会话不在，什么都不写。
- **占位会话占着的路径，留到它收手那一刻才放。**断线时 `CloseAll` 撤掉占位、但不清它的路径占用：收手之前，重连后的新传输动不了正在被读的半截。空闲清扫跳过初始化中的会话。
- **直连的初始化不跟着控制通道作废。**占位从一开始就是直连的（`HandleInitDirect`），控制通道重连（`CloseAll`）不撤它——直连的数据走另一条连接。
- **顺带修掉第二十二批留下的一个竞态（这个 PR 的 CI 第一次跑就被竞态检测逮到）。**写远端的写超时改成在隧道建立时就定下来（`tunnelSession.writeTimeout`），写协程只读会话自己的那一份。修前写协程每写一块都读全局的 `tunnelWriteTimeout`，而用例收尾会把它改回去——两者没有同步关系，上一条用例的写协程还没退出时就会撞上（PR #46 那次是碰巧过的）。生产行为不变：没有谁在运行中改这个值。
- **顺带修掉一个测试隔离问题（门禁的全量测试在最终代码上红过一次）。**四条用例起了 Agent 的主循环、取消之后不等它退出——它的连接收尾「换回隧道回调」会落在后面的用例身上，把 `TestRemoteClosingTheTunnelTellsTheRelay` 刚装上的 ready 回调冲掉（等 ready 等满 5 秒）。起主循环的用例现在一律走 `startAgentRun`：用例结束时取消、等它真的退出；临时改全局变量的用例把还原登记在它之前（先等主循环退出，再还原）。产品代码没动。

修前断线之后的样子（如实）：初始化在读循环里做完，才轮得到 `CloseAll`，于是照样登记会话、照样回 ready——死连接上留下一个没人管的会话，占着文件句柄等空闲清扫（2 分钟）；它登记的路径又不在 `pathInUse` 里（`CloseAll` 刚清空），同一文件能再起一次上传。修前读循环被占着，「上传数据先到」根本处理不到；现在处理得到，而 `os.File` 对 nil 写回 `invalid argument`——不拦的话会被当成「写文件失败」发一条终态、撤掉还在初始化的占位。

### 边界（如实）

- **只有「没有哈希检查点」的半截会久。**第十九批之后 Agent 自己写的半截带检查点，续传只补算最后一截（64MiB 以内）。这一批管的是升级前留下的半截，和那些大到一次传不完的上传。
- **Relay 等 ready 还是 30 秒。**半截大到 30 秒算不完（这台机器上约 25 ~ 29GiB 起），Relay 照样回 504 并发取消；区别是这 30 秒里 Agent 不再卡住，而且初始化做完会把检查点落下来——客户端重试时只补算最后一截（真机上 32GiB 的半截：第一次 504，第二次 0.39 秒就绪）。
- **断线收手之后，重连的那一次要补算没算完的部分。**真机上重算进行中把 Relay 杀掉：修后 Agent 当场收手，重连后的那一次补算剩下的 2.4GiB（3.31 秒就绪）；修前是已经死了的初始化把整遍算完（4.5 秒的处理器时间白花）、结果被 `CloseAll` 撤掉，重连后的那一次因为有末尾的检查点反而 0.35 秒就绪。换来的是断线之后不再有白算的、没人管的初始化。
- **ready 可能乱序到达。**两个传输的初始化先后发出，ready 现在可能反着到（各带 transferID，Relay 按 ID 分发）。
- **取消 / 中断要等初始化做完才生效。**半截很大时，取消之后到初始化做完（几秒到几十秒）之间，这个 transferID 和路径还占着。
- **续传时客户端仍要把整个文件经 HTTP 传一遍**（Relay 丢掉前半截）——早就在册的「续传不省流量」，这一批没动。量真机脚本时撞见的：这台机器上 loopback 约 50MB/s，4GiB 的续传光「被丢掉的前半截」就要一分半。

### 验证

- 新增 21 个测试函数（agent：198 → 219），全仓 1194 → 1215。其中 18 条是这一批的：14 条在主线（加只含测试入口的脚手架）上是红的，4 条守的是不能变的既有行为（下载初始化照回 ready、已满快路径照走、重复的 ID 立刻回拒绝、直连 begin 赶上控制通道重连照样接受），在主线上就是绿的。另 1 条盯着写超时那笔：隧道建立之后把全局改短，这条隧道不该跟着被关——换回修前的 `tunnel.go` 是红的（隧道被后来改短的全局写超时关掉了）。另 2 条盯着测试隔离那笔：用了 `startAgentRun` 的用例返回时主循环已经退出；上一条用例跑过真的 Agent 主循环之后开隧道，ready 收得到——换回修前的写法是红的（`应有 1 个 ready,实际 []`，和门禁里那一次红是同一句；单独摆出来 8 次里 8 次丢）。
- 修前证据（红测试原样存档）：初始化卡住时调用方跟着卡住；取消到了之后同一个 ID 被提前腾出来；中断 / 断线之后照样回 ready；重算到一半断线，整遍算完才回；已满快路径算到一半断线照样把 `.part` 改名成目标文件；来早的上传数据被当成「写文件失败」发了一条终态；空闲清扫把初始化中的会话清掉；读循环的入口被拖住；取消信令 / 断线之后 Relay 还是收到了 ready。
- 真机端到端（Windows，真实 Relay + Agent，全 loopback；修前 = 主线 bfc80fc，修后 = 工作树；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b11q.sh`，用只发请求头的探针触发初始化）：
  - 修前的 Relay + Agent：4GiB 没有检查点的半截续传（重算 4.2 ~ 4.6 秒），重算开始后连发三条任务，三轮第一条 5.02 / 4.57 / 5.00 秒（后两条 0.74 ~ 1.03 秒）；32GiB 的半截（重算 33.1 秒）两条任务 33.59 / 1.07 秒。
  - 修后（工作树）：同样三轮，三条任务 1.18 / 0.95 / 0.91、1.08 / 0.93 / 0.89、0.88 / 0.97 / 0.90 秒，三轮的三条合计 3.8 ~ 4.1 秒，都短过重算（4.7 ~ 4.8 秒）；32GiB 的那两条 0.93 / 0.85 秒。
  - 32GiB 半截、Relay 等 ready 30 秒超时：Relay 回 504 并发取消；修后 Agent 日志「还在初始化，中断留到它做完」→ 38.0 秒算完 →「做完，期间到了中断：不回 ready」；半截 32GiB 原样、检查点在。同一文件再来一次靠检查点 0.39 秒就绪。修前也是 504、半截和检查点也都在（取消是算完之后才处理到的）。
  - 重算进行中把 Relay 杀掉：修后 Agent 当场收手（日志「初始化作废：连接已断开」）、半截 4GiB 没被动；Relay 回来、Agent 重连后同一文件再初始化、任务照常。修前初始化照做到底（见「边界」）。
  - 512MiB 半截真的续传完：HTTP 200、SHA-256 与源文件一致、落盘大小一致、`.part` 改名到位（修前修后都是）。
- 脚本的硬断言：修后 18 项全部通过；修前带 3 项基线断言（第一条任务 ≥ 2.5 秒 ×3），也都通过。
- 变异体 31 个：30 个被杀，1 个存活——「登记之后又被 `CloseAll` 撤掉的会话，收尾仍当成活着」：它改的那一行只是把「登记完到收尾」之间一个微秒宽的窗口再收窄一点，没有钩子能确定性地踩到；同样的窗口在收尾之后本来就在，真正的兜底是 `connection.go` 里「连接已断就不发 ready」。写超时那笔另补 2 个变异体（写协程又去读全局变量 / 建立隧道时不记写超时），连同第二十二批原有的 10 个，12 个全部被杀。测试隔离那笔 2 个（收尾不等主循环退出 / 收尾不取消）也全部被杀。
- 新用例与既有的传输、隧道用例连跑 30 遍，全绿（131 个用例 × 30 = 3930）。
- 门禁：Windows 全量测试 1202 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准——这个 PR 的 CI 第一次就是红的：竞态那一处见「修复」；另一处是 relay 的 `TestDAGEndpointE2EFailCascade`（`dagStatusView` 先在锁里拷一份节点状态、出锁之后才看「结束了没」，两次观察之间编排跑完，就回出「已结束」配上几毫秒前的旧节点状态）——这一批没碰 relay，是既有的缺陷，另起一批修。门禁的第一遍全量测试也红过一条（就是上面那个测试隔离问题），修掉之后在最终代码上整条门禁重跑。
- 取证弯路（如实）：① 第一遍真机脚本用 curl 的 `--data-binary @文件` 发 4GiB 的请求体，curl 会先把整个文件读进内存，请求根本没发出去，三轮「没等到重算开始」；改成流式的 `--upload-file` 之后量到 loopback 只有约 50MB/s，完整传一遍 4GiB 要一分半、32GiB 要十分钟——于是改成只发请求头的探针触发初始化，完整的那一次用 512MiB 的小文件。② 第一遍脚本数「等了几秒」数的是循环次数，不是秒（打印出「约 3 秒 / 12 秒」，实际三十多秒），改成按时间戳量。③ 「末尾有检查点、断线后不改名」那条用例第一版在主线上的确红，但红的原因是断线被更早的一道检查拦下，想踩的那一行没执行——那一行的变异体活着才露出来，把检查点挪到离末尾差一块才真的走到。④ 变异体运行器第一版「应匹配 2 处」只替换了第 1 处，下载分支的登记检查没被变异却报「存活」。⑤ 原以为来早的上传数据会空指针，在主线上跑出来是 `invalid argument` 被当成写失败（见「修复」末尾）。⑥ 连接层的两条用例第一版用进程级的 `transfers`、没自己设路径策略：单跑新用例、连跑 30 遍都是绿的，全量跑到它时别的用例已经把全局策略改成了拒绝一切——门禁链里红在「路径策略拒绝」上。用全局引擎的用例要自己放开、退出还原（仓里别的用例都这么做）；稳定性只跑子集时看不到这种「被前面的用例改了全局状态」的红。⑦ 门禁链第一版没把 Windows 全量测试的退出码算进总结果——全量红了一条，链条却以 0 退出，是翻日志才看到的；现在算进去。那一条红（见「修复」末尾）单跑是绿的、重跑大概率也绿，按「噪声」重跑一遍就能混过去：先把场景摆出来（8 次里 8 次丢）再修。

## [未发布] — 2026-12-26 隧道写远端不占读循环：目标不读数据的那 10 秒，这个 Agent 上别的隧道、任务不再排队（测试 1186 → 1194）

第五轮第二十二批（A 部分），接 #45。Agent 收到隧道数据帧时在读循环里同步往远端写。目标暂时不读的时候，内核发送缓冲一满这一写就得等，等到写超时才回——最长 10 秒读循环一直卡在这儿，这个 Agent 上别的隧道、任务、文件传输全排在后面。真机上（修前）往不读数据的目标灌 4MiB，期间一条 `echo` 任务每遍都要等 10.2 ~ 10.3 秒（对照 0.65 ~ 0.70 秒）。第二十批把「开隧道的拨号」挪出过读循环，这是同一类毛病的第二处。

每条先写红测试、看到它红，再修；真机上把修前、修后各跑了五轮（脚本本身改过三版，见「验证」）。

### 修复

- **Agent：写远端放到这条隧道自己的协程里。**`HandleData` 把数据排进这条隧道的发送队列就返回；每条隧道登记时起一个写协程，从队列里一块块写给远端。队列最多 256 块、每块不超过 32KiB（8MiB）；大于 32KiB 的帧按 32KiB 切开排队（WS 单帧上限是 32MiB，不切开的话「最多攒 256 块」封不住内存；TCP 是字节流，切开只影响怎么写）；UDP 隧道一帧就是一个数据报，不切。排队的是数据的拷贝——`HandleData` 返回之后读循环会拿同一块缓冲去读下一帧。
- **「一块数据 10 秒写不出去就关掉隧道」这条规矩不变**，只是搬到写协程里：关掉会话、连接，告诉 Relay（第二十一批）。空等在队列上的写协程在隧道关掉时跟着退出；等在「队列满了」上的那一帧也立刻放出来。

### 边界（如实）

- **队列满了还是要等，读循环跟着卡住。**没有流控的时候这就是背压——不然再多的数据只会把 Agent 的内存吃光。真机上往不读数据的目标灌 16MiB：修前修后都是卡 10 秒（修后队列先吃下约 8.8MiB，404 正文里「已转交 9206896 字节」，修前是 85 万字节），等到写超时把隧道关掉才放开。**8MiB 以内的积压不再占读循环，超过的照旧。**要做到队列不满也不卡，得让 Relay 按隧道的暂停 / 继续发数据——要新增一条控制消息，没做，方案写在下面留所有者定。
- **`sent:true` 的含义没变，但「Agent 收下了」的窗口变大了。**4MiB 的 POST 修前 10 秒后回 404「已关闭(转发途中…)」，修后 0.06 ~ 0.37 秒就回 200 `sent:true`——数据在 Agent 的队列里，目标并没有读到；10 秒后写超时，隧道照样关掉。这和以前「写进了内核发送缓冲」是同一个意思（内核也只保证本机收下了），只是缓冲从几十万字节变成 8MiB。调用方本来就不该把 `sent:true` 当成「目标收到了」。
- **「读得慢但一直在读」的目标修前也不卡**：内核套接字缓冲先吃下一大截，吃满之后每次写也只等一块的时间（2MiB/s 时约 16 毫秒）。真机脚本第一版按「慢读会卡」写的断言是错的，如实记在「验证」里；这一幕现在只验证数据经队列后逐字节不变（SHA-256）。

### 留所有者：按隧道的暂停 / 继续（要动协议，没做）

现状：目标不读 → Agent 的队列满 → 读循环卡住（最长到 10 秒写超时关隧道）。要做到既不卡、也不掐断（真正的端到端背压），需要 Agent 告诉 Relay「这条隧道先别发」：

- 新增一条 Agent → Relay 的 JSON 信令（比如 `tunnel_flow`：`{tunnel_id, pause}`）。不能用现成的二进制控制帧（`ChanTypeTunnelCtrl`）——Relay 把 flags 不为 0 的隧道帧一律当成 EOF（`ParseBinaryFrame` 的 `isLast = flags != 0`），旧 Relay 收到会把隧道掐了。
- Agent：队列攒到高水位就发暂停，排空到低水位发继续；Relay：`handleTunnelData` 暂停期间不读请求体——背压顺着 HTTP 传回控制台 / CLI（CLI 的 POST 停止读本地连接，本地程序的发送跟着慢下来）。旧 Relay 不认识这条信令，只会打一行「未知消息类型」然后照发——Agent 的队列满了还是按现在的办法（等、写超时关隧道）。
- 做成之后可以顺手放宽「10 秒写不出去就关隧道」（对交互式会话偏严，比如对端的分页程序停着）。这条信令怎么起名、要不要做，请所有者定。

### 验证

- 新增 8 个测试函数（agent：190 → 198），全仓 1186 → 1194。
- 修前证据（红测试原样存档）：远端不读时第一帧就卡在 `HandleData` 上；100KiB 的一帧整帧写出去、不切块；「队列满了要等、关隧道时要放开」在修前无从谈起（第一帧就卡）。「字节流原样到达」「UDP 不切开」「写超时关隧道」三条修前就是对的，守的是这次改动不能碰坏的行为。
- 真机端到端（Windows，真实 Relay + Agent，全 loopback；修前 = 主线 4bb33a8，修后 = 工作树；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b11p.sh`，任务耗时三遍取最小值）：
  - 修前的 Relay + Agent + CLI（主线 4bb33a8）：往不读数据的目标 POST 4MiB，灌数据期间一条 `echo` 任务每遍都是 10.2 ~ 10.3 秒（三轮九遍：10.22 / 10.21 / 10.21、10.24 / 10.34 / 10.32、10.27 / 10.27 / 10.30；对照 0.65 ~ 0.70 秒），POST 本身 10 秒后回 404「已关闭(转发途中,已转交 … 字节)」；POST 16MiB 同样卡 10.3 秒上下。
  - 修后（工作树；三轮的产品代码相同，最后一轮是最终代码）：任务 0.62 / 0.62 / 0.63、0.82 / 0.80 / 0.83 秒（对照 0.63 / 0.84）；机器忙的那一轮是 2.26 / 1.75 / 1.59 秒，对照任务自己也涨到 1.63 ~ 2.78 秒。POST 0.06 ~ 0.37 秒回 200 `sent:true`；12 秒之后这条隧道的 POST 回 404（写超时把隧道关掉了，规矩没变）。POST 16MiB 仍然卡 10.3 秒（忙的那一轮 13.1 秒；队列先吃下 7.8 ~ 8.8MiB）——见「边界」。
  - 数据完整性：目标按 1MiB/s 慢慢读、POST 4MiB 随机数据，目标收到的 SHA-256 和发来的一样（修前修后都是，三轮各一份随机数据）；修后 POST 0.05 ~ 0.29 秒就回（数据先排进队列），修前 3.0 ~ 3.4 秒。
  - 第二十一批的回归（远端 3 秒后关：轮询流 2.8 ~ 2.9 秒结束、之后的数据请求 404；经 CLI 隧道的本地程序 3.0 秒看到关闭、收到 0 字节）都过。
- 脚本带 21 项硬断言，最终代码上全部通过。
- 变异体 10 个：10 个全部被杀。第一遍里两个写得不干净：「大帧不切块」直接 panic（切片越过缓冲区容量）、「UDP 也切块」编译不过——都不算，改写之后由各自的用例杀掉。
- 新用例连跑 30 遍，全绿（27 条 × 30 = 810，含既有的隧道用例）。第一遍 30 遍里红了 3 次：上一条用例的隧道（`t-early`）在读协程里晚一步发的 `tunnel_close` 落进了下一条用例的记录——用例各自等自己的收尾、断言只看自己这条隧道之后 810 次全过。
- 门禁：Windows 全量测试 1181 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。
- 取证弯路（如实）：① 第一轮把「目标按 2MiB/s 慢慢读」当成会被卡的场面，修前实测不卡（任务 0.88 秒，对照 0.97 秒）——读得慢但一直在读只让每次写多等一块的时间。② 第二轮改成 16KiB/s、256KiB，以为一块要等 2 秒总能看到，结果修前 4 毫秒就 POST 完了——内核缓冲把 256KiB 全吃下了。这一幕现在只验证 SHA-256。③ 第二轮修后的任务单次测出 3.35 秒、对照任务也从 1.02 涨到 1.61 秒——机器在忙；改成三遍取最小值之后修前 10.21 / 10.22 / 10.21、修后 0.62 / 0.62 / 0.63。另外脚本里算「上限」的函数第一版把括号写错了（上限是空的，断言全红），已改。

## [未发布] — 2026-12-25 隧道在 Agent 这头断了要告诉 Relay：远端关了连接，轮询流、数据请求、本地程序都要知道（测试 1174 → 1186）

第五轮第二十一批，接 #44。Agent 隧道管理器的文件头写着「任一方 EOF → 发 TunnelClose + 清理」，可 Agent 从来只收不发：远端把连接关了（读到 EOF）、往远端写数据失败，Agent 只在本机把会话关掉，不告诉 Relay。Relay 那边的会话因此一直在——轮询流一直挂着（轮询流自己让会话一直算「有人在读」，60 秒的空闲检查也不会清它）；之后往这条隧道 POST 数据照样回 200 `sent:true`（数据到了 Agent 那头按「隧道不存在」丢掉）；CLI `tunnel -L` 后面的本地程序等不到对端关闭。真机上（修前的 Relay + Agent）远端关了之后轮询流挂满 12 秒仍在、数据请求回 `sent:true`、经 CLI 隧道的本地程序 14 秒都没看到对端关闭。

同一处的第二件事（修的过程中在真机上露出来的）：CLI 的轮询协程不看响应的状态码。目标一接受就关的时候，Agent 的关闭信令常比 CLI 的轮询请求先到，轮询当场回 404——它的错误体被原样写进了本地连接，本地程序收到 54 字节的 `{"error":"隧道 … 不存在或已关闭"}`，被当成对端发来的头几个字节。这个毛病早就有——轮询回的不是 200 时都一样，只是以前要碰上得刚好在开隧道和轮询之间出事；这一批 Agent 开始及时告诉 Relay 之后才成了常事。

每条先写红测试、看到它红，再修；真机上修前、修后各跑了四幕，一共七轮（见「验证」）。

### 修复

- **Agent：隧道在 Agent 这头断了，发 `tunnel_close` 给 Relay**（原因 `eof` / `error`）。远端关闭、往远端写失败这两条路都发；Relay 自己让关的、断线的不回声。通知在自己的协程里发——写失败那条路跑在读循环里，不能让「告诉 Relay」拖住它。
- **Relay：转发数据的请求在隧道中途关了就停**。`handleTunnelData` 原来只等请求体：把请求体读完就回 `sent:true`，哪怕隧道早就没了。现在一起等「请求体 / 隧道还在不在 / 客户端」，隧道关了就停下、回 404，说明里带已转交的字节数。为此打开了 HTTP 全双工（`EnableFullDuplex`）——不打开时读请求体的协程阻塞着，404 写不出去。读请求体出错时回 400（以前照样回 `sent:true`）。
- **CLI：轮询流结束时半关本地连接**。`tunnel -L` 原来只是不再往本地连接里写；现在流一结束就关掉写方向，本地程序在自己的 socket 上读到 EOF。读方向不动——本地程序可能还有话没说完，主线程那条 POST 数据的请求一直陪到它关连接。
- **CLI：轮询不是 200 时不把 Relay 的错误体写进本地连接**（原因打到终端上）；轮询请求没发出去的时候也一样半关本地连接——轮询这条路结束了，之后不会再有目标发来的数据。

### 变更

- `POST /api/tunnel/data`：隧道在转发途中关了，从 200 `sent:true` 变成 404「隧道 … 已关闭(转发途中,已转交 N 字节)」；读请求体出错回 400。`deploy/openapi.yaml` 的说明同步。
- 混搭：新 Agent + 旧 Relay——Relay 处理 Agent 发来的 `tunnel_close` 的分支早就有（只是从没被真 Agent 触发过），轮询流会结束；转发途中的 404 要新 Relay。新 Relay + 旧 Agent——Agent 不发 `tunnel_close`，和修前一样。CLI 的两处改动各自独立。混搭组合这一批没有在真机上跑（只跑了修前、修后两个完整组合），上面是按代码说的。

### 核对后没改

- **写远端仍同步跑在读循环里**（下一批）：目标停止读数据时 `HandleData` 最长卡 10 秒（真机灌 16MB 期间一条 `echo` 任务等了 10.1 秒），之后写超时把隧道掐断——这一批之后这条请求如实回 404「已关闭(转发途中,已转交 N 字节)」。要既不卡又不掐断，得配按隧道的暂停 / 继续（要新增控制消息）。
- **Relay 收到 Agent 的 `tunnel_close` 不记审计**（Relay 自己关隧道也不记；要不要记留所有者）。

### 验证

- 新增 12 个测试函数（agent 5：185 → 190；relay 2：416 → 418；CLI 5：261 → 266），全仓 1174 → 1186。
- 修前证据（红测试原样存档）：远端关闭、写远端失败之后没有 `tunnel_close`；Agent 说隧道关了之后转发不停、请求一直不结束；轮询流结束了本地程序读不到 EOF；轮询不是 200 时错误体写进本地连接（45 字节）；轮询请求发不出去时本地程序挂着。「Relay 让关的不回声」「断线不发」「轮询是 200 时数据原样写过去」三条修前就是对的，守的是这次改动不能碰坏的行为；Relay 的「Agent 发来 tunnel_close → 轮询流结束、同一个 ID 能再开」守的是早就有、从没被真 Agent 触发过的那条分支。
- 真机端到端（Windows，真实 Relay + Agent，全 loopback；修前 = 主线 b388e93，修后 = 工作树；最终代码上一轮，加上 CLI 这处修复之前的六轮；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b11o.sh`；「本地程序」用不解析 HTTP 的探针 `tools/rawprobe`，原样记录收到的字节）：
  - 修前的 Relay + Agent + CLI（主线 b388e93），四幕：① 目标接受 3 秒后再关（轮询流正开着）——轮询流 12 秒后仍开着；之后往这条隧道 POST 数据回 200 `sent:true`。② 目标只接受、从不读——灌 16MB：期间一条 `echo` 任务从 2.57 秒变成 10.63 秒（读循环被「写远端」卡住，是下一批的事），10.44 秒后写超时把隧道掐断，这条请求回 200 `sent:true`。③ 经 CLI 的 `tunnel -L`、目标一接受就关——本地程序 12 秒都没看到对端关闭。④ 经 CLI 的 `tunnel -L`、目标 3 秒后再关——本地程序 14 秒都没看到对端关闭。
  - 修后的 Relay + Agent + CLI（工作树，最终代码）：① 轮询流 2.75 秒结束；之后的数据请求 404「隧道 eof-1 不存在或已关闭」。② 同样被卡 10.11 秒（下一批），10.01 秒后这条请求回 404「隧道 stall-1 已关闭(转发途中,已转交 433760 字节)」。③ 本地程序 0.005 秒看到对端关闭，收到 0 字节。④ 本地程序 3.00 秒看到对端关闭，收到 0 字节。
  - 脚本对修后那一轮带 18 项硬断言（轮询流在远端关闭后 2.5 ~ 7 秒内结束、之后的数据请求 404、灌数据那条 404 且正文带「已关闭」「已转交 N 字节」、两幕 CLI 的本地程序看到关闭且收到 0 字节、修前那一轮的五个基线），全部通过。最终代码上跑了一轮；加上 CLI 这处修复之前的六轮，前两幕每轮一致（修后轮询流 2.75 ~ 2.84 秒结束、灌数据那条 404 带的已转交字节数 41.9 万 ~ 46.7 万）。第三幕在那六轮里本地程序同样 0.005 秒看到关闭，但换掉 curl 之后量到它收到了 54 字节的 Relay 错误体（见下面「取证弯路」）。
- 变异体 20 个：20 个全部被杀（最后一遍）。第一遍有三处不干净，如实记下：① agent 的 L2 / L4 / L5 报「存活」——给变异体跑测试的筛选正则漏了三条新用例（名字里没有 Tunnel），补上之后都被杀；② CLI 的 C3「存活」——它是等价变异体（删掉「半关 + 返回」之后落到的下一行读的是已经读空的错误体，行为和修后一样），改成真正的「不看状态码」之后被杀；③ M1 的锚点匹配到两处，带上后面一行注释才唯一，第一版还编译不过（有个变量没用上）——变异体编译不过不算杀掉。
- 新用例连跑 30 遍，全绿（agent 19 条 × 30 = 570、relay 19 条 × 30 = 570，含既有的隧道 / 轮询用例；CLI 7 条 × 30 = 210）。
- 门禁：Windows 全量测试 1173 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。
- 取证过程中的两处弯路（如实）：① 真机脚本的「本地程序」起初用 curl——退出码 1 而不是预想的 52。curl 把不像响应的字节按自己的规则报错（「Received HTTP/0.9 when not allowed」）、算进「响应头」，`size_download` 是 0，看不出到底收到了什么；换成不解析 HTTP 的探针才量到那 54 字节。② 第三幕起初只有「目标一接受就关」：本地程序连上来时隧道其实已经结束了，走的是「轮询当场 404」那条路，不是「会话开着的时候远端关闭」——补了第四幕（目标接受 3 秒后再关）才是后者的证据。

## [未发布] — 2026-12-25 开隧道的拨号不占 Agent 的读循环：目标不通的那 10 秒，别的隧道、任务不再排队（测试 1162 → 1174）

第五轮第二十批，接 #43。Agent 处理「开隧道」时同步拨号，而它跑在读循环里：目标不通的时候一次拨号要等满 10 秒，这 10 秒读循环一直卡着，这个 Agent 上别的隧道、任务、文件传输全排在后面。真机上（修前的 Relay + Agent）往拨不通的地址开一条隧道，拨号期间另一条目标可达的隧道等了 8.42 秒才开起来（对照 0.013 秒），一条 `echo` 任务 9.47 秒（对照 1.67 秒）。同一处还有两件事：Relay 等不到 ready 回 504 时不告诉 Agent——Agent 那边拨号可能还在进行，拨出来的连接留成一条没人用的隧道（Relay 这边已经没有会话，「长时间没人轮询就关」帮不上它）；Relay 等 ready 的上限和 Agent 拨号的上限都是 10 秒，超时基本总是 Relay 先到，客户端只看得到「等待 Agent ready 超时」，看不到 Agent 那边拨号失败的原因。每条先写红测试、看到它红，再修；真机上把修前、修后、两个混搭组合各跑了三轮（见「验证」）。

### 修复

- **Agent：拨号放到自己的协程里。**`HandleOpen` 只占住 `tunnel_id`、起协程，立刻返回；拨完之后由协程登记会话、回 ready、开始转发（先登记再回 ready 的顺序不变）。同一个 `tunnel_id` 另一次拨号还没完时，第二次 open 当场拒绝——以前拨号占着读循环，两次 open 不可能同时到。
- **拨号期间收到关闭、或者连接断了**：给每次拨号一个号，关闭时记下号；拨完一对上，连接直接关掉、不登记、不回 ready（没有人等它了）。断线时还在拨的一并作废，`tunnel_id` 当场腾出来——重连之后新连接上可以马上用同一个 ID 再开，不用等旧连接上那次拨完；旧的那次完成后只作废它自己。作废的判定和会话的登记在同一把锁里，关闭赶在「拨号完成之后、登记之前」也不会漏成一条没人管的隧道。
- **按会话本身收尾，不按 ID**：读 goroutine 退出、写远端失败这两处的收尾，改成只收拾自己那一条。ID 关掉之后现在可以被立刻复用（Relay 等不到 ready 会通知关隧道、断线当场腾出 ID），上一条的收尾要是晚一步回来，按 ID 去关会关掉下一条。
- **Relay：等不到 ready（504）或者客户端中途走了（502）时，通知 Agent 把这条隧道关掉**（先回客户端，再通知；复用空闲超时那条路的 `tellAgentTunnelClosed`）。

### 变更

- **Relay 等隧道 ready 的上限从 10 秒改成 15 秒**。Agent 拨号的上限是 10 秒；现在 Agent 自己的拨号结果先到，目标不通时客户端拿到的是 200、`accepted:false`、`reason`「dial 失败: dial tcp 10.255.255.1:9: i/o timeout」，不再是 Relay 抢先回的 504。Agent 卡死不动的时候，504 晚 5 秒到。CLI 的显示随之从「Relay 拒绝(HTTP 504): 等待 Agent ready 超时」变成「Agent 拒绝: dial 失败: …」。
- 混搭：新 Relay + 旧 Agent（拨号仍在读循环里）——等待期间别的请求照样卡（旧 Agent 的毛病，升级 Agent 才好），但目标不通的那条从 504 变成带原因的 `accepted:false`；Relay 放弃时发的关闭信令，旧 Agent 会在拨完之后处理，拨出来的连接同样关掉。旧 Relay + 新 Agent——不再卡；目标不通时旧 Relay 仍抢先回 504（它不等 Agent 的拨号结果，也不发关闭信令；新 Agent 的拨号 10 秒超时后自己收尾，不留连接）。
- `deploy/openapi.yaml` 里 `/api/tunnel/open` 的 200 / 502 / 504 说明同步。

### 核对后没改

- **Relay 的空闲定时器到期回调仍按 ID 找会话**（`tunnelExpired`）：会话摘掉时会停掉定时器，剩下的窗口是「回调已经启动、还没拿到锁」和「同一个 ID 被重新开出来」同时发生——微秒级，控制台每次开隧道都生成新的 ID。
- **Agent 侧没有「隧道开着却没数据」的超时**：一条拨通了却没人用的隧道，由 Relay 的 60 秒空闲检查关掉，Agent 自己不清。
- **上传 init 的处理（旧半截第一次续传的重算）仍在读循环里**：有检查点之后最多算 64MiB 多一点；没有检查点的旧半截第一次续传仍要整个算一遍（第十九批留下的候选，下一批）。

### 验证

- 新增 12 个测试函数（agent 9：176 → 185；relay 3：413 → 416），全仓 1162 → 1174。既有的「同一个 tunnel_id 开第二次被拒」用例改成等第一次拨完再开第二次——拨号不占读循环之后，第二次 open 落在第一次还在拨号的时候，挡住它的是另一条检查。
- 修前证据（红测试原样存档）：开隧道的处理在拨号放行之前一直不返回；拨号期间收到关闭、或者断线，拨出来的连接照样留下、会话照样登记、ready 照样发；Relay 等 ready 超时 / 客户端走了，Agent 没收到关闭；等 ready 的上限 10 秒不比拨号上限长。其余几条（同一个 ID 的并发、断线后复用、晚到的收尾）守的是这次改动引入的新路径，修前没有对应行为，由变异体守。
- 真机端到端（Windows，真实 Relay + Agent，全 loopback；修前 = 主线 d2a1e4c，修后 = 工作树；黑洞地址 10.255.255.1:9 在这台机器上连接超时；脚本在仓外 `D:/Temp/reins-r3/tools/e2e-b11m.sh`）：
  - 修前的 Relay + 修前 Agent(主线 d2a1e4c):对照——目标可达的隧道 0.013 秒开起来、`echo` 任务 1.67 秒;往 10.255.255.1:9 开一条隧道(拨号要拨满 10 秒),拨号期间另一条目标可达的隧道等了 8.42 秒、任务 9.47 秒;拨不通的那条 10.00 秒后回 504「等待 Agent ready 超时」。Agent 日志里「开启隧道 ok-1」排在 10 秒后的「dial 失败 dead-1」之后。
  - 修后 + 修后:同样的对照 0.012 秒 / 1.80 秒;拨号期间另一条隧道 0.004 秒、任务 1.07 秒;拨不通的那条 10.00 秒后回 200 `accepted:false`「dial 失败: dial tcp 10.255.255.1:9: i/o timeout」。
  - 旧 Relay + 新 Agent:拨号期间不再卡(0.004 秒 / 0.95 秒);拨不通的那条旧 Relay 仍抢先回 504。
  - 新 Relay + 旧 Agent:等待期间照样卡(8.41 秒 / 9.23 秒——旧 Agent 的拨号还在读循环里);拨不通的那条从 504 变成带原因的 `accepted:false`(新 Relay 等到 15 秒,旧 Agent 自己的拨号 10 秒超时后回了拒绝)。
  - 修后 + 修后、客户端等不及先走(curl 2 秒超时,退出码 28):Agent 日志 2 秒后「dead-2 还在拨号就收到关闭(remote closed: client left before ready):拨出来的连接会直接关掉」,拨号超时后「隧道 dead-2 拨号完成之前已经关了,这次的结果不作数(拨出来的连接一并丢掉)」,没有「就绪」。
  - 一共跑了三轮(前两轮的代码只差一行注释里的数字和一条日志的措辞):修前 8.41 / 9.10、8.43 / 9.13、8.42 / 9.47 秒;修后 0.003 / 0.80、0.003 / 0.80、0.004 / 1.07 秒。脚本对修后那一轮带 14 项硬断言(拨号期间开隧道 ≤ 2 秒、任务 ≤ 5 秒、拨不通那条 9 ~ 14 秒之间回 200 且带 dial 失败、旧 Relay 配新 Agent 同样不卡、修前那一轮应明显被卡 ≥ 3 秒、客户端先走时的两行日志),三轮全部通过。第一轮有 3 项「不满足」是脚本自己的毛病(后台那条隧道的结果没写出来),不是产品行为。
- 变异体 22 个：22 个全部被杀（最后一遍）。第一遍（21 个）17 个被杀、2 个编译不过（不算）、2 个存活：①「作废的拨号不关连接」——用例里「对端把连接关了」的断言写成「读出错就算」，读超时也算出错，这条断言对任何一条没关的连接都成立；改成只认 EOF。②「ID 上已有会话也放行」——见上面那条既有用例。改完再跑，22 个里「写远端失败时按 ID 收尾」存活：新写的用例里数据帧的协程可能还没走到写远端，上一条就关了，写失败根本没发生；给夹具加「已进入写」的信号、等到它再关，才杀掉。
- 新用例连跑 30 遍，全绿（agent 15 条 × 30 = 450、relay 17 条 × 30 = 510，含既有的隧道 / 轮询用例）。
- 门禁：Windows 全量测试 1161 PASS + 4 SKIP（在最终代码上跑了两遍：第一遍 `cmd/reins` 的 `TestNetShRealExecution/check_关着的端口` 失败一次——一条真实网络用例，`timeout 3` 的 3 秒被进程启动吃掉、报成「3 秒内没有响应」；它和这一批改的代码不在一个包（agent / relay 都是 `package main`，它导入不到），同一份代码更早的一遍、之后单独跑的 8 遍、第二遍全量都过）；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

## [未发布] — 2026-12-25 续传不再整文件重算哈希：Agent 边收边落哈希检查点，半截大到算不完的上传也续得上（测试 1151 → 1162）

第五轮第十九批，接 #42。续传时 Agent 要把已有的 `.part` 读一遍喂给 SHA-256（算出来的才是整文件的摘要），而这一遍跑在 Agent 的读循环里。修前每次续传都从第 0 个字节算起：半截大到算不完 30 秒，Relay 等 ready 超时、回 504；再大一些，读循环一直卡在算哈希上、不收包，Agent 自己的看门狗可能把连接掐掉。这台机器上读加固态哈希是 934 MB/s——28GiB 以上就这样；机械盘上四五 GB 就够。走到这条路的是带期望摘要的整文件上传（SDK 拿可定位的 reader、直接调接口的调用方）；CLI 超过 50MB 走分片，每片 10MB，不受影响；不带摘要的上传不续传（第十七批）。每条先写红测试、看到它红，再修；真机上用 48GiB 的半截把修前、修后两个 Agent 各跑了一轮（见「验证」）。

### 修复

- **带期望摘要的上传每写满 64MiB，把哈希的中间状态存到 `<目标>.part.hashck`**（先写临时文件再改名，不会留下一半）。续传时检查点还在、位置不超过半截的长度，就只补算它之后的那一截（最多 64MiB，加上一次中断前没写满的尾巴）；已满快路径（`.part` 与声明等大）同理。
- **旧版本 Agent 留下的半截没有检查点**：这一次还是整个算一遍，但边算边落检查点，算完把检查点挪到半截的末尾——从下一次续传起只补算尾巴（算到一半 Agent 被重启也算过的不白算）。
- 检查点对不上半截就不能用：位置超过了半截的长度、文件损坏、状态长度不对、版本不认识——都当作没有检查点，整个半截重算。检查点错了最坏的结果是整文件摘要对不上：上传报校验失败、`.part` 删掉从头传，不会让错文件通过校验。

### 变更

- 目标机上带摘要的上传进行中会多一个 `<目标>.part.hashck`（几十到几百字节）。它跟着 `.part` 走：上传完成、校验失败、取消、丢弃半截、孤儿清扫时一起删；中断（留着 `.part` 续传）时一起留。Agent 被杀在「半成品改名之后、检查点删除之前」的窄窗口里会留下一个孤儿检查点，下一次同路径上传从头收时清掉。
- 不带期望摘要的上传不落检查点（这种上传不续传）。
- 「续传前把半截读一遍」失败时的收尾从「截短成空文件」改成「删掉重建」，和不带摘要 / 过大两处丢弃半成品走同一个函数。

### 核对后没改

- **旧半截第一次续传的那一遍重算仍在读循环里**（算得够久，Agent 还是被看门狗断线一次）。把重算挪出读循环要动 init 的处理顺序（取消信令可能先于 init 处理完到达），另开一批。
- **Relay 等 ready 的 30 秒没调**：有了检查点，续传前要算的最多 64MiB 多一点。
- **检查点不进孤儿清扫**：它只在 `.part` 被本进程删掉时跟着删；`.part` 被别人删掉留下的检查点是个小文件，下一次同路径上传从头收时清掉。要不要跨重启也清这类小文件，和 `.part` 自己的那条一起留所有者。

### 验证

- 新增 11 个测试函数（全在 agent：165 → 176），全仓 1151 → 1162。
- 修前证据（红测试原样存档）：传到一半中断之后盘上没有检查点；再续传时重算了整个 2500 字节（修后 500）；半截 1750、检查点在 1000 的重启续传重算了 1750（修后 750）；已满快路径重算了 4900（修后 900）。
- 真机端到端（Windows，真实 Relay + Agent，全 loopback；修前 = 主线 0d7b2e0 的 Agent，修后 = 工作树的 Agent；目标机上放一个 48GiB 的半截——NTFS 稀疏文件，不占磁盘；上传用只发请求头就半关写端的探针）：
  - 修前的 Agent：第 1 次续传 30 秒后 504「等待 Agent ready 超时」；Agent 日志 09:55:27「续传 old-1: 从 offset=51539607552 继续」、09:56:23「上传会话 old-1 就绪」（算了 56 秒）；第 2 次续传还是 504（又等了 30 秒）——盘上没有检查点，又从第 0 个字节算起。
  - 修后的 Agent：第 1 次同样 504（旧版本留下的半截没有检查点，躲不过），Agent 日志「没有可用的哈希检查点，半截 51539607552 字节整个算了一遍（55.294s）」，算完盘上有了检查点（位置就在半截末尾）；第 2 次续传 0 秒拿到应答——ready 立刻到了，Relay 往下走到「跳过前 N 字节」、请求体是空的，回 400「续传 seek 失败」；Agent 日志「哈希检查点可用，只补算了 0 字节（2ms）」。
  - 开工前的确认实验（主线现在的 relay + agent，同一台机器、同样 48GiB 的稀疏半截）：第 30 秒客户端收到 504；Agent 09:32:43 开始算，09:33:42「死连接检测: 58s 无收包，强制断开重连」，09:33:43「上传会话 exp-1 就绪」「关闭 1 个传输会话」、436ms 后重连。看门狗是否触发取决于心跳计时的相位（阈值 45 秒、每 15 秒查一次）——真机对照的两轮里算 55～56 秒都没撞上查的那一瞬，没有断线。
- 变异体 18 个：18 个全部被杀。第一遍 4 个是我把变异体写坏了（编译不过）、1 个存活——「补算完不把检查点挪到半截末尾」：用例把间隔调到 1000 字节，一口 64KB 就读完，逐块落检查点的那条路顺手把它写了，盖住了这一处；补了一条间隔 64KB、半截 150,000 字节的用例才杀掉。
- 新用例连跑 30 遍（GOMAXPROCS=2），全绿。
- 门禁：Windows 全量测试 1149 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

## [未发布] — 2026-12-25 Relay 放弃一次传输时让 Agent 一起收尾：续传跳字节失败、等 ready 超时、等 ready 时客户端走了、数据帧送不到 Agent——Agent 那头不再留着占着路径的会话（测试 1145 → 1151）

第五轮第十八批，接 #41。Agent 在回 ready 之前就把传输会话建好了，会话占着目标路径。Relay 这头放弃一次传输的时候如果只回错误就走了，Agent 那头的会话要等到空闲清扫（约 2 分钟）才收，这期间同一个文件重传被「该路径正在被另一个传输占用」拒绝。第十一批修过其中一处（客户端的上传流在正式传数据时断了）；这一批把同一个处理函数里 Relay 会中途放弃的路径逐条数了一遍，补上另外几处。每条先写红测试、看到它红，再修；真机上用修前、修后两个 Relay 各跑了一轮（见「验证」）。

### 修复

- **上传：续传跳字节失败**。Agent 报了续传偏移，Relay 要把请求体的前 N 字节丢掉——请求体比 N 短（磁盘上的半截比这次的文件大，这次又没带 `size`），或者跳到一半客户端的流断了（这一段客户端在满速上传，断线概率与正式传一样）。修前只回 400「续传 seek 失败」。
- **上传 / 下载：等 Agent ready 超时**。修前只回 504。Agent 迟早回 ready、建起会话；下载的话 ready 之后跟着的是整个文件，白发。
- **等 ready 时客户端走了**。上传修前只回 502（没人收）；下载修前连请求的 ctx 都没监听——客户端走了 Relay 还干等 30 秒才回 504。
- **上传：数据帧送不到 Agent**（数据面连接断了，或这次传输 30 分钟的总超时到了）、**isLast 帧写失败**。修前只回 502，Agent 的会话开着等后面的数据。

现在这几处 Relay 都在回错误之前给 Agent 发取消信令（同一个函数 `tellAgentToStopXfer`，第十一批那处也并了进去、行为不变）。取消排在 init 之后、Agent 按顺序处理，哪怕取消发出时 init 还没处理完，会话也收得掉。信令一律带 `keep_partial`：这几处都没有往 Agent 的半成品里写过新字节（数据帧那两处写过去的也都是这个文件的前缀），已有的 `.part` 原样留着，下一次带摘要的上传接着续。

### 变更

- 回给客户端的状态码与正文都没变。唯一的差别是下载「等 ready 时客户端走了」：修前 Relay 干等 30 秒才回 504，现在立刻收尾——客户端已经走了，没人看得到这个差别。
- 等 ready 的 30 秒、一次传输的 30 分钟从写死的常量改成包级变量 `xferReadyTimeout` / `xferTransferTimeout`（默认值不变，测试里调短）。
- 修 AGENTS.md 一处排版：第十七批概述那一段的末尾被上一批的文档脚本粘上了下一张表的表头（「指标」表渲染出来是坏的）。

### 核对后没改

- **不带摘要的上传中断后 `.part` 仍留下**（第十七批「变更」里写过）。想过改成「续不了传的半成品当场删」，核对后没改：留下的 `.part` 并非没用——之后用 CLI 的普通上传（带 `sha256`）重传同一个文件时，Agent 接着它续、最后核对整文件，是安全的；占磁盘的时间有界（下一回同路径的上传会丢掉它，或 2 小时后的孤儿清扫）。不为整理磁盘去改「中断就删已收数据」。
- **Agent 在回 ready 之前断线**的那一处不发取消：连接已经断了，Agent 重连时 `CloseAll` 会关掉中继会话。
- **数据发完之后等校验结果**的两处不发取消（客户端走了、等 5 分钟回 202「已发出、待校验」）：Agent 已经收到 isLast，自己会收尾，结果可能就是成功。

### 验证

- 新增 6 个测试函数（全在 relay：407 → 413），全仓 1145 → 1151。
- 修前证据（红测试原样存档）：每一条都红在「Agent 没收到取消信令」上，状态码断言都过了（400 / 504 / 502 与修后相同）。
- 真机端到端（Windows，真实 Relay + Agent + CLI，全 loopback；修前 = 主线 fbb3af5 的 Relay，修后 = 工作树的 Relay，Agent 与 CLI 两轮相同；40MB 的文件走整文件上传）：
  - 修前的 Relay：带期望摘要的上传在 12MB 处断开，应答 `400 {"error":"上传中断: 已传 12582912 bytes"}`，Agent 留下 12MB 的 `.part`（第十一批修过的那条路）；接着只发 6MB（比 `.part` 短）——Agent 日志「续传 xfer-b-old: 从 offset=12582912 继续」「上传会话 xfer-b-old 就绪」，Relay 应答 `400 {"error":"续传 seek 失败: unexpected EOF"}`，之后这次传输在 Agent 日志里再没有下文；3 秒后 CLI 重传——`reins: 上传失败: agent 拒绝: 该路径正在被另一个传输占用,请稍后重试`（退出码 1），Agent 日志「拒绝并发同 path …(被占用)」。
  - 修后的 Relay：前两步的应答逐字相同，区别是会话建好的同一秒 Agent 日志多了一行「中断 xfer-b-new(已收到的部分留着续传)」；CLI 重传退出码 0，Agent 日志「续传 … 从 offset=12582912 继续」「上传完成 …: 29360128 bytes」（只写了剩下的 28MB），远端文件的 SHA256 与本地一致。
  - 其余几处真机上造不出来（「数据帧送不到 Agent」「等 ready 超时」「等 ready 时客户端走了」：真 Agent 立刻回 ready、连接不会只断数据面那一条），只有假 Agent 上的测试；写失败那两处是用 30 分钟总超时造的。
- 变异体 11 个：11 个全部被杀（每一处取消各去掉一次、把 `keep_partial` 改成 false、让下载的 ctx 分支永不触发、让取消信令拿一个已经过期的 ctx 写）。
- 新用例连跑 30 遍（GOMAXPROCS=2），全绿。
- 门禁：Windows 全量测试 1138 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。
- 真机脚本第一遍没作数，如实记下：探针二进制（`xferprobe`，只发一部分请求体就半关写端、再读应答——curl 掐连接的时候已经不等应答了）编在了别的目录，脚本到产物目录里找，A / B 两步都没发出去；判分把它记成 FAIL / BAD 而不是放过。改了路径重跑。

## [未发布] — 2026-12-25 不带哈希的上传不能续传：换一个文件传到同一路径，不再接在旧文件的半截后面（测试 1142 → 1145）

第五轮第十七批，接 #40。哪些上传不带期望摘要：网页控制台的文件上传（既不带 `size` 也不带 `sha256`）、CLI 的管道上传（`file upload … -`，stdin 只能读一遍）、SDK 拿不可定位的 reader 上传。修前 Agent 对这些上传照样按磁盘上已有的 `.part` 续传。这一批是读完第十六批「没报错不等于传完了」之后，回头看上传方向的「没带摘要」时看出来的。每条先写红测试、看到它红，再修；另外在真机上用 curl 模拟控制台的上传，把修前、修后两个 Agent 各跑了一轮（见「验证」）。

### 修复

- **同一路径上一次传的是别的文件，这次的内容接在它的半截后面**。上一次上传中断（网络断开、关了页面）之后 `.part` 留在目标机上；这一次换一个文件传到同一个路径，Agent 报的续传偏移是旧文件的长度，Relay 把新文件的开头跳过、Agent 把剩下的接在旧内容后面——装上去的是拼接错的文件，应答「上传成功」、带着这个错文件的 SHA256。
- **旧半截与这次等大，整个旧文件被当成品**。`.part` 的大小正好等于新文件时（带 `size` 走已满快路径；不带 `size` 时 Relay 把整个请求体跳过），远端文件是上一次那个，应答「上传成功」。
- 现在不带期望摘要的上传不续传：已有的 `.part` 丢掉，从头收。带摘要的上传照旧续传、照旧走已满快路径（最后核对整文件，接错了会失败）。

### 变更（升级须知）

- **网页控制台、管道上传、流式 SDK 上传中断之后重传，从头传**（修前接着传）。代价是这些上传断了之后已传的部分白费；换来的是不会装上错文件。
- Relay 在客户端上传流断开时照旧发带 `keep_partial` 的取消，Agent 照旧留下 `.part`——对不带摘要的上传，这份半成品下一回会被丢掉（2 小时后也会被孤儿清扫清掉），只是多占一阵磁盘。
- 三条既有用例按新的口径改了：`TestFastPathExactPartStillCompletes` 去掉「不带摘要」那一格；`TestOwnedTempRecordIsDroppedByTheFastPath` 与 `TestRelayAbortKeepsTheReceivedPart` 的 init 带上期望摘要。

### 核对后没改

- **没有让网页控制台带上摘要**：浏览器里没有流式的哈希接口（`crypto.subtle.digest` 要把整个文件读进内存），大文件算不动。要做的是「只对开头一段算哈希、Agent 续传前核对这一段」这样的协议扩展，要不要做留所有者。
- 带摘要的上传续传时，前缀的内容只靠最后的整文件校验兜底（接错了要传完才知道）：与修前一致。
- CLI 的管道上传拿不到大小（stdin），Relay 的 `size` 校验用不上：与修前一致。

### 验证

- 新增 3 个测试函数（全在 agent：162 → 165），全仓 1142 → 1145。
- 修前证据（红测试原样存档）：`.part` 里是别的文件的前 16 字节、这次的文件 29 字节——续传偏移 16，传完目标文件是「旧前缀 + 新文件的后半段」；`.part` 与这次等大、带 `size`——「ALREADY_COMPLETE」加上旧文件的哈希；等大、不带 `size`（控制台）——偏移 29，新内容整个接在旧文件后面。对照项「带摘要的上传从断点续、等大的走快路径」修前修后一样。
- 真机端到端（Windows，真实 Relay + Agent，上传用 curl 模拟网页控制台：`POST /api/transfer/upload`，不带 `size`、不带 `sha256`；修前 = 主线 8012756 的 Agent）：
  - 修前的 Agent：传 A 到 4MB 时连接断开，Agent 留下 4MB 的 `.part`；接着往同一路径传 B（8MB）——Agent 日志「续传 … 从 offset=4194304 继续」，应答 `{"bytes":4194304,"sha256":"470d2af9…","status":"uploaded"}`，远端文件与 B 对不上（A 的前半截 + B 的后半截）；手工放一个与 B 等大的旧文件当 `.part` 再传 B——「已满快路径完成」，远端是那个旧文件；同一个文件 A 重传——接着传完，sha256 对得上。
  - 修后的 Agent：三处都是「丢弃无法核对的 .part … resume=0」，远端文件就是这次传的（B 的 sha256 一致）；同一个文件 A 重传从头传完，sha256 对得上（代价）。
- 变异体 4 个：3 个被杀；1 个（只删半成品、偏移不归零）核对后是等价变异——下一行给哈希喂已有内容时在空文件上读不够，现成的恢复路径把偏移归零、从头收，最终状态一样。
- 新用例连跑 20 遍 × 2（GOMAXPROCS=2 与 1），全绿。
- 门禁：Windows 全量测试 1132 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。
- 真机脚本第一遍没作数，如实记下：「中断」那步靠 curl 的 `--limit-rate` 拖慢上传，这台机器上没起作用，20MB 一口气传完了、没造出半截；第二轮本该换上修后的 Agent，复制时路径写错、`cp` 静默失败，跑的还是修前的 Agent。改成「只喂 4MB 就把连接掐了」、复制失败会记一行之后重跑。

## [未发布] — 2026-12-25 整文件下载半截不再报成功：Relay 没传完不让应答正常收尾，CLI 对长度、下不完不动原来的文件（测试 1134 → 1142）

第五轮第十六批，接 #39。`file download` 走中继、不分片的那条路径（不超过 50MB 的文件，以及查不到远端大小的下载）。这一批是顺着上一批「下载查不到远端哈希」那条往回读 CLI 的下载代码时看出来的：分片下载逐片对长度、整文件对 SHA256，直连下载 2026-12-24 起对长度，只有这条路一直只看「读的时候没报错」。每条先写红测试、看到它红，再修；另外在真机上把修前 / 修后的 Relay 与 CLI 四种组合各跑了一遍（见「验证」）。

### 修复

- **Agent 在下载途中断线，半截文件落盘、打「✅ 下载完成」、退出码 0**。Relay 的下载处理函数在 Agent 断线（或这次传输被取消）时把缓冲里的数据发完就让应答正常收尾——客户端看到的是正常的 EOF。现在没传完的应答不正常收尾：Relay 掐断连接，客户端读到的是错误（HTTP/1.1 与 HTTP/2 各有用例）。
- **应答正常收尾了、字节却不够，CLI 不对长度**。中间的代理可能把掐断「理顺」成正常收尾；老 Relay 根本不掐。Relay 现在在整文件下载的应答头里带文件大小（`X-Xfer-Size`，分片下载不带），CLI 拿它对长度；老 Relay 没有这个头，退而用下载前探到的大小。对不上报「下载不完整: 收到 X,应为 Y」，退出码 1。
- **下载一开始就把目标位置原来的文件截了**。修前直接 `os.Create` 目标文件再往里写：下载中途失败，原来的好文件也没了。现在先写 `<目标>.dlpart`，长度对上才改名顶替目标文件（与直连下载同一个临时名）；下不完时临时文件清掉、原来的文件不动。
- **管道模式（`<local-path>` 写 `-`）的 stdout 里混着一行「下载 … → -」**。修前这行走 stdout，数据流前面多出这一行文字（真机上实测多 79 字节，长短看远端路径），接着管道用的下游拿到的不是文件。现在走 stderr；stdout 里只有文件内容。管道模式下长度对不上时报错退出（已写出的部分留在 stdout 里，错误里说明）。
- **SDK 的 `Download` 同样只看「读的时候没报错」**：半截的应答当完整的交给调用方、返回 nil。现在拿 `X-Xfer-Size` 对长度，对不上返回「下载不完整」的错误；老 Relay 没有这个头，没法对。

### 变更（升级须知）

- **没传完的下载，客户端这头从「正常结束」变成「连接出错」**：网页控制台的下载走浏览器原生下载（`<a>`），没传完时应当被浏览器标成失败，不再是一个看着完整的半截文件（浏览器里的表现没有实测，只验了 Go 的客户端：CLI 与 SDK）；SDK 的 `Download` 读 body 时得到错误。
- 整文件下载的应答头多了 `X-Xfer-Size`（整文件下载才有，分片下载不带）。
- 管道模式的提示行从 stdout 挪到了 stderr，少了一行「(写入 stdout)」（「下载 … → stdout」那一行本来就有）。
- 目标位置原来的文件被别的进程占着（不允许删除 / 替换）时：修前一开场就报「创建文件失败」，现在要等下载完、改名时才报「落盘失败」（这一趟下载白费）。直连下载与分片下载一直如此。
- 关闭临时文件出错现在算失败（修前 `defer f.Close()` 的错误被忽略）。这一支没有用例（没法在不造假文件系统的前提下让 Close 出错）。

### 核对后没改

- **没有给整文件下载加 SHA256 校验**：整文件下载的协议里 Agent 不报哈希（直连路径有 trailer 带哈希）。长度对得上只说明字节数对，内容靠传输层（TLS）。要加得动协议，没做。
- **整文件下载失败不重试**（与修前一致）：分片下载逐片重试，整文件这条路只有一次。
- 查不到远端大小（相对路径探不到 workspace 等）而且 Relay 是老的：没有长度可对，只靠连接出错。
- 上一批记下的候选没动：远端合并被杀留下的 `<目标>.merging`；两个 CLI 同时往同一个本地文件下载没有互斥；中继路径上「Agent 不在线」与「文件不存在」同为 404。

### 验证

- 新增 8 个测试函数（relay 3：404 → 407；cmd/reins 4：257 → 261；client 1：52 → 53），全仓 1134 → 1142。
- 修前证据（红测试原样存档）。Relay（真 Relay + 真 WebSocket + 假 Agent，Agent 发完一帧之后断线、没有 isLast）：客户端先读到 64KB，Agent 断线后又读到 655360 字节，**没有报错**——应答是正常收尾的；整文件下载的应答头没有 `X-Xfer-Size`。CLI（假 Relay 的应答只有 400 字节、应为 1000）：应答半截就收尾——「下载却报了成功」，退出码 0，目标位置原来的文件被换成了那 400 字节；连接中途断掉——报了错，可原来的文件已经没了；管道模式——报成功，stdout 里是 1027 字节而不是 1000（开头是「下载 a1:remote.bin → -」）。对照项「完整的下载落盘、不留临时文件」修前是绿的。SDK（假 Relay 的应答头说 20 字节、只来了 8 个）：`Download` 返回 nil、把 8 个字节当完整的交出去了；对照项（长度对得上 / 没有应答头 / 应答头不是数字）修前修后一样。
- 真机端到端（Windows，真实 Relay + Agent + CLI，全 loopback，`-token` 模式、关直连；Agent 的下载发送限速设成 2MB/s，40MB 的文件要传 20 秒，本地收到约 8MB 时把 Agent 杀掉；修前 = 主线 4b7bce0）。四种组合各跑「传到一半杀 Agent」「不杀（对照）」「管道模式」：
  - 杀 Agent：修前 Relay + 修前 CLI——退出码 0，打「✅ 下载完成: 8.8 MB」，目标位置原来的文件被换成 9175040 字节的半截（缺陷复现）；修前 Relay + 修后 CLI——退出码 1，「下载不完整: 收到 8.8 MB,应为 40.0 MB」，原来的文件还在、不留临时文件（老 Relay 应答正常收尾，CLI 拿探到的大小对出来）；修后 Relay + 修前 CLI——退出码 1，「写入文件失败: unexpected EOF」（新 Relay 掐断了连接，老 CLI 也报错了），可老 CLI 照样把原来的文件截了；修后 Relay + 修后 CLI——退出码 1，同一句，原来的文件还在、不留临时文件。
  - 对照（不杀）：四种组合都退出码 0，sha256 与远端一致。
  - 管道模式：修前 CLI 的 stdout 是 41943119 字节（文件是 41943040，多出 79 字节——「下载 … → -」那一行，长短看远端路径），sha256 对不上；修后 CLI 恰好 41943040 字节、sha256 一致。
- 变异体 15 个：15 个被杀。没有存活的。2 个第一遍不算数：一条的改法让变量变成未使用（编译错误，报的是 BUILD-FAILED）；一条的锚点个数写错了（工具报 ANCHOR-MISS，没真的跑）。改正后重跑，都是被用例杀死的。
- 新用例连跑：Relay 3 条 20 遍（GOMAXPROCS=4）+ 30 遍（GOMAXPROCS=1）、CLI 4 条 10 遍、SDK 1 条 10 遍，全绿。
- 门禁：Windows 全量测试 1129 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。
- 真机脚本前四遍都没作数，如实记下：第一遍脚本自己写坏了（`local` 那一行把 `tag` / `cli` 两个变量弄丢）；第二遍 Agent 换了目录之后默认允许的根跟着变，远端文件被路径策略拒绝、脚本干等；第三遍用任务面板停第二遍时只停掉了外层，里层的脚本还活着，两份共用同一个产物目录、互相杀对方的 Agent——结果表里同一个场景一行 DEFECT 一行 BAD；第四遍结果都对，只是判分规则没给「新 Relay 配老 CLI」（报错、但保不住原文件）这种组合定义，记成了 BAD。补上规则后第五遍作数。

## [未发布] — 2026-12-25 孤儿分片清扫：不再拆掉还在进行的上传，不碰用户自己的文件（测试 1125 → 1134）

第五轮第十五批，接 #38。Agent 每 30 分钟清一次 workspace 顶层的孤儿分片（S3：分片上传崩溃后 `.ftpartNN` 残留没人清，防磁盘泄漏）。这一批是对着 README 能力表「孤儿分片 sweep」那一行核代码时看出来的，两处：清扫只保护「此刻正在接收的那一片」，名字的匹配又过宽。每条先写红测试、看到它红，再修；另外在真机上把修前、修后两个 Agent 挂在同一个 relay 下对照（见「验证」）。

### 修复

- **上传总时长超过约 2 小时，早期的分片被当成孤儿删掉，合并时「分片不全」、整次失败**。一次上传里传完的分片不再占着传输路径；清扫的判据是「文件 2 小时没人动、且不是活跃传输的路径」，于是先传完的那些到了 2 小时就在下一轮清扫里被删。总时长超过 2 小时的上传（慢链路上传几 GB——README 里自己测的家庭上行 0.54MB/s，2 小时不到 4GB）到合并时分片已经不全；这个错被当成结构性失败不重试，重试也传不完。现在按「家族」记：某个目标文件名下最近有分片开始接收（在传、刚传完、合并 / 列分片 / 重试退避那一段），它名下早期的分片就不算孤儿；家族 2 小时没有新分片开始，旧分片才重新变成可清的孤儿。
- **用户的文件会被删：名字里含 `.ftpart`、或以 `.part` 结尾的都当成分片残留**。workspace 是相对路径上传的默认落点，用户传一个 `notes.part`、`report.ftpart`、`a.ftpart.bin` 放着，2 小时后就被 Agent 删掉。现在分片按形状认（`<基名>.ftpart<序号>`，可带 `.part`），其余不碰；以 `.part` 结尾的只删本进程里 Agent 自己打开过用于写的半成品。

### 变更（升级须知）

- **Agent 重启之前留下的 `.part` 半成品不再被清扫**：Agent 只认本进程里自己写过的（没在磁盘上留记录）。下一回同一路径的上传会接着用或截掉它；别的路径上的会一直留着。要跨重启也清，得让 Agent 在磁盘上记下自己写过的临时文件，这一批没做。
- 名字碰巧像分片的用户文件仍会被清（`xxx.ftpart0001` 这种）——分片的名字就是这个形状，从名字上分不开。
- 清扫的范围没变：仍只扫 workspace 顶层（扩到子目录等于扩大自动删除的范围，留所有者）。

### 核对后没改

- **2 小时的续传窗口没变**：中断超过约 2.5 小时再回来，分片已经被清，整个重传。要不要放宽（比如 24 小时）是取舍，留所有者。
- 整文件（不分片）上传的 `.part` 半成品：客户端 2 分钟没动静，会话被空闲清扫收掉；半成品留到 2 小时后被这一轮清扫清掉，与修前一致。
- 下载方向在 Agent 上不落分片，不受影响。

### 验证

- 新增 9 个测试函数（全在 agent：153 → 162），全仓 1125 → 1134。
- 修前证据（红测试原样存档；直接调清扫函数，文件的时间用 `os.Chtimes` 摆到 3 小时前）：第四片正在接收时清扫——日志「孤儿分片清理: 删除 3 个」，同一次上传里早已传完的三片被删；最后一片刚传完、没有在途传输时同样被删；workspace 里 3 小时前的 `notes.part`、`report.ftpart`、`a.ftpart.bin` 被删（「删除 3 个」）。对照项「真没人要的分片照旧要清」修前是绿的。
- 真机对照（Windows，真实 relay + CLI；同一个 relay 下挂两个 Agent——修前的〔主线 4853a3f〕与修后的，各一个 workspace）：两边都上传 240MB 到「29 片传完、最后一片被锁住」，把分片的时间摆到 3 小时前，各放一个 3 小时前的 `notes.part` 和一个真孤儿 `old.bin.ftpart0000`，等清扫跑一轮（30 分钟一次，从 Agent 连上算起）。修前的 Agent 日志「孤儿分片清理: 删除 31 个」——29 片分片、用户的 notes.part、真孤儿全没了，再上传时没有续传行、30 片整个重传；修后的 Agent「删除 1 个」（只清真孤儿 old.bin.ftpart0000），29 片分片与 notes.part 都在，再上传「断点续传:跳过 29/30 片」、只传最后一片、合并后 sha256 一致、notes.part 还在。
- 变异体 13 个：13 个被杀。没有存活的。13 个里有 4 个第一遍不算数：三条的改法让变量变成未使用（编译错误，报的是 BUILD-FAILED）——换成「键写错」「条件永假但变量仍被读」这类能编译的写法；一条（已满快路径收尾不划掉记录）第一遍确实存活，补了一条测试才杀掉。
- 新用例连跑 10 遍，全绿。
- 门禁：Windows 全量测试 1121 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

## [未发布] — 2026-12-25 远端任务的超时随文件大小走：查哈希、列分片、合并不再被固定值卡死；没校验的下载收尾时明说（测试 1120 → 1125）

第五轮第十四批，接 #37。分片传输里有三处任务要在目标机上把整个文件读一遍：下载开跑前查远端哈希，上传续传前列已传分片（每片算一遍哈希），上传收尾时合并（读一遍分片、写一遍、再读一遍算哈希）。这三处的超时都不随文件大小走——修前查哈希固定 120 秒、合并固定 600 秒，列分片按 64MB/s 估算又封顶 600 秒。任务到了超时由 Agent 把进程杀掉、回「超时或取消」，于是大文件在慢一些的存储上：下载打一句警告、不做整文件校验接着下；上传每一轮重试都死在合并那一步，传不完；续传因为列不出分片，每一轮都整文件重传。每条先写红测试、看到它红，再修；另外在真机上用限速的 Agent 复现了修前与修后的差别（见「验证」）。

### 修复

- **下载：查远端哈希的任务固定 120 秒，算不完就不做整文件校验**。哈希要把整个文件读一遍：120 秒按 16MB/s 算只够 1.9GB（这台开发机上 PowerShell 的 `Get-FileHash` 实测 178 ~ 548MB/s，要 20GB 以上才撞得上；慢盘、被限速的云盘、网络共享上几 GB 就会）。超时之后 CLI 只在开头打一句「查询 SHA256 失败，下载完成后不做整文件校验」，接着把文件下完。现在超时 = 30 秒 + 按 16MB/s 读完整个文件的时间，不小于原来的 120 秒。
- **上传：合并任务固定 600 秒，大文件传不完**。合并要把数据过三遍（读分片、写临时文件、再读一遍算哈希），按 16MB/s 算约 3GB 就超过 600 秒；超时的错被当成可重试，每一轮重试都在合并那一步再被杀一次，传不完。现在 = 60 秒 + 三遍，不小于 600 秒。
- **上传：列分片的超时封顶 600 秒，列不出来就丢掉续传**。列分片要重读已传的每一片算哈希，修前按 64MB/s 估算、封顶 600 秒（约 36GB 封顶）；超时之后这一轮全量上传，接着合并又被杀——40GB 的文件在 50MB/s 的盘上，每一轮重试都是整文件重传加一次 600 秒的合并。现在按 16MB/s 估算、不封顶。
- **下载查不到远端哈希时，收尾不明说没校验**。开头的警告会被后面的进度输出冲走；收尾只打「✅ 分片下载完成」和本地哈希，「SHA256 一致」那一行不出现——看上去和校验过的一样，退出码也是 0。现在收尾多一行「⚠️ 没有做整文件校验」。

### 变更（升级须知）

- 这三个任务的超时变长了。远端真卡死时（盘掉线、网络共享不通），CLI 要等到新的超时才报错，可以 Ctrl+C；小文件的超时不比以前短。
- 没查到远端哈希的下载，输出多一行「⚠️ 没有做整文件校验」；退出码仍是 0（要不要给一个专门的退出码，留所有者定）。

### 核对后没改

- **16MB/s 是假设的最低读速，不是量出来的**：比它还慢的存储上，大文件仍会超时。没在真实的慢盘上测过（开发机是 NVMe；真机复现用的是 CPU 限速，见「验证」）。
- **上传那两处（列分片 / 合并）只有假 Relay 上的测试**，真机上没跑合并超时——要让合并超过 600 秒，一轮至少十分钟。
- **没校验的下载退出码仍是 0**。
- **远端合并被杀之后留下的 `<目标>.merging`** 不在 Agent 的清扫范围里（清扫只认 `.part`）：下一轮合并会把它截掉重写；用户放弃之后要手动清。
- **Relay 的任务回收阈值随任务超时走**（已派发 2 倍、已确认 3 倍，没有上限）：超时放大之后，Agent 失联时任务回到待派发也更慢，没改。
- 下载侧查不到远端哈希时，续传凭据仍只按「路径 + 大小 + 分片大小」对（与修前一致）。

### 验证

- 新增 5 个测试函数（全在 cmd/reins：252 → 257），全仓 1120 → 1125。
- 修前证据（红测试原样存档；假 Relay 记录下发的任务）：查哈希——8GB 的文件按 16MB/s 读完要 542 秒，任务超时只有 120 秒，40GB 要 2590 秒、还是 120；合并——40GB 过三遍要 7740 秒，任务超时 600 秒；列分片——400GB 要 25630 秒，任务超时 600 秒（封顶）；收尾——没查到哈希时输出停在「✅ 分片下载完成 … 本地 SHA256」，只字不提没校验。对照项在修前是绿的：200MB 的文件查哈希不少于 120 秒、查得到哈希的下载不说「没校验」——「只放宽、不收紧」和「校验过就别说没校验」这两条约束没有写错。
- 真机端到端（Windows，真实 Relay + Agent + CLI，全 loopback，`-token` 模式、关直连）。这台机器盘快、造不出慢盘，改用 CPU 限速的 Agent 复现「远端算得比预算慢」：`Get-FileHash` 读缓存里的文件是 CPU 瓶颈——不限速 2GB 用 3.74 秒（548MB/s）；把 Agent 放进按 CPU 速率限速的 Job、限到系统 CPU 的 1%，哈希 37 ~ 75MB/s（看机器空闲程度），再在同一个 Job 里放一个空转线程抢份额，压到 30 ~ 42MB/s。只在查哈希那一段限速（查大小、下载不限速），计时从限速生效算起。
  - 修前的 CLI（主线 9154fbb）下载 6GB：查哈希的任务在 121 秒被 Agent 杀掉（任务自己的计时 120.0 秒），CLI 打「查询 SHA256 失败，下载完成后不做整文件校验」后把文件下完，退出码 0，收尾没有一句「没校验」——缺陷复现。
  - 修后的 CLI，同一个文件、同样的限速：查哈希 145 秒算完（任务自己的计时 144.7 秒，比修前的 120 秒长 21%——限速是上限不是定值，这一遍的余量不大），下载完成，整文件校验通过。
  - 修后的 CLI，文件在查哈希时被独占打开：查哈希失败，下载照常完成，收尾打了「没有做整文件校验」。
  - 第一遍没复现出来，如实记下：那时限速里没有空转线程，6GB 的哈希 82 秒就算完了（没到 120 秒），修前的 CLI 没被杀；那一遍「修后的 CLI 查哈希 129 秒」是从 CLI 启动算起的，含了不限速的查大小，不作数。
  - 第十三批的 11 项端到端在修后的代码上重跑：11 项全过（240MB / 30 片：上传 6 秒、下载 9 秒，两头 sha256 一致；上传续传只重传弄坏的那一片、下载续传只下缺的那一片、校验失败不动目标文件、来路不明的分片整个重下、策略拦截 2 秒退出码 5）。
- 变异体 14 个：14 个被杀。没有存活的。写变异体时有三处没做对，都不是「被杀」：三条正则锚点经命令行写进脚本时反斜杠被折半，正则没编译过（改成用 `String.fromCharCode(92)` 现拼才对）；一条只删了 else 的开头、没删收尾的花括号，另一条的替换文本少了行尾换行，都编译不过（报的是 BUILD-FAILED）。改对之后 14 个全杀。
- 新用例连跑 20 遍，全绿。
- 门禁：Windows 全量测试 1112 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。

## [未发布] — 2026-12-24 分片传输的收尾与续传：校验通过之前不动目标文件，续传按内容认片，明确的拒绝是终态（测试 1093 → 1120）

第五轮第十三批，接 #36。对象是 CLI 分片传输（`file upload / download` 超过 50MB 时）的收尾与断点续传：上传这一侧是目标机上合并分片的脚本（PowerShell / sh）和 CLI 的续传判定，下载这一侧是 CLI 本地的合并、校验与续传判定；收尾时又带上三处分片流程的老问题（被拒绝后照旧重试、失败之后错误可能被丢、最后一次失败后白等一个退避），另修了 PR 的 CI 上撞出来的写引擎问题。每条先写红测试、看到它红，再修。远端脚本在真实 PowerShell 5.1 与真实 sh 里执行核对；整条流程在真机上跑过端到端（见「验证」）。

### 修复

- **上传：目标机上的合并先顶替目标文件、再删分片、最后才算哈希**。分片里有一片坏的时候（大小一样、内容不一样），目标位置换成了一拼接错的文件、分片也没了；CLI 这头比对哈希失败时只能报错，目标位置上原来的好文件已经没了。现在合并任务带着 CLI 本地算好的整文件 SHA256：先把分片拼到 `<目标>.merging`、算它的哈希，对不上就删掉 `.merging`、报 `MERGE_FAIL sha got=… want=…`，目标文件和分片都不动；对上了才顶替目标、清掉分片。
- **上传：哈希不符被当成「重试也没用」的结构性失败**。`MERGE_FAIL` 一律不重试——哈希不符其实值得重试：分片还在，下一轮只重传坏的那片。现在 `MERGE_FAIL sha` 可重试。
- **上传：断点续传按「名字 + 大小」认片**。上一版文件留下的同大小分片、传坏的分片都被当成已传完，合并出来一定对不上；重试的那一轮还认同一片，整文件重试几轮都是同样的失败，只能人工上目标机清分片。现在列分片的任务连每片的 SHA256 一起输出，CLI 与本地那一段比对，一致的才跳过；远端算不出哈希的片（没有 sha256 工具、文件被独占打开）不算完成，重传。
- **下载：合并直接写目标文件，先删分片、先打「✅ 分片下载完成」，然后才比哈希**。校验失败时用户看到一句失败，目标位置原有的文件已经被一个错文件顶掉，分片也没了。现在先合并到 `<目标>.merging`，对上远端哈希才改名顶替；对不上就删掉 `.merging` 和分片，目标位置原有的文件不动，「完成」只在校验通过之后打印。
- **下载：续传只按大小认片**。远端文件换了版本之后，上一版的分片大小照样对得上，会被拼进去（远端哈希查得到时报错，查不到时就是一个内容不对的文件）。现在开跑前把「哪个 Agent、哪个远端路径、文件大小、分片大小、远端哈希」记在 `<目标>.ftpart.json` 里；重跑时对不上（或者没有这份记录、记录写坏了）就把分片整个丢掉重下。文件变小之后多出来的旧分片也一并清掉。
- **分片传输被 Agent 明确拒绝之后照旧逐片重试、整文件再来两轮**（真机端到端里顺带发现的）。整文件路径上一批已经把「策略拦截 / 文件不存在」当终态，分片路径没跟上：路径被策略拒绝的一次上传发了 36 个请求、走了 3 轮，退出码是 1。现在分片路径与整文件一致——不逐片重试、不整文件重试、直连那头已经拒绝的不再回落中继问一遍，退出码照拒绝的种类（策略拦截 5、文件不存在 4）。
- **某一片失败之后，这个错误可能被丢掉，流程照样去合并**。worker 报错的写法是「先取消、再往错误通道投递」，而进度循环是被取消唤醒的，醒来只看一眼错误通道：两个动作在两台核上各走各的，等待方先醒就看到一个空通道，当成「全部分片都完成了」往下合并。真机端到端里撞上一次——路径被策略拒绝的上传最后报的是「MERGE_FAIL partsdir=… notfound」、退出码 1；同一个上传单独复现 12 遍没撞上。现在先投递错误、后取消，由一条不靠时序的测试盯着这个顺序（叫停的那一刻错误必须已经取得到）。这条不是这一批引入的：分片流程有并发 worker 以来就是这样，一片重试耗尽时报的错可能被换成一句不相干的合并失败；下载侧在查不到远端哈希的情况下，只下到一半的分片还可能被拼进去报成功。同族普查：全仓带 `default` 分支的 `select` 里从通道收值的写法共 10 处，没有第二处这个组合（其余是事件广播满了就丢、断线之后把缓冲里的发完之类，是有意为之）。
- **每片最后一次重试失败之后还白等一个退避**（默认重试 3 次是 4 秒，6 次是 30 秒）。退避是给「下一次尝试」留的，最后一次失败之后没有下一次。现在重试耗尽立即报错，上传、下载都改了。
- **写引擎：writer 退出之后再写的消息，要等到调用方自己的超时**（这一批 PR 的 CI 上撞出来的，不是这一批引入的）。连接的 ctx 一取消，写引擎（`internal/wsx`，Relay 与 Agent 共用）的 writer goroutine 就退出了；可这之后投进队列的消息没人写出、也没人回值，调用方只能等自己的 ctx 到期。Relay 在 Agent 断线后给下载 / 上传的处理函数发「取消传输」用的是 5 秒的 ctx——请求有几率在断线之后多挂 5 秒（处理函数不返回，响应就不结束）。`relay` 里一条既有测试（`TestDownloadEndsWhenTheAgentGoesAway`：断线后 4 秒内应结束）因此在 CI 上红了一次；本地 6000 次里撞上 3 次，栈显示处理函数正卡在等 writer 回值。现在 writer 退出时会关一个信号，投递和等回值都看它：立即回 `ErrWriterClosed`；回值已经在了的仍按回值算（写成功了不能报成失败，否则调用方重发就重复了）。修后同一条测试 6000 次全过。

### 变更（升级须知）

- **上传的合并任务多带一个预期哈希**，失败多一种输出：`MERGE_FAIL sha got=… want=…`（目标文件与分片都没动）。按输出判断合并结果的脚本要认这一种。
- **列分片的任务输出从「文件名|字节数」变成「文件名|字节数|SHA256」**：断点续传前目标机要重读一遍已传的分片来算哈希（比重传便宜，但大文件续传会多等一会儿），任务超时按文件大小放宽（30 秒 + 每 64MB 一秒，上限 10 分钟）。
- **下载目录里多一个文件** `<目标>.ftpart.json`（下载进行中存在，完成后与分片一起清掉）。旧版本 CLI 留下的分片没有这份记录，新 CLI 会整个重下。
- 哈希校验失败之后：下载侧分片连凭据一起清掉，下一遍整个重下；上传侧分片留在目标机上，重试的那一轮只重传对不上的。
- **分片传输被明确拒绝时立即退出**：退出码 5（策略拦截）/ 4（要下载的文件不存在），以前是重试之后的 1。按退出码判断的脚本会看到变化，与整文件路径一致了。
- 一片重试耗尽之后不再有最后一次等待，失败报得更快。

### 核对后没改

- **下载侧查不到远端哈希时不做整文件校验**（与修前一致）：这时凭据只按「路径 + 大小 + 分片大小」对，远端文件换了版本但大小没变时认不出来。给查大小的任务加输出修改时间能再挡一层，要动两种方言的脚本和解析，这一批没做。
- **直连那头不是明确拒绝的失败（探不到、票据过期、传到一半断开）照旧回落中继**，与修前一致。
- **上传合并时 `.part` 兜底照旧**：正式名不存在时用 `.part`（Agent 改名没完成的临时文件），这一片没有单独核过，靠合并后的整文件哈希兜底（现在是在顶替目标文件之前）。
- **两个 CLI 进程同时往同一个本地文件下载没有互斥**（修前也没有）：凭据与分片文件都放在目标文件旁边，各写各的。

### 验证

- 新增 27 个测试函数（cmd/reins：229 → 252；internal/wsx：5 → 9），全仓 1093 → 1120。
- 修前证据（红测试原样存档）：列分片的输出只有「名字|字节数」，只带大小的一行被认作已完成；远端合并脚本对「一片坏」的分片照样退出 0、报 `MERGE_OK`，目标文件被顶替（PowerShell 与 sh 都是）；`MERGE_FAIL sha` 被包成结构性失败、不重试，上传流程第一轮合并失败后直接报错；下载把来路不明的同大小旧片拼了进去、报「SHA256 校验失败」；下载校验失败时先打了「✅ 分片下载完成」，目标位置原有的文件已被覆盖。
- 追加三条的修前证据：路径被策略拒绝的分片上传「退出码应是 5，实际 1」「上传请求应恰好 1 次，实际 3 次」，下载被回 403 / 404 时「退出码应是 5 / 4，实际 1」；旧的报错顺序下契约测试红——「叫停其余分片的那一刻错误必须已经取得到，实际取到 []」；一片重试 3 次「实际等了 [1s 2s 4s]」。写引擎：writer 退出后再投递「实际等了 3.0005924s 得到 context deadline exceeded」；`TestDownloadEndsWhenTheAgentGoesAway` 修前本地 6000 次里 3 次在断线后 5.001 秒才结束（goroutine 栈：处理函数卡在 `writeJSON → wsx.WriteData → waitDone`）。
- 变异体 53 个：53 个被杀。没有存活的（分片传输 45 个、写引擎 8 个）。分片传输那 45 个里，收尾时追加的 15 个（终态 9、投递顺序 3、退避 3）有 5 个第一次报「存活」——是工具的问题：变异体运行器从根目录读测试名的正则文件，新的正则被写进了子目录，它们只对着两条旧测试跑；放对位置之后全杀。另有两个锚点第一次没匹配上（一个因为源文件里有一行注释少缩进一层，跑过 gofmt 就对上；一个把斜杠多转义了一层），改对之后都被杀。主体那 30 个里，三个变异体的定义头两遍写错了——两个改了 `Sprintf` 模板里占位符的个数（被 `go vet` 拦下，报的是 BUILD-FAILED，不是被杀），一个正则少写了一层缩进（根本没跑），改对之后都被杀。写引擎那 8 个里有两个（调用方 ctx 到期该回 `ctx.Err()`）第一次只被一条带随机的旧测试杀掉，补了一条对照用例（writer 没启动、队列满）之后是确定性被杀。
- 新用例连跑 5 遍，全绿。
- 顺带改稳一条既有测试：`relay` 的 `TestClientLeavingADownloadStopsTheAgentAndIsNotASuccess` 原来让假 Agent 一次发 29MB，指望写卡在回环的套接字缓冲上、传输停在半路；Windows 上内核缓冲有时把整包收下，处理函数把数据写完、记成成功（从 Relay 这头看确实传完了），用例的前提就不成立——单独循环 300 次红 3 次。改成连发不停的数据帧之后 300 次全过，每遍 0.02 秒（原来 0.8 秒）。
- 门禁：Windows 全量测试 1107 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。真机端到端（Windows，真实 Relay + Agent + CLI，全 loopback，`-token` 模式、关直连；240MB / 30 片 × 8MB）11 项全过：正常上传 8 秒、下载 10 秒，两头 sha256 一致、目录干净；上传续传——锁住最后一片的终名让它传不上去，29 片传完之后放弃，弄坏一片已传完的再重跑，只重传这两片（跳过 28/30），合并后 sha256 一致；下载续传——下到一半把 CLI 杀掉、再锁住最后一片重跑（缺 1 片、凭据在），放开后重跑只下那一片（跳过 29/30）；弄坏一片下完的 → 报「SHA256 校验失败」、目标位置原来的内容不动、分片与凭据清掉；没有凭据的旧片不被认、整个重下；路径被策略拒绝 → 2 秒、退出码 5、没有整文件重试。前三遍里有两遍不全绿，逐条定性之后才动手：第一遍是把远端路径放在了 Agent 允许的根之外（脚本的问题，但它暴露了「被拒绝后照旧重试」）；第二遍 7 步里 4 步红——3 步是脚本自己的毛病（锁文件的辅助进程留下 0 字节文件、没有凭据时 CLI 不清被锁住的分片），1 步是真问题（错误被丢、照样去合并）。脚本没有入库。

## [未发布] — 2026-12-24 传输被拒绝时带种类：文件不存在、路径被占用不再被报成「策略拦截」（测试 1083 → 1093）

第五轮第十二批，接 #35。对象是「Agent 拒绝一次传输」从 Agent 到 CLI 的整条链路：Agent 的应答、Relay 的两条传输路径、Agent 的直连握手、CLI 的退出码与回落。每条先写红测试、看到它红，再修。

### 修复

- **Agent 拒绝传输时只回一句原因，Relay 与直连握手一律回 403**。CLI 把 403 当成「策略拦截」的终态退出码（5，不回落）：文件不存在、同一个路径上还有别的传输、Agent 那头打不开文件、偏移越界，全部被报成策略拦截——脚本按退出码分流时分不清「换个路径」和「等一会儿再试」，人看提示也以为是自己没权限。现在 Agent 的应答带一个种类（`file_xfer_ready.refuse`：`policy` / `busy` / `not_found` / `io` / `invalid`），Relay 与直连握手按种类回状态码（403 / 409 / 404 / 500 / 400）。CLI 的直连握手按状态码定退出码：404 是「资源未找到」（退出码 4），其余非策略的拒绝是普通错误（退出码 1，照旧回落中继）。只有策略拦截才是 403、退出码 5。
- **旧 Agent 不带种类**：Relay 按原因里的固定说法认（「路径策略拒绝」「文件不存在」「该路径正在被另一个传输占用」「传输 ID 已在进行中」「offset …」），认不出的按 I/O 失败算。所以只换 Relay、Agent 没换，中继路径上文件不存在也不再是策略拦截；反过来 Relay 没换时中继路径照旧（旧 Relay 不看种类，一律 403）。
- **直连下载被 Agent 明确拒绝之后，CLI 还会回落中继再跑一趟**。退出码没错，多一趟请求，外加一行「回落中继路径」。上传方向一直把策略拦截当终态，下载方向漏了。现在两个方向一致：策略拦截、文件不存在是终态，直接上报。

### 变更（升级须知）

- **接口**：`POST /api/transfer/upload`、`POST /api/transfer/download` 在 Agent 拒绝时的状态码按拒绝的种类来，此前一律 403。按状态码判断的调用方要留意：文件不存在现在是 404（与「Agent 不在线」同一个状态码，响应体的 `error` 里写明是哪一种）、路径或 ID 被占用是 409、偏移越界是 400、Agent 那头打开文件失败是 500；403 只表示路径策略拒绝。上传接口此前没有 403 这一项，契约里补上了。
- **CLI 退出码**：下载一个不存在的文件，退出码从 5（策略拦截）变成 4（资源未找到）；路径被占用、偏移越界、Agent 那头打开失败从 5 变成 1。直连路径与中继路径一致。
- **协议**：`file_xfer_ready` 多一个可选字段 `refuse`（只在 `accepted=false` 时有）。旧 Agent 不带，旧 Relay 不读，照旧互通。

### 核对后没改

- **分片传输（大文件逐片传）在直连失败后一律回落中继**，不看直连那头拒绝的种类：中继路径会再问一次同一个 Agent，最后的退出码由它定。分片是多条并发、逐片重试的流程，把「终态」接进去要动重试循环；退出码已经对了，没有动。
- **中继路径上「Agent 不在线」和「文件不存在」都是 404**：CLI 都记退出码 4，提示文字里写明是哪一种。给文件不存在单开一个状态码会动「Agent 不在线」一直以来的契约，没动。
- **「路径被占用」「打开失败」「请求不对」没有专门的退出码**，都是 1：这三种要么值得原样重试（等前一个传输结束），要么改了参数 / 权限再来，归在普通错误里。

### 验证

- 新增 10 个测试函数（proto 46 → 48、agent 149 → 153、relay 403 → 404、cmd/reins 226 → 229），全仓 1083 → 1093。
- 修前证据（红测试原样存档）：Agent 各处拒绝的种类都是空串；直连握手对文件不存在 / 路径被占用 / 偏移越界 / 打开失败四种都回 403；Relay 下载与上传两条路径对非策略的拒绝（带种类的四种、旧 Agent 说法的两种）都回 403；CLI 直连握手回 404 时报的是普通错误（退出码 1）；直连下载被 403 / 404 拒绝后又调了一次中继的下载接口，stderr 里有「回落中继路径」。
- 变异体 32 个：29 个被杀。存活的 3 个逐条看过：「重置续传文件失败」「Seek 失败」两处的种类，单测触发不到（刚关掉的文件重开失败、常规文件定位失败）——`io` 这个种类由别的用例钉着；「直连握手只按原因认、不看种类」对同一版本的 Agent 等价（它的原因都带固定说法），「种类优先」这一点在 Relay 那层有用例（原因与种类对不上的两个）。
- 新用例连跑 5 遍，全绿。
- 门禁：Windows 全量测试 1080 PASS + 4 SKIP；gofmt、`go vet`、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。没有另做真机端到端。

## [未发布] — 2026-12-24 文件传输的收尾：直连下载超过 30 分钟会让 Agent 进程崩溃；中断、清扫、重连的几处缺陷（测试 1067 → 1083）

第五轮第十一批，接 #34。对象是 Agent 的直连监听（`xfer_listen`）与传输引擎的收尾路径，以及 Relay 两条传输路径上「客户端中途断开」的处理。每条先写红测试、看到它红，再修。

### 修复

- **直连下载超过 30 分钟，Agent 进程崩溃**。下载流到点时处理函数直接返回，net/http 把响应的缓冲回收进池子；流协程还在发，下一笔写的是别人正在用的缓冲。实测是空指针崩溃，发生在处理函数起的协程里，net/http 不接——整个 Agent 进程退出。大文件、慢链路上的正常下载，或者有下载权限的操作者故意慢读，都能触发。现在处理函数返回之前先让流停下、等它退出；到点了掐断连接，客户端看到的是失败。
  就算不崩，到点之后响应也是被正常收尾的：客户端拿到半截却看不出错（经代理 trailer 可能被剥）。所以 CLI 这头补了一道对账（下一条）。
- **直连下载不核长度**（CLI）：`tryDirectDownloadFile` 只看「读的时候没报错」。现在拿 begin 报的文件大小对账，少了、多了都算失败，不留正式文件。
- **客户端上传中断之后，Relay 给 Agent 的取消信令多半送不到**。取消是拿请求的 ctx 写的——连接断了它已经取消。实测 30 次里丢 13 次（`select` 两个分支都就绪时随机挑）。送不到的那几次，Agent 那头的会话一直占到空闲清扫，同一个文件马上重传被「路径被占用」拒绝。现在用单独的短 ctx 写。
- **客户端下载中途断开：Agent 把剩下的整个文件发完，Relay 还把它记成下载成功**。下载处理函数不看写错误、不发取消；只要写出过字节就记 `download_success`、日志写「下载完成」、审计记 `file_download`。现在写失败或请求取消就停、通知 Agent 取消（同样用单独的 ctx）、记 `download_fail`，审计单独记 `file_download_aborted`；传完的判定是「Agent 的 isLast 到了、而且每一笔都写出去了」。空文件的下载以前记失败，现在记成功。
- **上传中断会删掉已收到的 `.part`**。直连数据流断了走的是「取消」，Relay 转来的取消也一律删——回落中继只能从头传，「断点续传」名不副实。现在中断只放掉会话、留下 `.part`：直连路径 `handleData` 改走 `Interrupt`；Relay 的取消信令带 `keep_partial`，Agent 认它就留下已收到的部分。真要丢弃（不带这个字段）照旧删。
- **空闲会话的清扫 30 分钟才一轮**。阈值写的是 2 分钟，可它挂在孤儿分片那个 30 分钟一轮的扫描上（启动后第一轮也是 30 分钟后）：直连 begin 之后客户端崩了，它占着的上传路径要等 30 ~ 60 分钟才放。现在两个扫描各有各的节奏（空闲会话每 30 秒一轮）。
- **正在发的下载会被空闲清扫掐掉**。清扫看的是上一次进度的时刻，进度回调 500ms 才发一次；清扫节奏加快之后，慢链路上的下载更容易落在空档里。正在发的会话现在不算空闲。
- **下载失败之后会话不撤**。写失败 / 读失败的路径不删会话，留一个文件已关的死会话在表里；上一个批次起，同一个 ID 再 init 会被拒。现在失败当场撤。
- **数据到了、会话已经不在**。直连：数据一段段喂进去、引擎找不到会话什么也不说，处理函数把整个 body 读完、再等 5 分钟才回 504；`fetch` 时会话不在回的是 200 加一个空 body。现在都当场回 410。中继路径同样：最后一帧到了会话不在，Agent 现在回一句失败终态，Relay 不用干等 5 分钟再报「校验结果未知」。
- **控制通道重连会掐掉直连会话**。直连监听是进程级的，会话表却是共用的：`CloseAll` 把它们一起关了，局域网里正在传的那一条跟着失败，占着的路径也一起被清空。现在 `CloseAll` 只关中继会话。
- **探活 / 握手的请求体没有读时限**。`ReadHeaderTimeout` 只管请求头；头之后一个字节一个字节地拖着不发，连接就一直占着——这一步还没有票据，谁都能占。现在限时 15 秒读完。

### 变更（升级须知）

- 协议：`file_xfer_cancel` 多一个可选字段 `keep_partial`。旧 Agent 不认它、照旧删 `.part`；旧 Relay 不带它。
- 指标：没传完的下载记 `download_fail`（以前只要写出过字节就记 `download_success`）；上传中断记 `upload_fail`（以前不记）。审计多两种事件：`file_upload_aborted`、`file_download_aborted`。
- 直连：会话不在时 `/xfer/data`、`/xfer/fetch` 回 410；`/xfer/probe` 的请求体解析失败回 400（以前当 401）。
- 空闲会话的清扫从「30 分钟一轮」改成「30 秒一轮」，阈值仍是 2 分钟：begin 之后 2 分多钟不发数据的会话会被清掉。
- 上传中断之后 Agent 上会留下 `.part`（等续传）。workspace 顶层的 2 小时后由孤儿分片扫描清掉；子目录里的扫描本来就到不了（见下）。

### 核对后没改

- **孤儿分片扫描只扫 workspace 顶层**（`os.ReadDir`，不递归）：子目录里的孤儿分片和中断留下的 `.part` 会一直在。扩到子目录等于扩大自动删除的范围（用户自己的 `*.part` 文件也在内），留给所有者定。
- **拿错 data_token 会把对的那个作废**：要先知道 transferID，而它只经 TLS 交给持票据的一方，知道的人手里也有 token。不改。
- **票据过没过期看的是 Relay 的时钟**：Agent 的钟慢 60 秒以上，票据就不会过期（仍是一次性）。协议不动，记下。
- **下载的「传完」只能判到「数据交给了内核缓冲」**：客户端在处理函数返回之后才断开，Relay 看不到。CLI 那头的长度对账兜住这一段。

### 验证

- 新增 16 个测试函数（agent 137 → 149、relay 400 → 403、cmd/reins 225 → 226），全仓 1067 → 1083。
- 修前证据（红测试原样存档）：直连下载超时那一遍是测试进程崩溃（`bufio.(*Writer).Write` 空指针，栈在 `handleFetch` 起的流协程里）；其余各条按断言变红——失败后会话还在表里 / 悬空会话 2 秒内没被清扫 / 正在发的下载被清扫掉 / 会话不在时 504 用了 3 秒 / 中断后 `.part` 没了 / `CloseAll` 之后直连会话没了 / 慢请求体 3 秒没动静；Relay 侧：取消信令不带 `keep_partial`（另有两遍根本没送到）/ 下载被客户端掐断后没有取消、`downloads_total=1 failures=0`；CLI：少了 600 字节照样成功并 rename。
- 变异体 21 个：18 个被杀。存活的 3 个都是「另有保险兜住的那一层」：到点之后只去掉掐断连接——写时限已经设成过去，客户端照样看到失败（和写时限一起去掉的双变异体被杀）；只去掉「先让流停下、等它退出」——掐断连接让卡着的写失败，`writeChunk` 里的 ctx 检查和 recover 各自都拦得住（三层一起去掉就是修前的崩溃）；下载只去掉「写失败就停」——请求取消那一头也判得出没传完（窄竞态下才有差别）。
- 新用例连跑 3 遍，全绿。
- 门禁：Windows 全量测试 1070 PASS + 4 SKIP；gofmt、`go vet`、6 个平台交叉编译、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。没有另做真机端到端。

## [未发布] — 2026-12-24 文件传输会话：重复的 transferID 顶掉旧会话；对负载敏感的断言在负载下核了一遍（测试 1064 → 1067）

第五轮第十批，接 #33。两件事：子代理清单里最后一条 Agent 侧的候选（文件传输会话的 `HandleInit` 对同一个 transferID 无条件覆盖），以及清单里点名的十几条「对负载敏感」的测试断言。

### 修复

- **文件传输会话收到重复的 transferID 会把旧会话顶掉**。`HandleInit` 无条件写会话表：旧会话的文件句柄没人关（等 GC 回收），它占着的路径要到重连才清（旧会话收尾时放的是新会话登记的路径——之后往这个路径的上传一直被「路径被占用」拒绝），正在跑的下载流还在往旧会话里写进度。现在同一个 ID 的会话还在就拒绝（ready 里带「传输 ID 已在进行中」）；ID 的查与占在同一段锁里，并发的两个 init 建不出两个会话；被拒的 init 与「已满快路径」不留占位。Relay 那头重复的 ID 本来就回 409、直连票据是一次性的，所以这里的重复只可能是重放或缺陷——没有会伤到的重试路径。

### 核对后没改

- **对负载敏感的测试断言**（子代理点了 10 条：睡 200~300ms 后断言「恰好一次 / 从没来过」、心跳 5ms / 清理阈值 20ms、幂等缓存 TTL 50ms、6 秒窗口里的重试次数、黑洞地址探测 3 秒内失败、日志跟读 8 秒上限……）。在 CPU 不够用的条件下反复跑：`GOMAXPROCS=1` 与 `=2`（协程抢同一两个 P）各跑 15 ~ 200 遍，合计约 1000 遍，没有一条红。没复现的不改。
- 只改了两处「睡固定时间再断言没发生」：`TestBacklogResultsDoNotGrabFreshSubmissions` 里结果一到就睡 300ms 再断言「没替提交者把 fresh 投出去」——机器一慢，结果还没处理完就到了断言，投了也看不出来（这一类问题是空过，不是假红，负载下跑不出来）。改成先等结果处理完（状态 → 完成、在途 → 0），再留 100ms 送达时间。改前改后对着同一个变异体（结果一到就补投、而且不要凭据）都是红的；`GOMAXPROCS=1` 下连跑 30 遍全绿。
- 另外三处同类写法核对后保留：取消与结果抢跑那条本来就先等到状态变成 cancelled 再睡；「恰好一次」与「探测只补投一个」两条，补投的协程在断言前已经全部返回，睡眠只管送达。
- 「一条会话同时只能有一条下载流」没加：流只在这条会话 init 成功之后起，重复的 init 已经被拒，没有第二条路径能对同一个会话起第二条流。

### 变更（升级须知）

- 行为变化：同一个 transferID 的第二个 `file_xfer_init`（旧会话还在时）被拒绝，ready 的 `reason` 是「传输 ID 已在进行中」。旧会话结束（传完 / 取消 / 空闲清理）之后这个 ID 可以再用。

### 验证

- 新增 3 个测试函数（agent 134 → 137），全仓 1064 → 1067。
- 修前证据：下载方向同一个 ID 再 init 被接受、旧会话被顶掉；上传方向同一个 ID 换路径再 init 被接受。另两条钉住边界：旧会话结束后它占着的路径放掉、ID 能再用；被拒的 init 不把 ID 一直占着。
- 负载核对（不入库）：`tools` 外的一次性脚本 `D:/Temp/reins-r3/tools/stress.js`，relay 8 条 × 30 遍 × 三档（不设 / 1 / 2）、agent 的幂等缓存 × 200 遍 × 两档、executors 的慢链路 × 60 遍、CLI 两条 × 15 遍——全部 PASS。
- 新用例连跑 3 遍，全绿。
- 门禁：Windows 全量测试 1054 PASS + 4 SKIP；gofmt、`go vet`、6 个平台交叉编译、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。没有另做真机端到端。

## [未发布] — 2026-12-24 自更新与看门狗：update 权限可把 Agent 凭证引到别的主机、两条下载路径互踩、查不到状态也回滚、回滚与落位失败不还原、一条空过的断言（测试 1044 → 1064）

第五轮第九批，接 #32。对象是上一批清单里剩下的：自更新（下载地址、下载本身、落位与回滚）、主 Agent 的看门狗、健康自检的回滚，以及子代理点名的几条对墙钟敏感的测试断言。每条先取红再修；其中第一条是安全问题，**v4.8.0 ~ v5.0.0 都有**。

### 修复

- **持有 update 权限的操作员可以把 Agent 的凭证引到自己的服务器**（安全问题）。链路两头都有份：Relay 拼 download 模式的下载地址时，没配 `-external-url` 就取操作员请求里的 `Host` / `X-Forwarded-Host` / `X-Forwarded-Proto`；Agent 拿到任务里的 `download_url` 就带着 `Authorization: Bearer <自己的 token>` 去取。操作员发一个改了 Host 的请求，Agent 就把 token 送到那个主机——有了它能冒充这台 Agent。两头都修了：Relay 没配 `-external-url` 时按 **这个 Agent 自己连进来用的地址** 拼，操作员请求里的头一个字都不取，拼不出可信的地址就降级内联；Agent 的 download 模式永远从 `relay_url` 指的那个 Relay 取包（任务里的地址与它同源才原样用，否则按 `relay_url` 重拼，校验用的 sha256 不变），凭证只发给同源的地址。先升哪一头都能挡住（新 Relay 不再下发被改过的地址，新 Agent 不认别的主机）。
- **自动更新与推送式更新会同时往同一个暂存文件里写**。`reins-agent.exe.auto` 只有一个，推送式更新下载时占着 `updateMu`，自动更新的那一段下载却在锁外：两边各写各的，轻则摘要校验失败（这次更新白做），重则校验完之后文件又被另一个截断。现在自动更新的下载与应用整段占锁。
- **看门狗查不到从服务的状态时也救援、也回滚**。`sc.exe query` 失败一律算「没在运行」：服务名对不上（从装成了别的服务名）、SCM 没应答、`sc.exe` 起不来，都每 30 秒 `sc start` 一次，第 3 轮起停服务、把现役的二进制换成上一版（`.bak`）——从 Agent 好好的就被换成旧版，自动更新再升回去，来回折腾。现在查不到就什么都不做、不计连续失败，状态变成「查不到」时记一次日志。
- **回滚换不进去时现役的二进制不还回去**（看门狗）。`.bak → exe` 被拒（安全软件拦「未签名文件顶替服务 exe」是实拍过的事）就直接返回失败，可前一步已经把 exe 挪成 `.bad` 了——从服务的正位上连二进制都没有，服务再也起不来。现在先改回去、改不回去按字节拷回去；两样都不行时日志里明说要人工处理。
- **健康回滚、新二进制落位失败时的还原只试一次、不看结果**。`RollbackUpdate` 把 `.bad` 改回去的那次 rename 结果没人看；`execUpdate` 落位失败时同样，而任务结果里照样写「已回滚旧版本原位」。现在都走同一个还原（改名，不行就拷贝），任务结果照实说是回去了还是没回去。
- **`slave-state.json` 里的计数从来不对**。救援次数每次从 0 写起（所以永远是 1），回滚次数永远是 0，从服务恢复运行时连最近一次救援的记录都被冲掉。现在累加，恢复运行只更新状态。
- **自更新的 `.bak` 走原子写**。以前 `os.WriteFile` 直接写：写一半失败或断电会留下一个截断的 `.bak`，而它是会被换到正位上去的。顺带 `atomicWriteFile` 改名前先把数据刷到磁盘（只改名不刷，断电后文件可能大小对、内容是空的）——配置文件、证书同样受益。
- **下载有大小上限**（512 MB；以前对端给多少写多少）。

### 变更（升级须知）

- **安全问题，建议尽快升级**：v4.8.0 ~ v5.0.0 的 Relay 与 Agent 都含「下载地址可被操作员改写、Agent 带凭证去取」。两头都升级最好；只升一头也能挡住这条链。
- 行为变化：没配 `-external-url` 时，download 模式 update 任务的地址按 Agent 自己连进来的地址拼（以前按操作员请求的 Host）；Agent 侧也只认 `relay_url`。操作员和 Agent 经不同域名 / 端口访问 Relay 的部署，Agent 现在去自己连的那个地址取包。
- 行为变化：拼不出 Agent 连得上的地址（没配 `-external-url`，且这条连接的 Host 不像主机名 / IP）→ 降级内联。
- 行为变化：看门狗查不到从服务状态时不再 `sc start`、不再回滚。
- 行为变化：更新包超过 512 MB 被拒。
- 测试：四条断言改得不再怕墙钟回拨；一条从建立起就空过的断言（审计查询「新的在前」的第一条——外层条件永远不成立，排序反了此前只有分页那一段的断言拦着）现在真的会查，并把整页的顺序钉住。

### 发现但没动（留所有者）

- **`sha256` 为空时跳过校验**：Relay 一直带着仓库里的摘要，空摘要只会在仓库的摘要文件缺失时出现；要不要一律拒绝，看你对仓库损坏时的取舍。
- **文件传输会话收到重复的 transferID 会顶掉旧会话**（旧句柄等 GC 回收、路径不同时旧路径的占用要到重连才清）。只在 Relay 重复发同一个 ID 时发生；改法有两种（拒绝新的 / 先收掉旧的），哪种会伤到「丢了 ready 之后重试」没有验过，没动。
- **健康自检的 60 秒写死**：更新后 60 秒内注册不上 Relay（比如网络还没起来）会回滚一次再重启；自动更新开着的话之后会再升一次。
- `agent/rescue.go` 的 `rescueSlaveViaRelay` 全仓没有调用方（没接完的「重度救援」）。
- 子代理清单里其余对负载敏感的断言（睡 200~300 ms 后断言「从没来过」之类十几条）这一批没核。
- 其余各项见前几节，不变。

### 验证

- 新增 20 个测试函数（agent 117 → 134、relay 397 → 400），全仓 1044 → 1064。
- 修前证据（都在改之前取的红）：Relay 侧——带伪造 Host 的操作员请求，下发的 `download_url` 是 `https://attacker.example/api/updates/download?version=v4.7.1`；Agent 侧——同一份任务，别的主机收到了 `Authorization: Bearer secret-agent-token`；推送式更新下载到一半，自动更新那一轮把暂存文件截断重写，推送式更新报「SHA256 计算失败 / 校验失败」；状态查不到时连跑 5 轮，`sc start` 6 次、`sc stop` 1 次、现役二进制被换成上一版；回滚换不进去后正位上的二进制没了（看门狗 / 健康回滚 / 落位失败三处）。
- 变异体：22 处一次性变异体全部被杀（其中 1 处靠空指针 panic 被杀）。首轮之后改了三样——1 处存活：「不按实际字节数拦」,用例只断言了「报错、不留文件」,补上「读够上限就停、对方没能把 256MB 倒完」之后杀;3 处是坏掉的变异体(编译不过),重写后杀;1 处锚点撞了三处,换锚点后杀。另把审计排序反过来拿 HEAD 上的旧测试跑:整条用例是红的(分页那段还有一条断言拦着),空过的只是第一条。
- `.bak` 原子写与 `atomicWriteFile` 落盘没有行为上的红用例：断电、写到一半失败做不出确定性复现；用例只钉住「写完不留临时文件、写不了临时文件时旧的备份原样、读得回来」。
- 时钟那三条没有红用例：要让墙钟回拨才会红；改法是把断言对回拨不敏感。
- 新用例连跑 3 遍，全绿。
- 门禁：Windows 全量测试 1051 PASS + 4 SKIP；gofmt、`go vet`、6 个平台交叉编译、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准。没有另做真机端到端：看门狗与回滚的改动用假的 `sc.exe` 接口与临时目录里的假二进制验，没有真的装成服务跑过。

## [未发布] — 2026-12-24 Agent 配置与服务控制：时长写法、服务模式不校验配置、服务管理命令管错服务、注册的四处缺陷、结果队列的「10 次放弃」是死代码（测试 1033 → 1044）

第五轮第八批，接 #30、#31。对象是 Agent 此前没有深审过的几面：配置加载、服务模式入口、服务管理命令、mTLS 注册与续签、结果队列、故障切换时的状态。起因是两个只读子代理交上来的候选清单（未经核对）；这一批逐条对着代码核实、先取红再修。清单里剩下的（自更新、看门狗、文件传输会话、对时钟敏感的断言）留到下一批。

### 修复

- **配置里的时长写法**。`heartbeat` / `auto_update` 现在认 `"30s"` / `"1h"` 这样的串。`Config` 的注释一直推荐这种写法，可 `time.Duration` 只读整数——照着注释写 `"1h"` 的 Agent 读配置就失败，服务模式下是崩溃循环。整数（纳秒）照旧；存回文件仍是整数（回滚到旧版本也读得懂）；写错的串点名是哪个字段。
- **服务模式不校验配置**。`install` / `run` 配错了会拒绝启动，服务模式（被 SCM 调起）却什么都不查：配置里写 `heartbeat: 15` 的人以为是 15 秒，实际是 15 纳秒——心跳每秒发上万条；`auto_update: 30` 同理，轮询会把 Relay 的 `/api/updates/latest` 打满。现在服务模式把这两项收回安全范围（心跳不到 5 秒按 15 秒、自动更新不到 1 分钟关掉），并在日志里大声说改了什么。别的值不动。
- **服务管理命令管不到按角色装的服务**。`uninstall` / `stop` / `status` / `start` 写死了 `reins-agent`，而按 `-role slave` 装的服务叫 `reins-slave`。现在从配置文件里读；配置文件读不懂就按默认名字操作并告警。
- **注册时 `relay_url` 非法会 panic**。`relay_url` 里有空格这类字符时 `http.NewRequestWithContext` 的返回值被丢掉，接着用 nil 的请求——直接 panic（服务模式下进程崩溃、被 SCM 拉起、再崩）。现在报错。
- **注册与续签没有自己的超时**。调用方给的 ctx 可能没有截止时间（服务模式的 ctx 只在停止时取消）：对端收下连接却不回，Agent 会永远停在「服务在跑、就是不上线」。现在两次请求都带 30 秒超时。
- **Relay 交回的 CA 解析不出证书也报成功**。`AppendCertsFromPEM` 的返回值被丢掉：报了成功，之后连 Relay 因为「签发机构未知」一直失败，而且不会再去注册。现在报错；交回的证书、私钥、CA 先确认都可用再落盘，注册与续签都这样（续签写到一半失败，磁盘上就是配不上的一套，下次启动只能重新注册，而注册令牌多半已经用掉）。
- **服务模式下注册失败不重试**。此前只记一条日志就带着「没有证书」去连——断电后 Agent 比 Relay 先起来，就会永远离线，直到有人重启服务。现在连不上的那一类失败按退避重试（5 秒起、封顶 1 分钟），拿到证书才往下连；Relay 明确拒绝的（4xx、503）重试也不会变，立刻返回、按老办法处理（Relay 没开 mTLS 时带着 token 照样连得上）。
- **结果队列的「失败 10 次放弃」从来没生效过**。失败次数加在队首的副本上，队列里存的那份一直是 0：一条发不出去的结果（单条太大、慢链路上 10 秒发不完）会把后面全部堵死。现在失败次数记在队列里存的那一份上，每条结果各算各的，到 10 次丢掉队首。
- **故障切换改写了配置里的 `relay_url`；TunnelReady 的回调是个裸的全局变量**。前者：`Run` 直接写 `a.cfg.RelayURL`，同一时刻数据面连接拨号、自动更新轮询在读（数据竞态），配置也变成了一次故障切换的结果——现在「当前连的是哪个」记在 Agent 自己的字段里（读写过锁），配置不再变。后者：每次（重）连接换掉回调，任务协程可能在同时读——PR 的 CI 在修前的代码上报 `DATA RACE`（`tunnel.go:190`）；现在读写都过锁，连接收尾时换回原来的回调。
- 顺带：`saveConfig` 改成先写临时文件再改名（写到一半断电，`config.json` 不会是半截的）。

### 变更（升级须知）

- **行为变化**：结果队列里同一条结果连续 10 次发送失败后会被丢掉（此前是永久堵住后面的全部结果）。被丢的结果靠 Relay 超时后重投兜底。
- **行为变化**：`uninstall` / `stop` / `status` / `start` 操作的服务名跟着配置文件走（此前恒为 `reins-agent`）。按默认名字装的、或配置里没写角色的，不受影响。
- **行为变化**：服务模式下 `heartbeat` 不到 5 秒、`auto_update` 不到 1 分钟的值会被修正，日志里有「配置已修正」。
- 服务模式下注册连不上时会一直重试注册，不再带着空证书去连。
- 配置文件里的 `"heartbeat": "15s"`、`"auto_update": "1h"` 现在是合法写法。
- 删了 5 条只测了测试辅助方法、名不副实的用例（两条「验证 flush 失败时放回队列」却根本没调 flush；三条只测了 `drain` / `peek` / `requeue`）；`drain` 挪进了测试文件，`peek` / `requeue` 删掉。

### 发现但没动（留所有者）

- **服务模式遇到无效配置是「修正并告警」而不是拒绝启动**：无人值守的 Agent，因为一处笔误就失联，比带着安全值运行更糟。这是取舍——角色写错（如 `"Master"`）、master 没配 `slave_exe_dir` 这些只告警、不改。
- **结果队列按条数封顶（1000 条），没有按字节封顶**：大结果（截图）多的时候，1000 条可能占很多内存。
- 注册只对主 Relay 做；备用 Relay 列表不参与注册。前台模式（`reins-agent run`）注册失败仍然是一次就退出（有人在看着）。
- 子代理清单里其余候选没有核：自更新（`download_url` 指向别的主机时也带着 Agent 的 token、下载没有大小上限、`.bak` 回滚不校验）、看门狗（查询失败也回滚）、文件传输会话 `HandleInit` 覆盖、对时钟敏感的测试断言。下一批逐条核。
- 其余各项见前几节，不变。

### 验证

- 新增 16 个测试函数（agent 包 106 → 117），删 5 条；全仓 1033 → 1044。
- 修前证据：7 条红（时长写法 / 服务模式的危险值 / 服务管理命令管错服务 / 注册没有超时 / CA 解析不出证书 / 注册失败只试 1 次 ×2）+ 注册 URL 非法时 panic（`enroll.go:132` 空指针，整个测试进程崩）+ 结果队列 2 条红（「连着 10 次发不出去之后队列是 [stuck,next,last]」）+ 故障切换改写配置 1 条红（「配置里的 relay_url 被改成了备用地址」）。竞态那一条是拿 CI 的竞态检测器取的红：带着还没修的用例先开草稿 PR，第一次 CI 报 `WARNING: DATA RACE`（`tunnel.go:190` 读、回调被换掉那一行写），修后同一条 CI 变绿。
- 修完之后才补的 4 条（Relay 拒绝不重试 / 续签 / 注册失败不落盘 / 超时的接线）用 5 个一次性变异体反证：不看 CA 解析结果、503 也重试、Relay 拒绝了也重试、请求不带超时、地址非法时不报错——全部被杀。
- `saveConfig` 改原子写没有红用例：「写到一半断电」本机做不出确定性复现，用例只钉住写完不留临时文件、读得回来。
- 新用例连跑 3 遍，全绿。
- 门禁：Windows 全量测试 1031 PASS + 4 SKIP；gofmt、`go vet`、6 个平台交叉编译、golangci-lint（在 Windows 上对着 LF 副本跑）。Linux 原生测试与竞态检测没在本地跑（WSL 仍卡着），以 PR 的 CI 为准——这一批的 CI 跑了两遍：修前红（取竞态的证据）、修后绿。没有另做真机端到端：服务模式的改动用假的 SCM 接口与假的 Relay 验，没有真的装成服务跑。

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
## [未发布] — 2026-11-30 reins-mcp 的 MCPB 安装包（Claude Desktop 一键安装；进官方 MCP Registry / Smithery 的入口）

### 新增

- **`.mcpb` 安装包**：`scripts/build-mcpb.sh` 把 `reins-mcp` 打成 MCPB（MCP Bundle：`manifest.json` + 预编译二进制的 zip）。支持它的桌面客户端（如 Claude Desktop）双击即可安装，安装时填 Relay 地址和凭据，不用手改配置。发版流水线在 goreleaser 之前运行它，产物经 `release.extra_files` 随 Release 上传：`reins-mcp-<版本>-x64.mcpb`、`reins-mcp-<版本>-arm64.mcpb`、`reins-mcp-<版本>.sha256`、`reins-mcp-<版本>.server.json`。MCPB 的 `platform_overrides` 只区分操作系统，所以按架构拆成两个包，每个包含 win32 / linux / darwin 三份二进制。清单模板在 `scripts/mcpb/manifest.template.json`。
- **为什么做**：官方 MCP Registry 的包来源只有 npm / PyPI / NuGet / crates / OCI / MCPB 六种，没有 Go 模块；Smithery 现在也只接受远程 URL 或 MCPB。Go 版 `reins-mcp` 要进这两家，MCPB 是共同的前置。
- **`server.json`**：官方 Registry 的登记文件，随 Release 一起产出（每个架构的包一条，`fileSha256` 已填）。发布步骤写在 `docs/mcp.md` 文末——维护者本人登录后两条命令。

### 门禁

- CI `build-test` 增加「MCPB bundle smoke」：用发版同一条脚本打一个 x64 包，解包后拿 `e2e/mcp-image/introspect.jsonl` 跑包里的 linux 二进制，再把生成的 `server.json` 交给官方校验器（`go run github.com/modelcontextprotocol/registry/cmd/publisher@latest validate`，不需要登录）。打包坏了或对方规范变了，在 PR 上就红。
- 发版流水线上传前同样校验 `server.json`，不合规就停。打包工具固定为 `@anthropic-ai/mcpb@2.1.2`，不用 `latest`。

### 验证

- 本地（Windows）跑全量构建：两个架构的包各含三份二进制与清单（版本号、架构路径已替换，无残留占位符）；x64 包里的 Windows 二进制跑 introspection 通过，Linux 二进制在 WSL 里跑通过（均为 `reins-mcp@5.0.0`，14 个工具）；`server.json` 官方校验通过；`sha256` 文件与登记文件里的哈希逐条对得上。
- 未验证：macOS 与 arm64 的二进制只确认能编译进包，没有运行环境；`release.extra_files` 的上传只能在下一个真实 tag 上验证（本机不能演练 `goreleaser release --clean`——它会清空 `dist/`）；脚本的 `--smoke` 整条路径由 CI 的 ubuntu 跑，本机的 WSL 里 Go 版本太旧编不了。
- 现有的 v5.0.0 Release **没有** `.mcpb`，所以 README 与接入指南的措辞是「带这个附件的 Release」。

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
