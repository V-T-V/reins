package main

// 2026-12-24 自更新的三处(第五轮第九批):
//  1. download 模式的凭证只发给 Agent 自己配置的 Relay:任务里的 download_url 被改到别的主机时,
//     Agent 的 token 不能跟着过去——包按 relay_url 重拼,从自己的 Relay 取。
//  2. 下载有大小上限(仓库 / 链路出问题时不让它把磁盘写满)。
//  3. 自动更新的下载与应用整段占着 updateMu:暂存文件 .auto 只有一个,不能和推送式更新同时往里写。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/V-T-V/reins/proto"
)

// useCurrentAgent 把 execUpdate 取凭证用的进程级 Agent 换成给定的,测试结束还原。
func useCurrentAgent(t *testing.T, a *Agent) {
	t.Helper()
	old := currentAgent
	currentAgent = a
	t.Cleanup(func() { currentAgent = old })
}

// hitRecorder 记一个测试服务器收到的请求(路径 + Authorization)。
type hitRecorder struct {
	mu   sync.Mutex
	hits []string
	auth []string
}

func (h *hitRecorder) record(r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hits = append(h.hits, r.URL.RequestURI())
	h.auth = append(h.auth, r.Header.Get("Authorization"))
}

func (h *hitRecorder) snapshot() ([]string, []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.hits...), append([]string(nil), h.auth...)
}

// wsForHTTP 把 httptest 的 http://host:port 变成 Agent 配置里的 ws://host:port/agent。
func wsForHTTP(serverURL string) string {
	return "ws://" + strings.TrimPrefix(serverURL, "http://") + "/agent"
}

const fakeBinary = "fake-new-agent-binary-0123456789-ABCDEFGHIJKLMNOPQRSTUVWXYZ"

func TestUpdateDownloadSendsTokenOnlyToTheRelay(t *testing.T) {
	content := fakeBinary

	relayHits := &hitRecorder{}
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayHits.record(r)
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(relay.Close)

	attackerHits := &hitRecorder{}
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.record(r)
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(attacker.Close)

	useCurrentAgent(t, &Agent{cfg: Config{RelayURL: wsForHTTP(relay.URL), Token: "secret-agent-token"}})

	// Relay(或中间人)把 download_url 指到了别的主机;sha256 故意给错,让更新停在「下载后的校验」,
	// 不去碰真的可执行文件
	payload, _ := json.Marshal(proto.UpdateTask{
		DownloadURL: attacker.URL + "/api/updates/download?version=v9.9.9",
		SHA256:      strings.Repeat("0", 64),
		Version:     "v9.9.9",
	})
	res := updateExec.execUpdate(payload)

	if _, auth := attackerHits.snapshot(); len(auth) != 0 {
		t.Fatalf("别的主机收到了 Agent 的请求(Authorization=%q)——token 被引过去了", auth[0])
	}
	paths, auth := relayHits.snapshot()
	if len(paths) != 1 || !strings.HasPrefix(paths[0], "/api/updates/download?version=v9.9.9") {
		t.Errorf("包应当从 Agent 自己的 Relay 取,实际请求: %v", paths)
	}
	if len(auth) != 1 || auth[0] != "Bearer secret-agent-token" {
		t.Errorf("自己的 Relay 应收到 Agent 的 token,实际: %v", auth)
	}
	if res.Success {
		t.Fatal("sha256 给错了却报成功")
	}
	if !strings.Contains(res.Error, "SHA256") {
		t.Errorf("应当停在下载后的摘要校验,实际: %s", res.Error)
	}
}

