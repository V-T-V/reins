package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/V-T-V/reins/proto"
)

// enrollHTTPTimeout 一次注册 / 续签请求自己的超时。
var enrollHTTPTimeout = 30 * time.Second

// AgentCerts 管理 Agent 的 mTLS 客户端证书。
//
// C8：Agent 首次启动若无证书，用 enrollment token + CSR 向 Relay 换取证书；
// 证书临近过期自动续签。证书落盘 data/agent.crt + data/agent.key。
type AgentCerts struct {
	relayURL string // Relay base URL（http(s)://host:port，不含路径）
	dataDir  string
	certPath string
	keyPath  string
	caPath   string

	cert   *tls.Certificate
	caPool *x509.CertPool
}

// NewAgentCerts 构造证书管理器。
func NewAgentCerts(relayURL, dataDir string) *AgentCerts {
	return &AgentCerts{
		relayURL: relayURL,
		dataDir:  dataDir,
		certPath: filepath.Join(dataDir, "agent.crt"),
		keyPath:  filepath.Join(dataDir, "agent.key"),
		caPath:   filepath.Join(dataDir, "ca.crt"),
	}
}

// LoadOrEnroll 加载已有证书，不存在则用 token enroll。
// 返回可用的 tls.Certificate 与 CA pool。
func (a *AgentCerts) LoadOrEnroll(ctx context.Context, agentID, token string) error {
	_ = os.MkdirAll(a.dataDir, 0755)

	// 尝试加载本地证书
	if err := a.load(); err == nil {
		// 已有证书，检查是否需要续签
		if a.needRenew() {
			log.Printf("[enroll] 证书即将过期，尝试续签")
			if err := a.enroll(ctx, agentID, token); err != nil {
				log.Printf("[enroll] 续签失败(用旧证书继续): %v", err)
			}
		}
		return nil
	}

	// 无证书，首次 enroll
	log.Printf("[enroll] 首次注册，用 token 换取证书")
	return a.enroll(ctx, agentID, token)
}

// load 从磁盘加载证书与 CA。
func (a *AgentCerts) load() error {
	cert, err := tls.LoadX509KeyPair(a.certPath, a.keyPath)
	if err != nil {
		return err
	}
	caPEM, err := os.ReadFile(a.caPath)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("CA 证书解析失败")
	}
	a.cert = &cert
	a.caPool = pool
	return nil
}

// needRenew 检查证书是否在 2 小时内过期。
func (a *AgentCerts) needRenew() bool {
	if a.cert == nil || len(a.cert.Certificate) == 0 {
		return true
	}
	leaf, err := x509.ParseCertificate(a.cert.Certificate[0])
	if err != nil {
		return true
	}
	return time.Until(leaf.NotAfter) < 2*time.Hour
}

// enroll 生成密钥+CSR，向 Relay 换取证书并落盘。
func (a *AgentCerts) enroll(ctx context.Context, agentID, token string) error {
	// 1. 生成 ECDSA 密钥
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("生成密钥失败: %w", err)
	}

	// 2. 构造 CSR
	csrTmpl := &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: agentID},
		DNSNames: []string{agentID},
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, csrTmpl, key)
	if err != nil {
		return fmt.Errorf("创建 CSR 失败: %w", err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})

	// 3. POST /api/enroll
	// A3 修复：relayURL 是 WS 端点（wss://host:port/agent），需转成 HTTP（https://host:port/api/enroll）
	enrollURL := wsToHTTP(a.relayURL) + "/api/enroll"
	respBody, err := a.postCSR(ctx, "enroll", enrollURL, proto.Enroll{AgentID: agentID, Token: token, CSRPEM: string(csrPEM)}, nil)
	if err != nil {
		return err
	}

	// 4. 先确认交回的东西都 usable,再落盘(此前先写文件、后加载:CA 解析失败也报成功)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("私钥编码失败: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	cert, pool, err := parseIssued(respBody.CertPEM, string(keyPEM), respBody.CAPEM)
	if err != nil {
		return fmt.Errorf("enroll %w", err)
	}
	if err := atomicWriteFile(a.certPath, []byte(respBody.CertPEM), 0644); err != nil {
		return err
	}
	if err := atomicWriteFile(a.keyPath, keyPEM, 0600); err != nil {
		return err
	}
	if err := atomicWriteFile(a.caPath, []byte(respBody.CAPEM), 0644); err != nil {
		return err
	}

	// 5. 加载到内存
	a.cert = cert
	a.caPool = pool

	log.Printf("[enroll] 证书获取成功，有效期至 %s",
		time.Unix(respBody.ExpiresAt, 0).Format("2006-01-02 15:04:05"))
	return nil
}

// httpStatusError Relay 用 4xx / 5xx 明确回答了(不是网络没通)。
// 调用方据此区分「再试一次可能就好了」和「重试也不会变」。
type httpStatusError struct {
	step string // enroll / renew
	code int
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("%s HTTP %d", e.step, e.code) }

