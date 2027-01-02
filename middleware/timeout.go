package middleware

import (
	"context"
	"errors"
	"fmt"
	"github.com/kasuganosora/community/secretredact"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/log"
)

// MatrixSyncHandlerTimeout leaves query and serialization time around a bounded
// 30-second Matrix /sync long poll. It does not depend on client input.
const MatrixSyncHandlerTimeout = 60 * time.Second

const DataTransferHandlerTimeout = 5 * time.Minute

const GroupMediaHandlerTimeout = 5 * time.Minute
const GroupSyncHandlerTimeout = 60 * time.Second

// Classify only the actual web-group transfer endpoints. A substring match
// would let unrelated JSON requests opt into longer deadlines or larger bodies.
func webGroupTransferKind(request *http.Request) string {
	const prefix = "/api/v1/chat/groups/"
	if !strings.HasPrefix(request.URL.Path, prefix) {
		return ""
	}
	parts := strings.Split(strings.TrimPrefix(request.URL.Path, prefix), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > 1024 || strings.ContainsAny(part, "\\\r\n\x00") {
			return ""
		}
	}
	if request.Method == http.MethodPost && len(parts) == 2 && parts[1] == "uploads" {
		return "upload"
	}
	if request.Method != http.MethodGet {
		return ""
	}
	if len(parts) == 1 && parts[0] == "directory-avatar" || len(parts) == 2 && parts[1] == "avatar" ||
		len(parts) == 4 && parts[1] == "members" && parts[3] == "avatar" ||
		len(parts) == 5 && parts[1] == "messages" && parts[3] == "media" {
		return "download"
	}
	return ""
}

func isWebGroupSync(request *http.Request) bool {
	return request.URL.Path == "/api/v1/chat/group-sync" && (request.Method == http.MethodPost || request.Method == http.MethodGet)
}

func isDataTransferRequest(request *http.Request) bool {
	return (request.Method == http.MethodPost && (request.URL.Path == "/api/v1/data/imports" || request.URL.Path == "/api/v1/admin/data/imports")) ||
		(request.Method == http.MethodGet && request.URL.Path == "/api/v1/data/export")
}

func requestHandlerTimeout(request *http.Request, fallback time.Duration) time.Duration {
	if isDataTransferRequest(request) {
		return DataTransferHandlerTimeout
	}
	if webGroupTransferKind(request) != "" {
		return GroupMediaHandlerTimeout
	}
	if isWebGroupSync(request) {
		return GroupSyncHandlerTimeout
	}
	if request.Method == http.MethodGet {
		switch request.URL.Path {
		case "/_matrix/client/v3/sync", "/_matrix/client/r0/sync":
			return MatrixSyncHandlerTimeout
		}
	}
	// Simplified sliding sync long-polls with POST, same budget as /sync.
	if request.Method == http.MethodPost && request.URL.Path == "/_matrix/client/unstable/org.matrix.simplified_msc3575/sync" {
		return MatrixSyncHandlerTimeout
	}
	return fallback
}

// timeoutGrace is how long, after the timeout response has been sent, the
// middleware waits for the handler goroutine to notice the cancelled context
// and return. gin recycles a Context once the request ends, so a goroutine
// that is still running on it would corrupt the next request.
//
// Both are variables so tests can shorten them.
var (
	timeoutGrace = 10 * time.Second
	// Escalate the warning after this additional interval, but never abandon
	// a handler still using c: gin would recycle it into another request.
	// Downstream operations must honor cancellation to bound their work.
	timeoutWarningInterval = 3 * time.Minute
)

type handlerPanic struct {
	value any
	stack []byte
}

