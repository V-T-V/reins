# reins 生产级部署指南

> v3.8.1 · 从零到生产:架构规划 → 安装 → SSL → 安全加固 → 监控 → 日常运维

---

## 目录

1. [架构规划](#1-架构规划)
2. [环境要求](#2-环境要求)
3. [服务端部署(Relay)](#3-服务端部署relay)
4. [Agent 部署(被控端)](#4-agent-部署被控端)
5. [操作端配置(CLI / SDK)](#5-操作端配置cli--sdk)
6. [Nginx + HTTPS(SSL)](#6-nginx--httpsssl)
7. [安全加固](#7-安全加固)
8. [监控与告警](#8-监控与告警)
9. [日常运维](#9-日常运维)
10. [故障排查](#10-故障排查)
11. [备份与恢复](#11-备份与恢复)
12. [升级与回滚](#12-升级与回滚)

---

## 1. 架构规划

### 推荐架构(单 Relay + N Agent)

```
                        ┌─────────────────────────────────┐
                        │       运维人员 / AI Agent        │
                        │   CLI / SDK / Web UI            │
                        └───────────┬─────────────────────┘
                                    │ HTTPS / WSS
                        ┌───────────▼─────────────────────┐
                        │        Nginx (443 SSL)          │
                        │   https://your-domain.com/rmm/  │
                        └───────────┬─────────────────────┘
                                    │ HTTP 127.0.0.1:7780
                        ┌───────────▼─────────────────────┐
                        │     reins Relay (systemd)      │
                        │  • bbolt 持久化(tasks.db)      │
                        │  • 审计 hash chain(audit.log)  │
                        │  • Prometheus /metrics          │
                        │  • CA + mTLS(可选)             │
                        └───┬─────────┬─────────┬─────────┘
                            │         │         │
                     ┌──────▼──┐ ┌───▼────┐ ┌───▼────┐
                     │ Agent 1 │ │ Agent 2│ │Agent N │
                     │ Windows │ │ Linux  │ │Windows │
                     └─────────┘ └────────┘ └────────┘
```

### 规模建议

| Agent 数 | Relay 配置 | 部署模式 |
|----------|------------|----------|
| 1-50 | 2C4G | 单 Relay + bbolt |
| 50-200 | 4C8G | 单 Relay + bbolt + Nginx |
| 200 以上 | — | 没有压测数据。多 Relay 横向扩展(Redis 共享存储 / 事件联邦)没有实现——每个 Relay 的状态各管各的,不能当一个集群用;Agent 的 `relay_urls` 只做「连不上就换一个」。这个规模请先单 Relay 自测,或按业务 / 客户拆成互不共享的多个 Relay |

---

## 2. 环境要求

### 服务端(Relay)

| 项目 | 要求 |
|------|------|
| OS | Linux(Ubuntu 22.04+/CentOS 8+)或 Windows Server |
| 架构 | amd64 / arm64 |
| Go | 1.21+(编译用)或下载预编译二进制 |
| 内存 | ≥ 512MB(推荐 2GB+) |
| 端口 | 7780 — 或经 Nginx 代理到 443 |
| 依赖 | 无(纯 Go 静态二进制) |

### Agent(被控端)

| 项目 | 要求 |
|------|------|
| OS | Windows 10/11/Server 2016+ 或 Linux |
| 内存 | ≥ 128MB |
| 网络 | 能出站访问 Relay 7780(WSS) |

---

## 3. 服务端部署(Relay)

### 方式 A:一键脚本

```bash
curl -fsSL https://your-domain.com/rmm/q.sh | bash
# 或从源码
./scripts/quickstart.sh server
```

### 方式 B:手动部署

```bash
# 编译
git clone https://github.com/V-T-V/reins.git && cd reins
CGO_ENABLED=0 go build -ldflags "-s -w" -o /opt/reins/reins-relay ./relay/

# systemd 服务
cat > /etc/systemd/system/reins-relay.service << 'EOF'
[Unit]
Description=reins Relay
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
ExecStart=/opt/reins/reins-relay -addr 127.0.0.1:7780
WorkingDirectory=/opt/reins
Restart=always
RestartSec=3
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=/opt/reins/data
PrivateTmp=true
[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable --now reins-relay

# 验证
curl http://127.0.0.1:7780/healthz
# → {"status":"ok"}   (不带凭据只回这一项;带凭据时回 relay / store / agents 等明细)
```

### 方式 C:Docker

```bash
docker build -f Dockerfile.relay -t reins-relay .
docker run -d --name rmm -p 7780:7780 -v rmm-data:/data --restart unless-stopped reins-relay
```

### 方式 D:Kubernetes

```bash
helm install rmm deploy/helm/reins --set relay.token=$(openssl rand -hex 16)
```

---

## 4. Agent 部署(被控端)

### Windows

```powershell
# 管理员 PowerShell
.\reins-agent.exe install -relay wss://your-domain.com/rmm/agent -token <TOKEN>
.\reins-agent.exe start
.\reins-agent.exe status
```

### Linux

```bash
cat > /etc/systemd/system/reins-agent.service << 'EOF'
[Unit]
Description=reins Agent
After=network-online.target
[Service]
Type=simple
ExecStart=/usr/local/bin/reins-agent run -relay wss://your-domain.com/rmm/agent -token <TOKEN>
Restart=always
RestartSec=5
[Install]
WantedBy=multi-user.target
EOF
systemctl enable --now reins-agent
```

### 标签配置(批量管理)

```json
{
    "relay_url": "wss://your-domain.com/rmm/agent",
    "token": "<TOKEN>",
    "tags": {"env": "prod", "role": "web", "power_allowed": "true"},
    "allow_all_roots": false,
    "allowed_roots": ["C:\\app\\workspace"]
}
```

---

## 5. 操作端配置

### CLI

```bash
export REINS_RELAY=https://your-domain.com/rmm
export REINS_TOKEN=<TOKEN>

reins agent list
reins task run -a win-prod-01 -c "Get-Date"
reins task stream -a win-prod-01 -c "ping -t 8.8.8.8"
reins events
reins sysinfo -a win-prod-01
reins monitor top -a win-prod-01
```

### SDK(AI Agent 接入)

```go
c := client.New("https://your-domain.com/rmm", "<TOKEN>")
tools, _ := c.ListTools()
stdout, _ := c.RunCommand("win-prod-01", "Get-Date", 10)
result, _ := c.StreamCommand(ctx, "win-prod-01", "ping 8.8.8.8", 30, handler)
```

---

## 6. Nginx + HTTPS

```nginx
server {
    listen 443 ssl http2;
    server_name your-domain.com;
    ssl_certificate /etc/letsencrypt/live/your-domain.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/your-domain.com/privkey.pem;

    location /rmm/ {
        proxy_pass http://127.0.0.1:7780/;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_buffering off;
        proxy_read_timeout 86400s;
        proxy_request_buffering off;
        client_max_body_size 0;
    }
}
```

Relay 要知道自己的对外地址:`/api/bootstrap` 给出的一行安装命令、`/install.ps1` 里烘焙的地址都按 `-external-url` 生成。nginx 以 `/rmm/` 前缀反代,转发给 Relay 的请求只带主机名、不带前缀——不配这个参数,这两处给出的地址都不是对外可达的那个。

`client_max_body_size 0` 是让 nginx 不先拦——大小由 Relay 自己按入口限(见 §7 的「请求体」一行):超过上限的回 413,应答里写明是哪个入口、上限多少;大脚本、大文件走文件传输。上限是常量,不是配置项。

```bash
reins-relay -addr 127.0.0.1:7780 -external-url https://your-domain.com/rmm -token "<TOKEN>"
```

没配 `-external-url` 时,`update push`(download 模式)下发给 Agent 的下载地址按 **这台 Agent 自己连进来用的地址** 拼;操作员请求里的 `Host` / `X-Forwarded-Host` 不取(2026-12-24 起——以前取,持有 update 权限的操作员可以借此让 Agent 把自己的凭证发到别的主机)。Agent 连进来时的 Host 不像域名 / IP / 端口的,拼不出地址,这次更新降级成内联。Agent 那一头同样只认配置里的 `relay_url`:任务里的地址不是它的来源,就按 `relay_url` 重拼。

```bash
# Let's Encrypt
certbot --nginx -d your-domain.com

# 验证
curl -k https://your-domain.com/rmm/healthz
```

---

## 7. 安全加固

| 层 | 措施 | 命令 |
|----|------|------|
| 鉴权 | Token(必须) | `-token $(openssl rand -hex 32)` |
| RBAC | 多凭据 + 租户隔离(身份由 Relay 配置绑定) | `-token ":admin:<s1>,acme:operator:<s2>"`(见下文) |
| 电源 | 标签白名单 | Agent tags: `power_allowed=true` |
| 文件 | 路径白名单 | `allow_all_roots: false` |
| 传输 | mTLS(可选) | `-mtls -tls-cert cert.pem` |
| 审计 | hash chain | 自动(SIEM 导出 CEF) |
| 凭据 | Secret 管理 | `POST /api/secrets`(TTL+一次性) |
| 命令 | 策略拦截 | 自动(Format-Volume/rm -rf 拦截) |
| 录屏 | Session 记录 | 自动(asciinema v2) |
| 请求体 | 读 JSON 的入口读之前就限(413 + 审计 `request_oversized`) | 自动:小请求 1 MiB、任务类 17 MiB、编排 64 MiB、注册 / 续签 64 KiB |
| 请求体停住 | 读取请求体时，两次收到数据之间最多等 30 秒，超时返回 408 并关闭连接。持续传输不受影响。 | `httpbody.BoundDrain` 也限制服务端等待未读请求体的时间，提前拒绝时保留原有的 401、404、503 或 413。更新包上限为 512 MiB，Content-Length 超限时直接拒绝。 |
| Agent 直连请求体 | Agent 侧 `/xfer/*` 与 metrics 同一种边界:停住的请求体 30 秒断开(data 400、401 / metrics 200 照发),部分上传留 `.part` 续传 | 自动(`xfer_listen` 开了就生效) |

### 多凭据与租户隔离

`-token`(或 `REINS_RELAY_TOKEN`)可以是**一条**凭据,也可以是逗号分隔的**列表**:

```bash
# 单凭据(旧格式,行为不变):纯 secret = 全局 admin
reins-relay -addr :7780 -token "$(openssl rand -hex 32)"

# 多凭据列表:每条都必须写全 [:tenant:]role:secret;全局 admin 写 :admin:secret
reins-relay -addr :7780 -token ":admin:<admin-secret>,acme:operator:<acme-secret>,globex:viewer:<globex-secret>"
```

- **身份取自 Relay 的配置,不取自请求方**:持有 `<acme-secret>` 的人无论出示 `acme:operator:<acme-secret>`、裸 `<acme-secret>` 还是伪造 `x:admin:<acme-secret>`,身份都是 `acme / operator`。省略或伪造前缀不会提权。
- **租户在启动时自动建组织**,无需手工步骤。要收回一个租户,从列表里删掉它的凭据并重启(目前没有运行期禁用组织的接口)。
- **Agent 归属在首次注册时落绑定并持久化**。用 `acme:operator:<acme-secret>` 注册的 Agent 属于 acme,只有 acme 与全局 admin 可见、可操作;之后其它租户、部署 Token 都不能再注册这个 `agent_id`。用全局 admin 凭据或部署 Token 注册的 Agent 属于 admin 域(仅全局 admin 可见),租户凭据不能事后"认领"它。绑定只增不删曾是硬伤,现在全局 admin 可以 `GET /api/agents/bindings` 查看、`POST /api/agents/unbind {"agent_id":"..."}` 解除(机器转手、绑错租户时用)。
- **给租户装机器**要把该租户的凭据写进 Agent 的 `config.json`(`token` 字段),Agent 用它注册才会落到该租户。`GET /api/bootstrap` 对租户身份回显的是它自己的凭据;但若 Relay 配了 `-install-token`,bootstrap 给出的是零参数的一行安装命令(烘焙部署 Token),装出来的 Agent 落在 admin 域、该租户看不到——要归到租户,安装时加 `-Token <租户凭据>`。
- **无租户的 operator / viewer 不受支持**(`:operator:s`、`:viewer:s` 启动即报错):对象过滤只按租户,无租户的任何角色都会跨租户生效。全局范围只保留 `:admin:s`;租户用户一律写成 `tenant:role:secret`。
- **启动校验**(配置无效直接拒绝启动):secret 为空、列表里的 secret 含冒号、secret 复用、secret 含空白或控制字符、角色或租户 ID 非法;`-mtls` 没配证书。报错只报凭据标签(如 `acme:operator:***`),不回显 secret。secret 短于 8 字符只告警。
- 列表里**不允许裸 secret**:含逗号的旧式单 token 会被当成列表,请在升级时更换(启动时会明确报错)。
- 一个 Relay 是一个信任域。租户隔离隔开的是**同一 Relay 上持凭据的用户之间**;客户之间、不同密级的部门之间需要硬隔离时,请**分别部署 Relay**。完整的信任模型与已知边界见 [SECURITY.md](SECURITY.md)。

`-install-token`(一行安装用的部署 Token)嵌在未鉴权下发的 `/install.ps1` 里,**视同公开**:它只能注册全新的 Agent、重连它自己注册过的 Agent,以及按 `agent_id` 单机探活,够不上其它任何接口(也不能挂进别的 Agent 的数据面连接)。只在部署窗口开启,用完轮换;面向公网的 Relay 请用 mTLS 注册。

---

## 8. 监控与告警

### Prometheus

```yaml
scrape_configs:
  - job_name: reins
    static_configs: [{targets: ['relay:7780']}]
    metrics_path: /metrics
```

### Webhook 告警

```bash
# flag(优先)或环境变量,二选一;每一项可以带格式前缀 slack= / dingtalk= / wecom= / json=
reins-relay -webhooks "https://hooks.slack.com/xxx,dingtalk=https://oapi.dingtalk.com/robot/send?access_token=yyy,http://ops.example.com/hook"
export REINS_WEBHOOKS="https://hooks.slack.com/xxx"
# 自动触发:任务失败(带 exit_code 与 stderr 末尾 500 字节)/Agent 离线(带主机名)/策略拦截(单任务/批量/DAG)/电源操作/证书撤销
```

- 不带前缀的地址按主机名认:`hooks.slack.com` → Slack、`oapi.dingtalk.com` → 钉钉、`qyapi.weixin.qq.com` → 企业微信;其余地址发通用 JSON(`source` / `event` / `timestamp` / `data`)。
- Slack / 钉钉 / 企业微信收到的是一行文字:`[reins] 事件名 k=v … (时间)`——钉钉 / 企业微信机器人的「关键词」安全设置填 `reins`。
- 启动时逐条校验地址:写坏的在 WARN 里点名并忽略;日志里只写主机名与地址指纹(三家的地址里都带着 token,不进日志)。
- 发不出去看得见:HTTP ≥ 400、连不上 / 超时、钉钉 / 企业微信回 200 但 `errcode ≠ 0` 都算失败——`/api/metrics` 与 `/metrics` 里有 `webhook_sent_total` / `webhook_failed_total` / `webhook_dropped_total`,每个地址每分钟至多一条 WARN。不重试。
- 每个地址一条队列(1024 条,满了丢最旧的);钉钉 / 企业微信每个机器人每分钟 20 条,同一个地址两次发送间隔不足 3 秒会等一等——积压的告警晚到,不丢。
- 请求没有签名,接收端无法验证它来自这台 Relay;也没有「Agent 恢复上线」事件。任务失败告警带 stderr 的末尾(最多 500 字节)。

### 健康检查

```bash
# crontab
*/1 * * * * curl -sf http://127.0.0.1:7780/healthz || systemctl restart reins-relay
```

---

## 9. 日常运维

```bash
journalctl -u reins-relay -f       # Relay 日志
journalctl -u reins-agent -f       # Agent 日志
reins events                        # 实时事件流
reins task list --status failed     # 查失败任务
go tool pprof http://relay:7780/debug/pprof/heap  # 内存分析
```

---

## 10. 故障排查

| 症状 | 排查 |
|------|------|
| Agent 连不上 | `ping relay` → `telnet relay 7780` → 检查 token |
| Nginx 404 | `proxy_pass` 尾部必须有 `/` |
| WSS 连接失败 | HTTPS 下 Agent 必须用 `wss://` 而非 `ws://` |
| 任务卡 pending | Agent 是否在线 → `reins agent list` |
| 中文乱码 | Agent 把输出编码强制成 UTF-8;脚本本身经 stdin 送入(2026-12 第五轮第七批起,不再走 `-EncodedCommand`)。仍乱时先确认 Agent 与 CLI 都是新版,再看 `docs/powershell-notes.md` 的「输出与编码」一节 |

---

## 11. 备份与恢复

```bash
# 备份(Relay 停机后)
tar czf /backup/rmm-$(date +%Y%m%d).tar.gz /opt/reins/data/

# 恢复
systemctl stop reins-relay
tar xzf /backup/rmm-20260101.tar.gz -C /
systemctl start reins-relay
```

---

## 12. 升级与回滚

### Agent 自更新(远程)

```bash
reins update upload -f agent-new.exe --version v4.0
reins update push -a win-prod-01 --version v4.0
# 自动 rename+copy+重启+60s 健康回滚
```

### Relay 升级

```bash
cd reins && git pull
go build -o /opt/reins/reins-relay ./relay/
systemctl restart reins-relay
```

### 回滚

```bash
# Relay:换旧二进制重启
# Agent:没有单独的「回滚」命令(reins update rollback 尚未实现)。自更新后 60 秒健康检查失败会自动回滚;
#       手动回滚 = 把旧版本再推一次:reins update push -a <agent> --version <旧版本> --force
#       (主从部署的从节点用 reins rescue rollback)
```

---

## 生产 Checklist

```
□ Token 已设置(非空)
□ systemd 已启用(开机自启)
□ Nginx HTTPS 已配置
□ 防火墙:7780 仅本机
□ 数据目录权限 0600
□ 备份脚本已配(crontab)
□ Agent 注册为服务
□ Tags 已配(env/role)
□ power_allowed 仅授权必要机器
□ allowed_roots 已限制
□ Prometheus 采集已配
□ Webhook 告警已配
□ 健康检查脚本已配
```
