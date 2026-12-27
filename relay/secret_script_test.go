package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

// 第五轮第四十二批(Relay 部分):Secret 与脚本库的输入校验。
//
// 第四十一批真机扫描时顺带量到的(修前 = 主线 578b338):
//   - Secret:一次性(one_time)的默认值跟着 ttl 翻转——只给 ttl 不给 one_time,凭据变成可重复读的;
//     显式写 one_time:false 又被改成一次性(想存一条可复用的凭据,读一次就没了)。ttl 给负数或溢出 time.Duration 的数,
//     照样 201(存进去一条已经过期的)。应答里说「任务 payload 中用 secret_ref 引用」,可 Relay / Agent 没有任何一处会替换它。
//   - 脚本库:名字只拦路径穿越。「.」「 」和控制字符回 500(是 I/O 出错,不是参数不对);Windows 设备名(CON.ps1 / COM1.bat …)、
//     冒号(NTFS 备用数据流)、结尾的点或空格都收下。脚本大小没有上限(9 MiB 的脚本 201,整段读进内存再落盘)。

// b42SecretPut POST /api/secrets,返回状态码与应答体。
func b42SecretPut(t *testing.T, srv *httptest.Server, body any) (int, map[string]any) {
	t.Helper()
	res := isoRequest(t, srv, "POST", "/api/secrets", isoAdmin, body)
	return res.code, res.body
}

// b42SecretGet GET /api/secrets/{ref},返回状态码。
func b42SecretGet(t *testing.T, srv *httptest.Server, ref string) int {
	t.Helper()
	return isoRequest(t, srv, "GET", "/api/secrets/"+ref, isoAdmin, nil).code
}

// TestSecretOneTimeDefaultDoesNotFollowTTL 一次性的默认值不该跟着 ttl 走:不给 one_time 就是一次性(给不给 ttl 都一样),
// 显式 one_time:false 必须照办(修前被改成一次性——想存一条可复用的凭据,读一次就没了)。
func TestSecretOneTimeDefaultDoesNotFollowTTL(t *testing.T) {
	_, srv, _ := newIsoRelay(t)

	code, body := b42SecretPut(t, srv, map[string]any{"value": "b42-with-ttl", "ttl": 60})
	if code != http.StatusCreated || body["one_time"] != true || body["ttl"] != float64(60) {
		t.Fatalf("只给 ttl:应 201、one_time true、ttl 60,得到 %d %v", code, body)
	}
	ref, _ := body["ref"].(string)
	if first, second := b42SecretGet(t, srv, ref), b42SecretGet(t, srv, ref); first != http.StatusOK || second != http.StatusNotFound {
		t.Errorf("只给 ttl 的凭据应是一次性的:第一次 %d、第二次 %d(期望 200、404)", first, second)
	}

	code, body = b42SecretPut(t, srv, map[string]any{"value": "b42-reusable", "one_time": false})
	if code != http.StatusCreated || body["one_time"] != false || body["ttl"] != float64(3600) {
		t.Fatalf("显式 one_time:false、不给 ttl:应 201、one_time false、ttl 3600(默认),得到 %d %v", code, body)
	}
	ref, _ = body["ref"].(string)
	if first, second := b42SecretGet(t, srv, ref), b42SecretGet(t, srv, ref); first != http.StatusOK || second != http.StatusOK {
		t.Errorf("显式 one_time:false 的凭据应可重复读:第一次 %d、第二次 %d(期望都是 200)", first, second)
	}

	// 对照:显式 one_time:true 照常一次性
	code, body = b42SecretPut(t, srv, map[string]any{"value": "b42-explicit", "one_time": true})
	if code != http.StatusCreated || body["one_time"] != true {
		t.Fatalf("显式 one_time:true:应 201、one_time true,得到 %d %v", code, body)
	}
	ref, _ = body["ref"].(string)
	if first, second := b42SecretGet(t, srv, ref), b42SecretGet(t, srv, ref); first != http.StatusOK || second != http.StatusNotFound {
		t.Errorf("显式一次性的凭据:第一次 %d、第二次 %d(期望 200、404)", first, second)
	}
}

