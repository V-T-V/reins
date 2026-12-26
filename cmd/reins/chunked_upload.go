// CLI 分片上传(FT:解决大文件经 nginx 504 超时)。
//
// 策略:大文件切成 N 个独立分片,每片一个 HTTP 请求(小请求不会超时)。
// 已传的分片跳过(断点续传),全部传完后合并 + SHA256 校验。
//
// 协议(复用现有 /api/transfer/upload,不改 Relay/Agent):
//   - 分片文件名: <remotePath>.ftpart<NN>(NN=00,01,...)
//   - 每片独立上传到 Agent 的 workspace
//   - 断点续传:上传前列目标机的 .ftpart<NN>,大小与 SHA256 都与本地那一段一致的才跳过
//   - 合并:全部传完后下发合并任务(按目标 Agent 的平台选 PowerShell / sh,见 chunked_remote.go)+ 算 SHA256;
//     远端先核对拼出来的哈希、对上了才顶替目标文件
//
// O1 优化:并发上传(worker pool + 信号量),把串行的 RTT 等待重叠起来。
// 跨网络实测从 0.54 MB/s(串行)提升到带宽极限。

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 分片参数(部分可由 CLI flag 覆盖,见 main.go)
const (
	chunkThreshold = 50 * 1024 * 1024 // > 50MB 走分片模式
)

// 运行时可调参数(由 flag 注入,默认值兜底)
var (
	chunkSizeArg     int64 = 10 * 1024 * 1024 // --chunk-size,每片大小
	concurrencyArg   int   = 4                // --concurrency,并发上传数
	chunkMaxRetryArg int   = 3                // --chunk-retry,每片重试次数
	fileMaxRetryArg  int   = 2                // 整文件级重试次数(应对 Relay 重启/网络抖动)
)

