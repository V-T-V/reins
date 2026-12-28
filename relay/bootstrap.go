// Package main — 部署引导端点(方案 B:一行命令远程部署)。
//
// GET /api/bootstrap 返回一行式安装命令、Token、外部地址等,
// 让用户在 Web UI / CLI 直接复制粘贴到目标 Win10 机器执行。
//
// 该端点需鉴权(Token 即部署凭据),响应包含:
//   - 一行 PowerShell 安装命令(iex (irm ...))
//   - Relay 外部 Server / Relay URL
//   - Token(已鉴权,可安全返回)
//   - dl/ 端点是否就绪(agent 二进制是否已托管)
//
// 设计意图:让 Agent 部署从"看文档 + 手敲命令"简化为"复制一行命令"。
package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// bootstrapInfo 部署引导信息。
type bootstrapInfo struct {
	// ServerURL Relay 的 HTTP 外部地址(用于下载脚本/二进制)。
	ServerURL string `json:"server_url"`
	// RelayURL Agent 的 WS 端点。
	RelayURL string `json:"relay_url"`
	// Token 鉴权 Token(已鉴权,可返回)。
	Token string `json:"token"`
	// OneLineCmd 一行 PowerShell 安装命令(目标机器执行)。
	OneLineCmd string `json:"one_line_cmd"`
	// OneLineDevCmd dev 模式免 Token 的一行命令。
	OneLineDevCmd string `json:"one_line_dev_cmd"`
	// AgentBinaryReady dl/ 目录的 agent.exe 是否就绪。
	AgentBinaryReady bool `json:"agent_binary_ready"`
	// InstallScriptURL install.ps1 托管地址。
	InstallScriptURL string `json:"install_script_url"`
	// AgentDownloadURL agent.exe 下载地址。
	AgentDownloadURL string `json:"agent_download_url"`
}

// handleBootstrap GET /api/bootstrap — 返回一行安装命令(需鉴权)。
//
// 查询参数:
//   - ?host=<ip>   覆盖自动检测的本机 IP(部署到公网时指定公网 IP)
//   - ?port=<port> 覆盖端口
//   - ?dev=1       生成免 Token 的命令(dev 模式)
//
// URL 生成优先级:
//  1. cfg.ExternalURL(显式配置,经反代/TLS 终端时用,最可靠)
//  2. host/port 查询参数
//  3. 自动检测本机 IP + cfg.Addr 端口
func (r *Relay) handleBootstrap(w http.ResponseWriter, req *http.Request) {
	// 鉴权(部署凭据:知道 Token 才能拿一行命令)
	if err := r.authorize(req); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "需要鉴权: Bootstrap info requires auth token"})
		return
	}
	// 2026 租户加固:只回显调用者**自己出示的那条**凭据(规范形式)。
	// 原实现回显整个 cfg.Token——多凭据配置下那串里含着 admin secret,
	// 等于任何一个低权限凭据调一次 bootstrap 就能把它换走。
	// 单凭据部署下规范形式 == 配置串,行为不变;租户身份拿到的是自己的凭据,
	// 用它装出来的 Agent 天然归属本租户。
	ownToken := ""
	if r.cfg.Token != "" {
		if entry, ok := r.matchCredential(credentialFromRequest(req)); ok {
			ownToken = entry.canonical()
		}
	}

	// 优先级 1:ExternalURL(显式配置,最可靠)
	// 例如 https://203.0.113.10/rmm,会自动派生 wss://203.0.113.10/rmm/agent
	extURL := strings.TrimRight(r.cfg.ExternalURL, "/")
	if extURL != "" {
		// 允许 ?host=/?port= 不生效(ExternalURL 已是最终权威)
		serverURL := extURL
		// 派生 Relay URL:把 scheme http→ws / https→wss,路径加 /agent
		relayURL := extURL
		if strings.HasPrefix(relayURL, "https://") {
			relayURL = "wss://" + strings.TrimPrefix(relayURL, "https://")
		} else if strings.HasPrefix(relayURL, "http://") {
			relayURL = "ws://" + strings.TrimPrefix(relayURL, "http://")
		}
		relayURL += "/agent"

		r.emitBootstrap(w, serverURL, relayURL, ownToken)
		return
	}

	// 优先级 2/3:host/port 查询参数 + 自动检测
	// 端口用 addrPort 取,-addr 带 host 时也算对。此前这里和 install.ps1 的兜底分支各写了一遍
	// TrimPrefix(Addr, ":"),只认 ":7780" 形态——10-27 给启动横幅修同款 bug 时漏了这两处,
	// `-addr 127.0.0.1:7780`(DEPLOYMENT.md 反代一节的写法)拼出 http://<ip>:127.0.0.1:7780
	// (2026-11-30 发版冒烟逮住)。
	host := getLocalIP()
	port := addrPort(r.cfg.Addr)
	// host / port 会被拼进一行 PowerShell 命令的单引号串:非法值当场报错,不照拼
	if q := req.URL.Query().Get("host"); q != "" {
		if !bakeableHost(q) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "host 参数只允许域名 / IP 与端口字符(如 10.0.0.5 或 relay.example)"})
			return
		}
		host = q
	}
	if q := req.URL.Query().Get("port"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 || n > 65535 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "port 参数必须是 1~65535 的整数"})
			return
		}
		port = strconv.Itoa(n)
	}

	// 推导 scheme(http vs https)
	// mTLS 模式用 wss/https;否则 ws/http
	scheme := "http"
	wsScheme := "ws"
	if r.cfg.MTLS {
		scheme = "https"
		wsScheme = "wss"
	}
	serverURL := scheme + "://" + host + ":" + port
	relayURL := wsScheme + "://" + host + ":" + port + "/agent"

	r.emitBootstrap(w, serverURL, relayURL, ownToken)
}

