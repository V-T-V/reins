// Package main — Relay 版本仓库(Agent 二进制分发)。
//
// 管理 Agent 二进制版本:
//   - data/agent-binaries/<version>.exe + <version>.sha256
//   - GET /api/updates 列出可用版本
//   - POST /api/updates/upload 上传新版本
//   - POST /api/updates/apply 触发指定 Agent 更新(下发 update 任务)
//
// 仓库是文件系统态(单 Relay 部署),不持久化到 bbolt(版本文件本身就是持久化)。
package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/V-T-V/reins/proto"
)

// UpdateRepo Agent 二进制版本仓库。
type UpdateRepo struct {
	dir string // data/agent-binaries/
}

// NewUpdateRepo 构造仓库,确保目录存在。
func NewUpdateRepo(dataDir string) (*UpdateRepo, error) {
	dir := filepath.Join(dataDir, "agent-binaries")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	return &UpdateRepo{dir: dir}, nil
}

// VersionInfo 版本元信息。
type VersionInfo struct {
	Version   string `json:"version"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"created_at"`
}

// List 列出所有可用版本(按版本号降序)。
func (r *UpdateRepo) List() []VersionInfo {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return nil
	}
	var infos []VersionInfo
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".exe") && !strings.HasSuffix(e.Name(), ".agent") {
			continue
		}
		version := strings.TrimSuffix(strings.TrimSuffix(e.Name(), ".exe"), ".agent")
		info, _ := e.Info()
		sha := r.readSHA(version)
		infos = append(infos, VersionInfo{
			Version:   version,
			SHA256:    sha,
			Size:      info.Size(),
			CreatedAt: info.ModTime().UnixMilli(),
		})
	}
	// 按版本降序(最新在前)——数值感知:v10.0.0 > v2.0.0。
	// 纯字典序会把 v10 排在 v2 之前(测试 TestUpdateRepoList 逮住)。
	sort.SliceStable(infos, func(i, j int) bool {
		return compareVersions(infos[i].Version, infos[j].Version) > 0
	})
	return infos
}

// compareVersions 数值感知的版本比较(a>b 返回 1,a<b 返回 -1,相等 0)。
// 按非数字字符切分段,数字段按数值比("10">"2"),非数字段按字典序;
// 自动生成的 "v20060102-150405" 时间戳版本天然兼容(等宽数字段)。
func compareVersions(a, b string) int {
	as := splitVersionFields(a)
	bs := splitVersionFields(b)
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var av, bv string
		if i < len(as) {
			av = as[i]
		}
		if i < len(bs) {
			bv = bs[i]
		}
		ai, aerr := strconvAtoi(av)
		bi, berr := strconvAtoi(bv)
		if aerr == nil && berr == nil {
			if ai != bi {
				if ai > bi {
					return 1
				}
				return -1
			}
			continue
		}
		if av != bv {
			if av > bv {
				return 1
			}
			return -1
		}
	}
	return 0
}

// splitVersionFields 把版本串按非数字字符切成字段(v1.2.0 → [1 2 0])。
func splitVersionFields(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r < '0' || r > '9' })
}

// strconvAtoi 包装 strconv.Atoi(空串返回错误)。
func strconvAtoi(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	return strconv.Atoi(s)
}