// fileUploadChunked 分片上传大文件。
//
// 流程:
//  1. 本地算整文件 SHA256(一次读)
//  2. 切分计划:totalChunks = ceil(totalSize / chunkSize)
//  3. 查已传分片(下发列目录任务)→ 跳过已完成的
//  4. 逐片上传(每片独立 HTTP POST,失败重试)
//  5. 全部完成后下发合并任务 + 算 SHA256
//  6. 比对 SHA256,清理分片
func fileUploadChunked(cfg config, agentID, localPath, remotePath string, totalSize int64) error {
	// 远端操作要按平台选方言:平台查不到(Agent 不在线)就别开始了——修前会把 6 片全传上去,
	// 在合并那一步才失败,这个错还被当成「可重试」而整文件重传。
	if agentOS(cfg, agentID) == "" {
		return fmt.Errorf("查不到 Agent %s 的平台(不在线?),分片上传没法选远端命令的方言", agentID)
	}
	chunkSz := chunkSizeArg
	totalChunks := int((totalSize + chunkSz - 1) / chunkSz)
	conc := concurrencyArg
	if conc < 1 {
		conc = 1
	}
	if conc > totalChunks {
		conc = totalChunks
	}

	textf("📦 分片上传: %s (%s, %d 片 × %s) → %s:%s\n",
		localPath, formatSize(totalSize), totalChunks, formatSize(chunkSz), agentID, remotePath)
	textf("   并发: %d 路,重试: %d 次/片,整文件重试: %d 次\n", conc, chunkMaxRetryArg, fileMaxRetryArg)

	// 1. 本地算整文件 SHA256
	textf("   计算 SHA256...\n")
	localSHA, err := computeFileSHA256(localPath)
	if err != nil {
		return fmt.Errorf("算 SHA256 失败: %w", err)
	}
	textf("   SHA256: %s\n", localSHA)

	// R2:源文件变更检测基线(传输前后 mtime+size 比对,防传输期间被改导致无限重试)
	baseStat, err := os.Stat(localPath)
	if err != nil {
		return err
	}

	// R1:整文件级重试(应对 Relay 重启/网络抖动),配合断点续传只重传未完成片
	var totalStats xferStats // 累计统计(跨重试轮次)
	startTime := time.Now()
	for attempt := 0; attempt <= fileMaxRetryArg; attempt++ {
		if attempt > 0 {
			// R2:重试前检测源文件变更(变了就不再重试,避免死循环)
			curStat, err := os.Stat(localPath)
			if err != nil {
				return fmt.Errorf("重试时源文件不可访问: %w", err)
			}
			if !sameFile(baseStat, curStat) {
				return fmt.Errorf("源文件在传输期间被修改(mtime/size 变化),放弃重试(防止无限失败)")
			}
			textf("\n🔄 整文件第 %d/%d 次重试(配合断点续传)...\n", attempt, fileMaxRetryArg)
			// 重试时重新算 SHA(文件可能变了,虽然上面检测了但 SHA 是权威)
			localSHA, err = computeFileSHA256(localPath)
			if err != nil {
				return fmt.Errorf("重算 SHA256 失败: %w", err)
			}
		}

		err := uploadOnce(cfg, agentID, localPath, remotePath, totalSize, totalChunks, chunkSz, conc, localSHA, &totalStats)
		if err == nil {
			// 成功:输出累计统计
			elapsed := time.Since(startTime)
			textf("✅ 分片上传完成: %s\n", formatSize(totalSize))
			textf("   耗时: %s (%.2f MB/s)\n", elapsed.Truncate(time.Second), float64(totalSize)/elapsed.Seconds()/1024/1024)
			textf("   Agent SHA256: %s\n", localSHA)
			textf("   ✅ SHA256 一致\n")
			totalStats.print("上传")
			// 合并那一步是远端自己算了整文件哈希、和本地比对过的(uploadOnce)
			lastXfer = xferOutcome{
				Direction: "upload", Mode: "chunked", AgentID: agentID, RemotePath: remotePath, LocalPath: localPath,
				Bytes: totalSize, SHA256: localSHA, SHA256Verified: true, ResumedChunks: totalStats.resumeCount,
			}
			return nil
		}
		// 失败:判断是否可重试
		if !isRetryableXferErr(err) || attempt == fileMaxRetryArg {
			fmt.Fprintf(os.Stderr, "   ❌ %v\n", err)
			if attempt == fileMaxRetryArg {
				fmt.Fprintf(os.Stderr, "   整文件重试 %d 次后仍失败,放弃\n", fileMaxRetryArg)
			}
			totalStats.print("上传(失败)")
			return err
		}
		fmt.Fprintf(os.Stderr, "   ⚠️ 第 %d 轮失败(可重试): %v\n", attempt+1, err)
	}
	return nil
}

// xferStats 累计统计(R3:重试/断点续传信息可视化)。
type xferStats struct {
	totalRetries  atomic.Int64 // 总重试次数(所有片累加)
	retriedChunks atomic.Int64 // 发生过重试的片数
	resumeCount   int          // 断点续传跳过的片数(非原子,单 goroutine 设)
}

func (s *xferStats) print(label string) {
	retries := s.totalRetries.Load()
	chunks := s.retriedChunks.Load()
	if retries > 0 || s.resumeCount > 0 {
		textf("   %s统计: 重试 %d 片共 %d 次 | 断点续传 %d 片\n", label, chunks, retries, s.resumeCount)
	}
}

