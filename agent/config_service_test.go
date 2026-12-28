package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	svc "github.com/kardianos/service"

	"github.com/V-T-V/reins/proto"
)

// 第五轮第八批(Agent 配置与服务控制)。每一组都是先在旧代码上取红、再修的;红法:先留一个只转发的入口
// (行为不变),用例打在它上面——红的只能是行为,不是「函数还不存在」。

// useConfigDir 把配置文件目录指到临时目录,用例之间互不影响。
func useConfigDir(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0600); err != nil {
			t.Fatalf("写配置文件: %v", err)
		}
	}
	old := configFileDir
	configFileDir = func() string { return dir }
	t.Cleanup(func() { configFileDir = old })
	return dir
}

// TestReadConfigAcceptsDurationStrings 注释里推荐的 "1h" / "30m" 写法要能读;整数(纳秒)照旧。
func TestReadConfigAcceptsDurationStrings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cases := []struct {
		name                  string
		body                  string
		heartbeat, autoUpdate time.Duration
	}{
		{"注释里推荐的写法", `{"relay_url":"ws://r:7780/agent","heartbeat":"30s","auto_update":"1h"}`, 30 * time.Second, time.Hour},
		{"分钟", `{"auto_update":"30m"}`, 15 * time.Second, 30 * time.Minute},
		{"带小数的小时", `{"auto_update":"1.5h"}`, 15 * time.Second, 90 * time.Minute},
		{"整数仍是纳秒", `{"heartbeat":20000000000,"auto_update":1800000000000}`, 20 * time.Second, 30 * time.Minute},
		{"不写就用默认", `{}`, 15 * time.Second, 0},
	}
	for _, c := range cases {
		if err := os.WriteFile(path, []byte(c.body), 0600); err != nil {
			t.Fatalf("%s: 写配置文件: %v", c.name, err)
		}
		cfg, err := readConfigFile(path, DefaultConfig())
		if err != nil {
			t.Errorf("%s: %s 解析失败: %v", c.name, c.body, err)
			continue
		}
		if cfg.Heartbeat != c.heartbeat {
			t.Errorf("%s: heartbeat = %v, 期望 %v", c.name, cfg.Heartbeat, c.heartbeat)
		}
		if cfg.AutoUpdateInterval != c.autoUpdate {
			t.Errorf("%s: auto_update = %v, 期望 %v", c.name, cfg.AutoUpdateInterval, c.autoUpdate)
		}
	}
	// 写错的串要点名是哪个字段
	for field, body := range map[string]string{
		"heartbeat":   `{"heartbeat":"1x"}`,
		"auto_update": `{"auto_update":"soon"}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := readConfigFile(path, DefaultConfig())
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: 期望报错并点名 %s,得到 %v", body, field, err)
		}
	}
	// 存回文件时还是整数(回滚到旧版本时旧 Agent 也读得懂)
	b, err := json.Marshal(Config{Heartbeat: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"heartbeat":90000000000`) {
		t.Errorf("heartbeat 存回文件应当还是纳秒整数,得到 %s", b)
	}
}

// TestServiceConfigNeutralizesDangerousValues 服务模式没有人看着:配置里把秒数写成整数(100 = 100 纳秒)时,
// 生效的配置要落在安全范围里,而不是心跳每秒上万条、自动更新把 Relay 的接口打满。
func TestServiceConfigNeutralizesDangerousValues(t *testing.T) {
	dir := useConfigDir(t, `{"relay_url":"ws://r:7780/agent","agent_id":"a1","heartbeat":100,"auto_update":200}`)
	cfg, notes, err := loadServiceConfig(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("读配置: %v", err)
	}
	if cfg.Heartbeat < 5*time.Second {
		t.Errorf("heartbeat = %v:过短,心跳会每秒发上万条(写的人以为 100 是 100 秒)", cfg.Heartbeat)
	}
	if cfg.AutoUpdateInterval != 0 && cfg.AutoUpdateInterval < time.Minute {
		t.Errorf("auto_update = %v:过短,轮询会把 Relay 的 /api/updates/latest 打满", cfg.AutoUpdateInterval)
	}
	if len(notes) < 2 {
		t.Errorf("改了两处却只记了 %d 条说明(%v)——没人看着,至少日志里要说", len(notes), notes)
	}
	for _, want := range []string{"heartbeat", "auto_update"} {
		found := false
		for _, n := range notes {
			found = found || strings.Contains(n, want)
		}
		if !found {
			t.Errorf("说明里没有提到 %s: %v", want, notes)
		}
	}

	// 合法的配置原样生效,一条说明都不该有
	ok := useConfigDir(t, `{"relay_url":"ws://r:7780/agent","agent_id":"a1","heartbeat":20000000000,"auto_update":1800000000000,"max_concurrent_tasks":-1,"role":"slave"}`)
	cfg, notes, err = loadServiceConfig(filepath.Join(ok, "config.json"))
	if err != nil {
		t.Fatalf("读配置: %v", err)
	}
	if cfg.Heartbeat != 20*time.Second || cfg.AutoUpdateInterval != 30*time.Minute || cfg.MaxConcurrentTasks != -1 || cfg.Role != "slave" {
		t.Errorf("合法的配置被改了: heartbeat=%v auto_update=%v max=%d role=%q", cfg.Heartbeat, cfg.AutoUpdateInterval, cfg.MaxConcurrentTasks, cfg.Role)
	}
	if len(notes) != 0 {
		t.Errorf("合法的配置不该有说明,得到 %v", notes)
	}
}