// postCSR 向 Relay 的注册 / 续签接口发一个 CSR,交回响应体。
// client 传 nil 时用明文客户端(注册时手里还没有证书)。两次请求都带自己的超时:
// 调用方给的 ctx 可能没有截止时间,对端收下连接却不回时不能一直等。
func (a *AgentCerts) postCSR(ctx context.Context, step, url string, payload any, client *http.Client) (*proto.EnrollResp, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		// relay_url 里有空格这类非法字符时 req 是 nil——此前接着就 req.Header.Set,直接 panic
		return nil, fmt.Errorf("%s 地址无效(%s): %w", step, url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if client == nil {
		client = &http.Client{Timeout: enrollHTTPTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s 请求失败: %w", step, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{step: step, code: resp.StatusCode}
	}
	var respBody proto.EnrollResp
	if err := json.NewDecoder(resp.Body).Decode(&respBody); err != nil {
		return nil, fmt.Errorf("%s 响应解析失败: %w", step, err)
	}
	if !respBody.Success {
		return nil, fmt.Errorf("%s 失败: %s", step, respBody.Error)
	}
	return &respBody, nil
}

// parseIssued 把 Relay 交回的证书、CA 变成能用的 tls.Certificate 与 CA 池。
// CA 里一张证书都解析不出来时报错:报了成功的话,之后连 Relay 会因为「签发机构未知」一直失败,
// 而且不会再去注册。
func parseIssued(certPEM, keyPEM, caPEM string) (*tls.Certificate, *x509.CertPool, error) {
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return nil, nil, fmt.Errorf("交回的证书与私钥配不上: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(caPEM)) {
		return nil, nil, fmt.Errorf("交回的 CA 证书解析不出任何证书")
	}
	return &cert, pool, nil
}

// TLSConfig 返回用于 mTLS 连接的 TLS 配置。
func (a *AgentCerts) TLSConfig() *tls.Config {
	if a.cert == nil {
		return nil
	}
	return &tls.Config{
		Certificates: []tls.Certificate{*a.cert},
		RootCAs:      a.caPool,
		ServerName:   "reins-relay", // Relay 证书的 CN/SAN
		MinVersion:   tls.VersionTLS12,
	}
}

// wsToHTTP 把 WS 端点 URL 转成 HTTP base URL（剥掉 /agent 路径，换 scheme）。
// "wss://host:7780/agent" → "https://host:7780"
// "ws://host:7780/agent"  → "http://host:7780"
func wsToHTTP(wsURL string) string {
	u := wsURL
	u = strings.Replace(u, "wss://", "https://", 1)
	u = strings.Replace(u, "ws://", "http://", 1)
	// 剥掉 /agent 后缀（enroll 是 HTTP REST，不在 WS 路径）
	u = strings.TrimSuffix(u, "/agent")
	return u
}

// renew 用现有 mTLS 证书向 Relay /api/renew 续签(W7:不依赖一次性 token)。
func (a *AgentCerts) renew(ctx context.Context, agentID string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("生成密钥失败: %w", err)
	}
	csrTmpl := &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: agentID},
		DNSNames: []string{agentID},
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, csrTmpl, key)
	if err != nil {
		return fmt.Errorf("创建 CSR 失败: %w", err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	renewURL := wsToHTTP(a.relayURL) + "/api/renew"
	client := &http.Client{Timeout: enrollHTTPTimeout, Transport: &http.Transport{TLSClientConfig: a.TLSConfig()}}
	respBody, err := a.postCSR(ctx, "renew", renewURL, map[string]string{"csr_pem": string(csrPEM)}, client)
	if err != nil {
		return err
	}
	// 先确认交回的东西都 usable,再落盘:续签写到一半失败,磁盘上就是「新证书 + 旧 CA」这种配不上的组合,
	// 下次启动加载失败、只能重新注册(而注册令牌多半已经用掉了)。
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("私钥编码失败: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	cert, pool, err := parseIssued(respBody.CertPEM, string(keyPEM), respBody.CAPEM)
	if err != nil {
		return fmt.Errorf("renew %w", err)
	}
	if err := atomicWriteFile(a.certPath, []byte(respBody.CertPEM), 0644); err != nil {
		return err
	}
	if err := atomicWriteFile(a.keyPath, keyPEM, 0600); err != nil {
		return err
	}
	if err := atomicWriteFile(a.caPath, []byte(respBody.CAPEM), 0644); err != nil {
		return err
	}
	a.cert = cert
	a.caPool = pool
	log.Printf("[enroll] 证书续签成功(经 /api/renew),有效期至 %s",
		time.Unix(respBody.ExpiresAt, 0).Format("2006-01-02 15:04:05"))
	return nil
}

// atomicWriteFile 原子写文件(先写临时文件、再改名):读到的要么是完整的新内容,要么还是原来的。
// 改名前先把数据刷到磁盘——只改名不刷,断电后文件可能大小是对的、内容是空的(改名记在文件系统的
// 日志里,数据不会跟着落盘);配置文件、证书、自更新的 .bak 都走这里。
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