// waitBackoff 分片失败之后等一会儿再试:等满了返回 true,等到一半被取消(别的分片已经判定失败)返回 false。
// 上传 / 下载共用;测试把它换成不真等的,数它被叫了几次。
var waitBackoff = func(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// chunkAbort 分片流程里「第一片失败的说了算」:记下第一个错误,同时叫停其余分片。
//
// 先投递错误、后取消,顺序不能反。等待方(进度循环)是被取消唤醒的,醒来后只看一眼错误通道——
// 取消了而错误还没投进去,它会当成「全部分片都完成了」接着往下合并。两个动作在两台核上各走各的,
// 先后全看调度:真机端到端里撞上过一次(2026-12-24,路径被策略拒绝的一次上传最后报的是
// 「MERGE_FAIL partsdir=… notfound」、退出码 1),单独复现 12 遍没撞上——
// 所以不靠复现,由 TestChunkAbortReportsBeforeStopping 盯着「叫停的那一刻错误在不在」。
type chunkAbort struct {
	once   sync.Once
	errs   chan error // 缓冲 1:只投一次,不等接收方
	cancel context.CancelFunc
}

func newChunkAbort(cancel context.CancelFunc) *chunkAbort {
	return &chunkAbort{errs: make(chan error, 1), cancel: cancel}
}

// fail 记下第一个错误并叫停其余分片;后面的调用什么都不做。
func (a *chunkAbort) fail(err error) {
	a.once.Do(func() {
		a.errs <- err
		a.cancel()
	})
}

// take 取走错误(不等待);没有错误时返回 false。
func (a *chunkAbort) take() (error, bool) {
	select {
	case err := <-a.errs:
		return err, true
	default:
		return nil, false
	}
}

// isRetryableXferErr 判断错误是否值得整文件重试(网络/Relay/SHA 不符)。
// 用户 Ctrl+C(ctx canceled)不重试。
// MERGE_FAIL 与 Relay 拒收任务是结构性失败(重试只会全量重传后同样失败——
// 绝对路径 Join-Path bug 时代实测 3 轮重传 3×159MB 全废;Linux Agent 不支持 powershell 任务时
// 实测 3 轮各重传 57MB),不重试,直接把错误暴露给用户。
func isRetryableXferErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errXferStructural) {
		return false
	}
	// Agent 对这一片的明确拒绝(路径策略 / 要下载的文件不存在):重试只会得到同一句,退出码照原样上报
	// (2026-12-24。修前当普通错误:逐片重试、整文件再来两轮,真机上路径被策略拒绝的一次上传发了 36 个请求)
	if isExitFinalRefusal(err) {
		return false
	}
	msg := err.Error()
	// context canceled(用户 Ctrl+C)不重试
	if strings.Contains(msg, "context canceled") || strings.Contains(msg, "interrupt") {
		return false
	}
	// 结构性合并失败不重试(2026-09-16 sess_8d55d252 实证:
	// partsdir=C:\Windows\system32 notfound 重试 3 次逐字相同)。
	// Relay 拒收任务(不支持的任务类型)同理。
	// 「MERGE_FAIL sha」除外(2026-12-24):远端拼出来的哈希与本地对不上,分片还在、目标文件没动——
	// 下一轮续传按内容认片,只重传对不上的那几片。
	if strings.Contains(msg, "MERGE_FAIL sha") {
		return true
	}
	if strings.Contains(msg, "MERGE_FAIL") || strings.Contains(msg, "不支持任务类型") {
		return false
	}
	return true // 其他错误(网络/Relay/SHA/超时)都可重试
}

// --- 远端路径辅助(2026-09-16 绝对路径修复) ---
//
// 分片链路的远端脚本自 FT 起假设 remotePath 是相对路径(workspace 内文件名)。remotePath 为绝对路径时,
// PS 的 Join-Path 遇到绝对路径子项会拼出 "dir\C:\..." 的非法路径(PS 5.1 实测),导致:
//   - checkCompletedChunks 列不到已完成分片 → 断点续传失效,重试全量重传
//   - workspace 探测全部候选 Test-Path False → 回退 CWD(C:\Windows\system32)
//   - buildMergeCommand 找不到分片 → MERGE_FAIL partsdir=... notfound
//   - remoteFileSize / remoteFileSHA256 查不到文件(这一处 2026-09-16 漏了,2026-12-22 补)
// 现按绝对/相对分流:绝对路径时直接用 Go 侧拼好的完整绝对路径(不在远端 Join-Path),
// 相对路径维持 workspace 自省流程。脚本本体见 chunked_remote.go。
//
// 注意:不能用 filepath.IsAbs/Base/Dir——CLI 可能跑在 Linux 控制 Windows Agent,
// "C:\reins\x.tar" 在 Linux 的 filepath 下不是绝对路径也不会按 '\' 分割。