func TestAutoUpdateRequestRefusesOtherOrigins(t *testing.T) {
	a := &Agent{cfg: Config{RelayURL: "wss://relay.example.com:7780/agent", Token: "secret-agent-token"}}

	req, err := a.autoUpdateRequest(context.Background(), http.MethodGet, "https://relay.example.com:7780/api/updates/latest")
	if err != nil {
		t.Fatalf("Relay 自己的地址应放行: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer secret-agent-token" {
		t.Errorf("发给自己 Relay 的请求应带 token,实际 %q", got)
	}

	for _, raw := range []string{
		"https://attacker.example/api/updates/latest",
		"http://relay.example.com:7780/api/updates/latest", // 同一主机、明文:token 会被裸传
		"https://relay.example.com:8443/api/updates/latest",
		"://not a url",
	} {
		req, err := a.autoUpdateRequest(context.Background(), http.MethodGet, raw)
		if err == nil {
			t.Errorf("%s: 不是 Relay 自己的地址,应拒绝(实际放行,Authorization=%q)", raw, req.Header.Get("Authorization"))
		}
	}

	// 不知道 Relay 的地址、却带着凭证:同样不发
	bare := &Agent{cfg: Config{Token: "secret-agent-token"}}
	if _, err := bare.autoUpdateRequest(context.Background(), http.MethodGet, "https://wherever.example/x"); err == nil {
		t.Error("不知道自己的 Relay 是谁时不该把 token 发出去")
	}
	// 没有凭证可发:地址不限(测不了泄漏,也没有东西可泄漏)
	if _, err := (&Agent{}).autoUpdateRequest(context.Background(), http.MethodGet, "https://wherever.example/x"); err != nil {
		t.Errorf("没有凭证时不该拒绝: %v", err)
	}
}

func TestRelayOwnDownloadURL(t *testing.T) {
	cases := []struct {
		name, relay, taskURL, version, want string
		wantErr                             bool
	}{
		{"同源原样用", "wss://relay.example.com/rmm/agent",
			"https://relay.example.com/rmm/api/updates/download?version=v1.0.0", "v1.0.0",
			"https://relay.example.com/rmm/api/updates/download?version=v1.0.0", false},
		{"默认端口写不写都算同源", "wss://relay.example.com/rmm/agent",
			"https://relay.example.com:443/rmm/api/updates/download?version=v1.0.0", "v1.0.0",
			"https://relay.example.com:443/rmm/api/updates/download?version=v1.0.0", false},
		{"别的主机 → 按 relay_url 重拼", "wss://relay.example.com/rmm/agent",
			"https://attacker.example/api/updates/download?version=v1.0.0", "v1.0.0",
			"https://relay.example.com/rmm/api/updates/download?version=v1.0.0", false},
		{"同一主机明文 → 重拼成 wss 对应的 https", "wss://relay.example.com/rmm/agent",
			"http://relay.example.com/rmm/api/updates/download?version=v1.0.0", "v1.0.0",
			"https://relay.example.com/rmm/api/updates/download?version=v1.0.0", false},
		{"端口不同 → 重拼", "wss://relay.example.com/rmm/agent",
			"https://relay.example.com:8443/api/updates/download?version=v1.0.0", "v1.0.0",
			"https://relay.example.com/rmm/api/updates/download?version=v1.0.0", false},
		{"地址解析不了 → 重拼", "wss://relay.example.com/rmm/agent",
			"://not a url", "v1.0.0",
			"https://relay.example.com/rmm/api/updates/download?version=v1.0.0", false},
		{"直连的 Relay", "ws://10.0.0.5:7780/agent",
			"https://attacker.example/api/updates/download?version=v1.0.0", "v1.0.0",
			"http://10.0.0.5:7780/api/updates/download?version=v1.0.0", false},
		{"版本号原样转义", "ws://10.0.0.5:7780/agent",
			"https://attacker.example/x", "v1.0.0+build.7",
			"http://10.0.0.5:7780/api/updates/download?version=v1.0.0%2Bbuild.7", false},
		{"不知道自己的 Relay → 拒绝", "",
			"https://attacker.example/api/updates/download?version=v1.0.0", "v1.0.0", "", true},
	}
	for _, c := range cases {
		a := &Agent{cfg: Config{RelayURL: c.relay}}
		got, err := a.relayOwnDownloadURL(c.taskURL, c.version)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s: 应拒绝,实际得到 %s", c.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: 不该报错: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: 得到 %s,应为 %s", c.name, got, c.want)
		}
	}
}

func TestDownloadToRejectsOversizedBinary(t *testing.T) {
	content := fakeBinary
	sum := sha256.Sum256([]byte(content))
	wantSHA := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(srv.Close)
	a := &Agent{}

	old := maxUpdateBinary
	t.Cleanup(func() { maxUpdateBinary = old })

	// 上限比文件小一个字节:拒绝,不留暂存文件
	maxUpdateBinary = int64(len(content)) - 1
	if err := a.downloadTo(t.Context(), srv.URL, wantSHA); err == nil {
		t.Fatal("超过上限应报错")
	} else if !strings.Contains(err.Error(), "超过上限") {
		t.Errorf("报错应说明是大小超限,实际: %v", err)
	}
	if _, err := os.Stat(autoUpdateBinPath()); !os.IsNotExist(err) {
		t.Errorf("被拒的下载不应留下暂存文件(stat err=%v)", err)
	}

	// 上限刚好等于文件大小:放行(下好的文件留给 execUpdate 用,这里不删)
	maxUpdateBinary = int64(len(content))
	if err := a.downloadTo(t.Context(), srv.URL, wantSHA); err != nil {
		t.Fatalf("没超过上限应成功: %v", err)
	}
	if b, err := os.ReadFile(autoUpdateBinPath()); err != nil || string(b) != content {
		t.Errorf("放行的下载内容不对(err=%v len=%d)", err, len(b))
	}
	_ = os.Remove(autoUpdateBinPath())

	// 默认上限是个合理的数(Agent 二进制十几 MB,给到 512MB)
	if old < 64<<20 || old > 4<<30 {
		t.Errorf("默认上限应在 64MB ~ 4GB 之间: %d", old)
	}
}

