package main

// Agent 租户归属绑定(2026 租户加固;2026-11-29 深度审查后修订)。
//
// 归属的权威来源是**服务端在注册时按连接凭据写入的绑定**,不是 Agent 自报的 Tags:
//
//   - 某个 agentID **首次**注册时即落一条绑定并持久化(TaskStore 的 agent_tenants;未启用
//     持久化时仅进程内):携带租户凭据的连接把它钉到该租户;admin 域的连接按凭据类别钉到各自的
//     域值(全局 admin 凭据 / 部署 Token / 仅证书,见下方常量)——后者只在配置里出现租户凭据时
//     才落(单 admin 部署零行为变化,不写任何绑定)。
//   - 此后连接身份必须等于绑定:其它租户、以及**无租户**的连接(部署专用 Token / 不带凭据的
//     mTLS)都不得注册已绑定到某租户的 ID —— install.ps1 未鉴权下发且烘焙了部署 Token,
//     任何人都能拿到它;若放任顶替,顶替者就能接走该 Agent 的任务。
//   - 反过来,已接入 admin 域的 Agent(一行安装装的、全局 token 注册的存量)也不能被租户凭据
//     "认领":此前 admin 域从不落绑定,等于永远未绑定,任何租户凭据(含只读的 viewer)都能
//     注册同一个 ID 顶替它、接走 admin 下发的任务,用部署 Token 装的真机还会被永久拒之门外。
//   - 全局 admin 凭据不受绑定约束(admin 本就可见全部),但它注册一个租户 Agent 的 ID 时
//     归属仍是该租户——注册表条目的租户以绑定为准,不会把租户锁在自己的 Agent 之外。
//
// 离线归属:绑定离线后仍可查,租户可对自己离线的 Agent 缓存任务;重新上线的连接
// 必须仍是同一租户(见上),所以缓存任务不会被别的租户接走。投递层另有一道中央闸
// (dispatchTask):租户任务只经同租户连接投递。
//
// 纠错出口:绑定只增不删曾意味着 ID 一旦被错绑(或机器转手)只能停机手改 bbolt;
// 现在全局 admin 有解绑接口(POST /api/agents/unbind)与枚举接口(GET /api/agents/bindings)。

import (
	"fmt"
	"log"
	"strings"
	"unicode"
)

// agentPins / pinMu 进程内绑定缓存(Relay 结构体字段)。
// 未启用持久化(store == nil)时它就是唯一存储;启用时作为 store 的读缓存。

// agentBoundTenant 返回 Agent 的服务端归属:**绑定优先**(权威来源),没有绑定才看在线连接
// (从未落绑定的 ID——单 admin 部署,或多租户部署里尚未被重新注册的存量 Agent)。
// ok=false 表示未知 Agent(不在线且从未绑定)——调用方对非 admin 必须 fail-closed。
func (r *Relay) agentBoundTenant(agentID string) (string, bool) {
	if agentID == "" || r.agents == nil {
		return "", false
	}
	if t, ok := r.pinnedTenant(agentID); ok {
		return t, true
	}
	if t, online := r.agents.TenantOf(agentID); online {
		return t, true
	}
	return "", false
}

// pinnedTenant 查绑定:进程缓存 → store(命中即回填缓存)。
func (r *Relay) pinnedTenant(agentID string) (string, bool) {
	r.pinMu.Lock()
	defer r.pinMu.Unlock()
	if t, ok := r.agentPins[agentID]; ok {
		return t, true
	}
	if r.store == nil {
		return "", false
	}
	t, ok := r.store.AgentTenant(agentID)
	if !ok {
		return "", false
	}
	r.cachePinLocked(agentID, t)
	return t, true
}

// cachePinLocked 写入进程缓存(须持 pinMu;容忍结构体字面量构造的 nil map)。
func (r *Relay) cachePinLocked(agentID, tenant string) {
	if r.agentPins == nil {
		r.agentPins = make(map[string]string)
	}
	r.agentPins[agentID] = tenant
}

// dropPinLocked 从进程缓存移除(须持 pinMu)。
func (r *Relay) dropPinLocked(agentID string) {
	delete(r.agentPins, agentID)
}

// errAgentTenantBound 归属冲突(日志用;不回给连接方,避免泄漏持有者租户名)。
func errAgentTenantBound(agentID, holder, presented string) error {
	return fmt.Errorf("agent %s 已归属租户 %q,租户 %q 的连接不得顶替", agentID, holder, presented)
}

// validAgentID Agent ID 的合法性:1..128 字符,字母 / 数字 / `-_.:@`。
// ID 会进审计、CEF/Syslog 导出、日志、脚本库与 bbolt 键——拒绝分隔符与控制字符,
// 堵住"注册一个含换行或 | 的 ID 往全局导出里塞伪造记录"这条路。
func validAgentID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if unicode.IsLetter(c) || unicode.IsDigit(c) || strings.ContainsRune("-_.:@", c) {
			continue
		}
		return false
	}
	return true
}

// multiTenant 配置里是否出现租户凭据。单 admin 部署下注册不写任何绑定。
func (r *Relay) multiTenant() bool {
	for _, c := range r.credentialIndex() {
		if c.Tenant != "" {
			return true
		}
	}
	return false
}

// admin 域内部的绑定值。它们不是合法的租户 ID(含 `@`),任何租户凭据都匹配不上;
// admin 域的三种凭据类别也各绑各的,互不通用——否则烘焙在**公开** install.ps1 里的部署 Token
// 就能顶替全局 admin 凭据注册的 Agent,或仅凭证书接入的 Agent。
const (
	bindDeployToken = ""       // 部署 Token 注册的 ID:只有部署 Token 自己可以重连
	bindAdminCred   = "@admin" // 全局 admin 凭据注册的 ID:部署 Token / 仅证书连接不得注册
	bindCertOnly    = "@mtls"  // 仅凭客户端证书注册的 ID:公开的部署 Token 不得注册
)