// remoteIsAbs 判断远端路径是否绝对:以 / 或 \ 开头(Unix/UNC),或 Windows 盘符。
func remoteIsAbs(p string) bool {
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	return len(p) >= 3 && p[0] >= 'A' && p[0] <= 'z' && (p[1] == ':') && (p[2] == '\\' || p[2] == '/')
}

// remoteBaseName 返回远端路径的文件名部分(兼容 / 与 \ 两种分隔符)。
func remoteBaseName(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// remoteDirName 返回远端路径的目录部分;无分隔符返回 "."。
func remoteDirName(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		if i == 0 {
			return string(p[0]) // "/foo" → "/"
		}
		return p[:i]
	}
	return "."
}

// psQuote 把字符串包成 PS 单引号字面量(内部 ' 翻倍转义)。
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// sameFile 判断两次 os.Stat 是否指向同一文件(mtime+size 一致)。
func sameFile(a, b os.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// uploadOnce 执行一次完整的"查已完成片 → 并发上传 → 合并校验"流程。
// stats 指针由调用方传入,跨重试轮次累加统计。失败时返回 error,调用方据 isRetryableXferErr 决定是否重试。
func uploadOnce(cfg config, agentID, localPath, remotePath string, totalSize int64, totalChunks int, chunkSz int64, conc int, localSHA string, stats *xferStats) error {

	// 查已传分片(断点续传)——每次重试都重新查,跳过已完成的
	completed := checkCompletedChunks(cfg, agentID, localPath, remotePath, totalChunks, totalSize, chunkSz)
	stats.resumeCount = len(completed)
	if stats.resumeCount > 0 {
		textf("   断点续传:跳过 %d/%d 片已完成\n", stats.resumeCount, totalChunks)
	}

	// 并发上传(worker pool)
	startTime := time.Now()
	var uploaded atomic.Int64
	for i := 0; i < totalChunks; i++ {
		if completed[i] {
			off := int64(i) * chunkSz
			sz := chunkSz
			if off+chunkSz > totalSize {
				sz = totalSize - off
			}
			uploaded.Add(sz)
		}
	}

	// 任务队列:所有未完成的分片索引
	type job struct{ idx int }
	jobs := make(chan job, totalChunks)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	abort := newChunkAbort(cancel) // 第一片失败的说了算,同时叫停其余分片

	// 计算每片大小
	chunkLen := func(i int) int64 {
		off := int64(i) * chunkSz
		if off+chunkSz > totalSize {
			return totalSize - off
		}
		return chunkSz
	}

	// 生产者:投递未完成分片
	var prodWG sync.WaitGroup
	prodWG.Add(1)
	go func() {
		defer prodWG.Add(-1)
		defer close(jobs)
		for i := 0; i < totalChunks; i++ {
			if completed[i] {
				continue
			}
			select {
			case jobs <- job{idx: i}:
			case <-ctx.Done():
				return
			}
		}
	}()

	// 消费者:并发上传
	// 每个 worker 独立打开文件 fd,避免共享 *os.File 的 Seek+Read 在多 goroutine 间交错
	// (实测共享 fd 并发 Seek 导致读到错位数据 → SHA256 不一致)。
	var wg sync.WaitGroup
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Add(-1)
			wf, err := os.Open(localPath)
			if err != nil {
				abort.fail(fmt.Errorf("worker 打开文件失败: %w", err))
				return
			}
			defer wf.Close()

			for j := range jobs {
				if ctx.Err() != nil {
					return
				}
				off := int64(j.idx) * chunkSz
				thisSize := chunkLen(j.idx)
				chunkName := fmt.Sprintf("%s.ftpart%04d", remotePath, j.idx)

				// P2-11:per-chunk SHA256 强制。发送前对该片算 hash(SectionReader
				// 独立于发送再开一遍,流式 64KB 内存),随 query 传给 Agent——
				// Agent 侧 init.SHA256 既有链路收完单片立即比对,损坏当场失败重传,
				// 不再等合并后整文件校验才发现(彼时断点续传只查大小,损坏片被
				// 永久跳过 → 整文件重试 2 次全败,只能人工清远端分片)。
				chunkSHA, shaErr := computeSectionSHA256(wf, off, thisSize)
				if shaErr != nil {
					abort.fail(fmt.Errorf("分片 %d 算 SHA256 失败: %w", j.idx, shaErr))
					return
				}

				var lastErr error
				for retry := 0; retry < chunkMaxRetryArg; retry++ {
					if ctx.Err() != nil {
						return
					}
					// R3 流式:用 SectionReader 边读边传(不再 make 10MB slice)。
					// 内存从 10MB/worker 降到 ~64KB/worker,且 ContentLength 正确。
					section := io.NewSectionReader(wf, off, thisSize)
					// Phase1 直连优先:单片先试直连(票据按基路径签发,前缀覆盖 .ftpartNNNN;
					// probe 失败/Agent 未开启时 directDisabled 熔断,后续片直接走中继零开销)
					// Agent 明确拒绝了这一片:逐片重试、整文件重试都只会得到同一句——停手,原样上报
					// (退出码由它带出去:策略拦截 5、资源未找到 4)。2026-12-24
					directRefused := false
					if !noDirectMode && !directDisabled.Load() {
						if derr := tryDirectUploadChunk(cfg, agentID, chunkName, section, thisSize, chunkSHA, remotePath); derr == nil {
							uploaded.Add(thisSize)
							break // 分片成功,退出重试循环(continue 会把成功当重试再来一遍)
						} else if isExitFinalRefusal(derr) {
							directRefused = true // 直连那头已经明确了,不必再问一遍中继
							abort.fail(fmt.Errorf("分片 %d: %w", j.idx, derr))
						}
						// 直连失败可能已部分消费 section(resume seek/传输中断),
						// 回卷到起点再走中继,否则中继收到残缺流 → SHA 不符
						section.Seek(0, io.SeekStart)
					}
					if directRefused {
						return
					}
					if err := uploadSingleChunk(cfg, agentID, chunkName, section, thisSize, localPath, j.idx, chunkSHA); err != nil {
						lastErr = err
						if isExitFinalRefusal(err) {
							abort.fail(fmt.Errorf("分片 %d: %w", j.idx, err))
							return
						}
						// R3 统计:重试计数(首次失败也算,供最终摘要输出)
						stats.totalRetries.Add(1)
						if retry == 0 {
							stats.retriedChunks.Add(1) // 该片首次重试
						}
						// R4 指数退避:1s/2s/4s,上限 30s;"占用冲突"用更长退避让前一个传输完成
						backoff := time.Duration(1<<retry) * time.Second
						if backoff > 30*time.Second {
							backoff = 30 * time.Second
						}
						if strings.Contains(err.Error(), "占用") {
							backoff = 5 * time.Second // 占用冲突等更久
						}
						if retry+1 >= chunkMaxRetryArg {
							break // 最后一次也失败了:没有下一次可等,不再白等一个退避(2026-12-24)
						}
						if !waitBackoff(ctx, backoff) {
							return
						}
						continue
					}
					uploaded.Add(thisSize)
					lastErr = nil
					break
				}
				if lastErr != nil {
					abort.fail(fmt.Errorf("分片 %d 传 %d 次均失败: %w", j.idx, chunkMaxRetryArg, lastErr))
					return
				}
			}
		}()
	}

	// 进度刷新(主 goroutine,避免多 goroutine 交错输出)
	// R6:瞬时速率(滑动窗口最近 2s)+ ETA
	var lastSample int64
	lastSampleTime := startTime
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
outer:
	for {
		select {
		case <-done:
			break outer
		case <-ctx.Done():
			break outer
		case <-ticker.C:
			up := uploaded.Load()
			elapsed := time.Since(startTime).Seconds()
			avgRate := float64(up) / 1024 / 1024 / elapsed
			// R6:瞬时速率 = 最近采样窗口的 Δbytes / Δt
			now := time.Now()
			dt := now.Sub(lastSampleTime).Seconds()
			instRate := avgRate
			if dt > 0.1 {
				instRate = float64(up-lastSample) / 1024 / 1024 / dt
			}
			lastSample = up
			lastSampleTime = now
			pct := up * 100 / totalSize
			// ETA = 剩余字节 / 瞬时速率
			eta := ""
			if instRate > 0.01 {
				remain := float64(totalSize-up) / 1024 / 1024 / instRate
				if remain > 0 {
					eta = "| ETA " + formatDuration(int64(remain))
				}
			}
			textf("\r   进度: %d%% (%s / %s) | %.2f MB/s %s | %d 路   ",
				pct, formatSize(up), formatSize(totalSize), instRate, eta, conc)
		}
	}
	textln()

	// 有分片失败:错误一定已经在(取消发生在投递之后,见 chunkAbort)
	if err, ok := abort.take(); ok {
		return err
	}

	// 5. 合并分片(按目标平台选方言)。合并要把数据过三遍——读一遍分片、写一遍、再读一遍算哈希——
	// 超时随文件大小走(修前固定 600 秒:大文件在慢盘上合并到一半被杀,每一轮重试都死在这一步)
	textf("   合并分片 + 校验...\n")
	stdout, err := runOpsDialect(cfg, agentID, buildMergeCommand(remotePath, totalChunks, localSHA), buildMergeCommandSh(remotePath, totalChunks, localSHA), chunkTaskTimeout(60, 600, 3, totalSize))
	if err != nil {
		return mergeFailure(stdout, err)
	}

	// 6. 校验 SHA256
	remoteSHA := extractSHAFromOutput(stdout)
	if remoteSHA == "" {
		return fmt.Errorf("合并任务成功结束,但输出里没有「MERGE_OK <sha256>」: %q", strings.TrimSpace(stdout))
	}

	// 比对(成功时返回,外层 fileUploadChunked 负责输出统计)
	if remoteSHA != localSHA {
		return fmt.Errorf("SHA256 校验失败: 远端=%s 本地=%s(可能源文件被修改或网络损坏)", remoteSHA[:16], localSHA[:16])
	}
	return nil
}

