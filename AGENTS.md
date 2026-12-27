# reins · AGENTS.md

## 项目内容(What)

Go 实现的**企业级零信任远程访问平台**(v5.0.0)——通过反向 WebSocket 中继,让 CLI / Web 控制台远程驱动 Agent 执行全维度运维操作。对标 Teleport / Tailscale。

### 三组件架构

```
CLI (38 命令)  ──HTTP/SSE──►  Relay 中继服务器  ◄──反向WS长连接──  Agent (Windows 服务)
Web UI (内嵌)                  (40 API 端点)                        ├ powershell   PowerShell -EncodedCommand
SDK (Go client)                ├ bbolt 持久化                        ├ script       脚本执行(BOM)
                               ├ Prometheus /metrics + pprof          ├ file         文件传输(SHA256)
                               ├ mTLS + CA + CRL                      ├ screenshot   PrintWindow 截图
                               ├ RBAC 多租户(admin/op/viewer)         ├ browse       chromedp 浏览器自动化
                               ├ 审计 hash chain + SIEM 导出           ├ guiclick     视觉模型+SendInput
                               ├ Secret 管理(引用式,TTL+一次性)        ├ update       自更新(rename+copy+SCM重启)
                               ├ 脚本库(远端脚本存储+复用)             ├ power        电源操作(shutdown/restart)
                               └ 智能调度(负载均衡选最优 Agent)       └ monitor      流式系统监测(glances TUI)
```

### 核心 CLI 能力(38 命令,8 大分区)

| 分区 | 命令 | 说明 |
|------|------|------|
| 诊断 | status / sysinfo / net ping·dns·trace·ports·check / logs tail·read·search | 远端网络诊断 + 日志聚合 |
| 执行 | task run·batch·list·result·cancel / exec -a/--tag / shell open | 命令执行 + 多 Agent 并行 + 交互式终端 |
| 传输 | file upload·download / sync push·pull / tunnel -L | 文件传输(内网直连优先+中继回落) + 目录同步 + 端口转发 |
| 部署 | deploy run·validate / update upload·push·rollback | 多步编排 + Agent 自更新 |
| 配置 | config get·set·backup·diff / find name·grep·stat·du | 配置管理 + 文件搜索 |
| 监控 | monitor top·cpu·disk·net·gpu / snapshot take·diff | 全维度资源监控 + 系统快照 |
| 管理 | agent list·revoke·enroll / service list·start·stop / proc list·kill / power shutdown·restart | 服务/进程/电源管理 |
| 守护 | watch add·list·remove·check / cron list·add·delete | 进程守护(自动重启) + 定时任务 |

### 做 / 不做

**做**:远程任务执行、穿透 NAT、文件传输、端口转发、部署编排、自更新、系统监控、服务/进程/电源管理、审计防篡改、RBAC 多租户、Secret 管理、Session 录屏、SDK。

**不做(明确假设)**:
- 单 Relay 为默认,也是目前唯一的形态(水平扩展需 Redis 共享状态:TaskStore interface 已预留,Redis 后端与事件联邦没有实现)
- Agent 默认 Windows(Linux 预留,部分执行器跨平台)
- 命令策略默认黑名单 best-effort(可绕过);可选 allow-only 白名单(Relay -policy-allow / Agent policy_allow,交集语义黑名单兜底)
- 传输 Complete 终态帧 at-least-once(resultQueue 补发);progress/终端输出 best-effort(录屏兜底)

## 目标(Goal)

- **G1**:Agent 注册为 Windows 服务,开机自启、崩溃自恢复(OnFailure=restart),经反向 WS 上线到 Relay。
- **G2**:CLI/Web 下发任务 → Relay 路由 → Agent 执行 → 结果实时回流(SSE/轮询)。
- **G3**:9 类任务执行器 + 51 CLI 命令 + 42 API 端点,覆盖诊断/执行/传输/部署/配置/监控/管理/守护/安全。
- **G4**:水平扩展——只有 TaskStore interface 与 Agent 的备用 Relay 列表;Redis 后端与事件联邦的草稿在 v4.2(2026-07-31)删掉了,没有实现。
- **G5**(v4.3.3):批量任务分发(一对多/聚合/重试/进度跟踪)+ 多租户组织/角色策略/配额 + 审计 SIEM 导出。
- **G6**(v4.5.0→v4.6.0):批量任务编排 DAG——`internal/dagflow` 调度核心(依赖建模+并发上限+失败级联跳过+ContinueOnError 软依赖,纯逻辑零依赖、确定性可测);v4.6.0 接入 relay 编排端点(POST /api/dag 提交/GET 列表与逐节点状态快照,策略逐节点校验+审计+TTL 注册表)与 CLI(`reins dag apply/list/status`),节点执行体复用既有任务投递链路(store 持久化+WS dispatch+终态轮询)。
- **成功标准**:231 Go 文件 / 42K 行 / 496 测试 + 22 基准 / 端到端全路径验证通过(rounds 1-10 + 2026-09-03 rules 门禁冒烟 + 2026-09-14 webhook/tls_watcher/智能调度负载收口)。

## 架构假设(4 项显式假设)

1. **单 Relay 默认**:多 Relay 需 Redis 共享状态(Store 有接口;Registry / EventBus 还是进程内的)。
2. **Agent 主动外连**:Relay 不主动连 Agent,Agent 反向 WS。端口转发隧道复用此连接。
3. **PowerShell 为 Windows 核心执行器**:-EncodedCommand(UTF16LE),命令策略黑名单 + Agent 侧二次校验。
4. **bbolt 单文件为默认持久化**:Redis 后端没有实现(TaskStore interface 是留口)。

## 项目结构(v5.0.0)

```
reins/
├── relay/              # 中继服务器(59 文件)
│   ├── server.go       # Relay 主体 + serveAgent + xferSession + EventBus
│   ├── router.go       # REST 路由(42 端点)
│   ├── store.go        # bbolt TaskStore + TaskStore interface + CAS/ReapToPending
│   ├── memstore.go     # 内存版 TaskStore(mock/测试/轻量部署)
│   ├── batchdispatch.go # 批量任务分发(一对多/聚合/重试/进度跟踪)[round 8]
│   ├── tenant.go       # 多租户组织/角色策略/配额/隔离过滤 [round 7]
│   ├── reaper.go       # 超时任务回收
│   ├── ca.go           # 内置 CA + CRL + enrollment
│   ├── policy.go       # 命令策略(黑名单)
│   ├── audit.go        # hash chain 审计 + 异步写入
│   ├── audit_siem.go   # SIEM 导出(CEF/Syslog/JSON)
│   ├── rbac.go         # RBAC 多租户(tenant:role:secret)
│   ├── power.go        # 电源操作端点(标签白名单)
│   ├── secrets.go      # Secret 管理(TTL+一次性)
│   ├── update_repo.go  # Agent 版本仓库(自更新)
│   ├── scheduler.go    # cron 定时任务
│   ├── scheduler_smart.go # 智能调度(负载均衡)
│   ├── scriptlib.go    # 脚本库(远端脚本存储)
│   ├── tunnel.go       # 隧道透传(端口转发)
│   ├── logging.go      # slog 结构化日志
│   ├── metrics.go      # Prometheus /metrics + pprof
│   ├── tls_watcher.go  # TLS 证书过期检测
│   └── *.go            # config/web/main/registry
├── agent/              # Windows Agent(18 文件)
│   ├── connection.go   # 主循环 + recvLoop + WS 连接管理
│   ├── filetransfer.go # 大文件传输引擎(SHA256+续传)
│   ├── session.go      # 交互式 shell 会话(PTY)
│   ├── recording.go    # Session 录屏(asciinema v2)
│   ├── tunnel.go       # 隧道管理(端口转发)
│   ├── updater.go      # 自更新(rename+copy+重启)
│   ├── health.go       # 健康自检+自动回滚
│   ├── enroll.go       # mTLS 证书申请
│   ├── service.go      # kardianos 服务管理
│   ├── config.go       # 配置(Validate)
│   └── ...
├── cmd/reins/         # CLI 客户端(18 文件)
│   ├── main.go         # 路由 + task/file/shell + printUsage
│   ├── commands.go     # status/cron/agent revoke/enroll/task batch
│   ├── deploy.go       # deploy playbook 引擎
│   ├── deploy_init.go  # deploy init 模板生成器(basic/zip-node 会话验证模式) [v4.4.0]
│   ├── rules.go        # rules read 命令 + rules_ack 解析/缓存/本地 .reins 加载 [v4.4.0]
│   ├── tunnel.go       # CLI 隧道(-L 端口转发)
│   ├── update.go       # CLI update(upload/list/push/rollback)
│   ├── ops.go          # sysinfo/service/proc/power/monitor(TUI)
│   ├── net.go          # 网络诊断(ping/dns/trace/ports/check)
│   ├── logs.go         # 日志聚合(tail/read/list/search)
│   ├── sync.go         # 目录同步(push/pull)
│   ├── find.go         # 文件查找(name/grep/stat/du)
│   ├── configmgmt.go   # 配置管理(get/set/backup/diff)
│   ├── snapshot.go     # 系统快照(take/list/diff)
│   ├── exec.go         # 批量并行执行(多 Agent + 结果汇总)
│   ├── watch.go        # 进程守护(自动重启)
│   ├── completion.go   # Shell 补全(bash/zsh/pwsh/fish)
│   ├── exit.go         # 退出码体系(0-5)
│   ├── dag.go          # dag apply/list/status CLI(DAG 编排提交与跟踪) [v4.6.0]
│   └── io.go           # HTTP client/slog/CLIXML 过滤
├── client/             # Go SDK(第三方可 import)
├── proto/              # 协议层(Envelope + 30 消息 + 二进制帧 + tunnel)
├── executors/          # 执行器(powershell/script/file/screenshot/browse/guiclick/power/monitor)
│   └── rulesgate.go    # 项目规则门禁:.reins/rules.md 发现+指纹+Dispatch 校验 [v4.4.0]
├── internal/dagflow/   # DAG 编排调度核心(依赖图+并发上限+失败级联,纯逻辑零依赖) [v4.5.0]
├── console/            # Web 控制台(反向代理 + 内嵌前端)
├── deploy/             # 部署配置(Helm/OpenAPI/systemd)
├── Dockerfile.relay    # Relay Docker 镜像
├── Dockerfile.agent    # Agent Docker 镜像
├── Dockerfile.mcp      # MCP Server Docker 镜像(stdio;CI 的 docker-mcp 任务对镜像跑 introspection 检查)
├── .goreleaser.yaml    # 跨平台发布
├── .golangci.yml       # 代码检查
├── .github/workflows/  # CI/CD
└── Makefile            # 世界级构建系统(15 targets)
```

## 指标(v5.0.0,2026-12-21 口径刷新)

> v5.0.0 已于 2026-11-30 发布(tag `v5.0.0` → f17bfde;Release 含 22 个包 + SBOM,校验用 `checksums.txt`)。v4.9.2 → v5.0.0 之间的各轮(2026-11-13 UI 打磨+打包分发+发布纪律 / 11-14 性能优化轮 / 11-16 死码收口 / 11-17 F5 批 C+verify 技能 / 11-18 债务收口 / 11-24 与 11-29 租户隔离两轮加固 / 11-29 MCP 镜像)账目见 CHANGELOG.md 的 `[v5.0.0]` 节;发版当天的收尾(发版脚本两处缺陷、goreleaser 配置迁移)见其上的 `[未发布]` 节。发版后的各轮(2026-12-01 ~ 12-16):PR #10 Coveralls 徽章;PR #12 `reins-mcp` tools/list 的 `required:null` 修复(测试 641 → 642,见 `[未发布]`);PR #13 README/落地页 Star 转化位;PR #14 ~ #15 英文落地页在根路径、中文迁 `/zh/`、窄屏表格横滚;PR #16 控制台实录 GIF(v5.0.0 二进制、回环演示、去标识)+「当前权限下的机器」章上移到首屏之后,README 双语顶部嵌同一张图。落地页与 README 里的每条控制台表述都要能在 `relay/web/app.js` 里找到实现——2026-12-16 重写时修掉了旧草稿三处不实表述(「一键重跑」「页内一键核对链」都不存在;多凭据列表里裸 secret 启动即拒,全局 admin 必须写 `:admin:secret`)。
>
> ⚠ **镜像包是私有的(2026-11-30 实测)**:Release 工作流会把 `ghcr.io/v-t-v/reins-relay` / `reins-agent` 推到 ghcr.io,但这两个 package 的可见性是 Private——匿名读清单 403(对照:公开 package 匿名 200),`docker pull` 需要登录且有读权限。对外文案不要写「docker pull ghcr.io/v-t-v/…」;要公开须所有者在 GitHub Packages 设置里改可见性,`deploy/helm/reins/values.yaml` 的默认镜像(`ghcr.io/qiushichang/…:2.2.0`)更是早已失效。
>
> **第三轮加固(2026-12-17 ~ 18,未随版发布)**:对 v5.0.0 之后没有深审过的面做的缺陷清查——Agent、CLI、Go SDK、Relay 鉴权链之外的模块、Web 控制台、安装脚本;每一条都先红后绿,测试 642 → 720,账目见 CHANGELOG 最上面的 `[未发布] — 2026-12-18` 节。要点:控制台结果里的图片字段可在管理员浏览器执行脚本(真浏览器实测)、SSE 重连后终端 / 传输监听器丢失、Agent 注册的自报字段不收敛、`/install.ps1` 把请求 Host 头烘焙进双引号串、含 `$` 的部署 Token 被展开、上传摘要畸形让 Agent panic 并锁死路径、过大的 `.part` 被当成已完成、路径策略不解析上级目录的符号链接 / junction、定时任务新建即禁用 + 跨租户同 ID 覆盖、`reins events` 被短 task_id 弄崩、`config set` 任务失败照样报成功并把 UTF-8 配置按 ANSI 回写、SDK `StreamExec` 在流提前结束时 100% CPU 空转。遗留(见「下一步」):`'%s'` 直拼的远端命令已全部收掉(分片传输在第四轮第四批、net / find / config 在第三批、service / proc / logs / sync / snapshot / watch 在第二批;`deploy_init` / `rescue` 里还有两处 PowerShell 路径)、控制台 CSP、MCP / proto / Agent 控制面没有深审。

> **第四轮(2026-12-21,未随版发布)**:从 `reins logs tail`「名为实时、实际轮询」查起——**执行器把 `ProgressFunc` 整个丢掉**,流式端点 / SDK `StreamExec` / CLI `task stream` / 控制台这条「实时输出」链路上从来没有输出走过。现在 powershell / script 任务的 stdout 在执行期间按块上报(`task_progress` 的 `step=stdout`,约定值 `proto.StepStdout`),CLI 原样打印、控制台执行中的卡片有实时输出框;`logs tail` 改走流式端点。沿途修掉几个既有缺陷:超时的命令在 Windows 上一律被记成「exit exit status 1」(Job 对象总是先杀到,`Wait` 报的是 ExitError)、失败的命令看不到原因(CLIXML 块被整个删掉 / 控制台原样显示整块 XML)、Ctrl+C 之后远端命令一直跑到超时、`--filter` 拼进远端命令即注入、审计日志关闭与并发 `Log` 的数据竞争(CI 的 `-race` 报出)。测试 720 → 765,账目见 CHANGELOG `[未发布] — 2026-12-21 实时输出` 节。
>
> **第四轮第二批(2026-12-21 ~ 22,未随版发布)**:CLI 的运维命令(service / proc / logs / sync / snapshot / watch / tag,以及 net / find / config 的参数解析)。最要紧的一条:**PowerShell 的 `-Name` 认通配符**——`Get-Service / Start-Service / Stop-Service / Get-Process / Stop-Process` 都按模式匹配,本机实测 `'*'` 匹配 338 个服务、544 个进程,`reins service stop -a <agent> '*'` 会停掉整台机器的服务、`proc kill '*'` 会结束所有能结束的进程;现在名字按字面量交给 cmdlet(`psLiteralName`),Linux 上 systemctl 的通配符直接拒、`pkill / pgrep -x` 按正则转义。其余:各命令手写的参数解析把 flag 的值当成位置参数(`service start -a <agent> <name>` 取到的服务名是 agent id),统一走 `parseArgs`;任务 ID 用裸的 `UnixNano()` 在 Windows 上背靠背会撞(200 个里 56 个,Relay 回 409),全仓改走 `uniqueNano()`;`service start / stop / restart`、`proc kill`、`sync`、`logs read` 无论成败都报成功,现在失败如实报告并按约定给退出码;Linux Agent 上 `logs read / list / search` 从没工作过(发的是 powershell 任务),`watch add` 只会建 PowerShell 规则,`snapshot take` 只打印不保存——都改成按目标平台双方言;`watch check` 把名字原样拼进远端命令;`tag add / remove` 此前只是让 Agent 回显一句「已更新」,现在如实报「改不了」。端到端在真实的 Windows Agent(46 项)与 WSL 里的真实 Linux Agent(62 项,systemd,脚本经 dash)上各跑一遍,后者又逮到两个:Linux 快照的进程列表不稳定(采集脚本自己的管道被数进去)、Agent 路径黑名单按子串匹配误伤 `~/bin` 这类路径;还查出一个口径问题没动——`allow_all_roots` 的默认值不生效(见「下一步」)。测试 765 → 815,账目见 CHANGELOG `[未发布] — 2026-12-21 运维命令` 节。
>
> **第四轮第三批(2026-12-22,未随版发布)**:CLI 里最后三组还把用户输入原样拼进远端命令的命令——`net`(主机 / 端口 / 状态)、`find`(目录 / 路径 / 模式)、`config get / backup / diff`(路径)。现在下发前校验(主机名只认 ASCII 字母、数字和 `. - _ [ ] % :`、不以 `-` 开头;端口 1 ~ 65535;`--state` 白名单),路径按字面量(PowerShell `-LiteralPath` + 单引号写两个,sh 单引号字面量 + `--`),按目标平台双方言,要查的东西不存在是任务失败(退出码 2)而不是一段空输出。做的过程中量出来一条 Windows PowerShell 的行为:**路径里有方括号时,`Get-Item` / `Resolve-Path` / `Get-FileHash` / `Copy-Item` 对不存在的目标不报错**(退出码 0、`$?` 为真;`Get-Content` / `Get-ChildItem` / `Select-String` 照常报错;`Test-Path -LiteralPath` 判断正确)——已经上线的 `config backup` 因此会对不存在的文件显示「✅ 已备份」而什么都没备份;现在存在性一律用 `Test-Path -LiteralPath` 显式判断。`net check` 的 IPv6 通了(修前 `[::1]:端口` 被拒;Windows 侧 `TcpClient` 的构造函数决定地址族——`Connect('::1', 端口)` 是把地址当主机名解析;Linux 侧 bash 的 `/dev/tcp` 要写不带括号的 `::1`)。端到端在真实的 Windows Agent(35 项)与 WSL 里的真实 Linux Agent(37 项)上各跑一遍。测试 815 → 831,账目见 CHANGELOG `[未发布] — 2026-12-22 net / find / config` 节。
>
> **第四轮第四批(2026-12-22,未随版发布)**:`file upload / download` 超过 50MB 时的分片传输——查已传分片、合并、查大小、查哈希四件远端操作全是 powershell 任务,**Linux Agent 上 50MB 以上的文件传不了**:对真实 Linux Agent 实测,60MB 的文件 6 片全传上去之后合并任务被 Relay 拒收,这个错被当成可重试、整文件重传两轮后放弃;下载方向的查大小失败后一声不响退回整文件下载,分片下载与 SHA256 校验在 Linux 上从来不会发生。现在四件操作都有 sh 版(`cmd/reins/chunked_remote.go`),按目标平台选方言;路径按字面量、`Test-Path -LiteralPath`;查大小 / 查哈希对绝对路径不再 `Join-Path $ws`(2026-09-16 漏的);合并失败分三类——远端 `MERGE_FAIL` 与 Relay 拒收是结构性失败、不重试,网络 / 超时才重试;合并先写 `.merging` 再改名顶替;平台查不到时分片上传一开始就停。sh 版算 SHA256 有哪个工具用哪个(`sha256sum` / `shasum` / `openssl`——macOS 默认没有 `sha256sum`)。端到端在真实的 Windows Agent(`reins-agent.exe`,当前目录不是 workspace,15 项)与 WSL 里的真实 Linux Agent(18 项)上各用 60MB 的文件把分片上传、断点续传、分片下载跑一遍。测试 831 → 844,账目见 CHANGELOG `[未发布] — 2026-12-22 分片传输` 节。
>
> **第四轮第五批(2026-12-22,未随版发布)**:CLI 里其余命令的旧参数解析——exec、power、monitor、sysinfo、update、diagnose / compare / group、inventory / health-check / history、tag、rescue、deploy、workflow alert 与 file 的参数入口全部换到 `parseArgs`(前四批换完了运维命令、net / find / config、分片传输)。最要紧的三条:**`exec --parallel -1` 是 panic、`--parallel 0` 是死锁**;**`power shutdown --delay 60` 的空格写法被整个忽略**——本机抓包请求体里 `delay=0`,「延迟 60 秒关机」成了立刻关机;`alert add --gt "90); calc;"` 把阈值原样拼进巡检的 PowerShell 命令。顺着真机端到端还查出四件不属于参数解析的事:`deploy batch` 在帮助和 README 里写着、却从来没有接进命令分发(半成品已删,现在如实报「尚未实现」);只写 `target_tag` 的 playbook 校验放行、到第一步才失败(现在校验就拦下);`update rollback` 什么都没回滚却显示成功(现在如实报错);rescue 的两段脚本与 CLI 不管远端成没成功都退出码 0(现在脚本核对服务状态、CLI 按结果给退出码,脚本在本机用桩真的跑过,修前的脚本原文作对照)。另外:`exec -c` 现在按每个 Agent 的平台选任务类型(Linux / macOS 的 Agent 不再被一律拒绝)、Relay 回 403 是退出码 5(help 里写的「策略拦截」此前只在文件传输被拒时出现)、通用的 sh 命令(结束进程 / 建目录 / tail / 改配置 / 脚本语言推断)放宽到所有非 Windows 的已知平台。端到端在真实的 Windows Agent(55 项;电源操作 Agent 故意不带授权标签——Relay 一律拒绝,本机不可能真的关机;rescue 脚本真的执行 `sc.exe`,跑前先确认本机没有那个服务)与 WSL 里的真实 Linux Agent(51 项)上各跑一遍。测试 844 → 869,账目见 CHANGELOG `[未发布] — 2026-12-22 其余命令的旧参数解析` 节。
>
> **第五轮第一批(2026-12-22,未随版发布)**:对象从 CLI 换到 Go SDK(`client` 包)与 MCP 服务器 `reins-mcp`。最要紧的一条:SDK 的 `RunCommand` / `StreamCommand` / `Sysinfo` 只会发 powershell 任务——真实 Linux Agent 上 Relay 直接回 400,SDK 与 MCP 的 `reins_run_command` 对非 Windows 的机器完全不可用(工具说明里却写着「Linux 走 sh」);现在按目标 Agent 的平台选任务类型(Windows 与平台未知的维持 powershell,其余发 sh 脚本),`Sysinfo` 在非 Windows 上是一段 POSIX sh、字段与 Windows 版相同。其余:任务 / 上传的 ID 是 `sdk-<纳秒戳>`(Windows 上 200 个并发只有 12 个不同的 ID——现在带递增序号)、下载的 transfer_id 写死成 `dl-compress`(并发下载互相顶掉通道)、所有错误只有一句「HTTP 403」(现在带 Relay 的原因)、`Secrets().Delete` 不看 HTTP 状态、任务被取消要等超时窗口走完才报「任务超时」、上传 / 下载 / 版本二进制的流被 http 客户端的 60 秒总超时掐断(连读 body 也算)、上传不带大小与校验和、`SubscribeEvents` 单行上限 256KB(大结果的 `task_result` 事件整条流悄悄断掉)、MCP 的工具参数不校验(`limit: 100000` 把整份任务历史倒给 AI)、处理器 panic 冲垮 stdio 循环、stdin 超过 8MB 的行静默退出码 0。端到端在真实的 Windows Agent(MCP 走 stdio JSON-RPC,SDK 走仓库外的探针程序;36 项;Agent 不带 `power_allowed` 标签——电源操作 Relay 一律拒绝)与 WSL 里的真实 Linux Agent(34 项)上各跑一遍;修前同一套脚本分别是 16 过 / 17 不过、11 过 / 20 不过。端到端还顺带取证了一条 **Relay 调度的既有缺陷**:Agent 工作池满之后回退 pending 的任务没人补投(第五轮第二批已修)。测试 869 → 900,账目见 CHANGELOG `[未发布] — 2026-12-22 Go SDK 与 MCP 服务器` 节。
>
> **第五轮第二批(2026-12-22,未随版发布)**:Relay 调度——上一批端到端顺带取证的那条缺陷。最要紧的一条:**Agent 工作池满(`max_concurrent_tasks`,默认 4)之后回退 pending 的任务没人补投**——补投只发生在 Agent 重连的时候;真实 Relay + 真实 Agent 实测(Windows 与 WSL Linux 一致):60 个并发下发,52 / 48 个一直卡在 pending 直到调用方超时,4 个 8 秒长任务加 1 个短任务、短任务卡 78 秒后超时。现在 Relay 给每台 Agent 记一份「被拒」状态(`relay/backlog.go`):Agent 每结束一个任务就补投一个,没有结束信号时按退避探测(1 秒起、翻倍、封顶 30 秒),重连照旧全量补投。同一块里修掉的:每次投递 Attempt 记两次(上限 5 实际只允许 3 次)、下发之后的回写盖掉先到的 ACK / NACK / result、拒收烧投递次数(新 `NackToPending`)、在途计数只增不减(`SelectBestAgent` 被历史累计带偏;结果 / 拒收 / 取消三条路径都减、只在状态转换成功时减)、并发投递同一条任务时后到的回 502。做的时候自己引入、审读 diff 时发现又修掉的三处(各有一条红用例):过不了租户闸的任务挡住后面的、两条补投抢同一条任务时输掉的凭据被白扔、补投时帧写不出去还接着往下写。端到端在真实的 Windows Agent 与 WSL 里的真实 Linux Agent 上各 12 项,修前同一套脚本都是 6 过 / 6 不过。测试 900 → 930,账目见 CHANGELOG `[未发布] — 2026-12-22 Relay 调度` 节。
>
> **第五轮第三批(2026-12-22 ~ 23,未随版发布)**:任务 ID——上一批在基线日志里看到「一个任务 ID 被下发了 58 次」。最要紧的一条:**同一个 `task_id` 并发重复提交会互相覆盖**——查重是「先 `GetTask`、再 `SaveTask`」,两步之间没有互斥,`SaveTask` 无条件覆盖(用例:8 个并发全部回 202,任务列表里只剩最后一份;两个租户各给自己的 Agent 提交同一个 ID 也是两个都成功)。现在存储层有 `CreateTask`(bbolt / 内存:同一个写事务里「不存在才建」),普通 / 流式两个端点撞上回 409。**Relay 与 CLI 自己生成的 ID 撞号**:电源操作 / 脚本库运行 / 更新 / 批量的任务 ID 是「前缀 + 裸纳秒戳」(Windows 上同时提交 40 个电源操作只剩 18 条)、cron 任务的 ID 精确到秒(同一秒两次触发互相覆盖)、`randSuffix` 取的是时钟位——现在共用 `internal/uniq`(进程内严格递增的纳秒戳),这些入口的落盘也走 `CreateTask`(撞号是报错,不是覆盖)。顺着「拿时钟当 ID / 名字」把全仓再扫一遍又修掉同类:cron 规则的自动 ID 是毫秒戳、新建规则查重与落盘不原子(两个租户并发同一个规则 ID,两个都 201、同一规则到点触发两遍 → `CreateCronRule` + 持锁)、`task run` 的任务 ID 是毫秒戳(第四轮漏了这一处)、批量 / DAG 作业 ID / shell 会话 ID / 兜底 `transfer_id` 是裸纳秒戳;更新仓库的自动版本号、CLI 的自动快照名精确到秒、撞了静默覆盖(→ 撞名换序号 + 排它创建;显式版本号 / 显式 `--name` 同名覆盖不变)。★收尾时门禁在 Linux 上撞出一个既有的崩溃(不是本批改出来的,自 7-22 引入 bbolt 持久化起就在,v4.8.0 / v4.9.2 / v5.0.0 都含):`Store.GetTask` / `GetResult` 在读事务结束之后才解析指向 bbolt 内存映射的字节,并发写入让库扩容时进程段错误退出 → 解析挪进事务。测试 930 → 963,变异守护 44 处,账目见 CHANGELOG `[未发布] — 2026-12-23 任务 ID` 节。
>
> **第五轮第四批(2026-12-23,未随版发布)**:任务存储关闭——上一批写存储用例时在竞态检测下撞上过一次。最要紧的一条:**关库与并发读写是数据竞争,而且关库不等正在进行的读写**——`Store` 里只有 4 个写方法与 `Close` 持同一把互斥锁,其余 20 个方法不加锁读 `s.db`,`Close` 持锁把它置成 nil(竞态检测下 20 个方法各报一次;「检查非 nil → 被置成 nil → 调 `s.db.View`」会空指针 panic;库在读写进行中被关掉)。现在锁换成读写锁:除了 `Close`,每个方法在用 `s.db` 的整个期间持读锁,`Close` 持写锁等它们都返回再关库;写方法之间不再在 `Store` 这一层排队(互斥由 bbolt 负责)。用例 3 条:24 个公开操作每个单独一轮与关库并发(竞态检测下看)、关库等正在进行的读取(接缝,哪个平台都能跑)、关闭后的行为锁定。测试 963 → 966,变异守护 7 处(Linux `-race` 全杀;靠接缝的 2 处 Windows 上也杀),账目见 CHANGELOG `[未发布] — 2026-12-23 任务存储关闭` 节。
>
> **第五轮第五批(2026-12-23,未随版发布)**:传输与隧道的通道登记表——文件传输与端口转发隧道的等待 / 数据通道按调用方给的 `transfer_id` / `tunnel_id` 无条件登记。最要紧的几条:**进行中的 ID 被同 ID 的后到请求顶掉**(下载进行中再上传同一个 ID:上传回 200「成功」,下载等到超时)、**隧道开头的数据被丢**(Relay 到控制台开始轮询才登记数据通道,Agent 回 ready 之后才登记会话——SSH 横幅 / 第一个请求就这么没了)、**Agent 断线后下载 / 轮询挂到 30 分钟超时,回 ready 之前断线时上传 / 下载空指针 panic**。现在:登记前先占位(进行中 409)、开隧道时就登记数据通道、轮询接已有会话(并发 409 / 不存在 404)、处理函数看结束信号并回 502;Agent 先登记再回 ready、重复 ID 拒绝;CLI `tunnel open` 被 Relay 拒绝时打印 Relay 的原因。隧道的会话由此改成从开隧道留到隧道关闭,配了三条保障(轮询流断开到下一条接上之间帧先攒着、没人在读时缓冲满了丢帧且等着的帧在轮询流走了时被叫醒、60 秒没有轮询流自动关并通知 Agent)——★注意「没人读的隧道把 Agent 连接挡住」是**这个新生命周期带来的风险**,不是修前的缺陷(修前轮询处理函数退出时即清通道、帧是静默丢的;收尾时实测纠正过一次写错的说法)。用例 24 条:真 Relay + 真 WebSocket + 假 Agent(能把一次传输停在「进行中」)加三条直接调的单元用例。测试 966 → 990,变异守护 32 处(Windows 与 Linux 全杀),账目见 CHANGELOG `[未发布] — 2026-12-23 传输与隧道的通道登记表` 节。
>
> **第五轮第六批(2026-12-23,未随版发布)**:Agent 控制面——任务从工作池到回结果、收循环里没隔 panic 的信令、数据面连接、交互式 shell 会话。最要紧的几条:**执行器里一个 panic 带崩整个 Agent 进程**(任务跑在 `TrySubmit` 起的协程里,只有 `Submit` 带 recover:这台机器上全部会话 / 传输 / 隧道一起断,任务没有结果)、**Relay 推来一条不带载荷的 `xfer_ticket` 就能带崩 Agent**(日志里对票据 ID 定长切片,这一支也没隔 panic)、**shell 会话进程退出时最后一段输出会丢**(`cmd.Wait()` 一返回就发 Exit,不等读协程送完;CLI 的 `reins shell` 收到 Exit 就退出)。现在:panic 转成这条任务的失败结果照常回、池加兜底、panic 的失败不进幂等缓存;票据三支信令隔 panic、字段不全不入库;先读完再 Wait、再发 Exit;同一个会话 ID 已在用就拒绝(此前直接覆盖,旧 shell 进程成了孤儿),会话 ID 只认一套安全字符(它直接拼成录屏文件名);数据面连接的写协程绑自己的 ctx(此前每断一次漏一个)、重连退避与主连接同款复位;任务取消句柄按条摘(同一任务 ID 的两段执行重叠时后一段此前取消不了);`lastInput` 读写同锁。用例 11 条:两条「会不会带崩」在子进程里跑,shell 会话起本机真实进程。测试 990 → 1001,变异守护 35 处(Windows 与 Linux 全杀;其中 1 处要在竞态检测下才看得出),账目见 CHANGELOG `[未发布] — 2026-12-23 Agent 控制面` 节。
>
> **第五轮第七批(2026-12-23,未随版发布)**:PowerShell 反馈面——所有者问「大模型对 Windows PowerShell 不熟,有何解法」,先把模型实际拿到的东西量了一遍(58 个探针脚本 + 29 个边角脚本在新老两种调用方式下对拍)。最要紧的几条:**MCP 的 `reins_run_command` 成功时只回 stdout**(非终止错误不改变退出码,写错的命令在模型眼里是「成功」)、**SDK 与 MCP 拿到的 stderr 是一坨 CLIXML**(只有 CLI 一份解码;`RunCommand` 失败时的错误文本是 `exit 127: exit exit status 127; #< CLIXML`)、**报错位置的行列号算的是整段命令、回显的是 Agent 的前缀**、**语法错误只有一句消息、没有行列号**。现在:Agent 的内联命令改走 stdin——命令行上只有一段固定的包装脚本,它用目标机自己的解析器先过语法(有错就带着行列号、ErrorId 与一行按 ErrorId 配的提示退出,不执行),报错位置相对用户脚本,stderr 是纯文本,脚本不再受命令行长度限制、也不在进程命令行里露出来;受约束语言模式的机器和顶层写了 `return` / `break` / `continue` 的脚本走老方式(前者靠一行带一次性随机串的标记回落,脚本不会被跑两遍);36 类脚本新老两种方式的退出码逐条对拍一致。三个入口共用 `internal/clixml` 的解码,SDK 加 `RunCommandFull` / `CommandFailureError`,MCP 成功时带 `exit_code` / `stderr` / 提醒并在工具说明里写明目标是 5.1。速查表 `docs/powershell-notes.md`(每条实测过,15 条钉在 `TestPowerShellDialectFacts`)。顺带照出既有测试里的一个隐患:`executors` 里两条「策略会拦截」的用例把 `Stop-Service -Name WinDefend -Force` 和 `Format-Volume -DriveLetter C` **真的交给 PowerShell 执行**(前者默认策略里没有规则,一直是测试机上的 Defender 在拦)→ 默认策略加两条规则(停 / 改 Defender 的服务、`Set-MpPreference -Disable… $true`;32 → 34 条,Relay 与 Agent 共用),五条用例改成登记「只记录、不执行」的执行器。用例 32 条。测试 1001 → 1033,变异守护 108 处(104 处杀死;存活的 4 处逐条定性为等价或本机验不了;都在 Windows 上跑),账目见 CHANGELOG `[未发布] — 2026-12-23 PowerShell 反馈面` 节。★这一批的 Linux 门禁没在本地跑(开发机 WSL 卡死,见「已知坑位」),以 PR 的 CI 为准。
>
> **第五轮第八批(2026-12-24,未随版发布)**:Agent 配置与服务控制——两个只读子代理交上来的候选清单(未经核对)里挑 Agent 这一面的逐条核实,先取红再修。**配置里的时长写法**:注释一直推荐 `"1h"` / `"30m"`,`time.Duration` 只读整数,照着写就是崩溃循环 → 现在两种都认(存回仍是整数)。**服务模式不校验配置**:`heartbeat: 15` 的人以为是 15 秒、实际 15 纳秒 → 把会闯祸的两项收回安全范围并大声记日志(install / run 仍是配错就拒绝启动)。**服务管理命令写死 `reins-agent`** → 从配置里读。**mTLS 注册的四处**:URL 非法时空指针 panic、请求没有自己的超时、CA 解析不出证书也报成功、服务模式注册失败后永远不重试(断电后 Agent 比 Relay 先起来就永远离线)→ 逐条修。**结果队列的「失败 10 次放弃」是死代码**(计数加在副本上)→ 现在真的会丢队首。**故障切换改写配置里的 `relay_url`、TunnelReady 回调是无锁的全局变量**(后者拿 CI 的竞态检测器取的红)→ 各自加锁、配置不再变。顺带 `saveConfig` 改原子写。测试 1033 → 1044(agent 106 → 117;新增 16、删 5 条只测了测试辅助方法的),账目见 CHANGELOG `[未发布] — 2026-12-24 Agent 配置与服务控制` 节。
>
> **第五轮第九批(2026-12-24,未随版发布)**:自更新与看门狗——上一批清单里剩下的逐条核实,先取红再修;头一条是安全问题。**持有 update 权限的操作员能把 Agent 的凭证引到自己的服务器**:Relay 拼 download 模式的下载地址时取操作员请求里的 `Host` / `X-Forwarded-Host`(没配 `-external-url` 的话),Agent 拿到地址就带着 `Authorization: Bearer <token>` 去取 → Relay 改按这个 Agent 自己连进来用的地址拼(拼不出可信地址就降级内联),Agent 只从 `relay_url` 指的那个 Relay 取、凭证只发给同源的地址。**自动更新与推送式更新共用一个暂存文件、而自动更新的下载不在锁内**(取红时推送式更新报「SHA256 计算失败: 找不到 .auto」)→ 下载与应用整段占 `updateMu`。**看门狗查不到从服务的状态也救援、也回滚**(服务名对不上 / SCM 没应答 → 三轮后把好好的从 Agent 换成上一版)→ 查不到什么都不做。**回滚 / 落位失败时现役二进制不还回去**(看门狗那处直接返回;健康回滚与落位失败只试一次改名、不看结果,任务结果照样写「已回滚」)→ 改名不行就按字节拷回去,结果照实说。**`slave-state.json` 的计数从来不对** → 累加。顺带:`.bak` 走原子写、`atomicWriteFile` 改名前落盘、下载 512MB 上限。测试 1044 → 1064(agent 117 → 134、relay 397 → 400),变异守护 22 处(全杀;其中 1 处首轮存活——用例只钉住了「报错」,没钉住「读够上限就停」,加强后杀)。★v4.8.0 ~ v5.0.0 都有这条凭证外引的链路,建议尽快出补丁版。账目见 CHANGELOG `[未发布] — 2026-12-24 自更新与看门狗` 节。
>
> **第五轮第十批(2026-12-24,未随版发布)**:文件传输会话与「对负载敏感」的断言——**`HandleInit` 对同一个 transferID 无条件覆盖**:旧会话的文件句柄没人关、它占着的路径要到重连才清(旧会话收尾时放的是新会话登记的路径) → 会话还在就拒绝(查与占在同一段锁里,被拒的 init 不留占位)。**对负载敏感的断言**(子代理点了 10 条):`GOMAXPROCS=1` / `=2` 下合计约 1000 遍,没有一条红,没复现的不改;只把「结果一到就睡 300ms 再断言没补投」的两处改成先等结果处理完再留送达时间(改前改后对同一个变异体都是红的)。测试 1064 → 1067(agent 134 → 137)。账目见 CHANGELOG `[未发布] — 2026-12-24 文件传输会话` 节。
>
> **第五轮第十一批(2026-12-24,未随版发布)**:文件传输的收尾——Agent 的直连监听与传输引擎,加上 Relay 两条路径上「客户端中途断开」的处理。**最重的一条:直连下载超过 30 分钟,Agent 进程崩溃**(处理函数先返回、net/http 回收响应缓冲,流协程接着写——实测空指针,没人接);就算不崩,响应也是被正常收尾的,客户端拿到半截看不出错(CLI 现在按 begin 报的长度对账)。另修:客户端上传中断后 Relay 给 Agent 的取消信令多半送不到(拿已取消的请求 ctx 写,实测 30 次丢 13 次)/ 下载被客户端掐断后 Agent 把整个文件发完、Relay 记成成功 / 中断会删掉已收到的 `.part`(现在留着续传)/ 空闲会话清扫 30 分钟才一轮 / 正在发的下载被清扫掐掉 / 下载失败不撤会话 / 会话不在时直连等 5 分钟回 504、中继不回话 / 控制通道重连掐掉直连会话 / 探活与握手的请求体没有读时限。测试 1067 → 1083(agent 137 → 149)。账目见 CHANGELOG `[未发布] — 2026-12-24 文件传输的收尾` 节。
>
> **第五轮第十二批(2026-12-24,未随版发布)**:传输被拒绝时带种类——Agent 的应答只有一句原因,Relay 与直连握手一律 403,CLI 把 403 当「策略拦截」的终态退出码(5):文件不存在 / 路径被占用 / 打开失败 / 偏移越界全被报成策略拦截(脚本按退出码分流时分不清「换个路径」和「等一会儿再试」)→ `file_xfer_ready.refuse` 五种(policy / busy / not_found / io / invalid),Relay 与直连握手按种类回 403 / 409 / 404 / 500 / 400,CLI 退出码 5 / 1 / 4 / 1 / 1;旧 Agent 不带种类,按原因里的固定说法认(认不出的绝不是 403)。顺带:直连下载被明确拒绝(策略拦截 / 文件不存在)后不再回落中继白跑一趟(上传方向一直如此,下载方向漏了)。测试 1083 → 1093(proto 46 → 48、agent 149 → 153、relay 403 → 404、cmd/reins 226 → 229)。账目见 CHANGELOG `[未发布] — 2026-12-24 传输被拒绝时带种类` 节。
>
> **第五轮第十三批(2026-12-24,未随版发布)**:分片传输的收尾与续传——上传在目标机上合并分片的脚本与 CLI 的续传判定,下载在 CLI 本地的合并、校验与续传判定;**校验通过之前不动目标文件、续传按内容认片**。修前:上传的远端合并先顶替目标、再删分片、最后才算哈希(有一片坏时目标位置换成拼接错的文件、分片也没了),`MERGE_FAIL` 一律不重试,续传按「名字 + 大小」认片(坏片每轮都被跳过,只能人工清分片);下载合并直接写目标文件、先删分片、先打「完成」之后才比哈希,续传只按大小认片(上一版文件的旧片被拼进去)。→ 合并任务带本地哈希、远端先核对后顶替(`MERGE_FAIL sha` 可重试)/ 列分片连每片 SHA256、与本地那一段比 / 下载先合并到 `.merging`,对上才顶替 / `<目标>.ftpart.json` 记分片的来路(Agent、路径、大小、分片大小、哈希),对不上整个重下。收尾时顺带修三处老问题(真机端到端里露出来的):分片传输被明确拒绝后照旧逐片重试、整文件再来两轮(一次被策略拒绝的上传发了 36 个请求、走 3 轮、退出码 1 → 现在与整文件路径一致,策略拦截 5 / 文件不存在 4,直连那头拒绝了不再回落中继);某一片失败时「先取消、后投递错误」,等待方可能先醒、看到空的错误通道就去合并(真机上一次被策略拒绝的上传最后报的是「MERGE_FAIL … notfound」)→ 先投递后取消,契约测试盯着;每片最后一次重试失败后白等一个退避(3 次重试 4 秒、6 次 30 秒)→ 不再等。CI 上又撞出一处(不是这一批引入的):写引擎 `internal/wsx` 的 writer 随连接的 ctx 退出之后,再投的消息没人写出、没人回值,调用方只能等自己的 ctx 超时——Relay 给断线的 Agent 发「取消传输」用 5 秒的 ctx,下载 / 上传请求有几率多挂 5 秒(`relay` 的 `TestDownloadEndsWhenTheAgentGoesAway` 在 CI 上红了一次;本地 6000 次撞上 3 次,栈为证)→ writer 退出时关信号,投递与等回值都看它,立即回 `ErrWriterClosed`(回值已经在的按回值算);修后 6000 次全过。测试 1093 → 1120(cmd/reins 229 → 252、internal/wsx 5 → 9)。账目见 CHANGELOG `[未发布] — 2026-12-24 分片传输的收尾与续传` 节。
> **第五轮第十四批(2026-12-25,未随版发布)**:远端任务的超时随文件大小走——分片传输里三处要在目标机上把整个文件读一遍的任务(下载开跑前查远端哈希、上传续传前列已传分片、上传收尾时合并),超时都不随文件大小走:修前查哈希固定 120 秒、合并固定 600 秒,列分片按 64MB/s 估又封顶 600 秒。任务到了超时由 Agent 把进程杀掉、回「超时或取消」,大文件在慢一些的存储上——下载打一句警告后不做整文件校验接着下(120 秒按 16MB/s 算只够 1.9GB);上传每一轮重试都死在合并那一步,传不完;续传因为列不出分片,每一轮都整文件重传。→ 三处统一按「基础秒数 + 按 16MB/s(假设的最低读速)读完数据的时间 × 过几遍」估,**只放宽、不收紧**(不小于修前的固定值;`chunkTaskTimeout`);下载查不到远端哈希时收尾多一行「⚠️ 没有做整文件校验」(修前开头的警告被进度输出冲走,收尾只打「✅ 分片下载完成」、退出码 0)。真机上用 CPU 限速的 Agent 复现(Get-FileHash 是 CPU 瓶颈:不限速 548MB/s,限到系统 CPU 的 1% + Job 里一个空转线程抢份额 → 30 ~ 42MB/s):修前的 CLI 下载 6GB,查哈希在 121 秒被杀(超时 120 秒),不做整文件校验、退出码 0;修后的 CLI 同样的限速,查哈希 145 秒算完、校验通过。没在真实的慢盘上测;上传那两处只有假 Relay 上的测试。测试 1120 → 1125(全在 cmd/reins:252 → 257)。账目见 CHANGELOG `[未发布] — 2026-12-25 远端任务的超时随文件大小走` 节。
> **第五轮第十五批(2026-12-25,未随版发布)**:孤儿分片清扫不再拆掉还在进行的上传、不碰用户自己的文件——Agent 每 30 分钟清一次 workspace 顶层「2 小时没人动、不是活跃传输路径」的 `.ftpart*` / `.part`。修前只保护此刻正在接收的那一片:一次上传里早已传完的分片不再占着路径,总时长超过约 2 小时的上传(慢链路上传几 GB)到合并时早期分片已被删——合并报「分片不全」、当结构性失败不重试,重试也传不完;匹配又过宽:名字里含 `.ftpart`、或以 `.part` 结尾的都删,workspace 是相对路径上传的默认落点,用户的 `notes.part` 放满 2 小时就被删。→ 按「家族」(名字去掉 `.ftpartNNNN[.part]` 的基名)记最近一次有分片开始接收的时刻,家族里 2 小时有动静就不清它名下的旧分片;分片按形状认(`<基名>.ftpart<序号>[.part]`);`.part` 只删本进程里 Agent 自己打开过用于写的半成品。真机对照(同一个 relay 下挂修前 / 修后两个 Agent,各传到 29/30 片、分片摆到 3 小时前,等清扫跑一轮):修前「删除 31 个」（29 片分片、用户的 notes.part、真孤儿全没了），再上传时没有续传行、30 片整个重传；修后「删除 1 个」（只清真孤儿），29 片分片与 notes.part 都在，再上传「断点续传:跳过 29/30 片」、只传最后一片、合并后 sha256 一致。★行为变更:Agent 重启之前留下的 `.part` 半成品不再被清。测试 1125 → 1134(全在 agent:153 → 162)。账目见 CHANGELOG `[未发布] — 2026-12-25 孤儿分片清扫` 节。
> **第五轮第十六批(2026-12-25,未随版发布)**:整文件下载半截不再报成功——`file download` 走中继、不分片的那条路(不超过 50MB 的文件,以及查不到远端大小的下载)。修前:Relay 在 Agent 断线 / 传输被取消时把缓冲里的发完就让应答正常收尾,客户端看到的是正常的 EOF;CLI 只看「读的时候没报错」——半截文件落盘、打「✅ 下载完成」、退出码 0;而且一开始就 `os.Create` 目标文件,下载中途失败时原来的好文件也没了;管道模式(`<local>` 写 `-`)的 stdout 里还多一行「下载 … → -」。分片下载逐片对长度、直连下载 12-24 起对长度,只有这条路漏着(顺着上一批「查不到远端哈希」那条往回读下载代码时看出来的)。→ Relay 没传完不让应答正常收尾(掐断连接;HTTP/1.1 与 HTTP/2 各有用例),整文件下载的应答头带 `X-Xfer-Size`(分片不带);CLI 拿它对长度、老 Relay 退而用探到的大小,对不上报「下载不完整」退出码 1;先写 `<目标>.dlpart`、下完才改名顶替,下不完时原来的文件不动;管道模式的提示行走 stderr。真机(真 Relay + Agent + CLI,Agent 下载限速 2MB/s 传 40MB,本地收到约 9MB 时杀 Agent;修前 / 修后的 Relay × CLI 四种组合):修前组合退出码 0、打「下载完成: 8.8 MB」、原文件被换成半截;修前 Relay 配修后 CLI 退出码 1、原文件还在(老 Relay 应答正常收尾,拿探到的大小对出来);修后 Relay 配修前 CLI 报了错(掐断连接)可原文件照样被截;修后组合退出码 1、原文件还在、不留临时文件;对照 4/4 的 sha256 一致;管道模式修前多 79 字节、修后恰好 41943040 字节。★行为变更:没传完的下载,客户端这头从「正常结束」变成「连接出错」(网页控制台的下载按理会标成失败——没在浏览器里实测;SDK 的 `Download` 读 body 时得到错误)。测试 1134 → 1142(relay 404 → 407、cmd/reins 257 → 261、client 52 → 53)。账目见 CHANGELOG `[未发布] — 2026-12-25 整文件下载` 节。
> **第五轮第十七批(2026-12-25,未随版发布)**:不带期望摘要的上传不能续传——哪些上传不带:网页控制台的文件上传(既不带 size 也不带 sha256)、CLI 的管道上传(stdin 只能读一遍)、SDK 拿不可定位的 reader 上传。修前 Agent 对这些上传照样按磁盘上已有的 `.part` 续传:同一路径上一次传的是别的文件(中断之后换了一个),这次的内容接在旧文件的半截后面;旧半截与这次等大的,整个旧文件被当成品(带 size 走已满快路径,不带 size 时 Relay 把整个请求体跳过)——都应答「上传成功」、带着错文件的 SHA256。→ 不带摘要的上传一律丢掉已有的 `.part`、从头收;带摘要的照旧续传、照旧走快路径(最后核对整文件)。真机(真实 Relay + Agent,curl 模拟控制台的上传,修前 / 修后两个 Agent 各一轮):修前 Agent 往同一路径换传 B 时「从 offset=4194304 继续」、应答 bytes 4194304,远端是 A 的前半截 + B 的后半截,等大的旧文件整个被当成品;修后 Agent 三处都是「丢弃无法核对的 .part」、远端就是这次的文件;同一个文件重传两头都对(修后从头传)。★行为变更:控制台 / 管道 / 流式 SDK 上传中断之后重传要从头传(修前接着传)。测试 1142 → 1145(全在 agent:162 → 165)。账目见 CHANGELOG `[未发布] — 2026-12-25 不带哈希的上传` 节。
> **第五轮第十八批(2026-12-25,未随版发布)**:Relay 放弃一次传输时让 Agent 一起收尾——Agent 在回 ready 之前就把会话建好、占着目标路径;Relay 只回错误就走了,那头的会话要等到空闲清扫(约 2 分钟)才收,这期间同一个文件重传被「该路径正在被另一个传输占用」拒绝。第十一批修过「客户端的流在正式传数据时断了」一处;这一批把同一个处理函数里 Relay 会中途放弃的路径逐条数了一遍,补上:上传的续传跳字节失败(请求体比续传偏移短 / 跳到一半流断)、等 ready 超时、等 ready 时客户端走了、数据帧写不出去(数据面连接断了 / 30 分钟总超时到了)、isLast 帧写失败;下载的等 ready 超时、等 ready 时客户端走了(修前连请求的 ctx 都没监听,干等 30 秒)。→ 现在都在回错误之前发带 keep_partial 的取消(同一个函数 tellAgentToStopXfer,第十一批那处也并了进去);回给客户端的状态码与正文不变。真机(真实 Relay + Agent + CLI,修前 / 修后两个 Relay 各一轮,Agent 与 CLI 相同):修前 Relay 在跳字节失败回了 400 之后,Agent 那头的会话没有下文,3 秒后 CLI 重传被拒「该路径正在被另一个传输占用,请稍后重试」(退出码 1);修后会话建好的同一秒「中断 xfer-b-new(已收到的部分留着续传)」,重传从 12MB 续上、只写剩下的 28MB、SHA256 一致;前两步的应答两头逐字相同。核对后没改:不带摘要的上传中断后 `.part` 仍留下(带摘要的重传接着用,占盘时间有界)。测试 1145 → 1151(全在 relay:407 → 413)。账目见 CHANGELOG `[未发布] — 2026-12-25 Relay 放弃一次传输` 节。
> **第五轮第十九批(2026-12-25,未随版发布)**:续传不再整文件重算哈希——续传时 Agent 要把已有的 `.part` 读一遍喂给 SHA-256,而这一遍跑在读循环里;修前每次续传都从第 0 个字节算起:半截大到算不完 30 秒,Relay 等 ready 超时回 504(这台机器 934 MB/s,28GiB 以上就这样;机械盘上四五 GB 就够),再大一些读循环一直卡着、不收包,Agent 自己的看门狗可能把连接掐掉——永远续不上。走到这条路的是带期望摘要的整文件上传(SDK 拿可定位的 reader、直接调接口的调用方);CLI 超过 50MB 走分片,不受影响。→ 带摘要的上传每写满 64MiB 把哈希的中间状态存到 `<目标>.part.hashck`,续传时只补算检查点之后的那一截;旧半截(没有检查点)第一次续传仍要整个算一遍,但边算边落,第二次起只补算尾巴;检查点跟着 .part 走。真机(48GiB 的稀疏半截,真实 Relay + Agent,修前 / 修后两个 Agent 各一轮):修前 Agent 第 1 次续传 30 秒后 504(算了 56 秒才建起会话),第 2 次还是 504——没有检查点,又从第 0 个字节算起;修后第 1 次照样 504(旧半截没有检查点,躲不过,但边算边落了检查点),第 2 次 0 秒拿到应答,Agent 日志「哈希检查点可用,只补算了 0 字节(2ms)」;开工前的确认实验里(主线的 Agent)还算到 58 秒时被看门狗断线重连过一次。测试 1151 → 1162(全在 agent:165 → 176)。账目见 CHANGELOG `[未发布] — 2026-12-25 续传不再整文件重算哈希` 节。
> **第五轮第二十批(2026-12-25,未随版发布)**:开隧道的拨号不占 Agent 的读循环——Agent 处理「开隧道」时同步拨号(目标不通要等满 10 秒),而它跑在读循环里;修前这 10 秒这个 Agent 上别的隧道、任务、文件传输全排在后面。→ `HandleOpen` 只占住 tunnel_id、拨号放到自己的协程里;拨号期间收到关闭 / 断线,拨出来的连接直接丢(每次拨号一个号,作废记号不记 ID——断线后同一个 ID 在新连接上可以立刻再开);读 goroutine 退出、写失败两处的收尾改成按会话本身(按 ID 会关掉复用了这个 ID 的下一条)。Relay 等不到隧道的 ready(504)或客户端中途走了(502)时通知 Agent 关隧道;★等 ready 的上限 10 → 15 秒(Agent 拨号上限 10 秒——以前两个一样长,超时总是 Relay 先到;现在目标不通时客户端拿到的是 Agent 给的原因 accepted:false「dial 失败: …」)。Agent 卡死时 504 晚 5 秒到。真机(修前 / 修后 / 两个混搭各一轮):修前(主线的 Relay + Agent)拨号期间另一条隧道等了 8.42 秒、一条 echo 任务 9.47 秒(对照 0.013 / 1.67 秒),拨不通的那条 10.00 秒后 504;修后 0.004 秒 / 1.07 秒,拨不通的那条 10.00 秒后回带原因的 accepted:false;旧 Relay + 新 Agent 不再卡(504 照旧);新 Relay + 旧 Agent 照样卡,但带原因;客户端先走时 Agent 日志记下「还在拨号就收到关闭」「拨号完成之前已经关了」。测试 1162 → 1174(agent 176 → 185、relay 413 → 416)。账目见 CHANGELOG `[未发布] — 2026-12-25 开隧道的拨号不占 Agent 的读循环` 节。
> **第五轮第二十一批(2026-12-25,未随版发布)**:隧道在 Agent 这头断了要告诉 Relay——Agent 隧道管理器的文件头写着「任一方 EOF → 发 TunnelClose + 清理」,但 Agent 从来只收不发:远端把连接关了、写远端失败,Agent 只在本机把会话关掉,Relay 不知道——它那边的会话还在,轮询流一直挂着(轮询流自己让会话一直算「有人在读」,60 秒空闲清扫也不清),之后往这条隧道 POST 数据照样回 sent:true(数据到了 Agent 那头按「隧道不存在」丢掉);CLI `tunnel -L` 后面的本地程序等不到对端关闭。→ Agent 在这两种情形下发 tunnel_close(原因 eof / error;Relay 自己让关的、断线的不回声;通知在自己的协程里发);Relay 转发数据的循环改成一起等「请求体 / 隧道还在不在 / 客户端」,隧道中途关了就停、回 404 带上已转交的字节数(为此打开 HTTP 全双工——不打开时读请求体的协程阻塞着,404 写不出去);CLI 轮询流结束时半关本地连接,本地程序读到 EOF。顺带修掉 CLI 的一个老毛病(修的过程中在真机上露出来):轮询协程不看状态码——目标一接受就关时 Agent 的关闭信令常比轮询请求先到、轮询当场回 404,它的错误体被原样写进本地连接(真机上本地程序收到 54 字节的 JSON 错误);现在不是 200 就不往本地连接里写、原因打到终端上。真机(修前 / 修后各一轮四幕,最终代码两轮):修前远端 3 秒后关——轮询流 12 秒仍开着、之后的数据请求 200 sent:true、灌 16MB 期间一条任务 10.63 秒且请求最后回 sent:true、经 CLI 隧道的本地程序 12 / 14 秒都没看到对端关闭;修后轮询流 2.75 秒结束、之后的数据请求 404、灌数据那条 404「已关闭(转发途中,已转交 433760 字节)」、本地程序 0.005 / 3.00 秒看到关闭且收到 0 字节(灌数据期间任务被卡 10.11 秒仍在——下一批)。测试 1174 → 1186(agent 185 → 190、relay 416 → 418、CLI 261 → 266)。账目见 CHANGELOG `[未发布] — 2026-12-25 隧道在 Agent 这头断了要告诉 Relay` 节。
> **第五轮第二十二批(2026-12-26,未随版发布)**:隧道写远端不占读循环——Agent 收到隧道数据帧时在读循环里同步往远端写,目标暂时不读的时候内核发送缓冲一满,这一写要等到写超时才回,最长 10 秒读循环一直卡在这儿,这个 Agent 上别的隧道、任务、文件传输全排在后面(真机:往不读数据的目标灌 4MiB,期间一条 echo 任务 10.2 秒,对照 0.65 秒)→ 每条隧道一个发送队列(最多 256 块、每块 ≤ 32KiB,共 8MiB;大帧按块切开,UDP 不切;排队的是拷贝)+ 一个写协程,`HandleData` 排进队列就返回;「一块数据 10 秒写不出去就关隧道」的规矩不变,只是搬到写协程里。边界如实:队列满了还是要等(没有流控时这就是背压)——灌 16MiB 修前修后都卡 10 秒(修后队列先吃下约 8.4MiB);4MiB 的 POST 修后 0.06 秒就回 sent:true,数据在队列里、目标并没读到(和写进内核发送缓冲是同一个意思,窗口变大了);「读得慢但一直在读」的目标修前也不卡。真机(修前 / 修后各三轮,任务耗时三遍取最小):修前往不读数据的目标灌 4MiB,期间一条任务三轮九遍都是 10.2 ~ 10.3 秒(对照 0.65 ~ 0.70);修后 0.62 / 0.80 秒上下(机器忙的那一轮 1.59 ~ 2.26,对照 1.63 ~ 2.78),POST 0.06 秒就回 sent:true、10 秒写超时后隧道照旧关;慢读 1MiB/s、4MiB 随机数据 SHA-256 一致;灌 16MiB 修前修后都还卡 10 秒。测试 1186 → 1194(agent 190 → 198)。账目见 CHANGELOG `[未发布] — 2026-12-26 隧道写远端不占读循环` 节。
> **第五轮第二十三批(2026-12-26,未随版发布)**:上传初始化不占读循环——Agent 收到 file_xfer_init 时在读循环里同步做准备,续传要把已有的 .part 读一遍喂给 SHA-256(没有哈希检查点的半截整个算一遍)、.part 已满的快路径也是整文件算一遍,算多久读循环卡多久,这个 Agent 上别的隧道、任务、文件传输全排在后面(真机:4GiB 没有检查点的半截,重算开始后连发三条 echo 任务,修前第一条三轮 4.57 ~ 5.02 秒、后两条 0.74 ~ 1.03 秒;修后三条都在 0.88 ~ 1.18 秒)→ 占住 transferID 就返回,准备文件在自己的协程里做(`HandleInitAsync`),做完再发 ready;初始化做到一半「先到」的三类各有安排:取消 / 中断记下、做完再办(占位不撤,同一个 ID 挤不进来);断线算到当前这一块就收手、什么都不登记(占着的路径留到收手才放);来早的上传数据当作会话不在;直连的初始化不跟着控制通道作废(`HandleInitDirect`)。边界如实:只有没有哈希检查点的半截会久(第十九批之后自己写的半截只补算最后一截);Relay 等 ready 还是 30 秒,半截约 25 ~ 29GiB 起照样 504 + 取消(区别是这 30 秒 Agent 不卡,检查点也落下了,重试只补算尾巴);断线收手之后重连的那一次要补算没算完的部分;ready 可能乱序到达;半截很大时取消要等初始化做完才生效。真机:4GiB 没有检查点的半截,重算开始后连发三条任务,修前第一条三轮 5.02 / 4.57 / 5.00 秒、修后 1.18 / 1.08 / 0.97 秒;32GiB 的半截一条任务 33.59 → 0.93 秒;Relay 30 秒超时取消:做完不回 ready、半截与检查点留着、再来一次 0.39 秒就绪;重算中杀 Relay:0.5 秒内收手、重连后同一文件再初始化 3.31 秒就绪。顺带修掉第二十二批留下的一个竞态(这个 PR 的 CI 第一次跑就被竞态检测逮到):隧道的写超时在建立时就定下来(`tunnelSession.writeTimeout`),写协程只读会话自己的那一份、不读全局变量(用例收尾会把它改回去);生产行为不变。顺带修掉一个测试隔离问题(门禁的全量测试红过一次):起 Agent 主循环的用例取消之后不等它退出,残留的连接收尾「换回隧道回调」会冲掉后面用例刚装上的回调——起主循环的用例一律走 `startAgentRun`,收尾等它退出(产品代码没动)。测试 1194 → 1215(agent 198 → 219)。账目见 CHANGELOG `[未发布] — 2026-12-26 上传初始化不占读循环` 节。
> **第五轮第二十四批(2026-12-26,未随版发布)**:编排状态快照是自洽的——`GET /api/dag/{id}` 的快照分两次看(先在锁里拷节点状态、出锁才看「结束了没」),收尾也分两次(先回填权威终态、出锁才标记结束,结果还在锁外写);中间查状态就回出「已结束」配上几毫秒前的旧节点状态(被跳过的节点还显示未启动;#47 的 CI 上真实发生过一次,`reins dag status -w` 拿到第一张「已结束」就打印退出)→ 收尾把回填和结果放在同一把锁里一起落地,状态端点一次锁里取节点 + 结果、「已结束」以结果在不在为准(「结束」标记只给列表和清理看)。验证 = 压力用例(闸门掐住「结束的那一刻」、8 个读者盯着:修前主线上跑 6 遍红 6 遍,每遍 300 轮里 253 ~ 269 轮不自洽)+ 变异体 3 个各跑 10 遍全被杀 + DAG 用例连跑 30 遍。边界:回填是 O(节点数²) 且持着状态锁;别的异步端点没逐个核对。测试 1215 → 1216(relay 418 → 419)。账目见 CHANGELOG `[未发布] — 2026-12-26 编排状态快照是自洽的` 节。
> **第五轮第二十五批(2026-12-26,未随版发布)**:路径占用只属于占它的那条上传——Agent 用路径占用挡住同一条路径上的第二次上传,这个占用只有上传会去占,可下载会话退出的时候(读完 / 取消 / 中断 / 空闲清扫)照样删自己路径上的占用,删掉的是同一条路径上正在进行的上传占的那一份;真机上(修前)上传 A 慢慢传、下载同一个文件、再起上传 B:B 不只是被接受,还被当成 A 的续传(「从 offset=65536 继续」),两个会话接着往同一个 .part 里写→ 会话退出时只放自己占过的路径(`sessionHoldsPath`:路径非空、不是下载);控制通道重连不再把直连下载的路径记成「还占着」(这个凭空的占用此前靠下载退出时顺手删,前一条修掉之后就没人放了)。验证 = 3 条新用例(两条在主线上红)+ 真机修前修后(修后 B 被拒:409「该路径正在被另一个传输占用」)+ 变异体 7 个全被杀 + 传输 / 隧道用例 × 30。边界:一边上传一边下载仍然允许(读的是正式文件、写的是 .part);路径占用按字符串算(大小写 / 符号链接的另一条写法各算各的,既有)。测试 1216 → 1219(agent 219 → 222)。账目见 CHANGELOG `[未发布] — 2026-12-26 路径占用只属于占它的那条上传` 节。
> **第五轮第二十六批(2026-12-26,未随版发布)**:上传互斥按文件算——路径占用的键此前按字符串算,Windows 上同一个文件的另一种写法(大小写不同、经由指向同一目录的符号链接 / 目录联接)各算各的键;真机上(修前)上传 A 慢慢传,上传 B 写成大写路径、或经由目录联接:B 不只是被接受,还被当成 A 的续传(「从 offset=65536 继续」),两个会话接着往同一个 .part 里写→ 键改成解析出来的文件(`pathKey`:绝对路径 → 符号链接 →〔Windows〕目录联接 → 去掉长路径前缀 → 统一小写);占用表的值改成原始路径(孤儿清扫按值比对),会话记下占的时候用的键(`heldKey`,放的时候只认它、不现算)。★目录联接在 Go 的标准库里不算符号链接(`GODEBUG=winsymlink` 的非 0 档),`filepath.EvalSymlinks` 不跟它、经由它的路径整条解析不了,要另外解析(`os.Readlink` 读得出目标;换之前先看目标在不在)。验证 = 5 条新用例(「另一种写法」第一版在主线上红;两遍状态 × 六种写法;「目标自己是个符号链接」「链接的目标已经不在」两条是变异体逼出来的)+ 真机两种写法修前修后(修后 B 被拒:409「该路径正在被另一个传输占用」)+ 变异体 10 个全被杀 + 传输 / 隧道用例 × 30。边界:8.3 短名没处理(这台机器的系统盘和 D 盘都不生成短名,验不了);映射盘符和它背后的 UNC 路径各算各的;卷挂载点没实测;解析在占的那一刻做。测试 1219 → 1224(agent 222 → 227)。账目见 CHANGELOG `[未发布] — 2026-12-26 上传互斥按文件算` 节。
> **第五轮第二十七批(2026-12-26,未随版发布)**:下载的本地互斥——CLI 的三条下载路径(整文件中继 / 整文件直连 / 分片)都往本地落临时文件再改名顶替目标,两个 CLI 同时往同一个本地文件下载,临时文件是共用的;真机上(修前)A 下到一半 B 插进来,两边各写各的分片:A 报「分片 84 大小不匹配」(B 截了它正在写的分片),B 把 A 传完的 54 片当成自己的续传拼完了→ `file download` 往本地文件写之前先拿锁(`<目标>.reins-dl.lock`,O_EXCL 建,记持有者 PID;撞上立刻报错、退出码 1);没人放的锁按「进程不在了 / 心跳停了 5 分钟」接管,接管要排队(删旧锁、建新锁在「正在接管」的标记里一气做完);顺带把 `pathKey` 搬到 `internal/xferpath`(Agent 的占用键和 CLI 的锁文件位置共用同一套路径归一,Agent 行为不变)。验证 = 命令级 2 条(接线前红:分片那条第一次最后报 SHA256 校验失败,整文件那条报 rename 被占用)+ 锁本身 10 条 + 真机修前修后(修后 B 立刻被拒,A 照常传完、之后还能再下)+ 变异体 12 个全被杀 + 下载锁用例 × 30。边界:只管 CLI 自己(SDK / MCP 不知道);真机只验了分片那条路;心跳 5 分钟的持有者被冻住会被接管。测试 1224 → 1239(cmd/reins 266 → 279;新包 internal/xferpath 2)。账目见 CHANGELOG `[未发布] — 2026-12-26 下载的本地互斥` 节。
> **第五轮第二十八批(2026-12-26,未随版发布)**:编排调度不再空转——`internal/dagflow` 的调度循环此前定时轮询(50µs 一醒、每醒一遍扫全图),编排里只要有一个节点在跑(常态:节点里跑的是任务),Relay 就一直醒着:包内探针(修前)等 1.5 秒约 8000 次堆分配、占一个核的 3% ~ 7%;取消收尾时 select 的两个分支都就绪、一半的次数立刻回来再扫,0.5 秒烧 0.59 秒 CPU(一个核的 118%);真机(修前)2 个节点的编排等 15 秒 Relay 用 1.250 CPU 秒、1000 个节点 1.812→ 改成「节点到终态才叫醒」(容量 1 的通知通道,发了不等人;等待处不挂定时器;取消收尾只等通知)。调度语义没动:修前的循环原样留在测试里当参照,60 个种子 × 串行 / 并发的随机图逐节点对得上。验证 = 新 5 测(两条在只加了计数器的旧循环上红:400ms 扫 707 遍、取消后 500ms 扫 129 万遍)+ 变异体 6 个全被杀 + 真机修前修后(修后 15 秒 0.016 / 0.031 CPU 秒)+ 调度用例 × 30。边界:每来一个终态仍扫一遍全图(不是增量的);Linux 上的修前数没量;Relay 平时走不到取消那条路。测试 1239 → 1244(internal/dagflow 14 → 19)。账目见 CHANGELOG `[未发布] — 2026-12-26 编排调度不再空转` 节。
> **第五轮第二十九批(2026-12-26,未随版发布)**:`reins dag status -w` 的三条——文档、用法说明、`dag apply` 打的提示都是 `dag status <dag_id> -w`,可 flag 包遇到第一个位置参数就停,这个 `-w` 被悄悄忽略:真机上(修前)编排还要跑 6 秒,命令 781 毫秒就退出 0、只打了一张「进行中」的表(CLI 退出那一刻 Relay 那头的编排还在跑);就算 `-w` 写在前面,编排失败也照常退出 0(`task run` 不是这样),等的时候每秒把整张节点表重打一遍(修前 8 遍)→ `-w` 写在 ID 前后都认(ID 后面别的 flag 报「未知参数」);等到终态之后评判,有节点失败或被跳过就以错误收尾、退出码 2(和 task run 同一个;不带 `-w` 仍只是查询);文本模式只在有节点变了状态时重打(修后 2 遍)。普查过「flag 写在位置参数后面」:文档 63 条命令行 + CLI 自己的用法说明里只有这一处中招(`task result / task cancel` 是先取 ID 再解析;`group run` 的头注释写错了,已改)。验证 = 新 7 测(修前三条红)+ 真机修前修后(8 轮:基线 8 项 + 硬断言 14 项)+ 变异体 10 个全被杀 + 用例 × 30。行为变更:编排没全部成功时 `dag status -w` 退出码 0 → 2。测试 1244 → 1251(cmd/reins 279 → 286)。账目见 CHANGELOG `[未发布] — 2026-12-26 dag status -w` 节。
> **第五轮第三十批(2026-12-26,未随版发布)**:两个「等结果」的命令以前不评判成败。`reins task result <id> --watch` 跟着任务到终态,任务失败、跟踪被 Ctrl+C 中断或超时,一律返回 nil、退出码 0(`task run` 等同一个任务是以退出码 2 / 3 收尾的)——脚本里 `task result <id> --watch && 下一步` 接不住;`-o json` 下它还先打一行「跟踪 task=…」,stdout 不是一份合法 JSON。`reins batch watch <id>` 同样一律退出 0(投递失败了大半也是 0)→ 两个命令的退出码和 task run / dag status -w 对齐:失败 2「任务执行失败」、被中断或超时 3、成功 0;`task result --watch` 的 JSON 模式 stdout 只留结果文档(`batch watch` 的 JSON 模式本来就有守卫,没变);不带 --watch 的单次查询和 `batch status` 仍不评判。★真机对照时撞出来一件从没写过的事:**Relay 的批次进度(`succeeded / failed / 成功率 / finished`)只数投递**——任务帧交给 Agent 就算成功,不看执行结果;真机上命令 `Start-Sleep 2; exit 3` 在目标上失败了,批次在下发同一毫秒就报「成功率 100%」,`batch watch` 退出码 0(文档里没写过,只有 `batch_endpoint.go` 里一行注释)。所以这一批 `batch watch` 的退出码 2 只对「投递失败」生效,报错里写明了;「批次跟踪执行结果」单独立一批(第三十一批)。验证 = 新 10 测(修前六条红)+ 真机修前修后 12 轮 + 变异体 14 个全被杀 + 用例 × 30。行为变更:两个命令在失败 / 中断时退出码 0 → 2 / 3;`task result --watch -o json` 的 stdout 少了开头那一行文本。测试 1251 → 1261(cmd/reins 286 → 296)。账目见 CHANGELOG `[未发布] — 2026-12-26 task result --watch / batch watch 的退出码` 节。
> **第五轮第三十一批(2026-12-26,未随版发布)**:异步批次(`POST /api/batch`)的进度以前数的是投递——投递函数(落盘 + 把任务帧写给 Agent)不报错就记 `succeeded`,投递循环一返回就 `finished`;任务的执行结果从没回流到批次。真机(修前):命令 `Start-Sleep 2; exit 3` 全失败了,`batch watch` 182 毫秒就退出 0、打「成功率 100%」;两台 Agent 一台失败,164 毫秒「2/2 成功 2」;命令要跑 4 秒,提交 1 秒后快照已是 `finished succeeded=1`(文档里从没写过,只有一行源码注释)→ 目标状态机多一格 `executing`:投递成功只是在跑,Agent 把结果送回来(`onTaskResult` 里挂钩;任务在投递之前就登记,结果比投递返回还早也不丢)才定成败;每个目标都有了结局才 `finished` / 才发 SSE `done`;等待上限 2 × 任务超时 + 30 秒,到了没结果按失败收尾;被取消的任务不再等;重复 / 迟到的结果不改写。快照多 `executing`,CLI 进度行多「已出结果 / 在跑」,控制台配色与汇总行跟上。重投仍只针对投递失败(执行失败不自动重试)。验证 = 新 9 测(relay 8〔5 个走真 WS + 真 store + 完整路由〕+ cmd/reins 1;修前两条红;两个按旧口径写的用例按新语义改)+ 真机修前修后 10 轮 + 变异体 14 个(13 个被杀、1 个等价)+ 用例 × 30。行为变更:`status: finished` / SSE `done` / `batch watch` 的收尾从「投递完」变成「每个目标都有了执行结局」;`succeeded / failed / success_rate` 从投递口径变成执行口径。测试 1261 → 1270(relay 419 → 427,cmd/reins 296 → 297)。账目见 CHANGELOG `[未发布] — 2026-12-26 批次进度按执行结果计数` 节。
> **第五轮第三十二批(2026-12-26,未随版发布)**:`reins -o json` 的承诺是「输出 JSON」,此前只有二十来个子命令兑现——91 个子命令逐个在 JSON 模式下跑一遍,69 个的 stdout 不是纯 JSON(67 个以文字开头:`status` / `tag list` / `topology` / `version` / `service list` / `find *` / `config *`…,`deploy run` 是横幅 + 每步一份文档 + 收尾,`events` 的 JSON 行后面跟着彩色文字);真机(修前)34 条命令里 7 条恰好一份 JSON、4 条文字和 JSON 拼在一起、22 条只有文字→ 约定落成代码:JSON 模式下 stdout 只归 `outputJSON`(空的 / 恰好一份 / 一行一份),给人看的文字走 `textf` / `textln` / `textp`(文本模式 stdout 逐字节不变,JSON 模式 stderr);命令代码里 408 处直接打印(28 个文件)全部换掉,静态守护拦回潮;没有 JSON 分支的命令按「只换输出格式、不改副作用」补上(「跑脚本看输出」的给 `{stdout, stderr, exit_code, success}`,`file upload / download` 给传输结局,`deploy run` 整条命令一份文档);顺带修掉三处旧缺陷(`snapshot take -o json` 不落盘 / `compare` 的「N 个服务」恒为 1 / `exec` 结果乱序且按字节截断)。验证 = 新 16 测(cmd/reins 297 → 313;修前的命令代码上普查两条各 69/91 红)+ 真机修前修后(132 项全过、0 红)+ 变异体 22 个全被杀 + 用例 × 30。行为变更:JSON 模式下文字从 stdout 挪到 stderr;69 个子命令在 JSON 模式下从「文字 / 没有」变成 JSON;`-o json events` 等同 `--json`、`-o json task stream` 等同 `-q`。测试 1270 → 1286(cmd/reins 297 → 313)。账目见 CHANGELOG `[未发布] — 2026-12-26 -o json` 节。
> **第五轮第三十三批(2026-12-26,未随版发布)**:清单的输出顺序每次都不一样——Relay 的 Agent 注册表是 map,`Snapshot` / `SnapshotForTenant` / `FindByTag` / `FindByTagForTenant` 按遍历序返回(`GET /api/agents` 与跟着它的 `agent list` / `inventory` / `tag list` / `topology`),每台 Agent 的 `capabilities` 按上报时的顺序存(Agent 那头也是 map 序),`batch status` / `batch watch` 的 `states` 是 map(每次轮询行序都换),智能调度同分时等于随机挑一台;CLI 自己拼输出的地方还有五处:`agent list` 文本里的标签、`inventory --format csv` 的 tags 列、`history` 的三段统计按 map 序,批量诊断 `diagnose`(连带一次性的 `health-check`)把并行结果放进 map 再按遍历序打印,`workflow run` 的变量替换按 map 序逐个替换(同一条工作流时好时坏;`deploy run` 一直是单遍)。★Go 遍历小 map 是从随机槽起绕一圈——两台 Agent 时 7/8 的次数是同一种顺序,「跑两次看着一样」不代表稳定。→ 排序落在出口:四个快照按 Agent ID 升序、注册时给 capabilities 排序(Agent 不动)、批次 states 升序、调度同分取 ID 最小的那台;CLI 五处改按名字排序 / 复用 `deploy run` 的 `substituteVars`。验证 = 新 11 测(relay 427 → 432,cmd/reins 313 → 319;修前全红)+ 真机修前修后(24 项全过、0 红;修前 `/api/agents` 60 遍里 3 遍是另一种顺序)+ 变异体 16 个全被杀 + 两包用例 × 30。行为变更:清单按 ID 升序,capabilities / 标签 / history 各段按名字排序,调度同分取最小 ID;`workflow run` 变量值里的 `${…}` 不再展开。测试 1286 → 1297。账目见 CHANGELOG `[未发布] — 2026-12-26 清单的顺序` 节。
> **第五轮第三十四批(2026-12-27,未随版发布)**:审计查询 / 导出的参数契约——控制台「审计日志」页选「全部」发的 `since=0s` 被 Relay 算成「此刻以后」(查询 `total=0`、导出 0 行;查询端点的注释与 reins-mcp 的工具说明里写的一直是「0s=不限」);`since` 写错时查询悄悄不限时间、导出悄悄按 1 小时;`since=7d` 导出实际按 1 小时(注释里写着支持);导出的 `limit` 用不查错的 `fmt.Sscanf`(`-1` 只给 1 条、`20001` 照收),查询的 `limit` 越界悄悄按 50、`offset` 非法悄悄按 0;导出忽略 `event` / `agent_id`(控制台照传);`format` 写错 / 大写悄悄按 json;被 `limit` 截断没有任何标记。→ 两个端点共用 `parseAuditSince`(Go duration / `7d` 这样的天数〔上限 100 年〕/ 毫秒时间戳;`0` / `0s` = 不限),参数写错一律 400 并说明怎么写;导出认 `event` / `agent_id`,截断时带 `X-Audit-Truncated: 1`;openapi 契约同步。验证 = 新 11 测(relay 432 → 443;修前端点级 9 个全红)+ 真机修前修后(47 项全过、0 红;修前的基线逐条成立)+ 变异体 17 个全被杀 + 新用例 × 30。行为变更:写错的参数从「悄悄按默认值」变成 400;`since=0s` 查询 = 不限、导出 `7d` = 7 天;导出的 `event` / `agent_id` 生效、`format` 不分大小写。测试 1297 → 1308。账目见 CHANGELOG `[未发布] — 2026-12-27 审计查询 / 导出的参数` 节。
> **第五轮第三十五批(2026-12-27,未随版发布)**:`GET /api/audit/query` 的单次上限 20000 条截断时留下的是**最早**的 20000 条(从文件头扫、数到第 20000 条匹配就停;审计文件旧的在前),再按新的在前分页——窗口里一超过 20000 条,最新的记录永远翻不到,应答里 `total` 就写 20000、没有任何标记(控制台「审计日志」页选「全部」第一行是很久以前的记录;reins-mcp 的「校验最近 500 条」校验的是旧记录)。钉着这条上限的用例只数了条数、没问留下的是哪一头。→ 从文件末尾往前扫、只留最新的 20000 条、扫够再碰到一条匹配就停(两条扫描路径同一个语义、逐位等价),应答多一个 `truncated`(截断时 `total` 是下限、`offset ≥ 20000` 是空页);控制台截断时给一行提示、分页条写「共 20000+ 条」(夹具多一个阶段)。验证 = 新 5 测(relay 443 → 448;修前端点级 3 个里 2 个红)+ 控制台夹具阶段(修前红)+ 真机修前修后(19 项全过、0 红;真实 Relay + 无头 Chromium,截图逐张看过)+ 变异体 12 个全被杀 + 10 条用例 × 30;基准对拍(20 万条的文件)allocs 相同、每次查询少分配 27.4 MB、纳秒在噪声里。行为变更:超过上限时可翻的是最新的 20000 条;应答多 `truncated`。测试 1308 → 1313。账目见 CHANGELOG `[未发布] — 2026-12-27 审计查询的上限` 节。
> **第五轮第三十六批(2026-12-27,未随版发布)**:控制台「审计日志」页的「SIEM 导出」走 `window.open`——不带 `limit`(一次只有默认的 1000 条)、响应头对新标签页不可见(第三十四批加的 `X-Audit-Truncated` 页面上从来没读到过;超过 1000 条时拿到的是最早的 1000 条、没有提示)、Relay 回 400 / 503 时新标签页里只有一串 JSON、Relay 不给文件名(浏览器拿地址的最后一段:没有扩展名的 `export`)。→ Relay 的导出应答带 `Content-Disposition: attachment; filename="audit-<YYYYMMDD-HHMMSS>.<ndjson|cef|log>"`(`auditExportFileName`);控制台改成 `apiFetch` 取 → blob → 隐藏的 `<a download>` 落盘,带 `limit=20000`,截断时黄色提示(文件里是最早的 20000 条)、成功时「✓ 已导出 <文件名>」、4xx / 5xx 红字「导出失败 HTTP <状态码>: <原因>」(转义),不开新标签页(提示复用第三十五批的 `#audit-note`;夹具多一个导出阶段)。验证 = 新 1 测(relay 448 → 449;修前红)+ 控制台夹具阶段(修前的 `app.js` 上红 7 条)+ 真机修前修后(11 项全过、0 红;真实 Relay + 无头 Chromium,`page.on("download")` 真的把文件下下来:修前 20050 条只下到 1000 行、文件名 `export`、无提示;修后 20000 行、`audit-<时刻>.ndjson`、有提示;截图逐张看过)+ 变异体 11 个全被杀(含控制台 8)+ 5 条用例 × 30。行为变更:导出应答多 `Content-Disposition`;控制台导出不再开新标签页、一次最多 20000 条。测试 1313 → 1314。账目见 CHANGELOG `[未发布] — 2026-12-27 控制台的「SIEM 导出」` 节。
> **第五轮第三十七批(2026-12-27,未随版发布)**:控制台「任务执行」页的「从 Agent 下载」从上线起就没成功过——按钮走 `<a href>`(更早是没写 method 的 `fetch()`),发的是 GET,而 `/api/transfer/download` 从 J2 起就是 **POST-only** 的路由:Relay 一律回 405,Chromium 把这个下载取消掉(下载栏里一条 canceled、没有文件),页面 2 秒后还写「✓ 下载已启动」;Relay 拒绝(Agent 不在线 / 路径策略 / 凭证丢了)同样看不出来。控制台的下载没进过任何真机验证(夹具只测上传)。→ 改成隐藏表单 POST 到隐藏 iframe(凭证走同源 cookie;浏览器原生流式落盘、不走 blob;文件名取 Relay 的 Content-Disposition);Relay 回 JSON 时 iframe 才会 load → 把原因写在 `#xfer-progress`(转义;被拒之后定时器不再翻成成功);顺利时只说「已交给浏览器」。路由不放开 GET(新增用例钉住 405 + `Allow: POST`)。验证 = 新 1 测(relay 449 → 450;契约钉子,修前修后都绿——红在控制台夹具的下载阶段:修前 `app.js` 上红 4 条)+ 真机修前修后(11 项全过、0 红;真 Relay + 真 Agent + 无头 Chromium:修后文本文件逐字节相同、3 MB 随机文件 sha256 相同、路径被拒 / 凭证丢了都不落盘并显示原因、审计多两条 `file_download`;修前四次点击全是 canceled + 「下载已启动」、审计零条;截图逐张看过)+ 变异体 12 个全被杀(含控制台 11、路由 1)+ 13 条用例 × 30。行为变更:无 API 变化;控制台下载改为 POST。测试 1314 → 1315。账目见 CHANGELOG `[未发布] — 2026-12-27 控制台「下载文件」` 节。
> **第五轮第三十八批(2026-12-27,未随版发布)**:上传在请求体读完之前被拒(Relay 入口的 4xx / 5xx、Agent 回 ready 不接受、没通过鉴权)时,Relay 一个字节都不读就回错误应答——net/http 在处理函数返回后最多只替它读 256 KB,多出来的还在路上时连接被带 RST 关掉:浏览器里的 XHR / fetch 只看到「网络错误」,读不到 Relay 给的状态码和原因(真机:300 KB 的文件、目标目录不存在,Chromium 里是 `net::ERR_CONNECTION_RESET`;curl 拿得到 500 的 JSON)。顺带发现控制台「上传」按钮本身是好的(真 Agent、目录存在时文件逐字节相同)——上一批边界里「上传没在真机上过」到这里补上。→ `handleTransferUpload` 外面包一层:应答 ≥ 400 且请求体没读完时,替客户端把剩下的读完再返回(字节 / 时间两个预算:64 MB / 30 秒,没通过鉴权的 1 MB / 5 秒;错误应答还在缓冲里,读完了才发出去);Agent 的拒绝给完整预算、鉴权 / 归属校验的拒绝给小预算(按出处记,不按状态码猜)。验证 = 新 4 测(relay 450 → 454;主用例修前红:5 条拒绝路径上处理函数自己读了 0 / 600 KB)+ 变异体 8 个全被杀(★「替读没有时间预算」第一遍杀不掉——测试里自己的状态码记录器没放行 `Unwrap`,读超时没设到连接上;补上之后又发现请求体写得快时字节预算先到、时间预算没被逼出来,改成每 150ms 一块才杀掉)+ 真机修前修后(7 项全过、0 红;真 Relay + 真 Agent + 无头 Chromium:修前 300 KB 被拒只有「网络错误」,修后「上传失败: agent 拒绝: 打开文件失败: …」;1 KB 与目录存在时两边相同)+ 18 条结果行(14 个上传用例,含子用例)× 30。行为变更:无 API 变化;被拒的上传在文件大于 256 KB 时也能拿到 4xx / 5xx 与原因(代价是 Relay 多读最多 64 MB / 30 秒的请求体)。测试 1315 → 1319。账目见 CHANGELOG `[未发布] — 2026-12-27 上传被拒时的应答` 节。
> **第五轮第三十九批(2026-12-27,未随版发布)**:把控制台其余入口逐个在真机上过(真 Relay + 真实 Agent + 无头 Chromium,按用户会走的路一步一步点:概览 / 任务下发 / 取消 / 批量 / 终端 / 历史 / 审计),量到六处:①「实时结果流」面板在「概览」页签——在「任务执行」里点「下发任务」当前页没有任何反馈(执行中卡片上的取消按钮尺寸是 0);②Agent 掉线后左侧一直显示它在线(`agent_offline` 帧的 `agent_id` 在顶层、页面只认 `data.agent_id`,整帧被丢;兜底轮询里 `onlineIds` 算好了从没用过);③终端按 Enter 只发文本不带换行,命令不执行、下一条粘在同一行;④终端输入被 Relay 的策略拦下(403)页面没有一句话;⑤file(读)任务的内容非 ASCII 全是乱码(`atob` 的二进制串直接当文本;UTF-8 / UTF-16 BOM / GBK 都不对);⑥取消被拒(Agent 掉线后 404)没有下文。→ 只改控制台页面(`app.js` / `index.html` 三份副本同步,Go 代码没动):结果流挪到「任务执行」的「下发任务」正下方(概览只剩运行指标与一句指路);轮询剪掉应答里没有的 Agent(应答比事件旧 / 出错时不动)、`agent_offline` 认顶层的 `agent_id`;终端的 Enter 与「发送」走同一个函数(内容 + 换行)、输入被拒时在终端里写一行红字;`decodeB64Text` 按字节解(纯 ASCII / BOM / UTF-8 / 解出替换符时按 GBK 再解);取消被拒时弹出原因。验证 = 新 1 测(布局用例,修前三份页面全红)+ 检查工具加五个阶段(新工具 + 旧 `app.js` = 13 条违规,全落在这五个阶段;新 `app.js` = 0)+ 变异体 15 个全被杀(页面三份副本一起变异)+ 真机修前修后(同一份脚本:修前 39 项过、8 项红;修后 47 项全过 0 红)+ 控制台三条用例 × 30(结果行 3 条)。行为变更:只有控制台页面(结果流换了页签、掉线的 Agent 会消失、Enter 执行命令、被拒有提示、文件内容不再乱码),没有 API 变化。测试 1319 → 1320。账目见 CHANGELOG `[未发布] — 2026-12-27 控制台六处` 节。
> **第五轮第四十批(2026-12-27,未随版发布)**:把定时任务(cron)在真机上过一遍(真 Relay + 真 Agent + 真 CLI:建规则 / 按点触发 / 禁用 / Agent 离线 / 删规则 / Relay 重启),量到几处:①排队中的任务(Agent 离线、还没投递)取消不了——取消一律先找 Agent 的连接,离线回 404,Agent 一上线照样执行;②规则删了,离线期间攒下的任务照跑;到点执行还会把已删的规则整条写回存储(下次启动复活);③`cron add -disabled` 建出来的规则没有启用入口(CLI 没有子命令、REST 一律 405、同 ID 再建 409);④`next_run` 从来没算过,`cron list` 看不出上次 / 下次运行;⑤`@every 100ms` 建得出来,实际每秒一次;另:取消不进审计、删不存在的规则 admin 回 200。→ 存储加 `CancelIfPending`(bbolt / 内存:原子 CAS pending → cancelled,与投递前的 CAS 抢同一个前置状态),`POST /api/tasks/cancel` 先走它、在途任务照旧转发,两条路都记 `task_cancelled`;删规则把它攒下的排队任务一并作废(应答带 `cancelled_pending`),删不存在的回 404;到点执行建任务与写 last_run 都拿锁确认规则还在;新端点 `POST /api/crons/{id}/enable` 与 `/disable`(与新建规则同一道闸:归属 / 角色 / 命令策略;审计 `cron_enabled` / `cron_disabled`);CLI `cron enable|disable`、`cron list` 多 LAST RUN / NEXT RUN 两列;`@every` 不足 1 秒回 400。验证 = 新 27 测(relay 18〔接口 13 + 调度器 5〕+ cmd/reins 6 + taskstore 3;只用到既有接口的 18 条原样放到修前代码上全红)+ 变异体 30 个全被杀(relay 19 / 存储 4 / CLI 7)+ 真机同一份脚本修前 26 项过、29 项红 → 修后 55 项全过 0 红(各 27 条记录)+ 稳定性 20 条 × 30。行为变更:两个新端点;删规则撤回排队任务、不存在的回 404;排队中的任务不经 Agent 作废;审计多三种事件;`cron list` 多两列;`@every` 不足 1 秒拒绝。Agent 离线时规则照常攒任务、上线全部补跑(at-least-once 的既有语义)——策略,留给所有者。测试 1320 → 1347。账目见 CHANGELOG `[未发布] — 2026-12-27 定时任务与排队中的任务` 节。
> **第五轮第四十一批(2026-12-27,未随版发布)**:任务与结果的大小上限。真机上量到(修前 = 578b338):一条 stdout 约 40 MiB 的 `powershell` 命令——Agent 把整个输出放进结果帧,超过 Relay 读 Agent 一帧的上限(32 MiB),Relay 断开这条连接;结果丢了、任务停在 acknowledged;reaper 5 分钟后回退重投,Agent 命中幂等缓存、不再执行、把同一份超大结果再发一次,又断——观察 28 分钟:reaper 回退 5 次(每约 5 分钟一次)、重投 4 次、连接断开 5 次,第 1575 秒(约 26 分钟)转 failed——命令只执行过 1 次。反方向:任务体超过 32 MiB 的帧发给 Agent,Agent 那头断。Relay 的各入口对任务体大小都没有闸(17 MiB 的载荷都是 202 / 201,离线照样排队);定时规则的请求体读满 1 MiB 截断之后按「解析失败」回 400;执行器进程打印多少结果里就留多少。→ 执行器采集封顶(stdout / stderr 各 8 MiB,保留开头,末尾一行说明);`TaskResult` 多 `truncated` / `stdout_bytes` / `stderr_bytes`;Agent 发送前的最后一道闸(结果帧 24 MiB:先砍 stdout、再砍 stderr、最后放弃结构化数据并改成失败);Relay 各入口任务体 > 16 MiB 回 413(落盘 / 排队之前;审计 `task_oversized`),投递兜底转 failed(留 4 KiB 余量,入口收下的不翻账),到点回调不建任务;定时规则请求体上限 1 MiB → 413;两头读上限的断连各多一行说明(旧版对端 → 升级)。验证 = 新 33 测(relay 9 + agent 10 + executors 14〔sh 路径 3 条只在 Linux / macOS 编译〕;只用到既有接口的 9 条原样放到修前代码上全红)+ 变异体 57 个全被杀(relay 19 / agent 19 / executors 19)+ 真机同一份脚本修前 10 项过、23 项红 → 修后 33 项全过 0 红(记录 5 / 4 条)+ 稳定性 30 条。行为变更:超大的任务 202 / 201 → 413、定时规则请求体 > 1 MiB 400 → 413、排队的超大任务投递时转 failed、超长的 stdout / stderr 只留开头 8 MiB、结果多三个字段、审计多 `task_oversized`。上限的数是常量(留给所有者);两端都要升级才生效。测试 1347 → 1380。账目见 CHANGELOG `[未发布] — 2026-12-27 任务与结果的大小上限` 节。
> **第五轮第四十二批(2026-12-27,未随版发布)**:Secret 与脚本库的输入校验;定时规则的 Go SDK / MCP 补齐。来处是第四十一批做真机扫描时顺带量到的两个面(Secret 与脚本库,当时只记了没修),加上第四十批留下的欠账(定时规则的启用 / 禁用在 REST 与 CLI 有了,Go SDK 与 Go 版 MCP 服务器一直只有 list / add / delete)。真机上量到(修前 = 第四十一批合并之后的主线,真 Relay + 真 Agent + 真 `reins-mcp`):①Secret 的一次性默认值跟着 ttl 翻转——只给 `ttl` 不给 `one_time`,凭据变成可重复读的;显式 `one_time:false` 又被改成一次性(想存一条可复用的凭据,读一次就没了);②`ttl` 给负数或溢出的数照样 201(溢出的应答里 ttl 是负数);③请求体不设上限;④应答里说「任务 payload 中用 secret_ref 引用」,可没有任何环节会替换它(照着做,任务原样执行、凭据纹丝不动);⑤脚本库的名字只拦路径穿越——`.`、空格、控制字符、`< > | ? * "` 落到写文件那一步才出错(500,是 I/O 出错不是参数不对),Windows 设备名、冒号(NTFS 备用数据流:内容藏在流里、列表里多一个 0 字节的文件)、结尾的点或空格照收;⑥脚本大小没有上限。→ Secret 的 `one_time` 改成指针(不给 = 一次性,与 ttl 无关;显式 false 照办)、`ttl` 负数 / 溢出 400、请求体 64 KiB → 413、应答与包注释改实;脚本库的名字校验加「哪个平台上都建得出来」这一道(400;不是白名单,中文 / 空格 / 括号照常可用)、脚本 8 MiB → 413(请求体按上限截着读)、列表跳过 `Info()` 拿不到信息的条目(修前 nil 解引用 panic;只在 Unix 上走得到);Go SDK 的 `CronRule` 补六个字段、新增 `AddDisabled` / `Enable` / `Disable` / `DeleteWithResult`,`Add()` 的请求体单独定义(把 `CronRule` 当请求体发的话,补上的 `enabled` 零值会让 Relay 把每条规则都建成禁用——对着真 Relay 钉住);MCP 多 `reins_cron_enable` / `reins_cron_disable`(14 → 16 个工具),`reins_cron_delete` 的应答带作废的排队任务条数。验证 = 新 18 测(relay 10 + client 3 + cmd/reins-mcp 5;只用到既有接口的 6 条原样放到修前代码上全红,另 2 条对照修前修后都绿)+ 变异体 45 个全被杀(relay 24 / client 13 / reins-mcp 8)+ 真机同一份脚本修前 50 项过、38 项红 → 修后 88 项全过 0 红(各 11 条记录)+ 稳定性 18 条 × 30。行为变更:Secret 只给 `ttl` 的现在是一次性的、显式 `one_time:false` 照办、`ttl` 负数 / 溢出 400、请求体超 64 KiB 413、应答的 `message` 改了;脚本名不合法 400(此前 500 或照收)、脚本超 8 MiB 413;MCP 多两个工具、`reins_cron_delete` 的应答从 `"ok"` 变成带 `deleted` 与 `cancelled_pending` 的对象。`secret_ref` 的自动替换没做、上限的数是常量、Secret 没有个数配额(留给所有者)。测试 1380 → 1398。账目见 CHANGELOG `[未发布] — 2026-12-27 Secret 与脚本库的输入校验` 节。
> **第五轮第四十三批(2026-12-27,未随版发布)**:webhook 告警——按各家机器人的格式发、发不出去看得见、每个地址一条队列。来处:webhook 从 2026-09-14 起文档写着「支持 Slack / 钉钉 / 企业微信、5 类事件全接线」,这一批先在真机上过一遍(修前 = 第四十二批合并之后的主线,真 Relay + 真 Agent,接收端按三家公开文档写的必填字段验收)。量到:①文档说支持三家,实际只发通用 JSON(`source / event / timestamp / data`)——三家的机器人各有必填字段,收到的是拒收;②发不出去只在 Debug 里说一句(默认级别看不见),`/api/metrics` 与 `/metrics` 没有 webhook 的计数;启动日志只说「已启用 count=N」,写坏的地址也算在 N 里;③40 条告警同时来就是 40 个请求同时压出去(聊天机器人都限流);④Agent 离线通知里 hostname 恒为空;⑤任务失败通知只有一句 Error(真机上是「exit exit status 1」,看不出为什么失败);⑥Debug 日志把整个地址写出来(三家的地址里都带着 token);⑦通知里的文字在 500 字节处按字节切,会切坏汉字(包内用例复现;真机上的失败原因都不到 500 字节,没撞到)。→ 每一项地址可带 `slack=` / `dingtalk=` / `wecom=` / `json=` 前缀,不带按主机名认(三家固定域名),认不出的仍是通用 JSON;文本是一行「[reins] 事件名 k=v(时间)」(钉钉 / 企业微信的关键词填 `reins`);启动时逐条校验、写坏的点名并忽略;HTTP ≥ 400 / 连不上 / 钉钉企业微信 errcode ≠ 0 都算没发成功——记 `webhook_failed`、每个地址每分钟至多一条 WARN(带指纹与原因),新增 `webhook_sent_total` / `webhook_failed_total` / `webhook_dropped_total`;每个地址一条队列(同一地址先来后到,地址之间互不拖延,满了 1024 条丢最旧)、同一个地址同一时刻只有一个请求;钉钉 / 企业微信两家每个机器人每分钟 20 条——同一地址两次发送间隔不足 3 秒就等;离线通知带注册上来的主机名;任务失败通知带 `exit_code` 与 `stderr_tail`(末尾 500 字节,不切坏字);日志里只写主机名与指纹。验证 = 新 18 测(relay 492 → 510;只用到既有接口的 9 条原样放到修前代码上全红)+ 变异体 52 个全被杀 + 真机同一份脚本修前 6 项过、16 项红 → 修后 22 项全过 0 红(各 17 条记录)+ 稳定性 18 条 × 30。★第一版是全局一个队列,包内用例全绿,真机上量到队头阻塞(慢地址每条压 1.5 秒,40 条把后面的离线通知挡了一分多钟)——改成每个地址一条;★改成之后的第一版把「队列空不空」与「取下一条」分在两段临界区里,关队列的瞬间取到空切片——本机 Windows 上稳定性 × 30 与 `-race` 全绿,Linux 的 CI 一跑就 panic(所有访问都在锁里,竞态检测器报不了)→ 挪进同一段临界区,补一条挤窗口的回归用例(排几条、发到一半就关,重复 1500 轮;旧写法做成变异体 6 次全杀)。行为变更:主机名是三家的地址现在按那家的格式发(此前通用 JSON、被拒);钉钉 / 企业微信地址每 3 秒至多一条(积压的晚到,不丢);`task_failed` 多 `exit_code` / `stderr_tail`,`agent_offline` 的 `hostname` 有值;Debug 日志不再输出地址。没有签名、没有重试、没有「恢复上线」事件;容量 1024 与 3 秒是常量(留给所有者)。测试 1398 → 1416。账目见 CHANGELOG `[未发布] — 2026-12-27 Webhook 告警` 节。
| 项目 | 数值 |
|------|------|
| Go 文件 | 448 |
| 代码行 | 44,400+(非测试 .go,`wc -l`,2026-12-28 实测;此前的 12-27 的 44,000+、43,700+、43,300+、42,900+、42,800+、42,700+、12-26 的 42,600+、42,100+、41,800+、41,700+、41,400+、41,300+、41,100+、41,000+、40,900+、40,800+、40,600+、40,500+、40,000+、39,700+、39,500+、39,200+、12-23 的 38,600+、同日早些时候的 38,100+、12-22 的 37,800+、37,300+、36,800+、36,700+、2026-12-21 的 36,200+、2026-12-18 的 34,900+ 是旧口径) |
| Go 包 | 7 核心包(relay/agent/cmd/client/proto/console/executors) |
| 测试用例 | 1416(函数口径,门禁/徽章同源;运行口径 Windows 1400 PASS + 4 SKIP、Linux 1367 PASS + 24 SKIP〔PowerShell 依赖 / 要 /proc 的用例〕——Windows 2026-12-27 实测;Linux 这一批是按对账规则推算的,WSL 卡住没实测,以 CI 为准) |
| 基准测试 | 37 |
| CLI 命令 | 50+ |
| API 端点 | 40+ |
| 任务类型 | 9 |
| 基础设施产物 | 10+(Docker×2/Helm/OpenAPI/goreleaser/CI/systemd/golangci) |
| 神级提升 | 50+ |

---

## 模块完成度(v5.0.0)

每个核心包的功能完成度与成熟度。✅ 生产就绪 / 🟡 骨架/接口先行 / ⏳ 预留未实现。

| 模块 | 完成度 | 关键能力 | 状态 |
|------|--------|----------|------|
| **relay** 路由层 | 95% | 42 REST 端点 + SSE 事件流 + 鉴权链 | ✅ |
| **relay** 可观测性 | 90% | /api/metrics(JSON)+ /metrics(Prom)+ xfer 传输指标(M1)+ pprof + webhook 告警 5 事件全接线[2026-09-14];webhook 按各家格式发 / 失败可见(三个计数 + 每地址每分钟一条 WARN)/ 每地址队列与钉钉企业微信限速[2026-12-27] | ✅ |
| **relay** 任务投递 | 95% | WS 转发 + CAS 存储 + Reaper 超时回收 + 智能调度(monitor 采样负载回流评分,TTL 过期回 0)[2026-09-14];任务体大小闸(序列化后 > 16 MiB 的在各入口回 413、投递兜底转 failed、到点不建任务)[2026-12-27] | ✅ |
| **relay** 批量分发 | 95% | 一对多 + 聚合 + 指数退避重试 + 实时进度 + REST 异步端点(POST /api/batch + SSE 进度) [round 8+2026-08-18] | ✅ |
| **relay** DAG 编排 | 95% | POST /api/dag 提交(Validate+逐节点策略校验)+ GET 列表/逐节点状态快照;节点=agent_id/tag 扇出投递+终态轮询;失败级联跳过对下游零投递 [v4.6.0] | ✅ |
| **relay** 多租户 | 90% | 组织/角色策略/配额/隔离过滤 + bbolt 持久化(tenants bucket,重启恢复) + authorize 接入 OrgEnabled fail-closed [2026-08-18] | ✅ |
| **relay** 安全层 | 90% | mTLS + 内置 CA + CRL + 命令策略黑名单(离线缓存路径同拦,P1-7[2026-09-14]) + Secret 管理 + 注册自报字段收敛(能力白名单 / 去控制字符 / 直连地址形态)+ 定时规则落库前校验(ID / 表达式 / 重复 409)[2026-12-18];Secret 与脚本库的输入校验(`one_time` 默认一次性、`ttl` 范围 → 400;请求体上限 64 KiB / 8 MiB → 413;脚本名要哪个平台都建得出来 → 400)[2026-12-27] | ✅ |
| **relay** 审计 | 95% | hash chain 防篡改 + 异步落盘 + SIEM 导出 [round 6] | ✅ |
| **relay** 水平扩展 | 10% | 只有 TaskStore interface 与 Agent 的备用 Relay 列表;Redis 后端 / 事件联邦没有实现(草稿在 v4.2 删除) | ⚪ 没有实现 |
| **agent** 执行器 | 90% | 9 类任务(PS/script/file/screenshot/browse/guiclick/update/power/monitor);路径策略先解析「已存在的最近一级上级目录」再查黑 / 白名单(上级目录是符号链接 / junction 时新文件不再落到允许根之外)[2026-12-18];powershell / script 的 stdout 按块实时外送(旁路:结果字节不变、`Write` 里不外送、待送封顶 64KB 丢最旧、收尾有 2 秒预算),超时 / 取消按 ctx 如实报告(此前 Windows 上一律是「exit exit status 1」)[2026-12-21] | ✅ |
| **agent** 连接管理 | 95% | 反向 WS + 断线重连 + 心跳 + 主从双 Agent + 死连接 watchdog(S1)+ 孤儿分片 sweep(S3)+ **自动更新轮询**(auto_update/download_url,复用健康回滚安全网)[2026-09-17];结果帧发送前的大小闸(24 MiB,`fitResult`)+ 读上限两头各一行说明日志[2026-12-27] | ✅ |
| **agent** 文件传输 | 95% | 并发分片 + 断点续传 + path 互斥(R1)+ 已满快路径(R2)+ 流式低内存(R3)+ 能力协商(S4)+ per-chunk SHA256 收完即校验(损坏当场删 .part 拒绝)[2026-09-13] + **内网直连监听**(xfer_listen/自签 TLS/票据一次性+data_token/悬空会话 2min 清扫)[2026-09-16] + 畸形摘要不 panic(失败后路径与会话释放)、比声明大的 .part 丢弃重传、Relay 入口校验 `?sha256=`[2026-12-18] | ✅ |
| **agent** Linux | 85% | script lang=sh + monitor /proc + CLI 运维命令按目标平台双方言(logs / service / proc / sync / snapshot / watch——2026-12-21 之前「方言化全覆盖」的说法不实:`logs read / list / search` 发的是 powershell 任务、`watch add` 只会建 PowerShell 规则、快照的表头被算成服务;net / find / config / sysinfo / diagnose / compare 只迁了参数解析,拼串未收;workflow / playbook / exec 为用户内容型)+ 三平台编译门禁(P1-4 七步);Linux 真实 Agent 端到端(WSL2/Ubuntu 24.04,systemd,脚本经 dash):端到端 62 项全过;更早的全链路验证 2026-10-27(agent list 显 linux/amd64 且 caps 正确裁剪/script lang=sh 实跑/sysinfo /proc 方言;改进项已修:v4.9.1 task run 按 agent os 自动选 lang+新增 -lang flag) | ✅ |
| **cmd** CLI | 90% | 51 命令 + 流式(`task stream` 原样实时打印 stdout,`logs tail` 走流式端点、`--filter` 在 CLI 侧按行过滤、Ctrl+C 取消远端任务)+ TUI + 退出码体系;运维命令(service / proc / logs / sync / snapshot / watch / tag 与 net / find / config)的参数解析统一 `parseArgs`、按目标平台双方言、失败如实报告并按约定给退出码、服务名 / 进程名按字面量匹配[2026-12-21];其余命令(exec / deploy / diagnose / multi_agent / rescue / update / power / monitor / file / sysinfo)仍是旧解析 | ✅ |
| **client** SDK | 88% | 45+ 方法 + Update 服务(List/Latest/Push/DownloadStream)+Version() [2026-10-23] + 流式(`StreamExec` 收得到 stdout 块:step=`proto.StepStdout`)+ 工具发现;定时规则补齐(`CronRule` 多六个字段、`AddDisabled` / `Enable` / `Disable` / `DeleteWithResult`;`Add()` 的请求体单独定义)[2026-12-27] | ✅ |
| **proto** 协议 | 95% | Envelope + 30 消息 + 二进制帧 + tunnel;`TaskResult` 的截断字段(`truncated` / `stdout_bytes` / `stderr_bytes`)[2026-12-27] | ✅ |
| **console** Web | 80% | 反向代理 + 内嵌前端 + 实时事件;动态插值全转义、图片只放行内嵌位图、监听器随 SSE 重连重挂(`relay/testdata/console_harness.js` 守着)[2026-12-18];执行中的卡片有实时输出框(只留最后 32K 字符、自动滚到底),结果与实时输出里的 CLIXML 块解码成报错文本[2026-12-21];没有 CSP、index.html 仍有静态内联事件处理器 | 🟡 |
| **executors** | 90% | 8 执行器实现 + 跨平台;PowerShell / script 的 stdout 分块外送(`stdoutTee`)[2026-12-21];PowerShell 内联命令走 stdin + 包装脚本(语法预检与提示、受约束语言模式回落、顶层 return 走老方式)[2026-12-23];stdout / stderr 采集封顶各 8 MiB(`cappedBuffer`、带上限的 `stdoutTee`,末尾说明 + `truncated` / `*_bytes`)[2026-12-27] | ✅ |
| **internal/dagflow** | 95% | DAG 编排核心(Validate 图校验+Run 并发上限调度+失败级联+软依赖,串行模式启动序列完全确定) | ✅ v4.6.0 已接 relay 编排端点+CLI dag 子命令 |

**安全假设(显式)**:
- 单 Relay 为默认(水平扩展需 Redis 共享状态:接口已留,实现没有)。
- Agent 默认 Windows(Linux 预留,部分执行器跨平台)。
- 命令策略默认黑名单 best-effort(可绕过);可选 allow-only 白名单(Relay -policy-allow / Agent policy_allow,交集语义黑名单兜底)。
- 传输 Complete 终态帧 at-least-once(resultQueue 补发);progress/终端输出 best-effort(录屏兜底)。

---

## 测试覆盖(v5.0.0,2026-12-21 复测)

1416 测试函数(grep `^func Test` 全仓口径,check-docs 门禁与 README 徽章同源)+ 37 基准;运行口径 `go test ./... -count=1` 17 包全绿——Windows 1400 PASS + 4 SKIP(`TestScriptNonWindowsGuard` 非 Windows 守卫、`TestSnapshotShDoesNotListItsOwnPipeline` 与 `TestChunkWorkspaceProbeShFollowsParentChain`〔要 /proc,仅 Linux〕、`TestSDKSysinfoShScriptRunsOnThisHost`〔要真实的 /proc,仅非 Windows;MSYS 的 /proc 是模拟的〕),Linux 1367 PASS + 24 SKIP(executors 的 7 个 PowerShell / ps1 依赖用例〔既有〕+ 第五轮第七批的 17 条要真 `powershell.exe` 的用例;★第七 ~ 四十三批的 Linux 数是按同一套规则推算的——开发机 WSL 卡死,没在本地实测,以 PR 的 CI〔ubuntu、`go test -race`〕全绿为准)。函数口径与运行口径的差 = 平台构建标签孪生文件 + TestMain 助手行 − 3 个 fuzz 目标(`FuzzParseBinaryFrame` / `FuzzParseTunnelFrame` / `FuzzEnvelopeDecode` 以种子语料当普通用例跑,`^func Test` 数不到)。Windows 上不编译 14 个(`//go:build linux` monitor_procfs 3、`!windows` job_unix 2 + exitresult_unix 2 + stream_unix 1 + policy_deny_unix 1 + logs_tail_real_unix 2 + output_cap_unix 3),Linux 上不编译 27 个(job_windows 2、exitresult_windows 2、stream_windows 1、config_set_windows 1、logs_tail_real_windows 2、ops_ps_real_windows 2、snapshot_windows 1、remote_quoting_windows 3、bracket_paths_windows 1、chunked_remote_windows 4、rescue_scripts_windows 1、output_cap_windows 7):Windows 1416 − 14 − 1 + 3 = 1404(1400 PASS + 4 SKIP),Linux 1416 − 27 − 1 + 3 = 1391(1367 PASS + 24 SKIP,推算)(2026-12-21 ~ 22 用 `go list -test` 按 GOOS 取参与编译的测试文件逐包对账:「编译的测试函数 + fuzz 目标」与运行数每个包都相等,只有 proto 运行 49 > 函数 46——差的正是那 3 个 fuzz 目标)。★门禁数的是全部 `^func Test` 行,**含 `TestMain`**;自己的计数脚本若扣掉 `TestMain` 就会比门禁少 1——第四轮先按 764 写进了五份文档,被 `check-docs.sh` 拦下(实测 765)。按包分布与重点验证场景:

| 包 | 测试数 | _test 文件 | 重点场景 |
|----|--------|--------|----------|
| **relay** | 510 | 90 | 多客户端路由/断线重连/心跳[round2];6 类执行器[round3];console 转发[round4];mTLS 双向认证[round5];审计查询/导出[round6];多租户隔离[round7];批量分发/重试/进度[round8];SecretStore(TTL/一次性/并发防重放)/ScriptLibrary(路径穿越拒绝)/buffer_pool/审计错误路径/Prom 命名空间一致性[round9-10];transfer upload sha256 透传 E2E(真 WS fake Agent 全链路)[2026-09-13];webhook 收口(5 事件接线)+离线缓存策略绕过回归(P1-7)+tls_watcher+智能调度负载接线[2026-09-14];审计 JSON 查询端点(过滤/分页/hash chain 透出)+单遍扫描等价性 9 组[2026-11-13/14];9 基准热路径环回(事件丢失即 Fatal)[2026-11-14];凭据绑定身份 / Agent 归属绑定 / 对象级授权全覆盖(SSE·数据面·脚本库·Secret·批量·更新包·离线缓存——验收锚在加固前代码上 19 红)[2026-11-24/29];第三轮加固 18:注册自报字段收敛(公开部署 Token 带 HTML 能力 / ESC 主机名注册)、`/install.ps1` 单引号烘焙与 Host 校验(13 种非法 Host)、bootstrap 参数、上传摘要校验全链路(5 种畸形摘要 Agent 收不到 init)、cron 规则(不带 enabled 即启用并在 3 秒内触发 / 重复 ID 409)、流式端点审计·离线排队·viewer·快结果不漏、控制台三份拷贝逐字节一致 + 核对脚本(原版 101 条违规)、OpenAPI 契约对账(路径键不重复 + 注册的 /api 路由双向对账;在基线契约上报 3 类问题)[2026-12-18];第四轮 4:stdout 块透传(原样 / 按序 / 全在 task_result 之前,并扇出到控制台事件流)、事件总线丢弃日志限速、审计日志关闭与并发 Log(`-race` 下复现)[2026-12-21];第五轮第二批 27:被拒的任务有空位就补投 / 没信号也退避重试且不成风暴 / 拒收不耗尽投递次数 / 一次投递记一次 Attempt / 在途回到 0 / 选最闲的不被历史带偏 / 抢在收尾前的回帧不被盖掉(接缝挡住收尾) / 并发投递后到的视为已投递 / 取消释放在途并腾位置 / 重连全量补投 / 结果不抢刚提交的 / 探测只补一个 / 在途在写帧之前加 / 结果与取消只减一次(存储装饰器排出先后) / 过不了闸的不挡后面的 / 输掉竞争不白扔凭据 / 帧写不出去就停并退避再探 / 超次数的不挡后面的 / 中央闸判据七种情形;调度表 7(假定时器);第五轮第三批 21:同 ID 并发提交只有一个成功(普通 / 跨租户 / 流式与普通抢同一个 ID / 离线排队)、cron 任务同一秒两次触发是两条任务、同时提交 40 个电源操作是 40 个任务、纳秒戳钉住不动时电源 / cron / 脚本库 / 更新撞号不覆盖、各入口都经过 `uniqueNano`、随机后缀不是时钟位、其余 ID(批量作业 / DAG 作业 / shell 会话 / 上传与下载的兜底 `transfer_id`)里的号来自 `uniqueNano`、cron 规则不带 id 时是纳秒戳且并发同一个规则 ID 只有一个成功(cron 引擎只登记一条)、同步批量里有目标任务建不出来时那台不投 / 不记提交 / 不写审计、自动版本号同一秒先后 / 并发上传不重名且内容与 SHA256 各对各的、只剩旁车的名字也跳过、显式版本号同名仍覆盖[2026-12-22];第五轮第五批 20:传输与隧道的通道登记表(同 ID 的上传 / 下载回 409 且先到的下载拿到完整内容 / 并发同 ID 下载只有一个进行 / 轮询开始前 Agent 发来的数据不丢 / 在用时再开 409 且原来的流照常 / 第二个轮询 409 且第一个照常 / 轮询没开过或已关掉的隧道 404、关隧道后在用的流结束、ID 可再开 / 往不存在的隧道发数据 404 / 有人在读的隧道过了好几个期限也不关〔端到端〕+ 到期检查到点时发现有人在读也不关〔直接调〕/ 最后一条轮询流走了之后到期关掉 / 开成功后一直没人轮询到期关并通知 Agent / 没人在读时的大量帧不挡这台 Agent 的其它消息〔新生命周期的锁定,修前也绿〕/ 轮询流断开后 Agent 的帧不挡这台 Agent 的其它消息〔同上〕/ 有消费者时缓冲满了按背压等、消费者走了等着的帧不再等〔直接对会话验,红在头一版实现上〕/ Agent 断线后下载与轮询立即结束、上传 / 下载 / 开隧道在回 ready 之前断线各回 502、上传在校验结果回来之前断线回 502)[2026-12-23];第五轮第九批 3:update 任务的下载地址(伪造 Host / X-Forwarded-Host 的操作员请求进不了 download_url / 拼不出 Agent 连得上的地址降级内联 / ExternalURL 优先、没配按连接地址 / 连接地址只取连接自己的 Host、TLS 与反代头定协议)[2026-12-24];第五轮第十一批 3:上传中断的取消信令带 `keep_partial`、用单独的 ctx 写(五次连发都要送到)/ 下载被客户端掐断后发取消、记失败不记成功 / 空文件的下载记成功[2026-12-24];第五轮第十二批 1:上传 / 下载两条路径按 Agent 拒绝的种类回状态码(403 / 409 / 404 / 500 / 400;旧 Agent 按原因认;原因与种类对不上时以种类为准)[2026-12-24];第五轮第十六批 3:整文件下载的应答头带文件大小(整文件带、分片不带)/ Agent 在下载途中断线时客户端读到的是错误(修前应答正常收尾——按「读完了」收场;中断的记账照旧)/ 处理函数写了一部分之后掐断应答,HTTP/2 的客户端同样读到错误(前提,不看 Relay)[2026-12-25];第五轮第十八批 6:Relay 放弃一次传输时发取消让 Agent 收尾(续传跳字节失败——请求体比偏移短 / 跳到一半流断 / 等 ready 超时 / 等 ready 时客户端走了 / 数据帧写不出去与 isLast 写不出去〔用总超时造〕;下载的等 ready 超时、等 ready 时客户端走了〔修前干等到超时〕;取消带 keep_partial;第十一批那处并进同一个函数;变异体 11 个全被杀)[2026-12-25];第五轮第二十批 3:等不到隧道的 ready(超时 / 客户端中途走了)通知 Agent 关隧道、之后同一个 ID 能再开;等 ready 的上限比 Agent 拨号的上限长)[2026-12-25];第五轮第二十一批 2:Agent 发来 tunnel_close——轮询流立刻结束、同一个 ID 能再开 / 控制台流式发数据途中隧道关了——转发停下、回 404 带已转交字节数〔打开 HTTP 全双工〕)[2026-12-25];第五轮第二十四批 1:编排状态快照是自洽的(收尾把回填和结果放在同一把锁里一起落地 / 状态端点一次锁里取节点 + 结果、「已结束」以结果在不在为准;变异体 3 个各跑 10 遍全被杀);第五轮第三十一批 8:批次进度按任务的执行结果计数(投递成功只记 executing、结果回流才定成败;等结果有上限;取消 / 重复结果 / 结果抢在投递返回之前;变异体 14 个〔13 杀 1 等价〕);第五轮第三十三批 5:清单的顺序(两个快照与按标签查找都按 Agent ID 升序、每轮换一种乱序 / 注册时 capabilities 排序 / `/api/agents` 的行序与 capabilities 升序 / 批次 states 升序 / 调度同分取 ID 最小;变异体 8 个全被杀);第五轮第三十四批 11:审计查询 / 导出的参数契约(两个端点共用 since 解析〔`0s` = 不限、认 `7d`、写错 400〕/ 查询 limit·offset 校验 / 导出 limit·format 校验、认 event·agent_id、截断头;变异体 17 个全被杀);第五轮第三十五批 5:审计查询的上限(超过 20000 条时留下的是最新的那些、`truncated` 标记、过滤之后判截断、同一毫秒保持文件顺序;控制台夹具的截断阶段;变异体 12 个全被杀,含控制台 4);第五轮第三十六批 1:控制台「SIEM 导出」(导出应答带文件名;控制台 fetch 落盘 + 截断 / 成功 / 失败提示,不开新标签页;夹具的导出阶段;变异体 11 个全被杀,含控制台 8);第五轮第三十七批 1:下载路由的 method 契约(GET → 405 + Allow: POST;控制台「下载文件」改成表单 POST;夹具的下载阶段;变异体 12 个全被杀,含控制台 11 + 路由 1);第五轮第三十八批 4:上传被拒后替读请求体(字节 / 时间预算、鉴权 / 归属校验的拒绝小预算;变异体 8 个全被杀);第五轮第三十九批 1:控制台布局用例(结果流在任务执行页;检查工具加五个阶段;变异体 15 个全被杀);第五轮第四十批 18:定时任务与排队中的任务(接口 13 + 调度器 5;变异体 19 个全被杀);第五轮第四十一批 9:任务与结果的大小上限(离线不排队 / 在线不投出 / 各入口逐个 413〔单发·流式·同步批量·异步批量·编排·定时规则·脚本库运行〕/ 启用规则 / 排队的转 failed 且不动终态 / 没开持久化也不写进连接 / 到点不建任务 / 入口收下的投递不翻账 / 旧 Agent 的超大帧有说明日志;变异体 19 个全被杀);第五轮第四十二批 10:Secret 与脚本库的输入校验(一次性的默认值与 ttl 无关 / ttl 负数与溢出 400 / 请求体 64 KiB 413 / 应答不提 secret_ref / 审计只记 ref 不记值〔对照〕/ 脚本名:上传 28 种建不出来的名字 400 且不落盘、其中 10 种去读 / 删 / 运行也是 400,能用的 10 种照常〔对照〕/ 脚本 8 MiB 413 且请求体按上限截着读 / 列表跳过 `Info()` 失败的条目;Go SDK 的定时规则对着真 Relay——补了 `enabled` 的 `CronRule` 当请求体发会把规则建成禁用;变异体 24 个全被杀);第五轮第四十三批 18:webhook 告警(三种格式前缀 + 按主机名认 / 启动时点名写坏的地址 / HTTP ≥ 400 与 errcode ≠ 0 记失败 + WARN 带指纹不含 token / 40 条告警同一时刻只有一个请求且一条不丢 / 慢地址不挡别的地址 / 钉钉企业微信两次发送间隔 ≥ 3 秒、Slack 与通用 JSON 不等 / 队列满了丢最旧 / 正文一行「[reins] 事件名 k=v」/ stderr 末尾 500 字节不切坏字 / 日志闸每分钟一条并攒次数 / Prometheus 三行 / 注册表 `Hostname()` / 发到一半关队列不 panic〔Linux 的 CI 上抓到的:查空与取下一条分在两段临界区〕;变异体 52 个全被杀)[2026-12-27] |
| **agent** | 237 | 46 | 连接主循环/文件传输(续传+hash)/shell 会话/录屏/自更新/健康自检/可靠性(path互斥/已满快路径/sweep/watchdog);rQueue 可靠投递(FIFO/flushTo 写失败保留、队首连续 10 次发不出去才丢;drain 只有测试在用)[round9];单片 SHA 校验防线(匹配成功 rename/不匹配删 .part 防续传死循环)[2026-09-13];传输完整性(短摘要在完成路径 / 快路径都不 panic 且路径与会话释放、同路径立刻可重传 / 过大 .part 丢弃 / 等大 .part 快路径回归 / 自更新执行器短摘要)+ 能力标记逐项过 proto 白名单的来回绊线[2026-12-18];第五轮第五批 3:隧道会话登记(同一个 `tunnel_id` 开第二次被拒、不再拨连接、不顶掉第一条 / ready 刚发出去就到的数据写到远端 / 登记的「不存在才登记」兜底与 cancel 配置〔直接调〕)[2026-12-23];第五轮第六批 11:Agent 控制面(执行器 panic 转失败结果、票据信令校验与隔离、会话先读完再 Exit / 重复 ID 拒绝 / ID 校验、数据连接写协程与重连退避、取消句柄按条摘、`lastInput` 加锁)[2026-12-23];第五轮第八批 16:配置里的时长写法(纳秒整数 / 带单位的串 / 写错的串点名 / 存回仍是整数)、服务模式把危险的值收回安全范围(心跳过短 / 自动更新过短 / 合法配置原样)、服务管理命令按配置里的角色找服务(三种角色 / 没有配置文件 / 显式 service_name)、注册(URL 非法不 panic / 有自己的超时 / CA 解析不出证书要报错 / 失败不落盘 / 续签失败磁盘上一样不动)、服务模式注册失败的重试(Relay 一直 500 就一直试 / 前几次失败后恢复 / Relay 明确拒绝只试一次)、配置文件整份写、结果队列(队首连着 10 次发不出去才丢、每条各算各的)、故障切换不改写配置、TunnelReady 回调读写同步[2026-12-24];第五轮第九批 17:下载凭证只发 Relay 自己的地址(同源原样用 / 别的主机按 relay_url 重拼 / 明文同主机也拒 / 不知道自己的 Relay 时拒 / 没凭证不限)、download 模式从自己的 Relay 取(别的主机收不到请求与 token)、下载大小上限(给了 Content-Length / 没给按实际字节数拦且读够就停)、自动更新等推送式更新让出暂存文件、看门狗(查不到状态不 sc 不回滚 / 查得到照常救援与回滚 / 回滚换不进去把二进制还回去 / 状态文件的次数累加与历史不冲 / `sc.exe query` 输出解析)、健康回滚(正常 / 没有 .bak 不动 / 换不进去还回去 / 改名被拒按字节拷回去)、`.bak` 原子写、落位失败旧版本归位[2026-12-24];第五轮第十批 3:文件传输会话拒绝重复的 transferID(下载方向旧会话原样还在并照常传完、传完后 ID 能再用 / 上传方向换路径也拒、旧会话结束时路径放掉 / 被拒的 init 不把 ID 一直占着)[2026-12-24];第五轮第十一批 12:直连下载超时先停流、等它退出、掐断连接(客户端看到失败、会话撤掉)/ 下载失败当场撤会话 / 空闲清扫按自己的节奏跑、正在发的下载不算空闲 / 会话不在时 data 回 410、fetch 回 410、最后一帧到了回失败终态 / 直连数据流中断留下 .part 并能从断点续完 / `keep_partial` 的取消留 .part、不带的照旧删 / `CloseAll` 不关直连会话 / probe / begin 的请求体有读时限 / 取消的下载流不再往下写[2026-12-24];第五轮第十二批 4:每一处拒绝带种类(策略 / 占用 / 不存在 / 请求不对 / I/O;读文件信息失败的两种分开)/ 直连握手按种类回状态码、应答带种类;策略拦截仍是 403[2026-12-24];第五轮第十五批 9:孤儿分片清扫(在途上传的早期分片不是孤儿——第四片在收 / 最后一片刚传完两种;家族安静超过阈值后重新可清;保护只认同一家族;真没人要的分片照旧清;用户自己的 `notes.part` / `report.ftpart` / `a.ftpart.bin` 不碰,自己写的半成品照旧清;分片名的认法;自己写过的半成品的记录在上传收尾 / 已满快路径之后划掉)[2026-12-25];第五轮第十七批 3:不带摘要的上传不续传(上一次是别的文件的半截 / 同一个文件的半截都不接着传,传完目标文件是这次的内容 / 等大的旧半截不当成品——带 size 与不带 size〔控制台〕两种 / 对照:带摘要的从断点续、等大的走快路径)[2026-12-25];第五轮第十九批 11:哈希检查点(传到一半中断之后盘上有检查点 / 再续传只补算检查点之后的 / 旧半截没有检查点——整个算一遍、算完检查点挪到末尾 / Agent 重启之后接着用 / 已满快路径也只补算尾巴 / 对不上的检查点不信——位置超过半截长度、文件损坏、状态长度不对、版本不认识 / 半截读不了时连检查点一起丢 / 整截重算边算边落、长度不在间隔上时末尾补一个 / 检查点不比 .part 活得久——校验失败、取消、不带摘要丢半截、过大丢半截、孤儿清扫;不带摘要的上传不落检查点;变异体 18 个全被杀)[2026-12-25];第五轮第二十批 9:隧道拨号不占读循环(开隧道的处理不等拨号 / 拨完才登记、回 ready,两个方向都通 / 拨号期间收到关闭——连接丢弃、不登记、不回 ready / 断线——同上 / 断线后同一个 ID 立刻能再开,旧拨号完成后只作废它自己〔按新的先完成、旧的后完成放行〕 / 旧拨号先完成时不摘掉新那次的登记 / 同 ID 拨号期间再开——当场拒绝、不多拨 / 上一条的收尾晚到〔读 goroutine 退出、写远端失败〕不关下一条;拨号超时钉在 10 秒;变异体 agent 17 + relay 5 全被杀)[2026-12-25];第五轮第二十一批 5:隧道在 Agent 这头断了告诉 Relay(远端关闭发 eof / 写远端失败发 error / Relay 让关的不回声 / 断线不发 / 通知不拖住调用方〔写失败那一支跑在读循环里〕;变异体与 relay、CLI 合计 20 个全被杀)[2026-12-25];第五轮第二十二批 8:隧道写远端不占读循环(远端不读时读循环不被拖住 / 队列满了才等、关隧道时等着的立刻放出来 / 排队的是拷贝 / 大帧按 32KiB 切开、UDP 不切 / 写超时照旧关隧道 / 空等的写协程在隧道关掉时退出;变异体 10 个全被杀)[2026-12-26];第五轮第二十三批 21:上传初始化不占读循环(读循环的入口立刻返回 / 取消、中断先到记下做完再办 / 断线算到当前一块就收手、路径留到收手才放 / 已满快路径半路作废不删不改名 / 来早的上传数据不写 / 空闲清扫不碰初始化中的会话 / 直连的初始化不跟着控制通道作废;变异体 31 个、30 个被杀)+ 隧道的写超时在建立时定下来、写协程不读全局变量(第二十二批留下的竞态,这个 PR 的 CI 逮到的;补 2 个变异体,连同原有的 10 个全被杀)+ 起主循环的用例收尾等它退出(`startAgentRun`;门禁全量测试红过一次的根因——残留的连接收尾冲掉后面用例的隧道回调;补 2 个变异体全被杀);第五轮第二十五批 3:路径占用只属于占它的那条上传(会话退出时只放自己占过的路径——取消 / 中断 / 空闲清扫 / 上传收尾 / 下载读完 / 重连;变异体 7 个全被杀);第五轮第二十六批 5:上传互斥按文件算(键 = 解析出来的文件:符号链接 / 目录联接 / 大小写 / 长路径前缀 / `..`;会话记下占的键、放的时候只认它;占用表的值是原始路径;变异体 10 个全被杀);第五轮第四十一批 10:结果帧发送前的大小闸 `fitResult`(放得下不动 / 砍 stdout / 转义重的输出 / 先砍大的、执行器记的长度保留 / 切口落在字符边界 / data 放不下就放弃并改成失败 / data 自己放得下先砍流、流砍空了还放不下也放弃;执行 → 发结果的接线上 30 MiB 缩到上限内、重投回放的同样;旧 Relay 的超大帧有说明日志;变异体 19 个全被杀)[2026-12-27] |
| **executors** | 115 | 26 | PowerShell(中文乱码修复)/脚本 BOM/截图/浏览器/GUI 点击/电源/监控;rules 门禁(发现去重/指纹组合/Dispatcher 校验/op=rules/变更失效闭环)[v4.4.0];平台孪生测试文件(procfs=linux/job=windows与unix 各一份,Windows 跑 windows 侧);路径策略的上级符号链接 / junction(链接目录下的新文件被拒、真实路径命中黑名单的新文件被拒;本机建不了符号链接时跳过)[2026-12-18];第四轮 19:`stdoutTee` 12 项(结果字节不变 / 不在 Write 里外送 / 慢链路不拖住 / 稀疏输出及时到 / 切块 / 丢最旧 / 时间预算 / pump 退出 / 并发写)+ PowerShell 与 sh 的真实执行(四行隔 250ms:第一块在命令结束前到)+ 超时如实报告(`exitResult` 六种组合 + 两个平台真实执行;修前 Windows 12/12 报「exit exit status 1」)[2026-12-21];路径黑名单的系统目录条目在路径边界上匹配(`~/bin`、`/opt/etc-tools` 放行,`/bin/sh`、`.ssh` 照拒;只在非 Windows 上跑)[2026-12-22];第五轮第七批 21:PowerShell 反馈面(没报错时 stderr 为空、报错是文本 / 回显出错的那一句 / 语法错误带行列号与 ErrorId / 9 种语法错误各带提示 / 长脚本不受命令行限制 / 命令行上看不到脚本 / 36 类脚本退出码与老方式对拍 / 7 类顶层 return 的脚本退出码不变 / 包装脚本用不了时回落且只跑一次 + 4 种长得像但不重跑 / 一次性串每次不同 / 开头的 BOM 忽略 / 包装脚本的变量不留在用户作用域 / 调用脚本块这一句自己出错也以 1 退出 / 分词器与提示的纯函数用例)+ 分发器策略的 5 条既有用例改成登记只记录的执行器;第五轮第四十一批 14:采集封顶(`cappedBuffer` / 带上限的 `stdoutTee`:只留开头、丢掉的字节计数、说明行;PowerShell 与 ps1 脚本两条路在 Windows 上真实执行——stdout 封顶 / stderr 也封顶 / 截断标记与完整长度 / 上限以内一个字节不动;sh 路径 3 条只在 Linux / macOS 编译;变异体 19 个全被杀)[2026-12-27] |
| **proto** | 48 | 6 | 消息编解码/边界/二进制帧/tunnel;Envelope(ID 唯一/错误路径/宽容解码)+Heartbeat omitempty 向后兼容+多消息类型往返[round9];第五轮第十二批 2:拒绝的种类 → HTTP 状态码(带种类只看种类 / 旧 Agent 按原因里的固定说法认 / 认不出的绝不是 403);第五轮第四十一批:`TaskResult` 多 `truncated` / `stdout_bytes` / `stderr_bytes`(omitempty,没截的不带;没有新用例——agent 的 `fitResult` 用例钉着编解码)[2026-12-27] |
| **internal/wsx** | 9 | 1 | 优先级写引擎(P0 控制帧不被 P1 数据饿死/写错误经 Done 回传/ctx 契约两段分层断言/Start 幂等)+done channel 池化纪律[2026-11-14];第五轮第十三批 4:writer 退出之后的投递立即回 `ErrWriterClosed`(队列有空位 / 队列已满两种,不等调用方的 ctx)、等回值时 writer 退出也立即返回而回值已经在的按回值算(写成功不报成失败)、对照:writer 没启动、队列满时照旧等调用方的 ctx 到期[2026-12-24] |
| **internal/dagflow** | 19 | 4 | 图校验 8 类非法图逐一拒绝+环点名;串行启动序列 50 次重跑逐位一致;并发峰值恰守上限 3;失败级联+软依赖;ctx 取消 skipped 收尾;带环图不死锁 [v4.5.0];v4.6.0 relay 端到端失败级联剧场;第五轮第二十八批:等在跑的节点时不重扫 / 取消收尾不空转 / 每个终态叫得醒 / 通知不阻塞 / 和修前的调度循环(轮询版,原样留在测试里)随机图逐节点对照 [2026-12-26] |
| **internal/taskstore** | 34 | 9 | 存储层任务读写/ListTasksQuery 下推过滤等价性(bbolt/MemoryStore×9 组)+Limit 口径[2026-11-14];租户过滤下推(bbolt/Memory 两存储逐条对拍)+ Agent 归属绑定持久化(重开保持 / 并发首注册只认一个)[2026-11-24];拒收回退 `NackToPending`(bbolt / 内存两实现:非终态回退并退次数、已是 pending 不动、终态与不存在报错、状态索引一致);创建不覆盖 `CreateTask`(bbolt / 内存两实现:建成 → 列得出 → 再建被拒且原记录不动 → CAS 之后仍被拒 → 删除后可重建;已关闭的 store 报错)与定时规则的 `CreateCronRule`(同一段,外加 `SaveCronRule` 仍无条件覆盖);读任务 / 结果的解析在读事务里做(读事务刚结束库就扩容——读出来完好;读事务刚结束 store 被关——这一次读取照常返回、进程不崩,任务 / 结果各一条;复现要先把桶写大到不能内联);关闭与并发读写(24 个公开操作每个单独一轮:8 个协程只调它、中途关库——不 panic、关了之后如实说「关了」〔优雅降级的 7 个回空值,其余 `ErrStoreClosed`;竞态检测下 20 个不持锁的方法各报一次〕;关库等正在进行的读取返回〔接缝把一次读卡在「事务已结束、还没返回」上〕;关闭后的行为锁定 + 公开操作登记数);第五轮第四十批 3:`CancelIfPending`(bbolt / 内存两实现;与投递并发的用例逮住 bbolt `Batch` 闭包重跑)[2026-12-27] |
| **internal/uniq** | 2 | 1 | 进程内严格递增的纳秒戳(Relay 与 CLI 的任务 ID 共用):跟时钟走、时钟不动接着数;32 个协程 × 2000 次不重复[2026-12-22] |
| **internal/clixml** | 2 | 1 | PowerShell CLIXML 解码(进度对象丢掉 / 报错行还原 / 实体转义 / 被截断的块 / 块前后的文本保留;2026-12-23 从 cmd/reins 挪来给 SDK 与 MCP 共用) |
| **internal/cmdpolicy** | 5 | 3 | 命令策略黑/白名单交集语义/hints 指引;默认策略拦「关掉 Defender」的 7 种写法、5 种相近的不拦(规则 32 → 34 条;起因是既有用例以为 `Stop-Service -Name WinDefend` 一直被拦着——实测没有这条规则、是测试机上的 Defender 在拦)[2026-12-23] |
| **internal/ca** | 7 | 1 | 内置 CA/enrollment/CRL |
| **internal/xferpath** | 2 | 1 | 路径归一:把一条路径归到磁盘上的那一个(符号链接 / Windows 的目录联接 / 长路径前缀 / `..`;Canonical 保留大小写、Key 在 Windows 上再统一小写)——从 agent 的 pathKey 搬来,Agent 的占用键和 CLI 的下载锁共用[2026-12-26] |
| **client** | 56 | 12 | SDK 方法/流式/工具发现/Update 服务(List/Latest/Push/DownloadStream)+Version()[2026-10-23];StreamExec 六种流提前结束都能返回(修前 2 秒内都不返回)、大结果不截断(修前 stdout 被截成 0 字节)、长流不被客户端 60 秒超时掐断、ctx 取消能返回[2026-12-18];第五轮第一批 22:假 Relay 记录每个下发的任务 / 请求体 / query(命令按 Agent 平台选方言的四种平台、Linux 上的体检、任务 ID 200 个并发不重复、删除凭据被拒要报错、GET / POST / DELETE / 上传的错误带 Relay 的原因、取消立刻返回、终态没有结果不算成功、上传带大小与 SHA256、并发下载的 transfer_id 不重复)、白盒三条(带总超时的客户端调到 200ms、假 Relay 等 600ms——上传 / 下载 / 版本二进制的流都不经过它)、SSE(单行 2MB 的事件、取消返回 ctx 的错误、事件流结束不干等)、失败带 stderr;sh 体检脚本在 Linux 上真的跑[2026-12-22];第五轮第七批 4:`RunCommandFull` 交回 stderr 与退出码、任务失败与没拿到结果分开、失败文本不是 `#< CLIXML`、有别的含义的 error 照旧带着[2026-12-23];第五轮第十六批 1:`Download` 对长度(应答头 `X-Xfer-Size` 说 20 字节、只来了 8 个 → 报「下载不完整」;长度对得上 / 没有应答头〔老 Relay〕/ 应答头不是数字 → 照旧)[2026-12-25];第五轮第四十二批 3:定时规则(`Add()` 的请求体只带规则本身的字段 / `AddDisabled` 显式 enabled:false、`Enable` / `Disable` 打到各自的端点且规则 ID 转义进路径 / `DeleteWithResult` 解出作废条数、不存在的规则报错;变异体 13 个全被杀)[2026-12-27] |
| **console** | 14 | 3 | 反向代理/事件转发 |
| **cmd/reins** | 325 | 60 | CLI 工具函数(flag 解析/大小解析/strip 剥离)[v4.3.3];rules read E2E/ack 缓存/-s 防呆/deploy 模板[v4.4.0];per-chunk SHA256(computeSectionSHA 段 hash/分片 query 下发/非分片预计算 E2E/Agent 拒绝冒泡)[2026-09-13];-o json task run 终态/task list[2026-08-18];第三轮加固 47:假 Relay 夹具(按「方法 路径」分派 + 记录请求)+ 命令端到端(run 分派 / task run 的轮询·SSE·离线缓存·退出码 / events 的短 task_id·--filter 两种写法·--json / deploy 的 retry 与 validate / task stream 退出码 / agent list / task result·cancel / cron / revoke·enroll / batch / status)+ config set 的 sh 脚本真实 bash 执行与 PowerShell 脚本真实执行(仅 Windows)与假 Relay 流程[2026-12-18];第四轮 22:假 Relay 的 SSE 流上 `task stream`(原样打印 / 不重复 / `-q` / 半行 / Ctrl+C 取消与取消失败提示 / 断流不杀任务 / CLIXML 攒块清理)、`logs tail`(走流式端点 / 请求形状两方言 / `--filter` 行过滤 / 参数严格校验 / 失败退出码 2 与 stderr 可见 / 断流取消)、`endedByTimeLimit`、CLIXML 解码(报错行还原;修前 6 例全红)+ PowerShell 与 sh 的真实 tail(跟到运行中追加的行、文件不存在立刻失败)[2026-12-21];第四轮第二批 49:`parseArgs`(位置参数 / `-a=x` / 全局 flag 在后 / 未知参数 / 缺值)与数值 flag 严格解析、运维任务下发层(失败带原因、退出码 2 / 3、被取消不等超时)、任务 ID 背靠背不重复、service / proc / logs / sync / snapshot / watch / tag 的行为(假 Relay 记录每个下发的任务)、名字按字面量(`-Name` 通配符 / systemctl 通配符 / pkill 正则)、远端路径分隔符、快照脚本不把自己的管道数进进程列表,以及与 Agent 同一种调用方式的真实执行(PowerShell:`-EncodedCommand` + stdout / stderr 分开收;★第五轮第七批起 Agent 的内联命令改走 stdin + 包装脚本,这里的本地执行仍是 `-EncodedCommand`,验的是脚本本身;sh:`sh <临时文件>`,Linux 门禁上是 dash + 真实 systemd + procps)[2026-12-21];第四轮第三批 16:net / find / config 的目标校验(主机名 / 端口 / `--state` / 控制字符,10 种非法目标 × 两个平台都不下发)、方言与字面量(假 Relay 记录每个下发的任务)、带方括号的缺失路径必须失败(开头带「这台机器的 PowerShell 确实静默成功」的对照),以及 PowerShell 与 sh 两边的真实执行(Git Bash 与 WSL 的 dash 各一遍)[2026-12-22];第四轮第四批 13:分片传输的远端操作(假 Relay 记录每个下发的任务:方言 / 字面量 / 严格解析 / 结构性失败不重试 / 平台查不到就停)、合并失败三分类、PowerShell 与 sh 的真实执行(目录带单引号 / 方括号 / 空格 / 中文;.part 兜底;分片不全不动分片;sha256sum / shasum / openssl 回退;对照:位置参数的 `Test-Path` 对真实文件返回 False)、Linux 上沿父进程链找 Agent 的 workspace 探测)[2026-12-22];第四轮第五批 30:其余命令的参数解析(假 Relay 记录每个下发的任务与请求体:exec 的 panic / 死锁 / 方言、power 的 delay / force、file 的分片参数与尾随连接参数、alert 的阈值注入、15 个命令的未知参数、history / monitor 的数值范围、deploy init 的 flag 顺序)、`update rollback` 如实报错、`update push -f` 用上传响应里的版本、exec / rescue 按结果给退出码、Relay 403 → 退出码 5、平台判断分两类(通用 sh / Linux 专属)、`deploy batch` 未接通与 `target_tag` 校验,以及 rescue 两段脚本的真实执行(Windows PowerShell 5.1,`sc.exe` / `Start-Sleep` 换成桩;两条对照用修前脚本原文);第五轮第三批 3:`task run` 的任务 ID 里的号来自 `uniqueNano`、不带 `--name` 连续采三次是三份快照(内容各是各的、打印的是最终名字)、显式 `--name` 同名仍覆盖[2026-12-22];第五轮第五批 1:`tunnel open` 被 Relay 拒绝时打印 Relay 的原因(此前是「Agent 拒绝: 」加空原因)[2026-12-23];第五轮第七批 1:通用建议认得 Agent 新格式的语法错误、已带具体提示时不叠(CLIXML 解码的 2 条挪去 internal/clixml)[2026-12-23];第五轮第十一批 1:直连下载按 begin 报的长度对账(少了 / 多了 / 有 trailer 但少了都拒,正好才落盘)[2026-12-24];第五轮第十二批 3:中继路径 403 / 404 / 409 / 400 / 500 → 退出码 5 / 4 / 1 / 1 / 1 / 直连握手同样映射 / 被明确拒绝(策略拦截、文件不存在)后两个方向都不回落中继[2026-12-24];第五轮第十三批 23:远端合并先核对后顶替(PowerShell / sh 真实执行:哈希不符时目标不动、分片不删、报 `MERGE_FAIL sha`;相符才顶替、清分片;不给预期哈希照旧)、列分片带每片 SHA256、续传按内容认片(大小 / 哈希 / 序号范围;算不出哈希的不认)、`MERGE_FAIL sha` 可重试、两种方言的合并任务都带本地哈希、上传流程(坏片只重传那一片 → 合并报哈希不符 → 重试一轮成功)、下载先合并到 `.merging`(校验不过目标文件不动、不打「完成」)、`<目标>.ftpart.json` 凭据(对得上才续传 / 对不上或写坏了整个重下 / 中断后重跑仍续传)、清分片只认自己的文件、预期哈希只认 64 位小写十六进制[2026-12-24];收尾时追加:分片被明确拒绝即终态(中继与直连:不逐片重试、不整文件重试、不回落;403 → 5、下载 404 → 4;`isExitFinalRefusal` 认包了一层的错误)、一片重试耗尽后不合并(「传 2 次均失败」原样上报、后面的片不再传、不下发合并任务)、`chunkAbort` 先投递错误后叫停(叫停那一刻错误已可取;并发失败只认一个)、重试耗尽后不再等最后一次(记录到的等待恰为 1s、2s)[2026-12-24];第五轮第十四批 5:远端任务的超时随文件大小走(假 Relay 记录下发的任务——查哈希 / 合并 / 列分片:8GB / 40GB / 400GB 的文件按 16MB/s 读完要多久、超时就得够;小文件不比修前短;列分片不封顶)、超时估算的算术(向上取整 / 下限 / 负数与天文数字不溢出 / 各个大小上都不比修前的值小)、没查到哈希的下载收尾明说没校验(查得到哈希的对照:不说)[2026-12-25];第五轮第十六批 4:整文件下载对长度、半截不报成功(应答半截就收尾——新 Relay 拿 `X-Xfer-Size` 对、老 Relay 拿探到的大小对;连接中途断掉)/ 目标位置原来的文件不动(修前一开场就被截了)、半截的临时文件要清 / 完整的下载照常顶替目标(两头说法不一致时以应答头为准)/ 管道模式 stdout 里只能有文件内容(修前多一行提示)、半截时退出码非 0[2026-12-25];第五轮第二十一批 5:tunnel -L 轮询流结束时半关本地连接(本地程序读到 EOF / 不支持半关的连接照常写完)、轮询不是 200 时不把 Relay 的错误体写进本地连接、请求发不出去时也半关、轮询是 200 时数据原样写过去);第五轮第二十七批 13:下载的本地互斥(同一个本地文件同时只许一个下载在写——分片 / 整文件 / 直连回落中继拿同一把锁;没人放的锁按进程不在了或心跳停了接管,接管要排队;命令级 2 条 + 锁本身 10 条 + 1 个造 PID 的子进程入口;变异体 12 个全被杀);第五轮第二十九批 7:`dag status -w`(文档写法 `<id> -w` 以前被忽略、只查一次就退出 0;编排没全部成功退出码 2;轮询时不重打;未知 flag 报错;变异体 10 个全被杀);第五轮第三十批 10:`task result --watch` / `batch watch` 的退出码(失败 2、中断或超时 3;`task result --watch` 的 JSON 模式只留结果文档;变异体 14 个全被杀);第五轮第三十一批 1:`batch watch` 进度行多「已出结果 / 在跑」,没到终态不打成功率);第五轮第三十二批 16:JSON 模式的普查(91 个子命令各查 stdout 纯净度与「成功的命令都给 JSON」)+ 文字去 stderr(两头都查)+ 传输结局 / `deploy run` 一份文档(SSE 与轮询)/ `snapshot take` 落盘 / `task stream` / `version` / `compare` 按服务计数 / `exec` 排序与按字符截断 / `outputOpsJSON` 8 种 / 静态守护;变异体 22 个全被杀);第五轮第三十三批 6:清单的顺序在 CLI 这一侧(agent list 文本的标签 / inventory csv 的 tags / history 三段统计 / diagnose 的结果块按名字或 ID 排序——夹具的插入序不是排好序的循环移位、修前永远排不好;workflow run 变量替换单遍;清单命令连跑 30 遍逐字节相同;变异体 8 个全被杀);第五轮第四十批 6:cron enable / disable、cron list 的运行时刻、cron delete 的撤回条数(变异体 7 个全被杀)[2026-12-27] |
| **cmd/reins-mcp** | 28 | 5 | MCP stdio 握手/schema 校验/-32601/通知无响应/成败两路假 relay 投递链[v4.9.0];tools/list 零必填工具的 `required` 不序列化成 null(线上 JSON 字节锚)[2026-12-03];第五轮第一批 9:14 种无效参数一种都不碰 Relay、合法参数与缺省值照常下发、Linux 的 Agent 发 script 任务、终态没有结果不显示 ok、处理器 panic 变 isError 且服务照常处理下一条、错误文本带 Relay 的原因、失败时带远端 stderr、serve 对超长行 / 通知 / 非 JSON 的逐条应答[2026-12-22];第五轮第七批 5:成功时带 stderr / 退出码 / 提醒、stderr 为空时不带、没升级的 Agent 的 CLIXML 解掉、工具说明点名 5.1 与三处常踩的写法、`reins_task_run` / `reins_task_get` 解 CLIXML[2026-12-23];第五轮第四十二批 5:`reins_cron_enable` / `reins_cron_disable` 在清单里(16 个工具)/ 打到各自的端点 / 缺 `rule_id` 在本地就拒(不碰 Relay)/ `reins_cron_delete` 的应答带作废的排队任务条数 / 列表里的规则带 `enabled` 与排程字段;变异体 8 个全被杀)[2026-12-27] |
| **cmd/gencert** | 3 | 1 | 自签证书工具(SAN 枚举)[2026-11-13] |

**深度测试(rounds 1-10)**:round 1 修复 `TestMultiAgentRoutingE2E` 永久失败;rounds 2-7 逐层加深(relay 路由 → 执行器 → console → mTLS → 审计 → 多租户);round 8 覆盖批量分发不变量(并发投递/聚合/退避重试/幂等/ctx 取消/进度状态机);rounds 9-10 工作区深度推进——补 SecretStore/ScriptLibrary/buffer_pool/rQueue/Envelope 等弱测模块,修复空闲 Agent 掉线循环(S7 heartbeat_ack)、脚本库路径穿越漏洞、Prom 指标前缀 typo、审计写盘静默丢记录。

**并发安全**:批量进度跟踪用 `sync.RWMutex` 保护,`markRunning/markSucceeded/markFailed` 与并发 `Snapshot()` 线程安全。**race 检测怎么跑**:Windows 侧没有 gcc,开不了;WSL(Ubuntu 24.04)自带 gcc——把工作树按仓库原始字节导出到 WSL 的 `/tmp`(LF,等价于 CI 检出;做法见「已知坑位」的 `git archive` 一条)后 `CGO_ENABLED=1 go test -race -count=1 -covermode=atomic ./...`,约 50 ~ 90 秒跑完(2026-12-22 实测:14 包全绿、0 数据竞争,总覆盖率 66.3%——cmd/reins 57.8%、client 73.1%、agent 51.1%、relay 79.8%、executors 62.8%;修掉审计日志关闭与并发 `Log` 的竞争之前〔12-21〕报 1 处;第五轮第七 ~ 十三批没重测——WSL 卡死,新数看 PR 上 Coveralls 的报告)。CI 的 Test 步骤就是这个命令,本地能原样复跑。审计日志的 `Log` / `Close` 用读写锁互斥(`sendMu`),`Close` 等写入循环真的退出(最多 2 秒)再关文件。

**测试运行**:`go test ./... -count=1`(单 relay 包约 10s)。基准:`go test ./relay/ -bench=.`(22 项)。

**测试密度补强(2026-09-12)**:internal/wsx 从零测试到 5 项(优先级写引擎核心语义);relay 补 scheduler_smart 负载均衡/标签过滤/端点与 update_repo 版本仓库 13 项。**逮住真 bug**:`UpdateRepo.List` 版本排序用纯字典序——`v2.0.0 > v10.0.0`,"最新在前"承诺被违反(上传 v10 后 CLI 列表仍把 v2 当最新);修复为数值感知比较(compareVersions,数字段按数值比,时间戳自动版本天然兼容)。

**per-chunk SHA256 强制(2026-09-13,P2-11 上传侧收口)**:+8 测(cmd 5/relay 1/agent 2)。**实现点修正**:原预估"需协议改动(滚动升级兼容性风险)",实测 `sha256` query → `file_xfer_init.SHA256` → Agent `expectedSHA256` 收完即比对 通道自 J2 起就存在,只是 CLI 上传路径从未接线——分片 `uploadSingleChunk` 与非分片 `fileUpload` 都只做事后比对(彼时损坏文件已被 Agent rename 成正式文件留在目标位置)。接线后修复真实痛点:断点续传 `checkCompletedChunks` 只查大小,损坏片被永久跳过 → 整文件重试 2 次全败。首个 transfer 端点 E2E(httptest relay + 真 WS fake Agent,init 透传断言+二进制帧累积+complete 回传)。

**webhook 告警收口 + P1-7 离线缓存策略洞(2026-09-14)**:+16 测(relay 11 webhook + 5 tls_watcher),总数 492。①**webhook 半成品收口**:5 个文档承诺事件此前只有 agent_offline 一个接线点,task_failed/policy_blocked/power_executed/agent_revoked 全是零触发点的空壳(notify 函数存在但无人调用);现 6 处接线(任务失败 result 分支/单任务+批量+DAG 三处策略拦截/power 下发成功/证书撤销),配置补 `-webhooks` flag(flag > `REINS_WEBHOOKS` env,与其它配置同优先级序),删 `WebhookConfig.Enabled` 死字段,通知体{source,event,timestamp,data}经 httptest sink 确定性验证+三个真 handler E2E(403 拦截/真 WS fake Agent 回失败 result/真 CA revoke)。②**P1-7 安全洞(webhook E2E 构造离线目标时意外暴露)**:`handlePostTask` 离线缓存分支在命令策略校验**之前** return 202——高危命令发给离线 Agent 被缓存,Agent 上线 `dispatchPendingTasks` 补投时无二次校验,命令直达 Agent(与 P1-1 批量路径绕过同构);修复=策略校验挪到离线分支之前(校验不依赖在线态),离线缓存任务天然合法,回归测试锚定"离线目标高危命令必须 403 不得 202 缓存"。③**tls_watcher 零测试模块补测**(5 测):自签证书 NotAfter 可控生成器,DaysLeft 截断语义锚定(36h→1/-48h→-2/**72h 恰整天边界因毫秒延迟抖到 2——改 84h 半整天窗口**),三错误路径(缺文件/非 PEM/坏 DER)+CertDaysLeftMetric 双口径一致+错误 -1。④**wsx TestContextCancel flaky 修复**:原断言"writer ctx 取消后写必须报错"与设计语义("可能迟到但不会丢"——取消后已入队帧允许被迟到消费成功写出)冲突,cancel 与 writer 消费 controlCh 的 select 竞态+loopback 写 fast path 必成功,调度偏置下稳定返回 nil 翻车;修订为两段分层:调用方 ctx 已取消(未 Start)=确定性 `context.Canceled` 断言,writer ctx 取消=只锚定"不挂死"契约,5 连跑稳定。

**智能调度负载接线(XL6 收口,2026-09-14)**:+4 测(relay 225→229),总数 496。`SelectBestAgent` 的负载评分自始是空壳——`cpu := 0.0 // TODO: 从 metrics 取`,CPU/内存恒 0,评分实际只剩在途任务数,"负载均衡选最优 Agent"的文档承诺名不副实。现接线:**monitor 执行器的 progress 帧回流**(`serveAgent` 收 `Step=="monitor"` 的 TaskProgress → `parseMonitorLoad` 从 `"<msg> | <MonitorSample JSON>"` 消息体提取 CPU/内存使用率 → `Registry.UpdateLoad` 负载缓存)→ `SelectBestAgent` 评分取 TTL 内(2 分钟)采样参与 `cpu*0.4+mem*0.3+任务数*10`,**过期/无采样评分回 0**——宁可用"无数据"也不拿陈旧负载数据当实时值(时钟不可注入,TTL 过期测试同包直改 `loadSeen` 回拨,是唯一确定性手段)。顺带:删 `AgentLoad` 死结构体(零引用)、修 SelectBestAgent 文档注释里与实现不符的评分公式(`TaskCount*0.3` → 实际 `任务数*10`)。测试:parseMonitorLoad 八分支(真实格式/嵌套字段/omitempty 零值 ok=true/无 JSON/悬掉 `{`/`}` 在 `{` 前/坏 JSON/空串)+UpdateLoad/LoadOf 契约+评分三锚(采样驱动选择/1 个在途任务(10 分)压过 60 分负载差/TTL 过期采样被无视使陈旧重载者反超胜出)+真 WS E2E(monitor 帧回流 LoadOf 断言/非 monitor step 与无 JSON 消息不触碰缓存/采样入缓存后 SelectBestAgent 闭环)。

**第三轮加固(2026-12-17 ~ 18)**:+78 测(relay 18 / agent 6 / executors 3 / client 4 / cmd 47),642 → 720;每条缺陷先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-18`。这一轮的测试方法教训:
- ★**自称「全量契约」的文档要有门禁**:`deploy/openapi.yaml` 里 `/api/tasks` 定义了两次(严格 YAML 解析器拒绝整份文件,宽松解析器用 get 覆盖 post),另有 7 个端点缺失或写错(`POST /api/dag` 三个、`/api/agents/bindings|unbind`、`POST /api/scripts/{name}/run`;`DELETE /api/crons` 的规则 ID 写成查询参数,代码只认路径)——README 一直写着「OpenAPI 全量契约」。现在 `relay/openapi_contract_test.go` 零依赖守着:路径键不重复 + 与源码里注册的 `/api/` 路由按「方法 路径」双向对账(在基线契约上报 3 类问题)。路由只认 `HandleFunc` / `Handle` 调用里的字面量,经别的辅助函数注册的看不见——加路由时记得同步契约,测试会提醒。
- ★**收敛类白名单要把「对端真实发出来的集合」钉成测试**:注册能力白名单的首版只认任务类型,把 `update_dl` 丢了——靠一条既有测试(`TestUpdateApplyDownloadMode`)才红。补了 Agent 侧绊线(`agent/capabilities_test.go`:真实装配的执行器能力逐项过 `proto.IsKnownCapability`),以后往 Agent 加能力标记而没登记到 proto 直接红。
- ★**桩 DOM 查得出转义,查不出时序**:控制台的 101 条违规靠带桩 DOM 的核对脚本(`relay/testdata/console_harness.js`,对每次 innerHTML 赋值做属性级解析)全查了出来;但「进度事件比 POST 响应先到 → 同一任务两张卡片」只有真浏览器的时间线(337ms 对 356ms)看得到——两层都要有。
- ★**`esc` 不等于安全**:取消按钮的 task_id 拼在内联 `onclick` 里,`'` 转成 `&#39;` 后浏览器解码属性值时引号又回来了。外部数据进 HTML 只走文本或 `data` 属性 + 委托监听,不进内联事件。
- ★**请求头是请求方说了算的**:`/install.ps1` 把 Host 头烘焙进双引号串——Go 的 HTTP 服务器只拒绝带双引号 / 空白的 Host,`$ ( ) ; '` 都合法,而双引号串里的 `$(…)` 会执行。烘焙值一律进单引号字面量,Host 只认域名 / IP / 端口字符,其余 400。
- ★**给 shell 传字面量:单引号串里什么都不展开**(PowerShell 与 POSIX shell 都是),只需转义单引号本身;`awk -v` 会对值做转义处理(`\n` 变换行),要走 `ENVIRON`。`config set` 的「任务失败照样报成功 / 键当正则 / 按 ANSI 回写」是把下发给 Agent 的脚本抽成纯函数(`cmd/reins/config_set.go`)、在真实 bash 与真实 PowerShell 里跑出来并钉住的。
- ★**挂死类缺陷要有 watchdog 才看得见**:SDK `StreamExec` 的 EOF 空转是 100% CPU 死循环,`go test` 只会表现为超时——`streamOrFail` 在 goroutine 里跑、2 秒不返回即判挂死,修前修后都能在 2 秒内给出结论(修前六种流提前结束全部挂死)。
- ★**lint 要每批跑,不是收尾跑**:11 条(3 处无效赋值 + 8 条 staticcheck)到收尾才被 golangci-lint v2.12.2 揪出来。本机工作树是 CRLF 检出,格式化器会把每个文件都报一遍(256 条全是噪声)——按仓库原始字节导出后再跑;`git archive` 默认按本机 `core.autocrlf=true` 把输出转回 CRLF(原始 blob 0 个 CR、默认导出 492 个),要 `-c core.autocrlf=false -c core.eol=lf`。
- **Windows 的 `os.Pipe` 缓冲只有 4KB**:`printUsage` 约 8KB,测试里等函数返回再读会在写管道处永久阻塞——`captureStdout` 改成边执行边排空。
- **真实组件的最后一遍不能省**:verify 技能 6/6、控制台流程在真浏览器 + 真 Agent 上 27/27(套件 `01-console-token-flow` 的步骤逐条对应,外加「同一任务只有一张卡片」「hash chain 真断言」)——其中套件第 9 步的 async 脚本交给平台 `waitForCondition` 是空转的,自写脚本里才是真断言。

**第四轮(2026-12-21)**:+45 测(relay 4 / executors 19 / cmd 22),720 → 765;每条缺陷先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-21`。这一轮的测试方法教训:
- ★**「实时」要量到达时刻**:`logs tail` 名为实时、实际是轮询;执行器把 `ProgressFunc` 丢掉;链路上每一环单看都「支持流式」,只有端到端量「第一行何时到」(`task stream` 第一行比命令结束早 1.5 ~ 3 秒、tail 追加的行约 100ms 到)才露馅。同理「超时文案」在代码里写着,Windows 上 12/12 走的是另一条分支——注释 / 文案写了不等于跑得到。
- ★**红测试要在会报红的环境里跑**:审计日志的数据竞争只在 `-race` 下红(Windows 没有 gcc 开不了),新测试先在 WSL 的 `-race` 上对旧代码跑出 `WARNING: DATA RACE` 再修。时序类竞争靠竞争检测器的 happens-before 分析就能确定性复现,不用碰运气。
- ★**两份实现要对同一份原始数据对拍**:CLIXML 解码在 Go(CLI)与 JS(控制台)各一份——把真实失败的 stderr 落盘,两边各解一遍、输出逐字相同才算数。首版 JS 把 `"</Obj>"` 数成 7 个字符(实际 6)、`"#< CLIXML"` 数成 10(实际 9),报错行全被吃掉;harness 的红一直红到改对为止。切片长度用 `.length`,别手数。
- ★**过滤函数会把要留的一起删掉**:`filterCLIXML` 名为「过滤噪音」,实际把块里的 `<S S="Error">` 报错行一起删了——Windows 上任何失败的命令,CLI 的 stderr 段都是空的。单测只测了「块被删掉」,没测「报错还在」。
- ★**桩 DOM 查得出转义,查不出版式;版式要用坐标量**:真浏览器里 `getClientRects` 会把一行里的空白段单独给一个矩形——数「一个逻辑行占几个视觉行」要按 `top` 坐标数,按矩形数会把每一行都报成折行。
- ★**小字号截图上「折行了」要先量像素行再下结论**:PowerShell 报错的指针行(`+` + 17 个空格 + 57 个 `~`)在缩略图上看着是「波浪线一行、`+` 一行」,两次目检都判成折行;按码点核对原始数据(没有隐藏字符)、DOM 每个逻辑行只有一个 `top`、再按像素行统计原图——三者一致:同一行,`~` 的字形画在行框最顶上 2px(本机 `monospace` 落到新宋体)、`+` 在下半部,上下差 3px。看图只能提出假设,「是不是换行」要拿原始字节和像素坐标定案。
- ★**截图要停在看得见的地方**:结果流在「概览」页,提交任务在「任务执行」页——首遍截图全停在任务执行页,实时输出框的尺寸量出来全是 0(脚本的问题,不是产品的)。切回概览页再截、再量。(2026-12-27 第三十九批起结果流挪到了「任务执行」页的下发表单正下方——这条教训反过来也成立:页面布局改了,e2e 里「停在看得见的页面」要重新确认一遍。)
- ★**流式输出里的块会切在任何位置**:CLIXML 块跨几块 stdout,实时打印要把块攒到收尾再清理;块没有收尾(进程被杀)时已收到的报错行也要还原。
- **真实组件的最后一遍**:真实 Relay + 真实 Agent + 无头 Chromium + 真实 CLI 的 32 项(控制台执行中卡片有实时输出 / 自动滚到底 / 失败卡片有报错原文;CLI 逐行到达、tail 跟到追加行、到上限正常收尾、文件不存在立刻失败、同一条失败命令在 CLI 与控制台两边都显示报错原文)。

**第四轮第二批(2026-12-21 ~ 22,运维命令)**:50 测(cmd/reins 49 / executors 1),765 → 815;对象是 CLI 的 service / proc / logs / sync / snapshot / watch / tag 与 net / find / config 的参数解析,每条缺陷先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-21 运维命令`。这一批的方法教训:
- ★**参数名叫 `-Name`,不代表它按名字匹配**:Get-Service / Stop-Service / Get-Process / Stop-Process 的 `-Name` 认通配符,`service stop -a <agent> '*'` 会停掉整台机器的服务(本机实测 `'*'` 匹配 338 个服务、544 个进程);systemctl 把 `* ? [` 当模式;`pkill -x` 按正则。旧测试「名字原样拼进 `'%s'`」全绿——把值交给会解释它的程序之前,先问它怎么解释。验证办法:只读的查状态 + `-WhatIf`(操作类 cmdlet 不动系统)+ 对照(不转义时匹配到了 W32Time);破坏性路径不拿来做端到端(修前会真的停服务)。
- ★**测试的调用方式要和线上一致**:sh 脚本此前用 `bash -c` 跑,Agent 用的是 `sh <临时文件>`(Ubuntu 上是 dash);PowerShell 此前用 `-Command` + 合并输出,Agent 用 UTF-8 前缀 + `-EncodedCommand`、stdout / stderr 分开收。换成一样的当天就逮到两处:`watch check --proc` 对不在的进程退出码 1(PowerShell 按 `$?` 给退出码,`-ErrorAction SilentlyContinue` 也压不住)、合并输出里模块首次加载的进度记录(CLIXML)把 JSON 冲散。
- ★**「只在 Git Bash 里验过」是没看环境就下的结论**:Linux 门禁的 WSL(Ubuntu 24.04)里 systemd、procps、dash 都是真的——探一下(`systemctl is-system-running`、`readlink -f "$(command -v sh)"`)就能把「失败路径」换成真实数据上的断言,还能在同一个 WSL 里起一个真实的 Linux Agent 做端到端(62 项,当场逮到两个问题:Linux 快照的进程列表不稳定、Agent 路径黑名单按子串匹配误伤 `~/bin`)。
- ★**「碰巧能用」的参数顺序每个命令都不一样——对着用法串逐条测**:各命令手写的 `extractArg` + `posArg` 把 flag 的值数成位置参数。子命令名还在 `args[0]` 的(service / proc / snapshot)按文档写法 `-a <agent> <name>` 取到的名字是 agent id;先剥掉子命令名的(logs)又碰巧对。每个命令「能用」的写法各不相同,只有把「flag 在前 / 在后 / `-a=x`」挨个跑一遍才看得全。新命令一律用 `parseArgs`(声明带值的 flag),别再手写。
- ★**ID 别拿裸的 `time.Now().UnixNano()`**:Windows 时钟粒度粗,本机背靠背 200 个任务 56 个撞 ID,Relay 对重复 `task_id` 回 409——多步命令间歇性失败,而单步命令看不出来。是写「ID 必须互不相同」的测试时撞出来的(假 Relay 按 ID 找回复,第三个任务拿到了第二个的回复)。仓里早有 `uniqueNano()`,只是 16 处没跟上。
- ★**空壳命令宁可如实报错**:`tag add` 让 Agent 回显一句「标签已更新」,`snapshot take` 报「已安装软件: 0 个」(从没采集),`watch add --restart` 被忽略却打印「重启命令」——打印成功比直接报错有害。改不了的(tag:要 Relay 侧维护标签)明确报「改不了、怎么改」,不替所有者做产品决定。
- ★**测试会「因为错误的原因」通过**:`snapshot diff a.json b.json`(不带 `-a`)修前更早就坏了——取不到第二个文件名,直接报用法错误;「坏 JSON 应报错」那条因此一上来就是绿的。断言要窄到只认目标行为(报错里指明是哪个文件、为什么),红绿才算数。自己写的断言也一样:`captureStdout` 的返回值忘了接(`var out string` 没赋值)红的是测试不是产品——红跑时先看红的原因对不对。
- ★**报错原文随系统语言走**:本机 PowerShell 的界面语言是中文(「找不到任何服务名称为…」),写死英文报错的真实执行测试当场红。断言只认「失败 + 输出里带上目标名字」;状态名(`Running` / `Stopped`)与 CLIXML 的结构不随语言变,可以认。
- ★**端到端的目标要在被测系统的约束之内**:sync 推到 Agent 的 workspace 之外,被 Agent 的路径策略逐文件拒绝——产品行为其实是对的(如实报失败、退出码 2)。先读清拒绝原因再判是谁的问题(这次的原因读清了才发现文档与实际不符:`allow_all_roots` 默认不生效)。
- ★**远端路径不能用本机的 `filepath`**:`filepath.ToSlash` 在 Linux 上是空操作、`filepath.Join` 是本机规则——Windows 上跑测试看不出来,Linux 门禁上 `TestSafeRelPath` 红了才知道(`remotePathSep` / `remoteJoin` 按远端的分隔符拼)。
- ★**大段内容别经 shell**:Bash 工具里两百多行的 heredoc 被截断在半行(写盘的 Go 源码少了后半截);内联 `node -e` 里的 `>`、`|` 被当重定向 / 管道(命令行参数里的 `a|b` 也会——`wsl.exe … bash s.sh pkg 'A|B'` 的 `|` 被当管道);`//` 开头的参数被 MSYS 吃掉一个斜杠(节标记错位一个字符)。源码与长脚本一律用写文件工具落盘,再单独执行;替换脚本里每条替换都断言出现次数。
- **真实组件的最后一遍**:真实 Relay + 真实 Agent + 真实 CLI,Windows 46 项、Linux(WSL2,systemd,dash)62 项——含两条守护规则由 Relay 的 cron 真的触发、`pkill -x` 按字面量不误伤、`sync` 的 `diff -r` 逐字节一致。

**第四轮第三批(2026-12-22,net / find / config 的拼串)**:16 测(全在 cmd/reins),815 → 831;对象是 `net` / `find` / `config get · backup · diff` 的远端命令——主机 / 端口 / 路径 / 模式原样拼进去、PowerShell 侧用 `-Path`、平台查不到时只发 PowerShell、要查的东西不存在是一段空输出,每条先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-22 net / find / config`。这一批的方法教训:
- ★**「不存在」在 PowerShell 里不是一个统一的行为**:同一个文件系统,`Get-Content` 对缺失文件报错,`Get-Item` / `Copy-Item` 在路径带方括号时不报错(退出码 0、`$?` 为真、`$Error` 里没有记录)。第一版 `find stat` 写的是「`$ErrorActionPreference = 'Stop'` + `Get-Item`」——读代码觉得万无一失,真实执行测试红 了才去量:24 种组合(15 个写法 × 3 种缺失路径)列成表,才定下规则「存在性只用 `Test-Path -LiteralPath` 判断」,并顺着查出已上线的 `config backup` 假成功。写「失败了就报」的脚本之前,先问用的那个 cmdlet 对「不存在」到底报不报。
- ★**探针自己也会骗人**:量报错原文的探针第一版把 stdout / stderr 合并后再滤 CLIXML,滤函数把正常输出一起删了——十六个探针全是「退出 0、没有任何输出」,差点当成 PowerShell 的又一个怪行为下结论。两路分开收之后看到的是:脚本照常执行到了 `after`,只是那一句不报错。量东西的工具先要能在已知答案上给出已知答案(同一个探针里放一条必然有输出的对照)。
- ★**同一个写法在两种 bash 上结果不同**:`/dev/tcp/[::1]/端口` 在 Git Bash 里通、在 Ubuntu 的 bash 5.2 里报 Invalid argument。Windows 门禁里的「sh 真实执行」是 Git Bash——它全绿之后,WSL 那一遍的 IPv6 用例才红。Linux 方言的最后验收只能在 Linux 上做。
- ★**「0 个」要配上「总数」才是证据**:端到端里「Linux Agent 上 powershell 任务 0 个」第一版是空转——任务列表的字段在 `request` 下面,解析不到就数出 0,于是「通过」。加上「这个 Agent 上任务数 ≥ 20」这条前提才露馅(红了一跑,改对解析才绿)。
- ★**别假设某个系统服务此刻的状态**:第二批的 `TestWatchRulePSRealExecution` 拿「`w32time` 在运行」当前提;它是触发启动的服务,闲一会儿自己停——合并第二天本机就是 Stopped,测试红(规则如实把它「拉起」,是测试的前提错了)。要「一个在运行的服务」就现找一个不会自己停的。
- **端到端脚本自己的期望也会错**:首跑 32/35,三条红都是脚本的——grep 输出冒号后有空格、文件大小按 LF 数而文件是 CRLF、端口在表格里是单独一列(没有 `:端口`)。先读输出再判是谁的问题,别急着改产品。
- **真实组件的最后一遍**:真实 Relay + 真实 Agent + 真实 CLI,测试目录名带单引号 / 方括号 / 空格 / 中文;Windows 35 项、Linux(WSL2,systemd,dash)37 项——含 IPv4 / IPv6 的 `net check`、七种非法目标被拒且不下发、带方括号的缺失路径下 `find stat` / `config backup` 必须失败且不生成 `.bak`、Linux Agent 上 26 个任务里 powershell 任务 0 个。

**第四轮第四批(2026-12-22,分片传输的远端操作)**:13 测(全在 cmd/reins),831 → 844;对象是 `file upload / download` 超过 50MB 时在目标机上查已传分片 / 合并 / 查大小 / 查哈希——只有 PowerShell 一种方言、路径直拼、`Test-Path` 用位置参数、合并失败的原因被吞且被当成可重试、合并直接写目标文件,每条先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-22 分片传输`。这一批的方法教训:
- ★**读代码与真实执行各逮到一半**:第一版写完通读,逮到三处(合并脚本把绝对路径的 `$dst` 拼成相对当前目录的路径、sh 列分片把通配符一起加了引号——永远列不出分片、sh 的绝对路径在空的 `$ws` 里找);真实执行又逮到两处测试自己的错(Linux 上把 Windows 的反斜杠路径喂给 sh、探测落空那条的比较对象写错)。新写的远端脚本跑之前,先对着「绝对 / 相对 × 两种方言」把四个出口(第一个分片、目标文件、目录、清理)各走一遍。
- ★**变异守护才说得清用例守的是什么**:把八处写法逐个改回去,每一处都要有用例变红;只在 Linux 上跑的用例,变异体要拿到 WSL 里再杀(在 Windows 上「存活」是假象——那条用例根本没跑)。
- ★**写脚本之前先问「目标机一定有这个命令吗」**:`sha256sum` 在 Linux 是标配,macOS 默认只有 `shasum`——第一版 sh 合并脚本在 macOS 上会直接 `MERGE_FAIL sha256sum not available`。回退链每一支都放进真实执行用例(`sha_tool=` 指定用哪个)。
- **端到端要让探测「只能靠对的路」**:Agent 的当前目录故意不是 workspace(探测没找到 Agent、退回当前目录时用例会红);Agent 按正式的可执行文件名部署(PowerShell 侧按进程名的探测才真的被走到)。
- **端到端里的路径要落在被测系统的约束之内**:Agent 的文件路径策略默认只允许 workspace 与 exe 目录,绝对路径的用例要把目标目录放在 exe 目录之下。
- **真实组件的最后一遍**:真实 Relay + 真实 Agent + 真实 CLI,60MB 的文件;Windows 15 项、Linux(WSL2,dash)18 项——含目标机已有 5/6 片时跳过 5 片、每次上传的远端操作 script=2 / powershell=0、整文件传上去的大文件(旁边没有分片)也能分片下载。

**第四轮第五批(2026-12-22,其余命令的旧参数解析)**:30 测(全在 cmd/reins),844 → 869;对象是还在用 `extractArg` / `posArg` / `fmt.Sscanf` / 标准库 `flag` 的命令,每条先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-22 其余命令的旧参数解析`。这一批的方法教训:
- ★**「参数解析」这个题目会牵出命令本身的问题**:把 15 个命令的参数逐个翻一遍,才看到 `update rollback` 是空操作、`deploy batch` 没接线、rescue 的退出码不看结果、`exec -c` 只会发 powershell——都不是解析 bug,但都是在「这条命令到底做了什么」被逐条核对时露出来的。端到端脚本首轮 48 项里 5 项没过,4 项是我预期写错,1 项是 `deploy batch` 真的没接通。
- ★**端到端里凡是有破坏性的命令,先让「被测系统拒绝它」**:电源操作给 Agent 故意不带 `power_allowed` 标签——Relay 一律 403,无论 CLI 发出什么本机都不可能真的关机;rescue 脚本会真的执行 `sc.exe`,跑之前先确认本机没有那个服务与安装目录,有就跳过。要验证的量(延迟)改从二次确认的提示里读。
- ★**变异抽检逮到的是「测试没守的那条线」**:把平台判断改回「只认 linux」,对应用例没红——因为我测的是体检命令,而体检命令根本不走这个判断。一个判断被多处调用时,每类调用点至少要有一个用例;分清两类命令(通用的 sh、Linux 专属的 `/proc` / systemd)之后,两个方向各一个变异体才算守住。
- ★**假 Relay 只看得见「发了什么」,看不见「对面的执行器认不认」**:`exec -s <x>.sh` 把语言标成 `bash`,假 Relay 上的用例一直全绿;真实 Linux Agent 上是「不支持的 lang: bash」——Linux 端到端首轮才红。请求体里的枚举值(语言 / 任务类型 / 状态名)要对着执行器的入口校验核一遍,不能靠测试自己认定。
- **起名字之前先量它到底做什么**(上一批的教训再犯一次):`isLinuxAgent` 改名成 `usesShDialect` 时顺手把语义从「是 Linux」改成「该用 sh」,可它的调用点里有一半是只有 Linux 才有的东西。改名可以,改语义要把每个调用点都看一遍。
- **对照用原文**:rescue 的两条对照用的是修前脚本的原文(只换服务名与安装目录),在同样的桩下退出码 0、打印「回滚完成」——不是凭记忆复述「以前大概是这样」。
- **真实组件的最后一遍**:真实 Relay + 真实 Agent + 真实 CLI;Windows 55 项、Linux(WSL2,dash)51 项——含 `exec -c` 在 Linux Agent 上发的是 script 任务并在远端执行、`net ping [::1]` 两边都通、rescue 脚本对不存在的服务如实失败(退出码 2)、审计里没有任何电源操作下发记录。

**第五轮第一批(2026-12-22,Go SDK 与 MCP 服务器)**:31 测(client 22、cmd/reins-mcp 9),869 → 900;对象是 SDK 的任务 / 文件传输 / SSE 与 MCP 服务器的参数入口,每条先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-22 Go SDK 与 MCP 服务器`。这一批的方法教训:
- ★**端到端里「怎么都过不了」的那一项,先读被测系统的日志再改脚本**:60 个并发 SDK 任务 52 个超时,第一反应是把并发数调小绕过去;翻 Relay 日志才看到一行行 `收到 NACK … reason=pool_full,回退 pending`,再对着代码确认补投只在 Agent 重连时发生。压不上去的不是脚本,是被测系统的一个缺陷(Relay 调度,见「下一步」)。
- ★**变异体对原有用例存活,先问是测试没守、还是两处改动重叠**:MCP「不追加 stderr」那个变异体对刚写的用例存活——不是用例没写,是 SDK 的错误里已经带了 stderr 第一行,同一个断言两处都能满足;把关键信息放到第二行才分得清。重叠的修复要有各自分得开的断言。
- ★**时钟相关的用例把时钟钉死**:任务 ID 的序号在 Linux 上杀不掉(纳秒戳本来就不重复)——把取时间的函数做成变量、钉成常数,哪个平台都确定地验;真实时钟那条并发用例留着当复现。
- ★**基线没有对应的 API 时,对照脚本标 n/a,不硬凑**:SDK 修前没有公开的 `Download`,端到端对基线跑时那两项如实标成 n/a,修前证据由客户端单测给。
- ★**门禁脚本的退出码必须反映结果**:自己的一条龙门禁只把各步的退出码打印出来、自己永远退出 0——第一遍最终轮 golangci-lint 报了 6 条 `bodyclose`(SDK 里把关流包进了辅助函数,linter 认不出),它照样打印「gates exit=0」,是逐行读输出才发现的。改成任一步不过就非零退出,并拿修前那份导出做了红绿对照(旧脚本退出 0、新脚本退出 1)。这和 go-rmm 自己的 `check-docs.sh` 在 2026-11-18 修掉的 `set -e` 静默死是同一类病:看门禁要把每一步的结果读到,别只认最后一行的退出码。
- **平台分支的用例要在那个平台上跑;变异脚本的「失效」一栏要当红看**:三个变异体因为改完留下没用的 import / 引用了不存在的变量而编译不过,换成能编译的写法才算数;只在 Linux 上跑的用例在 Windows 上是 SKIP,变异体当然「存活」。
- **白盒替代慢链路**:没法在测试里等 60 秒,就把客户端的 Timeout 调小、让假 Relay 等得比它久——测的是「这条路走不走那个带总超时的客户端」,不是 60 秒这个数。
- **真实组件的最后一遍**:真实 Relay + 真实 Agent + 真实 `reins-mcp`(stdio JSON-RPC)+ 仓库外的 SDK 探针;Windows 36 项、Linux(WSL2,dash)34 项——修前同一套脚本 16 过 / 17 不过、11 过 / 20 不过(Linux Agent 上 `reins_run_command` / `RunCommand` / `StreamCommand` / `Sysinfo` 全是 `POST /api/tasks: HTTP 400`)。

**第五轮第二批(2026-12-22,Relay 调度)**:30 测(relay 27、internal/taskstore 3),900 → 930;对象是 Agent 工作池满之后 pending 任务的去向与投递记账,每条先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-22 Relay 调度`。这一批的方法教训:
- ★**自己的修复也要从头审读**:修完、用例全绿、变异杀光之后把 diff 再读一遍,发现三处自己引入的问题——补投「一出错就停」让过不了租户闸的任务永远挡在队首(等于换一种形式把「卡在 pending」带回来)、两条补投抢同一条任务时输掉的凭据被白扔、帧写不出去还接着往下写;每处先补红用例再修。全绿只说明用例问过的问题都答对了。
- ★**对照要对着正确的基线**:第一次拿 `ad70775`(第四轮修 SDK 任务 ID 之前)当「修前」,60 个并发只产生 4 个不同的任务 ID、58 个协程在轮询同一条任务——「58 个完成」是被上一批的缺陷搅乱的假象;换成 main(`e08881a`)才复现「52 个卡到超时」。修前证据用的树必须是这个分支真正分出来的那一个。
- ★**端到端的「前提」项不过,先看是不是平台太快**:Linux 上 `echo` 几毫秒就跑完,60 个并发占不满 4 个位置,整段 0 次拒收——「全部完成 / Attempt 都是 1」是绿的,其实没走到补投;给每个任务睡 0.5 秒之后才真的经过「被拒 → 等空位 → 补投」。并发阶段要有一项证明「池真的满了」,否则那一段是没测到东西的绿。
- ★**等「状态变了」不等于等「处理走完了」**:在途计数在状态转换之后才更新;「在途在写帧之前加」那条用例等到状态回到 pending 就放行,减在途那一下可能还没落——变异体 M21 在 Windows 上杀、在 WSL 上漏。改成等拒收处理的最后一步(补投会列一次 pending,用存储装饰器发信号)再放行,两个平台连跑都确定地杀。
- ★**变异体挂错用例 = 假存活**:M29「一出错就停」挂在「过不了闸」那条用例上存活——那种任务现在在挑任务时就滤掉了,补投里不会再出这种错;能走到那一行的是超过最大投递次数的任务。每条变异体要挂在真正走到那行代码的用例上。
- ★**用例的前提让用例自己说**:「输掉竞争」那条第一版拿 `probe` ×2 当「两个空位」——`probe` 是「至少一个」不是「加一个」,凭据只有 1 个,怎么修都不过(假红);改成 `slotFreed` ×2,并断言凭据数是 2。前提错了的红不是红证据。
- ★**门禁跑在中途版本上也有价值,但最终代码上必须重跑**:第一遍门禁跑的是第二版之前的代码,逮到 4 条 staticcheck 和一处测试收尾的数据竞争(`httptest.Server.Close` 不等被劫持的 WebSocket 上的处理函数,迟到的 NACK 读 `s.db` 撞上 `Close` 写它)。
- **真机端到端的修前 / 修后**:真实 Relay + 真实 Agent + 仓库外的 SDK 探针,Windows 12 项、Linux(WSL2,dash)12 项;修前同一套脚本两个平台都是 6 过 / 6 不过(60 个并发 Windows 只完成 8 个、Linux 完成 12 个,其余卡到调用方超时;Attempt 全是 2;短任务卡 78 秒)。

**第五轮第三批(2026-12-22 ~ 23,任务 ID)**:33 测(relay 22、internal/taskstore 6、internal/uniq 2、cmd/reins 3),930 → 963;对象是任务 ID 与「创建不覆盖」,外加顺着「拿时钟当 ID / 名字」扫出来的同类(cron 规则 / `task run` / 批量与 DAG 作业 / shell 会话 / 传输 ID / 自动版本号 / 自动快照名),每条先写红测试再修,账目在 CHANGELOG `[未发布] — 2026-12-23 任务 ID`。这一批的方法教训:
- ★**查到一类毛病,按「同类写法」把全仓再扫一遍**:任务 ID 查完之后以为收工,按「用时钟当 ID / 名字」(ID / name / key 的赋值里出现 `time.Now`)再搜一遍,又找出 cron 规则的自动 ID 与新建、`task run` 的任务 ID、批量 / DAG / shell / 传输的 ID、更新仓库的自动版本号、CLI 的自动快照名——第四轮把 CLI 的任务 ID 换成 `uniqueNano` 时就漏了 `task run` 这一处(当时没有「每个入口都经过它」的用例)。同类扫描的收尾标准是 grep 结果为零,不是「想不出来了」。
- ★**「查重」与「写入」之间的窗口靠等是排不出来的**:并发的同 ID 提交要确定地落在那个微秒级窗口里,得把它们卡住——存储装饰器让 N 个请求全部过完查重再一起放行(`barrierStore`);同一个办法用在 cron 规则(接缝 `beforeCronRuleSaved`)和更新仓库(接缝 `beforeCreateBinary`,只靠「先查后建」的变异体 N21 要靠它才确定地死)。并发的「创建不覆盖」没有这种卡点,用例过了也只是没撞上。
- ★**变异体「编译不过」不算杀**:N22 / N29 删掉一段代码后 `errors` / `fs` 成了未使用的 import,跑器报 BROKEN——改成保留 import 的写法重跑才是真杀。跑器把 BROKEN 单独计数就是这个用处。
- ★**「ID 生成器坏了也不覆盖」是另一层,要单独验**:把 `uniqueNano` 钉成不动的时钟,电源操作 / cron / 脚本库 / 更新四条入口撞号时报错而不是覆盖先来的那条——只验「ID 不撞」的时候,这一层是没有用例的。
- **红测改了文本就在修前代码上重跑红**:快照那条用例从「采两次」扩到「采三次」之后,把修好的文件临时换回「只有时钟缝」的版本重跑一遍红,再放回去(逐字节核对)。
- **改 Go 文件之前先停门禁**:第一遍门禁跑了一分钟,收尾扫描又找出要改的地方——停掉、改完、在最终代码上重跑;在旧代码上跑绿的门禁不算数。
- ★**自己的修复也要从头审读(又一次)**:修完、全绿、变异杀光之后把 diff 再读一遍,发现同步批量端点里落盘失败的目标被跳过了,「已提交」计数却在落盘之前就加了、审计也照记一笔——任务其实没建出来(更早之前 `SaveTask` 的错误被整个丢掉)。补红用例(存储装饰器让一台落盘失败)再修,变异 2 处。
- ★**自己新写的用例也会偶发,门禁会逮到**:第二遍门禁的 Windows 步骤红了一条本批新用例(`TestPostTaskSameIDConcurrentOnlyOneWins`):POST 返回时任务帧还在路上,用例立刻去数假 Agent 收到的帧(本机连跑 40 遍才碰上一回)。数「对方收到什么」之前先等它收到;门禁停掉之后 WSL 里那一半要单独清(`wsl-gate-procs.sh`,按工作目录认,不按进程名)。
- **真机端到端这一批没有做**:对象都在 Relay / CLI 进程内,用例是真 Relay + 真 WebSocket + 真 bbolt / 真文件系统;真实 Agent 上这一批只改了 Relay 发出的 ID 的取值。
- ★**门禁在 Linux 上逮到一个既有的崩溃,Windows 全绿不算完**:Windows 947 PASS 之后 Linux 的 relay 普通跑与 `-race` 跑都段错误退出(`fatal error: fault`,调用栈 `json.Unmarshal ← GetTask ← deliverTask ← handlePower`)——`GetTask` / `GetResult` 在 `View` 返回之后才解析 `bucket.Get` 给的字节,而那块字节指向 bbolt 的内存映射,只在事务期间有效;并发写入让库扩容、旧地址被解除映射,读到就是段错误。撞上它的是「同时提交 40 个电源操作」(读任务与写入撞在一起的概率最高),同一个缺陷从 7-22 引入 bbolt 持久化起就在。修法是把解析挪进事务;按「同类写法」扫过全仓——bbolt 的读事务全仓只有 `store.go` 里 9 处,其余 7 处本来就在事务里解析或拷贝。
- ★**复现这个崩溃要先懂 bbolt 的内联桶**:第一版用例在接缝(读事务刚结束)里把库写大,修前代码却不崩——太小的桶(值 < 1/4 页)被内联在父节点里,只读事务打开时会拷一份到堆上,`Get` 给的字节是堆上的副本,事务结束之后照样能读;把桶写到几 KB 才复现(仓库外的探针逐字节看 `/proc/self/maps` 定的)。
- ★**「写大」的用例对 `GetResult` 不确定**:扩容之后新映射可能盖回旧地址,失效的那块内存里数据还是对的——把 `GetResult` 改回去的变异体 N44 拿它去杀、活了下来;改成在接缝里关库(映射一定被解除)的两条用例(任务 / 结果各一条)才确定地死。用例杀不死变异体时先问「这条用例的杀法是不是概率性的」。
- ★**wsl.exe 的参数里带 `|` 会变成管道**:`wsl.exe … bash x.sh pkg 'A|B' 3` 到了 WSL 里被拆成三条命令(退出码 127、`$3: unbound variable`),第一遍还以为跑过了——正则写进文件、参数传 `@/mnt/d/…/x.txt`;看退出码,别只看最后一行有没有 `ok`。

**第五轮第四批(2026-12-23,任务存储关闭)**:3 测(都在 internal/taskstore),963 → 966;对象是 `Store` 的关闭路径,账目在 CHANGELOG `[未发布] — 2026-12-23 任务存储关闭` 节。这一批的方法教训:
- ★**并发用例把所有操作混在一起轮着调,杀不死「某一个方法没持锁」**:第一版用例 12 个协程轮着调 24 个操作、中途关库——修前代码上必红(20 份数据竞争报告),但变异守护里「只去掉一个方法的锁」的 4 个变异体全部存活:没持锁的那一次读 `s.db` 被别的访问挤出竞态检测的窗口。改成每个操作单独一轮(8 个协程只调它)才全杀、连跑两遍都是。并发用例的「修前红」和「守得住每一个变异体」是两回事。
- ★**Windows 全绿不算完(又一次)**:这条缺陷在 Windows 上不带竞态检测完全看不出来(用例修前修后都绿)。给「关库要等正在进行的读取返回」补了一条靠接缝的用例(`afterReadView` 把一次读卡在「事务已结束、还没返回」上),修前在 Windows 与 Linux 上都红——并发语义里能靠卡点确定地验的那部分,不要只交给竞态检测。
- ★**改并发语义会波及既有用例**:上一批两条「读事务刚结束 store 被关」的用例在接缝里调 `Store.Close`——`Close` 一旦要等读方法返回,就成了自己等自己(读方法持读锁、`Close` 等写锁、读方法在等接缝返回)。改成关底层的 bbolt 库(验的仍是「解析在读事务里做完」),变异体 N43 / N44 在改过的用例上仍然杀死。改锁之前先把「谁会在持锁期间回调出去」过一遍。
- **变异体清单的三种「编译不过」**(这次三个都踩了):清单里重复声明跑器已有的常量、清单末尾多写一个 `];`、单个替换对套了两层方括号——跑器报 BROKEN 或语法错误。清单的结构约定照着上一份能跑的抄,别凭记忆写。

**第五轮第五批(2026-12-23,传输与隧道的通道登记表)**:24 测(Relay 20 / Agent 3 / CLI 1),966 → 990;账目在 CHANGELOG `[未发布] — 2026-12-23 传输与隧道的通道登记表` 节。这一批的方法教训:
- ★**从外面打不到的分支,变异体会替你指出来**:Agent 侧「登记时不存在才登记」是并发两次 open 的兜底,前一道拨号前的检查已经把顺序的重复挡住——变异实验去掉它,只走 `HandleOpen` 的用例照样绿。这个窗口中间隔着一次真拨号,从外面没法确定地卡住,只能直接调 `add` 验。兜底逻辑要么有一条直接调它的用例,要么就承认它没被守着。Relay 侧到期检查的「到点时发现有人在读就不关」同理(计时器在轮询流接上时停掉,从外面没法让它正好在那一毫秒点火)。
- ★**「修了」之后顺着同一条线再问一句「还有没有下一个窗口」**:这一批头一版加了「没人在读时丢帧」,看着把「隧道帧挡住 Agent 连接」修完了;再把「轮询流在读、Agent 正按背压等着,这时轮询流断了」想过一遍,才发现处理函数只在进等待之前看一次「有没有人在读」——等进去之后消费者走了它不知道,还要等到 60 秒到期。★这条从 HTTP 外面写成的用例修前修后都绿(轮询处理函数走了之前还会顺手取走一两帧,生产者多数时候正好趁空隙重新看到「没人读」),换成直接对会话验才确定地红。时序上撞运气的缺陷,端到端用例绿了不算证伪。

**第五轮第六批(2026-12-23,Agent 控制面)**:11 测(Agent 11),990 → 1001;账目在 CHANGELOG `[未发布] — 2026-12-23 Agent 控制面` 节。这一批的方法教训:
- ★**「会不会带崩进程」放到子进程里考**:panic 带崩的是整个测试进程,测试进程里没法既带崩又断言。用例的场景在子进程里跑(`exec.Command(os.Args[0], "-test.run=^名字$")` 加一个环境变量),父进程只看退出码和输出——修前子进程退出码 2、输出里有 panic 与协程栈(两条栈分别证实了「`TrySubmit` 协程 → `runTask` → `Dispatch`」和「`recvLoop` → `connectAndServe` → `Run`」两条路径)。
- ★**数协程要按协程块数,不能数栈里的函数名**:同一个协程的栈里写协程的函数名出现两次(帧本身 + 「created by …」)——按字符串数,3 个泄漏数成 6 个。第一次量出来的数和预期对不上时先把数法验证一遍(这次是写了个一次性的诊断用例把栈打出来看)。
- ★**时序缺陷用「把回调压住」卡成确定的**:「Wait 一返回就发 Exit、不等读协程」是个赛跑,直接跑多半看不出来。让输出帧的回调阻塞在一个通道上(= 网络写还没完成),进程这时已经退出——Exit 先发就确定地暴露;修前那一遍还顺带看到尾部输出整个丢了。先保证红是确定的红,再修。
- ★**同一个缺陷在相邻代码里还有没有**:读数据连接的重连循环时去对照主连接怎么做的(主连接早有「稳定 60 秒后复位退避」),数据连接没有;读会话的退出路径时对着 `cmd.Wait()` 的文档核了一遍读写顺序。同一类处理在两处各写一份时,拿修过的那处当检查表去读另一处。
- **修前红取在「基线 + 只供用例用的挂点」上,要在证据里写明**:新用例引用了还不存在的挂点(退避等待函数、登记方法),纯基线编译不过——先加挂点(行为未改)再取红。挂点本身不改行为,但要靠变异体和读 diff 确认这一点。
- **每条红都要对得上预期的原因**:这一批用例自己写错过两处(「缺 ID」的票据给了 ID、按最新序号判断是哪一段结束)——红的原因和预期不一样时先怀疑用例。

**第五轮第七批(2026-12-23,PowerShell 反馈面)**:32 测(executors 21、client 4、cmd/reins-mcp 5、cmd/reins 1〔CLIXML 的 2 条挪去 internal/clixml,那一行净 -1〕、internal/cmdpolicy 1;改写的 5 条既有用例不计数),1001 → 1033;账目在 CHANGELOG `[未发布] — 2026-12-23 PowerShell 反馈面` 节。这一批的方法教训:
- ★**先量「调用方实际拿到什么」,再谈解法**:问题问的是「模型对 PowerShell 不熟」,量下来一大半是工具没把实话交给模型——stderr 丢了、位置算错了、语法错误没有行列号。58 个探针脚本 + 把四种调用方式放在同一批脚本上对拍,才定的方案;凭印象会先去做提示词。
- ★**「藏得住」要实测**:`Get-Variable` 不带 `-Scope` 会连父作用域的变量一起列——把包装脚本的变量挪到全局作用域之后,列出来还是 6 个;改成「记 `$?` 的那句直接 `exit 1`、不借全局变量,用完的变量在用户脚本开跑前删掉」才降到 1 个。第一版的断言写的是 0,实际做到的是 1(脚本块自己躲不掉),断言跟着实测改成 1。
- ★**补量补出来的问题,红用例要取在新实现上**:BOM、包装脚本的变量、`<` 的提示三条是实现做完之后才量出来的,各自先写了红用例再改——不是在老调用方式上红过一次就算数。
- ★**变异体存活只说明「手头的用例杀不死它」**:第一轮 10 个存活里有真缺口(不带括号的 `switch $x { … }` 里的顶层 `return` 认不出来,「失败后 return」的退出码会从 1 变成 0)、有断言太弱的用例(两条)、也有多余的代码(三处)——同一个「存活」三种处置:补实现、补断言、删代码;「等价」要说得出为什么等价,说不出的不算。也有判错的:「点源之后按 `$?` 退出」被对拍表判成多余删掉了,全量测试跑出 Defender 那条红才找回来(对拍表里没有「调用脚本块这一句自己出错」的情形)——变异体存活只说明「手头的用例杀不死它」,删不删代码要再看一眼它防的是什么。跑器的判定规则把测试输出里的「syntax error」字样当成了编译错误(5 个被杀的被记成「编译不过」),改成「测试自己红了就算被杀」。
- ★**验「前面有东西拦着」的用例,后面那一步不能有副作用**:既有五条用例登记的是真 PowerShell 执行器、只断言「不成功」——`Stop-Service -Name WinDefend -Force` 默认策略里没有规则,每次测试都真的执行,是测试机上的 Defender 在拦(老调用方式下进程起不来:`fork/exec … Access is denied`;新调用方式下 AMSI 报「此脚本包含恶意内容」);`Format-Volume -DriveLetter C` 也真的跑过。在提权的终端里跑 `go test` 就是另一回事。现在登记的是只记录的执行器,并断言它 0 次被调用。
- **门禁的每一步都要有「本机跑不了时拿什么顶」的答案**:WSL 卡死之后 lint / vet / 交叉编译改在 Windows 上对着 LF 副本跑(golangci-lint 从源码构建 CI 同版本),Linux 测试与竞态以 CI 为准,文档里写明哪些数是推算的。
- **写进 Go 源码注释里的「看不见的字符」会让整个包编译不过**:注释里原样贴了 BOM(为了说明报错长什么样),`illegal byte order mark`——描述不可见字符时写 `U+FEFF`。
- **命令行 / heredoc 里写带转义的 JS 会被吃掉一层**:修正变异体锚点的脚本用 heredoc 写,`\\t` 到了 JS 里成了真制表符,锚点全对不上——带转义的内容一律用写文件工具落盘。

**文档更正(2026-12-24,只改文档)**:所有者问「规模化面建设得如何」,对着代码核了一遍——README 中英文、DEPLOYMENT.md、站点首页和这份 AGENTS.md 都写着「多 Relay 通过 Redis 共享 TaskStore + Pub/Sub 事件联邦,已实现并有测试」,而 go.mod 里从来没有 Redis 客户端,两份草稿(redis_store.go / event_federation.go)在 v4.2 就删掉了。全部改成实情(单 Relay 是目前唯一的形态;Agent 的 relay_urls 只是连不上就换一个,各 Relay 状态不共享;单 Relay 的上限没有压测数据)。教训:**「已实现」要拿 go.mod 的依赖、文件在不在、测试在不在三样对着看**;同一份文档里相隔几十行就有一句「实测仍待环境」,前后矛盾本身就是信号。账目在 CHANGELOG `[未发布] — 2026-12-24 文档更正` 节。

**第五轮第八批(2026-12-24,Agent 配置与服务控制)**:16 测(agent 106 → 117;删 5 条只测了测试辅助方法的),1033 → 1044;账目在 CHANGELOG `[未发布] — 2026-12-24 Agent 配置与服务控制` 节。这一批的方法教训:
- ★**子代理的候选清单只能当线索**:两条是读代码就坐实的(`attempt++` 加在副本上、服务管理命令写死名字),一条读了代码才知道要改主意(「服务模式不校验配置」没照 install / run 的办法拒绝启动——无人值守的 Agent 因为一处笔误失联更糟,改成修正并告警),还有几条读下来是要留所有者的取舍。每条都先写红用例。
- ★**本机开不了竞态检测器时,拿 CI 当取红的运行器**:带一条还没修的用例开草稿 PR,CI 报了 `WARNING: DATA RACE`(tunnel.go:190 读、回调被换掉那一行写),修后同一条 CI 变绿。代价是多跑一遍 CI(约 3 分钟);确定性断言(配置被改写)本地就能红,不必等 CI。
- ★**「只转发」的入口先落地,用例打在它上面**:新函数还不存在时红用例编译不过。先加一个行为不变的薄入口(`setupAgentCertsWithRetry` 只调一次原函数、`loadServiceConfig` 只读文件),用例打在它上面——红的只能是行为。
- ★**「验证 flush 失败时放回队列」的用例根本没调 flush**:`TestResultQueueFlushFailureRequeues` 只做了 drain → requeue 的往返,而这两个方法生产代码里一次都没调过——连同三条只测辅助方法的用例一起删掉,换成真的对着关闭的连接反复 flush。用例的名字说了什么,得对着它调的东西看一眼。
- **修完之后才补的用例,用一次性变异体反证**:Relay 拒绝不重试 / 续签 / 注册失败不落盘 / 超时的接线——5 个变异体(不看 CA 解析结果、503 也重试、拒绝了也重试、不带超时、地址非法不报错)全部被杀。
- **直接拿结构体构造的对象,加字段时要留退路**:用例里有 `&Agent{cfg: …}` 不经 `NewAgent`;给 Agent 加「当前 Relay」字段后,这些用例以「连不上」的形式红——取值要能退回配置里的值。

**第五轮第九批(2026-12-24,自更新与看门狗)**:20 测(agent 117 → 134、relay 397 → 400),1044 → 1064;变异守护 22 处(全杀);账目在 CHANGELOG `[未发布] — 2026-12-24 自更新与看门狗` 节。这一批的方法教训:
- ★**同一条链两头各自取红、各自修**:「操作员改 Host → Relay 把地址写进任务 → Agent 带凭证去取」先在 Relay 侧取红(`download_url` 里出现了 `attacker.example`),再在 Agent 侧取红(别的主机收到了 `Authorization: Bearer …`),两头都修——先升哪一头都挡得住,旧 Agent 配新 Relay、新 Agent 配旧 Relay 都安全。
- ★**变异体存活先问「用例漏了什么」,别急着定性成等价**:「不按实际字节数拦」的变异体首轮存活——用例只断言了「报错、不留文件」,而删掉限读之后事后检查照样报错;要钉的性质是「读够上限就停」(不然防不住磁盘被写满),补上「对方没能把 256MB 倒完」才杀掉。
- ★**拿旧测试对变异体跑一遍,「空过」要说准**:审计「新的在前」的第一条断言外层条件永远不成立;可把排序反过来拿 HEAD 上的测试跑,整条用例是红的——后面分页那段还有一条断言拦着。空过的是那一条断言,不是「排序反了也没人管」;照子代理报告的口径写就是夸大。
- ★**接缝没铺到的地方,测试会去动真的东西**:验「落位失败时旧版本要回去」的第一版用例报的是「落位失败却报成功」——`execUpdate` 里取当前可执行文件的还是 `os.Executable()`,用例真的把测试程序自己的二进制挪成 `.old-running`、换成了一个 13 字节的假文件(进程还在跑,没炸)。幸好断言是「必须失败」;接缝(`currentExePath` / `updateMarkerPath`)要先于用例铺满整条路径。
- **坏掉的变异体不算数**:三个变异体首轮是编译不过(删了一段代码留下没用的变量 / 引用了不存在的 `err`)、一个锚点撞了三处,重写后才各归各位——汇总里的 `BUILD-FAILED` / `ANCHOR-MISS` 一律当成「没测」,不能记进「杀死」。
- **三处「换不进去怎么办」抽成同一个函数**:看门狗 `rollbackSlave`、健康自检 `RollbackUpdate`、`execUpdate` 落位失败各写了一遍,两处是错的、一处不看结果;现在是同一个 `putBackInPlace`(改名,不行就按字节拷回去,两样都不行返回错误),三条路径的用例都对着它验。

**第五轮第十批(2026-12-24,文件传输会话与对负载敏感的断言)**:3 测(agent 134 → 137),1064 → 1067;账目在 CHANGELOG `[未发布] — 2026-12-24 文件传输会话` 节。这一批的方法教训:
- ★**「对负载敏感」先在负载下跑,再决定改不改**:`GOMAXPROCS=1` / `=2`(协程抢同一两个 P,不动别人的机器)把子代理点名的 10 条各跑 15 ~ 200 遍,合计约 1000 遍,没有一条红——假红没复现,不改。这类写法真正的问题是空过(负载下「还没发生」被当成「不会发生」),而空过是跑不出来的,只能读代码:十处里两处是「结果一到就睡固定时间」,改成先等结果处理完;一处本来就先等状态;三处的睡眠只管送达。
- ★**变异体要打在真正的防线上**:`pumpIfRefused` 里的 `isRefused` 只是省事,真正的闸是 `pumpPending` 里的 `backlog.take`(没凭据不投)——只把前者改成「一律补投」,用例照绿,看着像「用例空过」,其实是等价变异体;两处一起改(补投 + 不要凭据)才红。改测试前后各对同一个变异体跑一遍。
- **占位要在一开始就放进表里,而不是最后再查一遍**:`HandleInit` 中间有十来个提前返回,「先查有没有、最后再登记」的两步写法在并发下会漏(直连路径的 init 是多个协程同时进来的);先放一个占位会话(查与占在同一段锁里),建成的会话覆盖它,没建成的收尾时撤掉。

**第五轮第十一批(2026-12-24,文件传输的收尾)**:16 测(agent 137 → 149、relay 400 → 403、cmd/reins 225 → 226),1067 → 1083;账目在 CHANGELOG `[未发布] — 2026-12-24 文件传输的收尾` 节。这一批的方法教训:
- ★**处理函数起了协程往响应里写,返回之前必须等它退出**:net/http 在处理函数返回时把响应的缓冲回收进池子;协程接着写,轻则写进别人正在用的缓冲,重则空指针——而且是在处理函数起的协程里,net/http 不接,整个进程退出。这一条读代码时只是「觉得不对」,把时限调短跑一遍才看到崩溃。
- ★**断线之后还要发的信令,ctx 要单独建**:连接断了,请求的 ctx 已经取消;拿它给另一头写「停下」,`select` 两个分支都就绪时随机挑——实测 30 次里丢 13 次。一律用 `context.Background()` 加短超时。
- ★**定时清扫的「阈值」和「多久扫一轮」是两个数**:阈值写 2 分钟、扫描挂在 30 分钟一轮的别的任务上,实际生效的就是 30 ~ 60 分钟;把间隔抽成变量、在用例里调短,才量得出来。
- ★**把间隔调快之前先想清楚「谁会被误伤」**:清扫从 30 分钟一轮改成 30 秒一轮,正在发的下载落在两次进度回调之间的空档里就会被掐掉——同一个批次里补上「正在发的不算空闲」,否则是拿一个缺陷换另一个。
- **变异体存活不一定是用例空过**:这一批 21 个里活 3 个,都是「另有保险兜住的那一层」(掐断连接 / 写时限;先停流 / ctx 检查 / recover;写失败就停 / 请求取消那一头)。把保险一起去掉的双变异体才被杀——分层保险要按组合去看。
- **假 Agent 的测试里,应答头要等第一笔数据才发得出去**:同步等 `http.Post` 返回再去放行 Agent 的数据,两边互等 30 秒(假 Agent 的 ctx 到期)。请求放协程里,先等 init 到了再放行。
- **`select` 两个分支都就绪时随机挑**:写取消信令的用例连发五次才量得出丢失;一次绿说明不了什么。

**第五轮第十二批(2026-12-24,传输被拒绝时带种类)**:10 测(proto 46 → 48、agent 149 → 153、relay 403 → 404、cmd/reins 226 → 229),1083 → 1093;账目在 CHANGELOG `[未发布] — 2026-12-24 传输被拒绝时带种类` 节。这一批的方法教训:
- ★**「终态」要两个方向各写一遍,断言要看「有没有多调一次」**:上传方向早把策略拦截当终态(不回落),下载方向漏了——退出码照样对(中继那头再拒一次),所以没有任何用例红。写「不回落」的用例要数中继接口被调了几次、看 stderr 有没有那句「回落中继路径」,只看退出码永远发现不了。
- ★**状态码承载语义时,一个意思散在几处要逐处核对**:Relay 回 403 的那一行、直连握手的那一行是两份代码;CLI 把 403 当终态的判断散在上传 / 下载 / 分片三处。只改其中一处,另一头还在按老意思翻译——改完按「这个状态码在这里被当成什么意思」列一遍。
- **旧版本的回退路径要有自己的用例,而且要让两路信号故意对不上**:种类是新字段、旧 Agent 不带;「按原因里的固定说法认」是一张单独的表。用例里放几个「种类与原因说法不一致」的,才钉得住「种类优先」(只按原因认的变异体就是被这两个杀掉的)。
- **映射函数对「认不出」的落点要单独钉**:`RefusalHTTPStatus` 认不出的种类 / 原因落 500 还是 403,决定了 CLI 报普通错误还是策略拦截——单写一条「任何认不出的都不是 403」的用例(变异体把默认值改回 403 就靠它被杀)。

**第五轮第十三批(2026-12-24,分片传输的收尾与续传)**:27 测(cmd/reins 229 → 252、internal/wsx 5 → 9),1093 → 1120;账目在 CHANGELOG `[未发布] — 2026-12-24 分片传输的收尾与续传` 节。这一批的方法教训:
- ★**「先写临时文件再改名」只防了一半**:它防的是「写了一半」,校验要放在改名之前,否则拼错的文件照样顶替目标——上传的远端合并脚本早就先写 `.merging` 再改名,却是在改名、删分片之后才算哈希;下载的合并连临时文件都没有。写「校验」的用例要问一句:校验失败的那一刻,目标位置上是什么。
- ★**续传只看「大小对得上」等于没看**:分片的大小由切法决定,换一版文件大小照样对得上。续传要按内容认(远端能算哈希就算哈希;本地的分片记下属于哪个文件的哪个版本),认不出的一律重传——重传一遍比拼出一个错文件便宜。
- ★**「重试也没用」的判定要跟着修法一起回头核对**:第四轮把所有 `MERGE_FAIL` 归成结构性失败(那时重试只是把同样的失败再走一遍);续传按内容认片之后,哈希不符的那一种就值得重试了。
- ★**并发里「先取消、再报错」是一个丢错误的窗口**:等待方是被取消唤醒的,醒来只看一眼错误通道;取消和投递在两台核上各走各的,等待方先醒就看到空通道、当成「全部完成」。真机端到端里撞上一次,同一个操作单独复现 12 遍没撞上——这类问题不靠复现,靠「叫停的那一刻错误必须已经取得到」的契约测试(把两个动作的先后写进一个类型里,六处调用点只剩一个入口)。
- ★**真机端到端的 FAIL 先分清是脚本还是产品**:这一遍 7 步里 4 步红——3 步是脚本自己的毛病(锁文件的辅助进程留下 0 字节文件、没有凭据时 CLI 拒绝清被锁住的分片),1 步是真问题。逐条看日志定性之后再动手,别把脚本毛病当产品 bug 修,也别反过来。
- ★**变异体「存活」先查工具**:运行器从根目录读测试名的正则文件,新的正则写进了子目录,5 个变异体只对着两条旧测试跑——放错位置不报错(锚点对不上是显式报的,正则文件不是)。「全杀」之前先确认每个变异体跑的是该跑的测试。
- **断言要让两种行为给出不同的数**:「每片重试 1 次」时,被拒绝后重试与不重试的请求数一样(都是 1),变异体杀不死——改成 2 次才分得开。
- **自己写的清理函数,先拿「名字的基准」验一遍**:清分片的函数拿整条路径当前缀去比文件名,一个都删不掉——是「不该留下分片」的断言逮住的。
- ★**CI 上红的既有测试不是「重跑一遍绿了」就完事**:红的那条(`relay` 的 `TestDownloadEndsWhenTheAgentGoesAway`)不在这批改的包里。本地循环 6000 次撞上 3 次,把 goroutine 栈打出来才看见处理函数卡在等一个已经退出的 writer 回值——「不在这次改动的范围里」只说明不是这次引入的,不说明它没问题。
- ★**「发给已经退出的一方」要立即失败**:writer 一退出,队列里的消息就没人写出、没人回值,调用方只能等自己的 ctx 超时——每一个「短 ctx 的通知」都变成固定的等待。修在源头(写引擎自己知道 writer 退没退),比在每个调用点判断连接状态可靠。
- **低概率的时序问题,先让测试自己说出卡在哪**:把那条测试复制一份,超时的时候 `runtime.Stack(buf, true)` 把全部 goroutine 的栈写进文件,循环几千次——比对着日志猜快得多,也比「重跑到绿」诚实。
- **测试收尾别用关闭握手**:`newLoopback` 的收尾用 `Close` 要等对端回关闭帧(最多 5 秒),服务侧没有谁在读就白等——每条用例 5 秒;改成 `CloseNow` 之后写引擎这一包 48 秒 → 8 秒。

**第五轮第十四批(2026-12-25,远端任务的超时随文件大小走)**:5 测(全在 cmd/reins:252 → 257),1120 → 1125;账目在 CHANGELOG `[未发布] — 2026-12-25 远端任务的超时随文件大小走` 节。这一批的方法教训:
- ★**「要读一遍整个文件」的任务,超时不能是常数**:数据量决定耗时,固定值总有一个文件大小开始不够;不够的时候丢的往往不是这一步本身——查哈希超时丢的是整文件校验,合并超时丢的是整轮重试。按「基础秒数 + 数据量 ÷ 假设的最低速率 × 过几遍」估,只放宽、不收紧(小文件的余量照旧)。
- ★**降级要在用户最后看得到的地方留痕**:查不到哈希时「不做整文件校验」只在开头警告一次,收尾照样打「✅ 完成」、退出码 0——开了进度输出之后谁也看不到开头那句。收尾再说一遍;退出码要不要分,是所有者的决定。
- ★**没有慢盘,就换个法子把「算得慢」做出来;限速是上限不是定值**:`Get-FileHash` 读缓存里的文件是 CPU 瓶颈,把 Agent 放进按 CPU 速率限速的 Job 里就是一台「慢机器」(整个系统的负载不超过那个上限)。可 1% 的上限下同一个哈希有 37MB/s 也有 75MB/s(看机器空闲程度)——第一遍真机因此没复现(6GB 的哈希 82 秒就算完了,没到 120 秒);在同一个 Job 里放一个空转线程抢份额,才压到 30 ~ 42MB/s。
- **演示脚本的「过」也要看它量的是什么**:第一遍 R2(修后的 CLI)报「查哈希 129 秒算完,比 120 秒长」——那是从 CLI 启动算起的,含了不限速的查大小,哈希任务本身只有 82 秒;改成从限速生效那一刻算(第二遍 145 秒)。量错了对象的「过」比「没过」更危险。
- **变异体的锚点**:正则锚点在 JS 字符串里反斜杠要写两遍,而经命令行 / heredoc 写文件时双反斜杠又会被折半——这一批三条正则锚点因此写坏过(正则没编译过);换成用 `String.fromCharCode(92)` 现拼才对。另有一条只删了 else 的开头、没删收尾的花括号(编译不过,报的是 BUILD-FAILED,不是被杀)。锚点简单的就用字面量。
- **新函数的算术测试不是红先行,预期值要单独核一遍**:算术测试里 2GB 过三遍「应得 444」——忘了还有「不小于修前的 600」这条下限,实现是对的、测试的预期错了。第一次跑就露出来,但这类测试没有「修前是红的」替它把关。

**第五轮第十五批(2026-12-25,孤儿分片清扫)**:9 测(全在 agent:153 → 162),1125 → 1134;账目在 CHANGELOG `[未发布] — 2026-12-25 孤儿分片清扫` 节。这一批的方法教训:
- ★**对着文档逐行核代码,比再读一遍代码更容易找到毛病**:这一批是核 README 能力表「每 30 分钟清理 2 小时前的残留 `.ftpart*`」这一行时看出来的——「残留」与「还在进行的上传里早已传完的分片」在文件属性上分不出来;顺着「残留」的意图读代码,不会去问「在途上传的分片长什么样」。
- ★**「不活跃」不等于「没人要」:判断能不能删,要看它属于的那件事还在不在进行**——分片的归属是「同一次上传」,不是「这个文件的路径此刻是否被占用」。按家族记最近一次动静,比逐个文件看时间对。
- ★**自动删除只删自己写过的**:按名字猜「这像是我的临时文件」(以 `.part` 结尾)就会删到用户的东西;分得清的按形状认(分片名是功能自己起的),分不清的只认自己写过的。代价(跨重启的半成品不清了)如实入档、留所有者定。
- **变异体的改法要让代码还能编译**:三条变异体把变量改成未使用(「未使用」是编译错误,报的是 BUILD-FAILED,不算被杀)——换成「键写错」「条件永假但变量仍被读」这类能编译的写法;一条(已满快路径收尾不划记录)第一遍确实存活,补了测试才杀掉。
- **bash 的索引数组下标是算术表达式**:`n[$side]=…` 里 side 是 `old`,在 `set -u` 下报的是「old: unbound variable」;下标是字符串就用 `declare -A`。

**第五轮第十六批(2026-12-25,整文件下载半截不报成功)**:8 测(relay 3 + cmd/reins 4 + client 1),1134 → 1142;账目在 CHANGELOG `[未发布] — 2026-12-25 整文件下载` 节。这一批的方法教训:
- ★**同一个功能修过两遍,第三条路径照样漏着——修的时候按「功能」把所有路径列出来,不要按「撞上的那条」修**:下载有三条路(分片 / 直连 / 整文件走中继),分片与直连都补过「对长度」,整文件走中继这条一直只看「读的时候没报错」;是顺着上一批的「查不到远端哈希」往回读下载代码才看到的。
- ★**「没报错」不等于「传完了」:流式的应答要自己说清「我结束了」,收不到这句话就不能当完整的**——Relay 的处理函数在 Agent 断线时正常 return,HTTP 层就把它包成一个完整的应答;服务端知道没传完(日志、指标都记了失败),客户端却无从知道。修在两头:服务端不让它正常收尾(掐断),客户端对长度——中间的代理可能把掐断「理顺」,所以两道都要。
- ★**写文件先写临时名、下完再顶替:任何「下载到用户给的路径」都要这样**——直连与分片早就如此,整文件这条路还在一开场就截目标文件。同一个功能里的几条路径,做法要一致。
- **后台脚本的停止要按进程核实**:用任务面板停,只停掉了外层包装,里层的 `bash` 还活着,和重跑的那份共用同一个产物目录、互相杀对方的 Agent——结果表里同一个场景一行 DEFECT 一行 BAD。停完按命令行查一遍(`Get-CimInstance Win32_Process` 过滤命令行),按 PID 清;`taskkill /IM` 按映像名杀之前先确认同名的只有自己的。
- **测试环境挪了位置,默认值跟着变**:Agent 换了目录(为了带限速的配置文件),默认允许的根从原目录的 `workspace` 变成新目录的,上一轮放好的远端文件被路径策略拒绝——脚本按「等文件长到 N 字节」干等了 90 秒;等待循环里要加「对方已经退出就别等」。

**第五轮第十七批(2026-12-25,不带哈希的上传不能续传)**:3 测(全在 agent:162 → 165),1142 → 1145;账目在 CHANGELOG `[未发布] — 2026-12-25 不带哈希的上传` 节。这一批的方法教训:
- ★**「能续传」是一种要凭据的能力:没凭据的续传就是往旧文件后面接**——同一路径上的半成品属于「哪一次上传」,只有请求方说得清(期望摘要就是凭据)。没有凭据时,不续传才是对的;已有的快路径(等大即完成)同理。
- ★**一个功能给不同入口用时,把「哪个入口带什么」列出来**:上传有五个入口(CLI 普通上传带 size + sha256、CLI 分片带每片 sha256、CLI 管道只带 size、控制台什么都不带、SDK 看 reader 可不可定位),修前只按「带摘要的」那一个设计续传与快路径,另外几个入口的行为没人看过。
- **等价变异要写清为什么等价**:「只删半成品、偏移不归零」杀不死——下一行给哈希喂已有内容时在空文件上读不够,现成的恢复路径把偏移归零。核对后记成等价,不硬凑测试。
- **模拟「连接断了」要对准服务端看到的东西**:这台机器的 curl 从 stdin 读到 EOF 才发,`--limit-rate` 也没拖慢上传——两种写法都没造出半截,发出去的都是完整请求(Relay 当成传完了);用一个小 sink 服务量了 Content-Length 与读到的字节数才看清:要「Content-Length 报整个文件、只发一半」,服务端读到的才是 unexpected EOF。
- **真机脚本换二进制那一步要能失败**:第二轮本该换上修后的 Agent,`cp` 的源路径写错、静默失败,跑的还是修前的——第二轮的结果看着像「修复无效」。复制失败要让脚本记一行、非零退出。

**第五轮第十八批(2026-12-25,Relay 放弃一次传输时让 Agent 一起收尾)**:6 测(全在 relay:407 → 413),1145 → 1151;账目在 CHANGELOG `[未发布] — 2026-12-25 Relay 放弃一次传输` 节。这一批的方法教训:
- ★**修了一处之后,把同一个函数里同一种写法的几处数一遍**:第十一批修的是「客户端的流在正式传数据时断了」;同一个处理函数里 Relay 会中途放弃的路径一共八处(跳字节失败 / 等 ready 超时 / 等 ready 时客户端走了 / 数据帧写不出去 / isLast 写不出去 / 等校验时客户端走了 / 等校验 5 分钟超时 / Agent 断线),逐条问「Agent 那头会留下什么」才数清哪些要发取消——前三处先补了,写「核对后没改」清单时又数出两处(写失败)。
- ★**「删掉没用的东西」先问它对谁没用**:不带摘要的上传留下的 `.part` 对不带摘要的重传没用,对带摘要的重传(CLI 普通上传)是能接着续的前缀;当场删是一个行为变更、占盘的时间又有界(2 小时,或下一回同路径的上传)——没改。
- ★**文档脚本替换「段落到下一张表」的边界,两头都要带着换行**:第十七批的脚本在概述末尾追加段落时少了一个换行,把「指标」表的表头粘到了段落上(渲染出来那张表是坏的),合并之后、下一批取锚点时才看出来。替换文本里原来跟着的内容要原样带着,脚本末尾断言「表头单独成行」。
- **要看到服务端的应答,连接就不能整个掐掉**:curl 的 `--max-time` 一到就关连接,400 写回来的时候没人读;写了一个几十行的探针(只发一部分请求体、`CloseWrite` 半关写端、再读应答)才拿到「续传 seek 失败」的原文——服务端读到的同样是 unexpected EOF。
- **假 Agent 造得出来的,真机未必造得出来——反过来也是**:等 ready 超时 / 客户端在 ready 之前走了 / 数据帧写不出去,真 Agent 立刻回 ready、连接不会只断数据面那一条,真机上造不出来,假 Agent 上一个开关、一个调短的超时就造出来了;而「取消到了真 Agent 那头会话真的收得掉、路径马上能重传」只有真机那一轮能证明(修前 CLI 被拒「路径被占用」,修后从 12MB 续上)。
- **真机脚本的第一遍又没作数**:探针二进制编在一个目录、脚本到另一个目录找,A / B 两步都没发出去;判分记成 FAIL / BAD。上一批的教训是「换二进制那一步要能失败」,这一批是「用到的二进制在脚本开头统一复制进产物目录」。

**第五轮第十九批(2026-12-25,哈希检查点:续传不再整文件重算哈希)**:11 测(全在 agent:165 → 176),1151 → 1162;账目在 CHANGELOG `[未发布] — 2026-12-25 续传不再整文件重算哈希` 节。这一批的方法教训:
- ★**「同步做不完的活」先量它要做多久**:续传前把半截喂给哈希,代码读着只有十来行;真机上一量——934 MB/s,28GiB 就超过 Relay 的 30 秒,48GiB 要 60 秒。读循环被占着的代价是写在那儿的(看门狗 45 秒无收包就断线),不量不知道多大的文件会撞上。
- ★**间隔类参数在用例里调小之后,「一口读完」会把末尾的那一补盖住**:用例把检查点间隔调到 1000 字节,喂哈希一口 64KB 就读完,逐块落检查点的那条路顺手把「半截末尾」也写了——「补算完在末尾补一个检查点」这处变异体因此存活。另写一条间隔就是一口的大小(64KB)、长度不在间隔上的用例才杀掉。变异体存活先问「是不是用例的尺寸把两条路合成了一条」。
- ★**变异体编译不过不算杀掉**:第一遍 4 个变异体是我自己写坏的(变量没用上 / 括号对不上 / 返回值个数不对),结果栏写的是 BUILD-FAILED——要重写到能编译、再看用例杀不杀。
- **把「半成品的路径」和「检查点的路径」分清**:maybeCheckpoint 把已经是检查点全名的路径又交给了一个会再拼 .hashck 的函数,写出的是 .part.hashck.hashck——用例说「没有检查点文件」,日志里一行错都没有。收发两头谁是半成品名、谁是检查点全名,写进参数名(writeHashCheckpoint(ckPath, …))。
- **稀疏文件让「半截比内存还大」的实验变得便宜**:NTFS 稀疏文件逻辑 48GiB、不占磁盘,读出来全是 0——真机上复现「重算超过 30 秒」只要一个几十行的小工具,不用真传 48GB;代价只是单核满载一分钟。
- **看门狗会不会触发看相位**:阈值 45 秒、每 15 秒查一次;开工前的实验里 58 秒那一下撞上了,真机对照的两轮里算 55 ~ 56 秒都没撞上——「算得久就一定断线」说得太满,文档里写「可能」。
- ★**同一种写法要按「哪条会被关的通道被谁消费」扫一遍,不要只修撞上的那一处**:撞上的是「等 ready 的通道被关 → 空指针」,同一个处理函数往下 30 行还有「等校验结果的通道被关 → 空指针」,上传 / 下载 / 开隧道三处等 ready 里只有两处判了空、开隧道那处回的是 504「agent 返回空 ready」。按通道的关闭点(`takeXferLocked` 关了哪些)把消费点逐个过一遍才补全。
- ★**核对锚点用的副本要确认是新的**:变异体清单的锚点是对着「LF 副本」核的,而刷新副本的命令把文件名写成了 `xxx.go.go`——读的一直是开工时的旧副本,「核对过」的行号是旧代码的,三处变异体锚点对不上(方向还反了:旧副本里下载那段超时行没有注释,现行代码里有)。副本脚本打印「副本校验和 = 源校验和」,对不上就停;跑整份清单之前先过一遍只核对锚点的空跑(`MUT_DRY=1`)。
- **变异体自己死锁不算杀死**:把「轮询不存在的隧道时现登记通道」写成在持着 `xferMu` 时调会去拿同一把锁的登记函数——用例挂到 200 秒被超时判死,看着是 KILLED,实际考的不是想考的东西。变异体要忠实还原修前的行为(锁内直接登记),被断言杀死才算数。顺带把测试服务器的收尾加固(`httptest.Server.Close` 卡住就记一行,不再让整包测试跟着挂到 go test 的超时)。
- ★**「修前会怎样」别从推理写进账目——把修好的文件换回去跑一遍**:收尾时 CHANGELOG 里已经写了「修前轮询流断开后通道还留着、帧会挡住 Agent 连接」,对着修前代码跑那条端到端用例却是绿的:修前的轮询处理函数退出时会清通道,帧是静默丢的;「挡住连接」是这一批把会话改成留到隧道关闭之后才有的风险。每一条「修前 …」要么有修前红的用例对着,要么标明是读代码的推断。

**第五轮第二十批(2026-12-25,开隧道的拨号不占读循环)**:12 测(agent 9:176 → 185,relay 3:413 → 416),1162 → 1174;账目在 CHANGELOG `[未发布] — 2026-12-25 开隧道的拨号不占 Agent 的读循环` 节。这一批的方法教训:
- ★**「对端关了」这类否定性断言,要挑一个「错了就一定不成立」的具体值**:assertPeerClosed 原先写成「读到错误就算关了」——读超时也是错误,这条断言对任何一条没关的连接都成立,5 条用例里它全绿;变异体「作废的拨号不关连接」因此存活。改成只认 net.Pipe 的 EOF 才杀掉。否定性断言先问一句:被断言的那件事没发生时,它会不会也成立。
- ★**把阻塞的活挪出读循环,等于让「同一个 ID」可以被并发使用——所有「按 ID 收尾」的地方都要重看**:拨号不在读循环里之后,两次 open 可以同时到、断线后 ID 当场腾出;旧读 goroutine 退出时的 tm.Close(id) 原来无害(最多关掉一个不存在的 ID),这时会关掉下一条隧道、作废正在拨的那一次。挪的时候把收尾点列出来逐个看(读 goroutine 退出 / 写失败 / Relay 的关闭信令 / 定时器回调),前两处改成按会话本身。
- ★**异步化之后,既有的同步用例要重新看「它现在考的是哪条检查」**:「同一个 ID 开第二次被拒」的用例,第二次 open 现在落在第一次还在拨号的时候——挡住它的是新加的「拨号中」那条检查,「已有会话」那条没人考了(变异体存活)。改成等第一次拨完再开第二次。
- ★**并发用例要把「卡住的那一步真的到了」当前提等到**:「写远端失败时不关下一条」的用例第一版,数据帧的协程可能还没走到写远端,上一条就关了——写失败根本没发生,用例照样绿(变异体存活)。给夹具加「已进入写」的信号、等到它再关才杀掉。同一类:waitPeer 从队列里取连接,上一条的那头没先取走,拿到的就是已关的旧连接。
- **两个包里的常量互相依赖,两边各钉一条**:Relay 等 ready 的上限按 Agent 拨号的上限定(要更长),两个 package main 对不上账——Relay 侧一条用例钉「≥ 10 + 5 秒」,Agent 侧用例记下拨号函数拿到的超时钉「= 10 秒」;哪一边改了都有用例红。
- **变异体编译不过不算杀掉**(第二次撞上:删掉一处赋值之后循环变量没用上、按 ID 收尾之后 sess 没用上)——重写到能编译再看。

**第五轮第二十一批(2026-12-25,隧道在 Agent 这头断了要告诉 Relay)**:12 测(agent 5:185 → 190,relay 2:416 → 418,CLI 5:261 → 266),1174 → 1186;账目在 CHANGELOG `[未发布] — 2026-12-25 隧道在 Agent 这头断了要告诉 Relay` 节。这一批的方法教训:
- ★**注释写了「发 TunnelClose」不等于发了**:Agent 隧道管理器的文件头从项目早期就写着「任一方 EOF → 发 TunnelClose + 清理」,代码里只有收没有发;Relay 那头的处理分支也就从没被真 Agent 触发过、没有测试守着。读代码时把「注释里的协议行为」逐条对着代码找实现,找不到的就是欠账。
- ★**HTTP/1 的服务器默认要等请求体读完才写响应头**:要在请求体还在流的时候回错误(隧道中途关了),得打开 `EnableFullDuplex`(`http.NewResponseController`)。第一版处理函数明明返回了,客户端却一直收不到 404——在超时那一刻抓所有协程栈才看到:响应头卡在 `chunkWriter.writeHeader` 的一把锁上,持锁的是阻塞在等客户端下一块的读请求体协程。
- ★**panic 打出来的协程栈是清理之后的现场**:测试里 panic 之后才打印栈,此时 `t.Cleanup` 已经把服务器、连接全收走了,栈里什么都看不到;要看「卡住的那一刻」,在超时分支里用 `runtime.Stack(buf, true)` 自己抓。
- ★**变异体「存活」先问两件事——杀它的用例跑了没有、变异之后的代码在做什么**:给变异体跑测试的筛选正则漏了三条新用例(名字里没有 Tunnel),三个变异体因此「存活」;CLI 的一个变异体「存活」是因为它等价(删掉「半关 + 返回」之后落到的下一行读的是已经读空的错误体,行为和修后一样)。每批的筛选正则用这一批的用例名核对一遍;等价变异体改成真正的「修前的样子」。
- ★**修好上游之后,下游的旧行为要按新的时序重看**:Agent 开始告诉 Relay 之后,「轮询当场回 404」从撞不上变成常事,CLI 不看状态码的旧毛病就露出来了。真机上 curl 的退出码是 1、和预想的 52 不一样——追到能解释为止才找到;验证脚本的断言第一版写成「不是超时就算过」,差点放过。
- ★**量具自己会解释被测对象**:curl 把不像响应的字节按自己的规则报错、算进「响应头」,`size_download` 是 0——同一件事用 curl 看是「0 字节」,用不解析 HTTP 的探针看是 54 字节的 JSON。要量「对方到底收到了什么」,用不解释协议的量具。
- **同一个现象背后可能是不止一条路,各走一遍**:「本地程序看到了关闭」在「目标一接受就关」下走的是「轮询当场 404」,在「目标 3 秒后再关」下走的是「会话开着、流中途结束」——起初只有前一幕,后一幕才是这次修复主路的证据。
- **把「用户真正走的那条路」放进真机对照**:前两幕只量了 Relay 的接口(轮询流、数据请求),CLI 那一幕才暴露出 CLI 这头只完成了一半(轮询流结束了,本地连接却不半关)。
- **真机脚本的两个老毛病又犯了一次**:函数放进 `$(…)` 里跑,里面设的变量带不出来(unbound variable);`"$@"` 要先 shift 掉自己的位置参数(curl 拿到一串多余的 URL)。写完脚本先对着「报的错像不像产品行为」过一遍,再下结论。

**第五轮第二十二批(2026-12-26,隧道写远端不占读循环)**:8 测(agent:190 → 198),1186 → 1194;账目在 CHANGELOG `[未发布] — 2026-12-26 隧道写远端不占读循环` 节。这一批的方法教训:
- ★**真机断言要对着「量出来的事实」写,不是对着预判写**:两处预判被实测推翻——「目标读得慢会把读循环卡住整个传输时长」(实际每次写只等一块的时间,而且内核缓冲先吃下一大截)、「256KiB 的传输能看到慢读的阻塞」(内核缓冲把它全吃下了,修前 4 毫秒就 POST 完)。断言红了先分清是产品不对、脚本不对、还是预判不对;预判不对就如实改说法,别把断言松到能过为止。
- ★**机器在忙时单次的数不可靠**:同一份代码的对照任务 1.02 / 1.61 秒、修后的任务 0.78 / 3.35 秒都见过。量「有没有被卡住」这类效应要三遍取最小值(修前 10.21 / 10.22 / 10.21,修后 0.62 / 0.62 / 0.63)——最小值贴着最好情况,两边各自紧挨着,结论才站得住。
- ★**异步化之后,「上一条用例的收尾」会落进下一条用例**:稳定性 30 遍里红了 3 次,都是上一条用例的隧道在读协程里晚一步发的 tunnel_close 落进了下一条的记录。用例各自等自己的收尾发完;断言只看自己这条隧道(按 tunnel_id 过滤)。
- **搬进队列的东西有三样要想清楚**:排队的是不是拷贝(调用方的缓冲一返回就被复用——用例:发完立刻改写源缓冲)、封顶按块数还是按字节(WS 单帧上限 32MiB,不切开的话 256 块能攒 8GiB——按 32KiB 切)、谁负责叫醒等在队列上的人(隧道关了要发结束信号——满队列 + 关隧道 + 数协程的用例)。
- **变异体写得不干净不算杀掉**:两个变异体第一版一个直接 panic(切片越过容量)、一个编译不过,改写之后才由各自的用例杀掉。

**第五轮第二十三批(2026-12-26,上传初始化不占读循环)**:21 测(agent:198 → 219;18 条是这一批的,1 条盯着顺带修掉的写超时竞态,2 条盯着顺带修掉的测试隔离问题),1194 → 1215;账目在 CHANGELOG `[未发布] — 2026-12-26 上传初始化不占读循环` 节。这一批的方法教训:
- ★**「修前是红的」还要看红在哪一行**:「末尾有检查点、断线后不改名」那条用例在主线上的确红,但红的原因是断线被更早的一道检查(占路径之前)拦下,想踩的那一行(改名之前再看一眼)根本没执行——那一行的变异体活着才露出来。把检查点挪到离末尾差一块,让它真的走到;变异体是「用例踩到了这一行」的证明,红证据只说明「修前不对」。
- ★**变异体运行器自己也有 bug**:标着「应匹配 2 处」的变异体只替换了第 1 处(`String.replace` 只换首个)——下载分支的登记检查没被变异,却报「存活」。锚点个数核对过,不等于替换都做了;变异体报存活,先看变异后的代码是不是你想的那样。
- ★**修前到底怎么坏,先跑一遍再写结论**:原以为「占位会话的 file 是 nil,来早的数据会空指针」;在主线上跑出来是 `(*os.File)(nil).Write` 返回 invalid argument,被当成「写文件失败」发了一条终态、撤掉占位,还会去删一个叫 .part 的相对路径文件——比 panic 隐蔽。测试注释按实测的写。
- ★**连接层的接线要有自己的用例**:引擎层 18 条全绿的时候,把 connection.go 里那一行改回同步,照样全绿——这一批最核心的一行没有用例盯着(变异体 A1 第一次跑才逮到)。补了一条走真 WebSocket 的用例(入口立刻返回、ready 之后才到)。
- **异步化之后「先到」的每一类消息都要有用例盯着**:取消 / 中断做完再办、断线立刻收手、来早的数据不写——「做完再丢弃」「做完照样登记」在多数用例里长得一样,要靠「路径还占着 / .part 还在 / 没有终态 / 收手之后路径放掉」这些具体观测把它们分开;断线的时机也要分开试(占路径之前 / 算到一半 / 最后一块算完 / 登记之前)。
- **用进程级全局引擎的用例,策略要自己设、自己还原**:连接层的两条用例只在新用例的子集里跑过 30 遍全绿,全量一跑就红——别的用例早把全局路径策略改成了拒绝一切。稳定性只跑子集时看不到这种「被前面的用例改了全局状态」的红;全量那一遍不能省。
- ★**常驻协程读全局变量 = 和「把它改回去的用例收尾」竞态**:第二十二批的写协程每写一块都读全局的写超时;用例收尾把它改回去,和上一条用例还没退出的写协程没有同步关系。本地不带竞态检测跑 30 遍全绿(WSL 卡着,没法带检测跑),这个 PR 的 CI 第一次跑就逮到。常驻协程要用的配置在建立时就定下来、记到会话上;回归用例从行为上盯(建立之后把全局改短,这条隧道不该跟着变),再补「写协程又去读全局」「建立时不记」两个变异体。★连带:CI 红的两处里另一处(relay 的 DAG 状态快照不是原子的)是既有缺陷,和这一批无关——别把别人的红算在自己头上,也别当作噪声重跑掩盖,另起一批修。
- ★**起常驻协程的用例,收尾要等它退出**:四条用例起 Agent 的主循环、取消之后就走——连接收尾「换回隧道回调」那一步晚一点落在后面的用例身上,把人家刚装上的回调冲掉。平时看不出来(收尾只要几十微秒),全量测试机器被占满时才撞上一次;把场景摆出来(上一条取消就走、这一条 2 毫秒后开隧道)8 次里 8 次丢。红的那条用例(`TestRemoteClosingTheTunnelTellsTheRelay`)自己是好的——**红在哪条用例上,根因不一定在它身上**;「全量红、单跑绿、重跑绿」的时候别急着当噪声。顺带:临时改全局变量的用例,还原要登记在「等主循环退出」之后(`t.Cleanup` 后登记的先跑),不然还原和主循环的读并发。

**第五轮第二十四批(2026-12-26,编排状态快照是自洽的)**:1 测(relay:418 → 419),1215 → 1216;账目在 CHANGELOG `[未发布] — 2026-12-26 编排状态快照是自洽的` 节。这一批的方法教训:
- ★**「读的一头分两次看」和「写的一头分两次落」是同一个病,要一起治**:状态端点先拷节点、出锁才看「结束了没」,收尾先回填、出锁才标记——哪一头单独改成原子的都不够。治法是让「要一起看见的几样」在同一次加锁里取、在同一次加锁里落地;想清楚哪些是必须一起看见的(节点状态 + 结果),哪个只是给别的读者看的标记(「结束了没」),要害就剩一处。
- ★**先想清楚哪一步是要害,再写变异体**:第一版 5 个变异体里 3 个其实是等价的——只要「结果」和「节点状态」同一次加锁里取,「结束了没」在哪读、在哪写都不影响自洽;照着这个认识把状态端点改成只看「结果在不在」,剩下的 3 个变异体(读的一头出锁才取结果 / 分两次加锁 / 写的一头加锁前就写结果)各跑 10 遍全被杀。等价的变异体不是「没杀掉」,是设计里本来就不该由它来守。
- ★**统计性的红要量出命中率,不能只报「红了」**:这条压力用例靠撞窗口,修前每轮撞上的概率约八成五(300 轮里 253 ~ 269 轮),所以 6 遍 6 红、变异体 10 遍 10 杀;要是概率只有百分之一,300 轮也大概率一次都不红——那种情况下要么把窗口做大(闸门、更多读者),要么老实写「这条用例抓不住」。
- ★**变异体编译不过、锚点没对上,汇总里不能显示成「没杀掉」**:第一版运行器只数 KILLED,编译不过的 10 遍被报成「杀掉 0/10」,看着像存活。编译不过是变异体自己没写对(不是用例的问题),要单独报、退出码非 0、重写。

**第五轮第二十五批(2026-12-26,路径占用只属于占它的那条上传)**:3 测(agent:219 → 222),1216 → 1219;账目在 CHANGELOG `[未发布] — 2026-12-26 路径占用只属于占它的那条上传` 节。这一批的方法教训:
- ★**「读代码觉得只是守卫被绕过」,真机一跑可能更糟**:原以为下载放掉上传的占用之后第二次上传「被接受、两个会话各写各的」;真机上是 B 被当成 A 的续传(从 A 已写的 65536 字节接着写),两个会话往同一个 .part 里接着追加。引擎层的用例只断言「被接受 / 被拒」,看不出这一层。
- ★**一处「顺手」的释放被另一处「顺手」的记上抵消着,两个都得改**:重连时 CloseAll 会把直连下载的路径记成占用,靠下载退出时顺手删掉才不泄漏;只改「下载不删」,重连之后这个占用就永远没人放。改「谁来放」的时候要把「谁来记」的每一处一起过一遍——用例里两边各一条。
- ★**真机上量到的怪数先分清是谁的**:修后 B 被拒用了 4 秒,像是这一批改慢了;拿探针(只发请求头、马上读应答)再量,服务端 0.2 秒就回了,修前修后 curl 都是 4 秒——是 curl 正文没发完不去读应答。对照要两头都量,别只量修后。
- ★**变异体的「杀它的用例」要看到自己的新用例**:上传收尾那一个变异体第一遍是被既有用例杀掉的,新加的「上传照旧放路径」没覆盖传完 / 失败这条收尾——补一个子用例之后再跑,新用例也在杀它的名单里。被别人杀掉也算杀掉,但新用例守没守住自己这段,得单独看一眼。

**第五轮第二十六批(2026-12-26,上传互斥按文件算)**:5 测(agent:222 → 227),1219 → 1224;账目在 CHANGELOG `[未发布] — 2026-12-26 上传互斥按文件算` 节。这一批的方法教训:
- ★**边界里并列的几样,修的时候逐样验**:上一批的边界把「经由符号链接 / 目录联接」并成一句,这一批先把符号链接修好;写文档前顺手探了一下别的写法,目录联接根本没被解析——标准库不把它当符号链接,`filepath.EvalSymlinks` 连它下面的文件都解析不了(读标准库源码 + 探针才看清:`os.Lstat` 不给 `ModeSymlink` 位、`os.Readlink` 读得出目标)。同一个机制修掉的只有验过的那几样。
- ★**多修一处,原来的变异体可能就没人杀了**:补上目录联接的解析之后整套重跑,「不解析符号链接」的变异体存活了——新加的那条路顺手把祖先里的符号链接也解析掉了。它并不等价(最后一段是符号链接时、非 Windows 上没人解析),补一条「目标自己是个符号链接」的用例才重新杀掉。每改一次代码就把变异体整套重跑,别只跑新加的。
- **持锁的收尾里别留「现算」的退路**:放路径的第一版在会话没记键时现算一个——从没有哪条路径走到过它(占路径和记键在同一处一起做),却会在持着 `te.mu` 的时候做几次 stat。退路删掉,放的时候只认记下的键。
- **单元测试里能建目录联接**:`cmd /c mklink /J` 不要管理员权限(符号链接要);测试里起的 cmd 带 `HideWindow + CREATE_NO_WINDOW`,不弹窗;CI 的 Linux 上建不了就跳过。Git Bash 里给 cmd 传路径要 `cygpath -w`——MSYS 路径和正斜杠 `mklink` 都不认(真机脚本前两遍就是这么红的)。
- **旁证程序里的函数从工作树源码里生成,别手抄**:探针第一次是手抄的 `pathKey`,改了工作树之后就得再抄一遍;改成脚本从 `agent/filetransfer.go` 里摘函数生成程序,按构造逐字一致。
- **验不出来的不做,做了的要标明哪些没实测**:8.3 短名——这台机器系统盘和 D 盘上新目录都不生成短名,没法验证解析对不对,就记成边界、没写代码;卷挂载点建不了,「只换成真实存在的目标」那道检查靠悬空链接那条用例守着、卷挂载点这一头如实标「没实测」。

**第五轮第二十七批(2026-12-26,下载的本地互斥)**:15 测(cmd/reins 266 → 279;internal/xferpath 新包 2),1224 → 1239;账目在 CHANGELOG `[未发布] — 2026-12-26 下载的本地互斥` 节。这一批的方法教训:
- ★**「接管旧锁」的几步要当成一个整体来想**:第一版是「在标记里删旧锁、回到循环里再建新锁」——两个等待者都判了没人持有时,后一个可能先看到「锁没了」、再删掉前一个刚建的新锁,两边都以为自己拿着。想清楚之后把「建新锁」挪进标记里;竞争窗口只有几十微秒,用例抓不到这种改法,靠的是把次序推演出来再改结构、并用钩子把「重判完、还没删」「判完、还没动手」两个位置卡死。
- ★**把等待者卡住的用例,自己不能变成死锁**:第一版钩子用 `sync.Once`,变异体一改两个等待者都进了钩子,Once 把后来的一直挡到第一个返回为止——测试自己把自己锁死,5 分钟超时才报「进程崩溃」。改成 CAS 只卡第一个;等钩子的地方一律 select(钩子到了 / 它提前返回了 / 超时)。「等」的每一条路都要有出口。
- ★**中途停掉变异体运行器,变异体留在工作树里**:新文件没有 git 可还原——停了一次运行器之后,「不打心跳」那个变异体留在了源文件里,下一轮单元用例红、对应的锚点对不上,差点当成真回归。运行器现在动手之前先把原文落盘,下一轮开跑先按备份还原;停过运行器之后先核一遍文件哈希。
- **真机脚本里别用不带参数的 `wait`**:它会等所有后台任务,包括还没杀的 Relay 和 Agent——脚本挂在那一行,十分钟没有任何输出。只等自己起的那个 PID。
- **给 cmd 的路径要 Windows 写法**:MSYS 路径和正斜杠 `mklink` 都不认(`cygpath -w`);命令行里的竖线会被外层吃掉(正则走文件);PowerShell 的一行命令经参数数组传,别在 bash 双引号里写 `$_`。
- **探 workspace 是按进程名找 Agent 的**(`reins-master` / `reins-slave` / `reins` / `reins-agent` / `agent`):真机脚本里把 Agent 改名成 `agent-run.exe`,CLI 就探不到 workspace、大文件悄悄走了整文件下载。名字要和真实部署对得上。

**第五轮第二十八批(2026-12-26,编排调度不再空转)**:5 测(internal/dagflow 14 → 19),1239 → 1244;账目在 CHANGELOG `[未发布] — 2026-12-26 编排调度不再空转` 节。这一批的方法教训:
- ★**`select` 的两个分支都就绪时是随机挑的**:「等 ctx 取消,或者定时器到」在 ctx 已经关了之后就不再是等——一半的次数立刻返回。等一个已经发生的事件时,别再把它放进 select。
- ★**「定时轮询很轻」要量过才算**:注释里写着「50µs 粒度对调度语义没影响」——语义上确实没影响,可只要有节点在跑它就一直在醒:真机上 2 个节点的编排等 15 秒,Relay 用了 1.250 CPU 秒;换成事件叫醒之后同一个量法是 0.016。读代码时觉得不对的地方,先拿计数器 / CPU 时间量出来再动手。
- ★**测「空不空转」要有计数器,红证据要来自只加了计数器的那一版**:先只加 `schedulePasses`、行为不动,跑出 707 遍 / 129 万遍;再改行为。计数器自己没有变异体(改它等于改尺子),如实记。
- **会永远不回来的用例要自带上限**:丢了通知的 Run 不会失败、只会挂着——`waitResult` 一律 10 秒上限,报「没回来」而不是等 go test 超时;变异体「叫不醒」靠这个在 30 秒内红。
- **改调度这类顺序敏感的代码,把旧实现原样留在测试里当参照**:60 个种子的随机图两头跑,逐节点比终态和失败原因,串行模式比启动顺序,并发模式比启动的那一批。
- **变异体的锚点别落在「删掉就编译不过」的地方**:第一版「不叫醒」是把 `notify()` 那一行删掉——闭包变量没人用了,编译不过,变异体根本没跑起来。改成让通知发不出去;数 Action goroutine 要按栈认(`pprof` 的 goroutine profile),别用全进程的 goroutine 数(运行时自己的后台 goroutine 会涨落)。

**第五轮第二十九批(2026-12-26,dag status -w)**:7 测(cmd/reins 279 → 286),1244 → 1251;账目在 CHANGELOG `[未发布] — 2026-12-26 dag status -w` 节。这一批的方法教训:
- ★**文档里怎么写,用例就要照着怎么写敲一遍**:一开始的用例用的是「`-w` 放前面」——唯一管用的写法,三条问题里最重的那条(文档写法根本不等)是顺手按 README 的原样再写一遍才撞出来的。命令的用例至少要有一条照着文档原样敲。
- ★**flag 包遇到第一个位置参数就停**:子命令的 flag 写在位置参数后面会被悄悄忽略、不报错。要么先把位置参数取走再 `Parse`(`task result / task cancel` 的做法),要么把剩下的参数再扫一遍。文档里的命令行可以机器普查(`flagorder3.js`:读各 flag 是不是开关型,再看 flag 落没落在位置参数后面)——普查脚本自己也会写错三版(路径词没排除、`--+` 写成了「两个以上横线」),拿已知中招的那一行当对照。
- **「我以为的缺陷」要先对一遍代码**:原以为 JSON 模式每次轮询各输出一份,读代码才发现它本来就只出终态那一张——用例留作重写打印逻辑之后的守卫,CHANGELOG 里如实写「没变」。
- **变异体会因为「变量只剩赋值、没人读」编译不过**:把「有没有变化」改成恒真,`lastPrinted` 就只剩赋值——Go 报 declared and not used。变异体要保留读的那一半(`… || true`)。编译不过的变异体不算被杀。
- **判「有没有等」别掐时间,要看 CLI 退出那一刻被等的那头是什么状态**:第一版基线断言是「修前 CLI 不到 4 秒就退了」——机器忙的那一次进程起得慢,修前的 CLI 跑了 4.8 秒,断言红了、缺陷其实还在。改成 CLI 一退出就问 Relay「编排还在跑吗」:修前在跑(没等),修后已结束(等了)。
- **真机脚本在后台跑的时候别改它**:bash 是边读边执行的,改了同一个文件,运行中的 shell 读到错位的一行——语法错误、后半段场景没跑。要改就等它跑完,或者复制一份改。
- **长命令会写到一半被截断**:一次 heredoc 写十来个文件,写到第七个断了——后面的文件没生成、断的那个语法错。文件多的时候一个一个用写文件的工具写,写完 `node --check` / `bash -n` 过一遍。

**第五轮第三十批(2026-12-26,task result --watch / batch watch 的退出码)**:10 测(cmd/reins 286 → 296),1251 → 1261;账目在 CHANGELOG `[未发布] — 2026-12-26 task result --watch / batch watch 的退出码` 节。这一批的方法教训:
- ★**「成功率」要先问它数的是什么**:真机脚本按「命令失败 → 批次失败」写的预期,批量那一族五项全红;查下去才发现批次的 succeeded / failed / 成功率数的是**投递**不是执行(任务帧交给 Agent 就算成功)——名字、进度行、「✅ 完成」都在说执行,文档里一个字没提。验收预期和真机对不上时,先查清是脚本的错还是产品的语义和名字不符,别急着改脚本迁就。
- **修前基线也会写错**:脚本里以为 `batch watch` 的 JSON 模式和 `task result --watch` 一样混着文本行——旧代码本来就有 `!jsonMode` 守着。红证据以实际输出为准(红的那一轮里 batch JSON 红的是退出码,不是文档)。
- **变异体的击杀方式要分类**:X6 是靠「用例超时」被逮的(变异后查一个不存在的任务变成死等,测试二进制 2 分钟超时)——分类器只认行首的 `panic:`,而超时那一行前面连着一串轮询点,差点记成「存活」。
- **报错文案别比它知道的说的多**:`batch watch` 的报错第一版写「没有全部成功」,可它只看得见投递——改成「有目标投递失败 …(批次只统计投递,执行结果要另查 task result)」。
- **命令行里的正则别带 `|`**:后台执行器对单引号里的 `|` 处理和前台不一样(被当成管道)。模式写进文件再喂给脚本(`grep30.js` / `re-b30-new.txt`)。

**第五轮第三十一批(2026-12-26,批次进度按执行结果计数)**:9 测(relay 419 → 427,cmd/reins 296 → 297),1261 → 1270;账目在 CHANGELOG `[未发布] — 2026-12-26 批次进度按执行结果计数` 节。这一批的方法教训:
- ★**名字叫什么,数就得是什么**:批次的 `succeeded / 成功率 / finished`、CLI 的「✅ 完成」、README 的「结果聚合」说的都是执行,数的却是投递——只有一行源码注释说实话。修法不是加注释,是让数和名字一致;口径变了就写进「行为变更」。
- ★**能用真链路就用真链路**:仓里那套「真 WS 连入的假 Agent + 真 store + 完整路由」的工具(`newBacklogRelay`)现成可用,结果帧从 WS 上送回去、经生产的 `onTaskResult`——超时 / 取消 / 重复结果 / 登记项清理这些接缝看不出来的细节,都是靠它验的。先找仓里有没有现成的真链路工具,再决定加接缝。
- **结果可能比「投递函数返回」还早**:登记(任务 ID → 批次)要放在投递之前,不能放在投递成功之后——Agent 几毫秒就回结果时,后登记的那一版会丢掉结局。拿「投递一写完就回结果」的接缝(`dispatchWritten`)做成用例,变异体「先投递后登记」靠它杀。
- **取走即删的登记项让「只认第一个结局」不需要额外状态**:重复 / 迟到的结果查不到登记项,自然被忽略;防御性的「已是终态就不改」在现有路径上走不到,如实记成防御。
- **改前端之前先找「有几份副本」**:`console/web/app.js` 改完才被 `TestConsoleAppCopiesIdentical` 拦下——三份必须逐字节相同,内嵌生效的是 `relay/web/app.js`。改完先跑那一个用例,别等全量。
- **数接口返回里的条数别用 `grep -c`**:单行 JSON 永远是 1 行(`grep -o … | sort -u | wc -l`)。真机脚本自己的错会让两个场景白红一遍——预期和真机对不上时,先查清是脚本的错还是产品的错(第三十批那条教训的又一次)。
- ★**门禁工具自己也要做红绿对照**:`lint-win.sh`(仓外脚本)的退出码取的是日志分组最后一条 `echo` 的——恒为 0;这一批 lint 真报了一个错(测试里一个没用的赋值),门禁链照样打出 `gate-chain-exit=0`。此前几批的报告里都是 `failed-steps=0`,没漏过东西,但洞一直在。修完拿故意写坏的探针文件跑一遍:修前 `failed-steps=1` / 退出 0,修后退出 1。每一道门禁都要拿一个「一定红」的样本验一次。
- ★**「全绿得太快」本身就是异常**:变异体 11 个「存活」、每个退出码 0、几秒跑完——正则文件把 `TestBatch` 写成了 `TaskBatch`,用例根本没跑。门禁链现在每一步还核对数(新用例恰好 8 / 1 个、变异体 13 杀 1 等价、稳定性恰好 13 条),正则写错时「0 个跑了」不再能冒充通过。
- ★**等价变异体如实入档,不硬凑击杀**:R3 改的是 `markExecuted` 里「状态还没建」的防御分支,而 `markRunning` 总在投递之前——杀不掉是因为那条路走不到。记成等价、写明原因;为了让它「可杀」去改产品代码是本末倒置。
- ★**写断言「不该出现 X」时,要确认 X 在被测路径上真的出现得了**:「没到终态不打成功率」的用例第一版没给 `success_rate`——变异体(没到终态也打)自然打不出「成功率」,存活了。补上字段才杀掉。

**第五轮第三十二批(2026-12-26,-o json)**:16 测(cmd/reins 297 → 313),1270 → 1286;账目在 CHANGELOG `[未发布] — 2026-12-26 -o json` 节。这一批的方法教训:
- ★**「停掉」的后台任务可能还在跑**:任务面板的停止只结束了外层包装 shell,门禁脚本和它下面的 node / go / 测试进程照常往下跑——被停的那一遍正在往源码里写变异体,新一遍恰好在编译,两条用例红得正好是变异体的样子(`task stream` / `version` = M15 / M16),两遍还写进同一份日志。停完要列进程、连整棵树一起停(`stopgate.js`),门禁开跑前先查这个工作树上有没有别的实例。
- ★**「输出约定」要两头查**:stdout 上没有横幅,可能只是因为它根本没打出来——断言要在 stderr 上把横幅找回来。`TestJSONModeTextGoesToStderr` 第一版只查「stdout 上没有」,补上正向那一半才算数。
- ★**用例别往进程的 stderr 上写东西**:三个新用例在 JSON 模式下把不带换行的文字写到了真的 stderr(`textp("c")`、power 的「确认? 输入 yes 继续: 」),go test 的下一条结果行被粘在它后面——按行首数结果的门禁少数了 3 条。用例里把流接住(`captureStderr`);门禁另加一道「没有结果行没顶格」(`glued.js`)。
- ★**期望值先量再钉**:门禁链里「新用例恰好 13 个」「变异体 24 个」都是记错的数(16 / 22),被自己按数拦下才量准;`cmd/reins` 的函数口径 313 ≠ 一次运行的顶层用例 311(`logs tail` 的 windows / `!windows` 两份文件同名)——函数口径用来对 `check-docs`,运行结果用运行口径去对。
- ★**修前红要做成可复现的**:`mk-red-base-b32.js` 把 6eba02d 摊开、放进最终测试文件、只补不改行为的辅助定义(`io.go` 的 text* / `xfer_outcome.go` / `resultSink` 变量),能跑的 13 个里 11 个红;直接调用新函数的 3 个用例在修前编译不过,证据是「改回去」的变异体。此前留下一份修前红的输出、却没留下它是怎么做出来的,测试文件一改就没法重跑——做法要进脚本。
- ★**普查夹具的默认值会盖住一批问题**:假 Agent 的默认输出第一版是 `{}`(合法 JSON),原样打印脚本输出的那批命令在夹具里「恰好」是纯的;默认值换成不是 JSON 的文本之后它们才红。夹具的默认返回值别碰巧满足被测的约定。
- **真机对照先分清脚本的错和产品的错**:第一遍 14 条红全是脚本预期写错(路径策略 / stderr 内容 / 行数容差);第二遍 3 条红是 Relay 按 map 序返回 Agent(`agent list` / `topology` / `tag list` 的输出顺序每次都不同)——同一个二进制连跑两次顺序也不同,证据记下来、对照改成不认顺序,不当成产品的回归、也不硬凑。
- **批量改写靠脚本 + 静态守护**:408 处打印靠 codemod 换掉(`codemod-b32.js`),回潮靠 `TestNoDirectStdoutPrints` 拦;静态守护自己也做了变异体(往命令代码里塞一句 `fmt.Println`,红)。

**第五轮第三十三批(2026-12-26,清单的顺序)**:11 测(relay 427 → 432,cmd/reins 313 → 319),1286 → 1297;账目在 CHANGELOG `[未发布] — 2026-12-26 清单的顺序` 节。这一批的方法教训:
- ★**「跑两次看着一样」不代表稳定**:Go 遍历小 map 是从一个随机的槽起绕一圈,两个元素时 7/8 的次数就是插入序(四个元素时 5/8)。真机修前同一个二进制的 `/api/agents` 60 遍里只有 3 遍是另一种顺序,`topology` 12 遍里只有 2 遍是另一种顺序(其中一遍 12 遍全同)——上一批的真机对照把 4 条清单命令改成「不认顺序」就过了。要量「有几种顺序」得跑够遍数(60 遍碰巧全同的概率是 (7/8)^60 ≈ 0.03%),用例的夹具要把插入序选成「排好序的排列不是它的任何一个循环移位」,修前才永远排不好、红得确定。
- ★**普查只看外层循环会漏**:开工前的 map 遍历普查按 `range resp.Agents` 这类外层循环找,把 `agent list` 文本里拼标签的 `range a.Tags`、`inventory` csv、`history` 的三段统计、`diagnose` 的结果 map、`workflow run` 的变量替换全漏了——第一个(`agent list` 的标签)是真机对照逮出来的(修后那一遍第 2 遍先后就换了),其余三个是顺着它把 CLI 里的 map 遍历逐个过一遍才找齐的,`diagnose` 更晚:写 CHANGELOG 盘点「顺序都从哪里来」时才补逮到(结果放进 map 再遍历打印,和 `exec` 修过的那处同一种写法)。查「输出随 map 序变」要把两层都过一遍:谁在遍历 map,遍历的结果去哪了(打印 / 拼字符串 / 替换)。
- ★**排序放在出口**:Relay 四个快照 + 注册时规范化 capabilities,二十来个调用点一次受益,Agent 不动;CLI 各处标签共用一个 `sortedTagPairs` / `sortedKeys`,`workflow run` 直接复用 `deploy run` 的 `substituteVars`(同一个语义,不另起一套)。
- ★**变异体自己也要能编译**:M6 首版把结构体当有序类型实例化 `slices.Sort`,编译不过被运行器记成 BUILD-FAILED(不是被杀)——「排序语句还在、只是永不执行」才是对的改法;通用运行器只跑子集时不拿 expect 对个数。
- ★**同一种写法在两处,当年只修了一处**:变量替换按 map 序逐个 ReplaceAll,`deploy run` 早就有单遍的 `substituteVars`,`workflow run` 一直没跟——修同族问题要按写法 grep 一遍,别只修撞见的那一处。

**第五轮第三十四批(2026-12-27,审计查询 / 导出的参数)**:11 测(relay 432 → 443),1297 → 1308;账目在 CHANGELOG `[未发布] — 2026-12-27 审计查询 / 导出的参数` 节。这一批的方法教训:
- ★**对照里「修前一侧不该成立的」红了,先怀疑探测**:真机第一遍 11 条红全是脚本的——探测名 `ECEF` 与 `Ecef` 在 NTFS 上是同一个文件(后者覆盖前者,「修前 `format=CEF` 是 text/plain」其实是 `cef` 的结果)、修前基线的 limit / 过滤探测带着 `since=0s`(修前它本身就是「此刻以后」→ 恒 0 行,量不到别的)、`cron add -o json` 的 id 字段叫 `id`。看出来的办法是两侧的数对不上(修后 1 行、修前 0 行却标着 text/plain)。探测清单抽成单独文件,判定开头自检「名字不能只差大小写」。
- ★**端点级用例在修前红,未必红在缺陷上**:导出那几个在修前红是因为 0 行(修前读的是 `dataDir()/audit.log`,测试 Relay 的审计文件在别处)——红的证据要指向缺陷本身:导出这一侧的实物证据用真机(修前的二进制读真实文件),再用变异体逐条把修复改回去。
- ★**文档写了不等于成立**:查询端点的注释和 reins-mcp 的工具说明都写着 `0s=不限`,在 Relay 上从没成立过——查调用点时才看到。
- **同一个参数、两个端点各写一遍解析**:查询先试 duration 再试毫秒时间戳,导出只试 duration——写错的值一个悄悄不限、一个悄悄按 1 小时。修法是共用一个解析函数。
- **控制台 `app.js` 有三份**(`relay/web/`、`console/web/`、根目录 `web/`):改注释时只同步了两份,门禁里的 relay 全量被 `TestConsoleAppCopiesIdentical` 拦下;改注释之前单独跑的那一遍全量不算数——动过工作树就得重跑。

**第五轮第三十五批(2026-12-27,审计查询的上限)**:5 测(relay 443 → 448),1308 → 1313;账目在 CHANGELOG `[未发布] — 2026-12-27 审计查询的上限` 节。这一批的方法教训:
- ★**上限截断要留下哪一头,当初没人定过**:加这条上限时只写了「防超大审计文件撑爆内存」,扫描照着文件顺序来、留的是最早的那头;给「新的在前」的视图加上限,要留的是最新的一头。钉着它的用例只数了条数(`len == cap`)——条数对、留的是哪一头,没人管。上限类的用例要问三件事:留多少、留哪一头、调用方怎么知道被截了。
- ★**「total 如实反映截断值」不是可验证的话**:`total = 20000` 与「恰好 20000 条」在应答里长得一模一样;要给客户端一个明确的标记。顺手查调用方才看到 reins-mcp「校验最近 500 条」在超过上限的窗口里校验的是旧记录。
- **用例改了期望,红要重新确认**:「可翻范围的最后一页」一开始写成序号 4 … 0(把「最新的 20000 条」和「最早的 20000 条」想混了),更正之后把修复暂存起来、只留新用例对着修前代码重跑了一遍红。
- **真机截图被「部署向导」遮罩盖住**:Relay 上没有 Agent 时控制台弹部署引导,第一遍截图整个审计页被压暗;DOM 断言不受影响(读的是文本),要看版式得先点「进入控制台」再截。
- **修完一处别急着走**:这一条是第三十四批收尾、等 CI 的时候顺着同一块代码往下读看到的——参数契约修好之后,「全部」这个选项才真的能查出东西,也就才真的会撞上这条上限。

**第五轮第三十六批(2026-12-27,控制台的「SIEM 导出」)**:1 测(relay 448 → 449),1313 → 1314;账目在 CHANGELOG `[未发布] — 2026-12-27 控制台的「SIEM 导出」` 节。这一批的方法教训:
- ★**加了应答头,要顺着查每个调用方拿不拿得到**:第三十四批给导出加了 `X-Audit-Truncated`,可页面上唯一的入口走 `window.open`——响应头对新标签页不可见,这个头从来没被读到过。给「会被浏览器直接打开」的端点加头时,页面上那个入口要一起改。
- ★**真机要下到文件才算数**:夹具的桩 `click()` 只记一笔「点过了」;落不落盘、落几行、文件名是什么,只有真浏览器知道(修前的文件名是没有扩展名的 `export`——下下来才看到)。
- **真机脚本三处小错**:先等表格出行、后才种数据;取证路径多拼一层目录;种子序号两边共用一个计数器。都是脚本的问题,产品行为是对的——判定红先分清是脚本的还是产品的。
- **桩 DOM 要跟着产品用到的 DOM API 走**:落盘后 `a.remove()` 拿掉隐藏链接,夹具的桩元素没有这个方法,得补。
- **锚点先量出现次数再写变异体**:`if (!r.ok) {` 在 `app.js` 里出现 5 次,锚点改成三行。

**第五轮第三十七批(2026-12-27,控制台的「下载文件」)**:1 测(relay 449 → 450),1314 → 1315;账目在 CHANGELOG `[未发布] — 2026-12-27 控制台「下载文件」` 节。这一批的方法教训:
- ★**按钮没在真浏览器里点过,就不算有这个功能**:控制台的「下载」从上线(首版 73ddbbd)起发的是 GET、路由从 J2 起只认 POST——中间经过 Q3「B1 修复」(fetch+blob 改成 `<a download>`)、几十批加固、README 写着「任务执行:…文件传输…」,没有一遍验证在页面上点过这个按钮。夹具的阶段清单就是覆盖清单:有「上传」没有「下载」,下载就一直没人碰。
- ★**「优化」把一个诚实的错法换成一个说谎的错法**:首版 `fetch()` 没写 method(GET)→ 405 的应答不是 JSON、`resp.json()` 抛错 → 页面显示「错误: …」(下载不成,但不说谎);Q3 为了不把大文件读进内存改成 `<a href download>`——还是 GET,但从此点下去什么都看不出来。改调用方式时先确认新方式发出去的请求和旧的一致(method / 鉴权 / 应答怎么读)。
- ★**没量之前别写结论**:动手前我在提交说明草稿里写「浏览器把 Method Not Allowed 存成目标文件」,真机(无头 Chromium)量到的是下载被浏览器取消(`failure = canceled`,把 `<a>` 留在 DOM 里也一样)——没有文件。注释、用例说明、夹具提示都按量到的改过。别的内核(Firefox / Safari)没量。
- **POST-only 的下载路由不要为了迁就页面放开 GET**:能从 Agent 往管理员机器上拉文件的下载,不做成一个链接就能触发的 GET;页面改成表单 POST(凭证走同源 cookie、原生流式落盘),Relay 加一条用例把 405 + `Allow: POST` 钉住(变异体「也认 GET」被它杀)。
- **夹具的断言要盯住「原因」**:首版只查「有『下载失败』四个字」——写死一句「被拒绝」也能过;改成 Relay 给的原因必须(转义后)原样出现,写死的变异体才被杀。
- **真机的几处小坑**:Agent 前台模式只允许 `[exe 目录\workspace, exe 目录]` 里的路径(文件要放进去);Agent 掉线的情形在页面里造不出来(列表里没了它,按钮只会弹「请先选择 Agent」,两边都到不了 Relay);截图前要把状态行滚进视口;`page.fill` 的路径里别混进控制字符。
- **Bash 工具的 heredoc 会吃掉反斜杠**:JS 正则里的 `\(`、路径里的 `\\` 到了文件里只剩一个;要留反斜杠的脚本用 Write 工具写,别用 heredoc。

**第五轮第三十八批(2026-12-27,上传被拒时的应答)**:4 测(relay 450 → 454),1315 → 1319;账目在 CHANGELOG `[未发布] — 2026-12-27 上传被拒时的应答` 节。这一批的方法教训:
- ★**变异体杀不掉,先怀疑测试自己的桩**:「替读没有时间预算」的变异体第一遍存活——时间预算用例里的状态码记录器(测试自己的 ResponseWriter 包装)没写 `Unwrap`,生产代码的读超时设不到连接上;补上之后才看到第二层:请求体写得快时字节预算先到,时间预算根本没被逼出来——改成每 150ms 一块。一条用例过了两次绿,才真的盯住了它要盯的东西。
- ★**「客户端读不到应答」的根因在服务端的读法,不在页面的写法**:浏览器报「网络错误」时先别去改页面的提示——用 curl 发同一个请求,curl 拿得到 500 的 JSON、浏览器拿不到,差的就是那 256 KB 之后连接怎么关。
- ★**包装 ResponseWriter / req.Body 的桩要放行底层能力**:`Unwrap` / `Flush` / `Close` 少一个,被测代码调到底层的能力就静默失效(这里生产代码忽略 `SetReadDeadline` 的错误,正是静默失效的温床)。
- **把上一批如实写下的边界当下一批的入口**:「上传按钮这一批没在真机上过」是上一批的边界;这一批开头把它过了,顺手就撞上了被拒时的「网络错误」。
- **派生脚本别用 sed 猜上一次的文案**:从上一批的门禁脚本派生时 sed 没匹配上标题那一行(上一批的措辞和我记的不一样),注释留着上上批的名字;改成每处替换都断言恰好命中 1 次,对不上就报。

**第五轮第三十九批(2026-12-27,控制台六处)**:1 测(relay 454 → 455),1319 → 1320;账目在 CHANGELOG `[未发布] — 2026-12-27 控制台六处` 节。这一批的方法教训:
- ★**「按钮点不到」先量尺寸,再读代码**:取消按钮 Playwright 判「不可见」,我先以为是选择器写错、改了两遍脚本;把按钮的父链逐层打印出来才看到 `#result-stream` 在 `#page-overview(display:none)` 里——结果区根本不在当前页签上。「尺寸是 0」这一个数比读十遍代码管用。
- ★**兜底逻辑要单独量「兜底」的那一半**:Agent 掉线有两条路(SSE 事件 / 10 秒一轮的轮询),两条各缺一半,合起来的表现是「从不消失」;只读其中一条会以为另一条是好的。修的时候两条都补上,各自有用例。
- ★**页面文件有三份副本,变异体要三份一起改**:否则「三份逐字节一致」那条用例替所有变异体挨刀,「全被杀」是假的。
- ★**变异体杀不掉,先怀疑测试自己的桩(第三十八批的教训这一批又用上一次)**:「轮询不看应答是不是比事件旧」第一遍存活——桩里的 fetch 立刻就有应答,事件到的时候剪枝已经做完了,要逼的先后顺序根本没发生;让应答晚 30ms 到才杀掉。
- ★**停掉后台的门禁,不等于门禁停了**:中途停一遍门禁再启动新一遍——新那遍被「已有门禁在跑」的守卫拦下,旧那遍的 bash / node / go 链还在跑、日志被两遍混写;变异体那一步正写在工作树里(`mut-orig-b39` 里留着 3 份备份,三份 `app.js` 带着变异体)。停掉之后:列进程 → 连树杀掉(`taskkill /T`、`stopgate --kill`)→ 确认 `mut-orig-*` 为空 → 核对三份副本的 sha,再启动下一遍。
- **断言要盯住失败时的那个样子**:「按 Enter 后出现新提示符」在修前也过了(第一个提示符出得晚);改成看第二条命令有没有粘在同一行才对。第一次写的「乱码」判定连方向都反了——修后那遍两条 FAIL 才看出来。
- **界面文字分两次读,会各拿到前后两轮的快照**:批量进度的汇总条与 ETA 行读成「0/1」对「完成 100%」;一次 `evaluate` 里读。
- **真机普查脚本自己也会错**:头两遍的 FAIL 里混着选择器写错(卡片 id 本身带 `result-` 前缀)、任务类型没切回来、判定写反——每一处都得回到输出原文核对,不能拿「FAIL」直接当缺陷。

**第五轮第四十批(2026-12-27,定时任务与排队中的任务)**:27 测(relay 455 → 473,cmd/reins 319 → 325,taskstore 31 → 34),1320 → 1347;账目在 CHANGELOG `[未发布] — 2026-12-27 定时任务与排队中的任务` 节。这一批的方法教训:
- ★**bbolt 的 `Batch` 闭包可能被调用多次**:`CancelIfPending` 第一版把「改没改成」记在闭包里,与投递并发的用例第三轮就报「作废成功 1 次、投递成功 1 次」——同一批里别的调用报错时整批回滚、去掉出错的那个再跑一遍,第一次调用里改成了、事务却回滚了,记下的成功是假的。结果只能看 `Batch` 返回的 error,闭包每次按当下的事务重算。
- ★**改了函数的前置条件,先 grep 全部调用点**:`executeRule` 现在要求规则在库里;三条既有用例拿没建过的规则直接调它——全量跑了一遍才看到。
- **正则扫 Go 代码找 panic 模式没用(1491 条命中,全是字符串和注释),换成 AST 小工具(仓外)才看得清**:整数除法 / 取余 52 处、按非常量大小分配 95 处、从末尾切片 15 处,逐条看过,没有缺陷——这也是结果,记下来省得下一批再扫。
- **真机脚本对修前 / 修后要同一份、判定同一套**:第一版把策略问题(离线攒任务)也判成 FAIL,修后也不会过;改成 NOTE 记录数字、只对修得掉的判 FAIL。
- **编辑工具的锚点是模糊匹配的**(把 `entryMap` 写成 `entrymap` 也替换成功)、**多行 `node -e` 静默不跑**(又撞两次)、**grep 的模式以 `/` 开头被当成选项**(本机是 ugrep,用 `-e`)——三件都是「不报错但没做对」,拿结果核对,别拿「没报错」当「做对了」。
- **竞态窗口用接缝确定地排**:「删规则落在写 last_run 之前」这个窗口靠删了再执行是排不出来的(先撞上的是建任务前的确认);拿 `dispatchWrite` 接缝把写帧卡住,删除确定地落在窗口里,修前红 / 修后绿各有各的原因。

**第五轮第四十一批(2026-12-27,任务与结果的大小上限)**:33 测(relay 473 → 482,agent 227 → 237,executors 101 → 115),1347 → 1380;账目在 CHANGELOG `[未发布] — 2026-12-27 任务与结果的大小上限` 节。这一批的方法教训:
- ★**「超时」先看两头各自的日志,再定谁是因谁是果**:任务卡在 acknowledged、Agent 掉线,像是 Agent 崩了(reaper 的日志就是这么写的:「Agent 可能崩溃」);Agent 日志里是 `StatusMessageTooBig`、Relay 日志里是 `read limited at 33554433 bytes`——结果帧超了读上限。一条 40 MiB 的输出、3 秒执行完,后面 20 分钟都是这一个原因。
- ★**重投 + 幂等缓存会把一次失败变成周期性的**:结果发不出去 → reaper 回退重投 → Agent 命中缓存不重跑、把同一份超大结果再发一次 → 又断。单看每一环都是「对的」(不重复执行是幂等缓存的本意),合起来是一条毒任务。修在源头(别产生放不进一帧的结果),不是在 reaper 上加重试。
- ★**变异体的清单本身也会写错**:第一遍 relay 的清单把锚点当成了文件路径(运行器开跑前就崩了、工作树没动);agent 的 5 条里两条编译不过(替换之后变量没人用了)、两条锚点的缩进差一层、一条让 `fitResult` 死循环(靠 go test 自己的超时杀——运行器等进程的上限 480 秒比 go test 的 600 秒短,被外部掐掉时一行输出都没有,记成「用例一个都没跑」);门禁第一遍里 relay 又有 3 条对不上(锚点里多了一个分号、少了一个制表符——按字节对,差一个字符就是 0 处)。清单先过一遍「每条锚点对工作树恰好出现 1 次」的预检(已进门禁脚本),死循环的那类把 go test 的超时调短。
- ★**测试断言要能区分「碰巧」**:字符边界那一条只取一个长度时,切口相对 3 字节一个字的位置是固定的——末尾多 0 / 1 / 2 个字节,三种余数才都轮到;差一个字节数的长度(10 MiB / 3 个字)还把「30 MiB」写成了 10 MiB,一跑才发现。
- **入口与兜底要留余量**:批量 / 编排 / 定时规则 / 脚本库运行只按「类型 + 载荷」量,真任务还带着 task_id / agent_id / timeout;兜底要是卡在同一个数上,贴着上限交上来的任务会「入口收了、投递时又判过大」。4 KiB 余量 + 一条修前修后都该绿的对照用例钉着。
- **真机脚本数「断连」要对得上两头各自的写法**:Agent 读超了上限是把连接直接掐断(RST),Relay 这头只有一行「wsarecv: An existing connection was forcibly closed」,与网络掉线长得一样;Relay 自己读超了才是「message too big: read limited at」;读到对端发来的关闭帧是「StatusMessageTooBig」。三种写法各见了一次,脚本改了两遍才把修前的那一项判红。
- ★**这个执行环境里 heredoc 的反斜杠会被吃掉一半**(`\\]` 进去 `\]` 出来,正则当场坏掉;单个反斜杠没事)——带反斜杠的脚本一律用写文件的方式落盘;三遍才认出来。
- ★**Windows 上的门禁没开 `-race`,看不见数据竞争**:「测试协程读日志、别的协程写日志」的落点必须带锁(agent 的用例用的是 `syncBuffer`;relay 这一条图省事用了裸的 `bytes.Buffer`,本地全量 / 变异体 / 稳定性 30 遍都没事,PR 的 CI 第一遍就报)。本机能跑 `-race`(有 MinGW gcc,`CGO_ENABLED=1`),但这类「先后各一次、中间隔着一段时间」的访问本地经常不报(同一条 9 遍全绿、纯场景 2 遍漏 1 遍)——本地 `-race` 只能当加分项,竞态检测以 CI 为准。

**第五轮第四十二批(2026-12-27,Secret 与脚本库的输入校验)**:18 测(relay 482 → 492,client 53 → 56,cmd/reins-mcp 23 → 28),1380 → 1398;账目在 CHANGELOG `[未发布] — 2026-12-27 Secret 与脚本库的输入校验` 节。这一批的方法教训:
- ★**补一个字段会改掉请求体的形状**:Go SDK 的 `Add()` 一直把应答结构体 `CronRule` 当请求体发(带着 `"id":""`)——给它补上 `Enabled bool` 之后,bool 的零值就是「显式 enabled:false」,Relay 把每条新建的规则都建成禁用。假服务器只会回你让它回的,看不出这一条;是对着真 Relay 跑才发现的。应答结构体不要顺手当请求体用;补字段的时候对着真组件跑一遍。
- ★**注释里的「默认」要对着实现看**:`one_time` 的字段注释写着「默认 true」,实现是「只在没给 ttl 时才置 true」——只给 ttl 的凭据成了可重复读的、显式 false 的被改成一次性;包注释里还写着「Agent 执行前用短期 token 拉取 secret 值」,全仓没有这一步。Secret 的存储层从第九 ~ 十轮起就有用例,可这些毛病全在 HTTP 入口这一层——真机扫描才看得到。
- ★**本机量不到 ≠ 没问题;量不到的那一部分去读运行时的源码**:带扩展名的 Windows 设备名(`CON.ps1`)是从 Windows 11 起才放开的,本机就是 Windows 11,真机上这些名字照样落盘;Server 2019 / 2022 上落不了盘——这一条是读 Go 自带的 `internal/filepathlite` 才定的(哪些名字保留写得一清二楚,`COM0` / `LPT0` 不在其中)。同理,列表跳过 `Info()` 失败条目那一条只在 Unix 上走得到(Windows 的 `DirEntry.Info()` 回的是读目录时拿到的那份信息,不会失败;Unix 上要再 stat 一次,文件没了就失败)——用例用的是假条目,修前的 panic 也是拿假条目对着修前代码复现的。
- ★**空结果先怀疑工具**:第四十一批的真机扫描脚本把审计查询的 `limit` 写成了 2000(上限 500,超过回 400),拿到「审计 0 条」,差点记成「审计没写」——脚本自己的参数先核对;这一批的扫描脚本把审计查询改成翻页取全、按「存进去的条数 = 记下来的条数」逐项对。
- **对照用例要写清楚它在对照什么**:「审计只记 ref 不记值」这一条修前修后都该绿;第一版的参数在修前也红(修前不给 ttl 就是另一条缺陷),分不清红的是哪一条——改成显式 `ttl:60, one_time:false`,只盯审计这一件事。
- **新闸会挡住既有用例的夹具路径**:第四十一批的用例靠「上传 17 MiB 脚本」造出一个大任务,现在上传入口先回 413——用例改成把大脚本直接写进脚本目录,它原来钉的那条断言(任务入口 413)不变。改用例的时候别把断言一起删了。
- ★**停门禁要停到脚本本体**:外层任务「停止」只结束包装 shell,门禁的 bash 和它下面的变异体运行器照跑(第三十二批撞过一次,这一批又犯——脚本的工作树路径片段不在命令行里,停门禁的工具认不出它的 bash,relay 的运行器被杀之后循环接着跑 client 那一份);两份被杀在中途的变异体按盘上备份还原。现在片段是门禁脚本的必填参数,工具排除自己的祖先链与执行命令的工具自己的外层 shell;停完必须还原备份并核对 `git status`。门禁脚本里的文件路径开跑前先核对一遍(正则文件在 `tools/` 下、脚本里少写了前缀,Node 抛错、0 个用例跑了)。

**第五轮第四十三批(2026-12-27,webhook 告警)**:18 测(relay 492 → 510),1398 → 1416;账目在 CHANGELOG `[未发布] — 2026-12-27 Webhook 告警` 节。这一批的方法教训:
- ★**本机没撞上 ≠ 没有:竞态检测器只报数据竞争,报不了「两段临界区之间」的逻辑竞态**——改成每个地址一条队列后的第一版,工作协程「发完一条上锁看一眼、解锁,下一轮再上锁取」,中间被 `close()` 清空就取到空切片。Windows 上稳定性 × 30、本机 `-race` × 3 全绿;Linux 的 CI 一跑就 panic(调度不同)。专门写一条挤窗口的用例(排几条、发到一半就关,重复 1500 轮)之后本机 0.26 秒就复现——窗口窄的竞态要靠「专门挤窗口的用例」加 CI 的另一个平台,不能靠「跑了很多遍没红」。
- ★**变异体存活 = 那段代码没有用例走到**:两个脱敏变异体存活——`redactURL` 只在连接失败时才跑得到,而用例一直走的是「对方回 500」(错误信息里本来就没有地址);补「连不上的地址也不把 token 写进日志」之后才被杀。写用例时对着「这段代码什么时候才会执行」看一眼,别只对着断言。
- **门禁脚本里 `cd` 之后别用相对路径找文件**:正则文件读不到、`-run` 成了空——把 relay 整个包拿去跑了竞态检测(224 秒),还撞上一条无关的上传超时(第四十二批同一个坑的变种:路径要先核对,核对要发生在拿它当参数之前)。
- ★**包内用例全绿不等于设计对:「一个参与者慢不拖累别人」只有配了多个参与者、其中一个卡住才看得出**——第一版是全局一个队列,风暴用例只配了一个地址,26 条全绿;真机扫描配了 8 个地址,其中一个每条压 1.5 秒,40 条告警把排在后面的 Agent 离线通知挡了一分多钟。并发 / 排队类的设计要有一条「多个参与者、其中一个卡住」的用例(这一批补了「慢地址卡住时别的地址照发」)。
- ★**限流是按接收端算的,不是按 Relay 的发送速率**:40 条告警同时发向钉钉,Relay 这边看是发出去了 40 次,机器人那边按每个每分钟 20 条拒掉后面的——「HTTP 200 但 errcode ≠ 0」要当失败,发送间隔也要按地址限。两家的公开文档写着每个机器人每分钟 20 条,本机量不到那一步(接收端是本地拟的),间隔是对着文档写的数。
- **扫描脚本取「第一条」之前先问一句到的是不是同一个发送方**:两个地址打向同一个接收路径、改成各发各的之后谁先到不定,脚本拿「第一条」当 slack 格式的记录,修后这一项反而红了——按内容认(请求体里有没有 `text`)。
- **变异体清单的锚点要带足上下文**:同一个条件在文件里出现两处(建队列时定限速、发完后查 errcode),日志参数也是两处——生成清单时逐条数「恰好出现 1 次」,这一批拦下三次;另有一次是我把源码记错了(按字节对锚点的好处)。三个变异体编译不过(替换之后留下没人用的变量)——编译不过不算「被杀」,改写成 `hostname[:0]` 这种编译得过的样子后重跑。
- **核对行尾别把 `$'…'` 写进双引号**:`echo "$(grep -c $'\r$' f)"` 里 `$'…'` 不是 ANSI-C 引用,LF 文件也数出「每行都带 CR」,差点去改没问题的文件;行尾以 `file` / `od -c` 为准。
- **第四十二批收口时没来得及记的三件**:提交脚本的文件清单漏了一个新测试文件(`git reset --soft` 之后第一次 commit 把两笔并成了一笔;现在清单齐全、用 `reset --mixed`、提交后核对工作区必须干净);文档脚本的核对模式漏了退出、对着真工作树按演练数字写了 AGENTS.md(还原;核对模式现在在写文件之前退出);三个变异体编译不过——编译不过不算「被杀」。

---

## 下一步(Next Steps)

按优先级排序的演进方向:

> **2026-11-18 欠条复核(债务收口战役)**:未划掉的三项——①水平扩展 Redis 联邦(2026-12-24 更正:不是「待实测」——草稿已在 v4.2 删除、没有实现,对外文档同日改成实情)、②Linux 执行器补齐(systemd/包管理/journalctl,大特性)、③控制台租户/组织管理 UI+审计回放(大特性)——均需 owner 决策或环境,维持原状。仓内文档承诺扫描:审计 tail 注释承诺已由 `/api/audit/query` 接棒收口(2026-11-13,CHANGELOG 有账)、三份 web 拷贝(web//console/web//relay/web/)实测逐位同步、OpenAPI 含全部审计端点、非测试 Go 代码 TODO/FIXME 零标记。

### P0 — 生产硬化

**第三轮加固已做(2026-12-17 ~ 18,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-18`)**:控制台注入一类(图片字段 / 能力名 / 进度 / 批量报错原文 / 取消按钮)+ SSE 重连丢监听 + 重复卡片 + 刷新后结果显示成 JSON;Agent 注册自报字段收敛(能力白名单集中在 `proto.Cap*` / `IsKnownCapability`);`/install.ps1` 与 `/api/bootstrap` 单引号烘焙 + Host / 参数校验;传输完整性(畸形摘要不 panic、过大 `.part` 丢弃、Relay 入口校验 `?sha256=`);路径策略解析上级链接目录;cron 规则(省略 enabled = 启用、重复 ID 409、ID / 表达式落库前校验、帮助文案改 5 字段);CLI(`-h` 退出码、`events` 短 task_id / `--filter` / `--json`、deploy retry 与 validate、`config set` 假成功 / 正则 / 编码 / 缺失文件、`task stream` 退出码);流式端点审计 / 离线排队 / 订阅时序与 SDK `StreamExec` 的 EOF 空转 / 256KB 截断 / 60 秒超时;`deploy/openapi.yaml` 修掉 `/api/tasks` 重复定义,补齐 6 个缺失的端点与 `DELETE /api/crons/{id}` 的路径形态。门禁新增四道:控制台核对脚本、三份拷贝逐字节一致、能力标记过 proto、OpenAPI 契约与路由对账。

**这一轮没做、留给下一批或所有者**:
- **第四轮已做(2026-12-21,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-21 实时输出`)**:stdout 实时外送(Agent → Relay → SSE / 控制事件流)、CLI `task stream` 原样打印与 `logs tail` 真流式、控制台实时输出框;超时如实报告、CLIXML 解码(失败原因可见)、Ctrl+C 取消远端任务、事件总线丢弃日志限速、审计日志关闭的数据竞争。
- **第四轮第二批已做(2026-12-21 ~ 22,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-21 运维命令`)**:运维命令的参数解析(`parseArgs`)、任务 ID(`uniqueNano()`)、service / proc / logs / sync / snapshot / watch / tag 双方言与失败如实报告、服务名 / 进程名按字面量匹配(PowerShell `-Name` 通配符 / systemctl 通配符 / pkill 正则)、`watch check`、Linux 快照的进程列表、Agent 路径黑名单的边界匹配;Windows 与 Linux(WSL2)两个真实 Agent 的端到端(46 / 62 项)。
- **第四轮第三批已做(2026-12-22,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-22 net / find / config`)**:`net` / `find` / `config get · backup · diff` 的目标校验(主机名 / 端口 / `--state` 白名单 / 控制字符)、路径按字面量(`-LiteralPath` + `psQuote` / `shQuote`)、按目标平台双方言、不存在就失败;`net check` 的 IPv6(Windows 按地址族建 `TcpClient`、Linux `/dev/tcp/::1/端口`);Windows PowerShell 5.1 带方括号的缺失路径不报错的四个 cmdlet(`Get-Item` / `Resolve-Path` / `Get-FileHash` / `Copy-Item`)→ 存在性一律 `Test-Path -LiteralPath`,已上线的 `config backup` 假成功一并修;Windows 与 Linux(WSL2)两个真实 Agent 的端到端(35 / 37 项)。
- **第四轮第四批已做(2026-12-22,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-22 分片传输`)**:分片传输的四件远端操作(查已传分片 / 合并 / 查大小 / 查哈希)按目标平台双方言、路径按字面量 + `Test-Path -LiteralPath`、查大小 / 查哈希对绝对路径不再 `Join-Path $ws`、合并失败分三类(`MERGE_FAIL` / Relay 拒收不重试)、合并先写 `.merging` 再改名、平台查不到时分片上传一开始就停、sh 版 SHA256 工具回退;Windows 与 Linux(WSL2)两个真实 Agent 上 60MB 的分片上传 / 断点续传 / 分片下载(15 / 18 项)。
- **Agent 的 `allow_all_roots` 默认值不生效**(2026-12-22 实测,没动):配置注释 / `config.example.json` / `docs/AGENT-SETUP.md` / Agent 的日志都写「未配置 allowed_roots 默认放开整盘」,实际 `ensureWorkspace` 先把 workspace 与 exe 目录追加进 `AllowedRoots`,`resolveAllowedRoots` 的「整盘兜底」分支走不到——真实默认 = 只允许 workspace 与 exe 目录。把文档改成实际行为,还是让这个开关重新有意义——所有者定。
- **分片下载的大小自检**(2026-12-22 没动):分片下载的总大小以 CLI 在目标机上探测到的为准;PowerShell 侧的 workspace 探测按进程名列出所有 Agent 的 workspace,同一台机器跑着多个 Agent 且各自的 workspace 里有同名文件时可能认错(探到的大 → 最后一片大小不符、下载失败;探到的小 → 下载到的是被截短的真实文件,靠整文件 SHA256 校验拦住,目标机上算不了哈希时拦不住)。sh 版沿父进程链找,先找到的就是执行这次任务的 Agent,不会认错。根治是让 Agent 在传输协议里报告文件大小(协议改动);便宜的缓解是下载完再向 Agent 要「偏移 = 总大小的 1 个字节」确认文件到头了。
- **`deploy_init` 模板里的示例步骤是 PowerShell 命令**(`Move-Item app.exe.new app.exe -Force` 等;`rescue` 的两处已在第四轮第五批改成 `-LiteralPath` 并核对结果):模板给的是 Windows 的写法,Linux 的 Agent 上 `deploy run` 的 exec 步骤也只会发 powershell 任务——批量部署与 Linux 上的 playbook 一起看。
- **★ Relay 不知道 Agent 的工作池有多大**(2026-12-22,第五轮第二批之后剩下的;协议变更,所有者定):补投现在全靠信号——Agent 每结束一个任务补投一个、没有信号按退避探测、重连时全量补投;重连那一下超出的会被拒一轮(之后按位置补)。让 Agent 在注册 / 心跳里带上池大小,才能从一开始就按位置投。
- **`POST /api/tasks` 写帧失败时回 502,但任务留在 pending**(2026-12-22 没动):补投要等 Agent 重连;要么回 202「已排队」,要么把任务判失败——所有者定。
- **第五轮第四批已做(2026-12-23,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-23 任务存储关闭` 节)**:任务存储关闭与并发读写的数据竞争、关库不等正在进行的读写(`Store` 换读写锁:`Close` 持写锁,其余方法持读锁)。
- **显式版本号同名覆盖、上传进行中的版本可被下载到半个文件**(2026-12-22 查自动版本号时看到的,没动):`POST /api/updates/upload?version=vX` 再传一次会截断重写,上传中途断开时二进制已被删掉(同名覆盖的场景下只剩旧的 `.sha256`);下载端点边写边读,靠 Agent 的 SHA256 校验拦住。先写临时文件、传完再改名可以做;同名覆盖是保留还是拒绝——所有者定。
- **第五轮第五批已做(2026-12-23,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-23 传输与隧道的通道登记表` 节)**:传输与隧道的通道登记表(进行中的 `transfer_id` / `tunnel_id` 回 409、隧道开头的数据不丢、轮询接已有会话、Agent 断线后请求立即结束 / 回 502、没人在读时丢帧、隧道 60 秒没人轮询自动关)。
- **下载在 Agent 断线后「正常结束」**(2026-12-23 第五批看到,没动):响应头已经是 200,处理函数发完缓冲里的数据就返回——客户端看到的是一个干净结束的短文件,分不清是传完了还是断了(隧道轮询流同理)。可以让 Relay 这时掐断连接(`http.ErrAbortHandler`)让客户端看到意外 EOF,是行为变化,留所有者定。
- **控制台的 `transfer_id` 是 `"xfer-" + Date.now()`**(2026-12-23 第五批看到,没动):同一毫秒发起两次会撞 ID;以前撞了是顶掉通道(第五批修的那条),现在是后到的回 409——不再静默出错,但报错本身还在。三份相同的 `app.js`(`relay/web` / `console/web` / `web`)要一起改。
- **第五轮第三批已做(2026-12-22 ~ 23,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-23 任务 ID`)**:同 ID 并发提交只有一个成功(`CreateTask`,bbolt / 内存)、Relay 与 CLI 自己生成的 ID 不撞号(`internal/uniq` 严格递增的纳秒戳;任务 / cron 规则 / `task run` / 批量 / DAG / shell 会话 / 兜底 `transfer_id`)、cron 规则新建的查重与落盘并进一个写事务(`CreateCronRule`)、自动版本号 / 自动快照名撞名不覆盖。
- **第五轮第二批已做(2026-12-22,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-22 Relay 调度`)**:工作池满之后 pending 的任务按空位补投 / 退避探测 / 重连全量补投、一次投递只记一次 Attempt、下发后的回写不再盖掉先到的回帧、拒收不烧投递次数(`NackToPending`)、在途计数在结果 / 拒收 / 取消三条路径上都减且只减一次、并发投递后到的视为已投递、补投的三处细节(过不了闸的不挡后面的 / 输掉竞争不白扔凭据 / 帧写不出去就停并退避再探);Windows 与 Linux(WSL2)两个真实 Agent 的端到端(12 / 12 项)。
- **第五轮第一批已做(2026-12-22,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-22 Go SDK 与 MCP 服务器`)**:SDK 的 `RunCommand` / `StreamCommand` / `Sysinfo` 按 Agent 平台选任务类型、任务 / 上传 / 下载的 ID 不再撞号、错误带 Relay 的原因、`Secrets().Delete` 看状态、任务被取消立刻返回、上传 / 下载走流式连接并带大小与 SHA256、SSE 单行上限 64MB、`SubscribeTaskResult` 流结束就返回;MCP 的参数校验、panic 隔离、stdin 超长行退出码 1;Windows 与 Linux(WSL2)两个真实 Agent 的端到端(36 / 34 项)。
- **SDK 的 `UploadCompressed` / `DownloadDecompressed` 名不副实**(2026-12-22 没动):前者发送前 gzip——Agent 落盘的就是 gzip 数据(注释里写着「Agent 需在写入前解压」,没有实现),后者假设对端发的是 gzip。要么在 Agent 侧实现解压,要么把这两个方法改成如实的名字 / 删掉——所有者定。
- **MCP 一次 `tools/call` 是同步的、`reins_power` 没有二次确认**(2026-12-22 没动):调用方在它返回之前发来的其它请求要排队,`notifications/cancelled` 不打断正在执行的工具;电源操作经 MCP 调用没有 CLI 那样的 `--yes`——受标签白名单与审计约束,是设计如此,要不要加确认由所有者定。
- **macOS Agent 没有实测**(没有机器):SDK 的方言选择放宽到了 macOS,sh 版体检在没有 `/proc` 的平台上 `cpu` 是 `null`。
- **第四轮第五批已做(2026-12-22,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-22 其余命令的旧参数解析`)**:其余命令的参数解析(exec / power / monitor / sysinfo / update / diagnose / compare / inventory / health-check / history / tag / rescue / deploy / alert / file 的参数入口)、`exec -c` 按平台选任务类型、`exec -s` 的 `.sh` 脚本语言(标的是 bash、执行器不认,从来没有成功过)、exec / rescue 按结果给退出码、Relay 403 → 退出码 5、`net ping / dns / trace` 的 `[IPv6]`、`update rollback` 如实报错、`update push -f` 用上传响应里的版本、rescue 脚本核对服务状态、`deploy batch` 与 `target_tag` 如实报「尚未实现」;Windows 与 Linux(WSL2)两个真实 Agent 的端到端(55 / 51 项)。
- **按标签批量部署**(2026-12-22 没做):`deploy batch` 与 playbook 的 `target_tag` 此前只是文档与半成品,现在如实报「尚未实现」。要做的话得按 `deploy run` 的步骤语义(upload / exec / script / retry / 规则 ack)对每个 Agent 各跑一遍——是个功能,不是补丁;所有者定要不要。
- **`update rollback` 没有可用的实现路径**(2026-12-22):Agent 只在自更新后 60 秒健康检查失败时自动回滚,没有「回滚」任务类型;手动回滚是 `update push --version <旧版本> --force`。要不要加回滚任务类型,所有者定。
- **`health-check`(一次性)与 `diagnose` 在 Agent 有告警 / 诊断失败时退出码仍是 0**(2026-12-22 没动):诊断是报告不是检查;要让 `health-check` 按健康状况给退出码是语义决定(定时巡检 `--schedule` 创建失败已是 2)。
- **`task run` / `task batch` 仍用标准库 `flag`**(写错会报错,只是 `task batch -tag` 与 `exec --tag` 是两种拼法)。要统一的话连同 `--json` 之类的全局 flag 一起看。
- **Relay 侧维护标签**:`tag add / remove` 现在如实报「改不了」;要真正可用需要 Relay 侧持久化 + 注册时合并 + 审计 + 角色门——产品决策,留所有者。
- **控制台 CSP**:`index.html` 仍有静态内联事件处理器,加 CSP 要先把它们挪出去(改加载方式)——所有者定。
- **Agent 子进程的 `CREATE_NO_WINDOW`**:Agent 给子进程只设 `CREATE_NEW_PROCESS_GROUP`;Agent 自己没有控制台时(被平台 `detached` 拉起、计划任务、wscript 启动器),任务的 PowerShell 会新开可见窗口。所有者定(服务安装形态在会话 0 里不受影响)。
- **第五轮第六批已做(2026-12-23,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-23 Agent 控制面` 节)**:Agent 控制面(执行器 panic 转失败结果、票据信令的校验与隔离、shell 会话的输出顺序 / 重复 ID / ID 校验、数据面连接的写协程与重连退避、任务取消句柄、`lastInput` 的锁)。
- **第五轮第七批已做(2026-12-23,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-23 PowerShell 反馈面` 节)**:PowerShell 反馈面(Agent 内联命令改走 stdin + 包装脚本、语法预检与提示、受约束语言模式回落、SDK `RunCommandFull` / `CommandFailureError`、MCP `reins_run_command` 带 stderr 与退出码、`internal/clixml` 共用解码、速查表 `docs/powershell-notes.md`)。
- **第五轮第十批已做(2026-12-24,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-24 文件传输会话` 节)**:文件传输会话拒绝重复的 transferID;对负载敏感的断言在负载下核了一遍(没复现的不改,两处先等结果处理完再断言)。
- **第五轮第十一批已做(2026-12-24,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-24 文件传输的收尾` 节)**:直连下载超时不再让 Agent 进程崩溃;客户端中途断开的两条路径(上传 / 下载)收尾补齐;清扫、重连、慢请求体几处缺陷。
- **MCPB 安装包已入库(PR #9,2026-12-24 合并;所有者同意)**:`scripts/build-mcpb.sh` 把 `reins-mcp` 打成 `.mcpb`(Claude Desktop 一键安装),`.goreleaser.yaml` 的 `release.extra_files` 随 Release 上传四个附件,CI `build-test` 加了打包冒烟。**下一个版本发出来 Release 才有这些附件**;登记到官方 MCP Registry / Smithery 要所有者本人登录(步骤在 `docs/mcp.md` 文末)。
- **建议出补丁版(2026-12-24;发版归所有者)**:v4.8.0 ~ v5.0.0 都有「持有 update 权限的操作员可把 Agent 凭证引到别的主机」这条链路(见 CHANGELOG `[未发布] — 2026-12-24 自更新与看门狗` 节);两头升级最好,只升一头也能挡住。
- **第五轮第九批已做(2026-12-24,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-24 自更新与看门狗` 节)**:自更新与看门狗(下载地址按 Agent 自己的连接拼、Agent 凭证只发自己的 Relay、下载大小上限、自动更新占锁、看门狗查不到不动手、回滚 / 落位失败还原、状态文件计数累加、`.bak` 原子写、`atomicWriteFile` 落盘、四条测试断言)。
- **第五轮第八批已做(2026-12-24,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-24 Agent 配置与服务控制` 节)**:Agent 配置与服务控制(时长写法、服务模式修正危险配置、服务管理命令按配置找服务、mTLS 注册的 panic / 超时 / CA 校验 / 失败重试、`saveConfig` 原子写、结果队列「10 次放弃」生效、故障切换不改写配置、TunnelReady 回调加锁)。
- **子代理清单里还剩的(2026-12-24;都是留所有者的取舍,不是待办)**:`sha256` 为空时跳过校验、健康自检 60 秒写死、`rescueSlaveViaRelay` 没有调用方、看门狗找从服务用的名字写死 `reins-slave`。
- **受约束语言模式的回落没在真机上验过**(2026-12-23;本机模拟不了,只验了注入的语言模式):建议在真有限制的机器上跑一次 `reins task run -t powershell -c "Write-Output ok"`。
- **CI 没有 Windows 任务**(2026-12-23 提出,没动):要真 `powershell.exe` 的用例全在本地门禁跑,CI 的 job 都是 `ubuntu-latest`;加不加 `windows-latest` 留所有者。加之前先确认测试里没有真执行的高危命令——Windows runner 上 `go test` 是提权运行的,这一批清掉了最后两条。
- **TypeScript 版 `reins-mcp`(另一个仓)没跟着改**:它的 `reins_submit_task` / `reins_get_task` 交回去的还是原样的 stderr(新 Agent 是纯文本,没升级的 Agent 是 CLIXML)。
- **关闭 shell 会话 / `monitor` / 电源操作只结束直接子进程**(2026-12-23 第六批读代码看到,没动):任务进程走 `executors.runManaged`(整棵树收掉),这三处没走——交互会话里起的长驻命令在关掉终端后留着。改不改留所有者。
- **没有深审的面**:proto 其余消息、win32、TypeScript 版 `reins-mcp`;Agent 直连监听里票据过没过期看的是 Relay 的时钟(Agent 的钟慢 60 秒以上票据就不过期,仍是一次性——协议不动)。
- **第五轮第十二批已做(2026-12-24,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-24 传输被拒绝时带种类` 节)**:Agent 拒绝带种类,Relay / 直连握手按种类回状态码,CLI 退出码跟着分(文件不存在 = 4,只有策略拦截才是 5);直连被明确拒绝后两个方向都不回落中继。
- **第五轮第十三批已做(2026-12-24,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-24 分片传输的收尾与续传` 节)**:分片传输两头都是校验通过才动目标文件;续传按内容认片(上传比每片哈希 / 下载记凭据);分片被明确拒绝即终态;一片失败后错误不丢、不合并;重试耗尽不再白等。
- **第五轮第十四批已做(2026-12-25,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-25 远端任务的超时随文件大小走` 节)**:查哈希 / 列分片 / 合并的远端任务超时随文件大小走(只放宽、不收紧);没查到哈希的下载收尾明说没校验。
- **没校验的下载退出码仍是 0**(2026-12-25 第十四批看到,没动):查不到远端哈希的下载现在收尾会明说「没有做整文件校验」,退出码却与校验过的一样,按退出码判断的脚本分不出来。给一个专门的退出码是行为变化,留所有者定。
- **16MB/s 是假设的最低读速**(2026-12-25 第十四批):比它还慢的存储上,大文件的三处远端任务仍会超时;没在真实的慢盘上测过(真机复现用的是 CPU 限速)。要更稳得在远端量速率,这一批没做。
- **第五轮第十五批已做(2026-12-25,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-25 孤儿分片清扫` 节)**:孤儿分片清扫不拆在途上传(按家族记动静)、不碰用户文件(分片按形状认、`.part` 只删自己写过的)。
- **Agent 重启之前留下的 `.part` 半成品不再被清扫**(2026-12-25 第十五批的行为变更):Agent 只认本进程里自己写过的;下一回同一路径的上传会接着用或截掉它,别的会一直留着。要跨重启也清,得在磁盘上记下自己写过的临时文件——做不做留所有者。
- **2 小时的续传窗口**(与修前一致):中断超过约 2.5 小时再回来,分片已被清、整个重传。要不要放宽(比如 24 小时)留所有者。
- **第五轮第十六批已做(2026-12-25,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-25 整文件下载` 节)**:整文件下载半截不报成功(Relay 没传完不让应答正常收尾 + 应答头 `X-Xfer-Size`;CLI 对长度、先写 `.dlpart`、管道模式 stdout 只有文件内容)。
- **整文件下载没有 SHA256 校验**(2026-12-25 第十六批看到,没动):协议里 Agent 不报哈希(直连路径有 trailer 带哈希);长度对得上只说明字节数对,内容靠传输层。要加得动协议——留所有者。
- **没传完的下载,客户端这头从「正常结束」变成「连接出错」**(2026-12-25 第十六批的行为变更):网页控制台的下载按理会标成失败(没在浏览器里实测);SDK 的 `Download` 读 body 时得到错误。整文件下载失败不重试(与修前一致)。
- **第五轮第十七批已做(2026-12-25,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-25 不带哈希的上传` 节)**:不带摘要的上传不续传、等大的旧半截不当成品。
- **控制台 / 管道 / 流式 SDK 上传中断之后重传要从头传**(2026-12-25 第十七批的行为变更,修前接着传):要让控制台也安全地续传,得加协议(比如只对文件开头一段算哈希、Agent 续传前核对这一段)——做不做留所有者。
- **第五轮第十八批已做(2026-12-25,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-25 Relay 放弃一次传输` 节)**:Relay 放弃一次传输时让 Agent 一起收尾(上传:续传跳字节失败 / 等 ready 超时 / 等 ready 时客户端走了 / 数据帧写不出去 / isLast 写失败;下载:等 ready 超时 / 等 ready 时客户端走了);回给客户端的应答不变。
- **第五轮第十九批已做(2026-12-25,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-25 续传不再整文件重算哈希` 节)**:带摘要的上传边收边落哈希检查点,续传只补算检查点之后的那一截;旧半截(没有检查点)第一次续传仍要整个算一遍,但边算边落,第二次起只补算尾巴。
- **第五轮第二十批已做(2026-12-25,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-25 开隧道的拨号不占 Agent 的读循环` 节)**:开隧道的拨号放到自己的协程里;拨号期间收到关闭 / 断线的收尾;按会话本身收尾;Relay 等不到 ready / 客户端走了时通知 Agent 关隧道。
- **Relay 等隧道 ready 的上限 10 → 15 秒**(2026-12-25 第二十批的行为变更):目标不通时客户端拿到 200 accepted:false + Agent 给的原因,不再是 504;Agent 卡死时 504 晚 5 秒到。
- **核对后没改**(2026-12-25 第二十批):Relay 空闲定时器的到期回调按 ID 找会话(窗口是微秒级);Agent 侧没有「隧道开着却没数据」的超时(靠 Relay 的 60 秒空闲检查)。
- **第五轮第二十一批已做(2026-12-25,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-25 隧道在 Agent 这头断了要告诉 Relay` 节)**:隧道在 Agent 这头断了(远端关闭 / 写远端失败)发 tunnel_close;Relay 转发数据中途隧道关了就停、回 404 带已转交字节数;CLI `tunnel -L` 轮询流结束时半关本地连接;CLI 轮询不是 200 时不把 Relay 的错误体写进本地连接(修的过程中在真机上露出来的旧毛病)。
- **行为变更**(2026-12-25 第二十一批):`/api/tunnel/data` 在隧道中途关闭时从 200 sent:true 变成 404;请求体读出错时回 400(以前回 sent:true,但没人收)。
- **第五轮第二十二批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 隧道写远端不占读循环` 节)**:隧道写远端放到每条隧道自己的协程里(发送队列 8MiB),读循环不再被「目标不读」拖住;一块数据 10 秒写不出去照旧关隧道。
- **队列满了还是要等**(2026-12-26 第二十二批的边界):往不读数据的目标灌超过 8MiB,读循环照样卡到写超时(真机 16MiB 卡 10 秒)。要既不卡又不掐断得做按隧道的暂停 / 继续——新增一条 Agent → Relay 的控制信令(不能用现成的二进制控制帧:旧 Relay 把 flags≠0 的隧道帧当成 EOF),方案在 CHANGELOG 这一节,留所有者定。
- **留所有者**(2026-12-25 第二十一批):Relay 收到 Agent 的 tunnel_close 不记审计;目标 10 秒不读就掐断隧道对交互式会话偏严,流控做好后要不要放宽。
- **第五轮第二十三批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 上传初始化不占读循环` 节)**:上传 / 下载的初始化(续传重算半截、已满快路径)放到自己的协程里,读循环不再被它占着;取消 / 中断先到记下、做完再办;断线算到当前这一块就收手、什么都不登记;直连的初始化不跟着控制通道作废。
- **边界**(2026-12-26 第二十三批):只有没有哈希检查点的半截会久;Relay 等 ready 还是 30 秒(半截约 25 ~ 29GiB 起照样 504 + 取消——区别是这 30 秒 Agent 不卡,检查点也落下了,重试只补算尾巴);断线收手之后重连的那一次要补算没算完的部分;ready 可能乱序到达;半截很大时取消要等初始化做完才生效(几秒到几十秒,这期间 transferID 和路径还占着)。
- **第五轮第二十四批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 编排状态快照是自洽的` 节)**:编排状态快照是自洽的——收尾把回填和结果放在同一把锁里一起落地,`GET /api/dag/{id}` 一次锁里取节点 + 结果;「已结束」以结果在不在为准。
- **边界**(2026-12-26 第二十四批):回填是 O(节点数²) 而且持着状态锁(几千个节点的编排,收尾那一下状态查询要等几毫秒到几十毫秒);别的异步端点没逐个核对有没有同款「分两次看」(批量作业没有:结果在关 done 之前写、读的一头等到 done 才读)。
- **第五轮第二十五批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 路径占用只属于占它的那条上传` 节)**:路径占用只属于占它的那条上传——会话退出时只放自己占过的路径;控制通道重连不再把直连下载的路径记成占用。
- **边界**(2026-12-26 第二十五批):同一条路径一边上传、一边下载仍然允许(下载读正式文件、上传写 .part)。
- **第五轮第二十六批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 上传互斥按文件算` 节)**:上传互斥按文件算——路径占用的键 = 解析出来的文件(符号链接、目录联接、大小写、长路径前缀、`..`);会话记下占的时候用的键、按记下的放;占用表的值是原始路径(孤儿清扫按值比对)。第二十五批边界里「路径占用按字符串算」那一条到此清掉。
- **边界**(2026-12-26 第二十六批):8.3 短名没处理(这台机器的系统盘和 D 盘都不生成短名,验不了;开着 8.3 生成的卷上 `PROGRA~1` 这类写法仍是另一个键);映射盘符和它背后的 UNC 路径各算各的;卷挂载点没实测(靠「只换成真实存在的目标」那道检查挡着);解析在占的那一刻做(占着期间链接被改指,键不跟着变);目标是符号链接时偏保守(往它指向的文件的上传也被拒,等前一个传完再试)。
- **第五轮第二十七批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 下载的本地互斥` 节)**:CLI 下载的本地互斥——`file download` 往本地文件写之前先拿锁(`<目标>.reins-dl.lock`),分片 / 整文件 / 直连回落中继同一把;没人放的锁按「进程不在了 / 心跳停了 5 分钟」接管,接管要排队;撞上立刻报错(退出码 1)。`pathKey` 搬到 `internal/xferpath`,Agent 与 CLI 共用。候选清单里「两个 CLI 同时往同一个本地文件下载没有互斥」到此清掉。
- **边界**(2026-12-26 第二十七批):只管 CLI 自己(SDK / MCP / 别的客户端写同一个本地文件不知道);心跳停了 5 分钟以上的持有者被冻住又缓过来时两边都在写(5 分钟不是配置项);PID 被复用、锁在网络共享上只能等心跳;Ctrl+C 之后锁文件会留下(下一次往这个文件下载时接管并顺手删掉);分片下载往还不存在的目录里下现在会建目录;真机只验了分片那条路(整文件、直连只有假 Relay 上的用例)。
- **第五轮第二十八批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 编排调度不再空转` 节)**:编排调度不再空转——`internal/dagflow` 的调度循环改成「节点到终态才叫醒」,等长任务时 Relay 不再每秒醒几千遍扫全图;取消收尾不再热转。调度语义没动(和修前循环的随机图对照)。这一条候选清单里没有,是读代码时看到的。
- **边界**(2026-12-26 第二十八批):每来一个终态仍扫一遍全图(没做成增量;一张 1000 个节点的图整个生命周期里扫两千遍上下);Linux 上的修前数没量(WSL 卡着;定时器粒度不一样,修前应当更重);Relay 里取消那条路平时走不到(编排用 `context.Background()`);relay 收尾时回填节点状态是 O(N²) 且持锁(1000 个节点几毫秒、每张图一次,核对后没动)。
- **第五轮第二十九批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 dag status -w` 节)**:`reins dag status -w`——文档写法(`<id> -w`)以前被忽略、只查一次就退出 0,现在写在 ID 前后都认;编排没全部成功时退出码 2;等的时候只在有节点变了状态时重打。候选清单里没有这一条,是给 `dag status` 补用例时照着文档敲了一遍才撞出来的。
- **行为变更**(2026-12-26 第二十九批):`dag status -w` 在编排没全部成功(有节点失败或被跳过)时退出码 0 → 2「任务执行失败」(和 `task run` 同一个);`dag status <id>` 后面跟了 `-w` 以外的 flag 从「忽略」变成报错。靠「失败也退出 0」的脚本要改。
- **边界**(2026-12-26 第二十九批):只认 `-w` 这一个 flag(没有换成通用的「flag 可写在任意位置」);「有节点变了状态」只比节点的 ID 和状态;别的不接位置参数的子命令没有逐一检查(普查只看了文档和用法说明里写出来的命令行)。
- **第五轮第三十批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 task result --watch / batch watch 的退出码` 节)**:`task result <id> --watch` 和 `batch watch <id>` 以前一律退出 0(任务失败 / 投递失败 / 被中断都是),现在失败 2、被中断或超时 3、成功 0;`task result --watch` 的 JSON 模式 stdout 只留结果文档(以前前面混着一行「跟踪 …」)。
- **行为变更**(2026-12-26 第三十批):`task result --watch` 任务失败 0 → 2、跟踪被中断或超时 0 → 3;`batch watch` 有目标投递失败 0 → 2、被中断 0 → 3;`task result --watch -o json` 的 stdout 少了开头那一行文本(以前整段不是合法 JSON)。靠「失败也退出 0」的脚本要改。
- **第五轮第三十一批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 批次进度按执行结果计数` 节)**:异步批次的进度按任务的执行结果计数(第三十批记的那条「已知、待修」)——投递成功只记 `executing`,Agent 把结果送回来才定成败;每个目标都有了结局才 `finished` / 才发 SSE `done`;等待上限 2 × 任务超时 + 30 秒,到了没结果按失败收尾;被取消的任务不再等;重复 / 迟到的结果不改写。真机:命令失败的批次修前 182 毫秒「成功率 100%」退出 0,修后等命令跑完、退出 2、成功率 0%。
- **行为变更**(2026-12-26 第三十一批):`GET /api/batch/{id}` 的 `status: finished`、SSE 的 `done`、`batch watch` 的收尾,从「投递完」变成「每个目标都有了执行结局」(命令跑多久跟多久;Agent 掉线又没回来时最多再等 2 × 任务超时 + 30 秒);`succeeded / failed / success_rate` 从投递口径变成执行口径;`batch watch` 在有目标执行失败 / 被取消 / 超时没有结果时退出码 2;快照多 `executing`、目标状态多 `executing`。靠「finished = 都投出去了」的脚本要改。
- **边界**(2026-12-26 第三十一批):每个在跑的批次一个 goroutine,叫醒之外每 500 毫秒兜底看一眼;等待上限是写死的公式(2 × 任务超时 + 30 秒,超时为 0 按 60 秒算),不是配置项;迟到的结果不改写批次(上限之后才回来的成功,在批次里仍是「超时没有结果」);执行失败不自动重试;控制台只改了配色和汇总行,没在真浏览器里点过。
- **第五轮第三十二批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 -o json` 节)**:`-o json` 下 stdout 只有 JSON、给人看的文字走 stderr;69 个此前在 JSON 模式下只打文字(或什么都不打)的子命令补上 JSON(只换输出格式,不改副作用);`snapshot take -o json` 现在会落盘;`compare` 的服务数按服务逐个数;`exec` 结果按 Agent ID 排序、长输出按字符截断。真机:修前 `-o json version` 打「reins dev」、`-o json exec` 先两行横幅再是文档、两步的 `deploy run` 打 32 行;修后 34 条里 31 条恰好一份 JSON、`events` 一行一份、`task stream` 只有命令输出。
- **行为变更**(2026-12-26 第三十二批):JSON 模式下横幅 / 提示 / 进度 / 表格 / `help` 从 stdout 挪到 stderr(靠 `2>&1` 并流再解析的脚本要改;PowerShell 5.1 下 `$ErrorActionPreference = 'Stop'` 配 `2>&1` 会把 stderr 上的文字当成错误——按已知语义写的,没专门实测);69 个子命令在 JSON 模式下从文字 / 没有变成 JSON;`-o json snapshot take` 落盘;`-o json events` 等同 `--json`、`-o json task stream` 等同 `-q`;`-o json deploy run` 整条命令一份文档、`-o json file upload / download` 多一份传输结局;文本模式下 `compare` 的「N 个服务」从恒为 1 变成按服务逐个数、`exec` 结果排序、截断按字符。
- **边界**(2026-12-26 第三十二批):失败时不出 JSON 错误文档(stdout 为空,错误在 stderr,退出码照旧);stdout 是数据本身的命令不在约定里(`file download … -` / `task stream` / `logs tail` / `inventory --format csv` / `completion`);「跑脚本看输出」的命令给的是包起来的文本,不是结构化数据;真机只在 Windows 的 Agent 上跑过;普查用假 Relay 的应答,没逐个命令对着真实 Relay 核对字段。
- **留所有者**(2026-12-26 第三十二批看到,没动):`GET /api/agents` 按 map 遍历序返回这一条第三十三批已做;`power …` / `proc kill` 的二次确认在非交互下读不到 `yes`,按「已取消」收尾、退出码 0;`task run` 等结果期间任务被取消:轮询路径退出 0、SSE 路径退出 2;「非交互下确认被拒」「任务被取消」「下载没校验」要不要各分一个退出码。
- **既有的不稳定**(2026-12-26 第三十二批复跑时撞到,没动):`TestNetShRealExecution` 的「关着的端口」在 Git Bash 上连本机关着的端口要 3 秒上下才被拒,贴着脚本里 `timeout 3` 的上限——超了报「FILTERED」、用例红(红的那一遍机器上正有没停干净的 go test 在跑);单独重跑 3 遍全过,余量薄是它自己的问题;`TestFileUploadAgentRejectBubblesUp` 自己的上传进度条不带换行,把 go test 的结果行粘走(第三十一批起就有),门禁按「恰好这一条」核对。
- **第五轮第三十三批已做(2026-12-26,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-26 清单的顺序` 节)**:清单的输出顺序确定——Relay 的 `Snapshot` / `SnapshotForTenant` / `FindByTag` / `FindByTagForTenant` 按 Agent ID 升序,注册时给 capabilities 排序(Agent 不动),批次进度的 states 升序,智能调度同分取 ID 最小的那台;CLI 的 `agent list` 文本标签、`inventory --format csv` 的 tags 列、`history` 三段统计按名字排序,`diagnose` 的结果块按 Agent ID 排序,`workflow run` 的变量替换和 `deploy run` 同一个函数。真机:修前 `/api/agents` 60 遍里 3 遍是另一种顺序、`batch status` 60 遍里 6 遍行序反过来、`agent list` 文本 10 遍里 3 遍行序反过来(每台的标签四遍真机里各有 2 / 2 / 2 / 1 遍先后不同);修后每个序列都只有 1 种顺序且是升序。
- **行为变更**(2026-12-26 第三十三批):`GET /api/agents` 与跟着它的 `agent list` / `inventory` / `tag list` / `topology` 按 Agent ID 升序(此前是注册表 map 的遍历序),每台的 `capabilities` 按名字排序;`batch status` / `batch watch` 的 `states` 按 Agent ID 升序;`GET /api/scheduler/best` 同分时取 ID 最小的那台;`agent list` 文本里的标签、`inventory --format csv` 的 tags 列、`history` 三段统计按名字排序;`diagnose` / 一次性 `health-check` 的每台结果块按 Agent ID 排序;`workflow run` 的 `${var}` 改成单遍替换——变量值里再出现 `${…}` 不再展开(此前展得开展不开看 map 遍历序,同一条工作流时好时坏)。
- **边界**(2026-12-26 第三十三批):CLI 不重排 Agent 行——CLI 新、Relay 旧时 Agent 的先后与 capabilities 先后仍随 Relay(两边都升级才是确定的);CLI 这边没有静态守护,靠每处各自的用例 + `TestListOutputsRepeatable`(清单命令连跑 30 遍逐字节相同)拦回潮;`history` / `workflow run` 只有单元用例,没在真机上跑;`diagnose` 的真机对照看的是结果块的先后(CPU / 内存这些数本身每次都变);真机只在 Windows 上跑过。
- **第五轮第三十四批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 审计查询 / 导出的参数` 节)**:`GET /api/audit/query` 与 `GET /api/audit/export` 的参数契约收紧——`since` 共用 `parseAuditSince`(Go duration / `7d` 这样的天数 / 毫秒时间戳;`0` / `0s` = 不限;写错 400),查询的 `limit` 1 ~ 500、`offset` ≥ 0,导出的 `limit` 1 ~ 20000(默认 1000)、`format` cef / syslog / json 不分大小写、认 `event` / `agent_id`,截断时带 `X-Audit-Truncated: 1`;openapi 契约同步。真机:修前 `since=0s` 查询 `total=0`、导出 0 行;`since=7d` 导出只给 1 小时;`limit=501` 悄悄按 50、`offset=-1` 按 0;导出 `limit=-1` 只给 1 条、`event` / `agent_id` 被忽略、`format=CEF` 按 json;修后 21 组参数全部符合契约。
- **行为变更**(2026-12-27 第三十四批):`GET /api/audit/query` 的 `since=0s` / `0` = 不限时间(此前「此刻以后」);两个端点的 `since` / `limit` 与查询的 `offset`、导出的 `format` 写错 → 400(此前 200 悄悄用默认值);`GET /api/audit/export` 的 `since=7d` = 最近 7 天(此前悄悄 1 小时),`event` / `agent_id` 生效(此前被忽略),`format` 不分大小写,截断时多 `X-Audit-Truncated: 1`。
- **边界**(2026-12-27 第三十四批):控制台的「导出」走 `window.open`,看不到 `X-Audit-Truncated`,也不传 `limit`(窗口里超过 1000 条时拿到的仍是最早的 1000 条、没有提示);导出是文件顺序(旧的在前),没有 newest-first 的参数;reins-mcp(TS)没动;真机只在 Windows 上跑过,控制台没在真浏览器里点。
- **下一批候选**(2026-12-27 第三十四批看到,没动):控制台导出的截断提示(改成 fetch 下载并提示「被截断在 1000 条」)。
- **第五轮第三十五批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 审计查询的上限` 节)**:`GET /api/audit/query` 的上限 20000 条改成留**最新**的那些(从文件末尾往前扫、扫够再碰到一条匹配就停;两条扫描路径逐位等价),应答多 `truncated`(截断时 `total` 是下限、`offset ≥ 20000` 是空页),结果切片的预留容量收到上限;控制台「审计日志」页截断时给一行提示、分页条写「共 20000+ 条」。真机(修前 1c65f2e,20050 条):第一页修前 `t-19999 …`、修后 `t-20049 …`;控制台「全部」第一行修前 `seed_19999` 无提示、修后 `seed_20049` 有提示;基准对拍 20 万条的文件 allocs 相同、每次少分配 27.4 MB。
- **行为变更**(2026-12-27 第三十五批):`GET /api/audit/query` 匹配的记录超过 20000 条时可翻的是最新的 20000 条(此前是最早的 20000 条);应答多 `truncated`,截断时 `total` 是下限;控制台截断时多一行提示、分页条带「+」;`queryAuditFile` / `filterAuditEntries` 多返回一个 `truncated`(包内函数)。
- **边界**(2026-12-27 第三十五批):截断时 `total` 不是实数(确切总数要解析完整个文件,没做);查询仍把整个审计文件读进内存(改前就是这样);控制台的提示要控制台与 Relay 都升级才有;导出没动;真机截图在 1280 × 900 与 820 × 620 两种尺寸下看过(窄屏下提示行折成两行,仍在面板内、不压表;两边页面都没有横向溢出)。
- **第五轮第三十六批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 控制台的「SIEM 导出」` 节)**:导出应答带 `Content-Disposition`(`auditExportFileName`,json → .ndjson / cef → .cef / syslog → .log);控制台「SIEM 导出」改成 fetch → blob → `<a download>`(带 `limit=20000`、截断 / 成功 / 失败都在 `#audit-note` 里提示、不开新标签页)。真机(修前 ab1b017,20050 条):修前下到 1000 行、文件名 `export`、无提示;修后 20000 行、`audit-<时刻>.ndjson`、有截断提示;`since` 写错时修前弹新标签页、里面只有 JSON,修后页面红字带 Relay 给的原因。
- **行为变更**(2026-12-27 第三十六批):`GET /api/audit/export` 的 200 应答多 `Content-Disposition`(按地址最后一段起名的下载方现在拿到带时间戳的文件名);控制台「SIEM 导出」不再开新标签页,一次最多 20000 条(此前 1000)。
- **边界**(2026-12-27 第三十六批):导出截断时留下的是最早的 20000 条(文件顺序),控制台不自动接着导、只提示;新控制台对旧 Relay 没有文件名头、退回 `audit-<since>.ndjson`;导出文件先整个读进浏览器内存再落盘;失败原因取自 Relay 的 JSON 应答、不是 JSON 时只显示状态码;reins-mcp(TS)没动;真机截图在 1280 × 900 与 820 × 620 下看过(窄屏下截断提示折成三行 63 px,在面板内、不压表头;两边页面都没有横向溢出)。
- **第五轮第三十七批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 控制台「下载文件」` 节)**:控制台「从 Agent 下载」从上线起发的是 GET、路由只认 POST(Relay 回 405、Chromium 取消下载、页面写「下载已启动」)→ 隐藏表单 POST 到隐藏 iframe(原生流式落盘、文件名取 Content-Disposition;Relay 回 JSON 时把原因写在 `#xfer-progress`,被拒后不再翻成成功;顺利时只说「已交给浏览器」);新增 `TestTransferDownloadRejectsGET` 钉住 405 + `Allow: POST`。真机(修前 4a1a4a6;真 Relay + 真 Agent):修后文本文件逐字节相同、3 MB 随机文件 sha256 相同、路径被拒 / 凭证丢了都不落盘并显示原因;修前四次点击全是 canceled + 「下载已启动」、审计零条 `file_download`。
- **行为变更**(2026-12-27 第三十七批):没有 API 变化;控制台「下载」从 GET 改成 POST(同源 cookie 带凭证),不再写「下载已启动」这种没根据的话。
- **边界**(2026-12-27 第三十七批):页面只能说「已交给浏览器」——进度、保存位置、成没成,页面看不到(浏览器原生下载管理器的事);新控制台对旧 Relay 照样能用(Relay 侧没改);只在无头 Chromium 里量过,Firefox / Safari 没量;Agent 掉线的情形页面里造不出来(Relay 侧「不在线 → 404」有包内用例);上传按钮(XHR POST)这一批没在真机上过。
- **第五轮第三十八批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 上传被拒时的应答` 节)**:上传被拒时 Relay 不读请求体就应答(浏览器里大于 256 KB 的文件只看到「网络错误」)→ `handleTransferUpload` 外层包一层,应答 ≥ 400 且请求体没读完时替客户端读完再返回(字节 / 时间预算;鉴权 / 归属校验的拒绝小预算,按出处记)。真机(修前 4751aff;真 Relay + 真 Agent + 无头 Chromium;300 KB、目标目录不存在):修前页面只有「网络错误」(`net::ERR_CONNECTION_RESET`),修后「上传失败: agent 拒绝: 打开文件失败: …」;1 KB 与目录存在时两边相同。控制台「上传」按钮本身是好的(真机上文件逐字节相同)。
- **行为变更**(2026-12-27 第三十八批):没有 API 变化。被拒的上传在请求体大于 256 KB 时客户端也能拿到 4xx / 5xx 与原因;代价是 Relay 为每个被拒的上传多读最多 64 MB(没通过鉴权的 1 MB)、最多 30 秒(没通过鉴权的 5 秒)的请求体。
- **边界**(2026-12-27 第三十八批):预算用完就应答,此时请求体还没发完的客户端仍可能看到连接被关(比预算大的被拒上传——没量);`SetReadDeadline` 设不上时(非 TCP 连接的 ResponseWriter)只剩字节预算、不记日志;转发到一半失败(Agent 掉线)的 5xx 也走同一条替读,最多多读 64 MB;只在无头 Chromium 里量过。
- **第五轮第三十九批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 控制台六处` 节)**:控制台其余入口真机普查,量到六处并修掉——①「实时结果流」在「概览」页签、在「任务执行」里下发后当前页没有反馈 → 面板挪到「任务执行」的「下发任务」正下方(概览留一句指路);②Agent 掉线后左侧一直显示在线(`agent_offline` 帧的 `agent_id` 在顶层被丢、轮询的 `onlineIds` 只填不用)→ 两条路都补上;③终端按 Enter 不带换行 → Enter 与「发送」同一个函数(内容 + 换行);④终端输入被拦(403)没提示 → 终端里写一行红字;⑤file(读)内容乱码 → `decodeB64Text`(纯 ASCII / BOM / UTF-8 / 替换符时按 GBK 再解);⑥取消被拒没下文 → 弹出原因。真机(同一份脚本,修前 ba23acf):修前 39 项过、8 项红;修后 47 项全过、0 红。顺带把电源 / cron 撞 ID 两条既有用例的竞态修掉(投递是异步的,发完请求立刻数 Agent 收到几条,门禁里偶发红一条)——先等到达再数,断言不变。
- **行为变更**(2026-12-27 第三十九批):只有控制台页面,没有 API 变化——结果流换了页签(概览只剩运行指标和一句指路);掉线的 Agent 会从列表里消失、选中它的表单复位;终端里 Enter 执行命令;输入被拒 / 取消被拒有提示;file(读)的内容不再乱码。
- **边界**(2026-12-27 第三十九批):Agent 掉线后它没跑完的任务卡片仍显示「执行中」(卡片上没有 Agent 信息),点取消会得到「agent 不在线」;取消成功后的卡片是「✗ 失败 · 错误: 任务被取消」而历史里是「已取消」;失败任务的 stderr 头一行带着 Agent 包装器的尾巴(Windows PowerShell 5.1 的默认错误视图)没动;GBK 回退由「UTF-8 解出替换符」触发,别的本地编码会解成不相干的汉字;只在无头 Chromium 里量过。
- **第五轮第四十批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 定时任务与排队中的任务` 节)**:定时任务真机过一遍,量到并修掉——①排队中的任务取消不了(离线回 404、上线照跑)→ `CancelIfPending` 原子 CAS,不经 Agent 直接作废,在途任务照旧转发,两条路都记 `task_cancelled`;②删规则不清攒下的任务、到点执行把已删规则写回存储 → 删规则一并作废排队任务(应答带 `cancelled_pending`),到点执行建任务 / 写 last_run 前拿锁确认规则还在;③`cron add -disabled` 没有启用入口 → `POST /api/crons/{id}/enable|disable` + CLI `cron enable|disable`(启用走新建规则的同一道闸:归属 / 角色 / 命令策略);④`next_run` 从没算过 → `Scheduler.NextRun`,`cron list` 多 LAST RUN / NEXT RUN;⑤`@every` 不足 1 秒回 400;另:删不存在的规则回 404(修前 admin 回 200)。真机(同一份脚本,修前 d33f64c):修前 26 项过、29 项红;修后 55 项全过、0 红。三条既有用例改成先建规则再 `executeRule`(到点执行现在要求规则在库里),断言不变。顺带把可能 panic 的算术静态扫了一遍(整数除法 52 / 分配 95 / 切片 15 处),没有缺陷。
- **行为变更**(2026-12-27 第四十批):新端点两个(`POST /api/crons/{id}/enable`、`/disable`;`GET /api/tools` 与 `deploy/openapi.yaml` 同步);`DELETE /api/crons/{id}` admin 删不存在的规则从 200 变 404、应答多 `cancelled_pending`、这条规则攒下的排队任务一并作废;`POST /api/tasks/cancel` 排队中的任务不经 Agent 直接作废(应答形状不变);审计多 `task_cancelled` / `cron_enabled` / `cron_disabled`;`cron list` 多两列、`-o json` 多 `last_run` / `next_run`;`@every` 不足 1 秒 201 → 400;`last_run` 在 Agent 离线时到点也记;禁用的规则不再登记进 cron 引擎(对外表现不变)。
- **边界**(2026-12-27 第四十批):Agent 离线时规则照常每次到点攒一条任务、上线后全部补跑(at-least-once 的既有语义;普通任务也是这样)——★留给所有者:合并成一条 / 跳过错过的 / 加 TTL,这一批只给出出口(取消得了、删规则清得掉);admin 仍可给不存在的 Agent 建规则(写错 ID 的规则每次到点攒一条,删规则即可清掉);已投递出去、Agent 又掉线的任务取消仍回 404(reaper 退回 pending 之后可以取消);MCP 服务器(Go)的 cron 工具没有 enable / disable;Go SDK 的 `CronService` 还是 List / Add / Delete(没有 Enable / Disable,`Delete` 不返回撤回条数,`CronRule` 不接 `last_run` / `next_run`——下一批补);REST 建规则的 `timeout` 不限范围(MCP 工具限 1 ~ 86400);只在一台 Windows 机器上量过。
- **第五轮第四十一批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 任务与结果的大小上限` 节)**:任务与结果的大小上限。真机(修前 = 578b338):stdout 约 40 MiB 的命令——结果帧超读上限、Relay 断连、任务卡 acknowledged、reaper 每 5 分钟回退重投、Agent 用幂等缓存里的同一份结果再发又断,观察 28 分钟:reaper 回退 5 次(每约 5 分钟一次)、重投 4 次、连接断开 5 次,第 1575 秒(约 26 分钟)转 failed——命令只执行过 1 次;任务体超大的帧发给 Agent 同样断;各入口都没有大小闸;定时规则请求体读满 1 MiB 截断后 400。修:执行器采集封顶 8 MiB / 流(说明行 + `truncated` / `stdout_bytes` / `stderr_bytes`);Agent 发送前的闸(结果帧 24 MiB,按顺序让地方);Relay 各入口 16 MiB → 413(审计 `task_oversized`)、投递兜底转 failed(4 KiB 余量、不动终态)、到点回调不建任务;定时规则请求体 1 MiB → 413;两头读上限的断连各多一行说明。真机同一份脚本:修前 10 项过、23 项红;修后 33 项全过 0 红。
- **行为变更**(2026-12-27 第四十一批):任务体序列化后 > 16 MiB 在各入口回 413(此前 202 / 201,离线排队、上线挤断连接);定时规则请求体 > 1 MiB 回 413(此前 400);闸之前排进存储的超大任务投递时转 failed;stdout / stderr 超过 8 MiB 只留开头(末尾一行说明);`TaskResult` 多 `truncated` / `stdout_bytes` / `stderr_bytes`(没截的不带);审计多 `task_oversized`;`deploy/openapi.yaml` 同步。
- **边界**(2026-12-27 第四十一批):上限的数是常量(任务体 16 MiB、stdout / stderr 各 8 MiB、结果帧 24 MiB、定时规则请求体 1 MiB),没做成配置项——★留给所有者;结果丢失的任务最长重投 5 次(`MaxTaskAttempts`)才转 failed,这一批没动;旧版 Agent 连新版 Relay 照样会断(封顶与发送前的闸都在 Agent 里),旧版 Relay 连新版 Agent 也会断——两端都要升级;实时输出是旁路,不受 8 MiB 封顶影响、受它自己「链路慢了丢最旧的」规则约束;sh 路径的封顶只有单元测试(Linux 的 CI),没在 Linux 真机上跑;只在一台 Windows 机器上量过。
- **第五轮第四十二批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 Secret 与脚本库的输入校验` 节)**:Secret 与脚本库的输入校验;定时规则的 Go SDK / MCP 补齐。真机(修前 = 第四十一批合并之后的主线,真 Relay + 真 Agent + 真 `reins-mcp`):Secret 只给 `ttl` 不给 `one_time` 变成可重复读、显式 `one_time:false` 被改成一次性;`ttl` 负数 / 溢出照样 201;请求体不设上限;应答里说「任务 payload 中用 secret_ref 引用」,没有任何环节会替换它。脚本库的名字只拦路径穿越——`.`、空格、控制字符、`< > | ? * "` 回 500,Windows 设备名、冒号(NTFS 备用数据流)、结尾的点或空格照收;脚本大小没有上限。定时规则的启用 / 禁用在 REST 与 CLI 有了(第四十批),Go SDK 与 Go 版 MCP 只有 list / add / delete。修:Secret 的 `one_time` 改成指针(不给 = 一次性,与 ttl 无关)、`ttl` 负数 / 溢出 400、请求体 64 KiB → 413、应答与包注释改实;脚本库的名字校验加「哪个平台上都建得出来」这一道(400)、脚本 8 MiB → 413、列表跳过 `Info()` 拿不到信息的条目;Go SDK 的 `CronRule` 补六个字段、新增 `AddDisabled` / `Enable` / `Disable` / `DeleteWithResult`,`Add()` 的请求体单独定义;MCP 多 `reins_cron_enable` / `reins_cron_disable`(14 → 16),`reins_cron_delete` 的应答带作废的排队任务条数。真机同一份脚本:修前 50 项过、38 项红;修后 88 项全过 0 红。第四十批「边界」里的两条(MCP 的 cron 工具没有 enable / disable;Go SDK 的 `CronService` 还是 List / Add / Delete)自此补上。
- **行为变更**(2026-12-27 第四十二批):`POST /api/secrets` 只给 `ttl` 不给 `one_time` 的凭据是一次性的(此前可重复读)、显式 `one_time:false` 照办(此前被改成一次性)、`ttl` 为负或超过 9223372036 秒 400(此前 201)、请求体超过 64 KiB 413、应答的 `message` 改了(不再提 `secret_ref`);`/api/scripts` 的名字多一道校验(控制字符 / Windows 设备名 / `< > : " | ? *` / 结尾的点或空白 → 400,此前 500 或照收;读 / 删 / 运行同一道)、脚本超过 8 MiB 413(此前 201);Go SDK 的 `CronRule` 多六个字段、`Add()` 的请求体不再带 `"id":""`(Relay 把空的 id 当作没给)、新增 `AddDisabled` / `Enable` / `Disable` / `DeleteWithResult`;MCP 多 `reins_cron_enable` / `reins_cron_disable`(14 → 16)、`reins_cron_delete` 的应答从 `"ok"` 变成带 `deleted` 与 `cancelled_pending` 的对象;`deploy/openapi.yaml` 同步(`/api/secrets`、`/api/scripts` 的状态码此前写的是 200,实际是 201)。
- **边界**(2026-12-27 第四十二批):`secret_ref` 没有做自动替换——要不要做「按 ref 取值再注入任务」★留给所有者(做了就意味着凭据会进任务记录或 Agent 内存,得一起定);上限的数(Secret 请求体 64 KiB、脚本 8 MiB)是常量,没做成配置项;Secret 的个数没有配额(每个有 `secret.put` 权限的身份都能存,靠 TTL 与每 5 分钟一次的清扫回收);SDK / MCP 的新方法与工具要连第四十批之后的 Relay(旧版对启用 / 禁用端点回 405);Go SDK 的 `Add()` / `AddDisabled` 不能指定规则 ID(Relay 的 `POST /api/crons` 支持调用方给 `id`,要自定义 ID 目前只能直接调 REST);列表跳过 `Info()` 失败条目那一条只在 Unix 上走得到(用例用假条目,没在 Linux 真机上复现);设备名带扩展名在 Windows 11 上本来就能落盘(本机是 Windows 11),Server 2019 / 2022 上才落不了——本机量不到那一步,靠读运行时源码;只在一台 Windows 机器上量过。
- **第五轮第四十三批已做(2026-12-27,未随版发布;逐条账目在 CHANGELOG `[未发布] — 2026-12-27 Webhook 告警` 节)**:webhook 告警——按各家机器人的格式发、发不出去看得见、每个地址一条队列。真机(修前 = 第四十二批合并之后的主线,真 Relay + 真 Agent,接收端按三家公开文档写的必填字段验收):文档说支持 Slack / 钉钉 / 企业微信,实际只发通用 JSON、三家都拒收;发不出去只有 Debug 日志、没有计数,启动日志把写坏的地址也算进「已启用」;40 条告警同时来就是 40 个请求同时压出去;Agent 离线通知里 hostname 恒为空;任务失败通知只有一句 Error;Debug 日志把整个地址(带 token)写出来。修:地址可带 `slack=` / `dingtalk=` / `wecom=` / `json=` 前缀、不带按主机名认;启动时逐条校验、写坏的点名;HTTP ≥ 400 / 连不上 / errcode ≠ 0 记 `webhook_failed` + 每地址每分钟一条 WARN(带指纹不含地址),新增三个计数;每个地址一条队列(满了丢最旧),钉钉 / 企业微信同一地址间隔 ≥ 3 秒;离线通知带主机名;任务失败通知带 `exit_code` 与 `stderr_tail`(末尾 500 字节,不切坏字);错误信息与日志里不出现地址。真机同一份脚本:修前 6 项过、16 项红;修后 22 项全过 0 红。
- **行为变更**(2026-12-27 第四十三批):主机名是 `hooks.slack.com` / `oapi.dingtalk.com` / `qyapi.weixin.qq.com` 的地址(不带前缀)现在按那家的格式发(此前通用 JSON、被拒);钉钉 / 企业微信格式的地址每 3 秒至多一条(积压的晚到,不丢);`task_failed` 的 `data` 多 `exit_code` 与 `stderr_tail`,`agent_offline` 的 `hostname` 有值;`-webhooks` 里写坏的地址启动时忽略并 WARN(此前照样留在列表里);Debug 日志不再输出 webhook 地址。
- **边界**(2026-12-27 第四十三批):webhook 没有签名(接收端没法验证请求来自这台 Relay)、没有重试(没发成功的不补发)、没有「恢复上线」事件——要不要加 ★留给所有者;队列容量 1024、3 秒间隔、10 秒超时是常量;真机扫描的接收端是按三家公开文档写的本地验收器,没连过那三家(状态码 / 错误码是拟的,「每分钟 20 条」是文档的数);`power_executed` / `agent_revoked` 只有包内用例(真机上不做电源操作、没开内置 CA);告警里现在带 stderr 的末尾(最多 500 字节,任务输出里的敏感信息会进聊天工具);只在一台 Windows 机器上量过。
- **边界**(2026-12-26 第三十批):中断 / 超时 / 投递失败三条路只在包内用例里验过(带一个已取消的 ctx、假 Relay 的快照)——真机没发 Ctrl+C,投递失败没法确定性地造出来(要 Agent 在选出目标之后、下发之前掉线);`task result --watch` 的等待上限写死 1 小时(到了按超时退出 3);任务被取消仍退出 0(和 `task run` 一致)。
- **目标机上多了 `<目标>.part.hashck`**(2026-12-25 第十九批的行为变更):带摘要的上传进行中才有,跟 .part 一起删;Agent 被杀在窄窗口里会留下孤儿,下一次同路径上传从头收时清掉。要不要跨重启也清这类小文件,和 .part 自己的那条一起留所有者。
- **下一批的候选**:远端合并被杀之后留下的 `<目标>.merging` 不在 Agent 的清扫范围里(清扫只认 `.part`;下一轮合并会截掉重写,用户放弃之后要手动清);下载侧查不到远端哈希时续传凭据只按路径 + 大小对(给查大小加输出修改时间能再挡一层);两个 CLI 进程同时往同一个本地文件下载没有互斥;中继路径上「Agent 不在线」与「文件不存在」同为 404(CLI 都记 4,靠提示文字区分);孤儿分片扫描只扫 workspace 顶层(扩到子目录等于扩大自动删除的范围,留所有者定)。
- **没量的**:`config set` 在非 CJK 代码页机器上的 ANSI 配置(本机代码页 936 实测后外推);控制台在非 Chromium 内核的表现。

**已完成(2026-11-24,租户隔离加固——外部只读审查 `d739e85` 的结论「共享 Relay 的租户隔离没有贯穿实际接口」;信任模型权威表述见 SECURITY.md)**:
- ✅ **凭据绑定身份(P0)**:`authorize` 原只比 secret、tenant/role 取请求方**自称**的前缀(旧代码上裸 secret 调 `secret.put` = 201)。现 `authenticate` 维护「凭据→固定身份」索引(`rbac.go`),身份一律取服务端配置条目;`identityFromAuth`(无头默认 admin → cookie 路径恒 admin)已删除,Bearer 与 cookie 同一道闸(`credentialFromRequest` 补 URL 解码)。**多凭据语法无歧义**:不含逗号 = 单凭据(旧格式纯 secret 行为不变);含逗号 = 列表,**每条必须写全** `[:tenant:]role:secret`(全局 admin 写 `:admin:secret`)——列表里出现裸条目/角色非法/secret 复用/租户 ID 非法 → `NewRelay` Fatal。
- ✅ **Agent 归属由服务端维护**:`wsConn.tenant` 取自注册连接的凭据 → `Registry.Register` 写入 `agentEntry.tenant`;首次以租户凭据注册即持久绑定(`taskstore` 的 `agent_tenants` bucket,insert-if-absent,bbolt 与内存**双实现**——首版漏了内存版的租户过滤)。`admitAgentRegistration`(`tenant_binding.go`):其它租户 / 部署 Token / 仅证书连接**不得顶替**已绑定的 ID(否则顶替者可接走缓存任务),全局 admin 凭据不受约束;无租户连接不给未绑定 ID 建绑定(单 admin 部署零行为变化)。自报 `Tags["tenant"]` 只是展示数据。离线归属回落持久绑定(`agentBoundTenant`),未知 Agent 对租户 fail-closed;注册令牌签发用 `mayClaimAgent`(未绑定或本租户)——注册令牌的目标恰恰是尚未接入的新 Agent,用 requireAgentAccess 会把租户接入自己的新机器一并挡掉。
- ✅ **对象级授权全覆盖**:`requireAgentAccess` / `FindByTagForTenant` / `SnapshotForTenant` 贯穿 Agent 清单、任务(下发/详情/列表/取消/流式)、同步与异步批量、DAG、shell、传输(含直连票据)、隧道、自更新、脚本库、cron、调度、电源、签发注册令牌、吊销证书;任务/规则/审计记录带 `Tenant`;审计查询与导出、SSE 事件流、Secret、脚本库命名空间(`data/scripts/<tenant>/`)按归属过滤。**投递中央闸**在 `dispatchTask`(全仓唯一构造任务信封处,11 条投递路径汇于一点):租户任务只经同租户连接投递,且在 CAS 之前(被拒不改状态)。
- ✅ **角色落地**:viewer 默认拒绝(`enforceRolePolicy` 挂在整个 `/api/` 下:只读白名单 + 仅 `monitor` 类型任务;`sysinfo/service/proc` 是 powershell 包装,Relay 分不清,故不可用);`/api/updates/upload|apply` 归入 `update.push`(此前绕过了 POST /api/tasks 的同一道检查)。⚠ `registerHTTP` 现为**内外两层 mux**:`/api/` 经角色门;`/healthz`、`/metrics`、`/dl/`、`/install.ps1`、pprof **必须注册在外层**(重构时曾把 `/install.ps1` 留在内层 → 404,还吃掉了两条路由;以新旧路由集合机械对账 54=54 才定稿)。
- ✅ **部署 Token 收窄**:它烘焙在**未鉴权**的 `/install.ps1` 里 = 视同公开;只能 `GET /api/agents?agent_id=X` 单机探活(只回 `agent_id`),无参数 403,其余端点 401。`relay/web/install.ps1` 已适配。
- ✅ **顺带修掉的既有缺陷(均非本次引入)**:①启动日志 `slog.Info(..., "config", cfg)` 把 Config **结构体**交给 JSON handler → Token/InstallToken/MetricsToken 明文落日志(现 `Config.LogValue` 类型级脱敏);②`/api/bootstrap` 回显整个 `cfg.Token`(多凭据下 = 任何低权限凭据可换走 admin secret;现只回显调用者自身的规范凭据);③给离线 Agent 提交任务回 202「已缓存待投递」却**从未落盘**(现真正落盘 + 审计;无持久化时 503;**无过期时间**);④审计 hash chain 每次重启自断(`OpenAuditLog` 以追加模式打开却不回放末条哈希;现 `seedPrevHash` 续链,已断的旧链不掩盖);⑤`/metrics` 凭据比较改常量时间,多凭据下接受任一无租户条目。
- **行为变更**:含逗号的旧式单 token 不再合法;单凭据 `tenant:role:secret` 部署下省略前缀**不再得 admin**;viewer 不再能写;operator 不再能调 `/api/updates/*`。下面 2026-08-18 那条「`tenant:role:secret` 须先创建组织」**作废**——组织现由凭据在启动时自动供给(此前生产没有任何建组织的途径,租户凭据永远 401,实际没人用得了)。
- 测试 +25 函数(585 → 610):验收 `relay/tenant_isolation_test.go`(真实 WS Agent + bbolt + HTTP,双租户 × admin/operator/viewer 共 15 个场景;**只用加固前后都存在的 API——在旧代码 `1e1d265` 上原样运行 7/7 失败,加固后全绿**)+ 单元 `relay/tenant_units_test.go`、`internal/taskstore/tenant_store_test.go`(两存储实现对拍、注册准入三种存储形态、中央闸、旧格式审计链兼容与跨重启续链)。真实回路:verify 技能 6/6(单凭据旧格式零回归:401 错误体逐字段保留)+ 真实二进制多凭据实例 37/37。`-race` 零数据竞争;golangci-lint v2.12.2 对 relay/taskstore 0 issues。
- **留给 owner 的决策**:离线排队任务是否加 TTL;mTLS 证书是否携带租户(现 mTLS Agent 的租户只能来自随连接出示的凭据);**一个 Relay = 一个信任域**,客户级硬隔离请分别部署 Relay(SECURITY.md「Trust model」)。
- ✅ **合并前深度审查后的第二轮加固(2026-11-29)**:独立审查 + 探针实测 + 变异实验(95 处守卫逐个失效,35 处无测试变红)查出 5 条严重、十余条重要问题,**全部先实测复现再修**;回归 `relay/tenant_hardening2_test.go`(29 个测试,在修复前的 `de7e348` 上 19 个失败、修复后全绿):
  - ① **未注册 WS 连接的帧一律丢弃**:此前握手后不发 register 就能向**全租户**事件流注入终端输出、给任意 task_id 回结果改状态——只读 viewer 乃至公开的部署 Token 都能做。回流帧(task_result/ack/nack/progress)须属于本连接注册的 Agent(此前任何 Agent 连接可给别家任务回伪造结果、覆盖已完成任务的输出);心跳绑定本连接(此前按自报 agent_id 更新注册表);SSE 对租户不投空 AgentID 事件。
  - ② **归属绑定成为权威且全覆盖**:多租户部署下任何身份首次注册都落绑定——租户凭据→租户,admin 域按凭据类别(`@admin` / `@mtls` / 部署 Token 空串,**互不通用**)。此前 admin 域永不绑定 = 任何租户凭据(含 viewer)可认领顶替、接走 admin 下发的任务,部署 Token 装的真机被认领后永久拒之门外;公开部署 Token 也能顶替 admin 凭据接入的 Agent。`adminCred` 只认全局 admin(此前「无租户即 admin」,全局 viewer 可顶掉租户已绑定的 Agent);viewer 不能接入 `/agent`;admin 不得顶掉**在线**的非 admin 连接;注册表条目租户以绑定为准(admin 注册离线的租户 Agent 不再把租户锁在外面)。新增 `GET /api/agents/bindings` / `POST /api/agents/unbind`(仅全局 admin——此前绑定只增不删,绑错只能停机手改 bbolt)。
  - ③ **数据面连接(`/agent?data=N`)须与主连接同凭据类别、同租户**:此前只看主连接在线,任何凭据都能挂进别家 Agent 的传输池——实测受害者的上传 300031 字节 100% 写到攻击者连接,真 Agent 收到 0 帧。
  - ④ **更新包 `version` 白名单**(上传与下载,`[A-Za-z0-9._-]`;此前 `?version=..\..\x` 把 .exe 写到仓库目录之外,含公开下发的 `/dl/`)+ 上传仅全局 admin(仓库是全 Relay 共享的,租户级 admin 403)。
  - ⑤ **凭据启动校验补洞**:空 secret 条目 Fatal(此前 `:admin:` 通过校验,出示 `x:y:` 即匹配为全局 admin——空串与空串常量时间比较相等);无租户的 `:operator:`/`:viewer:` 拒绝(对象过滤只按租户,无租户的任何角色都跨租户生效:读全部审计、读全部 secret、任意 Agent 开 shell);列表里 secret 含冒号拒绝(裸出示永远匹配不上);报错不回显条目原文(迁移写法「旧secret,新条目」曾把旧 admin secret 写进启动日志);`cfg.Validate()` 接入启动路径(`-mtls` 缺证书不再退回明文 + `/agent` 不验凭据);横幅与 `Config.String()` 不再回显 token 前缀;短 secret 只告警。
  - ⑥ **以 task_id 为键的写操作以存储记录为准**:取消跨租户 404、`agent_id` 须与记录相符(此前填自己的 agent + 他人的 task_id 即可取消);同 task_id 再提交 409(此前 `SaveTask` 无条件覆盖,可读走对方任务的结果);stream 的事件匹配加上报 Agent。
  - ⑦ **高危类型(power/update)的 admin 门槛覆盖全部入口**(同步/异步批量、DAG 节点、cron、stream——此前只有 POST /api/tasks 检查,operator 经旁路即可自更新/电源);脚本库运行过命令策略。
  - ⑧ 其它:secret DELETE 带归属约束 + 审计(此前租户级 admin 可删任何租户的);异步批量任务落盘带 Tenant/Submitted(此前落 admin 域:租户查不到自己的任务、不在中央闸内);审计归属补齐(文件上传/下载、直连票据、更新包上传、全部策略拦截事件;task_result 带任务租户);agent ID 字符校验 + CEF/Syslog 全字段转义(此前注册含 `|`/换行的 ID 可往全局导出塞伪造记录);隧道开启/关闭审计;`install.ps1` 零参数 + 部署 Token 时从 Agent 的 config.json 读 ID 再单机探活,读不到给「部署完成、未能自动确认」而不是排查步骤(CHANGELOG 此前写「已适配」只对 `-AgentId` 分支成立)。
  - **行为变更**:viewer 不能接入 `/agent`;跨租户取消任务 404(原 403);同 task_id 重复提交 409;租户级 admin 不能上传更新包 / 解绑;含空格或含两个冒号的旧式单 token 启动即 Fatal;`power.restart`(无端点使用的禁用项)删除。测试 610 → 639(函数口径;运行口径 634 PASS + 1 SKIP)。
  - **仍未覆盖(SECURITY.md「Known limits」如实列出)**:升级后尚未重连的存量 admin 域 Agent 在首次重连前仍未绑定;审计链对「截尾后重启 / 整体替换」无能为力(无外部锚点);没有运行期禁用组织的接口。

**已完成(v4.4.0, 2026-09-03, sess_610cef8e loan-kiosk 部署会话复盘)**:
- ✅ **项目规则门禁(.reins/rules.md)全链路**:被部署项目在项目根放 `.reins/rules.md` 写定制运维规则(勿营业时段杀壳/部署排除表/重启走哪个 cmdlet 等),AI/自动化操作前必须先加载——把"部署会话里人肉反复交代的注意事项"变成机器可执行的约束。四层实现:① `proto.TaskRequest.RulesAck` 字段(relay 结构体 re-marshal 全链路透传,含持久化重投);② `executors/rulesgate.go`——发现(allowed_roots+workspace 深度 2,跳系统目录,30s TTL 缓存)+指纹(SHA256 前 16 hex,单文件=自身/多文件=组合;门禁接受组合或任一单项目指纹——AI 读了本项目规则即可操作,不被同机其他项目卡死)+`Dispatcher.Dispatch` 校验(与命令策略同为 Agent 侧最后防线;拒绝信息**不回显指纹**防跳过阅读直接重放);③ file 任务新 op=`rules`(rules read 后端,指定 -p 目录或自动发现,FilePolicy 越界拒绝);④ CLI `rules read`(读全文+缓存 ack 到用户缓存目录)+ `task run/stream/exec/deploy` 自动携带(本地 CWD 有 `.reins/rules.md` 时规则全文打 stderr 进 AI 上下文+本地指纹为 ack;显式 `--rules-ack` 优先;`--no-rules` 跳过)。豁免 file/screenshot/monitor(读规则必经+只读观测,防鸡生蛋)。Agent config `rules_gate: true` 开启,默认关(向后兼容)。
- ✅ **真二进制三组件端到端实证**(relay+agent 前台真跑,Windows):①未读规则执行被拒(错误指引 rules read)→②rules read 打印全文+缓存 ack→③重试自动携带通过→④改规则文件→旧 ack 被拒(TTL 30s 后)→⑤重读新 ack 通过→⑥CLI 在项目目录内操作时本地规则自动打印到 stderr+本地 ack 通过。冒烟现场逮住并修复**多根交叉发现重复 bug**(allowed_roots 的 projects 根与自动追加的 exeDir 以深度 2 覆盖同一 .reins,发现结果只对根去重没对文件去重——文件级去重后 ack 组合才稳定)。
- ✅ **file 任务 AllowedRoots 装配断线修复**:config 注释承诺 allowed_roots "file 任务+大文件传输共用",实际只接线了传输引擎(transfers sharedPolicy),RegisterAll 构造的 FileExecutor AllowedRoots 恒空=所有 file 任务 fail-closed 拒绝。现 `Options.AllowedRoots` 注入+`resolveAllowedRoots` 纯函数三态(显式>整盘兜底>nil),file 任务/流式传输/规则发现三个消费方同源。
- ✅ **部署会话痛点四连修**:①cmdpolicy hints 补齐——`schtasks /create` 指引 Register-ScheduledTask(-LogonType Interactive 落桌面会话)、`Stop-Computer`/`Restart-Computer -Force` 指引 `reins power shutdown/restart`(平台原生通道+标签白名单+审计),全部是会话里被拦后手工摸索出的正解;②`-s` 路径防呆——参数是路径形态(盘符/根/点斜杠前缀+单行)但 os.Stat 失败时硬错误,不再把整条路径字符串当脚本文本发远端吃 ParserError(Temp 被清理场景);③deploy PlayStep `timeout` 字段(exec 默认 60s/script 120s 可覆盖——npm install 常超 60s 被中途杀树);④`deploy init <name> [--template basic|zip-node]` 模板生成——zip-node 固化会话验证 5 轮的部署模式(robocopy 退出码 0-7 归一化/npmmirror/排除表/Restart-ScheduledTask/健康检查 retry),`reorderInitArgs` 处理 Go flag 在位置参数后停止解析的坑(`deploy init myapp --force` 的 --force 会被静默吞)。
- 测试 +18(rulesgate 7/CLI rules 9/hints 1/roots 1,含规则变更失效闭环与 httptest E2E),全量 `go test ./...` 12 包全绿,linux/darwin 跨平台编译门禁通过。

1. **水平扩展验证**:Agent 故障切换 E2E ✅(2026-08-19)——TestAgentFailoverBetweenRelays(双 fakeRelay:主注册→宕机→1s 退避切备用→稳定无抖动)+ TestBuildRelayCandidates(W1 候选去重/主优先);顺带修 Heartbeat 零值 NewTicker panic 兜底。Redis 联邦(Store/EventBus)的草稿已在 v4.2 删除,没有实现(2026-12-24 核对:go.mod 里从来没有 Redis 客户端)。

**已完成(rounds 9-10,工作区深度推进)**:
- ✅ **脚本库路径穿越修复**:`GET/DELETE/POST /api/scripts/{name}` 原 `filepath.Join` 清理 `..` 后逃逸脚本目录,可读删目录外任意文件。现已 handler + 库方法(Save/Read/Delete)双层 `validateScriptName` 校验(字符黑名单 + 解析后路径必须位于脚本目录内)。
- ✅ **空闲 Agent 掉线循环修复(S7)**:Relay 收到心跳后回 `heartbeat_ack` 帧,防空闲 Agent(无任务下发)被 watchdog(2×Heartbeat 无收包)周期误杀重连(隧道/任务随机拒绝)。
- ✅ **Prometheus 指标前缀统一**:`gormm_agents_online`(两 m)→`reins_agents_online`(三 m),与其他 `reins_*` 命名空间一致(防 PromQL 匹配遗漏)。
- ✅ **审计写盘错误加固**:`writeEntry` 原丢弃 `file.Write` 返回值,磁盘满/权限拒绝时审计记录静默丢失;现显式记日志(含 event 名),并补 `VerifyChain` 空文件/缺失/空行回归测试。

**已完成(2026-08-17,使用会话实证查漏补缺)**:
基于 7 个真实使用会话(passport-service 发布/voice-assistant 部署/local-demo-platform 更新/local-ai demo/realtime-digital-human 验证/tmp 服务/控制台运维,2026-08-05~08-17)的痛点证据,修复 4 个高频实战缺陷:
- ✅ **CLI 默认幂等键掺单调纳秒戳**(4 会话实证):原纯内容 hash 使"重跑同一条命令"命中 Agent 端幂等缓存(2h TTL)回放旧结果,运维被迫手工 `--idem "key-$(date +%s)"` 绕过。现 `defaultIdemKey`=内容 hash 指纹+严格递增纳秒戳(Windows time.Now 同毫秒同值以 CAS 循环兜底);同进程内 apiPostRetry 复用同一 key,网络重试安全语义不变。
- ✅ **Windows Job Object 杀进程树**(3 会话实证,passport-service 僵尸 uvicorn 占 8090 事故根因):超时原只杀直接子进程 powershell.exe,孙进程存活为僵尸占端口、健康检查打旧进程假通过。现 powershell/script 执行器经 `runManaged` 纳入 Job Object(KILL_ON_JOB_CLOSE + ctx 取消主动 TerminateJobObject),Linux 侧对负 pgid 发 SIGKILL;实测(Windows)ping 孙进程随超时整树终止。
- ✅ **`-t <数字>` 误用提示**:`-t 30` 原报"未知任务类型"无引导,现提示"-t 是任务类型,设置超时请用 -timeout <秒>"。
- ✅ **script 执行器补 `-NonInteractive` + usage 发现性强化**(5 会话全部手工绕路"写 ps1→BOM 规范化→upload→-File"):`-s <本地文件>` 本就自动 BOM+UTF-8 头+远端临时文件执行,但无人知晓;usage/flag 描述现明确"复杂命令请写本地 .ps1 后用 -s 执行,规避内联转义与编码问题"。
- ✅ **`-o json` 补齐 task run 终态与 task list**(2026-08-06 会话"-o json 无效"实证):jsonMode 自 v4.1.0 存在且覆盖 task result/agent list/net/ops/diagnose 等 7 处,但最高频的 `task run` 终态仍输出人类可读文本块、`task list` 仅表格。现 task run 终态/`--no-wait`/离线缓存三路径输出 `{task_id,status,result}` 纯 JSON(等待前缀与轮询点静默,stdout 无污染),task list 输出 `{tasks,count,enabled}`;httptest mock Relay 端到端断言 stdout 可直接 `json.Unmarshal`。
- ✅ **输出流纪律 + 版本一致性**(2026-08-18):`file download` 写文件路径的 `✅ 下载完成` 从 stderr 挪到 stdout(管道模式保留 stderr——stdout 是下载数据流),修复成功提示被 PS 5.1 `$ErrorActionPreference='Stop'` 误判为错误(passport-service 发布会话实证);printUsage 标头硬编码 `v3.9` 改为动态 `version` 变量(ldflags 注入,与 `version` 子命令一致);`checkRoots` 空白名单拒绝错误补配置指引(指向 agent `allowed_roots`/`allow_all_roots`,2026-08-17 会话"未配置允许根目录"无从下手实证)。
- ✅ **多租户持久化 + 鉴权接入**(2026-08-18,原 P0-1):`TenantManager` 注入 `*taskstore.Store`(与任务/cron 共用 tasks.db 的 `tenants` bucket),组织创建/启停/删除写盘、启动恢复,重启不丢组织与配额;`authorize` 链挂 `OrgEnabled` 校验——组织禁用/删除后该租户 token 立即失效(fail-closed)。**行为变更**:`tenant:role:secret` 语法的 token 现在要求组织已创建且启用(不存在=拒绝);纯 secret 部署(空 tenant)不受影响,现网向后兼容。`RolePolicy` 仍为内存态(角色策略为启动期配置,无运行时变更路径,暂无持久化需求)。
- ✅ **命令策略白名单**(2026-08-18,原 P1-6):`cmdpolicy.Policy` 增 `SetAllowlist`(正则,自动 `(?i)`)——非空时 allow-only **交集语义**(须命中白名单且不碰黑名单;白名单写宽如 `^Get-` 也有 NTUSER.DAT/凭据导出等黑名单兜底)。配置入口:Relay `-policy-allow` flag / `REINS_POLICY_ALLOW` env(逗号分隔),Agent config `policy_allow` 数组(Dispatcher.SetAllowlist,Agent 强制底线即使 Relay 被绕过也生效);非法正则启动 fail-fast。EncodedCommand 拦截错误附 script 任务(`-s` 本地脚本文件)指引——使用会话实证用户手动 `-EncodedCommand` 规避转义被拦后无从知晓正解。默认不配置 = 纯黑名单,行为不变。
- ✅ **批量分发端点化**(2026-08-18,原 P0-1):round 8 的 BatchDispatcher 引擎(一对多/聚合/指数退避重试/实时进度)此前仅测试在用,现暴露为异步 REST:`POST /api/batch`(202 返回 batch_id,鉴权+命令策略校验+tag 匹配与 tasks/batch 同款)/`GET /api/batch/{id}`(进度快照:总/成/败/待/百分比/ETA/各目标状态)/`GET /api/batch/{id}/progress`(SSE 每秒推送,终态发 done 事件含成功率)。引擎拆出可注入 progress 的 `dispatchWithRetryTracked` 主体——goroutine 启动前查询端点即持有跟踪器;批次注册表 `sync.Map` + 完成后 1h TTL 懒清理。CLI 新增 `batch start/status/watch`(-o json 兼容)。同步版 `POST /api/tasks/batch` 保留(轻量场景)。
- ✅ **update 能力注册 + online_since 补齐**(2026-08-18 部署实战暴露):①`updateExecutor` 类型存在但注册代码在灾难重建时丢失——Agent caps 恒不含 update,Relay 能力校验拒收 `task run -t update`,自更新通道被自己的校验锁死(鸡生蛋)。现 slave(含未配置 role)注册,master 不注册(主永不更新);②`/api/agents` 漏填 `online_since`(Registry 私有 `registeredAt` 未输出,CLI "在线自"恒显"—"),补 `Registry.OnlineSince`。
- ✅ **一行部署无脑化(2026-08-25)**:`/install.ps1` 从静态文件改为动态模板——Relay 服务脚本时把 ExternalURL(或请求 Host/X-Forwarded-Proto 推导)烘焙进默认值,目标机器 `iex (irm ...)` 零参数全自动(免交互/非管理员自动 UAC 提权重跑/401 自动探测 Token 补问/装完轮询 /api/agents 确认上线);bootstrap 一行命令与 Web 控制台安装引导同步简化;另增 `-install-token` 部署专用 Token——服务时烘焙进脚本使 Token 也零传递,权限收窄为 Agent 注册 + GET /api/agents(其余 REST 401),主 Token 绝不烘焙。编码契约(PS 5.1 双坑实测):响应保留 UTF-8 BOM(无 BOM 文件被 PS 5.1 按 ANSI 误读,UTF-8 中文多字节会吃掉引号致解析崩溃),一行命令统一双保险去 BOM——先 `-replace '^FEFF'` 再 `-replace '^00EF00BB00BF'`(案例:nginx 静态服务 .ps1 无 charset 时 PS 5.1 irm 按 Latin-1 解码,BOM 变 ï»¿ 糊在第 1 行注释前→幻影命令→param() 不再是首语句报"赋值表达式无效";实测线上 203.0.113.99 即此故障,`/rmm/install.ps1` 被 nginx 直接静态服务(Content-Type: application/x-powershell 无 charset)且为旧版副本,须反代到 Relay 或加 charset utf-8)

### P1 — 能力补全
4. **Linux Agent**:补齐 Linux 执行器(systemd 服务/包管理/journalctl),打通跨平台。
5. ~~任务 at-least-once~~:✅ 大部分达成——任务结果(rQueue peek+commit 逐条/重连补发)+ 传输 Complete 终态帧(sendCompleteReliably 先入队再 flush,断线丢失会让 Console 挂 30 分钟超时的场景消除);progress/ready 中间帧与终端输出维持 best-effort(丢失无碍/录屏兜底)。

### P2 — 可观测/体验
7. ~~OpenAPI 同步~~:✅ 已完成——39 路径全量覆盖(46 method 级端点,含 shell/tunnel/secrets/scripts/audit/enroll/events/scheduler/bootstrap/tools);typed client 生成可选做。
8. **Web 控制台深化**:批量分发进度可视化 ✅(2026-08-19)——控制台新增批量面板(按 tag 提交异步批次,进度条+成功/失败/待投计数+ETA+各目标状态网格+终态成功率,轮询 1s,复用 /api/batch×3 端点);租户/组织管理 UI、审计回放仍待做。
9. ~~race 检测 CI~~:✅ 已完成——`ci.yml` 的 Test step 即 `go test -cover -race`(3563a3c 落地,本机与 CI 双验证零警告)。
10. ~~Agent Prometheus 指标端点~~:✅ 已完成——`127.0.0.1:7781/metrics`(仅本机回环,metrics_addr 可改/off 禁用),xfer 五计数器+sessions_active gauge+reconnects_total+uptime+build_info,reins_ 三 m 命名空间统一。
11. ~~文件传输 per-chunk SHA256 强制~~:✅ 已完成(2026-09-13,上传侧收口)——**实现点修正:零协议改动**。原预估"需协议改动(滚动升级兼容性风险)",实测 `sha256` query → `file_xfer_init.SHA256` → Agent `expectedSHA256` 收完即比对 的通道自 J2 stream-through 起就存在,只是 CLI 上传路径没接线(分片 `uploadSingleChunk` 与非分片 `fileUpload` 都只在事后比对响应回传 hash——彼时损坏文件已被 Agent rename 成正式文件留在目标位置)。现:①分片上传每片发送前 `computeSectionSHA256`(SectionReader 流式,~64KB 内存,代价是该片多读一遍磁盘)随 query 下发,损坏当场失败重传——修复真实痛点:断点续传 `checkCompletedChunks` 只查大小,损坏片(大小恰好匹配)被永久跳过 → 整文件重试 2 次全败只能人工清远端分片;②非分片路径预计算整文件 hash 进 query(管道模式 `-` stdin 单遍流无法预计算,维持事后比对兜底);③agent 侧 mismatch 路径删 `.part`(既有行为,本次补直接测试)。下载侧未动(HTTP 响应为纯 octet-stream,Agent 算的分片 hash 无回传通道,改响应协议风险大——合并后整文件校验继续兜底)。磁盘位腐烂(传输后落盘损坏)仍靠整文件校验兜底,诚实边界。
12. ~~Relay 速率限制~~:✅ 已完成(实现点修正为 Agent 发送侧,更贴近痛点)——`transfer_rate_limit_mb` config(MB/s,0=不限)→ TransferEngine 发送前令牌桶节流(手写零依赖,突发额度 1s 满速,ctx 取消即返);防并发下载吃满 Agent 上行挤死心跳 WS。

---

## 已知坑位(踩坑实录)

- **Windows 下 Git Bash 直跑 reins.exe 偶发 0xC0000142 崩溃(2026-08-31,sess_610cef8e)**:症状为进程零输出直接退出,退出码 3221225794(=0xC0000142 STATUS_DLL_INIT_FAILED),`agent list`/`task run` 全崩,sleep 8 重试无效,次日自愈。**非代码缺陷**——该 exe 静态导入仅 kernel32.dll,崩溃发生在 loader 阶段(Go runtime 尚未启动),同一二进制(8/19 构建)前后均正常;定位为系统环境瞬态故障(desktop heap/会话资源耗尽或 AV 注入 DLL 初始化失败一类,当日机器同时出现文件被其他进程锁定、`rm: Device or resource busy` 等高负载征兆)。**规避**:`powershell -NoProfile -Command "& 'D:\...\reins.exe' <args>"` 包装调用(换了一条进程创建路径,当日实证恢复;注意时间自愈与包装效果的混杂,下次复现时先做三方对照再下结论)。**复现时的三步定位法**:① 同一 bash 里试 `cmd //c reins.exe version` 和 powershell 包装——隔离"Git Bash 创建进程特有"vs"系统级";② 试 `cmd //c ver`/`ping -n 1 127.0.0.1`——若同样 0xC0000142 则是系统级(desktop heap/AV),与 reins 无关;③ 查事件查看器 Application 日志 0xC0000142 记录与 Defender 操作日志。**连带坑**:`-s` 参数语义是"本地文件路径,os.Stat 失败则原样当脚本内容发远端"(`cmd/reins/main.go` uniqueNano 附近),PowerShell 里路径须用反斜杠;Temp 日期切换会清脚本,用前先 `ls` 确认存在。
- **退出码 1 ≠ CLI 崩溃**:输出含「任务结果 成功: false / 退出码: 1 / 耗时」+ `reins: 任务执行失败` → 是远端脚本失败(常见为内嵌 JS 双引号/`$` 未转义的 ParserError,stderr 可能 GBK 乱码"锟斤拷"),reins 进程本身正常;无结果块且本地零输出退出才是 CLI 自身问题。远端脚本含引号/`$` 用 here-string `@'...'@` 或 base64;中文关键词用 `[char]0x8D37` 构造防编码损坏。

- **Windows Defender 拦"未签名新文件 rename 顶替运行中服务 exe"**(2026-09-17,4060 生产更新实证):`os.Rename(新文件 → 服务exe名)` 确定性 Access denied(4 次复现,与账户/ACL 无关——LocalSystem+全控+写测试通过),但同操作回滚(rename 原文件归位)与改名到其它名字、CopyItem 到同目录全部畅通。**绕法(生产验证过的 copy 舞步)**:脚本任务里 `Copy-Item exe→.bak` → `Rename exe→.exe.old-running` → `Copy-Item 新→exe` → 写 `.update-pending` 标记 → `Register-ScheduledTask+Start-ScheduledTask` 延迟重启(分离 powershell 子进程在服务会话内不执行,schtasks /create 又被命令策略拦——按拦截提示走原生 cmdlet)。根治=构建签名。dev 机(已脱敏)无此拦截,标准 push --path 直接过——**同构机器行为不同,更新失败先做 rename/copy 差分测试再选路径**。
- **线上 relay 的 unit 文件与运行参数漂移**:`-install-token` 在运行进程有、unit 文件没有,systemctl restart 会静默丢参数——替换二进制前 diff `ps` 与 unit 的 ExecStart,以运行态为准补齐再重启(2026-09-17 实操踩到)。
- **桌面会话里别经 e2e-fusion 平台跑控制台套件(2026-12-18)**:平台的进程驱动器用 `detached: true` 起 relay / agent(子进程没有控制台),而 Agent 给自己的子进程只设 `CREATE_NEW_PROCESS_GROUP`——UI 提交的 powershell 任务会新开可见窗口。按标志位推断、没有实测(实测就得弹一次窗)。要跑同样的步骤就让 relay / agent 继承当前(隐藏的)控制台:verify 技能的 `launch`,或自写脚本里 `spawn` 不设 `windowsHide` / `detached`。
- **`git archive` 在本机会输出 CRLF**(`core.autocrlf=true`;原始 blob 0 个 CR、默认导出 492 个):做与 CI 等价的 LF 导出要 `git -c core.autocrlf=false -c core.eol=lf archive`。WSL 的 git 认不了这个工作树(`.git` 文件指向 `D:/…`,报 not a git repository)——文件清单在 Git Bash 侧生成再交给 WSL。golangci-lint 在 CRLF 工作树上格式化器全量报红(256 条),同样要先 LF 导出。★本机 Git Bash 的 `sed -i`(GNU sed 4.8)会把整个文件的 CRLF 变成 LF(探针实测:2 行 CRLF → 0)——仓库里存的就是 LF,提交内容不受影响,只是工作树行尾会混;批量替换后 `git ls-files --eol <文件>` 看一眼,别被「LF will be replaced by CRLF」的警告带偏去怀疑内容。
- **WSL 里 `wsl.exe … bash -c '…'` 带引号 / 重定向会被改写**:一律写成脚本文件再 `bash /mnt/d/…/x.sh`;多行 `node -e` 不出结果,同样走脚本文件;内联 `node -e "…"` 代码里的 `>` / `|` 还会被当成重定向 / 管道(2026-12-21 实测:箭头函数的 `=>` 被吃掉,在仓库根误建了一个叫 `l.slice(0` 的空文件)——带箭头函数 / 正则的代码一律写成 `.js` 再跑;`cut -c` 截中文会乱码(文件本身是合法 UTF-8),截断放在 JS 里按字符做。
- **gofmt 会把 doc 注释里的 `''` 变成智能引号**:注释里要写 `'\''` 这类字面量,放缩进代码块。Windows 的 `gofmt -l` 对 CRLF 检出没有区分力(每个文件都报)——用 `tr -d '\r' | gofmt -d`,或 LF 导出后跑。
- **用脚本给源码打补丁会损坏文件**:Python heredoc 打补丁三次弄坏测试文件(代理转义把文件截断、`\a` / `\\n` 被吃、sed 留下半行)。改文件只用编辑工具,写盘后 `go vet` 一遍。
- **PowerShell 5.1 的四个坑**(都真机踩过):无 BOM 的 `.ps1` 里的中文被按 ANSI 误读并吃掉下一行(一次性核对脚本存 UTF-8 BOM);`` `u{…} `` 转义不支持;`Set-Content` 默认按 ANSI 回写;双引号串里 `$…` / `$(…)` 会展开——烘焙 / 拼接进脚本的值一律单引号字面量。
- **PowerShell 把报错序列化成 CLIXML**(2026-12-21):stderr / stdout 被重定向时报错与进度记录写成 `#< CLIXML` 块,每行报错一个 `<S S="Error">` 元素、行尾是 `_x000D__x000A_`、进度是 `<Obj>`。消费 PowerShell 输出的地方要解码而不是整块删掉(CLI `filterCLIXML` / 控制台 `cleanPS`,两份规则必须一致);块会切在几块输出中间,实时打印要攒到收尾。长报错行被 PowerShell 按控制台宽度硬折行(`ItemNotFoundEx` / `ception`),还原后原样保留。
- **`task_progress` 不都是进度文案**(2026-12-21):`step=stdout`(`proto.StepStdout`)是 stdout 的一块原样字节。自己消费 `/api/tasks/stream` 或 `/api/events` 的程序要按 step 分流。
- **流式端点单条流最长 600 秒**(任务超时 + 10 秒,封顶 600);Relay 在 `task.Timeout + 10` 秒时回 `timeout` 事件,客户端断开**不会**取消任务(要取消走 `POST /api/tasks/cancel`)。`logs tail --timeout` 因此压在 590 以内。
- **控制台改了要三份同步**:`relay/web/`(Relay 内嵌、实际生效)、`web/`、`console/web/`;`TestConsoleAppCopiesIdentical` 逐字节比对,核对脚本 `relay/testdata/console_harness.js`(`go test ./relay -run TestConsole` 调起,CI 装了 node)。
- **e2e 截图与量尺寸前先确认停在看得见的页面**(2026-12-21):控制台的结果流当时在「概览」页(2026-12-27 第三十九批起在「任务执行」页、下发表单正下方);停在别的页签时 `querySelector` 查得到 DOM、`clientHeight` 却是 0。`getClientRects` 把一行里的空白段单独给一个矩形,数视觉行按 `top` 坐标数。
- **CLI 子命令的参数解析一律用 `parseArgs`**(2026-12-21):声明带值的 flag,位置参数不含 flag 的值,不认识的参数报错。旧写法 `extractArg` + `posArg` 把 flag 的值数成位置参数(`service start -a agent name` 的服务名是 agent id),只剩 exec / deploy / diagnose / multi_agent / rescue / update / power / monitor / file / sysinfo / workflow 几处没迁,新代码别再手写。
- **任务 / 传输 ID 一律走 `uniqueNano()`**(2026-12-21):裸的 `time.Now().UnixNano()` 在 Windows 上背靠背会撞(本机 200 个里 56 个),Relay 对重复 `task_id` 回 409。
- **运维任务的失败要带原因、退出码按约定**(`runOps` / `runOpsDialect`,2026-12-21):任务失败 2、等待超时 3;错误里带远端 stderr(CLIXML 解码后)。`main` 用 `exitCodeFor`(`errors.As`)取退出码,`fmt.Errorf("…: %w", err)` 包过一层也认得——别再用类型断言。
- **交给会解释值的程序之前先问它怎么解释**(2026-12-22):PowerShell 的 `-Name` 认通配符(`Get-Service / Stop-Service / Get-Process / Stop-Process`)→ `psLiteralName`;systemctl 把 `* ? [` 当模式 → Linux 服务名含这些字符直接拒;`pgrep / pkill -x` 按正则 → `regexp.QuoteMeta`;Linux 进程名超过 15 个字符按名字永远查不到。
- **PowerShell 按 `$?` 给进程退出码**(2026-12-21):最后一条语句报了错(即使 `-ErrorAction SilentlyContinue`)退出码就是 1;「找不到也是正常答案」的命令末尾要显式 `exit 0`(`$ErrorActionPreference = 'Stop'` 的真错误照样非零)。stderr 上还有模块首次加载的进度记录(CLIXML),与 stdout 合并着读会把输出冲散——Agent 本来就分开收,测试也要分开(`runPS`)。
- **测试里跑远端脚本,调用方式要与 Agent 的执行器一致**(2026-12-21):sh 是写临时文件 + `sh <文件>`(`runShell`;Linux 上是 dash,`bash -c` 过了不代表 dash 过);PowerShell 是 UTF-8 前缀 + `-EncodedCommand` + stdout / stderr 分开收(`runPS`)。
- **Agent 的文件路径策略默认只允许 workspace(`<exe 目录>/workspace`)与 exe 目录**(2026-12-22 实测):`allow_all_roots: true` 这个默认值不会生效(启动时先把这两个目录追加进了 `AllowedRoots`,后面的「整盘兜底」分支走不到)——与配置注释 / 示例配置 / 文档不符,口径留所有者。端到端里的远端目录要放在 workspace 之内;往别处 upload / sync push 会被逐文件拒绝(`路径策略拒绝`),不是 CLI 的 bug。黑名单里的系统目录条目在路径边界上匹配(`~/bin`、`/opt/etc-tools` 放行)。
- **PowerShell 的报错原文随系统界面语言**(本机中文):真实执行测试的断言只认「失败 + 输出里带目标名」;状态名(`Running` / `Stopped`)与 CLIXML 的结构不随语言变。
- **Git Bash 传参的四个坑**(2026-12-21):`//` 开头的参数被吃掉一个斜杠(节标记错位一个字符,而子串匹配照样成功);`MSYS_NO_PATHCONV=1` 之后 `/c/…` 路径不再转成 `C:\…`(给 node 的路径要写成 `C:/…`);命令行里的正则 / 参数一带 `|` 就被当成管道(传给 `wsl.exe … bash s.sh 'A|B'` 也一样,关键字写进脚本文件);给 wsl.exe 的输出里中文经控制台代码页回来是乱码(文件本身是合法 UTF-8,落盘后再读)。
- **Bash 工具里两百多行的 heredoc 会在半行处被截断**(2026-12-21):写盘的源码少了后半截,`go build` 才报语法错。大段内容用写文件工具落盘。
- **Windows PowerShell 5.1:路径带方括号时,`Get-Item` / `Resolve-Path` / `Get-FileHash` / `Copy-Item` 对不存在的目标不报错**(2026-12-22 实测,24 种组合;`Get-Content` / `Get-ChildItem` / `Select-String` / `Get-Acl` / `Move-Item` 照常报错,`Test-Path -LiteralPath` / `[IO.File]::Exists` 判断正确):PowerShell 脚本里「文件 / 目录不存在就失败」一律显式 `Test-Path -LiteralPath`(`psDirCheck`、`findStatPS`、`configBackupPS`、`syncListRelPS`),别指望 `$ErrorActionPreference = 'Stop'`——这类 cmdlet 的「不存在」不触发它。另外 `Test-Path $f`(位置参数)是 `-Path`:路径带方括号的**真实**文件也返回 False(实测 5.1 与 7.6.11 都如此;`chunked_download.go` 的现有写法 `if (Test-Path $f) { (Get-Item $f).Length }` 对这种文件输出 NOTFOUND),必须写 `-LiteralPath`(分片传输的查大小 / 合并原来也是位置参数,第四轮第四批收掉)。四个 cmdlet 不报错这条只在 Windows PowerShell 5.1(5.1.26100)上有,PowerShell 7.6.11 上照常报错——Agent 的 PowerShell 执行器调的正是 5.1 的 `powershell`。
- **`TcpClient` 的构造函数决定地址族**(2026-12-22 实测):无参构造只走 IPv4、`InterNetworkV6` 只走 IPv6,`DualMode` 都是 False;`$c.Connect('::1', 端口)` 是把地址当主机名去解析、必然报错。IP 字面量用 `[System.Net.IPAddress]::Parse()` + 对应地址族的构造函数,主机名两种各试一次。bash 的 `/dev/tcp/` 在 Ubuntu 24.04(bash 5.2)上只认不带括号的 `::1`(`/dev/tcp/[::1]/端口` 报 Invalid argument),Git Bash 里两种写法都通——Windows 上过不了这一关的验收。
- **量具要先在已知答案上自证**(2026-12-22 踩到三次):(a) 量报错原文时把 stdout / stderr 合并再滤 CLIXML,正常输出被一起删掉,看着像「脚本没输出」——两路分开收,探针里放一条必然有输出的对照;(b) 端到端里「powershell 任务 0 个」配上「任务总数 ≥ 20」才发现任务列表的字段在 `request` 下面、解析不到就数出 0;(c) PowerShell 的中文报错经控制台代码页出来是 GBK 字节,落盘的探针文件不是合法 UTF-8(读文件工具打不开)——落盘时把非 ASCII 换掉再看。
- **CLIXML 里被折行的报错,每一段是一个独立的 `<S>` 元素**(2026-12-22):长路径按控制台宽度折开后,按整串在输出里找不到;断言「报错里提到路径」先把 `</S><S S="Error">` 与 `_x000D__x000A_` 去掉再找(`mustFailPSUnwrapped`)。
- **别拿会自己停的系统服务当测试前提**(2026-12-22):`w32time` 是触发启动的,「它在运行」会随机器状态失效(#20 合并第二天本机就 Stopped,`TestWatchRulePSRealExecution` 红)。要「一个在运行的服务」就现找一个不会自己停的。
- **macOS 默认没有 `sha256sum`**(2026-12-22 写分片传输的 sh 版时想到):sh 脚本里算哈希要有回退(`sha256sum` → `shasum -a 256` → `openssl dgst -sha256`),见 `cmd/reins/chunked_remote.go` 的 `sha256()` 函数;一个都没有时如实失败、不动分片。给目标机写脚本之前先问「这个命令一定有吗」。
- **带构建标签的测试文件里的辅助函数,别的文件引用不了**:`chunked_remote_windows_test.go` 里写的 `writeChunkParts` / `trickyChunkDir` 被无标签的 sh 用例引用,Linux 上编译不过——两边共用的辅助函数放无标签的文件里。`sha256Hex` 这类常见名字先 grep 一遍(已有一个在 `chunk_sha_test.go`)。
- **Git Bash 里 `$PWD` 是 `/c/…` 形态**,与 Go 给的 `C:\…` 不同:sh 脚本输出的路径别拿 Go 的路径去逐字比(要比就用脚本拿到的同一个写法,或者只认形状)。
- **bash 脚本里写 `//` 注释是语法错**(`syntax error near unexpected token '('`):从 JS / Go 切过来时最容易带。
- **变异体「存活」先看那条用例在这台机器上跑没跑**:只在 Linux 上跑的用例(要 `/proc`)在 Windows 上是 SKIP,变异体当然「存活」——看 `--- SKIP` 行,再拿到 WSL 里跑。
- **Windows PowerShell 5.1:`$ErrorActionPreference = 'Stop'` 下把原生命令的 stderr 合流(`2>&1 | Out-Null`)是终止性错误**(2026-12-22 实测;进程退出码 1、后面的语句不执行);`2>$null` 丢弃则不会(`sc.exe stop <不存在的服务> 2>$null | Out-Null` 之后照常往下走)。rescue 的脚本靠 `2>$null`,先探针确认过才敢留在 `Stop` 下面。
- **标准库 `flag` 遇到第一个非 flag 参数就停,别用手写重排去兜**:`deploy init` 此前靠一个手写的 `reorderInitArgs` 把 flag 挪到名称前面(所以「flag 写在名称后面」碰巧能用),但名称后面多出来的位置参数仍被悄悄丢掉。子命令的参数一律用 `parseArgs` / `parseArgsSpec`。★写这一条时我先把话说反了(以为修前 `--template` 写在后面不生效)——拿修前的代码跑了一遍用例才看清:重排函数在,红的是多出来的名称那一条。结论写进文档之前,先在修前的代码上跑一遍。
- **同一个判断被多处调用时,改语义之前把调用点都看一遍**:`isLinuxAgent` → `usesShDialect` 改名时顺手放宽了语义,可调用点里一半是只有 Linux 才有的东西(`/proc`、systemctl)。现在是两个判断:通用的 sh(`usesShDialect`)与 Linux 专属(`isLinuxAgent`)。
- **端到端里的破坏性命令先让被测系统拒绝**(2026-12-22):电源操作的 Agent 不带 `power_allowed` 标签 → Relay 一律 403;会真的执行 `sc.exe` 的脚本先确认本机没有那个服务与安装目录。要验证的量换个出口读(二次确认的提示里回显延迟)。
- **临时工作树里跑测试会留下产物**:`deploy init` 修前对多出来的名称不报错、在当前目录生成 `node.playbook.json`——基线工作树里跑完红证据记得看 `git status`。
- **heredoc 里的 `\\t` / `\\n` 会被转成真的制表符和换行**(2026-12-22 踩了三次):用 `cat <<'EOF'` 写出来的脚本 / 源码里,本该留在字符串字面量里的转义序列变成了真字符——Go 报 `string literal not terminated`、JS 报 `Invalid or unexpected token`。要写带转义的源码,用编辑器 / Write 工具直接落文件,或者用 `String.raw`。
- **命令行参数里的 `|` 会被当成管道**(后台执行器里引号也护不住):`wsl.exe … bash -c "a | b"`、`node x.js "M05|M21"` 都会被从 `|` 处切开—— 含 `|` 的参数走脚本文件,或者一次传一个。
- **MSYS(Git Bash)的 `/proc` 是模拟的**:`/proc/stat` 全 0(算出来的 cpu 是 null)、起进程又慢(sh 体检脚本一遍十几秒,WSL 里 1 秒)——依赖真实 `/proc` 的用例只在 Linux 上跑,Windows 上 SKIP。
- **PowerShell / sh 执行器的失败结果是 `exit exit status 127`**(Agent 包装的原话,不是谁写错):排错的信息在 stderr 里,错误文案要自己把 stderr 带上。
- **`http.Client.Timeout` 连读 body 也算**:拿带 60 秒总超时的客户端去拿一个流(`resp.Body` 交给调用方慢慢读),读到 60 秒就被掐断——流式请求要走没有总超时的那个客户端,期限用 ctx 给。
- **SDK 探针要自己的 go.sum**:仓库外的程序 `replace` 到工作树之后,被测模块自己的依赖(`google/uuid` 等)还是要 `go mod tidy` 一遍才编得过。
- **Git Bash 里 `grep -c $'\r'` 数不出 CRLF 文件**(模式只剩一个 CR 时被当成空模式,每一行都匹配:纯 LF 的样本也报满):判断行尾用 `cat -A`、`od -c` 或按字节数。照着这个数写的「CRLF 完好」是错的结论——工作树里几个 Go 文件是 LF、几个是 CRLF(提交时 git 统一成 LF,不影响仓库),脚本按每个文件原有的行尾写回即可。
- **`bodyclose` 只认调用点上的 `resp.Body.Close()`**:「读完剩下的 body 再关」包成 `defer drainAndClose(resp.Body)` 就报 6 条「没关」——拆成只负责读的 `drainBody`,关流留在调用点上的延迟闭包里。
- ★**bash 脚本是边读边执行的**(2026-12-22):Linux 基线那遍还在跑,我原地改了脚本(给并发阶段换慢一点的命令),它后半段读到错位的内容、报语法错误退出,那一遍作废重跑。跑着的脚本要改,先等它跑完,或者复制一份改。
- **`httptest.Server.Close` 不等被劫持的 WebSocket 上的处理函数**:假 Agent 断开之后 Relay 侧的 goroutine 还在处理迟到的一帧,测试的清理已经把 store 关了——竞态检测报的是真的(读 `s.db` 与 `Close` 写它并发)。关 store 之前先等注册表清空(处理 goroutine 退出时会注销)。
- **日志里的中文关键字不能写在命令行上**:Git Bash 里 `grep "收到 NACK" relay.log` 什么都匹配不到(转码了);关键字放进 node / bash 脚本文件里,结果再落文件用 Read 看。
- **`for (const x of s.matchAll(...)` 少一个右括号**报的是 `Unexpected identifier`,报错位置指向循环体——先数括号,别去怀疑中文和正则。
- **inline 的多行 `node -e` 不可靠**(引号、反斜杠、`|` 都会被 shell 吃掉):改成脚本文件;要改脚本里的一个锚点,用编辑器改,别再用 `node -e` 去替换。
- ★**工作树是 CRLF 的**(2026-12-22):`core.autocrlf=true`,索引 LF、工作树 CRLF(个别被按 LF 写的补丁脚本改过的文件是 LF)。补丁脚本要「读时转 LF、写回还原」;`gofmt -l` 直接对工作树跑每个文件都报——先 `tr -d '\r'` 到临时文件再查。
- **单引号里的 `|` 也会被当成管道**(2026-12-22):`node mutate.js … 'N22|N29'` 被拆成两条命令,前一条的输出进了不存在的 `N29'`,只看到「'N29' 不是内部或外部命令」。只跑子集时正则别带 `|`(写 `N2[29]`)。
- **中文正则不能放在 `node -e` 里**(2026-12-22 又犯):`node -e "…"` 里的中文模式被转码,静默地一行都不匹配、也不报错——模式放进脚本文件,结果落文件再用 Read 看。
- **`POST /api/tasks` 回 202 时任务帧可能还没到假 Agent**(2026-12-23 门禁上偶发一次):响应写在 WS 写入返回之后,假 Agent 的读循环是另一个 goroutine——数「Agent 收到几条」之前要等它收到(`waitBacklog`),不能在请求返回后立刻数。
- **取「修前红」时把修好的文件换回修前的版本,跑完再打回补丁要逐字节核对**(2026-12-23):`git checkout HEAD -- <文件>` 之后跑红,再跑补丁脚本——对着事先留的副本 `cmp`,相同才算数(这次留的是 `store.fixed.go`)。补丁脚本自己也要先修到能跑(这次第一版把 `once` 的参数顺序写反了,报出来的锚点是一串空白)。
- **核对用的副本悄悄是旧的**(2026-12-23):给变异体清单核锚点的 LF 副本,刷新命令把文件名写成了 `xxx.go.go`——之后每次「刷新」写的都是另一个文件,读的是开工时的旧副本。表现是「对着副本核过的锚点」在跑器里报 0 次。副本脚本要打印「副本校验和 = 源校验和」并对不上就停;别只看命令没报错。
- **包在模板字符串里的清单,注释里不能有反引号**(2026-12-23):变异体清单生成器把清单包在 `String.raw` 模板里,清单的一行注释里写了个反引号——整份脚本语法错误,而报错位置指向几行之外的一个 `${…}`。清单里只放代码,说明写在外面。

- **后台执行器把正则里的「|」当成管道(第二次踩)**(2026-12-23):给变异跑器传筛选正则 `^R(0[1-9]|[12][0-9]|3[0-4])\b`,后台任务里被 cmd 拆成几条命令、立刻退出;工作树没留下变异(跑器逐个恢复,校验和核过)。筛选用例的正则改成在脚本里按编号区间拼(`tools/mut-run.js`),命令行里不放「|」。
- **变异体自己「编译不过」的三种写法**(2026-12-23):`if` 的一侧连同左花括号一起删掉(后面多出一个右花括号)、`%w` 换掉之后多出来的参数(`go test` 自带 vet 的 printf 检查)、替换后变量没用上。报 BROKEN 时开 `MUT_DEBUG=1` 看输出末尾的错误行。
- **测试输出里带 NUL 的字符,Read 工具读不了**(2026-12-23):不安全的会话 ID 里有 `\x00`,修前它被原样打进日志——测试输出先用 `tr -d '\000'` 洗一遍再读。

- **WSL 卡死:`wsl.exe -d Ubuntu-24.04 -- …` 一律 `Wsl/Service/ERROR_TIMEOUT`**(2026-12-23;`wsl -l -v` 显示 Running、`vmmemWSL` 工作集只剩 15 MB、主机当天没睡过;6 次重试全部超时)。里面跑着所有者的 cloudflared 与定时任务,没重启。替代门禁 `D:/Temp/reins-r3/tools/lint-win.sh`:把工作树按仓库原始字节导出成 LF 副本(`git archive`,与 CI 检出等价),在 Windows 上跑 gofmt / `go vet`(Windows + 交叉 linux、darwin)/ 6 个平台交叉编译(`-o <目录>/`,Windows 上没有 `/dev/null` 可写)/ golangci-lint v2.12.2(在独立的临时模块里 `go build -mod=mod github.com/golangci/golangci-lint/v2/cmd/golangci-lint`;只 `go get` 不 tidy 会缺 go.sum,先 tidy 又会把这个没人 import 的依赖整个剪掉)。Linux 原生的测试与竞态检测替代不了,以 CI 为准。
- **数行尾别用 `grep -l $'\r'`**:在 Git Bash 里批量传文件时模式里的 CR 被吃成空串,空模式匹配所有行——360 个文件全报「有 CR」,而 gofmt 报 0 处不干净。按字节数(`node tools/eolcount.js`)。
- **WSL 的报错是 UTF-16LE 输出**:按 UTF-8 读是一行乱码,Read 工具还会把整个文件判成二进制;要看内容得按 `utf16le` 再解一遍,而且只打印末尾几行(整份按另一种编码解出来的是乱码,会把上下文刷掉)。
- **「脚本看自己」的写法在两种调用方式下不一样**:脚本自己读 stdin,新老方式下都是空(脚本就是从 stdin 进去的);`$MyInvocation.Line` 老方式是空串、新方式是包装脚本那一行;顶层 `param` 块老方式下被当成命令名(报一条非终止错误、退出码 0)。29 个边角脚本的对拍探针留在 `D:/Temp/reins-r3/b10-probe_test.go.txt`(不入库)。
- **命令行里带竖线的参数会被外层当成管道**:这一批撞了两次——`-run 'A|B|C'` 接在一个带括号的参数后面、以及给脚本传 `"文件|子串"` 的参数,都被拆成了几条命令(一次凭空多出一个叫 `l.slice(0` 的空文件——内联 `node -e` 里的 `l=>l.slice(…)` 被当成了重定向)。参数里有中文 / 竖线 / 括号 / 反斜杠的,一律走 JSON 或脚本文件。
- **`git checkout -- 文件` 之前先看这个文件有没有别的没提交的改动**:为了重放文档脚本还原 README.zh-CN.md,把更早改的「黑名单 32 → 34 条」一并冲掉了,核对锚点时才发现、补回。要还原就只还原自己刚写的那一部分。
- **Read 与创建文件的命令放在同一个并行块里会抢跑**:读到的是「文件不存在」。先跑命令、再读。
- **`t.TempDir()` 写在闭包里,每次调用都是一个新目录**:把 `slaveStatePath = func() string { return filepath.Join(t.TempDir(), …) }` 当接缝,写与读落到了两个不同的文件,用例报的是「文件不存在」而不是它要验的东西——目录取一次存进变量。
- **命令行里的竖线这一批又撞了两次**,第二次是 `-run 'A|B'` 和 `grep -E 'a|b'` 同时被外层拆开:命令变成几截,一行输出都没有,看着像「都过了」——先看退出码,正则一律走文件(`tools/gotest.js`)。
- **`Write` 整文件时把 `package main` 写了两遍**:报的是 `non-declaration statement outside function body` / `imports must appear before other declarations`——文件头原本就有一行 `package main`,别在注释块后面再补一行。
- **入账脚本取数字的键名写错,文档里就是 JS 表示「未定义」的那个词**:这一批有四处(agent 行尾的用例数、relay 行头的两个数、两处「relay 397 → …」),`--check` 只核对锚点、不看值,check-docs 也不扫这个——对着 diff 肉眼读了一遍也没读出来。脚本开头断言每个用到的数都是整数,入账后再扫一遍新加的行里有没有那个词、不是数的值、没换掉的占位符(`tools/docscan.js`;扫到自己的坑位说明这条写的也是它,换个说法)。
- **测试里改连接对象的字段,要在注册表的锁里改**:「测试协程先写 `conn.origin`、再发请求,处理协程后读」这条先后只靠网络保证,CI 的竞态检测器不认,会报数据竞争;放进同一把锁的临界段它才认。空临界段(`Lock(); Unlock()`)staticcheck 又不认(SA2001)——把写操作本身放进锁里。
- **起工具文件名之前先看一眼同目录有没有同名的旧工具**:`rowtail.js`、`push-retry.sh` 都是早先批次留下的、参数不一样——直接拿新参数去跑,一个读错了文件、一个打了一行用法就退出,都没报「名字撞了」。
- **`gh pr view <号>` 要在 git 仓库里跑**(它靠当前目录解析仓库);不在仓库里加 `-R V-T-V/reins`。
- **锚点用正则时行尾写 `\r?\n`**:工作树是 CRLF,按 `\n` 写的正则一个都匹配不上——七个变异体报「锚点没找到」,看着像存活。
- **变异体报「锚点没找到」时,那一行后面的「存活」不算数**:第五轮第十二批的正则少写了一层缩进,变异体根本没跑、摘要里照样排了一个存活——先看 ANCHOR-MISS,再看存活。
- **变异体改成删代码时,先想 import 会不会跟着没人用**:「文件不存在」那个分支一删,`errors` 包就没人引用了,整个包编不过——报的是 BUILD-FAILED,不是被杀。改成给条件加 `&& false`。
- **新增只在一个平台编译的用例,运行口径对账公式里的减数会变**:第五轮第十三批加了两个只在 Windows 上编译的用例,Linux 的减数从 18 变成 20——`numbers-gen.js` 原先把它写死,现在按 `//go:build` 现数,并先拿实测的 Windows 运行数对一遍公式再推 Linux。
- **变异体运行器从 `D:\Temp\reins-r3\` 根目录读测试名的正则文件**(`re-*.txt`),不是 `tools\`:放错位置不报错,变异体只是没对着新测试跑(这一遍 5 个假「存活」)。锚点按缩进写死的,先跑 `fmtapply.sh` 再对——有一行注释少缩进一层,锚点匹配 0 处。
- ★**任务的结果先于工作池的位置还回去**(2026-12-23):`runTask` 先发结果、协程退出时池才还位置——收到结果立刻重投,位置可能还没还,第二次投递被 NACK。本机(Windows / WSL,含 2 核 `-race` 30 遍)重复不出来,PR 的 CI(2 核 runner、`-race` 加覆盖率)一次就中。用例改成等位置还回来再投;本机重复不出来的时序窗口,把它人为拉长(那一行日志慢 30 毫秒)确定性地复现机制,再改。
- ★**跑门禁的这台机器上,WSL 的系统时钟比宿主快约 10%,靠每 30 秒一次的回拨(每次约 2.5 秒)纠正**(2026-12-23):门禁的竞态那一步在 WSL 里跑,一条与当批无关的用例(`TestAuditQueryFilterAndPaging`,拿「最近 2.5 秒」做精确断言)红过一次——实得条数比期望多,只有处理器取的墙钟比用例开头取的还早才解释得通;拿单调时钟做参照的探针(`tools/clockprobe.py`,宿主侧再对了一遍 `date`)9 分钟记到 17 次回拨。journald 的「Time jumped backwards」只在大跳时才记,没记到不等于没跳。三条:相对时间的精确断言改成绝对时间戳;WSL 重启之前在 WSL 里量时间不可信(休眠 / 超时都偏快);在 WSL 里跑的门禁红了先看是不是时钟跳了。

## 进入子项目前先读

- `README.md` — 快速开始 + 架构图 + 能力矩阵 + 部署/配置/安全/多租户/批量分发
- `DEPLOYMENT.md` — 生产部署操作指南
- `deploy/openapi.yaml` — API 契约
- `proto/message.go` — 协议层(所有消息类型)
- `relay/router.go` — REST API 路由(入口)
- `relay/batchdispatch.go` — 批量分发系统(round 8)
- `relay/tenant.go` + `relay/rbac.go` — 多租户与 RBAC(round 7)
- `agent/connection.go` — Agent 主循环(入口)
- `cmd/reins/main.go` — CLI 路由(入口)

## 验证技能

仓内有 verify-go-rmm（`.zcode/skills/verify-go-rmm/`）。改动 relay 路由/鉴权/任务投递/执行器/审计后用它自证：
`bash .zcode/skills/verify-go-rmm/verify.sh doctor → launch（loopback relay -token 生产模式 + agent 前台模式反向 WS 上线，功能性就绪=/api/agents 见 agent）→ probe all（healthz 深浅双形状/错 token 401 结构化/Agent 清单/powershell 真实任务 marker 执行/审计 hash chain 衔接 6 断言）→ cleanup（taskkill 双进程树+删 bin 目录）`。
坑位：relay dataDir=exe 同目录——launch 每次构建到全新 runs/bin-<ts>/ 天然隔离；断言锚唯一 marker 不锚计数（e2e 同款纪律）；curl 一律 --max-time。
