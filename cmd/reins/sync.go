// CLI sync 命令 — 目录级文件同步(F3 扩展)。
//
// 用途:把本地目录同步到远端 Agent(或反向),类似 rsync 的简化版。
// 基于 robocopy(Windows)/rsync(Linux),经 file upload 批量传输。
//
// 用法:
//
//	reins sync push -a <agent> <local-dir> <remote-dir>   (本地→远端)
//	reins sync pull -a <agent> <remote-dir> <local-dir>   (远端→本地)
//
// 场景:部署目录(代码/配置/资源文件),比单文件 upload 更高效。
package main

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// syncQuiet sync 并行模式下的 fileUpload 输出静默开关(多 worker 下逐文件
// 进度必然交错,静默后只保留汇总与失败清单;fileUpload 各打印点查询)。
var syncQuiet atomic.Bool

// cmdSync sync 子命令入口。
func cmdSync(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins sync <push|pull> -a <agent> <src-dir> <dst-dir>")
	}
	switch args[0] {
	case "push", "up":
		return syncPush(cfg, args[1:])
	case "pull", "down":
		return syncPull(cfg, args[1:])
	default:
		return fmt.Errorf("未知 sync 子命令: %s (可用: push pull)", args[0])
	}
}

// syncPush 本地目录 → 远端(逐文件 upload)。
func syncPush(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "-j")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	srcDir, dstDir := firstPos(a), secondPos(a)
	if agentID == "" || srcDir == "" || dstDir == "" {
		return fmt.Errorf("用法: reins sync push -a <agent> <local-dir> <remote-dir>")
	}
	jobs, err := a.posCount("-j", 1, 1, 64)
	if err != nil {
		return err
	}

	// 遍历本地目录
	files, err := walkFiles(srcDir)
	if err != nil {
		return fmt.Errorf("遍历本地目录失败: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("目录 %s 无文件", srcDir)
	}

	textf("🔄 同步 %s → %s:%s (%d 个文件)\n", srcDir, agentID, dstDir, len(files))

	// 在远端创建目标目录(双方言;原实现把 PS 与 mkdir -p 拼一条,Windows 上
	// mkdir -p 部分报错靠吞、Linux 上整条是 PS 语法不可用)。建不成就停——此前错误被丢弃,
	// 每个文件各自失败一遍。
	linuxTarget := usesShDialect(cfg, agentID)
	mkdir := func(dir string) error {
		if linuxTarget {
			_, err := runOpsScript(cfg, agentID, fmt.Sprintf(`mkdir -p -- %s`, shQuote(dir)), 10)
			return err
		}
		_, err := runOpsTask(cfg, agentID, fmt.Sprintf(`$ErrorActionPreference = 'Stop'; New-Item -ItemType Directory -Force -Path %s | Out-Null`, psQuote(dir)), 10)
		return err
	}
	if err := mkdir(dstDir); err != nil {
		return fmt.Errorf("在远端创建目录 %s 失败: %w", dstDir, err)
	}

	// 并行上传(worker 池,-j 默认 1=串行保持原行为;>1 时逐文件进度必交错,
	// 静默 fileUpload 输出只留汇总+失败清单)。直连/数据面下多文件天然多流。
	quiet := jobs > 1

	// 先建全部子目录(串行,幂等,免 worker 间竞争 mkdir 任务)
	dirSet := map[string]bool{filepath.ToSlash(dstDir): true}
	for _, relPath := range files {
		remotePath := filepath.ToSlash(filepath.Join(dstDir, relPath))
		dirSet[filepath.ToSlash(filepath.Dir(remotePath))] = true
	}
	for d := range dirSet {
		if d != filepath.ToSlash(dstDir) {
			if err := mkdir(d); err != nil {
				return fmt.Errorf("在远端创建目录 %s 失败: %w", d, err)
			}
		}
	}

	var (
		mu      sync.Mutex
		success int
		failed  int
		errs    []string
	)
	work := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < jobs; w++ {
		wg.Add(1)
		go func() {
			defer wg.Add(-1)
			for relPath := range work {
				localPath := filepath.Join(srcDir, relPath)
				remotePath := filepath.ToSlash(filepath.Join(dstDir, relPath))
				if quiet {
					syncQuiet.Store(true)
				}
				err := runFileUpload(cfg, agentID, localPath, remotePath)
				syncQuiet.Store(false)
				mu.Lock()
				if err != nil {
					failed++
					errs = append(errs, fmt.Sprintf("%s: %v", relPath, err))
				} else {
					success++
				}
				mu.Unlock()
			}
		}()
	}
	for i, relPath := range files {
		if !quiet {
			textf("[%d/%d] %s\n", i+1, len(files), relPath) // 自带换行:此前不带,与下一行上传输出挤成一行
		}
		work <- relPath
	}
	close(work)
	wg.Wait()

	textln()
	return syncSummary(success, failed, jobs, errs)
}