// bindDomainFor 一条无租户连接应落的绑定值(按凭据类别)。
func bindDomainFor(wc *wsConn) string {
	switch wc.credClass {
	case "admin":
		return bindAdminCred
	case "anon":
		return bindCertOnly
	default:
		return bindDeployToken
	}
}

// admitAgentRegistration 注册准入:连接身份必须等于该 agentID 的既有绑定;未绑定的 ID 在这里落绑定。
// 持久化失败则拒绝(fail-closed:绑不住就不放进来)。
func (r *Relay) admitAgentRegistration(wc *wsConn, agentID string) error {
	if !validAgentID(agentID) {
		return fmt.Errorf("非法的 agent ID")
	}
	r.pinMu.Lock()
	defer r.pinMu.Unlock()
	// 已有绑定:全局 admin 不受约束(不改写绑定);其余连接的身份必须等于绑定。
	if t, ok := r.agentPins[agentID]; ok {
		return admitBound(wc, agentID, t)
	}
	if r.store != nil {
		if cur, ok := r.store.AgentTenant(agentID); ok {
			r.cachePinLocked(agentID, cur)
			return admitBound(wc, agentID, cur)
		}
	}
	// 未绑定:首次注册。租户凭据 → 该租户;admin 域连接 → 按凭据类别的域值。
	// 单 admin 部署不落绑定(零行为变化);多租户部署下任何身份首次注册都落,未绑定才真正意味着"从未见过"。
	if !r.multiTenant() {
		return nil
	}
	bound := wc.tenant
	if bound == "" {
		bound = bindDomainFor(wc)
	}
	if r.store != nil {
		var err error
		if bound, err = r.store.BindAgentTenant(agentID, bound); err != nil {
			return fmt.Errorf("绑定 agent %s 的租户失败: %w", agentID, err)
		}
	}
	r.cachePinLocked(agentID, bound)
	want := wc.tenant
	if want == "" {
		want = bindDomainFor(wc)
	}
	if bound != want { // 并发首注册:insert-if-absent 的后到者
		return errAgentTenantBound(agentID, bound, wc.tenant)
	}
	if wc.tenant != "" {
		log.Printf("[tenant] agent %s 绑定到租户 %q", agentID, bound)
	}
	return nil
}

// admitBound 已绑定 ID 的准入判定。
func admitBound(wc *wsConn, agentID, bound string) error {
	if wc.adminCred {
		return nil
	}
	want := wc.tenant
	if want == "" {
		want = bindDomainFor(wc) // 无租户连接:部署 Token 只匹配部署 Token 的域,仅证书连接只匹配证书域
	}
	if bound != want {
		return errAgentTenantBound(agentID, bound, wc.tenant)
	}
	return nil // 同身份重连
}

// unbindAgent 解除绑定(全局 admin 经 POST /api/agents/unbind 调用)。返回是否存在过绑定。
func (r *Relay) unbindAgent(agentID string) (bool, error) {
	r.pinMu.Lock()
	_, inMemory := r.agentPins[agentID]
	r.dropPinLocked(agentID)
	r.pinMu.Unlock()
	if r.store == nil {
		return inMemory, nil
	}
	return r.store.UnbindAgentTenant(agentID)
}

// listAgentBindings 全部绑定(全局 admin 经 GET /api/agents/bindings 调用)。
func (r *Relay) listAgentBindings() (map[string]string, error) {
	if r.store == nil {
		r.pinMu.Lock()
		defer r.pinMu.Unlock()
		out := make(map[string]string, len(r.agentPins))
		for k, v := range r.agentPins {
			out[k] = v
		}
		return out, nil
	}
	return r.store.ListAgentTenants()
}

// provisionTenantOrgs 凭据列表即租户清单:为配置里的每个租户凭据确保组织存在
// (启用、不限配额)。组织此前只能在测试里创建——生产没有建组织的接口,
// 而 OrgEnabled 对不存在的组织 fail-closed,租户凭据会永远 401。
// 已存在的组织(含被禁用的)一律不动:禁用是运行期闸门,跨重启保持;
// 要彻底收回一个租户,从配置里删掉它的凭据。
func (r *Relay) provisionTenantOrgs(quiet bool) {
	if r.tenants == nil {
		return
	}
	seen := make(map[string]bool)
	for _, c := range r.credentialIndex() {
		if c.Tenant == "" || seen[c.Tenant] {
			continue
		}
		seen[c.Tenant] = true
		if r.tenants.GetOrg(c.Tenant) == nil {
			if r.tenants.CreateOrg(Organization{ID: c.Tenant, Name: c.Tenant, Enabled: true}) {
				if !quiet {
					log.Printf("[auth] 已为租户凭据 %q 建立组织", c.Tenant)
				}
			}
		}
	}
}

// mayClaimAgent 「能否把某个 agentID 纳入自己的租户」——注册令牌签发用。
// 与 canAccessAgent 的区别:那边针对**已接入**的对象(未知 Agent 对租户 fail-closed),
// 这里的目标恰恰是尚未接入的新 Agent,所以规则与注册准入同款:
// 未绑定(从未见过),或已绑定在本租户;绑在别家(含 admin 域)的一律不行。
func (r *Relay) mayClaimAgent(id Identity, agentID string) bool {
	if id.Tenant == "" {
		return true
	}
	tenant, bound := r.agentBoundTenant(agentID)
	return !bound || tenant == id.Tenant
}
