// CLI 分片下载(O3 优化)。
//
// 大文件下载切成 N 个独立分片,每片一个 HTTP 请求(带 offset/limit),
// 并发下载到本地 .ftpartNN,全部完成后合并 + SHA256 校验。
//
// 解决问题:
//   - 单连接流式下载在慢链路撞 Relay 30min ctx 超时
//   - 并发下载重叠 RTT,提速(同上传)
//   - 断点续传:本地 .ftpartNN 存在且大小对得上则跳过——前提是它们的来路对得上(<local>.ftpart.json 记着
//     远端文件的大小 / 哈希 / 分片大小;对不上的分片整个丢掉重下)
//   - 合并:先合并到 <local>.merging,对上远端 SHA256 才改名顶替目标文件
//
// 协议(复用 /api/transfer/download + 新增 offset/limit query 参数):
//   - Agent 收到 Offset>0 的 init 时 Seek 到偏移,limit>0 时只读 limit 字节
//   - 每片独立 transfer_id,写到本地 .ftpartNN

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// remoteFileSize 查远端文件大小(按目标 Agent 的平台选 PowerShell / sh 方言,见 chunked_remote.go)。
// 修前只发 powershell 任务:Linux Agent 上从来查不到,main 里 `err == nil` 的判断让分片下载悄悄不发生;
// 路径原样拼进单引号、绝对路径也被 Join-Path $ws、Test-Path 用位置参数(路径带方括号的文件查不到);
// 任务失败只报「无法解析文件大小」。文件不存在时返回 errRemoteNotFound。
func remoteFileSize(cfg config, agentID, remotePath string) (int64, error) {
	stdout, err := runOpsDialect(cfg, agentID, chunkStatPS(remotePath), chunkStatSh(remotePath), 30)
	if err != nil {
		return 0, fmt.Errorf("查远端文件大小失败: %w", err)
	}
	return parseRemoteSize(stdout)
}

// remoteFileSHA256 查远端文件 SHA256(按目标 Agent 的平台选方言)。文件不存在时返回 errRemoteNotFound。
// totalSize 是远端文件的大小:要把整个文件读一遍,任务超时随它走(见 chunkTaskTimeout;修前固定 120 秒,
// 大文件在慢盘上算不完就被杀,下载因此丢掉整文件校验)。
func remoteFileSHA256(cfg config, agentID, remotePath string, totalSize int64) (string, error) {
	stdout, err := runOpsDialect(cfg, agentID, chunkShaPS(remotePath), chunkShaSh(remotePath), chunkTaskTimeout(30, 120, 1, totalSize))
	if err != nil {
		return "", fmt.Errorf("查远端文件 SHA256 失败: %w", err)
	}
	return parseRemoteSHA(stdout)
}

