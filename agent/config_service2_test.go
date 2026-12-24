package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// 第五轮第八批(Agent 配置与服务控制)后半:Relay 明确拒绝时不重试、续签、落盘。

// TestSetupAgentCertsGivesUpWhenTheRelayRefuses Relay 明确拒绝(令牌无效 401、Relay 没开 mTLS 503)时重试也不会变:
// 只试一次就返回,调用方按老办法处理(带着 token 去连——Relay 没开 mTLS 时这样连得上)。
func TestSetupAgentCertsGivesUpWhenTheRelayRefuses(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "no", code)
		}))
		oldDir, oldDelay := agentCertsDir, certRetryDelay
		agentCertsDir = func() string { return t.TempDir() }
		certRetryDelay = time.Hour // 重试的话会被这条卡住,用例就会超时
		cfg := Config{RelayURL: srv.URL + "/agent", AgentID: "agent-1", Token: "tok", MTLS: true}

		done := make(chan error, 1)
		go func() { done <- setupAgentCertsWithRetry(context.Background(), NewAgent(cfg, nil), cfg) }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("HTTP %d:Relay 拒绝了,不该报成功", code)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("HTTP %d:Relay 明确拒绝却在重试", code)
		}
		srv.Close()
		agentCertsDir, certRetryDelay = oldDir, oldDelay
		if n := hits.Load(); n != 1 {
			t.Errorf("HTTP %d:应当只试 1 次,实际 %d 次", code, n)
		}
	}
}

// newRelayPair 造两个共用一个 CA 的假 Relay:明文入口给注册用,TLS 入口给续签用
// (AgentCerts 校验服务端证书时用的名字是 reins-relay)。badCA 置真后交回的 CA 是一串废话。
func newRelayPair(t *testing.T) (plainURL, tlsURL string, badCA *atomic.Bool, caPEM string) {
	t.Helper()
	caKey, caTmpl, caPEM := newTestCA(t)
	badCA = &atomic.Bool{}
	issue := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		resp := proto.EnrollResp{
			AgentID:   "agent-1",
			CertPEM:   signCSR(t, caKey, caTmpl, body),
			CAPEM:     caPEM,
			ExpiresAt: time.Now().Add(time.Hour).Unix(),
			Success:   true,
		}
		if badCA.Load() {
			resp.CAPEM = "this is not a certificate"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}
	plain := httptest.NewServer(http.HandlerFunc(issue))
	t.Cleanup(plain.Close)

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "reins-relay"},
		DNSNames:     []string{"reins-relay"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTmpl, caTmpl, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	secure := httptest.NewUnstartedServer(http.HandlerFunc(issue))
	secure.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	secure.StartTLS()
	t.Cleanup(secure.Close)
	return plain.URL + "/agent", secure.URL + "/agent", badCA, caPEM
}

// TestRenewRejectsUnusableCA 续签时 Relay 交回的 CA 解析不出证书:要报错,而且磁盘上的证书 / CA 一张都不能动——
// 此时注册令牌多半已经用掉,把磁盘上的那一套换成配不上的组合,下次启动就再也起不来。
func TestRenewRejectsUnusableCA(t *testing.T) {
	plainURL, tlsURL, badCA, caPEM := newRelayPair(t)
	dir := t.TempDir()
	c := NewAgentCerts(plainURL, dir)
	if err := c.enroll(context.Background(), "agent-1", "tok"); err != nil {
		t.Fatalf("注册应当成功: %v", err)
	}
	snapshot := func() map[string]string {
		out := map[string]string{}
		for _, p := range []string{c.certPath, c.keyPath, c.caPath} {
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("读 %s: %v", p, err)
			}
			out[p] = string(b)
		}
		return out
	}
	before := snapshot()
	c.relayURL = tlsURL
	badCA.Store(true)
	if err := c.renew(context.Background(), "agent-1"); err == nil {
		t.Fatal("CA 一张证书都解析不出来,续签却报了成功")
	}
	for p, want := range before {
		if got, _ := os.ReadFile(p); string(got) != want {
			t.Errorf("续签失败后 %s 被换掉了", filepath.Base(p))
		}
	}
	if before[c.caPath] != caPEM {
		t.Errorf("前提不成立:磁盘上的 CA 应当是注册时那一张")
	}
	// Relay 正常时续签成功,磁盘上的三样都换成了新的
	badCA.Store(false)
	if err := c.renew(context.Background(), "agent-1"); err != nil {
		t.Fatalf("Relay 正常时续签应当成功: %v", err)
	}
	after := snapshot()
	if after[c.certPath] == before[c.certPath] || after[c.keyPath] == before[c.keyPath] {
		t.Error("续签成功后证书与私钥应当换成新的")
	}
	if after[c.caPath] != caPEM {
		t.Error("续签后 CA 应当还是 Relay 的那一张")
	}
}

// TestEnrollWritesNothingWhenTheResponseIsUnusable 注册时 Relay 交回的 CA 解析不出证书:报错,数据目录里不留半套文件。
func TestEnrollWritesNothingWhenTheResponseIsUnusable(t *testing.T) {
	plainURL, _, badCA, _ := newRelayPair(t)
	badCA.Store(true)
	c := NewAgentCerts(plainURL, t.TempDir())
	if err := c.enroll(context.Background(), "agent-1", "tok"); err == nil {
		t.Fatal("CA 一张证书都解析不出来,注册却报了成功")
	}
	entries, err := os.ReadDir(c.dataDir)
	if err != nil {
		t.Fatalf("读数据目录: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("注册失败却在数据目录里留了 %d 个文件", len(entries))
	}
}

// TestSaveConfigFileWritesWholeFile 存配置:写完不留临时文件、读得回来;换掉旧文件时也是整份换。
func TestSaveConfigFileWritesWholeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	want := DefaultConfig()
	want.AgentID = "agent-1"
	want.RelayURL = "ws://r:7780/agent"
	if err := saveConfigFile(path, want); err != nil {
		t.Fatalf("写配置: %v", err)
	}
	got, err := readConfigFile(path, Config{})
	if err != nil {
		t.Fatalf("读回: %v", err)
	}
	if got.AgentID != "agent-1" || got.RelayURL != want.RelayURL || got.Heartbeat != want.Heartbeat {
		t.Errorf("读回来不对: %+v", got)
	}
	// 再写一次(内容更短):文件里不能残留上一次的尾巴
	want2 := want
	want2.RelayURL = "ws://x:1/a"
	want2.AgentID = "a"
	if err := saveConfigFile(path, want2); err != nil {
		t.Fatalf("再写一次: %v", err)
	}
	if got, err = readConfigFile(path, Config{}); err != nil || got.AgentID != "a" || got.RelayURL != "ws://x:1/a" {
		t.Errorf("第二次读回来不对: %+v err=%v", got, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "config.json" {
			t.Errorf("目录里多了一个文件: %s", e.Name())
		}
	}
}
