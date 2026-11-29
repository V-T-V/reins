# e2e/mcp-image — MCP 镜像的 introspection 检查

喂给容器 stdin 的六行 JSON-RPC(`introspect.jsonl`),再用 `check.cjs` 评估会话输出。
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
| 5 | `tools/call reins_list_agents` | **不配 Relay** 时返回 `isError:true` 结果或 JSON-RPC error——不挂起、不崩溃 |

`check.cjs` 的断言:

- stdout 恰好 5 行(六条输入里五条是请求),每行都是带 `id` 的 JSON-RPC 响应,`id` 不重复——多出的行会污染协议通道,少了说明有请求没被应答;
- 上表各请求的字段;
- stderr 不出现 `panic:` / `fatal error:` / `goroutine … [running]` / `Segmentation fault`(启动日志是允许的——日志本来就走 stderr)。

另外:stdin 关闭后进程必须自行退出(CI 里用 `timeout 30` 兜底,超时即失败)。

三个 list 对应 MCP 目录站点收录时的检查口径——「服务能启动并响应 introspection 请求」,
不配任何环境变量、不依赖网络。