// syncPull 远端目录 → 本地(逐文件 download)。
func syncPull(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a", "-j")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	srcDir, dstDir := firstPos(a), secondPos(a)
	if agentID == "" || srcDir == "" || dstDir == "" {
		return fmt.Errorf("用法: reins sync pull -a <agent> <remote-dir> <local-dir>")
	}
	jobs, err := a.posCount("-j", 1, 1, 64)
	if err != nil {
		return err
	}

	// 让远端直接给出相对路径。此前拿绝对路径再 strings.TrimPrefix(srcDir) 去猜:
	// 给的是相对路径或大小写 / 斜杠写法不同,前缀去不掉,本地文件就被写到别处。
	stdout, err := runOpsDialect(cfg, agentID, syncListRelPS(srcDir), syncListRelSh(srcDir), 30)
	if err != nil {
		return fmt.Errorf("列出远端目录 %s 失败: %w", srcDir, err)
	}
	// 远端路径按远端的分隔符拼——不能用 filepath.Join(那是本机的规则)
	sep := remotePathSep(agentOS(cfg, agentID), stdout)
	var remoteFiles []string
	for _, line := range strings.Split(stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			remoteFiles = append(remoteFiles, filepath.ToSlash(line))
		}
	}
	if len(remoteFiles) == 0 {
		return fmt.Errorf("远端目录 %s 无文件", srcDir)
	}

	textf("🔄 同步 %s:%s → %s (%d 个文件)\n", agentID, srcDir, dstDir, len(remoteFiles))

	// 创建本地目录
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return fmt.Errorf("创建本地目录失败: %w", err)
	}

	// 并行下载(worker 池,-j 与 push 同语义;>1 时静默 fileDownload 进度)
	quiet := jobs > 1
	var (
		mu      sync.Mutex
		success int
		failed  int
		errs    []string
	)
	work := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < jobs; w++ {
		wg.Add(1)
		go func() {
			defer wg.Add(-1)
			for item := range work {
				relPath, err := safeRelPath(item)
				if err == nil {
					localPath := filepath.Join(dstDir, filepath.FromSlash(relPath))
					if dir := filepath.Dir(localPath); dir != "." {
						err = os.MkdirAll(dir, 0755)
					}
					if err == nil {
						if quiet {
							syncQuiet.Store(true)
						}
						err = runFileDownload(cfg, agentID, remoteJoin(srcDir, relPath, sep), localPath)
						syncQuiet.Store(false)
					}
				}
				mu.Lock()
				if err != nil {
					failed++
					errs = append(errs, fmt.Sprintf("%s: %v", item, err))
				} else {
					success++
				}
				mu.Unlock()
			}
		}()
	}
	for i, remoteAbs := range remoteFiles {
		if !quiet {
			textf("[%d/%d] %s\n", i+1, len(remoteFiles), remoteAbs)
		}
		work <- remoteAbs
	}
	close(work)
	wg.Wait()

	textln()
	return syncSummary(success, failed, jobs, errs)
}

// syncListRelPS 列出目录下的文件(相对根目录的路径)。目录不存在 / 不是目录时任务失败——
// 先 Test-Path(psDirCheck):Resolve-Path 对带方括号的不存在路径不报错。
func syncListRelPS(dir string) string {
	return fmt.Sprintf(`%s
$ErrorActionPreference = 'Stop'; $root = (Resolve-Path -LiteralPath %s).Path; Get-ChildItem -LiteralPath $root -Recurse -File | ForEach-Object { $_.FullName.Substring($root.Length).TrimStart([char[]]'\/') }`,
		psDirCheck(dir), psQuote(dir))
}