// TimeoutMiddleware 请求超时中间件
//
// The handler chain runs in a goroutine so a timeout response can be sent
// while it is still busy. On timeout the 504 is written straight to the real
// connection; from then on the handler's own writes are discarded (the
// handler keeps seeing the wrapper as c.Writer, never the real writer, so
// nothing it writes later can reach the finished response). The middleware
// then waits for the goroutine before returning, so the gin Context is never
// used after it has been recycled. A panic in the handler is re-raised on the
// request goroutine, with the original stack logged, for gin.Recovery.
func TimeoutMiddleware(timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Streaming handlers own cancellation, heartbeats and per-write
		// deadlines. A normal request timeout would disconnect every feed
		// after 30 seconds and corrupt an upgraded WebSocket connection.
		if c.Request.Method == http.MethodGet && (strings.HasPrefix(c.Request.URL.Path, "/api/v1/streaming") || strings.HasPrefix(c.Request.URL.Path, "/api/v2/streaming")) {
			c.Next()
			return
		}
		budget := requestHandlerTimeout(c.Request, timeout)
		if isDataTransferRequest(c.Request) || webGroupTransferKind(c.Request) != "" || isWebGroupSync(c.Request) {
			// Socket deadlines otherwise remain the normal 10s read / 65s
			// write budgets, which would truncate legitimate large backups.
			// Gin exposes Unwrap to the controller; net/http resets deadlines
			// for the next request on this connection.
			controller := http.NewResponseController(c.Writer)
			deadline := time.Now().Add(budget + 5*time.Second)
			if parent, ok := c.Request.Context().Deadline(); ok && parent.Before(deadline) {
				deadline = parent
			}
			_ = controller.SetReadDeadline(deadline)
			_ = controller.SetWriteDeadline(deadline)
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), budget)
		defer cancel()

		original := c.Writer
		wrapper := &timeoutResponseWriter{ResponseWriter: original, header: cloneHeader(original.Header())}
		c.Writer = wrapper
		c.Request = c.Request.WithContext(ctx)

		finished := make(chan struct{})
		panicChan := make(chan handlerPanic, 1)
		// Captured now: after a timeout the gin context may be recycled.
		secrets := secretredact.Collect(c.Request)

		go func() {
			defer func() {
				if p := recover(); p != nil {
					panicChan <- handlerPanic{value: p, stack: debug.Stack()}
				}
			}()

			c.Next()

			close(finished)
		}()

		select {
		case <-finished:
			wrapper.publishHeaders()
			c.Writer = original
		case p := <-panicChan:
			wrapper.publishHeaders()
			c.Writer = original
			log.Error("panic in handler: %s", secretredact.Apply(fmt.Sprintf("%v\n%s", p.value, p.stack), secrets))
			panic(p.value)
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				// The client went away (e.g. a federation sender's own short
				// timeout); this is not our timeout. Record nginx's 499 rather
				// than a misleading 504.
				wrapper.expireWith(StatusClientClosedRequest, nil)
			} else {
				wrapper.expire()
			}

			grace := time.NewTimer(timeoutGrace)
			defer grace.Stop()
			select {
			case <-finished:
			case p := <-panicChan:
				log.Error("panic in handler after timeout: %s", secretredact.Apply(fmt.Sprintf("%v\n%s", p.value, p.stack), secrets))
			case <-grace.C:
				log.Warn("handler still running %s after its timeout, holding the request until it returns: %s %s", timeoutGrace, c.Request.Method, c.Request.URL.Path)
				hard := time.NewTimer(timeoutWarningInterval)
				defer hard.Stop()
				select {
				case <-finished:
				case p := <-panicChan:
					log.Error("panic in handler after timeout: %s", secretredact.Apply(fmt.Sprintf("%v\n%s", p.value, p.stack), secrets))
				case <-hard.C:
					log.Error("handler still running %s after its timeout, waiting for cancellation to finish: %s %s", timeoutGrace+timeoutWarningInterval, c.Request.Method, c.Request.URL.Path)
					select {
					case <-finished:
					case p := <-panicChan:
						log.Error("panic in handler after timeout: %s", secretredact.Apply(fmt.Sprintf("%v\n%s", p.value, p.stack), secrets))
					}
				}
			}
			c.Abort()
			c.Writer = original
		}
	}
}

// timeoutResponseWriter is the c.Writer of the handler chain. Writes go
// straight through until the timeout; expire then sends the 504 itself (if the
// handler had not started answering) and turns every later write into a no-op.
//
// The handler always sees a private header map. The timeout / client-disconnect
// path writes the real response without reading that map, so a handler that
// still holds Header() cannot race a concurrent map iteration in secret
// redaction or a concurrent header write from the 504 path.
type timeoutResponseWriter struct {
	gin.ResponseWriter

	mu       sync.Mutex
	timedOut bool
	written  bool
	header   http.Header
	scratch  http.Header
}