// readSHA 读版本对应的 .sha256 文件。
func (r *UpdateRepo) readSHA(version string) string {
	data, err := os.ReadFile(filepath.Join(r.dir, version+".sha256"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// validVersion 版本号白名单:字母数字与 `. _ -`,1..64 字符,不以 `.` 开头、不含 `..`。
// version 直接拼进落盘路径:此前 `?version=..\..\x` 能把 .exe 写到仓库目录之外——包括公开下发、
// 被 install.ps1 无校验下载并装成服务的 /dl/reins-agent.exe;下载端点同理可读主机上任意 .exe。
func validVersion(v string) bool {
	if v == "" || len(v) > 64 || v[0] == '.' || strings.Contains(v, "..") {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		allowed := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !allowed {
			return false
		}
	}
	return true
}

// updateClock 是自动版本号取时间的地方(测试里钉住)。
var updateClock = time.Now

// Save 保存上传的二进制 + 计算 SHA256。
// 返回 (version, sha256, error)。显式 dev 版本拒收(未版本化构建推上生产
// = 版本比较/防降级全部失效,线上实测就有 agent 跑在 dev 上)。
//
// 显式版本号同名覆盖(既有行为)。自动版本号(没传 version)不许与仓库里已有的版本重名:同一秒里的
// 第二次上传得到 v<日期>-<时分秒>-2、-3 …——此前拿到同一个名字,os.Create 把上一次的二进制截掉重写,
// 两次都回「上传成功」,仓库里只剩后传的那份(并发上传时是几份内容交错写进同一个文件)。
func (r *UpdateRepo) Save(version string, reader io.Reader) (string, string, error) {
	auto := version == ""
	if auto {
		version = "v" + updateClock().Format("20060102-150405")
	}
	if !validVersion(version) {
		return "", "", fmt.Errorf("非法的版本号 %q(仅允许字母数字与 . _ -,且不以 . 开头)", version)
	}
	if version == "dev" {
		return "", "", fmt.Errorf("拒绝 dev 版本(未注入版本号的构建):用 -ldflags -X main.version=vX.Y.Z 构建或显式传有意义版本")
	}
	f, saved, err := r.createBinary(version, auto)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	binPath := filepath.Join(r.dir, saved+".exe")
	shaPath := filepath.Join(r.dir, saved+".sha256")

	// 流式写文件 + 算 hash
	h := sha256.New()
	w := io.MultiWriter(f, h)
	if _, err := io.Copy(w, reader); err != nil {
		// 先关再删:Windows 上打开着的文件删不掉(共享冲突)。此前删的时候文件还开着、删不掉也不看结果——上传到一半断了
		// (客户端断线)就在版本仓库里留下半截的 .exe,List() 把它当一个版本列出来;显式版本号重传失败时,半截的还会
		// 顶掉原来的那个版本。(2026-12-28 第五轮第四十五批,新用例抓到的)
		_ = f.Close()
		os.Remove(binPath)
		return "", "", err
	}
	sha := hex.EncodeToString(h.Sum(nil))
	os.WriteFile(shaPath, []byte(sha), 0644)
	return saved, sha, nil
}

// autoVersionTries 是自动版本号撞名后最多试多少个序号。
const autoVersionTries = 10000

// beforeCreateBinary 在打开落盘文件之前调用(测试里把并发的上传卡在「查完重、还没创建」的窗口上);生产里是 nil。
var beforeCreateBinary func()

// createBinary 打开落盘用的二进制文件,返回文件与最终用的版本号。
// 显式版本号:同名覆盖(截断重写)。自动版本号:名字已被占用(二进制 / 另一种扩展名 / 只剩 sha256 旁车)
// 就换下一个——<版本>-2、-3 …;创建用「不存在才创建」,并发的两次上传查重时都查不到对方,也不会落到同一个文件。
func (r *UpdateRepo) createBinary(version string, auto bool) (*os.File, string, error) {
	for n := 1; ; n++ {
		name := version
		if n > 1 {
			if n > autoVersionTries {
				return nil, "", fmt.Errorf("自动版本号 %s 撞名的太多(%d 个),换一个时间再传", version, autoVersionTries)
			}
			name = version + "-" + strconv.Itoa(n)
		}
		openFlags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		if auto {
			if r.versionTaken(name) {
				continue
			}
			openFlags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
		}
		if beforeCreateBinary != nil {
			beforeCreateBinary()
		}
		f, err := os.OpenFile(filepath.Join(r.dir, name+".exe"), openFlags, 0o644)
		if auto && errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		return f, name, nil
	}
}

// versionTaken 仓库里是否已经有这个名字的版本(任一种文件)。
func (r *UpdateRepo) versionTaken(version string) bool {
	for _, ext := range []string{".exe", ".agent", ".sha256"} {
		if _, err := os.Stat(filepath.Join(r.dir, version+ext)); err == nil {
			return true
		}
	}
	return false
}

// BinPath 返回指定版本二进制的完整路径。
func (r *UpdateRepo) BinPath(version string) string {
	if !validVersion(version) {
		return ""
	}
	// 尝试 .exe 和 .agent
	for _, ext := range []string{".exe", ".agent"} {
		p := filepath.Join(r.dir, version+ext)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// handleUpdateList GET /api/updates —— 列出可用版本。
func (r *Relay) handleUpdateList(w http.ResponseWriter, req *http.Request) {
	if err := r.authorize(req); err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.updateRepo == nil {
		writeJSON(w, http.StatusOK, map[string]any{"versions": []any{}, "enabled": false})
		return
	}
	versions := r.updateRepo.List()
	writeJSON(w, http.StatusOK, map[string]any{"versions": versions, "count": len(versions), "enabled": true})
}

// updatePackageLimit 更新包(/api/updates/upload)的大小上限:Agent 的二进制十几 MiB,给到 512 MiB。
// 没有上限时,拿着全局 admin 凭据的客户端可以一直往版本仓库里写(磁盘写满为止)。常量,留给所有者。
var updatePackageLimit int64 = 512 << 20

// handleUpdateUpload POST /api/updates/upload?version=v1.2.0 —— 上传新版本二进制。
// body = 原始二进制(stream-through 落盘 + SHA256)。
// 路由上是 RequireGlobalAdmin("update.push"):更新仓库是全 Relay 共享的,上传的二进制会被
// 所有租户开了 auto_update 的 Agent 拉取——租户级 admin 不应能向里写。
func (r *Relay) handleUpdateUpload(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.updateRepo == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("版本仓库未启用")))
		return
	}
	version := req.URL.Query().Get("version")
	// 大小上限:先按 Content-Length 看一眼(不用读就知道超了的);读的时候再按上限截着——超了报错,已经写下的半截由 Save 删掉
	if req.ContentLength > updatePackageLimit {
		log.Printf("[update] 拒绝超大更新包:Content-Length %d 字节 > 上限 %s", req.ContentLength, humanBytes(updatePackageLimit))
		writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("更新包过大:上限是 %s", humanBytes(updatePackageLimit))))
		return
	}
	savedVersion, sha, err := r.updateRepo.Save(version, &cappedReader{r: withIdleTimeout(w, req), left: updatePackageLimit + 1})
	if err != nil {
		switch {
		case errors.Is(err, errBodyTooLarge):
			log.Printf("[update] 拒绝超大更新包:超过上限 %s", humanBytes(updatePackageLimit))
			writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("更新包过大:上限是 %s", humanBytes(updatePackageLimit))))
		case bodyTimedOut(err):
			writeBodyTimeout(w, "/api/updates/upload")
		default:
			writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("保存失败: %w", err)))
		}
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "agent_version_uploaded", Operator: id.auditLabel(), Detail: savedVersion + " sha=" + sha[:16], Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version": savedVersion,
		"sha256":  sha,
		"message": "上传成功,用 update push 触发更新",
	})
}

