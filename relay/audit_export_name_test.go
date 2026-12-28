package main

// 第五轮第三十六批:控制台「SIEM 导出」——服务端这一侧:导出应答带 Content-Disposition(文件名)。
// 修前没有这个头:浏览器另存的名字取自地址最后一段(「export」,没有扩展名),curl -J 也拿不到名字。

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// TestAuditExportContentDisposition:三种格式的导出都带 attachment; filename="audit-<YYYYMMDD-HHMMSS>.<ext>"
// (只用 ASCII;json → ndjson、cef → cef、syslog → log),截断与否都带;写错参数的 400 应答不带。
func TestAuditExportContentDisposition(t *testing.T) {
	_, base, _ := auditParamsRelay(t)
	re := regexp.MustCompile(`^attachment; filename="audit-\d{8}-\d{6}\.(ndjson|cef|log)"$`)
	for format, ext := range map[string]string{"json": "ndjson", "cef": "cef", "syslog": "log"} {
		code, h, raw := auditGet(t, base+"/api/audit/export?format="+format+"&since=0s&limit=1")
		if code != http.StatusOK {
			t.Fatalf("format=%s: status = %d: %.200s", format, code, raw)
		}
		cd := h.Get("Content-Disposition")
		if !re.MatchString(cd) || !strings.HasSuffix(cd, "."+ext+`"`) {
			t.Errorf("format=%s: Content-Disposition = %q,应是 attachment; filename=\"audit-<YYYYMMDD-HHMMSS>.%s\"", format, cd, ext)
		}
	}
	// 被截断的导出也带(头在写正文之前设)
	code, h, raw := auditGet(t, base+"/api/audit/export?format=json&since=0s&limit=2")
	if code != http.StatusOK || h.Get("X-Audit-Truncated") != "1" || !re.MatchString(h.Get("Content-Disposition")) {
		t.Fatalf("截断的导出应 200、带截断头、带文件名头,实际 status=%d truncated=%q disposition=%q: %.120s", code, h.Get("X-Audit-Truncated"), h.Get("Content-Disposition"), raw)
	}
	// 写错参数:400,不带文件名头
	code, h, _ = auditGet(t, base+"/api/audit/export?format=xml")
	if code != http.StatusBadRequest || h.Get("Content-Disposition") != "" {
		t.Fatalf("format=xml 应 400 且不带 Content-Disposition,实际 %d %q", code, h.Get("Content-Disposition"))
	}
}
