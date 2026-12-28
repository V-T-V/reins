// Package main — 审计日志 SIEM 导出(XL4 神级提升)。
//
// 支持将审计日志导出为 SIEM(Security Information and Event Management)格式:
//   - CEF(Common Event Format):Splunk/ArcSight 标准
//   - JSON Lines:ELK/Loki/Fluentd 通用
//   - Syslog(RFC 5424):传统 SIEM
//
// GET /api/audit/export?format=cef&since=1h —— 导出审计日志
// GET /api/audit/query?event=&since=&offset=&limit= —— JSON 查询(过滤+分页,见 audit_query.go)
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// auditExportDefault / auditExportCap 导出一次最多给的条数(默认值与上限;上限防超大审计文件撑爆内存)。
const (
	auditExportDefault = 1000
	auditExportCap     = 20000
)

// handleAuditExport GET /api/audit/export —— 导出审计日志(SIEM 格式)。
//
// 参数:
//
//	format=cef|json|syslog     (默认 json;不分大小写)
//	since=1h|24h|7d|0s         (默认 1h;写法见 parseAuditSince,0s = 不限)
//	limit=1000                 (默认 1000,1 ~ auditExportCap)
//	event=task_blocked,task_failed   精确匹配,逗号分隔多值(控制台的「导出」一直带着它,此前被忽略)
//	agent_id=agent-1           精确匹配
//
// 参数写错一律 400 并说明怎么写(第五轮第三十四批——此前 since 写错悄悄按 1 小时、limit 用不查错的 fmt.Sscanf、
// format 写错悄悄按 json)。
//
// 导出按文件顺序(旧的在前)。匹配的条数比 limit 多时只给最早的 limit 条,应答头带 X-Audit-Truncated: 1——
// 要接着导,把上一批最后一条的 ts 当 since(毫秒时间戳)再请求一次。
func (r *Relay) handleAuditExport(w http.ResponseWriter, req *http.Request) {
	// 2026 租户加固:导出按调用者租户过滤(admin 全量);cookie 路径(<a> 下载)身份同样生效
	_, id, err := r.authenticateCtx(req)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errMap(err))
		return
	}
	if r.audit == nil {
		writeJSON(w, http.StatusServiceUnavailable, errMap(fmt.Errorf("审计未启用")))
		return
	}

	q := req.URL.Query()
	format := strings.ToLower(q.Get("format"))
	if format == "" {
		format = "json"
	}
	switch format {
	case "cef", "syslog", "json":
	default:
		writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("format 只认 cef / syslog / json,实际 %q", q.Get("format"))))
		return
	}
	since := q.Get("since")
	if since == "" {
		since = "1h"
	}
	sinceMs, err := parseAuditSince(since, time.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errMap(err))
		return
	}
	limit := auditExportDefault
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > auditExportCap {
			writeJSON(w, http.StatusBadRequest, errMap(fmt.Errorf("limit 只认 1 ~ %d 的整数,实际 %q", auditExportCap, l)))
			return
		}
		limit = n
	}

	// 读审计文件 + 过滤:租户范围由服务端绑定身份决定;event / agent_id 与查询端点同一个语义
	f := auditQueryFilter{SinceMs: sinceMs, AgentID: q.Get("agent_id"), Tenant: id.Tenant}
	for _, s := range strings.Split(q.Get("event"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			f.Events = append(f.Events, s)
		}
	}
	entries, truncated := exportAuditEntries(r.audit.Path(), f, limit)
	if truncated {
		w.Header().Set("X-Audit-Truncated", "1")
	}
	// 文件名给下载方用(浏览器另存、curl -J、控制台的「SIEM 导出」都读它;头要在写正文之前设)
	w.Header().Set("Content-Disposition", `attachment; filename="`+auditExportFileName(format, time.Now())+`"`)

	// 按 format 输出
	switch format {
	case "cef":
		w.Header().Set("Content-Type", "text/plain")
		for _, e := range entries {
			fmt.Fprintln(w, formatCEF(e))
		}
	case "syslog":
		w.Header().Set("Content-Type", "text/plain")
		for _, e := range entries {
			fmt.Fprintln(w, formatSyslog(e))
		}
	default: // json
		w.Header().Set("Content-Type", "application/x-ndjson")
		for _, e := range entries {
			data, _ := json.Marshal(e)
			w.Write(data)
			w.Write([]byte("\n"))
		}
	}
}

