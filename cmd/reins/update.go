// CLI update 命令 —— Agent 自更新管理。
//
// 用法:
//
//	reins update upload -f agent.exe --version v1.2.0   # 上传到 Relay 版本仓库
//	reins update list                                     # 列出可用版本
//	reins update push -a win-pc --version v1.2.0          # 从仓库推送更新
//	reins update push -a win-pc -f ./local-agent.exe      # 直接推文件(不经仓库)
//	reins update rollback -a win-pc                       # 手动回滚
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// cmdUpdate update 子命令入口。
func cmdUpdate(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins update <upload|list|push|rollback> [args]")
	}
	switch args[0] {
	case "upload":
		return updateUpload(cfg, args[1:])
	case "list", "ls":
		return updateList(cfg, args[1:])
	case "push", "apply":
		return updatePush(cfg, args[1:])
	case "rollback":
		return updateRollback(cfg, args[1:])
	default:
		return fmt.Errorf("未知 update 子命令: %s (可用: upload list push rollback)", args[0])
	}
}

// uploadInfo 是版本仓库对一次上传的答复。
type uploadInfo struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Message string `json:"message"`
}

// updateUpload 上传新版本到 Relay 仓库。
func updateUpload(cfg config, args []string) error {
	info, err := uploadVersion(cfg, args)
	if err != nil {
		return err
	}
	if jsonMode {
		outputJSON(info)
	}
	return nil
}

// uploadVersion 上传新版本到 Relay 仓库,返回仓库记下的版本号等信息(没给 --version 时是 Relay 自动生成的)。
func uploadVersion(cfg config, args []string) (uploadInfo, error) {
	a, err := parseArgs(&cfg, args, "-f", "--version")
	if err != nil {
		return uploadInfo{}, err
	}
	if len(a.pos) > 0 {
		return uploadInfo{}, fmt.Errorf("update upload 不接位置参数(文件用 -f;多余的是: %s)", strings.Join(a.pos, " "))
	}
	filePath, version := a.Get("-f"), a.Get("--version")
	if filePath == "" {
		return uploadInfo{}, fmt.Errorf("用法: reins update upload -f <agent.exe> [--version v1.2.0]")
	}

	f, err := os.Open(filePath)
	if err != nil {
		return uploadInfo{}, fmt.Errorf("打开文件失败: %w", err)
	}
	defer f.Close()

	// 算本地 SHA256(显示用)
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return uploadInfo{}, fmt.Errorf("计算 SHA256 失败: %w", err)
	}
	localSHA := hex.EncodeToString(h.Sum(nil))
	f.Seek(0, io.SeekStart)

	// 上传到 Relay
	q := url.Values{}
	if version != "" {
		q.Set("version", version)
	}
	uploadURL := cfg.relay + "/api/updates/upload?" + q.Encode()
	textf("上传 %s → Relay 版本仓库 (version=%s, sha256=%s)\n", filePath, version, localSHA[:16])

	req, err := http.NewRequest("POST", uploadURL, f)
	if err != nil {
		return uploadInfo{}, err
	}
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	resp, err := streamingClient.Do(req)
	if err != nil {
		return uploadInfo{}, fmt.Errorf("上传失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return uploadInfo{}, fmt.Errorf("上传失败: %s", readError(resp.Body))
	}
	var result uploadInfo
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return uploadInfo{}, fmt.Errorf("上传响应解析失败: %w", err)
	}
	textf("✅ %s\n", result.Message)
	textf("   版本: %s\n", result.Version)
	textf("   SHA256: %s\n", result.SHA256)
	if result.Version == "" {
		return uploadInfo{}, fmt.Errorf("上传成功,但响应里没有版本号(sha256=%s)", result.SHA256)
	}
	return result, nil
}

// updateList 列出 Relay 仓库的可用版本。
func updateList(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args)
	if err != nil {
		return err
	}
	if len(a.pos) > 0 {
		return fmt.Errorf("update list 不接位置参数(多余的是: %s)", strings.Join(a.pos, " "))
	}
	var resp struct {
		Versions []struct {
			Version   string `json:"version"`
			SHA256    string `json:"sha256"`
			Size      int64  `json:"size"`
			CreatedAt int64  `json:"created_at"`
		} `json:"versions"`
		Count   int  `json:"count"`
		Enabled bool `json:"enabled"`
	}
	if err := apiGet(cfg, "/api/updates", &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp) // 仓库没启用 / 没有版本也照样给(enabled / count 说明了原因)
		return nil
	}
	if !resp.Enabled {
		textln("版本仓库未启用")
		return nil
	}
	if resp.Count == 0 {
		textln("仓库无可用版本,用 update upload 上传")
		return nil
	}
	textf("可用版本 (%d):\n", resp.Count)
	textf("%-20s %-16s %-12s %s\n", "VERSION", "SHA256", "SIZE", "CREATED")
	textf("%s\n", repeat("-", 70))
	for _, v := range resp.Versions {
		ts := time.UnixMilli(v.CreatedAt).Format("2006-01-02 15:04")
		sha := v.SHA256
		if len(sha) > 16 {
			sha = sha[:16]
		}
		textf("%-20s %-16s %-12s %s\n", v.Version, sha, formatSize(v.Size), ts)
	}
	return nil
}