// emitBootstrap 构造并写入 bootstrap 响应(供 handleBootstrap 复用)。
// ownToken = 调用者自己的凭据(规范形式;未启用鉴权时为空)——绝不使用 cfg.Token 整串。
func (r *Relay) emitBootstrap(w http.ResponseWriter, serverURL, relayURL, ownToken string) {
	// 检测 dl/ 是否有 agent.exe
	agentReady := checkAgentBinaryReady()

	// 生成一行命令
	// 零参数版:install.ps1 已由 /install.ps1 端点烘焙地址,无需 -Server/-Relay。
	// 双保险去 BOM:服务端保留 BOM(PS 5.1 文件执行需要);字符串路径先剥 U+FEFF,
	// 再剥 Latin-1 误读的 ï»¿(nginx 未带 charset 时 irm 按 Latin-1 解码,否则第 1 行
	// 变幻影命令,param() 不再是首语句报"赋值表达式无效")。
	// 带 Token 时 iex 不接受命名参数,须用 scriptblock 形式;
	// 配了 InstallToken 时 Token 已服务端烘焙,零参数形态即可(目标机器连 Token 都不用传)。
	stripBOM := ") -replace '^\\uFEFF') -replace '^\\u00EF\\u00BB\\u00BF'"
	// 地址与 Token 都按 PowerShell 单引号字面量转义(ExternalURL / 凭据是运维配置的,带 ' 时不能拼出别的命令)
	urlPS := psSingleQuotedInner(serverURL)
	oneLine := "iex (((irm '" + urlPS + "/install.ps1'" + stripBOM + ")"
	if ownToken != "" && !r.cfg.Dev && r.cfg.InstallToken == "" {
		oneLine = "& ([scriptblock]::Create((((irm '" + urlPS + "/install.ps1'" + stripBOM + "))) -Token '" + psSingleQuotedInner(ownToken) + "'"
	}
	devCmd := "iex (((irm '" + urlPS + "/install.ps1'" + stripBOM + ")"

	info := bootstrapInfo{
		ServerURL:        serverURL,
		RelayURL:         relayURL,
		Token:            ownToken,
		OneLineCmd:       oneLine,
		OneLineDevCmd:    devCmd,
		AgentBinaryReady: agentReady,
		InstallScriptURL: serverURL + "/install.ps1",
		AgentDownloadURL: serverURL + "/dl/reins-agent.exe",
	}
	writeJSON(w, http.StatusOK, info)
}

// checkAgentBinaryReady 检查 dl/ 目录是否有可下载的 agent.exe。
func checkAgentBinaryReady() bool {
	path := filepath.Join(dlDir(), "reins-agent.exe")
	if fi, err := os.Stat(path); err == nil && fi.Size() > 1024*1024 {
		return true
	}
	return false
}
