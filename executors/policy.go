package executors

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
)

// FilePolicy 文件执行器的路径访问策略。
//
// 修复 S5(P0)：文件任务原本可读写任意路径（含系统目录、用户私钥），
// 现在强制要求路径在 AllowedRoots 白名单内，且不在 DeniedPaths 黑名单内。
//
// 默认策略：AllowedRoots 为空时拒绝所有路径（最安全）；调用方按需放开。
type FilePolicy struct {
	// AllowedRoots 允许的根目录（绝对路径）。路径必须落在其中之一。
	// 为空表示无白名单（需结合 AllowAll 才放行）。
	AllowedRoots []string
	// DeniedPaths 禁止访问的路径/路径前缀（即使落在 AllowedRoots 也拒绝）。
	// 默认含系统目录与敏感文件。
	DeniedPaths []string
	// AllowAll 完全放开（仅用于本地调试，生产禁用）。
	AllowAll bool
	// Workspace 相对路径的解析基准目录（绝对路径）。
	// 当用户传 "foo.txt" 或 "workspace\foo.txt" 时，用此目录而非 Agent CWD
	// 作为 filepath.Abs 的基准，使相对路径可预期地落到允许根内。
	// 留空时回退到 filepath.Abs 的默认行为（CWD）。
	Workspace string
}

// DefaultFilePolicy 返回安全默认策略：拒绝系统目录、私钥、凭据。
//
// AllowedRoots 留空——调用方（agent）必须显式配置允许的工作目录。
func DefaultFilePolicy() FilePolicy {
	denied := make([]string, 0, 11)
	if runtime.GOOS == "windows" {
		denied = append(denied,
			`C:\Windows\System32`,
			`C:\Windows\SysWOW64`,
			`C:\Program Files`,
			`C:\Program Files (x86)`,
		)
	} else {
		denied = append(denied,
			`/etc`,
			`/usr`,
			`/bin`,
			`/sbin`,
			`/boot`,
			`/root`,
		)
	}
	// 通用敏感文件（不分平台）
	denied = append(denied, `.ssh`, `.aws`, `.kube`, `id_rsa`, `id_ecdsa`)
	return FilePolicy{DeniedPaths: denied}
}

