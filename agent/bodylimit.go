// Agent 侧直连传输与 metrics 请求体的空闲超时策略。
// 共享的 deadline 刷新和未读请求体保护位于 internal/httpbody。
package main

import (
	"io"
	"net/http"

	"github.com/V-T-V/reins/internal/httpbody"
)

// bodyIdleTimeout is kept local so the Agent's listener policy can be tuned and tested independently.
var bodyIdleTimeout = httpbody.DefaultIdleTimeout

func withIdleTimeout(w http.ResponseWriter, req *http.Request) io.ReadCloser {
	return httpbody.NewBody(w, req.Body, bodyIdleTimeout)
}

func drainBound(next http.Handler) http.Handler {
	return httpbody.BoundDrain(next, bodyIdleTimeout)
}