// syncListRelSh 与 syncListRelPS 同语义。
func syncListRelSh(dir string) string {
	return fmt.Sprintf(`d=%s; [ -d "$d" ] || { echo "remote directory not found: $d" >&2; exit 1; }; cd "$d" && find . -type f | sed 's|^\./||'`, shQuote(dir))
}

// remotePathSep 给出远端的路径分隔符:只有 Windows Agent 用反斜杠,其余(linux / darwin)都用 /;
// 平台查不到时看列目录的输出里有没有反斜杠(Windows Agent 的写法),再不行按 /。
func remotePathSep(osName, listing string) string {
	if strings.HasPrefix(strings.ToLower(osName), "windows") || osName == "" && strings.Contains(listing, `\`) {
		return `\`
	}
	return "/"
}

// remoteJoin 按远端的分隔符把相对路径接到远端目录后面。不能用 filepath.Join:那是本机的规则——
// 在 Windows 上跑 CLI、从 Linux Agent pull 时,它会把 /var/log/sub/b.log 变成 \var\log\sub\b.log。
func remoteJoin(dir, rel, sep string) string {
	return strings.TrimRight(dir, "/\\") + sep + strings.ReplaceAll(rel, "/", sep)
}

// safeRelPath 远端给的相对路径要拼进本地路径:不能是绝对路径、不能往上走、不能带冒号
// (盘符 / 备用数据流)。远端返回什么我们就写到哪——被攻破或配错的 Agent 不能借它把文件
// 写到目标目录之外。
//
// 分隔符按「远端的写法」显式规范化成 /:Windows Agent 给的是反斜杠,而 filepath.ToSlash 在
// Linux / macOS 上是空操作——用那边的 CLI 从 Windows Agent pull,不规范化就会落成一个文件名里
// 带反斜杠的文件(Windows 上跑测试看不出来,Linux 门禁逮到的)。
func safeRelPath(rel string) (string, error) {
	rel = strings.ReplaceAll(strings.TrimSpace(rel), `\`, "/")
	clean := path.Clean(rel)
	if rel == "" || path.IsAbs(rel) || filepath.IsAbs(rel) || strings.ContainsAny(clean, ":\x00") ||
		clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("远端返回的路径越界,已跳过: %q", rel)
	}
	return clean, nil
}

// syncSummary 打印汇总;有文件失败时按任务失败返回(退出码 2)——此前一律「✅ 同步完成」、退出码 0。
func syncSummary(success, failed, jobs int, errs []string) error {
	if jsonMode {
		// 失败清单按文件名排序:并行时它是按完成的先后记的,同一批结果两次运行顺序不同
		sortedErrs := append([]string{}, errs...)
		sort.Strings(sortedErrs)
		outputJSON(map[string]any{"success": success, "failed": failed, "files": success + failed, "parallel": jobs, "errors": sortedErrs})
		if failed == 0 {
			return nil
		}
		return errTaskFailed(fmt.Sprintf("%d 个文件同步失败(%d 成功)", failed, success))
	}
	if failed == 0 {
		textf("✅ 同步完成: %d 成功 (%d 路并行)\n", success, jobs)
		return nil
	}
	textf("⚠️ 同步完成: %d 成功, %d 失败 (%d 路并行)\n", success, failed, jobs)
	for _, e := range errs {
		textf("   ✗ %s\n", e)
	}
	return errTaskFailed(fmt.Sprintf("%d 个文件同步失败(%d 成功)", failed, success))
}

// walkFiles 递归遍历目录,返回相对路径列表。

func walkFiles(root string) ([]string, error) {
	var files []string
	// 清化 root(统一路径分隔符)
	root = filepath.Clean(root)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel) // 统一用 /
		files = append(files, rel)
		return nil
	})
	return files, err
}

// runFileDownload 辅助:复用 fileDownload 逻辑。
func runFileDownload(cfg config, agentID, remotePath, localPath string) error {
	return fileDownload(cfg, []string{"-a", agentID, remotePath, localPath})
}
