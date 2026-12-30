// Package httpbody provides shared guards for HTTP request bodies.
package httpbody

import (
	"errors"
	"io"
	"net/http"
	"time"
)

// DefaultIdleTimeout is the maximum time between successful request-body reads.
const DefaultIdleTimeout = 30 * time.Second

// Body forwards reads and closes while tracking whether reading has finished.
// A positive idle duration refreshes the connection read deadline before each
// read. Unsupported deadlines are disabled for this wrapper after the first
// failed attempt.
type Body struct {
	body io.ReadCloser
	rc   *http.ResponseController
	idle time.Duration
	done bool
}

// NewBody wraps body and refreshes the read deadline when idle is positive.
func NewBody(w http.ResponseWriter, body io.ReadCloser, idle time.Duration) *Body {
	var rc *http.ResponseController
	if idle > 0 {
		rc = http.NewResponseController(w)
	}
	return &Body{body: body, rc: rc, idle: idle}
}

// Track reuses an already tracked direct body. It never unwraps another layer.
func Track(body io.ReadCloser) *Body {
	if tracked, ok := body.(*Body); ok {
		return tracked
	}
	return &Body{body: body}
}

// Read delegates to the source body and records EOF or any read error.
func (b *Body) Read(p []byte) (int, error) {
	if b.rc != nil {
		if err := b.rc.SetReadDeadline(time.Now().Add(b.idle)); err != nil {
			b.rc = nil
		}
	}
	n, err := b.body.Read(p)
	if err != nil {
		b.done = true
	}
	return n, err
}

// Close forwards to the wrapped body.
func (b *Body) Close() error { return b.body.Close() }

// Done reports whether a read returned EOF or another error.
func (b *Body) Done() bool { return b.done }

// BoundDrain limits net/http's post-handler attempt to read an unread request
// body. Hijacked connections and bodies already read or failed by the handler
// are left untouched.
func BoundDrain(next http.Handler, idle time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body := Track(req.Body)
		req.Body = body
		next.ServeHTTP(w, req)
		if body.Done() || req.ContentLength == 0 {
			return
		}
		// A zero-byte write is the documented way to detect a hijacked response writer.
		if _, err := w.Write(nil); errors.Is(err, http.ErrHijacked) {
			return
		}
		// net/http drains a small unread body after the handler returns. Set the
		// deadline here so that automatic drain cannot wait indefinitely.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(idle))
	})
}
