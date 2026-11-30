package httputil

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// WithWriteTimeout bounds individual writes and flushes. Clearing the deadline
// after each operation permits arbitrarily long upstream thinking intervals.
// Wrapping below Gin also covers all its ResponseWriter decorators and keeps
// HTTP/2 deadlines scoped to the individual stream.
// A non-positive timeout leaves writes unbounded except for request overrides.
func WithWriteTimeout(next http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		writer := &writeTimeoutWriter{ResponseWriter: w, timeout: timeout, cancel: cancel}
		next.ServeHTTP(writer, r.WithContext(context.WithValue(ctx, writeTimeoutKey{}, writer)))
	})
}

type writeTimeoutKey struct{}

// SetWriteTimeoutOverride 为当前请求临时收紧单次写/Flush 的 deadline，
// 返回的函数用于恢复配置的超时；配置超时为 0 时仍支持临时期限。
func SetWriteTimeoutOverride(ctx context.Context, timeout time.Duration) func() {
	writer, _ := ctx.Value(writeTimeoutKey{}).(*writeTimeoutWriter)
	if writer == nil || timeout <= 0 {
		return func() {}
	}
	writer.overrideNanos.Store(int64(timeout))
	return func() { writer.overrideNanos.Store(0) }
}

type writeTimeoutWriter struct {
	http.ResponseWriter
	timeout       time.Duration
	overrideNanos atomic.Int64
	cancel        context.CancelFunc
	err           error
	deadlineSet   bool
}

func (w *writeTimeoutWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *writeTimeoutWriter) start() error {
	if w.err != nil {
		return w.err
	}
	timeout := w.timeout
	if override := time.Duration(w.overrideNanos.Load()); override > 0 && (timeout <= 0 || override < timeout) {
		timeout = override
	}
	if timeout <= 0 {
		return nil
	}
	err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(timeout))
	w.deadlineSet = err == nil
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		w.fail(err)
	}
	return w.err
}

func (w *writeTimeoutWriter) finish() {
	if !w.deadlineSet {
		return
	}
	w.deadlineSet = false
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Time{})
}

func (w *writeTimeoutWriter) fail(err error) {
	if err != nil {
		w.err = err
		w.cancel()
	}
}

func (w *writeTimeoutWriter) Write(p []byte) (int, error) {
	if err := w.start(); err != nil {
		return 0, err
	}
	defer w.finish()
	n, err := w.ResponseWriter.Write(p)
	w.fail(err)
	return n, err
}

func (w *writeTimeoutWriter) WriteString(s string) (int, error) {
	if err := w.start(); err != nil {
		return 0, err
	}
	defer w.finish()
	n, err := io.WriteString(w.ResponseWriter, s)
	w.fail(err)
	return n, err
}

func (w *writeTimeoutWriter) WriteHeader(status int) {
	if w.start() != nil {
		return
	}
	defer w.finish()
	w.ResponseWriter.WriteHeader(status)
}

func (w *writeTimeoutWriter) FlushError() error {
	if err := w.start(); err != nil {
		return err
	}
	defer w.finish()
	err := http.NewResponseController(w.ResponseWriter).Flush()
	w.fail(err)
	return err
}

func (w *writeTimeoutWriter) Flush() { _ = w.FlushError() }

func (w *writeTimeoutWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *writeTimeoutWriter) Push(target string, opts *http.PushOptions) error {
	if pusher, ok := w.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, opts)
	}
	return http.ErrNotSupported
}

func (w *writeTimeoutWriter) CloseNotify() <-chan bool {
	if notifier, ok := w.ResponseWriter.(http.CloseNotifier); ok { //nolint:staticcheck // Gin still exposes CloseNotify; preserve legacy writer compatibility.
		return notifier.CloseNotify()
	}
	return make(chan bool)
}