// Check 校验 path 是否允许访问。返回 nil 表示放行。
//
// 校验顺序:AllowAll → 空路径 → 文本规范化(Clean+Abs)→ 黑名单 →
// 符号链接解析(P0-S4)→ 白名单。
//
// P0-S4 修复:
//   - 新增 filepath.EvalSymlinks 解析符号链接到真实路径,防 C:\temp\evil → C:\Windows
//   - 显式拒绝 \\?\ / \\.\/ 8.3 短名等绕过形式
//   - resolveSymlinks 失败时 fail-closed(拒绝)而非放行
func (p FilePolicy) Check(path string) error {
	if p.AllowAll {
		return nil
	}
	if path == "" {
		return fmt.Errorf("路径为空")
	}

	// P0-S4:显式拒绝 Windows 设备命名空间与短名前缀(可绕过 ToLower 子串匹配)
	lowerRaw := strings.ToLower(path)
	for _, bad := range []string{`\\?\`, `\\.\`, `\\globalroot\`} {
		if strings.HasPrefix(lowerRaw, bad) {
			return fmt.Errorf("路径 %s 含禁止前缀(%s)", path, bad)
		}
	}

	// 规范化:Clean + Abs(解析 .. 的文本层)
	clean := filepath.Clean(path)
	// 相对路径:优先解析到 Workspace(而非 Agent CWD)。
	// 这样 "foo.txt" / "workspace\foo.txt" 可预期地落到允许根内,
	// 避免因 Agent 启动目录不同而行为不一致。
	var abs string
	if filepath.IsAbs(clean) {
		abs = clean
	} else if p.Workspace != "" {
		abs = filepath.Join(p.Workspace, clean)
	} else {
		var err error
		abs, err = filepath.Abs(clean)
		if err != nil {
			return fmt.Errorf("路径解析失败: %w", err)
		}
	}
	absLower := strings.ToLower(abs)

	// 黑名单:系统目录在路径边界上做前缀匹配,敏感文件按片段匹配(文本层,快速)
	if err := p.checkDenied(absLower, path, ""); err != nil {
		return err
	}

	// P0-S4:解析符号链接到真实路径,再过一遍黑名单与白名单。
	// 目标文件通常还不存在(上传 / 新建的常态),整条路径的 EvalSymlinks 会失败——所以解析的是
	// 「已存在的最近一级上级目录」,再把余下部分接回去。此前失败即退回纯文本校验:上级目录
	// 是指向允许根之外的符号链接 / junction 时,写进去的文件落到了根外。
	real, err := resolveExisting(abs)
	if err != nil {
		return fmt.Errorf("路径 %s 解析失败: %w", path, err)
	}
	if err := p.checkDenied(strings.ToLower(real), path, real); err != nil {
		return err
	}
	return p.checkRoots(real, path)
}

// checkDenied 报告规范化的绝对路径(小写)是否命中黑名单;via 非空时说明是经符号链接解析后的真实路径。
func (p FilePolicy) checkDenied(absLower, path, via string) error {
	for _, d := range p.DeniedPaths {
		if deniedHit(absLower, strings.ToLower(d)) {
			if via != "" {
				return fmt.Errorf("路径 %s 经符号链接解析到 %s,命中禁止清单(含 %s)", path, via, d)
			}
			return fmt.Errorf("路径 %s 命中禁止清单(含 %s)", path, d)
		}
	}
	return nil
}

// deniedHit 报告路径是否命中一条黑名单条目。绝对路径条目(系统目录:/bin、C:\Windows\System32)只在
// 路径边界上匹配——此前一律子串匹配,路径里只要有一段以这些名字开头就拒:~/bin、/srv/data/bin、
// /opt/etc-tools、/home/root-work 整棵子树都传不了文件(真实 Linux Agent 的端到端里撞到)。
// 片段条目(.ssh、id_rsa)仍然是子串匹配。
func deniedHit(pathLower, deniedLower string) bool {
	isDir := strings.HasPrefix(deniedLower, "/") || strings.Contains(deniedLower, `:\`)
	if !isDir {
		return strings.Contains(pathLower, deniedLower)
	}
	if !strings.HasPrefix(pathLower, deniedLower) {
		return false
	}
	rest := pathLower[len(deniedLower):]
	return rest == "" || rest[0] == '/' || rest[0] == '\\'
}

// resolveExisting 把 abs 里已存在的最长前缀解析到真实路径(符号链接 / junction 全部展开),
// 再把不存在的余下部分接回去。abs 须已 Clean(不含 ..)。
func resolveExisting(abs string) (string, error) {
	dir, tail := abs, ""
	for {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			if tail == "" {
				return real, nil
			}
			return filepath.Join(real, tail), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", err
		}
		tail = filepath.Join(filepath.Base(dir), tail)
		dir = parent
	}
}

// checkRoots 校验 abs 是否落在 AllowedRoots 内。
func (p FilePolicy) checkRoots(abs, originalPath string) error {
	if len(p.AllowedRoots) == 0 {
		return fmt.Errorf("未配置允许根目录,拒绝路径 %s (在 agent 配置设置 allowed_roots;临时放开可设 allow_all_roots=true,不建议)", originalPath)
	}
	for _, root := range p.AllowedRoots {
		rootAbs, err := filepath.Abs(filepath.Clean(root))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(rootAbs, abs)
		if err != nil {
			continue
		}
		// rel 不以 ".." 开头且不等于 ".." 表示 abs 在 rootAbs 内
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil // 放行
		}
	}
	return fmt.Errorf("路径 %s 不在任何允许根目录内(%v)", originalPath, p.AllowedRoots)
}
