// Package main — 脚本库管理(F8 扩展)。
//
// 在 Relay 侧存储常用运维脚本,CLI 按名称引用执行。
// 避免每次都要 -s ./script.ps1 手传文件。
//
// 存储:data/scripts/<name>.ps1 (或 .sh/.bat)
// 管理通过 SecretStore 模式(文件系统 + metadata)。
//
// 2026 租户加固:脚本按**命名空间**隔离——
//
//	data/scripts/<name>            admin 域(既有布局不变,旧脚本原地可用)
//	data/scripts/<tenant>/<name>   租户 <tenant> 的私有脚本
//
// 脚本常内嵌口令与部署参数,原来是全局共享的:任一租户都能读、能删、
// 还能在自己的 Agent 上运行别的租户上传的脚本(等于拿到对方的脚本内容)。
// 租户身份被固定在本租户命名空间;admin 默认在根命名空间,可用 ?tenant=<id>
// 进入某租户的命名空间查看/管理。脚本名禁止含路径分隔符,租户无法借名字越出自己的目录。
//
// API:
//
//	POST   /api/scripts          上传脚本(name + content)
//	GET    /api/scripts          列出脚本
//	GET    /api/scripts/{name}   读取脚本内容
//	DELETE /api/scripts/{name}   删除脚本
//	POST   /api/scripts/{name}/run  在指定 Agent 上运行脚本
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/V-T-V/reins/proto"
)

// ScriptLibrary 脚本库(文件系统态)。
type ScriptLibrary struct {
	dir string // data/scripts/
}

// scopeDir 返回命名空间对应的目录。scope 为空 = 根目录(admin 域);
// 否则必须是合法租户 ID(单一路径段),目录为 data/scripts/<scope>/。
func (lib *ScriptLibrary) scopeDir(scope string) (string, bool) {
	if scope == "" {
		return lib.dir, true
	}
	if !validTenantID(scope) {
		return "", false
	}
	return filepath.Join(lib.dir, scope), true
}

// validateScriptNameIn 校验脚本名相对目录 dir 是否安全:禁止路径穿越(../, 绝对路径,
// 分隔符),并二次确认解析后路径仍在该目录内(纵深防御,防清理绕过)。
// 返回安全时 (cleanedName, true),危险时 ("", false)。
//
// 背景:GET/DELETE /api/scripts/{name} 原先未校验 name,
// /api/scripts/../../etc/passwd 经 filepath.Join 清理后逃逸出脚本目录,
// 可读取/删除脚本目录外任意文件(CVE 级路径穿越)。
//
// 2026-12-27 第五轮第四十二批加第三道:名字得在哪个平台上都建得出来、读得回同一个文件(scriptNameIsPortable)。
func validateScriptNameIn(dir, name string) (string, bool) {
	if dir == "" || name == "" {
		return "", false
	}
	// 第一道:字符级黑名单(快速拒绝明显的穿越尝试)。
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return "", false
	}
	// 第二道:解析后路径必须严格位于脚本目录内(防清理绕过,如 URL 编码/符号链接)。
	cleaned := filepath.Clean(filepath.Join(dir, name))
	absDir, err1 := filepath.Abs(dir)
	resolvedDir, err2 := filepath.Abs(cleaned)
	if err1 != nil || err2 != nil {
		return "", false
	}
	if !strings.HasPrefix(resolvedDir, absDir+string(filepath.Separator)) && resolvedDir != absDir {
		return "", false
	}
	// 第三道:建得出来、对得上号。
	return name, scriptNameIsPortable(name)
}