// TestSecretRejectsNegativeAndOverflowingTTL ttl 为负、或大到 time.Duration 装不下:400(修前 201,存进去一条读不到的凭据,
// 调用方要等到取值时才发现 404)。能表示的最大值(9223372036 秒)照常收下。
func TestSecretRejectsNegativeAndOverflowingTTL(t *testing.T) {
	_, srv, _ := newIsoRelay(t)
	for _, c := range []struct {
		ttl int64
		why string
	}{
		{-5, "负数"},
		{-1, "负一"},
		{9223372037, "time.Duration 装不下的最小秒数(9223372037)"},
		{1 << 40, "溢出 time.Duration"},
	} {
		code, body := b42SecretPut(t, srv, map[string]any{"value": "b42-ttl", "ttl": c.ttl})
		if code != http.StatusBadRequest {
			t.Errorf("ttl %s(%d):应 400,得到 %d %v", c.why, c.ttl, code, body)
		}
	}
	code, body := b42SecretPut(t, srv, map[string]any{"value": "b42-ttl-max", "ttl": int64(9223372036)})
	if code != http.StatusCreated || body["ttl"] != float64(9223372036) {
		t.Errorf("ttl 取能表示的最大值:应 201 且应答回同一个数,得到 %d %v", code, body)
	}
}

// TestSecretBodyOverTheLimitIsRefused 请求体超过 64 KiB 回 413、说清上限(修前不设上限:存多大读多大,全放进内存)。
// 上限以内的照常收下。
func TestSecretBodyOverTheLimitIsRefused(t *testing.T) {
	_, srv, _ := newIsoRelay(t)
	const limit = 64 << 10
	big := `{"value":"` + strings.Repeat("x", limit) + `"}`
	code, body := b42SecretPut(t, srv, big)
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(jsonText(body), "64 KiB") {
		t.Errorf("请求体超过 64 KiB:应 413 且说清上限,得到 %d %v", code, body)
	}
	// 贴着上限以内:值 60 KiB(整段请求体 < 64 KiB)
	ok := `{"value":"` + strings.Repeat("y", 60<<10) + `"}`
	code, body = b42SecretPut(t, srv, ok)
	if code != http.StatusCreated {
		t.Fatalf("60 KiB 的凭据应照常收下,得到 %d %v", code, body)
	}
	if ref, _ := body["ref"].(string); ref == "" || b42SecretGet(t, srv, ref) != http.StatusOK {
		t.Errorf("60 KiB 的凭据应读得回来(ref=%q)", body["ref"])
	}
	// 不是合法 JSON 的请求体仍是 400
	if code, _ := b42SecretPut(t, srv, `{"value": "x",`); code != http.StatusBadRequest {
		t.Errorf("请求体不是合法 JSON:应 400,得到 %d", code)
	}
}

// TestSecretResponseTellsHowToFetchAndDoesNotPromiseSubstitution 应答里的话要如实:任务 payload 里的 secret_ref 不会被自动替换
// (Relay / Agent 都没有这一步),该说的是怎么取值。修前是「凭据已存储,任务 payload 中用 secret_ref 引用」——照着做,任务原样执行、凭据纹丝不动。
func TestSecretResponseTellsHowToFetchAndDoesNotPromiseSubstitution(t *testing.T) {
	_, srv, _ := newIsoRelay(t)
	code, body := b42SecretPut(t, srv, map[string]any{"value": "b42-message"})
	if code != http.StatusCreated {
		t.Fatalf("应 201,得到 %d %v", code, body)
	}
	msg, _ := body["message"].(string)
	if strings.Contains(msg, "secret_ref") {
		t.Errorf("应答不该再提 secret_ref(没有任何环节会替换它):%q", msg)
	}
	if !strings.Contains(msg, "/api/secrets/") {
		t.Errorf("应答该说清怎么取值(GET /api/secrets/{ref}):%q", msg)
	}
	if ref, _ := body["ref"].(string); ref == "" || !strings.HasPrefix(ref, "sec_") {
		t.Errorf("应答应带 ref(sec_ 开头),得到 %v", body["ref"])
	}
}