// protoUpdateTaskInline update 任务载荷(与 proto.UpdateTask 字段对齐)。
// BinaryPath 引用模式适合任意大小(经 filetransfer 分片预上传);
// BinaryB64 内联仅适合中等大小(<20MB,WS 32MB 限制内)且链路低延迟。
type protoUpdateTaskInline struct {
	DownloadURL string `json:"download_url,omitempty"` // Relay 侧 HTTP 下载地址(Agent 自取)
	BinaryB64   string `json:"binary_b64,omitempty"`   // base64 编码的二进制
	BinaryPath  string `json:"binary_path,omitempty"`  // Agent 侧已上传的新二进制路径
	SHA256      string `json:"sha256"`
	Version     string `json:"version"`
	MinVersion  string `json:"min_version"`
	Force       bool   `json:"force"`
}

// requestOrigin 一条连接连进来时用的地址(scheme://host):TLS 直连、或反代声明是 https 的记 https,
// 其余记 http;host 只取这条连接自己的 Host(X-Forwarded-Host 不取),写法不像主机名 / IP / 端口的回空串。
func requestOrigin(req *http.Request) string {
	if !bakeableHost(req.Host) {
		return ""
	}
	scheme := "http"
	if req.TLS != nil || req.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + req.Host
}

// relayDownloadURL 推导 /api/updates/download 的外可达地址。
// ExternalURL 优先(经 nginx 反代/TLS 终端的部署);没配时按 **这个 Agent 自己连进来用的地址** 推导。
// 2026-12-24 以前这里取的是操作员请求的 Host / X-Forwarded-Host / X-Forwarded-Proto:Agent 拿到地址后
// 会带着自己的凭证去取包,持有 update 权限的操作员改一下请求头就能把 Agent 的 token 引到别的主机。
// 两样都没有时回空串,调用方降级成内联。
func (r *Relay) relayDownloadURL(conn *wsConn, version string) string {
	base := r.cfg.ExternalURL
	if base == "" {
		if conn == nil || conn.origin == "" {
			return ""
		}
		base = conn.origin
	}
	return strings.TrimRight(base, "/") + "/api/updates/download?version=" + url.QueryEscape(version)
}