// scriptNameIsPortable 脚本名是不是在哪个平台上都建得出来、读得回同一个文件。
//
// 修前只拦路径穿越,别的名字一直放到落盘那一步才出错(真机上量到的,2026-12-27):
//   - 「.」「  」和控制字符:Windows 上回 500「is a directory / 文件名、目录名或卷标语法不正确」——是 I/O 出错,
//     应答里还带着服务器上的绝对路径;
//   - 冒号:「x.ps1:hidden」在 NTFS 上是备用数据流——落盘后列表里多出一个 0 字节的 x.ps1,内容藏在流里;
//   - 结尾的点或空格:「a.ps1.」落盘成 a.ps1,列表里是另一个名字(与之后上传的 a.ps1 互相覆盖);
//   - Windows 设备名:「CON.ps1」「COM1.bat」这种带扩展名的写法是从 Windows 11 起才放开的(Go 的 internal/filepathlite
//     里也是这么记的),Server 2019 / 2022 上 CreateFile 把主干当成设备,脚本根本落不了盘。
//
// 不是白名单:中文、空格、括号、多个点、不带扩展名的名字照常可用。
func scriptNameIsPortable(name string) bool {
	if name == "." || strings.TrimSpace(name) != name || strings.HasSuffix(name, ".") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if strings.ContainsAny(name, `<>"|?*`) || strings.ContainsRune(name, ':') {
		return false
	}
	return !windowsDeviceName(name)
}

// windowsDeviceName 名字的主干(第一个点或冒号之前;主干末尾的空格 Windows 会忽略)是不是 Windows 的设备名——不分大小写。
// 清单与 Windows 文档、Go 的 internal/filepathlite.isReservedBaseName 一致:CON / PRN / AUX / NUL、COM1 ~ COM9、LPT1 ~ LPT9
// (上标 ¹ ² ³ 也算数字)、CONIN$ / CONOUT$。COM0 / LPT0 不在其中,照常可用。
func windowsDeviceName(name string) bool {
	base := name
	if i := strings.IndexAny(base, ".:"); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimRight(base, " ")
	if len(base) < 3 {
		return false
	}
	switch strings.ToUpper(base[:3]) {
	case "CON", "PRN", "AUX", "NUL":
		if len(base) == 3 {
			return true
		}
	case "COM", "LPT":
		rest := base[3:]
		if len(rest) == 1 && rest[0] >= '1' && rest[0] <= '9' {
			return true
		}
		switch rest {
		case "\u00b2", "\u00b3", "\u00b9":
			return true
		}
	}
	return (len(base) == 6 && strings.EqualFold(base, "CONIN$")) || (len(base) == 7 && strings.EqualFold(base, "CONOUT$"))
}

// validateScriptName 根命名空间(admin 域)的名字校验(既有调用方与测试沿用)。
func (lib *ScriptLibrary) validateScriptName(name string) (string, bool) {
	if lib == nil {
		return "", false
	}
	return validateScriptNameIn(lib.dir, name)
}

// NewScriptLibrary 构造。
func NewScriptLibrary(dataDir string) (*ScriptLibrary, error) {
	dir := filepath.Join(dataDir, "scripts")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	return &ScriptLibrary{dir: dir}, nil
}

// ScriptInfo 脚本元信息。
type ScriptInfo struct {
	Name       string `json:"name"`
	Lang       string `json:"lang"` // ps1/sh/bat
	Size       int64  `json:"size"`
	CreatedAt  int64  `json:"created_at"`
	ModifiedAt int64  `json:"modified_at"`
}

// List 列出根命名空间(admin 域)的全部脚本。
func (lib *ScriptLibrary) List() []ScriptInfo {
	return lib.ListIn("")
}

// ListIn 列出指定命名空间的全部脚本(子目录即其它命名空间,不计入)。
func (lib *ScriptLibrary) ListIn(scope string) []ScriptInfo {
	dir, ok := lib.scopeDir(scope)
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	return scriptInfos(entries)
}

// scriptInfos 把目录条目变成脚本元信息。条目的 Info() 拿不到信息(ReadDir 之后文件没了、或这个文件系统给不出)就跳过——
// 修前 info 为 nil 时接着取 info.Size(),整个列表请求 panic 被 net/http 掐掉连接(2026-12-27 第五轮第四十二批;
// Windows 上 Info() 回的是缓存、实际撞不上,Unix 上 ReadDir 之后文件被删就会撞上)。
func scriptInfos(entries []os.DirEntry) []ScriptInfo {
	var infos []ScriptInfo
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info == nil {
			continue
		}
		name := e.Name()
		lang := "ps1"
		if strings.HasSuffix(name, ".sh") {
			lang = "sh"
		} else if strings.HasSuffix(name, ".bat") {
			lang = "bat"
		}
		infos = append(infos, ScriptInfo{
			Name: name, Lang: lang, Size: info.Size(),
			CreatedAt:  info.ModTime().UnixMilli(),
			ModifiedAt: info.ModTime().UnixMilli(),
		})
	}
	return infos
}