// fileDownloadChunked 分片下载大文件。
//
// 流程:
//  1. 查远端 SHA256(按平台选方言;大小已知不用查)
//  2. 检查本地已存在的 .ftpartNN(断点续传)
//  3. 并发下载每片(offset/limit → /api/transfer/download)
//  4. 本地合并 + SHA256 校验
func fileDownloadChunked(cfg config, agentID, remotePath, localPath string, totalSize int64) error {
	// 同一个本地文件,同一时刻只许一个下载在写:分片 <目标>.ftpartNNNN 和 <目标>.merging 是共用的(见 downloadlock.go)
	release, err := acquireDownloadLock(localPath)
	if err != nil {
		return err
	}
	defer release()
	chunkSz := chunkSizeArg
	totalChunks := int((totalSize + chunkSz - 1) / chunkSz)
	conc := concurrencyArg
	if conc < 1 {
		conc = 1
	}
	if conc > totalChunks {
		conc = totalChunks
	}

	textf("📦 分片下载: %s:%s (%s, %d 片 × %s) → %s\n",
		agentID, remotePath, formatSize(totalSize), totalChunks, formatSize(chunkSz), localPath)
	textf("   并发: %d 路,重试: %d 次/片\n", conc, chunkMaxRetryArg)

	// 1. 查远端 SHA256(用于最终校验,大小已知不用查)
	textf("   查询远端 SHA256...\n")
	remoteSHA, err := remoteFileSHA256(cfg, agentID, remotePath, totalSize)
	switch {
	case errors.Is(err, errRemoteNotFound):
		// 大小查得到、哈希查不到:文件在两次查询之间没了——直接报,别去下一堆注定失败的分片
		return fmt.Errorf("远端文件不存在: %s", remotePath)
	case err != nil:
		fmt.Fprintf(os.Stderr, "   ⚠️ 查询 SHA256 失败,下载完成后不做整文件校验: %v\n", err)
	default:
		textf("   远端 SHA256: %s\n", remoteSHA)
	}

	// 2. 断点续传:先核对分片的来路,再认已完成的片
	// 分片属于「哪个 Agent 上的哪个文件、哪个版本(大小 + 哈希)、按多大切的」记在 <local>.ftpart.json 里。
	// 对不上的分片(没有这份记录、远端文件换了版本、换了分片大小)一律丢掉重下:只看大小时,上一版文件
	// 留下的同大小分片会被拼进去(2026-12-24)。
	partPrefix := localPath + ".ftpart"
	stampPath := partPrefix + ".json"
	stamp := chunkStamp{Agent: agentID, Path: remotePath, Size: totalSize, Chunk: chunkSz, SHA: remoteSHA}
	if !chunkStampMatches(stampPath, stamp) {
		if err := removeChunkParts(partPrefix); err != nil {
			return fmt.Errorf("清不掉旧的分片: %w", err)
		}
	}
	if err := writeChunkStamp(stampPath, stamp); err != nil {
		return fmt.Errorf("记不下分片的来路: %w", err)
	}
	completed := make(map[int]bool)
	for i := 0; i < totalChunks; i++ {
		partFile := fmt.Sprintf("%s%04d", partPrefix, i)
		if info, err := os.Stat(partFile); err == nil {
			// 校验大小:已完成的片应有完整 chunkSz(最后一片可能更小)
			expected := chunkSz
			off := int64(i) * chunkSz
			if off+chunkSz > totalSize {
				expected = totalSize - off
			}
			if info.Size() == expected {
				completed[i] = true
			}
		}
	}
	if len(completed) > 0 {
		textf("   断点续传:跳过 %d/%d 片已完成\n", len(completed), totalChunks)
	}

	// 3. 并发下载
	startTime := time.Now()
	var downloaded atomic.Int64
	var dlTotalRetries atomic.Int64  // R3:重试统计
	var dlRetriedChunks atomic.Int64 // R3:发生过重试的片数
	for i := 0; i < totalChunks; i++ {
		if completed[i] {
			off := int64(i) * chunkSz
			sz := chunkSz
			if off+chunkSz > totalSize {
				sz = totalSize - off
			}
			downloaded.Add(sz)
		}
	}

	type job struct{ idx int }
	jobs := make(chan job, totalChunks)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	abort := newChunkAbort(cancel) // 第一片失败的说了算,同时叫停其余分片

	// 生产者
	go func() {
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

	chunkLen := func(i int) int64 {
		off := int64(i) * chunkSz
		if off+chunkSz > totalSize {
			return totalSize - off
		}
		return chunkSz
	}

	// 消费者
	var wg sync.WaitGroup
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Add(-1)
			for j := range jobs {
				if ctx.Err() != nil {
					return
				}
				off := int64(j.idx) * chunkSz
				thisSize := chunkLen(j.idx)
				partFile := fmt.Sprintf("%s%04d", partPrefix, j.idx)

				var lastErr error
				for retry := 0; retry < chunkMaxRetryArg; retry++ {
					if ctx.Err() != nil {
						return
					}
					if err := downloadSingleChunk(cfg, agentID, remotePath, partFile, off, thisSize, j.idx); err != nil {
						lastErr = err
						if isExitFinalRefusal(err) {
							// Agent 明确拒绝了这一片(路径策略 / 文件不存在):逐片重试只会得到同一句——
							// 停手,原样上报(退出码由它带出去,与整文件路径一致)。2026-12-24
							abort.fail(fmt.Errorf("分片 %d: %w", j.idx, err))
							return
						}
						// R3:重试统计
						dlTotalRetries.Add(1)
						if retry == 0 {
							dlRetriedChunks.Add(1)
						}
						// R4 指数退避:1s/2s/4s,上限 30s
						backoff := time.Duration(1<<retry) * time.Second
						if backoff > 30*time.Second {
							backoff = 30 * time.Second
						}
						if retry+1 >= chunkMaxRetryArg {
							break // 最后一次也失败了:没有下一次可等,不再白等一个退避(2026-12-24)
						}
						if !waitBackoff(ctx, backoff) {
							return
						}
						continue
					}
					downloaded.Add(thisSize)
					lastErr = nil
					break
				}
				if lastErr != nil {
					abort.fail(fmt.Errorf("分片 %d 下载 %d 次均失败: %w", j.idx, chunkMaxRetryArg, lastErr))
					return
				}
			}
		}()
	}

	// 进度(R6:瞬时速率 + ETA)
	var lastSample int64
	lastSampleTime := startTime
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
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
			dl := downloaded.Load()
			elapsed := time.Since(startTime).Seconds()
			avgRate := float64(dl) / 1024 / 1024 / elapsed
			now := time.Now()
			dt := now.Sub(lastSampleTime).Seconds()
			instRate := avgRate
			if dt > 0.1 {
				instRate = float64(dl-lastSample) / 1024 / 1024 / dt
			}
			lastSample = dl
			lastSampleTime = now
			pct := dl * 100 / totalSize
			eta := ""
			if instRate > 0.01 {
				remain := float64(totalSize-dl) / 1024 / 1024 / instRate
				if remain > 0 {
					eta = "| ETA " + formatDuration(int64(remain))
				}
			}
			textf("\r   进度: %d%% (%s / %s) | %.2f MB/s %s | %d 路   ",
				pct, formatSize(dl), formatSize(totalSize), instRate, eta, conc)
		}
	}
	textln()

	// 有分片失败:错误一定已经在(见 chunkAbort.fail),原样上报
	if err, ok := abort.take(); ok {
		return err
	}

	// 4. 本地合并 + 校验(S2:合并时流式算 SHA256,省一次全量读)
	// 先合并到 <目标>.merging,对上远端哈希才改名顶替目标文件——校验不通过时目标位置原有的文件不动
	// (2026-12-24。修前直接写目标文件:先删分片、先打「完成」,然后才比哈希,对不上时目标位置留的是一个错文件)。
	textf("   合并分片 + 校验...\n")
	merging := localPath + ".merging"
	localSHA, err := mergePartsLocal(partPrefix, merging, totalChunks)
	if err != nil {
		os.Remove(merging)
		return fmt.Errorf("合并失败: %w", err)
	}
	if remoteSHA != "" && localSHA != remoteSHA {
		os.Remove(merging)
		// 分片里有一片对不上:留着下一轮还是错,连凭据一起丢掉(下一遍整个重下)
		_ = removeChunkParts(partPrefix)
		fmt.Fprintf(os.Stderr, "   ⚠️  校验不一致!远端=%s 本地=%s\n", remoteSHA, localSHA)
		return fmt.Errorf("SHA256 校验失败")
	}
	if err := os.Rename(merging, localPath); err != nil {
		os.Remove(merging)
		return fmt.Errorf("落盘失败: %w", err)
	}
	// 清理分片
	_ = removeChunkParts(partPrefix)

	elapsed := time.Since(startTime)
	textf("✅ 分片下载完成: %s\n", formatSize(totalSize))
	textf("   耗时: %s (%.2f MB/s)\n", elapsed.Truncate(time.Second), float64(totalSize)/elapsed.Seconds()/1024/1024)
	textf("   本地 SHA256: %s\n", localSHA)
	// R3:重试/断点续传统计摘要
	retries := dlTotalRetries.Load()
	chunks := dlRetriedChunks.Load()
	if retries > 0 || len(completed) > 0 {
		textf("   下载统计: 重试 %d 片共 %d 次 | 断点续传 %d 片\n", chunks, retries, len(completed))
	}
	if remoteSHA != "" {
		textf("   ✅ SHA256 一致\n")
	} else {
		// 开头的警告早被进度输出冲走了:收尾再说一遍,免得看上去和校验过的一样(2026-12-24)
		textf("   ⚠️  没有做整文件校验:远端 SHA256 没查到(见开头的警告),这份文件与远端是否一致没有核对过\n")
	}
	lastXfer = xferOutcome{
		Direction: "download", Mode: "chunked", AgentID: agentID, RemotePath: remotePath, LocalPath: localPath,
		Bytes: totalSize, SHA256: remoteSHA, SHA256Verified: remoteSHA != "", ResumedChunks: len(completed),
	}
	return nil
}