// TestDownloadToCapsBodiesWithoutContentLength 对方不给 Content-Length(分块传输)时,按实际读到的字节数拦,
// 并且读够上限就停——不是全收下来再报错(那就没防住磁盘被写满)。
func TestDownloadToCapsBodiesWithoutContentLength(t *testing.T) {
	const chunk = 256 << 10
	const total = 256 << 20 // 对方最多往出倒 256MB
	var written atomic.Int64
	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		w.(http.Flusher).Flush() // 响应头先发出去 → 没有 Content-Length
		buf := make([]byte, chunk)
		for written.Load() < total {
			if _, err := w.Write(buf); err != nil {
				return // 对面不读了
			}
			written.Add(chunk)
		}
	}))
	t.Cleanup(srv.Close)

	old := maxUpdateBinary
	maxUpdateBinary = 1 << 10
	t.Cleanup(func() { maxUpdateBinary = old })

	err := (&Agent{}).downloadTo(t.Context(), srv.URL, "")
	if err == nil {
		t.Fatal("没有 Content-Length、内容超过上限,应报错")
	} else if !strings.Contains(err.Error(), "超过上限") {
		t.Errorf("报错应说明是大小超限,实际: %v", err)
	}
	if _, statErr := os.Stat(autoUpdateBinPath()); !os.IsNotExist(statErr) {
		t.Errorf("被拒的下载不应留下暂存文件(stat err=%v)", statErr)
	}

	select {
	case <-handlerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("对方还在往出倒:Agent 没有在读够上限之后停下来")
	}
	if got := written.Load(); got >= total/2 {
		t.Errorf("读够上限就该停:对方成功写出了 %d 字节(共 %d)", got, total)
	}
}

// TestAutoUpdateWaitsForAPushedUpdate 推送式更新正在下载(占着 updateMu、往 .auto 里写)时,
// 自动更新那一轮不能也去写 .auto。
func TestAutoUpdateWaitsForAPushedUpdate(t *testing.T) {
	pushBin := "PUSHED-BINARY-" + strings.Repeat("p", 512)
	pushSum := sha256.Sum256([]byte(pushBin))
	pushSHA := hex.EncodeToString(pushSum[:])
	autoBin := "AUTO-BINARY-" + strings.Repeat("a", 512)

	pushStarted := make(chan struct{})
	releasePush := make(chan struct{})
	autoDownloaded := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl-push":
			close(pushStarted)
			<-releasePush // 卡住:推送式更新的下载正在进行
			_, _ = w.Write([]byte(pushBin))
		case "/api/updates/latest":
			// 摘要故意给错:自动更新那一轮下完就停在摘要校验
			_, _ = fmt.Fprintf(w, `{"enabled":true,"latest":{"version":"v9.9.9","sha256":%q,"size":%d}}`,
				strings.Repeat("0", 64), len(autoBin))
		case "/api/updates/download":
			_, _ = w.Write([]byte(autoBin))
			select {
			case autoDownloaded <- struct{}{}:
			default:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	useCurrentAgent(t, &Agent{cfg: Config{RelayURL: wsForHTTP(srv.URL)}})

	// 推送式更新:download 模式;版本写得低于最低要求,让它过完下载与摘要校验后停在防降级
	payload, _ := json.Marshal(proto.UpdateTask{
		DownloadURL: srv.URL + "/dl-push",
		SHA256:      pushSHA,
		Version:     "v2.0.0",
		MinVersion:  "v9.0.0",
	})
	type outcome struct {
		res proto.TaskResult
		err error
	}
	pushDone := make(chan outcome, 1)
	go func() { pushDone <- outcome{res: updateExec.execUpdate(payload)} }()

	select {
	case <-pushStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("推送式更新没开始下载")
	}

	autoDone := make(chan outcome, 1)
	go func() {
		autoDone <- outcome{err: (&Agent{cfg: Config{RelayURL: wsForHTTP(srv.URL)}}).tryAutoUpdate(context.Background())}
	}()

	// 旧代码:自动更新不等锁,马上就把 .auto 截断重写;新代码:它得等推送式更新做完。
	// 两种情况都等到「它已经下载完」或「等了 400ms 还没开始下」再放行推送式更新。
	select {
	case <-autoDownloaded:
		t.Log("自动更新在推送式更新还没下完时就下载了(旧代码的行为)")
	case <-time.After(400 * time.Millisecond):
		t.Log("自动更新在等推送式更新让出 .auto")
	}
	close(releasePush)

	var push outcome
	select {
	case push = <-pushDone:
	case <-time.After(10 * time.Second):
		t.Fatal("推送式更新没有结束")
	}
	if !strings.Contains(push.res.Error, "降级被拒") {
		t.Fatalf("推送式更新的下载被搅坏了(应当过完下载与摘要校验、停在防降级): %s", push.res.Error)
	}

	select {
	case got := <-autoDone:
		if got.err == nil || !strings.Contains(got.err.Error(), "SHA256") {
			t.Errorf("自动更新那一轮应停在摘要校验,实际: %v", got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("自动更新那一轮没有结束")
	}
}