// recordingService 只记下自己被当成哪个服务造出来的;其余方法都是空操作。
type recordingService struct {
	svc.Service
	names []string
}

func (r *recordingService) Start() error                { return nil }
func (r *recordingService) Stop() error                 { return nil }
func (r *recordingService) Uninstall() error            { return nil }
func (r *recordingService) Status() (svc.Status, error) { return svc.StatusStopped, nil }

// useRecordingService 把「建服务」换成假的,返回记录器。
func useRecordingService(t *testing.T) *recordingService {
	t.Helper()
	rec := &recordingService{}
	old := serviceNew
	serviceNew = func(_ svc.Interface, c *svc.Config) (svc.Service, error) {
		rec.names = append(rec.names, c.Name)
		return rec, nil
	}
	t.Cleanup(func() { serviceNew = old })
	return rec
}

// TestServiceCommandsUseTheConfiguredServiceName uninstall / stop / status / start 管的是「这台机器上装的那个服务」:
// 按 -role slave 装的服务叫 reins-slave,这四个命令得从配置文件里读出来,而不是写死 reins-agent。
func TestServiceCommandsUseTheConfiguredServiceName(t *testing.T) {
	for _, c := range []struct{ role, want string }{
		{"slave", "reins-slave"},
		{"master", "reins-master"},
		{"", "reins-agent"},
	} {
		t.Run("role="+c.role, func(t *testing.T) {
			body := `{"relay_url":"ws://r:7780/agent","agent_id":"a1","role":"` + c.role + `"`
			if c.role == "master" {
				body += `,"slave_exe_dir":"C:/reins-slave"`
			}
			body += `}`
			useConfigDir(t, body)
			rec := useRecordingService(t)
			for _, cmd := range []string{"status", "stop", "uninstall", "start"} {
				rec.names = nil
				if code := run([]string{cmd}); code != 0 {
					t.Fatalf("%s: 退出码 %d", cmd, code)
				}
				if len(rec.names) != 1 || rec.names[0] != c.want {
					t.Errorf("%s 操作的服务是 %v,期望 %s(配置里的角色是 %q)", cmd, rec.names, c.want, c.role)
				}
			}
		})
	}
	// 没有配置文件(或读不懂)时退回老名字 reins-agent,命令本身不报错
	t.Run("没有配置文件", func(t *testing.T) {
		useConfigDir(t, `{not json`)
		rec := useRecordingService(t)
		if code := run([]string{"status"}); code != 0 {
			t.Fatalf("退出码 %d", code)
		}
		if len(rec.names) != 1 || rec.names[0] != "reins-agent" {
			t.Errorf("得到 %v,期望 [reins-agent]", rec.names)
		}
	})
	// 显式写了 service_name 就用它
	t.Run("显式 service_name", func(t *testing.T) {
		useConfigDir(t, `{"agent_id":"a1","service_name":"reins-prod-01"}`)
		rec := useRecordingService(t)
		if code := run([]string{"status"}); code != 0 {
			t.Fatalf("退出码 %d", code)
		}
		if len(rec.names) != 1 || rec.names[0] != "reins-prod-01" {
			t.Errorf("得到 %v,期望 [reins-prod-01]", rec.names)
		}
	})
}

// TestEnrollRejectsMalformedRelayURL relay_url 里有空格这类非法字符时,注册要报错,不能 panic。
func TestEnrollRejectsMalformedRelayURL(t *testing.T) {
	c := NewAgentCerts("wss://relay example.com/agent", t.TempDir())
	err := c.enroll(context.Background(), "agent-1", "tok")
	if err == nil {
		t.Fatal("URL 里有空格,应当报错")
	}
	// renew 走的是同一套 URL
	err = c.renew(context.Background(), "agent-1")
	if err == nil {
		t.Fatal("renew 用的 URL 同样非法,应当报错")
	}
}

// TestEnrollHasItsOwnTimeout 对端收下连接却不回,注册不能一直等:调用方给的 ctx 可能没有截止时间
// (服务模式的 ctx 只在停止时取消——Relay 那头被防火墙悄悄丢包时,Agent 会永远停在「服务在跑、就是不上线」)。
func TestEnrollHasItsOwnTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	old := enrollHTTPTimeout
	enrollHTTPTimeout = 200 * time.Millisecond
	t.Cleanup(func() { enrollHTTPTimeout = old })

	c := NewAgentCerts(srv.URL+"/agent", t.TempDir())
	done := make(chan error, 1)
	go func() { done <- c.enroll(context.Background(), "agent-1", "tok") }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("对端不回,应当超时报错")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("注册没有自己的超时:对端不回就一直等")
	}
}