// chunkStamp 断点续传的凭据:本地分片属于哪个 Agent 上的哪个文件、哪个版本、按多大切的。
type chunkStamp struct {
	Agent string `json:"agent"`
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	Chunk int64  `json:"chunk"`
	SHA   string `json:"sha,omitempty"` // 查不到远端哈希时为空
}

// chunkStampMatches 凭据在、读得出、而且每一项都对得上才算对得上。读不出来(没有、写坏了)一律算对不上:
// 分片来路不明就重下,比拼出一个错文件便宜。
func chunkStampMatches(path string, want chunkStamp) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var got chunkStamp
	if json.Unmarshal(b, &got) != nil {
		return false
	}
	return got == want
}

func writeChunkStamp(path string, st chunkStamp) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0644)
}

// isChunkPartName 名字是不是这份下载的分片:<目标>.ftpart + 至少 4 位数字,或者凭据 <目标>.ftpart.json。
// 别的不动——用户自己的 .ftpart_notes.txt 之类不归这里管。
func isChunkPartName(partPrefix, name string) bool {
	rest := strings.TrimPrefix(name, partPrefix)
	if rest == name {
		return false
	}
	if rest == ".json" {
		return true
	}
	return len(rest) >= 4 && allDigits(rest)
}

// removeChunkParts 删掉这份下载的全部分片和凭据。只动文件,不动目录。
func removeChunkParts(partPrefix string) error {
	dir := filepath.Dir(partPrefix)
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var firstErr error
	base := filepath.Base(partPrefix)
	for _, e := range ents {
		if e.IsDir() || !isChunkPartName(base, e.Name()) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// downloadSingleChunk 下载单个分片到 partFile。
// off = 文件内偏移,thisSize = 本次下载字节数。
func downloadSingleChunk(cfg config, agentID, remotePath, partFile string, off, thisSize int64, idx int) error {
	// Phase1 直连优先:单片先试直连(offset/limit 分片);不可达时熔断走中继
	if !noDirectMode && !directDisabled.Load() {
		if derr := tryDirectDownloadChunk(cfg, agentID, remotePath, partFile, off, thisSize); derr == nil {
			return nil
		} else if isExitFinalRefusal(derr) {
			return derr // 直连那头 Agent 已经明确了,不必再问一遍中继
		}
	}
	transferID := fmt.Sprintf("dl-%d-chunk%d", uniqueNano(), idx)
	q := url.Values{}
	q.Set("agent_id", agentID)
	q.Set("path", remotePath)
	q.Set("transfer_id", transferID)
	q.Set("offset", fmt.Sprintf("%d", off))
	q.Set("limit", fmt.Sprintf("%d", thisSize))
	u := cfg.relay + "/api/transfer/download?" + q.Encode()

	req, err := http.NewRequest("POST", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.token)

	resp, err := streamingClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		// R4:读错误 body 前 512 字节
		errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(errSnippet))
		// Agent 的明确拒绝是终态,退出码与整文件路径一致(策略拦截 5、资源未找到 4;2026-12-24)
		switch resp.StatusCode {
		case http.StatusForbidden:
			return errBlocked(fmt.Sprintf("分片 %d 被拒绝: %s", idx, msg))
		case http.StatusNotFound:
			return errNotFound(fmt.Sprintf("分片 %d 下载失败: %s", idx, msg))
		}
		if msg != "" {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	// 写到临时文件(原子替换语义:先写 .part 再 rename,但这里直接写 partFile,
	// 断点续传靠大小校验,不完整的片会被重新下载)
	f, err := os.Create(partFile)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return err
	}
	// 校验下载大小
	info, err := os.Stat(partFile)
	if err != nil {
		return err
	}
	if info.Size() != thisSize {
		return fmt.Errorf("分片 %d 大小不匹配: 期望 %d 实际 %d", idx, thisSize, info.Size())
	}
	return nil
}

// mergePartsLocal 本地合并分片,边合并边算 SHA256(S2:省一次全量读)。
// 返回合并后文件的 SHA256 hex。
func mergePartsLocal(partPrefix, dstFile string, totalChunks int) (string, error) {
	f, err := os.Create(dstFile)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// S2:MultiWriter 让 io.Copy 同时写文件 + 喂 hasher,合并完直接得到 hash
	hasher := sha256.New()
	mw := io.MultiWriter(f, hasher)
	buf := make([]byte, 64*1024)
	for i := 0; i < totalChunks; i++ {
		partFile := fmt.Sprintf("%s%04d", partPrefix, i)
		pf, err := os.Open(partFile)
		if err != nil {
			return "", fmt.Errorf("打开分片 %d 失败: %w", i, err)
		}
		if _, err := io.CopyBuffer(mw, pf, buf); err != nil {
			pf.Close()
			return "", fmt.Errorf("合并分片 %d 失败: %w", i, err)
		}
		pf.Close()
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