// Save 保存脚本到根命名空间(admin 域)。
func (lib *ScriptLibrary) Save(name, content string) error {
	return lib.SaveIn("", name, content)
}

// SaveIn 保存脚本到指定命名空间。
// 安全校验:name 经 validateScriptNameIn,禁止路径穿越(纵深防御,防绕过 handler)。
func (lib *ScriptLibrary) SaveIn(scope, name, content string) error {
	dir, ok := lib.scopeDir(scope)
	if !ok {
		return fmt.Errorf("脚本命名空间非法")
	}
	if _, ok := validateScriptNameIn(dir, name); !ok {
		return fmt.Errorf("name 非法(路径穿越或为空)")
	}
	if scope != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	path := filepath.Join(dir, name)
	return os.WriteFile(path, []byte(content), 0644)
}

// Read 读取根命名空间(admin 域)的脚本内容。
func (lib *ScriptLibrary) Read(name string) (string, error) {
	return lib.ReadIn("", name)
}

// ReadIn 读取指定命名空间的脚本内容。
// 安全校验:name 经 validateScriptNameIn,禁止路径穿越(防读到脚本目录外文件)。
func (lib *ScriptLibrary) ReadIn(scope, name string) (string, error) {
	dir, ok := lib.scopeDir(scope)
	if !ok {
		return "", fmt.Errorf("脚本命名空间非法")
	}
	if _, ok := validateScriptNameIn(dir, name); !ok {
		return "", fmt.Errorf("name 非法(路径穿越或为空)")
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Delete 删除根命名空间(admin 域)的脚本。
func (lib *ScriptLibrary) Delete(name string) error {
	return lib.DeleteIn("", name)
}

// DeleteIn 删除指定命名空间的脚本。
// 安全校验:name 经 validateScriptNameIn,禁止路径穿越(防删脚本目录外文件)。
func (lib *ScriptLibrary) DeleteIn(scope, name string) error {
	dir, ok := lib.scopeDir(scope)
	if !ok {
		return fmt.Errorf("脚本命名空间非法")
	}
	if _, ok := validateScriptNameIn(dir, name); !ok {
		return fmt.Errorf("name 非法(路径穿越或为空)")
	}
	return os.Remove(filepath.Join(dir, name))
}

// 全局实例(在 main.go 初始化)。
var scriptLib *ScriptLibrary

// scriptScope 解析本次请求的脚本库命名空间(2026 租户加固)。
// 租户身份固定在本租户命名空间——?tenant= 参数对它无效,不能进入别人的目录;
// admin 默认根命名空间(admin 域),可用 ?tenant=<id> 进入某租户的命名空间查看/管理。
func (r *Relay) scriptScope(req *http.Request, id Identity) (string, bool) {
	scope := id.Tenant
	if scope == "" {
		scope = req.URL.Query().Get("tenant")
	}
	return scope, scope == "" || validTenantID(scope)
}

// handleScriptList GET /api/scripts — 列出脚本库(调用者可见的命名空间)。
func (r *Relay) handleScriptList(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if scriptLib == nil {
		writeJSON(w, http.StatusOK, map[string]any{"scripts": []any{}, "enabled": false})
		return
	}
	scope, ok := r.scriptScope(req, id)
	if !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tenant 参数非法")))
		return
	}
	scripts := scriptLib.ListIn(scope)
	writeJSON(w, http.StatusOK, map[string]any{"scripts": scripts, "count": len(scripts), "enabled": true})
}

// scriptSizeLimit 脚本库里单个脚本的大小上限(上传时量 content 的字节数)。
// 修前没有上限:8 MiB + 1 字节的脚本照样 201,整段读进内存再写盘;真拿去运行又在任务体的 16 MiB 闸上被拒
// (2026-12-27 第五轮第四十二批;上限是常量,要调留给所有者)。
const scriptSizeLimit = 8 << 20

// scriptBodyLimit POST /api/scripts 请求体的上限:content 进了 JSON 要转义(换行变两个字节),按上限的两倍再留 4 KiB 给其余字段。
const scriptBodyLimit = 2*scriptSizeLimit + (4 << 10)

// handleScriptUpload POST /api/scripts — 上传脚本(落到调用者的命名空间)。
func (r *Relay) handleScriptUpload(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if scriptLib == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("脚本库未启用")))
		return
	}
	var body struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	// 请求体按上限截着读:修前整段读进内存再解析,脚本多大都收
	raw, err := io.ReadAll(io.LimitReader(withIdleTimeout(w, req), scriptBodyLimit+1))
	if err != nil {
		if bodyTimedOut(err) {
			writeBodyTimeout(w, "/api/scripts")
			return
		}
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("请求体读取失败: %w", err)))
		return
	}
	if len(raw) > scriptBodyLimit {
		writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("请求体过大:脚本本身的上限是 %d MiB", scriptSizeLimit>>20)))
		return
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("解析失败: %w", err)))
		return
	}
	if body.Name == "" || body.Content == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("name 和 content 不能为空")))
		return
	}
	if len(body.Content) > scriptSizeLimit {
		writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("脚本过大:%d 字节,上限 %d MiB(大脚本请走文件传输落到 Agent 上,再按路径执行)", len(body.Content), scriptSizeLimit>>20)))
		return
	}
	scope, ok := r.scriptScope(req, id)
	if !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tenant 参数非法")))
		return
	}
	// 安全:名字与 get/delete/run 共用同一道校验(路径穿越,以及「在哪个平台上都建得出来」)
	if _, ok := scriptLib.validateScriptName(body.Name); !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("name 非法(含路径分隔符或 ..、控制字符、Windows 设备名、< > : \" | ? *、开头或结尾的空白、结尾的点)")))
		return
	}
	if err := scriptLib.SaveIn(scope, body.Name, body.Content); err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "script_uploaded", Operator: id.auditLabel(), Detail: body.Name, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusCreated, map[string]any{"name": body.Name, "size": len(body.Content)})
}