// handleUpdateLatest GET /api/updates/latest —— 最新版本(Agent 自动更新轮询用)。
func (r *Relay) handleUpdateLatest(w http.ResponseWriter, req *http.Request) {
	if err := r.authorize(req); err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.updateRepo == nil {
		writeJSON(w, http.StatusOK, map[string]any{"latest": nil, "enabled": false})
		return
	}
	versions := r.updateRepo.List()
	if len(versions) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"latest": nil, "enabled": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"latest": versions[0], "enabled": true})
}

// handleUpdateDownload GET /api/updates/download?version=vX —— 流式下发二进制。
// Agent 自动更新与 download 模式 update 任务的统一拉取通道(token/mTLS 鉴权)。
func (r *Relay) handleUpdateDownload(w http.ResponseWriter, req *http.Request) {
	if err := r.authorize(req); err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.updateRepo == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("版本仓库未启用")))
		return
	}
	version := req.URL.Query().Get("version")
	binPath := r.updateRepo.BinPath(version)
	if binPath == "" {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("版本 %s 不在仓库", version)))
		return
	}
	f, err := os.Open(binPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	defer f.Close()
	info, _ := f.Stat()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprint(info.Size()))
	w.Header().Set("X-Xfer-SHA256", r.updateRepo.readSHA(version))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

