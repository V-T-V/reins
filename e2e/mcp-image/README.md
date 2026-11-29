# e2e/mcp-image — MCP 镜像的 introspection 检查

喂给容器 stdin 的七行 JSON-RPC(`introspect.jsonl`),再用 `check.cjs` 评估会话输出。
CI 的 `docker-mcp` 任务对着真实构建出的镜像跑这一套;本地可直接对二进制做同样的检查:

```bash
reins-mcp < introspect.jsonl > out.jsonl 2> stderr.log
node check.cjs out.jsonl stderr.log
```

| id | 请求 | 期望 |
|---|---|---|
| 1 | `initialize` | 返回 `protocolVersion` 与 `serverInfo.name` |
| — | `notifications/initialized` | 无响应 |
| 2 | `tools/list` | 返回非空工具数组,每个工具带 `name` / `description` / `inputSchema` |
| 3 | `resources/list` | 返回含 `resources` 数组的 result(本服务没有资源,所以是空数组;不能是 JSON-RPC error) |
| 4 | `prompts/list` | 同上,`prompts` 数组 |
| 5 | `resources/templates/list` | 同上,`templates` 数组 |
| 6 | `tools/call reins_list_agents` | **不配 Relay** 时返回 `isError:true` 结果或 JSON-RPC error——不挂起、不崩溃 |

`check.cjs` 的断言:

- stdout 恰好 6 行(七条输入里六条是请求),每行都是带 `id` 的 JSON-RPC 响应,`id` 不重复——多出的行会污染协议通道,少了说明有请求没被应答;
- 上表各请求的字段;
- stderr 不出现 `panic:` / `fatal error:` / `goroutine … [running]` / `Segmentation fault`(启动日志是允许的——日志本来就走 stderr)。

另外:stdin 关闭后进程必须自行退出(CI 里用 `timeout -k 5 30` 兜底,超时即失败;`docker run` 带 `--network none`,结果不依赖 runner 的网络环境)。

## 这个检查验证的是什么、不是什么

- 验证的是:**镜像对这份固定输入给出了合格的转写**——能启动、以 stdio 应答、工具表完整、没有 Relay 时以 MCP 的错误语义作答、不崩。基础镜像拉取、apk、非 root 下的 stdio 行为都在覆盖范围内。
- 不验证:容器内连接真实 Relay 的工具调用;这份脚本本身——`Dockerfile.mcp` 与它同一个 PR,可审。
- 如实边界:一个只会回放这 6 行预录 JSON 的镜像同样能通过。这是固定转写检查的固有性质,不是缺陷。

这些 list 对应 MCP 目录站点收录时的检查口径——「服务在没有任何配置、通常也没有网络的环境里能启动并应答 introspection 请求」。

## 镜像的平台

`Dockerfile.mcp` 的构建阶段用 `--platform=$BUILDPLATFORM`,由 `TARGETOS` / `TARGETARCH` 决定交叉编译目标,所以镜像的平台标签与里面的二进制总是一致。这需要 BuildKit(Docker 23+ 的 `docker build` 默认启用);在不支持自动平台参数的构建器上会回退到 `linux/amd64`。CI 只在 amd64 runner 上验证过。
