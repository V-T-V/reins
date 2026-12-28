// Package main — Secret Management(XL1 神级提升)。
//
// 安全凭据管理:把数据库密码 / API Key 这类凭据暂存在 Relay 侧(内存,TTL 到期即清),调用方按 ref 取回;审计只记 ref、不记值。
//
// 用途:下发含数据库密码/API Key 的命令时,先把凭据存进 Relay 侧的 secret store 拿到 ref,任务下发前由调用方按 ref 取回值再组装 payload。
//
// 注意(2026-12-27 第五轮第四十二批更正):任务 payload 里的 secret_ref **不会**被自动替换——Relay、Agent 都没有「按 ref 取值
// 再注入任务」这一步。此前的注释与应答说「任务 payload 只引用 secret_ref / Agent 执行前用短期 token 拉取」,并没有这回事,
// 照着做任务会原样执行、凭据纹丝不动。要不要做自动替换留给所有者;现在文档与应答只说实际有的东西。
//
// API:
//
//	POST /api/secrets        — 存储凭据(返回 ref)
//	GET  /api/secrets/{ref}  — 取回凭据值(需要 secret.get;一次性的读一次即删)
//	DELETE /api/secrets/{ref} — 删除凭据
//
// 安全:
//   - 凭据存内存(不落盘,Relay 重启清空)
//   - TTL 自动过期(默认 1 小时)
//   - 一次性(默认;被读一次后自动删除,防重放)
//   - 审计只记 ref 不记值
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// SecretStore 凭据存储(内存态,TTL + 一次性)。
type SecretStore struct {
	mu      sync.RWMutex
	secrets map[string]*secretEntry
}

type secretEntry struct {
	value     string
	createdAt time.Time
	ttl       time.Duration
	oneTime   bool
	tenant    string // 2026 租户加固:创建者凭据绑定的租户;空=admin 域(仅 admin 可读)
}

// NewSecretStore 构造。
func NewSecretStore() *SecretStore {
	ss := &SecretStore{secrets: make(map[string]*secretEntry)}
	go ss.sweepLoop()
	return ss
}

// Put 存储凭据,返回 ref(2026 租户加固:记录创建者租户)。
func (ss *SecretStore) Put(value string, ttl time.Duration, oneTime bool, tenant string) (string, error) {
	ref, err := generateSecretRef()
	if err != nil {
		return "", err
	}
	if ttl == 0 {
		ttl = time.Hour
	}
	ss.mu.Lock()
	ss.secrets[ref] = &secretEntry{
		value:     value,
		createdAt: time.Now(),
		ttl:       ttl,
		oneTime:   oneTime,
		tenant:    tenant,
	}
	ss.mu.Unlock()
	return ref, nil
}

// Get 拉取凭据(admin 语义:不设租户限制;保留给既有调用方与测试)。
// 归属受限的读取请走 GetForTenant。
func (ss *SecretStore) Get(ref string) (string, bool) {
	return ss.GetForTenant(ref, "")
}

// GetForTenant 拉取凭据(一次性则拉取后删除)。
// 2026 租户加固:tenant 非空时只允许同租户读取;归属校验在消费一次性凭据**之前**——
// 被拒的读取不烧掉 one-time。
func (ss *SecretStore) GetForTenant(ref, tenant string) (string, bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	entry, ok := ss.secrets[ref]
	if !ok {
		return "", false
	}
	if tenant != "" && entry.tenant != tenant {
		return "", false
	}
	// TTL 检查
	if time.Since(entry.createdAt) > entry.ttl {
		delete(ss.secrets, ref)
		return "", false
	}
	value := entry.value
	// 一次性:拉取后删除
	if entry.oneTime {
		delete(ss.secrets, ref)
	}
	return value, true
}

// Delete 删除凭据。
func (ss *SecretStore) Delete(ref string) {
	ss.mu.Lock()
	delete(ss.secrets, ref)
	ss.mu.Unlock()
}

// DeleteForTenant 删除凭据,带归属约束:tenant 非空时只有归属本租户的凭据才会被删。
// 返回是否删除(不存在或归属不符都是 false——调用方统一回 404,不泄漏别家凭据的存在性)。
// 此前删除端点只过 authorize:租户级 admin(hcorp:admin:s)按 ref 就能删任何租户的 secret。
func (ss *SecretStore) DeleteForTenant(ref, tenant string) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	e, ok := ss.secrets[ref]
	if !ok || (tenant != "" && e.tenant != tenant) {
		return false
	}
	delete(ss.secrets, ref)
	return true
}

// sweepLoop 定期清理过期凭据。
func (ss *SecretStore) sweepLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		ss.mu.Lock()
		now := time.Now()
		for ref, entry := range ss.secrets {
			if now.Sub(entry.createdAt) > entry.ttl {
				delete(ss.secrets, ref)
			}
		}
		ss.mu.Unlock()
	}
}

// generateSecretRef 生成 32 字节随机 ref。
func generateSecretRef() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sec_" + hex.EncodeToString(b), nil
}

// secrets 全局实例。
var secretStore = NewSecretStore()

// secretBodyLimit POST /api/secrets 请求体的上限(凭据连载荷一起)。凭据是口令 / API Key / 证书这一类,64 KiB 绰绰有余;
// 修前不设上限——多大的请求体都整段读进内存再解析(2026-12-27 第五轮第四十二批)。
const secretBodyLimit = 64 << 10

// maxSecretTTLSec ttl 能取的最大秒数:再大 time.Duration(纳秒,int64)就装不下了。
// 修前 1e18 秒照样 201,存进去一条已经过期的,应答里的 ttl 还是个负数。
const maxSecretTTLSec = math.MaxInt64 / int64(time.Second)