// auditExportFileName 导出文件名:audit-<YYYYMMDD-HHMMSS>.<ext>(json → ndjson、cef → cef、syslog → log)。
// 只用 ASCII——头里的文件名不能直接放非 ASCII(要放得走 RFC 5987 的 filename*,没必要)。
func auditExportFileName(format string, now time.Time) string {
	ext := "ndjson"
	switch format {
	case "cef":
		ext = "cef"
	case "syslog":
		ext = "log"
	}
	return "audit-" + now.Format("20060102-150405") + "." + ext
}

// exportAuditEntries 顺序读审计文件,按条件过滤(时间下界 / 事件 / Agent / 租户),最多给 limit 条;
// truncated = 过滤之后还有更多条(导出被 limit 截断时调用方要告诉对方——此前截断了没有任何标记)。
// 租户语义与查询一致(2026 租户加固:tenant 非空=只导该租户,旧记录无租户 → 不导出,fail-closed;空=admin 全量)。
func exportAuditEntries(path string, f auditQueryFilter, limit int) (out []auditRecord, truncated bool) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer fh.Close()
	eventSet := make(map[string]bool, len(f.Events))
	for _, e := range f.Events {
		eventSet[e] = true
	}
	scanner := bufio.NewScanner(fh)
	scanner.Buffer(make([]byte, 0, 256*1024), 256*1024) // 大 buffer
	for scanner.Scan() {
		var rec auditRecord
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			continue
		}
		if f.Tenant != "" && rec.Tenant != f.Tenant {
			continue
		}
		if f.SinceMs != 0 && rec.TS < f.SinceMs {
			continue
		}
		if len(eventSet) > 0 && !eventSet[rec.Event] {
			continue
		}
		if f.AgentID != "" && rec.AgentID != f.AgentID {
			continue
		}
		if len(out) >= limit {
			return out, true
		}
		out = append(out, rec)
	}
	return out, false
}

// readAuditEntries 只看时间下界与租户的导出(既有单测的入口)。
func readAuditEntries(path string, sinceMs int64, limit int, tenant string) []auditRecord {
	out, _ := exportAuditEntries(path, auditQueryFilter{SinceMs: sinceMs, Tenant: tenant}, limit)
	return out
}

// formatCEF 转换为 CEF(Common Event Format)。
// CEF:Version|DeviceVendor|DeviceProduct|DeviceVersion|SignatureID|Name|Severity|Extension
// 所有来自记录的字段都转义:此前只转义 Detail,suser / act / dst 原样拼接——配合"agent ID 不校验
// 字符",一条注册成 `x|src=...` 的 Agent 就能往 SIEM 的全局导出里塞伪造扩展字段。
func formatCEF(r auditRecord) string {
	severity := "3" // Low
	if strings.Contains(r.Event, "blocked") || strings.Contains(r.Event, "power") {
		severity = "7" // High
	}
	if strings.Contains(r.Event, "revoked") || strings.Contains(r.Event, "max_attempts") {
		severity = "9" // Critical
	}
	ext := fmt.Sprintf("rt=%d suser=%s act=%s dst=%s msg=%s",
		r.TS, escapeCEF(r.Operator), escapeCEF(r.Event), escapeCEF(r.AgentID), escapeCEF(r.Detail))
	return fmt.Sprintf("CEF:0|reins|relay|2.3|%s|%s|%s|%s",
		escapeCEF(r.Event), escapeCEF(r.Event), severity, ext)
}

// formatSyslog 转换为 RFC 5424 syslog(字段里的反斜杠与换行转义,防一条记录拆成多条)。
func formatSyslog(r auditRecord) string {
	ts := time.UnixMilli(r.TS).Format(time.RFC3339)
	priority := 134 // facility=1(user), severity=6(info)
	if strings.Contains(r.Event, "blocked") || strings.Contains(r.Event, "power") {
		priority = 132 // severity=4(warning)
	}
	return fmt.Sprintf("<%d>1 %s reins relay %d - - act=%s agent=%s detail=%s",
		priority, ts, r.TS, escapeSyslog(r.Event), escapeSyslog(r.AgentID), escapeSyslog(r.Detail))
}

// escapeSyslog 反斜杠加倍,换行 / 回车写成字面量。
func escapeSyslog(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\r", "\\r")
	s = strings.ReplaceAll(s, "\n", "\\n")
	return s
}

// escapeCEF CEF 扩展字段转义(| → \|, = → \=, \n → \\n)。
func escapeCEF(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "=", "\\=")
	s = strings.ReplaceAll(s, "\n", "\\n")
	return s
}