// handleScriptGet GET /api/scripts/{name} — 读取脚本。
func (r *Relay) handleScriptGet(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	name := strings.TrimPrefix(req.URL.Path, "/api/scripts/")
	if scriptLib == nil {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("脚本库未启用")))
		return
	}
	scope, ok := r.scriptScope(req, id)
	if !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tenant 参数非法")))
		return
	}
	dir, _ := scriptLib.scopeDir(scope)
	if _, ok := validateScriptNameIn(dir, name); !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("缺少 name 或含非法字符")))
		return
	}
	content, err := scriptLib.ReadIn(scope, name)
	if err != nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("脚本不存在: %s", name)))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "content": content})
}

// handleScriptDelete DELETE /api/scripts/{name} — 删除脚本。
func (r *Relay) handleScriptDelete(w http.ResponseWriter, req *http.Request) {
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	name := strings.TrimPrefix(req.URL.Path, "/api/scripts/")
	if scriptLib == nil {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("脚本库未启用")))
		return
	}
	scope, ok := r.scriptScope(req, id)
	if !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tenant 参数非法")))
		return
	}
	dir, _ := scriptLib.scopeDir(scope)
	if _, ok := validateScriptNameIn(dir, name); !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("缺少 name 或含非法字符")))
		return
	}
	if err := scriptLib.DeleteIn(scope, name); err != nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("脚本不存在")))
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "script_deleted", Operator: id.auditLabel(), Detail: name, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "deleted": true})
}