// updatePush 推送更新到 Agent。
// --path <远端路径>: BinaryPath 引用模式——新二进制已经 file upload 分片
// 预上传到 Agent,apply 只发路径引用(公网链路 7MB+ 内联单帧 WS 写必超时,
// 2026-08-18 实测)。标准大文件流程: file upload → update push --path。
func updatePush(cfg config, args []string) error {
	a, err := parseArgsSpec(&cfg, args, argSpec{value: []string{"-a", "--version", "-f", "--path"}, bool: []string{"--force"}})
	if err != nil {
		return err
	}
	if len(a.pos) > 0 {
		return fmt.Errorf("update push 不接位置参数(多余的是: %s)", strings.Join(a.pos, " "))
	}
	agentID, version, filePath, remotePath := a.Get("-a"), a.Get("--version"), a.Get("-f"), a.Get("--path")
	force := a.Has("--force")

	if agentID == "" {
		return fmt.Errorf("-a <agent_id> 必填")
	}

	if filePath != "" {
		// 直接推文件模式:先 upload 到仓库,再 apply。版本号取上传响应里的那个——没给 --version 时是
		// Relay 自动生成的;修前传完再去拉版本列表、取第一项,列表拉失败也不报错。
		textf("推送本地文件 %s → Agent %s\n", filePath, agentID)
		uploaded, err := uploadVersion(cfg, []string{"-f", filePath, "--version", version})
		if err != nil {
			return err
		}
		version = uploaded.Version
	}

	if version == "" {
		return fmt.Errorf("需要 --version 或 -f 指定版本/文件")
	}

	// 调 apply 端点触发更新。
	// 模式优先级:--path 显式引用 > download(Agent 自己 HTTP 流式拉取,默认)。
	// download 是 v4.7.0 起的安全默认——内联 base64 在公网链路 7MB+ 必超时
	// (2026-08-18 实证);Relay 对无 update_dl 能力的旧 Agent 自动降级内联。
	body := map[string]any{
		"agent_id": agentID,
		"version":  version,
		"force":    force,
		"mode":     "download",
	}
	if remotePath != "" {
		body["binary_path"] = remotePath
		body["mode"] = "path"
	}
	var resp struct {
		AgentID    string `json:"agent_id"`
		TaskID     string `json:"task_id"`
		Version    string `json:"version"`
		OldVersion string `json:"old_version"`
		Message    string `json:"message"`
	}
	textf("触发 Agent %s 更新到 %s...\n", agentID, version)
	if err := apiPost(cfg, "/api/updates/apply", body, &resp); err != nil {
		return err
	}
	if jsonMode {
		out := map[string]any{
			"agent_id": resp.AgentID, "task_id": resp.TaskID, "version": resp.Version,
			"old_version": resp.OldVersion, "message": resp.Message, "force": force, "mode": body["mode"],
		}
		if filePath != "" {
			out["file"] = filePath
		}
		outputJSON(out)
		return nil
	}
	textf("✅ %s\n", resp.Message)
	textf("   Agent: %s\n", resp.AgentID)
	textf("   旧版本: %s → 新版本: %s\n", resp.OldVersion, resp.Version)
	textf("   task_id: %s\n", resp.TaskID)
	textf("\nAgent 将在几秒内自更新并重启,用 agent list 查看 version 变化\n")
	return nil
}

// errRollbackNotImplemented 是 update rollback 的如实答复。此前的版本打印「⚠️ 手动回滚 …」「此命令用于
// 强制触发」,实际只是下发了一句 Write-Output 'rollback triggered'——Agent 侧没有任何东西认这句话,
// 回滚(RollbackUpdate)只在自更新后 60 秒健康检查失败时由 Agent 自己做。
var errRollbackNotImplemented = fmt.Errorf("手动回滚尚未实现:Agent 只在自更新后 60 秒健康检查失败时自动回滚,没有可供下发的回滚任务(此前版本下发一句 Write-Output 就显示成功,什么都没回滚)。" +
	"要换回旧版本: reins update push -a <agent> --version <旧版本> --force;主从部署里从服务的 .bak 回滚: reins rescue rollback -a <master-agent-id>")

// updateRollback 如实报错(不发任务)。
func updateRollback(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	if len(a.pos) > 0 || a.Get("-a") == "" {
		return fmt.Errorf("用法: reins update rollback -a <agent_id>(这个命令尚未实现)")
	}
	return errRollbackNotImplemented
}

// repeat 辅助(避免 import strings 仅为此)。
func repeat(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}
