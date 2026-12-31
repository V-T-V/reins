# Reins

> **缰绳在你手里——也可以安全地交到 AI 代理手上。** 自托管零信任远程运维平台:单个 Go 二进制,零入站端口,数据不出内网;AI 代理先过规则门禁,再碰服务器。

[![GitHub Stars](https://img.shields.io/github/stars/V-T-V/reins?style=social)](https://github.com/V-T-V/reins/stargazers)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/license-MIT-green)](./LICENSE)
[![CI](https://github.com/V-T-V/reins/actions/workflows/ci.yml/badge.svg)](https://github.com/V-T-V/reins/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/V-T-V/reins?display_name=tag&sort=semver)](../../releases)
[![Tests](https://img.shields.io/badge/tests-1524-brightgreen)]()
[![V-T-V/reins MCP server](https://glama.ai/mcp/servers/V-T-V/reins/badges/score.svg)](https://glama.ai/mcp/servers/V-T-V/reins)
[![Coverage Status](https://coveralls.io/repos/github/V-T-V/reins/badge.svg?branch=main)](https://coveralls.io/github/V-T-V/reins?branch=main)
[![CLI](https://img.shields.io/badge/CLI-50%2B%20commands-blue)]()

[English](./README.md) | [简体中文](./README.zh-CN.md)

**让 AI 代理操作真实的 Windows 机器：**启动 Relay,在一台有权管理的 Windows 机器上安装 Agent(纯出站、零入站端口,NAT 直接穿透),把 `reins-mcp` 配进 Claude Desktop / Cursor,然后让代理在上面跑 `hostname`。[AI Agent 快速接入](#ai-agent-快速接入) · [快速开始](#快速开始) · [观看演示](https://v-t-v.github.io/reins/zh/)

![demo](./docs/demo/demo-overview.svg)

![Reins Web 控制台实录](./docs/site/console-demo.gif)

*内嵌 Web 控制台的本地演示实录（真实的 v5.0.0 二进制，三个 Agent 跑在同一台主机上）：管理员凭据登录，左侧列出它有权管理的每一台机器——主机名、系统、版本、在线时长、能力、标签；接着执行一条只读 PowerShell 命令、按标签 `env=prod` 批量下发、查看审计日志，最后换成租户 operator 登录，只看得到该租户的两台机器。字幕为后期添加，ID 与主机名是示例值。*

远程运维 **Windows(一等公民)** 与 Linux 主机:命令执行、文件传输、交互式 Shell、端口转发、多步编排、批量分发、系统监控、告警、自更新。通过**反向 WebSocket** 中继穿透 NAT——被控端**零入站端口**,Relay 单二进制自托管,mTLS + 内置 CA + 多租户 RBAC + 防篡改审计链,并为 AI 代理提供**规则门禁**(操作前必读项目运维规则)。

---

## 目录

- [架构总览](#架构总览)
- [AI Agent 快速接入](#ai-agent-快速接入)
- [与同类项目对比](#与同类项目对比)
- [核心特性](#核心特性)
- [快速开始](#快速开始)
- [部署](#部署)
- [配置](#配置)
- [安全与负责任使用](#安全与负责任使用)
- [多租户与 RBAC](#多租户与-rbac)
- [批量任务分发](#批量任务分发)
- [项目规则门禁(.reins/rules.md)](#项目规则门禁reinsrulesmd)
- [文件传输](#文件传输)
- [API](#api)
- [AI Agent 接入](#ai-agent-接入)
- [指标](#指标)
- [文档](#文档)

---

## 架构总览

```
                        ┌─────────────────────────────────────────────────────────────┐
                        │                     Relay 中继服务器                          │
   CLI / AI SDK         │  HTTP REST (40+ 端点) + 内嵌 Web 控制台 + SSE 事件流           │
   ┌──────────┐  HTTPS  │  ┌────────────┐  ┌──────────┐  ┌──────────┐  ┌──────────┐   │
   │ reins   │────────►│  │  Router    │─►│ Policy   │─►│  RBAC    │─►│  Audit   │   │
   │ (50+cmd) │         │  │  (REST)    │  │ (黑名单) │  │ (多租户) │  │(hash链) │   │
   └──────────┘         │  └─────┬──────┘  └──────────┘  └──────────┘  └──────────┘   │
                        │        │ dispatch                                              │
   Web 控制台           │  ┌─────▼──────────────────────────────────────────────────┐  │
   (内嵌前端)           │  │            EventBus + BatchDispatcher(批量分发)         │  │
                        │  │  TaskStore(bbolt)      + Reaper(超时回收) + Scheduler│  │
                        │  └─────────────────────┬──────────────────────────────────┘  │
                        │        反向 WS 长连接    │ 智能调度(负载均衡选最优 Agent)    │
                        │  mTLS + 内置 CA + CRL   │ Prometheus /metrics + pprof        │
                        └────────────────────────┼────────────────────────────────────┘
                                                 │ 反向 WebSocket(穿透 NAT,零入站端口)
            ┌────────────────────────────────────┼────────────────────────────────────┐
            │                                    │                                    │
       ┌────▼─────┐                        ┌────▼─────┐                        ┌────▼─────┐
       │  Agent 1 │                        │  Agent 2 │                        │  Agent N │
       │ Windows  │                        │ Windows  │                        │  Linux   │
       │ 服务     │                        │ 服务     │                        │          │
       ├──────────┤                        ├──────────┤                        ├──────────┤
       │powershell│                        │powershell│                        │ script   │
       │ script   │                        │ file     │                        │ file     │
       │ file     │                        │ power    │                        │ monitor  │
       │screenshot│                        │ update   │                        └──────────┘
       │ browse   │                        └──────────┘
       │ guiclick │      9 类任务执行器 / Agent 自更新(rename+copy+SCM 重启) / Session 录屏
       │ monitor  │
       └──────────┘
```

**数据流**:CLI/Web → HTTP REST → Relay 路由 → 命令策略校验 → RBAC 多租户鉴权 → 审计 hash chain → EventBus 投递 → 反向 WS → Agent 执行 → 结果回流(SSE/轮询)。

**水平扩展**:目前没有。`TaskStore` 是接口,但只有 bbolt 这一种持久化实现;Redis 后端与多 Relay 之间的事件联邦没有实现(v4.1 的两份草稿在 v4.2 删掉了,从来没有接上 Redis 客户端)。Agent 可以配 `relay_urls` 备用列表,一个 Relay 连不上时改连下一个——各 Relay 之间不共享状态。单 Relay 的实际上限没有压测数据。

---

## AI Agent 快速接入

感受 Reins 是为什么而生的最短路径:把 Claude(或 Cursor、任何 MCP 客户端)放到一台**真实的 Windows 机器**跟前——NAT 之后、零入站端口、规则门禁把守。

![mcp demo](./docs/demo/mcp-demo.svg)

**1. 启动 Relay**(任意有 Docker Compose 的主机;HTTP 试验用私网即可,token 占位符换成唯一试验值):

```sh
git clone https://github.com/V-T-V/reins && cd reins
echo "REINS_TOKEN=REPLACE_WITH_A_UNIQUE_TRIAL_TOKEN" > .env
docker compose up -d          # Relay 起在 http://localhost:7780(含 Web 控制台)
```

**2. 安装 Agent** 到一台你拥有或被授权管理的 Windows 机器——PowerShell 一行,自动 UAC 提权:

```powershell
iex (((irm 'http://<relay-host>:7780/install.ps1') -replace '^\uFEFF'))
```

Agent 纯出站反向 WebSocket 拨号,被控 Windows 机器**零入站端口**——家庭/办公网络直接可用。

**3. 接上你的 AI 客户端。** 从[最新 Release](https://github.com/V-T-V/reins/releases/latest) 下载 `reins-mcp`(六平台齐备),或 `go install github.com/V-T-V/reins/cmd/reins-mcp@latest`;npm 可安装的 TypeScript 参考实现在 [V-T-V/reins-mcp](https://github.com/V-T-V/reins-mcp)。用 Claude Desktop 的可以不写配置:在带 `.mcpb` 附件的 Release 里双击 `reins-mcp-<版本>-<x64|arm64>.mcpb` 一键安装,按提示填 Relay 地址和凭据。其余情况配进 Claude Desktop / Cursor / 任何 MCP 客户端:

```json
{
  "mcpServers": {
    "reins": {
      "command": "reins-mcp",
      "env": { "REINS_RELAY": "http://<relay-host>:7780", "REINS_TOKEN": "your-token" }
    }
  }
}
```

然后直接对代理说:

> 「列出我的机器,在那台 Windows 上跑 `hostname` 和 `Get-Service App*`。」

16 个 curated 工具(`reins_run_command`、覆盖全部 9 类执行器的 `reins_task_run`——含截图/浏览器/GUI 点击、`reins_batch_run`、`reins_power`、cron 管理(含启用 / 禁用)…)——完整清单与各客户端配置见 [docs/mcp.md](./docs/mcp.md)。

**为什么这件事安全到值得你真的去做。** MCP、SDK、CLI 发出的一切变更请求走的是**执行层同一道闸**:代理必须先读被管项目的 `.reins/rules.md` 并携带内容指纹 ack;规则一改,旧 ack 立即失效(拒绝响应不回显指纹——「跳过阅读、重放 ack」走不通)。在此之上还有:mTLS 设备身份 + CRL 吊销、命令黑白名单在 Relay 与 Agent **双侧强制**、可导出 SIEM 的防篡改审计 hash 链。详见 [AI Agent 接入](#ai-agent-接入)。

---

## Windows 远程操作 · 一等公民

Reins 从 Windows 运维场景中长出来:Agent 注册为**原生 Windows 服务**(开机自启、崩溃自动重启),自带一整套 Linux 优先工具没有的 Windows 执行能力:

| Windows 能力 | 说明 |
|---|---|
| **远程 PowerShell** | 执行,输出防乱码;脚本经 stdin 送入,报错是纯文本、行列号相对你的脚本,并附 Windows PowerShell 5.1 的提示(见 [`docs/powershell-notes.md`](docs/powershell-notes.md));本地 `.ps1` 自动 BOM+上传+远端执行一步到位(`task run -t script -s app.ps1`) |
| **交互式 Shell** | 终端里开远程 PowerShell 会话,全程录屏(asciinema v2 可回放) |
| **服务与进程管控** | 服务 list/start/stop(SCM);**Job Object 进程树击杀**——超时连孙进程一起终止,不留占端口的僵尸 |
| **计划任务** | `Register-ScheduledTask` 全流程管理(含 `-LogonType Interactive` 落桌面会话的指引) |
| **屏幕截图** | PrintWindow 定窗捕获,远程 UI 目视核验 |
| **GUI 自动化** | 视觉定位 + SendInput 点击——仅限授权部署,全程录屏+审计 |
| **浏览器自动化** | chromedp 驱动的远端浏览器控制(登录流/网页检查) |
| **电源操作** | shutdown/restart/sleep,标签白名单+审计 |
| **自更新** | 两步 rename 换 exe + SCM 重启,健康自检失败自动回滚——扛运行中文件锁与 Defender 扫描 |
| **一行安装** | `iex (irm 'http://relay:7780/install.ps1')`——自动 UAC 提权、Token 探测、上线确认,目标机零预置 |

舰队级使用:`exec -a kiosk1,kiosk2,kiosk3 -c "Get-Service App"` 多机并行;或 DAG 编排"备份→升级→健康检查",失败整枝跳过。

---

## 与同类项目对比

| | reins | MeshCentral | TacticalRMM | Teleport | RustDesk |
|---|---|---|---|---|---|
| License | **MIT** | Apache-2.0 | source-available¹ | AGPL-3.0 | AGPL-3.0 |
| 服务端 | **Go 单二进制** | Node.js | Django+Vue+Go+MQ | Go(较重) | Rust |
| 完整 RMM(批量/DAG/监控) | ✅ | 部分 | ✅(MSP 向) | ✖(访问平面) | ✖(桌面远控) |
| 设备身份(mTLS+CA+CRL) | ✅ | 部分 | 部分 | ✅ | ✖ |
| 多租户 RBAC | ✅ | ✖ | 部分 | 企业版 | 付费 |
| 防篡改审计链 + SIEM | ✅ | ✖ | ✖ | ✅ | ✖ |
| AI 代理规则门禁 | ✅ | ✖ | ✖ | ✖ | ✖ |
| 数据面 | 自托管 | 自托管 | 自托管 | 自托管 | 自托管 |

¹ Tactical RMM License v1.0(AmidaWare):source-available,非 OSI 认可的开源许可证。

---

## 核心特性

### 远程操作(15 命令)
| 能力 | 命令 |
|------|------|
| 命令执行 | `task run -a <agent> -c "Get-Date"` |
| 流式执行 | `task stream -a <agent> -c "ping -t 8.8.8.8"` (SSE 实时 stdout) |
| 多 Agent 并行 | `exec -a a1,a2,a3 -c "hostname"` |
| 交互式 Shell | `shell open -a <agent>` (asciinema 录屏) |
| 文件传输 | `file upload/download` (per-chunk SHA256 + 断点续传 + 并发分片) |
| 目录同步 | `sync push/pull`(支持 `-j` 并行) |
| 端口转发 | `tunnel -L 3306:db:3306` (SSH -L) |

### 自动化编排(5 命令)
| 能力 | 命令 |
|------|------|
| 多步部署 | `deploy run playbook.json`(发给多个 Agent:对每个 Agent 各跑一次;按标签批量部署尚未实现) |
| 工作流 | `workflow run wf.json` (条件+变量提取+on_failure) |
| 告警规则 | `alert add --agent X --metric cpu --gt 90` |
| 健康巡检 | `health-check --tag prod --schedule "*/5 * * * *"` |
| 进程守护 | `watch add --svc MyAppService` |

### 多 Agent 分析(5 命令)
| 能力 | 命令 |
|------|------|
| 拓扑视图 | `topology` (按 tag 分组) |
| 批量诊断 | `diagnose --tag prod` (并行体检+告警) |
| 差异对比 | `compare agent-1 agent-2` |
| 清单导出 | `inventory --format csv` |
| 历史统计 | `history -n 100` (成功率+分布) |

### 系统监控(7 命令)
| 能力 | 命令 |
|------|------|
| 系统体检 | `sysinfo -a <agent>` |
| 实时监控 | `monitor top` (glances TUI: CPU/Mem/Disk/Net/GPU;采样回流智能调度作真实负载) |
| 系统快照 | `snapshot take` + `snapshot diff` |
| 实时事件 | `events` (SSE: agent上线/任务结果/策略拦截) |
| 网络诊断 | `net ping/dns/trace/ports/check` |
| 日志聚合 | `logs tail/read/search` |
| 文件搜索 | `find name/grep/stat/du` |

### 企业级能力
| 能力 | 说明 |
|------|------|
| **多租户 RBAC** | `tenant:role:secret` 凭据,租户与角色由 **Relay 配置绑定**(请求方自称的前缀不参与判定);对象级租户隔离(Agent/任务/审计/事件流/Secret);组织按凭据自动建立、bbolt 持久化,禁用即失效(跨重启保持) |
| **Web 控制台** | Relay 内嵌,四个页签:概览(运行指标)/ 任务执行(浏览器里执行 PowerShell、脚本、文件传输、截图,SSE 实时结果流就在下发表单正下方;按标签批量分发并逐台显示进度;交互式终端;大文件传输)/ 任务历史(按状态、类型、Agent 筛选,点一行加载结果)/ 审计日志(浏览 hash chain,点一行看完整记录,CEF/Syslog 导出)。侧栏只列出当前凭据有权管理的机器,每张卡片带 ID、主机名、系统、版本、在线时长、能力、标签 |
| **审计防篡改** | hash chain + SIEM 导出(CEF/Syslog/JSON) |
| **批量分发** | 一对多分发 + 结果聚合 + 指数退避重试 + 实时进度;异步 REST 端点 + SSE 进度流 + CLI `batch start/status/watch`;成功 / 失败 / 成功率数的是**任务的执行结果**(投递成功先记「在跑」,每个目标都有了结局才 finished;超时没有结果的按失败收尾);`batch watch` 有目标失败时退出码 2 |
| **DAG 编排** | 依赖图 + 并发上限 + 失败级联跳过 + 软依赖(`dag apply/list/status`);调度循环等节点时只在终态时醒——长任务在跑的时候 Relay 不空转 CPU(修前 2 个节点的编排等 15 秒要 1.25 CPU 秒、1000 个节点 1.81,修后 0.016 / 0.03;真机实测);`dag status -w` 写在 ID 前后都认,编排没全部成功时退出码 2 |
| **命令策略白名单** | 默认 34 条黑名单;可选 allow-only 白名单(Relay `-policy-allow` / Agent `policy_allow`,交集语义黑名单兜底) |
| **Linux Agent** | script `lang=sh` + monitor `/proc` 全维采集;CLI 15 组运维命令平台方言化(logs/sysinfo/service/proc/net/find/config/diagnose/sync/watch/snapshot/tag 等) |
| **Secret 管理** | 凭据 TTL+一次性,不落 audit |
| **Session 录屏** | asciinema v2,可回放 |
| **可观测性** | slog + Prometheus + pprof;Agent 本地 `127.0.0.1:7781/metrics`(xfer 计数/会话/重连/uptime) |
| **Webhook 告警** | Slack / 钉钉 / 企业微信(每项可带 `slack=` / `dingtalk=` / `wecom=` / `json=` 前缀,不带按主机名认;其余地址发通用 JSON);5 事件(任务失败〔带退出码与 stderr 末尾〕/ Agent 离线〔带主机名〕/ 策略拦截 / 电源操作 / 证书撤销),`-webhooks` flag 或 `REINS_WEBHOOKS`;每个地址一条队列,钉钉 / 企业微信每 3 秒至多一条;发成功 / 失败 / 丢弃有三个计数 |
| **水平扩展** | 没有实现(`TaskStore` 接口已留,目前只有 bbolt);单 Relay + Agent 的备用 Relay 列表(`relay_urls`,各 Relay 状态不共享) |
| **智能调度** | `GET /api/scheduler/best` 按 CPU*0.4+内存*0.3+在途任务*10 选最低载 Agent;CPU/内存取 monitor 采样回流(2 分钟 TTL,过期按无数据处理) |
| **AI Agent SDK** | `client.New()` → 45+ 方法 + 流式执行 |

---

## 快速开始

Relay 主机、Windows 测试机和操作端是三个角色，不要求三台物理机器，Relay 与 CLI 可以按需共用一台主机。Agent 只安装在你拥有或获准管理的 Windows 机器上。它通过 WebSocket 主动连接 Relay，NAT 环境也无需在 Windows 测试机开放入站端口。成功标志是 Agent 在线，且远程 `hostname` 返回主机名。生产部署请按 [DEPLOYMENT.md](./DEPLOYMENT.md) 配置 TLS、中继入口和部署方式。

**1. 启动 Relay。**在已安装 Docker Compose 的主机上打开兼容 Bash 的 shell。此 HTTP 试用请使用私有测试网络，并在执行前将占位值换成唯一的临时 token。

```sh
git clone https://github.com/V-T-V/reins && cd reins
echo "REINS_TOKEN=REPLACE_WITH_A_UNIQUE_TRIAL_TOKEN" > .env
docker compose up -d        # → http://localhost:7780(内嵌 Web 控制台)
```

**2. 安装 Agent。**在获准管理的 Windows 测试机上打开 PowerShell，执行以下命令。将 `<relay-host>` 替换为此 Windows 机器可访问的 Relay 主机名或 IP。只有 Relay 就运行在这台 Windows 机器上时才用 `localhost`。安装器询问 token 时，填入 `REINS_TOKEN` 的值。

```powershell
iex (((irm 'http://<relay-host>:7780/install.ps1') -replace '^\uFEFF'))
```

**3. 在操作端验证。**从[最新 Release](https://github.com/V-T-V/reins/releases/latest)下载并解压适用于操作端系统的 `reins` CLI。将可执行文件加入 PATH，或在以下命令中使用其完整路径。将 `<relay-host>` 替换为操作端可访问的 Relay 地址，将 `<token>` 替换为 `REINS_TOKEN` 的值，将 `<agent-id>` 替换为 `agent list` 显示的 Agent ID。

```sh
reins --relay http://<relay-host>:7780 --token <token> agent list
reins --relay http://<relay-host>:7780 --token <token> task run -a <agent-id> -c "hostname"
reins --relay http://<relay-host>:7780 --token <token> monitor top -a <agent-id>
```

> 零配置:Relay 首次启动若未设 `-token` 会自动生成一个并打印;Agent 也可用 `GET /api/bootstrap` 拿到一行 PowerShell 安装命令,复制粘贴到目标机即可。Linux Agent:`./reins-agent run -relay ws://relay:7780/agent -token <token>`。

---

## 部署

| 方式 | 命令 |
|------|------|
| Linux | `./scripts/quickstart.sh server` |
| Windows | `.\scripts\quickstart.ps1` |
| Docker | `docker build -f Dockerfile.relay -t reins . && docker run -p 7780:7780 reins` |
| K8s | `helm install rmm deploy/helm/reins` |
| 服务器 | `SERVER=<your-server> ./scripts/deploy-to-server.sh` |
| Nginx 反代 | 见 `nginx-rmm.conf`(子路径部署 + TLS 终端) |

详细操作见 [DEPLOYMENT.md](./DEPLOYMENT.md)。生产建议:Nginx/Traefik 做 TLS 终端,Relay 后端;Agent 通过 `wss://` 连接。

### Agent 自更新(公网链路用 --path 引用模式)

```bash
# 标准流程:分片上传新二进制 → 引用模式推送(零内联,公网必用——内联 7MB+
# base64 单帧 WS 写在公网链路必超时)
reins file upload -a <agent> reins-agent.exe "C:\reins\slave-workspace\reins-agent-new.exe"
reins update push -a <agent> --version v1.2.3 --path "C:\reins\slave-workspace\reins-agent-new.exe"

# Agent 侧:SHA256 校验 → .bak 备份 → 两步 rename(运行中 exe 先移走再顶名,
# Windows 顶名到被映射路径必 Access denied)→ SCM 重启;健康自检失败自动回滚
```

### Linux Agent(85%)

```bash
# Linux 被控端:同一二进制,systemd 服务或前台运行
./reins-agent run -relay ws://relay:7780/agent -token <token>

# 下发 shell 脚本(lang=sh,临时文件执行+进程树管理)
reins task run -a <agent> -t script -s deploy.sh          # 本地脚本文件直传
reins -o json task run -a <agent> -t script -f payload.json

# 运维命令自动平台方言化(CLI 查询 agent os 字段选 PowerShell 或 sh):
reins sysinfo -a <agent>          # /proc+df 手拼同构 JSON
reins service list -a <agent>     # systemctl list-units
reins proc list -a <agent>        # ps --sort=-pcpu
reins logs tail -a <agent> /var/log/syslog   # tail -f
reins net ports -a <agent>        # ss -tlnp
reins monitor top -a <agent>      # /proc 全维(CPU 差分/Top 进程/NetIO 速率)
```

CI 三平台(windows/linux/darwin)编译门禁;workflow/playbook 的命令内容由作者写,方言自定义。

---

### 内网直连传输(可选,推荐内网部署开启)

Agent 配置 `xfer_listen` 后,同网段 CLI 的文件传输自动走直连(千兆线速),Relay 只做一次性票据授权;不可达自动回落中继,零配置成本。读请求体有两道边界:两次读到数据之间最多等 30 秒——停住的按数据流中断断开(已收的部分留在 .part 里供续传),一直在发的不受影响;票据不对的请求(不读请求体就应答的 401)也一样,最多等 30 秒。

```json
{ "xfer_listen": ":7783" }
```

```bash
# CLI 无需任何改动:直连优先,--no-direct 可强制走中继
reins --relay https://relay:7780 --token t file upload -a agent1 big.zip C:\data\big.zip
```

安全模型与中继一致(路径策略/per-chunk SHA256/断点续传),票据 60s 过期+路径绑定+用后即焚。

## 配置

Relay 配置优先级:**命令行 flag > 环境变量 > 默认值**。

| Flag | 环境变量 | 默认 | 说明 |
|------|----------|------|------|
| `-addr` | `REINS_RELAY_ADDR` | `:7780` | HTTP 监听地址 |
| `-token` | `REINS_RELAY_TOKEN` | (自动生成) | Agent/Console 鉴权 token;空则不校验 |
| `-dev` | `REINS_RELAY_DEV` | off | 开发模式(详细日志、放宽校验) |
| `-mtls` | `REINS_RELAY_MTLS` | off | 启用 mTLS(需内置 CA + Agent 客户端证书) |
| `-tls-cert` | `REINS_RELAY_TLS_CERT` | — | Relay TLS 证书文件 |
| `-tls-key` | `REINS_RELAY_TLS_KEY` | — | Relay TLS 私钥文件 |
| `-external-url` | `REINS_EXTERNAL_URL` | — | 外部访问地址(经反代/TLS 终端时用),如 `https://host/rmm` |
| `-policy-allow` | `REINS_POLICY_ALLOW` | (黑名单模式) | 命令白名单(逗号分隔正则);非空则 allow-only |
| `-webhooks` | `REINS_WEBHOOKS` | — | Webhook 告警地址(逗号分隔;每项可带 `slack=` / `dingtalk=` / `wecom=` / `json=` 前缀,不带按主机名认;写坏的启动时点名并忽略) |

配置校验(`Config.Validate()`):`addr` 不能为空;mTLS 模式必须配证书;token 长度建议 ≥8。

CLI 全局 flag:`--relay`(默认 `http://127.0.0.1:7780`)、`--token`、`--output text|json`、`--insecure`(跳过自签证书校验)、`--cacert`。

### CLI 的 JSON 输出(`-o json` / `--output json` / `REINS_OUTPUT=json`)

- **stdout 上只有 JSON。**每个命令成功时在 stdout 上给恰好一份 JSON 文档;给人看的文字(横幅 / 提示 / 进度 / 表格)走 stderr——`reins -o json … | jq`、`| ConvertFrom-Json` 直接接得上。命令失败时 stdout 为空,错误照旧在 stderr、退出码照旧。`help` / 用法在 JSON 模式下也走 stderr。
- `events`、`monitor` 是**一行一份**的 JSON 流。
- 「在 Agent 上跑一段脚本、看它输出什么」的命令(`service list`、`proc list`、`net ping/dns/trace/ports`、`find *`、`config get/diff`、`logs read/list/search`、`watch check`)给 `{stdout, stderr, exit_code, success}`;脚本自己出 JSON 的(`sysinfo`、`snapshot take`)原样给。
- `file upload / download` 给传输结局(`direction / mode / bytes / sha256_verified`);`deploy run`、`workflow run` 给逐步的结局;`snapshot diff` 给 `{added, removed}`。
- stdout 是**数据本身**的命令不变:`file download … -`、`task stream`(同 `-q`,结果摘要在 stderr)、`logs tail`、`inventory --format csv`、`completion`。
- 清单类命令的**输出顺序是确定的**：Agent 按 ID 升序(`agent list`、`inventory`、`tag list`、`topology`、`GET /api/agents`、`batch status` / `batch watch`),每台的 `capabilities` 与标签按名字排序，`history` 的三段统计按名字排序，`diagnose` 的每台结果块按 Agent ID 排序。
- `workflow run`、`deploy run` 里的 `${var}` 都是**单遍替换**：变量值里再出现 `${…}` 不会继续展开。

---

## 安全与负责任使用

| 层 | 机制 |
|----|------|
| **传输** | 反向 WS(wss://)+ mTLS 双向认证 + 内置 CA + CRL 吊销 |
| **鉴权** | 单凭据或多凭据列表(`tenant:role:secret`);身份取 Relay 配置条目,Bearer 与 cookie 同一道闸;空 token 配置 = 不校验(仅 dev) |
| **授权** | RBAC 三角色(admin/operator/viewer);`viewer` 默认拒绝、只读,admin-only 操作无旁路端点 |
| **命令策略** | 黑名单拦截高危命令(Format-Volume 等),批量/DAG 路径同样校验;可选 allow-only 白名单(交集语义) |
| **审计** | hash chain 防篡改 + 异步落盘 + SIEM 导出(CEF/Syslog) |
| **Secret** | 引用式凭据(TTL + 一次性),不落 audit |
| **隔离** | Agent 归属 = **注册它时所用的凭据**(Relay 维护并持久化;Agent 自报的标签不参与鉴权);任务、批量、DAG、shell、传输、审计、事件流、Secret、脚本库、cron 均按归属校验 |

> 深度防御:黑名单为 best-effort(可绕过),Agent 侧二次校验兜底;需要收紧时启用白名单——
> Relay `-policy-allow '^Get-Service,^node '`(或 `REINS_POLICY_ALLOW` env,逗号分隔正则)、
> Agent config `policy_allow: ["^systemctl status"]`。白名单非空时命令必须命中其一且不碰黑名单。

**负责任使用**:reins 用于管理**你自己拥有或获得书面授权管理**的设备。未经授权使用违反许可证,且在任何司法辖区很可能违法。本项目的安全设计(出站连接、每设备证书可吊销、防篡改审计链)正是为了满足企业对"经批准的远程运维工具"(CISA AA23-025A 建议的 approved-RMM allowlist 场景)的管控要求。

**杀软误报**:远程运维 Agent 的行为特征(服务持久化+命令执行)与安全引擎的风险模型天然重叠,少量引擎报毒是本品类常态(MeshCentral/TacticalRMM/RustDesk 同样如此)。处置方法见 [docs/antivirus.md](./docs/antivirus.md);每个 Release 附 SHA256 清单,请认官方哈希。漏洞报告见 [SECURITY.md](./SECURITY.md)。

---

## 多租户与 RBAC

token 格式(向后兼容):

| 格式 | 含义 |
|------|------|
| `secret123` | 旧格式,无租户,全权限(admin) |
| `tenant:role:secret` | 租户隔离 + 角色,如 `acme:operator:s3cr3t` |
| `:admin:s1,acme:operator:s2,...` | **多凭据列表**(逗号分隔):每条都必须写全 `[:tenant:]role:secret`,全局 admin 写 `:admin:secret`;列表里的裸 secret 会被拒绝 |

**角色**:
- `admin` — 全权限(默认,旧 token 等效)。`tenant:admin:s` 是**租户级** admin:admin 动作只对自己租户内的对象有效,写不了全 Relay 共享的更新仓库
- `operator` — 可下发任务/管理 Agent,不可 revoke/电源/自更新/管理 secret/签发注册令牌
- `viewer` — 只读(查看 agents/tasks/metrics,可提交 `monitor` 任务);其余端点默认拒绝,且**不能接入 Agent 通道**
- 无租户的 `:operator:s` / `:viewer:s` 不受支持(启动即报错):全局范围只保留 `:admin:s`

**组织(Organization)**:每个租户一个组织实体,含名称、Agent 配额(`Quota`,0=不限)、启停(`Enabled`,禁用后该租户所有操作被拒;目前没有运行期禁用的 HTTP 接口,停用租户请移除其凭据并重启)。

**身份绑定**:凭据认证只看 secret,租户与角色一律取 Relay 配置里那条凭据的值。持有 acme secret 的人无论出示 `acme:operator:<secret>`、裸 `<secret>` 还是伪造 `x:admin:<secret>`,身份都是 acme/operator——省略或伪造前缀不会提权。secret 为空的条目、列表里含冒号的 secret 在启动时直接拒绝。

**隔离规则**:每个 `agent_id` 在**首次注册**时落归属绑定并持久化——租户凭据注册的归该租户,全局 admin 凭据 / 部署 Token / 仅证书注册的归 admin 域(且三者互不通用)。此后只有同一身份能再注册这个 ID:其它租户、部署 Token 不能顶替租户的 Agent,租户凭据也不能"认领" admin 域已接入的 Agent。全局 admin 凭据不受绑定约束,但不能顶掉在线的非 admin 连接;绑定可由全局 admin 经 `GET /api/agents/bindings` / `POST /api/agents/unbind` 查看与解除。Agent 回传的任务结果只接受目标为本 Agent 的任务;未注册的连接发的帧一律丢弃。

**一个 Relay 就是一个信任域。** 租户隔离隔开的是同一 Relay 上持凭据的用户之间;客户之间、不同密级的部门之间需要硬隔离时,请**分别部署 Relay**。完整的信任模型与已知边界见 [SECURITY.md](./SECURITY.md)。

**可配置策略**:`RolePolicy` 可在启动时从配置注入角色→action 映射,也可运行期 `GrantRole` 动态加权限(替代硬编码)。

---

## 批量任务分发

一对多任务下发 + 结果聚合 + 失败重试 + 实时进度(`relay/batchdispatch.go`)。

**异步端点(推荐,公网/大规模)**:

```bash
# 提交异步批次(202 返回 batch_id,带指数退避重试)
curl -X POST $RELAY/api/batch -H "Authorization: Bearer $TOKEN"   -d '{"tag":"env=prod","type":"powershell","payload":{"command":"Get-Date"},"max_retries":2}'

# 进度快照(轮询):total/succeeded/failed/percent/eta/各目标状态机
curl $RELAY/api/batch/<batch_id> -H "Authorization: Bearer $TOKEN"

# SSE 实时进度(每秒一帧,终态发 done 事件)
curl -N $RELAY/api/batch/<batch_id>/progress -H "Authorization: Bearer $TOKEN"

# CLI 等价
reins batch start --tag env=prod -c "Get-Date" --retries 2
reins batch watch <batch_id>          # 实时跟踪到终态(各台机器都跑完;有目标失败时退出码 2)
```

批次的 `succeeded / failed / success_rate` 数的是任务的**执行结果**:投递成功的目标先进 `executing`(在跑),Agent 把结果送回来才定成败;每个目标都有了结局 `status` 才是 `finished`(SSE 才发 `done`)。投递失败、执行失败、被取消、超时没有结果都算 `failed`,原因在 `states[].Error`。等待上限是 2 × 任务超时 + 30 秒。

**同步端点(轻量场景)**:`POST /api/tasks/batch`
```json
{"tag": "env=prod", "type": "powershell", "payload": {...}, "timeout": 30}
```
按标签匹配在线 Agent,并行投递,返回 `{dispatched, offline, task_ids}`。

**BatchDispatcher(增强 API)**:

| 能力 | 说明 |
|------|------|
| 一对多分发 | 并发投递所有目标,`dispatchFn` 抽象便于注入 mock |
| 结果聚合 | `BatchResult` 含每目标成功/失败/输出,`SuccessRate()`/`Succeeded()`/`Failed()` |
| 指数退避重试 | 失败目标按 `100ms * 2^n`(封顶 1s)重投,`MaxRetries` 可配 |
| 幂等 | 已成功目标不重投;taskID 含 `batchID-agentID-attempt` 去重 |
| 实时进度 | `BatchProgress` 线程安全快照:`Total/Dispatched/Succeeded/Failed/Pending/Percent/ETA` |

**进度状态机**:`pending → running → (succeeded | failed)`,重试时 `failed → running → ...`。

### DAG 编排核心(internal/dagflow)

批量分发解决"一批 Agent 同时跑一个任务";多阶段运维流程(备份 → 升级 → 健康检查 → 失败回滚)需要**依赖编排**——`internal/dagflow` 提供纯逻辑、零依赖、确定性可测的 DAG 调度核心:

```go
g := &dagflow.Graph{
    MaxConcurrency: 3,
    Nodes: []dagflow.Node{
        {ID: "backup"},
        {ID: "upgrade", Deps: []string{"backup"}},
        {ID: "health",  Deps: []string{"upgrade"}},
        {ID: "alert",   Deps: []string{"upgrade"}, ContinueOnError: true}, // 上游失败也照跑
    },
}
if err := g.Validate(); err != nil { /* 环/悬空依赖/自依赖,报错点名肇事节点 */ }
res := g.Run(ctx) // res.Nodes 逐节点 succeeded/failed/skipped + res.StartOrder
```

| 能力 | 语义 |
|------|------|
| 图校验 | 重复 ID/悬空依赖/自依赖/重复依赖/Kahn 判环,环上节点点名报告 |
| 并发上限 | 就绪集合按 ID 字典序取前 `MaxConcurrency` 个启动;`<=0` 串行 |
| 失败级联 | 节点失败后传递下游整枝 `skipped`(从未启动),防半升级状态继续跑 |
| 软依赖 | 节点标 `ContinueOnError` = 自身依赖全部软化:上游成败不限,但仍须等其终态(拓扑顺序保留) |
| 确定性 | 串行模式启动序列完全可复现(同输入同序列);并发模式每轮派发批内按 ID 序 |
| 取消语义 | ctx 取消:未启动节点按 `skipped` 收尾;带环非法图不死锁不 panic |

**REST / CLI 接入**:

```bash
# 提交编排(先 Validate,非法图 400;202 返回 dag_id)
curl -X POST $RELAY/api/dag -H "Authorization: Bearer $TOKEN" -d '{
  "name":"upgrade-flow","max_concurrency":2,"nodes":[
    {"id":"backup","tag":"env=prod","type":"powershell","payload":{"command":"backup.ps1"},"timeout":60},
    {"id":"upgrade","deps":["backup"],"tag":"env=prod","type":"powershell","payload":{"command":"upgrade.ps1"}},
    {"id":"alert","deps":["upgrade"],"agent_id":"ops-1","type":"powershell","payload":{"command":"notify"},"continue_on_error":true}
  ]}'

# 状态快照:逐节点 running/succeeded/failed/skipped + err + task_ids + start_order
curl $RELAY/api/dag/<dag_id> -H "Authorization: Bearer $TOKEN"

# CLI 等价
reins dag apply -f flow.json -concurrency 2
reins dag status <dag_id> -w       # -w 轮询到终态(-w 写在 ID 前后都认;编排没全部成功——有节点失败或被跳过——时退出码 2)
reins dag list
```

节点执行体复用既有任务链路(agent_id 直指或 tag 扇出 → store 持久化 + WS 投递 → 轮询任务终态);失败节点下游由调度核心级联跳过(**零任务投递**);提交期逐节点过命令策略校验(高危命令 403),全程审计。

---

## 文件传输

大文件传输走**并发分片 + 断点续传**,经 nginx 反代不再依赖单连接超时,跨 NAT 稳定可靠。

### 能力概览

| 特性 | 说明 |
|------|------|
| 并发分片 | `>50MB` 自动切 10MB/片 × 4 路并发(可调),重叠 RTT 提速 |
| 断点续传 | 中断重跑自动跳过已传分片——按内容认:上传时文件名、大小、每片 SHA256 都与本地那一段一致才跳过;下载时目标文件旁的 `<目标>.ftpart.json` 记着远端文件的大小 / 哈希 / 分片大小,对得上才接着用,对不上整个重下 |
| 流式低内存 | SectionReader 边读边传,每 worker ~64KB(非整片缓冲) |
| SHA256 三层校验 | ① per-chunk:每片 hash 随 query 下发,Agent 收完单片立即比对,损坏当场失败重传 ② Agent 算 hash 回传 + CLI 本地比对 ③ 合并后整文件校验(磁盘位腐烂兜底)——两头的合并都是**核对通过才顶替目标文件**,对不上时目标位置原有的文件不动 |
| 进度 ETA | 瞬时速率(滑动窗口)+ 剩余时间预估 |
| path 互斥 | 同 path 并发上传自动拒绝(防双写 `.part` 致 SHA256 不匹配) |
| 失败即停 | 某一片重试耗尽就整次报错:这一片的错原样上报,后面的片不再传、不下发合并,也不为最后一次失败再等一个退避;Agent 明确拒绝(路径被策略拦截 / 要下载的文件不存在)时不重试、直连那头拒绝了也不再问中继,退出码 5 / 4(与整文件传输一致) |
| 已满快路径 | 带期望摘要的上传(`.part` 已满)直接 rename + complete,不等 sender 跳字节;**不带摘要的上传不续传**——网页控制台、管道上传(`file upload … -`)、SDK 拿不可定位的 reader 上传时,目标机上已有的 `.part` 丢掉、从头收(修前会接在旧文件的半截后面,或把等大的旧文件当成品) |
| 孤儿分片 sweep | Agent 每 30 分钟清一次 2 小时没有新分片开始的残留分片——同一次上传还在进行的不算;只认分片的命名与 Agent 自己写的 `.part`,用户自己的文件不碰 |
| 整文件下载的完整性 | 不超过 50MB 的文件(以及查不到远端大小的下载)走整文件下载:Relay 没传完不让应答正常收尾(客户端读到的是错误,不是「读完了」),应答头带 `X-Xfer-Size`;CLI 先写 `<目标>.dlpart`、长度对上才改名顶替目标文件——下不完时原来的文件不动;管道模式(`<local>` 写 `-`)的 stdout 里只有文件内容 |
| 放弃即收尾 | Relay 中途放弃一次传输(续传跳字节失败、等 Agent ready 超时、等 ready 时客户端走了、数据帧送不到 Agent)时给 Agent 发取消:会话当场收掉,同一个文件马上重传不会被「路径被占用」挡住(修前会话要等约 2 分钟的空闲清扫);下载等 ready 时客户端走了,Relay 不再干等到超时。回给客户端的应答不变 |
| 哈希检查点 | 带期望摘要的上传每写满 64MiB 把哈希的中间状态存到 `<目标>.part.hashck`;续传时只补算检查点之后的那一截(修前每次续传把整个半截重算一遍——半截大到算不完 30 秒就永远续不上,再大 Agent 还可能断线重连);旧版本留下的半截第一次续传仍要整个算一遍,第二次起只补算尾巴;检查点跟着 `.part` 走,上传结束、校验失败、取消时一起删 |
| 隧道拨号不占读循环 | 开隧道的拨号在自己的协程里跑(修前跑在读循环里——目标不通时拨号要等满 10 秒,这期间该 Agent 上别的隧道、任务、文件传输全排队;真机上另一条可达的隧道等了 8.42 秒、一条 echo 任务 9.47 秒);拨号期间收到关闭或断线,拨出来的连接直接丢;Relay 等不到 ready 或客户端中途走了会通知 Agent 关隧道;Relay 等隧道 ready 的上限 10 → 15 秒,目标不通时拿到的是 Agent 给的原因(`accepted:false`「dial 失败: …」)而不是 504 |
| 隧道断开的通知 | 隧道在 Agent 那头断掉(远端关了连接、写远端失败)时 Agent 发 `tunnel_close` 给 Relay(修前只在本机关会话,Relay 不知道——轮询流一直挂着,之后往这条隧道 POST 数据照样回 `sent:true`);Relay 的轮询流立刻结束,转发途中的数据请求停下并回 404、带上已转交的字节数;CLI `tunnel -L` 把「对端已关闭」传给本地程序(轮询流结束就半关本地连接;轮询不是 200 时 Relay 的错误体不会混进本地程序收到的数据) |
| 隧道写远端不占读循环 | Agent 收到隧道数据后先排进这条隧道的发送队列(最多 8MiB)、由它自己的写协程写远端,读循环立刻回去收下一条消息(修前在读循环里同步写:目标暂时不读时最长卡 10 秒,这个 Agent 上别的隧道、任务全排队;实测往不读数据的目标灌 4MiB,期间一条任务 10.2 秒 → 0.62 秒)。队列满了还是要等(没有流控时的背压);一块数据 10 秒写不出去照旧关隧道 |
| 上传初始化不占读循环 | Agent 收到 file_xfer_init 后占住 transferID 就返回,准备文件(续传时重算半截的哈希、.part 已满的快路径)放到自己的协程里,做完再回 ready(修前在读循环里同步做:重算多久读循环卡多久,这个 Agent 上别的隧道、任务全排队;实测 4GiB 没有检查点的半截,重算开始后连发三条任务,修前第一条 4.57 ~ 5.02 秒 → 修后三条都在 0.88 ~ 1.18 秒)。初始化期间取消 / 中断先到:做完再办、不回 ready;断线:算到当前一块就收手、什么都不登记;直连的初始化不跟着控制通道作废 |
| 路径占用只属于上传 | 同一条路径上的上传互斥(第二次被拒,409);下载不占路径,下载退出也不会放掉正在进行的上传的占用;控制通道重连不会把直连下载的路径当成占用(修前下载一退出,同一路径的第二次上传就被接受、还被当成第一次的续传,两个会话往同一个 .part 里接着写;真机实测) |
| 上传互斥按文件算 | 同一条路径上的上传互斥按解析出来的文件算(绝对路径 + 符号链接 + Windows 的目录联接 + 统一小写 + 去掉长路径前缀):大小写不同、经由符号链接 / 目录联接的另一种写法不再绕过(修前会被接受、还被当成第一次的续传,两个会话往同一个 .part 里接着写;真机实测);8.3 短名、映射盘符对 UNC 路径不处理 |
| 下载的本地互斥 | 两个 CLI 同时往同一个本地文件下载,第二个立刻被拒(退出码 1,说得出是谁拿着);整文件 / 分片 / 直连回落中继拿同一把锁(`<目标>.reins-dl.lock`);持有者被 Ctrl+C / 杀掉之后,下一次按「进程不在了」直接接管(修前两边共写分片和 .dlpart,一边报分片大小不匹配或拼出坏文件;真机实测)。只管 CLI 自己,SDK 不在此列 |
| 死连接 watchdog | 半开连接(NAT 超时)2×心跳无收包则强制重连,秒级恢复 |
| 能力协商 | 分片下载需 Agent `xfer_offset` 能力,旧 Agent 显式拒绝 |

### 用法

```bash
# 上传(大文件自动分片)
reins file upload -a <agent> <local> <remote>
reins file upload -a <agent> --concurrency 8 --chunk-size 20M --chunk-retry 5 <local> <remote>

# 下载(大文件自动分片)
reins file download -a <agent> <remote> <local>
reins file download -a <agent> --concurrency 8 <remote> <local>

# 下载到 stdout(管道;stdout 里只有文件内容,提示走 stderr,没下完退出码非 0)
reins file download -a <agent> <remote> - > local.bin
```

| flag | 默认 | 说明 |
|------|------|------|
| `--concurrency` | 4 | 并发上传/下载路数 |
| `--chunk-size` | 10M | 每片大小(上限 128M,防 OOM) |
| `--chunk-retry` | 3 | 每片失败重试次数(指数退避 1s/2s/4s) |

### 实测性能

| 场景 | 文件 | 速率 | 说明 |
|------|------|------|------|
| 本机(loopback) | 500MB | ~30 MB/s | 磁盘瓶颈,并发无明显优势(RTT≈0) |
| 跨网络(家庭上行) | 1GB | ~0.54 MB/s | 带宽硬瓶颈,并发提速 ~22% |

> 注:并发收益在**高延迟链路**(卫星/跨境/移动网络)最明显;家庭上行带宽瓶颈下收益有限。

---

## API

40+ REST 端点(`relay/router.go`),完整契约见 [deploy/openapi.yaml](./deploy/openapi.yaml)。分类:

| 类别 | 代表端点 |
|------|----------|
| 任务 | `POST /api/tasks`、`GET /api/tasks/:id`、`POST /api/tasks/batch`、`POST /api/tasks/:id/cancel` |
| Agent | `GET /api/agents`、`GET /api/bootstrap`、`POST /api/agents/revoke` |
| 批量/编排 | `POST /api/batch`(异步+SSE 进度)、`POST /api/dag`(DAG 编排) |
| 文件 | `POST /api/transfer/upload`、`GET /api/transfer/download` |
| 监控 | `GET /api/sysinfo/:agent`、`GET /api/snapshot/:agent` |
| 事件 | `GET /api/events`(SSE:agent上线/任务结果/策略拦截) |
| 安全 | `GET /api/audit`、`GET /api/audit/export`、`POST /api/power` |
| 运维 | `GET /metrics`(Prometheus)、`GET /debug/pprof/*` |

---

## 项目规则门禁(.reins/rules.md)

被部署项目可在**项目根**放 `.reins/rules.md` 写定制运维规则——AI/自动化用 reins 操作该项目前必须先加载规则并遵守。规则随项目仓库走,部署同步到远端。

### 规则文件示例

```markdown
# loan-kiosk-platform 运维规则

1. 勿在营业时段(9:00-18:00)杀壳进程 YxLoan.exe——用户可能正在使用
2. 部署镜像同步必须排除 runtime/ node_modules/ .env(远端运行态数据)
3. 重启壳用 Register-ScheduledTask(-LogonType Interactive 落桌面会话),
   不要用 schtasks /create(被命令策略拦截)
4. 健康检查 http://localhost:3100/health 连续 3 次通过才算部署成功
5. 中文关键词经命令传输会乱码,用 [char]0x8D39 构造
```

### 工作流(AI 视角)

```bash
# ① 加载规则:读全文 + 自动缓存 ack(规则内容指纹)
reins rules read -a agent-xxx            # 自动发现全部规则
reins rules read -a agent-xxx -p D:\proj # 只读指定项目

# ② 操作:task run / exec / deploy 自动携带缓存的 ack
reins task run -a agent-xxx -c "..."     # 上一步的 ack 已自动附上

# ③ 规则变更 → 旧 ack 失效,任务被拒并指引重新 read(强制读新规则)
```

### 机制分层

| 层 | 行为 | 生效条件 |
|----|------|----------|
| 软提醒 | CLI 当前目录有 `.reins/rules.md` 时,变更类命令把规则全文打印到 stderr(AI 上下文可见)并以本地指纹为 ack | 始终(本地模式) |
| 硬门禁 | Agent 拒绝无 ack / 过期 ack 的变更类任务(powershell/script/browse/guiclick/update/power),拒绝信息不回显指纹(防跳过阅读直接重放) | agent 配置 `rules_gate: true` |

- ack 语义:规则内容 SHA256 前 16 hex。多项目时接受组合指纹或任一单项目指纹
- 发现范围:`allowed_roots` + `workspace`(深度 2),30s 缓存——规则文件改了半分钟内生效
- 豁免:`file`(读规则必经)/`screenshot`/`monitor`(只读观测)
- 已知边界:`sync`/`file upload` 走流式传输通道(非任务协议),不在门禁内;`task batch`/tag 批量路径暂不携带 ack

### 一行命令部署模板

```bash
reins deploy init myapp                       # basic: 上传→停→启→健康检查
reins deploy init myapp --template zip-node   # zip 包→镜像同步(排除表)→npm→重启计划任务→健康检查
```

---

## AI Agent 接入

```go
import "github.com/V-T-V/reins/client"

c := client.New("https://relay:7780", "token")

// 发现工具(30+ 个)
tools, _ := c.ListTools()

// 执行命令
stdout, _ := c.RunCommand("agent-1", "Get-Date", 10)

// 流式执行(实时 stdout)
result, _ := c.StreamCommand(ctx, "agent-1", "ping 8.8.8.8", 30, func(event string, data json.RawMessage) {
    fmt.Println(event, string(data))
})

// 系统体检
info, _ := c.Sysinfo("agent-1")
```

`RunCommand` / `StreamCommand` / `Sysinfo` 按目标 Agent 的平台选 shell——Windows 走 PowerShell,Linux / macOS 走 `sh`(命令按目标 Agent 的 shell 语法写),混合机群上同一个调用都能用。错误带 Relay 的原因(策略 / 标签白名单 / 租户),不只是一个 HTTP 状态码;`Files().Upload` 带大小与 SHA256,Agent 落盘后核对。

### MCP Server(AI 客户端原生接入)

`reins-mcp`(每个 Release 附带)把同样的运维能力暴露为 [Model Context Protocol](https://modelcontextprotocol.io) stdio 服务——纯标准库零新依赖。Claude Desktop / Cursor / 任何 MCP 客户端:

```json
{
  "mcpServers": {
    "reins": {
      "command": "reins-mcp",
      "env": { "REINS_RELAY": "http://your-server:7780", "REINS_TOKEN": "your-token" }
    }
  }
}
```

16 个 curated 工具(`reins_run_command`/`reins_list_agents`/`reins_batch_run`/`reins_power`/cron 族(含启用 / 禁用)…),全部带 JSON Schema 输入描述——[上文的 AI Agent 快速接入](#ai-agent-快速接入)走的就是这条路。完整工具清单与各客户端配置见 [docs/mcp.md](./docs/mcp.md);TypeScript 参考实现见 [V-T-V/reins-mcp](https://github.com/V-T-V/reins-mcp)。规则门禁与客户端无关——MCP、SDK、CLI 走的都是执行层同一道闸。工具参数先在服务器里校验:缺必填项、数值超出范围会直接回 `isError` 并点名是哪个参数,不会向 Relay 发请求。

---

## 指标

| 项目 | 数值 |
|------|------|
| Go 文件 | 489 |
| 代码行 | 45,700+(非测试 .go,`wc -l`,2026-12-31 实测) |
| CLI 命令 | 50+ |
| API 端点 | 40+(OpenAPI 全量契约) |
| SDK 方法 | 45+ |
| 测试用例 | 1524(`^func Test` 全仓口径,2026-12-31) |
| 基准测试 | 39 |
| 任务类型 | 9 |
| CI | build + `go test -race` + golangci + 三平台编译门禁 |

### 诚实的边界

- **Windows Agent 一等公民**;Linux Agent 覆盖 script/monitor + 15 组方言化运维命令(约 85%)——已在 Ubuntu 24.04/WSL2 实测全链路(linux relay+agent+sh 脚本执行+方言化 sysinfo,Windows CLI 跨系统操作)。
- **单 Relay 是目前唯一的部署形态**:多 Relay 之间共享状态(Redis 后端、事件联邦)没有实现;Agent 的 `relay_urls` 只是连不上时改连下一个 Relay,两边状态各管各的。单 Relay 的实际上限没有压测数据。
- **租户隔离不是硬边界**:同一 Relay 上的所有租户共用一个进程、一套命令策略与一个版本仓库,Relay 运维方对一切有权限。客户之间或不同密级之间请分别部署 Relay。
- **大小上限是写死的常量,不是配置项**:任务体序列化后超过 16 MiB 的,所有入口都回 413,不排队;Agent 的结果里 stdout、stderr 各最多留开头 8 MiB,带 `truncated` / `stdout_bytes` / `stderr_bytes` 与末尾一行说明,结果帧不超过 24 MiB(放不进一帧的结构化数据会放弃、任务结果改成失败并说明原因);定时规则的请求体上限 1 MiB;读 JSON 请求体的 20 个入口读之前就限——小请求 1 MiB、任务类 17 MiB(16 ~ 17 MiB 之间照旧走任务体那道闸)、编排 64 MiB、注册 / 续签 64 KiB,超过的回 413 并记审计 `request_oversized`,请求体不解码。只管读多少,「等多久」管的是两次读到数据之间——最多 30 秒,到点回 408 并关掉连接(一直在发的不受影响);不读请求体就应答的入口(401/404/413)也一样,net/http 替读剩下那一段的超时同样有上限;更新包上限 512 MiB(Content-Length 超了不读就拒)。大脚本、大文件请走文件传输,落到 Agent 上再执行。升级之前的 Agent / Relay 遇到超大帧还是会断连接——两端都要升级。
- **Secret 是「存」,不是「注入」**:`POST /api/secrets` 把值存在 Relay 内存里、给一个 `sec_…` 的 ref(默认 1 小时过期,不给 `one_time:false` 就是一次性)。任务 payload 里的 `secret_ref` 没有任何环节会替换——Relay、Agent 都不做这一步,存进去的凭据只能用 `GET /api/secrets/{ref}` 显式取。脚本库(`POST /api/scripts`)同理是「存」不是「沙箱」:名字要在哪个平台上都建得出来(不含 Windows 设备名、冒号、结尾的点或空格、控制字符——否则 400),单个脚本上限 8 MiB、Secret 的请求体上限 64 KiB(超过 413)。
- **Webhook 告警是尽力而为**:`-webhooks` / `REINS_WEBHOOKS` 的每一项可以带 `slack=` / `dingtalk=` / `wecom=` / `json=` 前缀,不带前缀按主机名认(`hooks.slack.com` / `oapi.dingtalk.com` / `qyapi.weixin.qq.com`),其余地址发通用 JSON。没发成功(HTTP ≥ 400、连不上、钉钉 / 企业微信 errcode ≠ 0)记进 `webhook_failed_total`(`/api/metrics` 与 `/metrics` 都有),每个地址每分钟至多一条 WARN;不重试。每个地址一条队列(1024 条,满了丢最旧);钉钉 / 企业微信地址每 3 秒至多一条——积压的告警晚到,不丢。请求没有签名,也没有「Agent 恢复上线」事件。任务失败告警带退出码与 stderr 的末尾 500 字节——任务输出里别放敏感信息。
- 命令黑名单是 best-effort 设计;严格环境请启用 allow-only 白名单(Relay `-policy-allow` + Agent `policy_allow`)。
- **Web 控制台界面只有中文**:标签、按钮与提示文案未做本地化,CLI 输出也有部分是中文。

---

## 文档
- [部署指南](./DEPLOYMENT.md)
- [性能基线](./BENCHMARK.md)
- [API 文档](./deploy/openapi.yaml)
- [架构详解](./AGENTS.md)
- [杀软误报处置](./docs/antivirus.md)
- [安全策略与漏洞报告](./SECURITY.md)
- [更新日志](./CHANGELOG.md)

## 参与贡献

Issue 与 PR 欢迎,见 [CONTRIBUTING.md](./CONTRIBUTING.md)。月度发版节奏。

## ⭐ 给个 Star

如果 Reins 帮你搞定了 NAT 后的机器运维,或让你的 AI 代理安全地操作真实机器——欢迎 [★ 点个 Star](https://github.com/V-T-V/reins/stargazers)。Star 是别人找到这个项目的途径,也是我们继续投入的信号。

## 📜 License: MIT