// handleScriptRun POST /api/scripts/{name}/run — 在指定 Agent 上运行库中脚本。
// 脚本取自调用者的命名空间;目标 Agent 必须归属调用者租户;派生任务继承租户。
func (r *Relay) handleScriptRun(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	// 解析 path: /api/scripts/{name}/run
	path := strings.TrimPrefix(req.URL.Path, "/api/scripts/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) != 2 || parts[1] != "run" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("路径格式错误")))
		return
	}
	name := parts[0]
	if _, ok := scriptLib.validateScriptName(name); !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("脚本名非法或脚本库未启用")))
		return
	}
	scope, ok := r.scriptScope(req, id)
	if !ok {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tenant 参数非法")))
		return
	}
	content, err := scriptLib.ReadIn(scope, name)
	if err != nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("脚本不存在: %s", name)))
		return
	}
	var body struct {
		AgentID string `json:"agent_id"`
		Timeout int    `json:"timeout"`
	}
	if !r.readJSONLimited(w, req, &body, jsonBodyLimit, "/api/scripts/<name>/run") {
		return
	}
	if body.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("agent_id 不能为空")))
		return
	}
	if !r.requireAgentAccess(w, id, body.AgentID) { // 2026 租户加固:脚本执行是动作
		return
	}
	if body.Timeout == 0 {
		body.Timeout = 60
	}

	// 确定语言
	lang := "ps1"
	if strings.HasSuffix(name, ".sh") {
		lang = "bash"
	} else if strings.HasSuffix(name, ".bat") {
		lang = "bat"
	}

	// 下发 script 任务
	conn := r.agents.Conn(body.AgentID)
	if conn == nil {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("agent %s 不在线", body.AgentID)))
		return
	}
	taskID := "scriptrun-" + fmt.Sprint(uniqueNano())
	payload, _ := json.Marshal(proto.ScriptTask{Lang: lang, Content: content})
	// 单帧上限(2026-12-27 第五轮第四十一批,见 tasksize.go):库里的脚本太大就拒掉——投出去 Agent 那头会断连接
	if n, tooBig := payloadTooLarge(proto.TaskScript, payload); tooBig {
		r.rejectOversizedPayload(w, id, proto.TaskRequest{Type: proto.TaskScript, Payload: payload, AgentID: body.AgentID}, n, "脚本库运行 "+scope+"/"+name)
		return
	}
	// 脚本库运行与 POST /api/tasks 的 script 类型过同一道命令策略——此前脚本库是策略旁路,
	// Relay 侧的 allow-only 模式对它不生效。
	if err := r.policy.CheckCommandPayload(proto.TaskScript, payload); err != nil {
		log.Printf("[policy] 脚本库运行被拦截 script=%s/%s agent=%s: %v", scope, name, body.AgentID, err)
		metrics.Inc("blocked")
		if r.audit != nil {
			r.audit.Log(AuditEntry{Event: "task_blocked", AgentID: body.AgentID, Type: proto.TaskScript, Operator: id.auditLabel(), Detail: "script:" + name + " " + err.Error(), Tenant: id.Tenant})
		}
		writeJSON(w, http.StatusForbidden, errMap(err))
		return
	}
	task := proto.TaskRequest{
		TaskID: taskID, Type: proto.TaskScript, AgentID: body.AgentID,
		Payload: payload, Timeout: body.Timeout,
	}
	if r.store != nil {
		now := time.Now().UnixMilli()
		if err := r.store.CreateTask(StoredTask{Request: task, Status: StatusPending, CreatedAt: now, UpdatedAt: now, Submitted: id.auditLabel(), Tenant: id.Tenant}); err != nil {
			log.Printf("[task] 脚本库运行 %s 落盘失败: %v", taskID, err)
			writeJSON(w, http.StatusInternalServerError, errMap(fmt.Errorf("任务落盘失败: %w", err)))
			return
		}
	}
	if _, err := r.dispatcher().Deliver(conn, task); err != nil {
		writeJSON(w, http.StatusBadGateway, errMap(fmt.Errorf("下发失败: %w", err)))
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "script_run", AgentID: body.AgentID, TaskID: taskID, Operator: id.auditLabel(), Detail: name, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"script":   name,
		"task_id":  taskID,
		"agent_id": body.AgentID,
	})
}