// handleUpdateApply POST /api/updates/apply —— 触发 Agent 更新。
// 请求体: {"agent_id":"...", "version":"v1.2.0", "force":false,
//
//	"binary_path":"可选", "mode":"download(默认)|path|inline"}
//
// 二进制来源三种模式:
//   - download(默认,推荐): 任务只带 DownloadURL(Aelay 自身 /api/updates/download),
//     Agent 用自己的 token/mTLS 经 HTTP 流式拉取——不内联进内存不占 WS 帧,
//     公网大文件也稳。CLI update push -f 现默认走此模式。
//   - binary_path(引用): Agent 侧已预上传的新二进制路径(经 file upload 分片传输),
//     任务 payload 只带路径引用——内联 7MB+ 二进制单帧 WS 写在公网链路必然超时
//     (2026-08-18 实测:v4.5.1 推送连续 context deadline exceeded)。
//   - inline(遗留): 从仓库读二进制 base64 内联(仅适合小体积/低延迟链路)。
func (r *Relay) handleUpdateApply(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.updateRepo == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("版本仓库未启用")))
		return
	}
	var body struct {
		AgentID string `json:"agent_id"`
		Version string `json:"version"`
		Force   bool   `json:"force"`
		// BinaryPath Agent 侧已预上传的新二进制绝对路径,与版本仓库 SHA 校验配套。
		BinaryPath string `json:"binary_path,omitempty"`
		// Mode 二进制来源模式:download(默认)/path/inline。
		Mode string `json:"mode,omitempty"`
	}
	if !r.readJSONLimited(w, req, &body, jsonBodyLimit, "/api/updates/apply") {
		return
	}
	// 2026 租户加固:自更新替换目标机二进制——目标 Agent 归属校验
	if !r.requireAgentAccess(w, id, body.AgentID) {
		return
	}
	if body.Mode == "" {
		// 默认 legacy 内联(滚动升级安全:旧 Agent 不认识 download_url 字段,
		// 新 CLI 显式传 mode=download 时也要过 update_dl 能力门)
		body.Mode = "inline"
	}
	if body.Mode == "download" && !r.agents.Supports(body.AgentID, proto.CapUpdateDL) {
		// 能力门:旧 Agent 无 update_dl → 降级 legacy 内联(行为与旧版一致)
		log.Printf("[update] agent %s 无 update_dl 能力,download 模式降级为 inline", body.AgentID)
		body.Mode = "inline"
	}
	if body.AgentID == "" || body.Version == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id/version 不能为空")))
		return
	}

	binPath := r.updateRepo.BinPath(body.Version)
	if binPath == "" {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("版本 %s 不在仓库", body.Version)))
		return
	}
	sha := r.updateRepo.readSHA(body.Version)

	// 找 Agent 连接
	conn := r.agents.Conn(body.AgentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", body.AgentID)))
		return
	}

	agentVersion := r.getAgentVersion(body.AgentID)

	// download 模式拼不出这个 Agent 连得上的地址(没配 external_url,它的连接也没留下可信的地址)→ 降级内联
	if body.Mode == "download" && body.BinaryPath == "" && r.relayDownloadURL(conn, body.Version) == "" {
		log.Printf("[update] agent %s:没有可用的下载地址(没配 external_url,也拿不到它的连接地址),download 模式降级为 inline", body.AgentID)
		body.Mode = "inline"
	}

	// 下发 update 任务:优先 BinaryPath 引用模式(零内联),否则回退 base64 内联。
	taskID := "update-" + body.AgentID + "-" + fmt.Sprint(uniqueNano())
	var updatePayload []byte
	binarySize := 0
	if body.Mode == "download" && body.BinaryPath == "" {
		// download 模式:任务只带下载地址,Agent 自己 HTTP 流式拉取
		updatePayload, _ = json.Marshal(protoUpdateTaskInline{
			DownloadURL: r.relayDownloadURL(conn, body.Version),
			SHA256:      sha,
			Version:     body.Version,
			MinVersion:  agentVersion, // 防降级
			Force:       body.Force,
		})
	} else if body.BinaryPath != "" {
		updatePayload, _ = json.Marshal(protoUpdateTaskInline{
			BinaryPath: body.BinaryPath,
			SHA256:     sha,
			Version:    body.Version,
			MinVersion: agentVersion, // 防降级
			Force:      body.Force,
		})
	} else {
		binData, err := os.ReadFile(binPath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("读仓库二进制失败: %w", err)))
			return
		}
		binarySize = len(binData)
		updatePayload, _ = json.Marshal(protoUpdateTaskInline{
			BinaryB64:  base64.StdEncoding.EncodeToString(binData),
			SHA256:     sha,
			Version:    body.Version,
			MinVersion: agentVersion, // 防降级
			Force:      body.Force,
		})
	}
	task := proto.TaskRequest{
		TaskID:  taskID,
		Type:    proto.TaskUpdate,
		AgentID: body.AgentID,
		Payload: updatePayload,
		Timeout: 120, // 给 base64 解码 + 写文件留时间
	}
	if r.store != nil {
		now := time.Now().UnixMilli()
		if err := r.store.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now, Submitted: id.auditLabel(), Tenant: id.Tenant}); err != nil {
			log.Printf("[update] 更新任务 %s 落盘失败: %v", taskID, err)
			writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("任务落盘失败: %w", err)))
			return
		}
	}
	if _, err := r.dispatcher().Deliver(conn, task); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("下发 update 任务失败: %w", err)))
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "agent_update_triggered", AgentID: body.AgentID, TaskID: taskID, Operator: id.auditLabel(), Detail: body.Version, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"agent_id":    body.AgentID,
		"task_id":     taskID,
		"version":     body.Version,
		"sha256":      sha,
		"old_version": agentVersion,
		"binary_size": binarySize,
		"message":     "更新任务已下发,Agent 将自更新并重启",
	})
}

// getAgentVersion 从 registry 取 Agent 当前版本。
func (r *Relay) getAgentVersion(agentID string) string {
	for _, a := range r.agents.Snapshot() {
		if a.AgentID == agentID {
			return a.Version
		}
	}
	return ""
}

// handleVersion GET /api/version —— Relay 版本可见性(部署漂移一眼可辨:
// 线上跑的是什么、落后仓库 HEAD 多少,不再靠猜)。
func (r *Relay) handleVersion(w http.ResponseWriter, req *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version": version, "protocol": proto.Version, "component": "relay",
	})
}
