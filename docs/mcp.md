# Reins MCP Server 接入指南

> **另见**：TypeScript 参考实现（npm 可安装、Claude/Cursor 生态入口）——见 [github.com/V-T-V/reins-mcp](https://github.com/V-T-V/reins-mcp)。

`reins-mcp` 把 Reins 的远程运维能力暴露为 [Model Context Protocol](https://modelcontextprotocol.io) 工具(16 个,带 JSON Schema 输入描述),让 Claude Desktop、Cursor、ZCode 等支持 MCP 的 AI 客户端**原生驱动远程舰队**——不是解析 CLI 文本,是标准工具调用协议。

## 安装

从 [Releases](https://github.com/V-T-V/reins/releases) 下载对应平台的 `reins-mcp`(六平台齐备),放进 PATH;或源码构建:

```bash
go install github.com/V-T-V/reins/cmd/reins-mcp@latest
```

**Claude Desktop 一键安装（MCPB）**：带 `.mcpb` 附件的 Release 里有 `reins-mcp-<版本>-<x64|arm64>.mcpb`。按 CPU 架构选一个双击，客户端会让你填 Relay 地址和一条凭据，不用手改配置文件。包里是 win32 / linux / darwin 三份预编译的 `reins-mcp`；构建与格式见 `scripts/build-mcpb.sh`，进官方 Registry 的发布步骤见文末。

## 配置

环境变量(与 CLI 同名):`REINS_RELAY`(默认 `http://127.0.0.1:7780`)、`REINS_TOKEN`。

### Claude Desktop

配置文件路径:Windows `%APPDATA%\Claude\claude_desktop_config.json`,macOS `~/Library/Application Support/Claude/claude_desktop_config.json`

```json
{
  "mcpServers": {
    "reins": {
      "command": "reins-mcp",
      "env": {
        "REINS_RELAY": "http://your-server:7780",
        "REINS_TOKEN": "your-token"
      }
    }
  }
}
```

### Cursor / 通用 MCP 客户端

`.cursor/mcp.json`(或等价的客户端配置)同构:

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

## Docker

`Dockerfile.mcp` 把 `reins-mcp` 打成最小镜像(纯静态二进制 + Alpine,以非 root 运行,自身不监听端口):

```bash
# 版本号默认注入 dev;要带上发版号就传构建参数(.git 不进构建上下文,Dockerfile 里取不到)。
# 下面是多行写法(bash / zsh);PowerShell 与 cmd 不认 `\` 续行和 $(...),用再往下的单行写法
docker build -f Dockerfile.mcp \
  --build-arg REINS_MCP_VERSION="$(git describe --tags --always --dirty)" \
  -t reins-mcp:latest .
docker run -i --rm \
  -e REINS_RELAY=http://host.docker.internal:7780 \
  -e REINS_TOKEN=your-token \
  reins-mcp:latest
```

PowerShell:

```powershell
docker build -f Dockerfile.mcp --build-arg REINS_MCP_VERSION="$(git describe --tags --always --dirty)" -t reins-mcp:latest .
```

cmd(不支持 `$(...)`,版本号直接写;不传则默认 `dev`):

```bat
docker build -f Dockerfile.mcp --build-arg REINS_MCP_VERSION=v5.0.0 -t reins-mcp:latest .
```

- **必须带 `-i`**:stdout 是 MCP 协议通道,`-d` / `-t` 都会让它失效。
- 容器里的 `127.0.0.1` 指容器自己。Relay 在宿主机上时用 `host.docker.internal`(Linux 需加 `--add-host=host.docker.internal:host-gateway`);在同一个 compose 网络里时用服务名。
- 不配 `REINS_RELAY` 也能启动并响应 `initialize` 与 `tools/list` / `resources/list` / `prompts/list` / `resources/templates/list`——MCP 目录站点收录时的 introspection 检查通常要求服务在没有任何配置、往往也没有网络的环境里应答这些请求。CI 的 `docker-mcp` 任务会真的构建镜像并在无网络下跑一遍(输入与断言见 `e2e/mcp-image/`)。
- 镜像的平台跟随构建目标:构建阶段跑在构建主机的架构上(`--platform=$BUILDPLATFORM`),交叉编译目标由 `TARGETOS` / `TARGETARCH` 决定,所以标签与二进制一致(需要 BuildKit,Docker 23+ 默认启用;`docker buildx build --platform linux/arm64 …` 可直接出 arm64 镜像)。

在 MCP 客户端里直接用容器(`-e NAME` 不带值时从客户端提供的环境继承,凭据不出现在参数列表里):

```json
{
  "mcpServers": {
    "reins": {
      "command": "docker",
      "args": ["run", "-i", "--rm", "-e", "REINS_RELAY", "-e", "REINS_TOKEN", "reins-mcp:latest"],
      "env": { "REINS_RELAY": "http://host.docker.internal:7780", "REINS_TOKEN": "your-token" }
    }
  }
}
```

## 可用工具(16)

| 工具 | 说明 |
|---|---|
| `reins_list_agents` | 列出在线 Agent(id/主机名/系统/能力)——其他工具的 agent_id 从这取 |
| `reins_status` | Relay 健康状态 |
| `reins_run_command` | 远程执行命令并返回 stdout、stderr 与退出码。任务类型按 Agent 的平台自动选:Windows 走 Windows PowerShell 5.1(不是 PowerShell 7),Linux / macOS 走 sh——命令要按目标 Agent 的 shell 语法写(平台看 `reins_list_agents` 的 os 字段);失败时错误里带远端 stderr;退出码是 0 而 stderr 有内容时,结果里带一句 `note` 提醒(PowerShell 的非终止错误不改变退出码)。写 Windows 命令的要点见 [PowerShell 速查](powershell-notes.md) |
| `reins_task_run` | 下发 9 类执行器任意任务(powershell/script/file/screenshot/browse/guiclick/update/power/monitor) |
| `reins_task_get` / `reins_task_list` | 任务查询(`limit` 取 1 ~ 1000,不写是 20) |
| `reins_batch_run` | 按标签批量下发 |
| `reins_sysinfo` | 远端系统体检(主机名 / OS / CPU 占用 / 内存总量与空闲;各平台字段相同) |
| `reins_power` | 电源操作(shutdown/restart/sleep;`delay` 取 0 ~ 86400 秒) |
| `reins_cron_list` / `reins_cron_add` | 定时任务管理(列表里的规则带 `enabled` / `created_at` / `last_run` / `next_run`,看得出一条规则是停着还是在跑) |
| `reins_cron_enable` / `reins_cron_disable` | 启用 / 禁用一条规则(启用前 Relay 再过一遍目标 Agent 归属、任务类型的角色、命令策略、任务体大小) |
| `reins_cron_delete` | 删除规则。它攒下的、还没投递的任务一并作废——应答里的 `cancelled_pending` 是作废的条数 |
| `reins_enroll_token` | 生成一次性注册令牌 |
| `reins_list_relay_tools` | 列出 Relay 侧全部 REST 工具(33+,含隧道/文件传输等) |

参数先在服务器本地校验:必填项缺失、数值超出范围(`timeout` 1 ~ 86400 秒等)直接回 `isError:true` 并点名是哪个参数,一个请求都不发给 Relay。各工具的超时上限都是 86400 秒;一次 `tools/call` 是同步的,调用方在它返回之前发来的其它请求要排队。

## 规则门禁:换客户端不换闸

MCP 是接入层,`.reins/rules.md` 的 ack 校验在**执行层**(Agent 侧):变更类任务(powershell/script/browse/guiclick/update/power)无 ack 或过期 ack 直接拒绝,规则文件一改旧 ack 立即失效。CLI、SDK、MCP 三种客户端走的是同一道闸——给 AI 代理的缰绳不因接入方式而松。

## 实测样例(真实会话)

```jsonc
// stdin
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"reins_run_command","arguments":{"agent_id":"agent-WS-01","command":"hostname","timeout":10}}}

// stdout
{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"reins-mcp"},...}}
{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"{\n  \"exit_code\": 0,\n  \"stdout\": \"WS-01\\n\"\n}"}],"isError":false}}
```

日志走 stderr(stdout 是协议通道);工具内部错误按 MCP 语义回 `isError:true`。

## 发布到官方 MCP Registry(维护者)

官方 Registry(`registry.modelcontextprotocol.io`)的包来源里没有 Go 模块,Go 版 `reins-mcp` 以 **MCPB 包**登记。每次发版,`scripts/build-mcpb.sh` 会随 Release 上传:

- `reins-mcp-<版本>-x64.mcpb` 与 `reins-mcp-<版本>-arm64.mcpb`:安装包(MCPB 只区分操作系统,所以按架构拆成两个);
- `reins-mcp-<版本>.sha256`:两个包的哈希;
- `reins-mcp-<版本>.server.json`:登记文件,两个包各一条,`fileSha256` 已填好。

登记只要两条命令,都要本人登录(GitHub OAuth;命名空间是 `io.github.V-T-V/*`):

```bash
go run github.com/modelcontextprotocol/registry/cmd/publisher@latest login github
go run github.com/modelcontextprotocol/registry/cmd/publisher@latest publish reins-mcp-<版本>.server.json
```

`server.json` 的校验(`validate`)不需要登录,CI 每次都跑;发版流水线在上传前也会校验,不合规就停。Smithery 接受同一个 `.mcpb`:`smithery mcp publish reins-mcp-<版本>-<架构>.mcpb -n <org/server>`(先 `smithery auth login`)。