// newTestCA 造一个只在这个用例里有效的 CA。
func newTestCA(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "reins-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, tmpl, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// signCSR 替假的 Relay 给请求里的 CSR 签一张证书。
func signCSR(t *testing.T, caKey *ecdsa.PrivateKey, ca *x509.Certificate, body []byte) string {
	t.Helper()
	var req proto.Enroll
	if err := json.Unmarshal(body, &req); err != nil {
		t.Errorf("请求体不是 Enroll: %v", err)
		return ""
	}
	blk, _ := pem.Decode([]byte(req.CSRPEM))
	if blk == nil {
		t.Error("请求体里没有 CSR")
		return ""
	}
	csr, err := x509.ParseCertificateRequest(blk.Bytes)
	if err != nil {
		t.Errorf("CSR 解析失败: %v", err)
		return ""
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      csr.Subject,
		DNSNames:     csr.DNSNames,
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, csr.PublicKey, caKey)
	if err != nil {
		t.Errorf("签证书失败: %v", err)
		return ""
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// TestEnrollRejectsUnusableCA Relay 交回的 CA 一张证书都解析不出来时,注册不能报成功——
// 报了成功,之后连 Relay 会因为「签发机构未知」一直失败,而且再也不会重新注册。
func TestEnrollRejectsUnusableCA(t *testing.T) {
	caKey, caTmpl, caPEM := newTestCA(t)
	var badCA atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer srv.Close()

	if err := NewAgentCerts(srv.URL+"/agent", t.TempDir()).enroll(context.Background(), "agent-1", "tok"); err != nil {
		t.Fatalf("CA 正常时注册应当成功: %v", err)
	}
	badCA.Store(true)
	if err := NewAgentCerts(srv.URL+"/agent", t.TempDir()).enroll(context.Background(), "agent-1", "tok"); err == nil {
		t.Fatal("CA 一张证书都解析不出来,注册却报了成功")
	}
}

// TestSetupAgentCertsRetriesUntilTheContextEnds 服务模式下注册失败要重试:此前只记一条日志就带着「没有证书」
// 去连,之后一直连不上,直到有人重启服务(断电后 Agent 比 Relay 先起来就会这样)。
func TestSetupAgentCertsRetriesUntilTheContextEnds(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	oldDir, oldDelay := agentCertsDir, certRetryDelay
	agentCertsDir = func() string { return t.TempDir() }
	certRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agentCertsDir, certRetryDelay = oldDir, oldDelay })

	cfg := Config{RelayURL: srv.URL + "/agent", AgentID: "agent-1", Token: "tok", MTLS: true}
	a := NewAgent(cfg, nil)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	err := setupAgentCertsWithRetry(ctx, a, cfg)
	if err == nil {
		t.Fatal("Relay 一直回 500,不该报成功")
	}
	if n := hits.Load(); n < 3 {
		t.Errorf("Relay 一直失败时只试了 %d 次——此后再也不试,Agent 永远上不了线", n)
	}
	if a.certs != nil {
		t.Error("没有拿到证书,不该给 Agent 注入证书")
	}
}

// TestSetupAgentCertsSucceedsAfterTransientFailures 前几次失败、之后 Relay 恢复:拿到证书、不再重试、正常返回。
func TestSetupAgentCertsSucceedsAfterTransientFailures(t *testing.T) {
	caKey, caTmpl, caPEM := newTestCA(t)
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(proto.EnrollResp{
			AgentID: "agent-1", CertPEM: signCSR(t, caKey, caTmpl, body), CAPEM: caPEM,
			ExpiresAt: time.Now().Add(time.Hour).Unix(), Success: true,
		})
	}))
	defer srv.Close()
	oldDir, oldDelay := agentCertsDir, certRetryDelay
	agentCertsDir = func() string { return t.TempDir() }
	certRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agentCertsDir, certRetryDelay = oldDir, oldDelay })

	cfg := Config{RelayURL: srv.URL + "/agent", AgentID: "agent-1", Token: "tok", MTLS: true}
	a := NewAgent(cfg, nil)
	time.AfterFunc(60*time.Millisecond, func() { healthy.Store(true) })
	if err := setupAgentCertsWithRetry(context.Background(), a, cfg); err != nil {
		t.Fatalf("Relay 恢复后应当注册成功: %v", err)
	}
	if a.certs == nil || a.certs.TLSConfig() == nil {
		t.Fatal("注册成功后 Agent 应当带着证书")
	}
	// 非 mTLS 模式什么都不做
	if err := setupAgentCertsWithRetry(context.Background(), NewAgent(Config{}, nil), Config{}); err != nil {
		t.Errorf("非 mTLS 模式应当直接返回: %v", err)
	}
}
