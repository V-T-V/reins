package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// deploy/openapi.yaml 在 README 里被称作「全量契约」,此前却没有任何门禁:2026-12-18 发现
// /api/tasks 定义了两次(严格 YAML 解析器直接拒绝整份文件;宽松解析器用 get 覆盖 post,
// POST /api/tasks 从契约里消失),另有 5 个早已注册的端点不在契约里。
//
// 这里不引入 YAML 依赖,按契约文件的实际排版做结构扫描(顶层路径键两个空格缩进、操作四个空格),
// 与 relay 源码里注册的 /api/ 路由按「方法 路径」双向对账。路由只认 HandleFunc / Handle 调用里
// 的字面量——经别的辅助函数注册的路由这里看不见(漏报无害,这一头是尽力而为)。

var (
	openAPIPathLine = regexp.MustCompile(`^  (/\S*):\s*$`)
	openAPIOpLine   = regexp.MustCompile(`^    (get|post|put|delete|patch):\s*$`)
	routeLiteral    = regexp.MustCompile(`(?:HandleFunc|Handle)\(\s*"(GET|POST|PUT|DELETE|PATCH) (/api/[^"]*)"`)
	pathParam       = regexp.MustCompile(`\{[^}]*\}`)
)

// prefixRouteDoc 代码里的前缀路由(注册成 "…/",handler 自己解析余下路径)在契约里的写法。
// 没列到的按「…/{}」对待(/api/tasks/ → /api/tasks/{taskID} 这种)。
var prefixRouteDoc = map[string]string{
	"POST /api/scripts/": "POST /api/scripts/{}/run", // handleScriptRun 只认 /api/scripts/{name}/run
}

// normAPIPath 路径参数一律归一成 {};代码里的前缀路由(/api/secrets/ 这种自己解析 ID 的)
// 按 /api/secrets/{} 对待。
func normAPIPath(p string) string {
	p = pathParam.ReplaceAllString(p, "{}")
	if strings.HasSuffix(p, "/") {
		p += "{}"
	}
	return p
}

// openAPIProblems 返回契约与路由对不上的地方;空 = 一致。
func openAPIProblems(specPath, srcDir string) ([]string, error) {
	raw, err := os.ReadFile(specPath)
	if err != nil {
		return nil, err
	}
	var problems []string
	specOps := map[string]bool{}
	seenPath := map[string]bool{}
	inPaths, cur := false, ""
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "paths:") {
			inPaths = true
			continue
		}
		if line != "" && line[0] != ' ' && line[0] != '#' && line[0] != '\t' {
			inPaths = false // 到了别的顶层键(components: 等)
			continue
		}
		if !inPaths {
			continue
		}
		if m := openAPIPathLine.FindStringSubmatch(line); m != nil {
			cur = m[1]
			if seenPath[cur] {
				problems = append(problems, fmt.Sprintf("路径重复: %s(第 %d 行)——严格 YAML 解析器拒绝整份文件,宽松解析器用后者覆盖前者", cur, i+1))
			}
			seenPath[cur] = true
			continue
		}
		if m := openAPIOpLine.FindStringSubmatch(line); m != nil && cur != "" {
			specOps[strings.ToUpper(m[1])+" "+normAPIPath(cur)] = true
		}
	}

	codeOps := map[string]bool{}
	files, err := filepath.Glob(filepath.Join(srcDir, "*.go"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		for _, m := range routeLiteral.FindAllStringSubmatch(string(src), -1) {
			if doc, ok := prefixRouteDoc[m[1]+" "+m[2]]; ok {
				codeOps[doc] = true
				continue
			}
			codeOps[m[1]+" "+normAPIPath(m[2])] = true
		}
	}
	if len(codeOps) < 40 {
		return nil, fmt.Errorf("relay 源码里只扫到 %d 个 /api 路由,路由写法大概变了——先修这个测试的对账规则", len(codeOps))
	}

	var missing, stale []string
	for op := range codeOps {
		if !specOps[op] {
			missing = append(missing, op)
		}
	}
	for op := range specOps {
		// 契约里 /api/ 之外的健康检查 / 指标端点不在这次扫描的路由里,不查陈旧
		if !strings.HasPrefix(strings.SplitN(op, " ", 2)[1], "/api/") {
			continue
		}
		if !codeOps[op] {
			stale = append(stale, op)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) > 0 {
		problems = append(problems, "已注册但契约里没有: "+strings.Join(missing, " | "))
	}
	if len(stale) > 0 {
		problems = append(problems, "契约里有但没有注册(陈旧条目): "+strings.Join(stale, " | "))
	}
	return problems, nil
}

func TestOpenAPIContractMatchesRoutes(t *testing.T) {
	problems, err := openAPIProblems(filepath.Join("..", "deploy", "openapi.yaml"), ".")
	if err != nil {
		t.Fatalf("读契约 / 源码: %v", err)
	}
	for _, p := range problems {
		t.Errorf("openapi.yaml: %s", p)
	}
}