// TestSecretAuditRecordsTheRefButNeverTheValue 对照:审计里有存 / 取 / 删三种事件,值不出现在任何一条里(修前修后都该是绿的)。
// 凭据带着 ttl 建:修前只给 ttl 时才照办 one_time:false——这条要的是一条读得到也删得掉的凭据,与「一次性的默认值」那条红测无关。
func TestSecretAuditRecordsTheRefButNeverTheValue(t *testing.T) {
	_, srv, _ := newIsoRelay(t)
	const value = "b42-audit-value-9d1f"
	code, body := b42SecretPut(t, srv, map[string]any{"value": value, "ttl": 60, "one_time": false})
	if code != http.StatusCreated {
		t.Fatalf("应 201,得到 %d %v", code, body)
	}
	ref, _ := body["ref"].(string)
	b42SecretGet(t, srv, ref)
	isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/secrets/"+ref, isoAdmin, nil), http.StatusOK, "删除凭据")
	for _, event := range []string{"secret_stored", "secret_accessed", "secret_deleted"} {
		entries := b40AuditEntries(t, srv, isoAdmin, event, "")
		if len(entries) == 0 {
			t.Errorf("审计里应有 %s", event)
			continue
		}
		for _, e := range entries {
			if text := jsonText(e); strings.Contains(text, value) {
				t.Errorf("%s 这一条审计带了凭据的值:%s", event, text)
			}
		}
	}
	if entries := b40AuditEntries(t, srv, isoAdmin, "secret_stored", ""); len(entries) > 0 {
		if detail, _ := entries[0]["detail"].(string); !strings.Contains(detail, ref) {
			t.Errorf("secret_stored 应记 ref,得到 %q", detail)
		}
	}
}

// jsonText 把应答体编成一行 JSON(断言用)。
func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// b42ScriptRelay 搭一个带脚本库的 Relay(newIsoRelay 会把全局 scriptLib 换进临时目录),返回服务与脚本库目录。
func b42ScriptRelay(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	_, srv, _ := newIsoRelay(t)
	return srv, scriptLib.dir
}

// b42Upload POST /api/scripts,返回状态码与应答体。
func b42Upload(t *testing.T, srv *httptest.Server, name, content string) (int, map[string]any) {
	t.Helper()
	res := isoRequest(t, srv, "POST", "/api/scripts", isoAdmin, map[string]any{"name": name, "content": content})
	return res.code, res.body
}

// b42ScriptCount 脚本库里有几个脚本。
func b42ScriptCount(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/scripts", isoAdmin, nil), http.StatusOK, "列脚本")
	n, _ := res.body["count"].(float64)
	return int(n)
}

