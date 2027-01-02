package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// A client that hangs up early is not a server timeout: record 499, not 504.
func TestClientDisconnectIsNotReportedAsGatewayTimeout(t *testing.T) {
	r := timeoutEngine(10*time.Second, func(c *gin.Context) {
		<-c.Request.Context().Done()
	})
	var status int
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/inbox", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	start := time.Now()
	r.ServeHTTP(w, req)
	status = w.Code
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, StatusClientClosedRequest, status)
}

// A handler still setting headers when the client hangs up must not race the
// middleware's own bookkeeping (a concurrent map write crashes the process).
// Production stacks secret redaction outside the timeout wrapper, and the 499
// WriteHeader path scrubs by iterating the response header map.
func TestClientDisconnectDoesNotRaceHandlerHeaders(t *testing.T) {
	handler := func(c *gin.Context) {
		h := c.Writer.Header()
		deadline := time.Now().Add(80 * time.Millisecond)
		for i := 0; time.Now().Before(deadline); i++ {
			h.Set("X-Progress", time.Now().String())
		}
	}
	for i := 0; i < 40; i++ {
		r := timeoutEngineWithRedact(10*time.Second, handler)
		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/inbox", nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer disconnect-race-token-123456")
		w := httptest.NewRecorder()
		go func() { time.Sleep(10 * time.Millisecond); cancel() }()
		r.ServeHTTP(w, req) // run with -race: must not report a data race or crash
	}
}

// A handler still setting headers when the request times out must not race
// the 504 writer, which sets Content-Type and related headers on the real map.
func TestTimeoutDoesNotRaceHandlerHeaders(t *testing.T) {
	handler := func(c *gin.Context) {
		h := c.Writer.Header()
		deadline := time.Now().Add(80 * time.Millisecond)
		for i := 0; time.Now().Before(deadline); i++ {
			h.Set("X-Progress", time.Now().String())
		}
	}
	for i := 0; i < 40; i++ {
		r := timeoutEngineWithRedact(15*time.Millisecond, handler)
		req := httptest.NewRequest(http.MethodPost, "/inbox", nil)
		req.Header.Set("Authorization", "Bearer timeout-race-token-123456")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusGatewayTimeout, w.Code)
	}
}

func TestTimeoutPreservesHandlerHeadersOnSuccess(t *testing.T) {
	r := timeoutEngineWithRedact(time.Second, func(c *gin.Context) {
		c.Header("X-Trace", "ok")
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	req := httptest.NewRequest(http.MethodPost, "/inbox", nil)
	req.Header.Set("Authorization", "Bearer success-header-token-123456")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "ok", w.Header().Get("X-Trace"))
	require.JSONEq(t, `{"ok":true}`, w.Body.String())
}

func TestTimeoutPublishesHeadersWithoutBodyWrite(t *testing.T) {
	r := timeoutEngineWithRedact(time.Second, func(c *gin.Context) {
		c.Header("X-Trace", "headers-only")
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/inbox", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusNoContent, w.Code)
	require.Equal(t, "headers-only", w.Header().Get("X-Trace"))
}