// expire marks the request as timed out and answers 504 unless the handler
// already began its own response.
func (w *timeoutResponseWriter) expire() {
	w.expireWith(http.StatusGatewayTimeout, []byte(`{"error":"request timeout","message":"The request took too long to process"}`))
}

// StatusClientClosedRequest is nginx's non-standard 499 for requests the
// client abandoned before a response was ready.
const StatusClientClosedRequest = 499

func (w *timeoutResponseWriter) expireWith(status int, body []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timedOut = true
	if w.written {
		return
	}
	if body == nil {
		// The client is gone, so nobody reads this answer. Only record the
		// status and leave headers alone: the handler may still be mutating
		// the private map it fetched before the cancel. Secret redaction
		// iterates the real response headers on WriteHeader, so those real
		// headers must stay untouched by the handler.
		w.ResponseWriter.WriteHeader(status)

		return
	}
	h := w.ResponseWriter.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Del("Content-Encoding")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.ResponseWriter.WriteHeader(status)
	_, _ = w.ResponseWriter.Write(body)
	w.ResponseWriter.WriteHeaderNow()
	w.ResponseWriter.Flush()
}

func cloneHeader(src http.Header) http.Header {
	dst := make(http.Header, len(src))
	for key, values := range src {
		copied := make([]string, len(values))
		copy(copied, values)
		dst[key] = copied
	}
	return dst
}

func (w *timeoutResponseWriter) handlerHeaderLocked() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *timeoutResponseWriter) publishHeadersLocked() {
	if w.header == nil {
		return
	}
	dst := w.ResponseWriter.Header()
	for key := range dst {
		if _, ok := w.header[key]; !ok {
			delete(dst, key)
		}
	}
	for key, values := range w.header {
		copied := make([]string, len(values))
		copy(copied, values)
		dst[key] = copied
	}
}

// publishHeaders copies handler headers onto the real writer after the
// handler goroutine has returned, so a response that only set headers is
// not lost when gin writes the status line on the restored writer.
func (w *timeoutResponseWriter) publishHeaders() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timedOut {
		return
	}
	w.publishHeadersLocked()
}

// Header hands the handler a private map so timeout handling can write the
// real response headers without racing in-flight handler mutations. After
// timeout the handler gets a throw-away scratch map.
func (w *timeoutResponseWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timedOut {
		if w.scratch == nil {
			w.scratch = http.Header{}
		}

		return w.scratch
	}

	return w.handlerHeaderLocked()
}

func (w *timeoutResponseWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timedOut {
		return len(data), nil
	}
	w.publishHeadersLocked()
	w.written = true

	return w.ResponseWriter.Write(data)
}

func (w *timeoutResponseWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *timeoutResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timedOut {
		return
	}
	w.publishHeadersLocked()
	w.written = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *timeoutResponseWriter) WriteHeaderNow() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timedOut {
		return
	}
	w.publishHeadersLocked()
	w.written = true
	w.ResponseWriter.WriteHeaderNow()
}

func (w *timeoutResponseWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timedOut {
		return
	}
	w.publishHeadersLocked()
	w.written = true
	w.ResponseWriter.Flush()
}

// TimeoutConfig 超时配置.
type TimeoutConfig struct {
	ReadTimeout    time.Duration // 读取请求超时
	WriteTimeout   time.Duration // 写入响应超时
	IdleTimeout    time.Duration // 连接空闲超时
	HandlerTimeout time.Duration // 处理程序超时
}

// DefaultTimeoutConfig 默认超时配置.
func DefaultTimeoutConfig() TimeoutConfig {
	return TimeoutConfig{
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   30 * time.Second,
		IdleTimeout:    120 * time.Second,
		HandlerTimeout: 30 * time.Second,
	}
}

// contextKey is a custom type for context keys to avoid collisions.
type contextKey string

const dbTimeoutKey contextKey = "db_timeout"

// DatabaseTimeoutMiddleware 数据库查询超时中间件.
func DatabaseTimeoutMiddleware(timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 将超时设置存入 context，供数据库操作使用
		ctx := context.WithValue(c.Request.Context(), dbTimeoutKey, timeout)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
