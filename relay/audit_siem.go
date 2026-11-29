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
	"path/filepath"
	"strings"
	"time"
)

// handleAuditExport GET /api/audit/export —— 导出审计日志(SIEM 格式)。
//
// 参数:
//
//	format=cef|json|syslog (默认 json)
//	since=1h|24h|7d       (默认 1h,只导出最近)
//	limit=1000            (默认 1000)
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

	format := req.URL.Query().Get("format")
	if format == "" {
		format = "json"
	}
	sinceStr := req.URL.Query().Get("since")
	if sinceStr == "" {
		sinceStr = "1h"
	}
	since, err := time.ParseDuration(sinceStr)
	if err != nil {
		since = time.Hour
	}
	sinceMs := time.Now().Add(-since).UnixMilli()

	limit := 1000
	if l := req.URL.Query().Get("limit"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}

	// 读审计文件 + 过滤(2026 租户加固:租户范围由服务端绑定身份决定)
	auditPath := filepath.Join(dataDir(), "audit.log")
	entries := readAuditEntries(auditPath, sinceMs, limit, id.Tenant)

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

// readAuditEntries 读审计文件,过滤时间范围与租户(2026 租户加固:tenant 非空=只导该租户,
// 旧记录无租户 → 不导出,fail-closed;空=admin 全量)。
func readAuditEntries(path string, sinceMs int64, limit int, tenant string) []auditRecord {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []auditRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 256*1024), 256*1024) // 大 buffer
	for scanner.Scan() {
		line := scanner.Bytes()
		var rec auditRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		if tenant != "" && rec.Tenant != tenant {
			continue
		}
		if rec.TS >= sinceMs {
			out = append(out, rec)
			if len(out) >= limit {
				break
			}
		}
	}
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
