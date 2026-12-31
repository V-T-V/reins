package httpbody

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type deadlineWriter struct {
	header      http.Header
	deadlines   []time.Time
	deadlineErr error
	writeErr    error
}

func (w *deadlineWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *deadlineWriter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return len(p), nil
}
func (*deadlineWriter) WriteHeader(int) {}
func (w *deadlineWriter) SetReadDeadline(d time.Time) error {
	w.deadlines = append(w.deadlines, d)
	return w.deadlineErr
}

type readCloser struct {
	reads  int
	err    error
	closed bool
}

func (r *readCloser) Read(p []byte) (int, error) {
	r.reads++
	if r.err != nil {
		return 0, r.err
	}
	if r.reads == 1 {
		p[0] = 'x'
		return 1, nil
	}
	return 0, io.EOF
}
func (r *readCloser) Close() error { r.closed = true; return nil }

func TestNewBodyRefreshesDeadlineBeforeEveryRead(t *testing.T) {
	w := &deadlineWriter{}
	source := &readCloser{}
	body := NewBody(w, source, time.Second)
	buf := make([]byte, 1)
	_, _ = body.Read(buf)
	_, _ = body.Read(buf)
	if len(w.deadlines) != 2 {
		t.Fatalf("deadline calls = %d, want 2", len(w.deadlines))
	}
	if w.deadlines[1].Before(w.deadlines[0]) {
		t.Fatalf("second deadline did not refresh: %v then %v", w.deadlines[0], w.deadlines[1])
	}
}

func TestNewBodyDisablesUnsupportedDeadlineAfterFirstAttempt(t *testing.T) {
	w := &deadlineWriter{deadlineErr: errors.New("unsupported")}
	source := &readCloser{}
	body := NewBody(w, source, time.Second)
	buf := make([]byte, 1)
	_, _ = body.Read(buf)
	_, _ = body.Read(buf)
	if len(w.deadlines) != 1 {
		t.Fatalf("deadline calls = %d, want one attempt", len(w.deadlines))
	}
}

func TestBodyTracksCompletionAndForwardsClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"eof", io.EOF}, {"read error", errors.New("read failed")}} {
		t.Run(tc.name, func(t *testing.T) {
			source := &readCloser{err: tc.err}
			body := Track(source)
			if body.Done() {
				t.Fatal("new body unexpectedly done")
			}
			_, _ = body.Read(make([]byte, 1))
			if !body.Done() {
				t.Fatal("body did not record read completion")
			}
			if err := body.Close(); err != nil || !source.closed {
				t.Fatalf("Close = %v, source closed = %v", err, source.closed)
			}
		})
	}
}

func TestTrackReusesOnlyDirectTrackedBody(t *testing.T) {
	first := Track(http.NoBody)
	if got := Track(first); got != first {
		t.Fatal("direct tracked body was wrapped again")
	}
	wrapped := struct{ io.ReadCloser }{ReadCloser: first}
	if got := Track(wrapped); got == first {
		t.Fatal("Track unwrapped another layer")
	}
}

func TestBoundDrainPreservesOtherBodyWrappers(t *testing.T) {
	source := &readCloser{}
	outer := io.NopCloser(io.LimitReader(source, 0))
	req := httptest.NewRequest(http.MethodPost, "/", outer)
	req.ContentLength = 1
	var gotBody io.ReadCloser
	var got []byte
	BoundDrain(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotBody = r.Body
		got, _ = io.ReadAll(r.Body)
	}), time.Second).ServeHTTP(httptest.NewRecorder(), req)
	if gotBody == outer {
		t.Fatal("BoundDrain removed the existing wrapper")
	}
	if len(got) != 0 || source.reads != 0 {
		t.Fatalf("other wrapper was bypassed: handler read %d bytes, source reads = %d", len(got), source.reads)
	}
}

func TestBoundDrainSkipsCompletedAndEmptyBodies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		length   int64
		readBody bool
		bodyErr  error
	}{
		{name: "empty", length: 0},
		{name: "handler read to EOF", length: 1, readBody: true},
		{name: "handler read error", length: 1, readBody: true, bodyErr: errors.New("read failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &deadlineWriter{}
			body := &readCloser{err: tc.bodyErr}
			req := httptest.NewRequest(http.MethodPost, "/", body)
			req.ContentLength = tc.length
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if tc.readBody {
					_, _ = io.Copy(io.Discard, r.Body)
				}
			})
			BoundDrain(next, time.Second).ServeHTTP(w, req)
			if len(w.deadlines) != 0 {
				t.Fatalf("set %d deadlines for a body that needs no drain", len(w.deadlines))
			}
		})
	}
}

func TestBoundDrainBoundsUnreadBody(t *testing.T) {
	w := &deadlineWriter{}
	req := httptest.NewRequest(http.MethodPost, "/", &readCloser{})
	req.ContentLength = 10
	BoundDrain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), 2*time.Second).ServeHTTP(w, req)
	if len(w.deadlines) != 1 {
		t.Fatalf("deadline calls = %d, want 1", len(w.deadlines))
	}
	if remaining := time.Until(w.deadlines[0]); remaining < time.Second || remaining > 2*time.Second {
		t.Fatalf("deadline remaining = %v, want about 2s", remaining)
	}
}

func TestBoundDrainLeavesHijackedBodyAlone(t *testing.T) {
	w := &deadlineWriter{writeErr: http.ErrHijacked}
	req := httptest.NewRequest(http.MethodPost, "/", &readCloser{})
	req.ContentLength = 10
	BoundDrain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), time.Second).ServeHTTP(w, req)
	if len(w.deadlines) != 0 {
		t.Fatalf("set a deadline on a hijacked connection: %v", w.deadlines)
	}
}