// TestScriptNamesThatCannotExistAreRefused 在哪个平台上都建不出来、或建出来对不上号的名字,上传时回 400 且什么都没落盘。
// 修前:「.」与空格回 500、控制字符回 500(都是 I/O 出错);Windows 设备名、冒号(NTFS 备用数据流)、结尾的点或空格照单全收。
func TestScriptNamesThatCannotExistAreRefused(t *testing.T) {
	srv, _ := b42ScriptRelay(t)
	for _, c := range []struct{ name, what string }{
		{".", "只有一个点"}, {"..", "只有两个点"}, {" ", "只有一个空格"}, {"", "空名"},
		{"../escape.ps1", "路径穿越"}, {"a/b.ps1", "带分隔符"}, {`a\b.ps1`, "带反斜杠"},
		{"NUL", "设备名 NUL"}, {"con", "设备名 con(小写、不带扩展名)"}, {"CON.ps1", "设备名 CON(带扩展名)"}, {"aux.sh", "设备名 AUX"},
		{"COM1.bat", "设备名 COM1"}, {"LPT9.ps1", "设备名 LPT9"}, {"CONOUT$.ps1", "设备名 CONOUT$"}, {"CONIN$.ps1", "设备名 CONIN$"}, {"lpt².ps1", "设备名 LPT²(上标数字也算)"},
		{"x.ps1:hidden", "冒号(NTFS 备用数据流)"}, {"a.ps1.", "结尾的点"}, {"a.ps1 ", "结尾的空格"}, {" a.ps1", "开头的空格"},
		{"ctrl\u0001.ps1", "控制字符"}, {"ctrl\u007f.ps1", "DEL 字符"}, {"a<b.ps1", "尖括号"}, {"a>b.ps1", "右尖括号"}, {`a"b.ps1`, "双引号"},
		{"a|b.ps1", "竖线"}, {"a?b.ps1", "问号"}, {"a*b.ps1", "星号"},
	} {
		code, body := b42Upload(t, srv, c.name, "Write-Output should-not-land")
		if code != http.StatusBadRequest {
			t.Errorf("名字 %q(%s):应 400,得到 %d %v", c.name, c.what, code, body)
		}
	}
	if n := b42ScriptCount(t, srv); n != 0 {
		t.Errorf("被拒的名字一个都不该落盘,库里却有 %d 个", n)
	}
	// 被拒的名字去读、去删、去运行:同一道校验,也是 400(修前「.」这类是 500)。路径里的名字逐段转义,
	// 免得「..」「?」先被路由 / URL 解析吃掉(那几种另有既有用例)。
	for _, name := range []string{" ", "a/b.ps1", "NUL", "CON.ps1", "x.ps1:hidden", "a.ps1.", "a.ps1 ", "ctrl\u0001.ps1", "a?b.ps1", `a"b.ps1`} {
		for _, method := range []string{"GET", "DELETE"} {
			res := isoRequest(t, srv, method, "/api/scripts/"+url.PathEscape(name), isoAdmin, nil)
			if res.code != http.StatusBadRequest {
				t.Errorf("%s 名字 %q:应 400,得到 %d %.120s", method, name, res.code, res.raw)
			}
		}
		res := isoRequest(t, srv, "POST", "/api/scripts/"+url.PathEscape(name)+"/run", isoAdmin, map[string]any{"agent_id": "b42-agent"})
		if res.code != http.StatusBadRequest {
			t.Errorf("运行名字 %q:应 400,得到 %d %.120s", name, res.code, res.raw)
		}
	}
}

// TestScriptNamesThatWorkAreKept 对照(修前修后都该是绿的):中文、空格、括号、多个点、开头的点、不带扩展名——照常收下、读得回。
// 名字的校验只拦「建不出来 / 对不上号」的,不改成白名单。
func TestScriptNamesThatWorkAreKept(t *testing.T) {
	srv, _ := b42ScriptRelay(t)
	for _, name := range []string{"巡检 (v2).ps1", "my script.ps1", "a.b.sh", ".hidden.ps1", "run.bat", "noext", "console.ps1", "nulldata.ps1", "COM10.ps1", "COM0.ps1"} {
		code, body := b42Upload(t, srv, name, "Write-Output ok")
		if code != http.StatusCreated {
			t.Errorf("名字 %q 应照常收下(201),得到 %d %v", name, code, body)
			continue
		}
		res := isoWantCode(t, isoRequest(t, srv, "GET", "/api/scripts/"+url.PathEscape(name), isoAdmin, nil), http.StatusOK, "读回 "+name)
		if res.body["content"] != "Write-Output ok" {
			t.Errorf("名字 %q 读回的内容不对:%v", name, res.body["content"])
		}
		isoWantCode(t, isoRequest(t, srv, "DELETE", "/api/scripts/"+url.PathEscape(name), isoAdmin, nil), http.StatusOK, "删除 "+name)
	}
	if n := b42ScriptCount(t, srv); n != 0 {
		t.Errorf("删完之后库里应为空,实际 %d 个", n)
	}
}

