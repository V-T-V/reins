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
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/V-T-V/reins/internal/clixml"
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

// textOut 是「给人看的文字」(横幅 / 提示 / 进度 / 结果文本)该去的地方:文本模式写 stdout,
// JSON 模式写 stderr——`-o json` 下 stdout 只留给 outputJSON 的产出(空的,或恰好一份 JSON 文档),
// `reins -o json … | jq` / `| ConvertFrom-Json` 才接得上。命令里一律用 textf / textln / textp,
// 不要直接 fmt.Print*(第五轮第三十二批:修前 28 个源文件里的 fmt.Print* 全写 stdout,
// `reins -o json exec …` 的 stdout 是横幅和 JSON 拼在一起)。
func textOut() io.Writer {
	if jsonMode {
		return os.Stderr
	}
	return os.Stdout
}

func textf(format string, a ...any) { fmt.Fprintf(textOut(), format, a...) }

func textln(a ...any) { fmt.Fprintln(textOut(), a...) }

func textp(a ...any) { fmt.Fprint(textOut(), a...) }

// filterCLIXML 清理 PowerShell 的 CLIXML 输出。解码在 internal/clixml——Agent(老调用方式)与 MCP 共用同一份。
func filterCLIXML(s string) string {
	return clixml.Filter(s)
}