// mergeFailure 给合并任务的失败分类。远端脚本自己报的 MERGE_FAIL 与 Relay 拒收任务是结构性的——
// 包上 errXferStructural,外层不再整文件重试(重传一遍还是同样的结果);其余(网络、超时、脚本的
// 异常退出)按原样交给外层重试——分片还在目标机上,重试那一轮断点续传,不会重传。
// 修前这里不看任务成败、也不看 stderr:失败一律报「合并完成但未获取到 SHA256」,还被当成可重试。
func mergeFailure(stdout string, err error) error {
	for _, line := range splitLines(stdout) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "MERGE_FAIL") {
			if strings.HasPrefix(line, "MERGE_FAIL sha") {
				// 拼出来的哈希与本地对不上:目标文件没动、分片还在——不包结构性的标记,外层重试一轮,
				// 续传按内容认片,只重传对不上的那几片(2026-12-24)
				return fmt.Errorf("%s: %v", line, err)
			}
			return fmt.Errorf("%s: %v(%w)", line, err, errXferStructural)
		}
	}
	var ee *exitError
	if errors.As(err, &ee) || isRetryableErr(err) {
		return fmt.Errorf("合并任务失败: %w", err)
	}
	return fmt.Errorf("合并任务没发出去: %v(%w)", err, errXferStructural)
}