// handleSecretPut POST /api/secrets —— 存储凭据(返回 ref)。
// RequireRole("secret.put") 已完成鉴权并把身份写入上下文。
//
// 2026-12-27 第五轮第四十二批(真机上量到的三处,修前 = 第四十一批合并之后):
//   - 一次性的默认值跟着 ttl 翻转:只给 ttl 不给 one_time,凭据变成可重复读的;显式 one_time:false 又被改成一次性
//     (想存一条可复用的凭据,读一次就没了)。现在 one_time 是指针:不给就是一次性,与 ttl 无关;显式 false 照办。
//   - ttl 为负或溢出照样 201 → 现在 400。
//   - 请求体没有上限 → 现在 64 KiB → 413。
//   - 应答里说「任务 payload 中用 secret_ref 引用」,可没有任何环节会替换它 → 改成说怎么取值。
func (r *Relay) handleSecretPut(w http.ResponseWriter, req *http.Request) {
	id, ok := r.identityOf(req)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("无效的鉴权 token")))
		return
	}
	var body struct {
		Value string `json:"value"` // 凭据明文(不记入 audit)
		TTL   int64  `json:"ttl"`   // 秒,默认 3600
		// OneTime 一次性:不给 = true(与给不给 ttl 无关),显式 false 照办。
		// 修前是普通 bool,又只在「不给 ttl」时置 true——只给 ttl 的凭据成了可重复读的,显式 false 的被改成一次性。
		OneTime *bool `json:"one_time"`
		// Tenant 把凭据放进指定租户的作用域。只有全局 admin 可以指定
		// (否则 admin 创建的凭据全落在 admin 域,租户永远用不上 Secret);
		// 租户身份的凭据固定在本租户,此字段被忽略。
		Tenant string `json:"tenant"`
	}
	raw, err := io.ReadAll(io.LimitReader(withIdleTimeout(w, req), secretBodyLimit+1))
	if err != nil {
		if bodyTimedOut(err) {
			writeBodyTimeout(w, "/api/secrets")
			return
		}
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("请求体读取失败: %w", err)))
		return
	}
	if len(raw) > secretBodyLimit {
		writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("请求体过大:超过 %d KiB(凭据连载荷一起的上限)", secretBodyLimit>>10)))
		return
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("解析失败: %w", err)))
		return
	}
	if body.Value == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("value 不能为空")))
		return
	}
	scope := id.Tenant // 凭据归属的作用域 = 创建者租户
	if id.Tenant == "" && body.Tenant != "" {
		if !validTenantID(body.Tenant) {
			writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("tenant 非法")))
			return
		}
		scope = body.Tenant
	}
	if body.TTL < 0 {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("ttl 不能为负数(实际 %d 秒)", body.TTL)))
		return
	}
	if body.TTL > maxSecretTTLSec {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("ttl 过大:最多 %d 秒(实际 %d 秒)", maxSecretTTLSec, body.TTL)))
		return
	}
	ttl := time.Duration(body.TTL) * time.Second
	if ttl == 0 {
		ttl = time.Hour
	}
	oneTime := body.OneTime == nil || *body.OneTime // 默认一次性
	ref, err := secretStore.Put(body.Value, ttl, oneTime, scope)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errMap(err))
		return
	}
	// 审计只记 ref 与作用域,不记 value
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "secret_stored", Operator: id.auditLabel(), Detail: fmt.Sprintf("%s scope=%q", ref, scope), Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ref":      ref,
		"ttl":      int(ttl.Seconds()),
		"one_time": oneTime,
		// 不说「任务 payload 中用 secret_ref 引用」:没有任何环节会替换它(见包注释)
		"message": "凭据已存储:取值走 GET /api/secrets/<ref>(需要 secret.get 权限;一次性凭据读一次即删)。任务 payload 不会自动代入这个值——要的话先取出来",
	})
}

// handleSecretGet GET /api/secrets/{ref} —— 拉取凭据。
// 2026 租户加固:RequireRole("secret.get") 守卫(viewer 拒)+ 同租户绑定
// (admin 域创建的凭据仅 admin 可读;归属校验在消费 one-time 之前,被拒不烧)。
func (r *Relay) handleSecretGet(w http.ResponseWriter, req *http.Request) {
	id, ok := r.identityOf(req)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errMap(fmt.Errorf("无效的鉴权 token")))
		return
	}
	ref := req.URL.Path[len("/api/secrets/"):]
	if ref == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("缺少 ref")))
		return
	}
	value, ok := secretStore.GetForTenant(ref, id.Tenant)
	if !ok {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("凭据不存在或已过期")))
		return
	}
	// 注:不审计凭据值(只记 ref)
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "secret_accessed", Operator: id.auditLabel(), Detail: ref, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{"value": value})
}

// handleSecretDelete DELETE /api/secrets/{ref} —— 删除凭据(RequireRole secret.delete=admin)。
// 2026-11-29:租户级 admin 只能删本租户作用域的凭据(他家的回 404),并记审计。
func (r *Relay) handleSecretDelete(w http.ResponseWriter, req *http.Request) {
	req, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	ref := req.URL.Path[len("/api/secrets/"):]
	if ref == "" {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("缺少 ref")))
		return
	}
	if !secretStore.DeleteForTenant(ref, id.Tenant) {
		writeJSON(w, http.StatusNotFound, errMap(fmt.Errorf("凭据不存在或已过期")))
		return
	}
	if r.audit != nil {
		r.audit.Log(AuditEntry{Event: "secret_deleted", Operator: id.auditLabel(), Detail: ref, Tenant: id.Tenant})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ref": ref, "deleted": true})
}

// placeholder 避免 proto 未用 import(实际 secret 走 HTTP 不经 WS)。
var _ proto.Envelope
