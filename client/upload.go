package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// uploadHashMax 不可回退的 reader 多大以内先整体读进内存来算校验和;再大的只传、不算。
const uploadHashMax = 64 << 20

// uploadMaxTime 没给 ctx 期限时的上限(与 Relay 那头上传的 30 分钟一致)。
const uploadMaxTime = 30 * time.Minute

// Upload 上传文件(reader → Agent 远端路径)。
//
// 能回退的 reader(*os.File、bytes.Reader、strings.Reader 等)先算出大小与 SHA256 随请求发给 Relay,
// Agent 落盘后核对——传坏了会报错;不可回退但不超过 64MB 的先读进内存算;再大的不带校验和。
// 上传走流式连接:修前走带 60 秒总超时的 http 客户端,慢链路上大文件传到 60 秒被客户端自己掐断;
// 现在没有期限的话上限 30 分钟,要用 ctx 控制时限用 UploadContext。
func (s *FileService) Upload(agentID, remotePath string, reader io.Reader) error {
	return s.UploadContext(context.Background(), agentID, remotePath, reader)
}

// UploadContext 同 Upload,时限与取消由 ctx 决定(没有期限时上限 30 分钟)。
func (s *FileService) UploadContext(ctx context.Context, agentID, remotePath string, reader io.Reader) error {
	if strings.TrimSpace(agentID) == "" || strings.TrimSpace(remotePath) == "" {
		return fmt.Errorf("上传: agent_id 与 path 不能为空")
	}
	if reader == nil {
		return fmt.Errorf("上传: reader 不能为 nil")
	}
	var size int64 = -1
	var sum []byte
	if rs, ok := reader.(io.ReadSeeker); ok {
		size, sum = hashSeeker(rs)
	} else if l, ok := reader.(interface{ Len() int }); ok && l.Len() <= uploadHashMax {
		// 读完放进内存再发:大小与校验和都有了
		if data, err := io.ReadAll(reader); err == nil {
			h := sha256.Sum256(data)
			size, sum = int64(len(data)), h[:]
			reader = bytes.NewReader(data)
		}
	}
	q := url.Values{}
	q.Set("agent_id", agentID)
	q.Set("path", remotePath)
	q.Set("transfer_id", newID("sdk-xfer"))
	if size >= 0 {
		q.Set("size", strconv.FormatInt(size, 10))
	}
	if sum != nil {
		q.Set("sha256", hex.EncodeToString(sum))
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, uploadMaxTime)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, "POST", s.c.baseURL+"/api/transfer/upload?"+q.Encode(), reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if s.c.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.c.token)
	}
	resp, err := s.c.stream.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("上传超时或被取消: %w", ctx.Err())
		}
		return fmt.Errorf("上传: %w", err)
	}
	defer func() { drainBody(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("上传被拒: %w", statusError("POST", "/api/transfer/upload", resp))
	}
	return nil
}

// hashSeeker 对可回退的 reader 算大小与 SHA256,算完回到原来的位置。算不出来就都不要(size 为 -1、sum 为 nil)。
func hashSeeker(rs io.ReadSeeker) (size int64, sum []byte) {
	start, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return -1, nil
	}
	end, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		_, _ = rs.Seek(start, io.SeekStart)
		return -1, nil
	}
	size = end - start
	if _, err := rs.Seek(start, io.SeekStart); err != nil {
		return -1, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(rs, size)); err != nil {
		sum = nil
	} else {
		sum = h.Sum(nil)
	}
	if _, err := rs.Seek(start, io.SeekStart); err != nil {
		// 回不去了:大小也别报,免得 Agent 按错误的内容核对
		return -1, nil
	}
	return size, sum
}