// uploadSingleChunk 上传单个分片(复用现有 upload 端点)。
// R3 流式:body 是分片内容 reader(SectionReader),length 是精确字节数。
// R4:失败时读取错误 body 前 512 字节拼进错误信息(区分磁盘满/路径拒绝/占用)。
// P2-11:chunkSHA 非空时随 query 传给 Agent(单片收完立即校验,损坏当场失败)。
func uploadSingleChunk(cfg config, agentID, chunkName string, body io.Reader, length int64, srcFile string, idx int, chunkSHA string) error {
	transferID := fmt.Sprintf("xfer-%d-chunk%d", uniqueNano(), idx)

	q := url.Values{}
	q.Set("agent_id", agentID)
	q.Set("path", chunkName)
	q.Set("transfer_id", transferID)
	q.Set("size", fmt.Sprintf("%d", length))
	if chunkSHA != "" {
		q.Set("sha256", chunkSHA)
	}
	u := cfg.relay + "/api/transfer/upload?" + q.Encode()

	req, err := http.NewRequest("POST", u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.token)
	req.ContentLength = length // R3:精确 CL(不再 -1),nginx/Agent 更稳

	resp, err := streamingClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		// R4:读错误 body 前 512 字节,拼进错误信息
		errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(errSnippet))
		if resp.StatusCode == http.StatusForbidden {
			// 路径策略拒绝是终态(与整文件路径同一个退出码 5):重试只会得到同一句(2026-12-24)
			return errBlocked(fmt.Sprintf("分片 %d 被拒绝: %s", idx, msg))
		}
		if msg != "" {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// remotePart 目标机上列出来的一片分片:序号、字节数、远端算出的 SHA256(算不了时为空)。
type remotePart struct {
	idx  int
	size int64
	sha  string
}

// listRemoteChunks 列目标机上目标文件的分片(名字 | 字节数 | SHA256)。查询按目标平台选方言;
// 目标目录不存在时远端输出为空(「没有已传的分片」是正常答案)。
// 列一片算一片的哈希,任务超时随文件大小走、不封顶(修前按 64MB/s 估、封顶 600 秒:大文件列不完被杀,
// 这一轮就丢掉续传、整文件重传)。
func listRemoteChunks(cfg config, agentID, remotePath string, totalSize int64) ([]remotePart, error) {
	stdout, err := runOpsDialect(cfg, agentID, buildChunkListCommand(remotePath), buildChunkListCommandSh(remotePath), chunkTaskTimeout(30, 0, 1, totalSize))
	if err != nil {
		return nil, err
	}
	// line 格式: DigitalHuman.zip.ftpart00|10485760|<sha256>
	// 2026-09-16:Get-ChildItem 返回的是裸文件名,前缀必须用 base name
	// (绝对路径模式下 remotePath 含目录,直接拼会永不匹配)。
	prefix := remoteBaseName(remotePath) + ".ftpart"
	var out []remotePart
	for _, line := range splitLines(stdout) {
		fields := splitBy(line, "|")
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		if len(name) <= len(prefix) {
			continue
		}
		// 序号必须是纯数字(无 .part 后缀),否则是传输中的临时文件
		idxStr := name[len(prefix):]
		idx := 0
		if !allDigits(idxStr) {
			continue
		}
		idx, err = strconv.Atoi(idxStr)
		if err != nil || idx < 0 {
			continue
		}
		sz, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		sha := ""
		if len(fields) >= 3 {
			sha = strings.TrimSpace(fields[2])
		}
		out = append(out, remotePart{idx: idx, size: sz, sha: sha})
	}
	return out, nil
}

// allDigits 非空且全是十进制数字。
func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// completedChunks 在列表里认出内容与本地一致的片:序号在范围内、大小对得上、SHA256 与本地那一段相同。
// 远端算不出哈希的片(列表里是 NOHASH 或没有这一栏)不算完成——重传一遍比跳过一片坏片便宜
// (2026-12-24。修前只看名字和大小:上一版文件留下的同大小分片、传坏的分片都被当成已传完,
// 合并出来一定对不上;重试的那一轮还认同一片,只能人工去目标机上清分片)。
func completedChunks(parts []remotePart, localPath string, totalChunks int, totalSize, chunkSz int64) map[int]bool {
	completed := make(map[int]bool)
	if len(parts) == 0 {
		return completed
	}
	f, err := os.Open(localPath)
	if err != nil {
		return completed
	}
	defer f.Close()
	for _, p := range parts {
		if p.idx < 0 || p.idx >= totalChunks || !isLowerHex64(p.sha) {
			continue
		}
		// 校验大小:已完成的片应有完整 chunkSize(最后一片可能更小)
		off := int64(p.idx) * chunkSz
		expected := chunkSz
		if off+chunkSz > totalSize {
			expected = totalSize - off
		}
		if p.size != expected {
			continue
		}
		local, err := computeSectionSHA256(f, off, expected)
		if err != nil || local != p.sha {
			continue
		}
		completed[p.idx] = true
	}
	return completed
}

// checkCompletedChunks 查目标机已完成的分片(断点续传),只认内容与本地一致的片(见 completedChunks)。
// 查询失败时保守返回空(这一轮全量上传),并把原因打出来——
// 修前发的是 powershell 任务且失败不出声,Linux Agent 上每轮重试都把已传的分片重传一遍。
func checkCompletedChunks(cfg config, agentID, localPath string, remotePath string, totalChunks int, totalSize int64, chunkSz int64) map[int]bool {
	completed := make(map[int]bool)
	// 绝对路径直接列目标目录(绝对路径下原 Join-Path 拼出非法路径,列不到任何分片 → 断点续传失效)
	parts, err := listRemoteChunks(cfg, agentID, remotePath, totalSize)
	if err != nil {
		fmt.Fprintf(os.Stderr, "\n   ⚠️ 查询已传分片失败,这一轮全量上传: %v\n", err)
		return completed
	}
	return completedChunks(parts, localPath, totalChunks, totalSize, chunkSz)
}

// computeFileSHA256 算文件的 SHA256(流式,64KB buffer)。
func computeFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 64*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// computeSectionSHA256 算文件 [off, off+size) 段的 SHA256(流式 SectionReader,
// 不把分片载入内存——与 R3 发送路径同一低内存约定,代价是该片多读一遍磁盘)。
// P2-11:供分片上传前计算 per-chunk hash。
func computeSectionSHA256(f *os.File, off, size int64) (string, error) {
	h := sha256.New()
	section := io.NewSectionReader(f, off, size)
	if _, err := io.CopyBuffer(h, section, make([]byte, 64*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// mergeOKRe 匹配合并脚本的成功标记:MERGE_OK + 64 位小写十六进制(别的都不算)。
var mergeOKRe = regexp.MustCompile(`^MERGE_OK ([0-9a-f]{64})$`)

// extractSHAFromOutput 从 "MERGE_OK <sha256>" 格式提取 hash;没有这样的一行就返回空串
// (修前取的是 "MERGE_OK " 后面的任意文本)。
func extractSHAFromOutput(stdout string) string {
	for _, line := range splitLines(stdout) {
		if m := mergeOKRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			return m[1]
		}
	}
	return ""
}

// splitLines 简单分行。
func splitLines(s string) []string {
	var lines []string
	cur := ""
	for _, ch := range s {
		if ch == '\n' || ch == '\r' {
			if cur != "" {
				lines = append(lines, cur)
				cur = ""
			}
		} else {
			cur += string(ch)
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

// splitBy 简单分割。
func splitBy(s, sep string) []string {
	var parts []string
	cur := ""
	for i := 0; i < len(s); i++ {
		if i+len(sep) <= len(s) && s[i:i+len(sep)] == sep {
			parts = append(parts, cur)
			cur = ""
			i += len(sep) - 1
		} else {
			cur += string(s[i])
		}
	}
	parts = append(parts, cur)
	return parts
}
