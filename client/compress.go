// Package client — 文件传输 gzip 压缩(O3:大文件提速)。
//
// UploadCompressed / DownloadDecompressed:传输前 gzip 压缩,接收后自动解压。
// 适合文本类大文件(日志/配置/代码),压缩比 5-10x,网络提速显著。
// 二进制文件(已压缩的 zip/exe/dmg)效果有限,不推荐用。
package client

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// downloadMaxTime 没给 ctx 期限时下载的上限(与 Relay 那头传输的 30 分钟一致)。
const downloadMaxTime = 30 * time.Minute

// UploadCompressed 上传文件(发送前 gzip 压缩)。
// 注:Relay 侧需要支持 gzip 解压(通过 Content-Encoding: gzip),
// 当前 Relay 的 stream-through 模式直接透传 body(不自动解压),
// 所以 Agent 侧收到的是 gzip 数据 — Agent 需在写入前解压。
// 简化:仅在 reader 端压缩,接收端需用 DownloadCompressed 对应解压。
func (s *FileService) UploadCompressed(agentID, remotePath string, reader io.Reader) error {
	// gzip 包装 reader
	gzReader, gzWriter := io.Pipe()
	go func() {
		gz := gzip.NewWriter(gzWriter)
		io.Copy(gz, reader)
		gz.Close()
		gzWriter.Close()
	}()
	return s.Upload(agentID, remotePath, gzReader)
}

// DownloadDecompressed 下载文件(接收后 gzip 解压)。
// 注:Agent 侧需配合 gzip 压缩发送(通过 file transfer 的 Content-Encoding),
// 当前简化:仅在 SDK 侧解压(假设 Agent 发送的是 gzip 数据)。
// 生产推荐:文件本身不加压缩,走 stream-through 原样传;
// 仅在特定场景(如拉日志)用此方法。
func (s *FileService) DownloadDecompressed(agentID, remotePath string, writer io.Writer) error {
	pr, pw := io.Pipe()
	// 提前返回时关掉读端,下载那个 goroutine 的写入才会失败退出(不然它一直卡在 pipe 上)
	defer pr.Close()
	errCh := make(chan error, 1)
	go func() {
		err := s.downloadToWriter(agentID, remotePath, pw)
		pw.Close()
		errCh <- err
	}()
	gz, err := gzip.NewReader(pr)
	if err != nil {
		return err
	}
	defer gz.Close()
	_, copyErr := io.Copy(writer, gz)
	if copyErr != nil {
		return copyErr
	}
	return <-errCh
}

// Download 下载文件(原样字节写入 writer)。
//
// 走流式连接:修前用带 60 秒总超时的 http 客户端,慢链路上大文件下到 60 秒被客户端自己掐断;
// 现在没有期限的话上限 30 分钟,要用 ctx 控制时限用 DownloadContext。
func (s *FileService) Download(agentID, remotePath string, w io.Writer) error {
	return s.DownloadContext(context.Background(), agentID, remotePath, w)
}

// DownloadContext 同 Download,时限与取消由 ctx 决定(没有期限时上限 30 分钟)。
func (s *FileService) DownloadContext(ctx context.Context, agentID, remotePath string, w io.Writer) error {
	if strings.TrimSpace(agentID) == "" || strings.TrimSpace(remotePath) == "" {
		return fmt.Errorf("下载: agent_id 与 path 不能为空")
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, downloadMaxTime)
		defer cancel()
	}
	q := url.Values{}
	q.Set("agent_id", agentID)
	q.Set("path", remotePath)
	// 每次下载一个自己的 transfer_id。修前写死 "dl-compress":Relay 按 transfer_id 给数据分流,
	// 并发的第二次下载会顶掉第一次的通道,第一次永远等不到数据。
	q.Set("transfer_id", newID("sdk-dl"))
	req, err := http.NewRequestWithContext(ctx, "POST", s.c.baseURL+"/api/transfer/download?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if s.c.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.c.token)
	}
	resp, err := s.c.stream.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("下载超时或被取消: %w", ctx.Err())
		}
		return fmt.Errorf("下载: %w", err)
	}
	defer func() { drainBody(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("下载被拒: %w", statusError("POST", "/api/transfer/download", resp))
	}
	if written, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("下载中断: %w", err)
	} else if v := resp.Header.Get("X-Xfer-Size"); v != "" {
		// 长度对账(2026-12-25):Relay 在整文件下载的应答头里带文件大小。应答正常收尾了、字节却不够的事是有的——
		// Agent 断线之后 Relay 掐断连接(上面那一支报「下载中断」),中间的代理可能把掐断「理顺」成正常收尾。
		// 这里是第二道;老 Relay 没有这个头,没法对。
		if want, perr := strconv.ParseInt(v, 10, 64); perr == nil && want >= 0 && written != want {
			return fmt.Errorf("下载不完整: 收到 %d 字节,应为 %d", written, want)
		}
	}
	return nil
}

// downloadToWriter 下载到 writer(不限期限的入口,等价于 Download)。
func (s *FileService) downloadToWriter(agentID, remotePath string, w io.Writer) error {
	return s.Download(agentID, remotePath, w)
}