// TestScriptUploadOverTheLimitIsRefused 脚本超过 8 MiB 回 413、说清上限、不落盘(修前 201:整段读进内存再写盘;
// 真要拿去运行,又在第四十一批的 16 MiB 闸上被拒)。上限以内的照常收下。
func TestScriptUploadOverTheLimitIsRefused(t *testing.T) {
	srv, dir := b42ScriptRelay(t)
	const limit = 8 << 20
	body := `{"name":"big.ps1","content":"` + strings.Repeat("x", limit+1) + `"}`
	res := isoRequest(t, srv, "POST", "/api/scripts", isoAdmin, body)
	if res.code != http.StatusRequestEntityTooLarge || !strings.Contains(res.raw, "8 MiB") {
		t.Errorf("脚本超过 8 MiB:应 413 且说清上限,得到 %d %.200s", res.code, res.raw)
	}
	if _, err := os.Stat(dir + string(os.PathSeparator) + "big.ps1"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("超限的脚本不该落盘( stat err = %v )", err)
	}
	if n := b42ScriptCount(t, srv); n != 0 {
		t.Errorf("超限的脚本不该出现在列表里,实际 %d 个", n)
	}
	// 请求体本身超过上限(约 16 MiB):内容全是需要 6 字节转义的控制字符,解码之后只有 3 MiB——请求体按上限截着读,
	// 不整段读进内存才发现超限。也是 413、也不落盘。
	escaped := `{"name":"escaped.ps1","content":"` + strings.Repeat(`\u0001`, 3<<20) + `"}`
	res = isoRequest(t, srv, "POST", "/api/scripts", isoAdmin, escaped)
	if res.code != http.StatusRequestEntityTooLarge {
		t.Errorf("请求体超过约 16 MiB:应 413,得到 %d %.200s", res.code, res.raw)
	}
	if got := isoRequest(t, srv, "GET", "/api/scripts/escaped.ps1", isoAdmin, nil).code; got != http.StatusNotFound {
		t.Errorf("请求体超限的脚本不该落盘,读它得到 %d", got)
	}
	code, body2 := b42Upload(t, srv, "small.ps1", strings.Repeat("s", 1<<20))
	if code != http.StatusCreated || body2["size"] != float64(1<<20) {
		t.Errorf("1 MiB 的脚本应照常收下(201,size = 1 MiB),得到 %d %v", code, body2)
	}
}

// b42VanishedEntry 一个 Info() 拿不到信息的目录条目(ReadDir 之后文件没了、或这个文件系统给不出信息)。
type b42VanishedEntry struct{}

func (b42VanishedEntry) Name() string               { return "vanished.ps1" }
func (b42VanishedEntry) IsDir() bool                { return false }
func (b42VanishedEntry) Type() os.FileMode          { return 0 }
func (b42VanishedEntry) Info() (os.FileInfo, error) { return nil, errors.New("文件已经不在了") }

// TestScriptListSkipsEntriesWhoseInfoIsUnavailable 列表时某个条目的 Info() 拿不到信息:跳过它,其余照常列(修前 info 是 nil,
// 接着取 info.Size() 就 panic——net/http 会把这条连接掐掉,整个列表请求失败)。
func TestScriptListSkipsEntriesWhoseInfoIsUnavailable(t *testing.T) {
	lib := newTestScriptLib(t)
	if err := lib.Save("keep.ps1", "Write-Output keep"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	entries, err := os.ReadDir(lib.dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("ReadDir: %v(条目 %d 个)", err, len(entries))
	}
	var got []ScriptInfo
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("条目的 Info() 失败时列表不该 panic:%v", p)
			}
		}()
		got = scriptInfos(append(entries, b42VanishedEntry{}))
	}()
	if len(got) != 1 || got[0].Name != "keep.ps1" || got[0].Size != int64(len("Write-Output keep")) {
		t.Errorf("应只列出还在的那个脚本,得到 %+v", got)
	}
}
