// Package main — 请求体上限(第五轮第四十四批,2026-12-28)。
//
// 读 JSON 请求体的入口一律「读之前就限」:请求体先套上 http.MaxBytesReader,超过上限回 413,解码最多再从请求体里多拿 1 个字节
// (标准库靠这一个判断超了),之后不再读。
//
// 修前(第四十三批合并之后的主线)这些入口用 json.NewDecoder(req.Body) 不设上限地读。真机上对每个入口 POST 一个
// 64 MiB 的请求体(每个入口一个全新的 Relay 进程),15 个入口把它整段读进了内存——单个请求就让 Relay 的私有内存
// 涨 257 ~ 452 MiB(/api/tasks +452、/api/tunnel/open +443、/api/power +323……);
// 任务类入口虽然有 16 MiB 的闸(第四十一批),但闸在读完之后才判。只有定时规则 / 脚本上传 / Secret 三个入口(前几批加的)
// 与需要内置 CA 的四个入口在读之前就拒。
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
)

// 各入口的请求体上限(常量;要做成配置项留给所有者)。
const (
	// jsonBodyLimit 小请求(agent_id / 任务 ID / 路径 / 电源操作的消息之类)的 JSON 请求体上限。
	jsonBodyLimit = 1 << 20
	// enrollBodyLimit /api/enroll 与 /api/renew 的请求体上限:CSR PEM 只有几 KiB。/api/enroll 在读请求体之前没有凭据可验
	// (注册令牌就在请求体里);/api/renew 的身份是 TLS 层的客户端证书。两个入口都只该收到一个 CSR,更要读之前就限。
	enrollBodyLimit = 64 << 10
	// taskBodyLimit 任务类入口(单发 / 流式 / 同步批量 / 异步批量)的请求体上限:任务体序列化后的上限,外加 1 MiB 的余量
	// (task_id / agent_id / timeout 这些字段,以及载荷里.pretty-print 的空白——序列化时 RawMessage 会被压紧,请求体可以比它大)。
	// 超过任务体上限但没超过这个数的,照旧走到第四十一批那道闸(413 + 审计 task_oversized)。
	taskBodyLimit = maxTaskPayloadBytes + (1 << 20)
	// dagBodyLimit /api/dag 的请求体上限:每个节点的载荷各自受 maxTaskPayloadBytes 约束,节点数没有上限,整个请求体另设一道。
	dagBodyLimit = 64 << 20
	// shellInputBodyLimit /api/shell/input 的请求体上限(键盘输入 / 粘贴的内容,base64 之后)。
	shellInputBodyLimit = jsonBodyLimit
)

// readJSONLimited 把 JSON 请求体读到 v:读之前先按 limit 截着读。请求体不是合法 JSON 回 400;超过上限回 413、
// 记一条审计(request_oversized)。返回 false 的时候应答已经写好,调用方直接 return。
//
// what 写进日志 / 审计 / 应答里,说明是哪个入口(如 "/api/power")。
func (r *Relay) readJSONLimited(w http.ResponseWriter, req *http.Request, v any, limit int64, what string) bool {
	req.Body = http.MaxBytesReader(w, req.Body, limit)
	err := json.NewDecoder(req.Body).Decode(v)
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if !errors.As(err, &tooBig) {
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("请求体解析失败: %w", err)))
		return false
	}
	log.Printf("[body] 拒绝超大请求体(%s):超过 %s", what, humanBytes(limit))
	metrics.Inc("blocked")
	if r.audit != nil {
		operator, tenant := "", ""
		if id, ok := r.identityOf(req); ok {
			operator, tenant = id.auditLabel(), id.Tenant
		}
		r.audit.Log(AuditEntry{Event: "request_oversized", Type: what, Operator: operator, Tenant: tenant,
			Detail: fmt.Sprintf("请求体超过 %s(读之前就拒)", humanBytes(limit))})
	}
	writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("请求体过大:%s 的上限是 %s(大脚本 / 大文件请走文件传输,落到 Agent 上再执行)", what, humanBytes(limit))))
	return false
}

// humanBytes 把字节数写成人看的样子(64 KiB / 1 MiB / 17 MiB)。
func humanBytes(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d 字节", n)
}
