// CLI 辅助:bufio/base64/HTTP client/退出码。
//
// 单独抽文件避免 main.go 膨胀,集中管理可复用基础设施。
package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// --- bufio ---

type bufioReader = bufio.Reader

func newBufioReader(r io.Reader) *bufio.Reader {
	return bufio.NewReader(r)
}

// stdinReader 是全局共享的 stdin bufio.Reader。
//
// C4 修复:readLine 每次新建 bufio.Reader 会导致管道输入丢数据——
// 第一次 Read 可能从 OS 多读 4KB 进 bufio 内部 buffer,
// 第二次 newReader 看不到这些 buffer 字节,直接从 fd 当前位置继续读 → 跳过。
// 用全局单例确保 buffer 状态跨调用保留。
var (
	stdinOnce    sync.Once
	stdinBReader *bufio.Reader
)

func sharedStdinReader() *bufio.Reader {
	stdinOnce.Do(func() {
		stdinBReader = bufio.NewReader(os.Stdin)
	})
	return stdinBReader
}

// --- base64 ---

func base64Encode(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}

func base64Decode(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

// --- HTTP 客户端 ---
//
// C1 修复:之前每个 apiGet/apiPost/fileUpload 都新建 http.Client,
// 每次都走完整 TCP+TLS 握手。改为两个共享 client:
//   - controlClient:控制平面(GET/POST JSON),带 60s 超时
//   - streamingClient:数据平面(文件传输/SSE),无超时(靠 ctx)
// 两者共享一个 Transport,复用连接池。

var (
	httpTransport = &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		// Windows 上 ProxyFromEnvironment 会读 HTTP_PROXY/HTTPS_PROXY
		Proxy: http.ProxyFromEnvironment,
	}

	controlClient = &http.Client{
		Transport: httpTransport,
		Timeout:   60 * time.Second, // C2:从 10s/30s 统一提到 60s,适应慢 Relay
	}

	streamingClient = &http.Client{
		Transport: httpTransport,
		Timeout:   0, // 流式传输不设超时,靠 ctx
	}
)

// applyTLSConfig 根据配置调整 httpTransport 的 TLS 行为。
// P1-S9 修复:支持自签证书(--insecure 跳过校验 / --cacert 指定 CA)。
// 在 main 的 flag 解析后调用一次。非线程安全(仅启动期调用)。
func applyTLSConfig(cfg config) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.insecure {
		tlsCfg.InsecureSkipVerify = true
	}
	if cfg.cacert != "" {
		pemData, err := os.ReadFile(cfg.cacert)
		if err == nil {
			pool := x509.NewCertPool()
			if pool.AppendCertsFromPEM(pemData) {
				tlsCfg.RootCAs = pool
			}
		}
	}
	// 重新构造 Transport(仅启动期,无并发)
	httpTransport = &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     tlsCfg,
	}
	controlClient.Transport = httpTransport
	streamingClient.Transport = httpTransport
}

// outputJSON 把 v 以 JSON 格式打印到 stdout(用于 --output json 模式)。
// P2 修复:机器可读输出,避免脚本 grep/awk 解析对齐文本的脆弱性。
func outputJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// jsonMode 全局 flag:是否启用 JSON 输出(由 main 设置)。
var jsonMode bool

// filterCLIXML 清理 PowerShell 的 CLIXML 输出。
//
// PowerShell 在 stderr / stdout 被重定向时,把报错与进度记录序列化成 #< CLIXML 块:
//
//	#< CLIXML
//	<Objs Version="1.1.0.1" xmlns="…">
//	  <Obj S="progress" RefId="0">…</Obj>
//	  <S S="Error">Get-Content : 找不到路径“…”,因为该路径不存在。</S>
//	  <S S="Error">所在位置 行:1 字符: 139</S>
//	</Objs>
//
// 进度对象是噪音,丢掉;报错是用户要看的,还原成文本行。此前整个块被删掉——Windows 上任何
// 失败的命令,CLI 打印的 stderr 段都是空的,只剩「错误: exit exit status 1」。
func filterCLIXML(s string) string {
	if s == "" {
		return s
	}
	var out strings.Builder
	for {
		idx := strings.Index(s, clixmlHeader)
		if idx < 0 {
			out.WriteString(s)
			break
		}
		out.WriteString(s[:idx])
		rest := s[idx+len(clixmlHeader):]
		end := strings.Index(rest, "</Objs>")
		if end < 0 { // 块没有收尾(输出被截断):到末尾都算块内容
			out.WriteString(clixmlText(rest))
			break
		}
		out.WriteString(clixmlText(rest[:end]))
		s = rest[end+len("</Objs>"):]
	}
	return strings.TrimSpace(strings.ReplaceAll(out.String(), "_x000D__x000A_", ""))
}

const clixmlHeader = "#< CLIXML"

// clixmlS 匹配 CLIXML 块里的文本元素 <S …>文本(文本里的 < > 已被转义,不会提前出现)。
var clixmlS = regexp.MustCompile(`<S(?:\s[^>]*)?>([^<]*)`)

// clixmlText 取出 CLIXML 块里的文本行;<Obj>(进度之类的对象)连同内容丢掉。
// 行里的 _x000D__x000A_ 是 PowerShell 的换行编码(它按控制台宽度折行)。
func clixmlText(block string) string {
	for {
		// <Obj > / <Obj …>(不能只查 "<Obj":根元素 <Objs> 也以它开头)
		i := strings.Index(block, "<Obj ")
		if i < 0 {
			i = strings.Index(block, "<Obj>")
		}
		if i < 0 {
			break
		}
		j := strings.Index(block[i:], "</Obj>")
		if j < 0 {
			block = block[:i]
			break
		}
		block = block[:i] + block[i+j+len("</Obj>"):]
	}
	var out strings.Builder
	for _, m := range clixmlS.FindAllStringSubmatch(block, -1) {
		line := strings.ReplaceAll(html.UnescapeString(m[1]), "_x000D__x000A_", "\n")
		if line == "" {
			continue
		}
		// PowerShell 写出来的每行报错自带换行编码,直接接上;没有自带换行的另起一行
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
		out.WriteString(line)
	}
	return out.String()
}
