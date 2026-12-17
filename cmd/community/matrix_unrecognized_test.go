package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/middleware"
)

func newUnmatchedMatrixEngine(t *testing.T, origins []string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := gin.New()
	app.HandleMethodNotAllowed = true
	app.Use(middleware.CORSMiddleware(origins))
	app.GET("/_matrix/client/v3/login", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"flows": []any{}})
	})
	app.GET("/api/v1/instance", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	app.NoMethod(communityNoMethod)
	app.NoRoute(spaFallback(dir, []byte("<!doctype html>")))

	return app
}

func matrixRequest(method, path, origin string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.Host = "api.server.local"
	if origin != "" {
		req.Header.Set("Origin", origin)
	}

	return req
}

func assertMatrixUnrecognized(t *testing.T, w *httptest.ResponseRecorder, status int, origin string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d; body %s", w.Code, status, w.Body.String())
	}
	ct := w.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, w.Body.String())
	}
	if body["errcode"] != "M_UNRECOGNIZED" {
		t.Fatalf("errcode = %#v, body %s", body["errcode"], w.Body.String())
	}
	if body["error"] != "Unrecognized request" {
		t.Fatalf("error = %#v, body %s", body["error"], w.Body.String())
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != origin {
		t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, origin)
	}
	if got := w.Header().Get("Access-Control-Allow-Methods"); got != "GET,POST,PUT,PATCH,DELETE,HEAD,OPTIONS" {
		t.Fatalf("Access-Control-Allow-Methods = %q", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Headers"); got != "Origin,Content-Length,Content-Type,Authorization,Accept,X-Requested-With,X-Csrf-Token,X-Request-Id" {
		t.Fatalf("Access-Control-Allow-Headers = %q", got)
	}
}

func TestUnmatchedMatrixRoutesReturnUnrecognized(t *testing.T) {
	app := newUnmatchedMatrixEngine(t, nil)
	const origin = "https://client.example"

	cases := []struct {
		name   string
		method string
		path   string
		status int
	}{
		{"msc2965 auth metadata", http.MethodGet, "/_matrix/client/unstable/org.matrix.msc2965/auth_metadata", http.StatusNotFound},
		{"v1 auth metadata", http.MethodGet, "/_matrix/client/v1/auth_metadata", http.StatusNotFound},
		{"arbitrary unknown matrix path", http.MethodGet, "/_matrix/client/v3/does-not-exist", http.StatusNotFound},
		{"wrong method on matrix path", http.MethodPost, "/_matrix/client/v3/login", http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			app.ServeHTTP(w, matrixRequest(tc.method, tc.path, origin))
			assertMatrixUnrecognized(t, w, tc.status, "*")
		})
	}

	t.Run("matrix 404 without origin still advertises CORS", func(t *testing.T) {
		w := httptest.NewRecorder()
		app.ServeHTTP(w, matrixRequest(http.MethodGet, "/_matrix/client/v1/auth_metadata", ""))
		assertMatrixUnrecognized(t, w, http.StatusNotFound, "*")
	})
}

func TestUnmatchedMatrixRoutesKeepAllowlistedOrigin(t *testing.T) {
	const origin = "https://app.example.com"
	app := newUnmatchedMatrixEngine(t, []string{origin})

	w := httptest.NewRecorder()
	app.ServeHTTP(w, matrixRequest(http.MethodGet, "/_matrix/client/unstable/org.matrix.msc2965/auth_metadata", origin))
	assertMatrixUnrecognized(t, w, http.StatusNotFound, origin)

	w = httptest.NewRecorder()
	app.ServeHTTP(w, matrixRequest(http.MethodDelete, "/_matrix/client/v3/login", origin))
	assertMatrixUnrecognized(t, w, http.StatusMethodNotAllowed, origin)
}

func TestMatrixOnlyNoRouteWithoutFrontend(t *testing.T) {
	gin.SetMode(gin.TestMode)
	app := gin.New()
	app.Use(middleware.CORSMiddleware(nil))
	app.NoRoute(matrixOnlyNoRoute)

	w := httptest.NewRecorder()
	app.ServeHTTP(w, matrixRequest(http.MethodGet, "/_matrix/client/v1/auth_metadata", ""))
	assertMatrixUnrecognized(t, w, http.StatusNotFound, "*")

	w = httptest.NewRecorder()
	app.ServeHTTP(w, matrixRequest(http.MethodGet, "/api/v1/missing", ""))
	if w.Code != http.StatusNotFound || w.Body.String() != "404 page not found" {
		t.Fatalf("non-matrix fallback = %d %q", w.Code, w.Body.String())
	}
}

func TestUnmatchedNonMatrixRoutesStayUnchanged(t *testing.T) {
	app := newUnmatchedMatrixEngine(t, nil)

	w := httptest.NewRecorder()
	app.ServeHTTP(w, matrixRequest(http.MethodGet, "/api/v1/missing", "https://client.example"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if w.Body.String() != `{"error":"Not found"}` {
		t.Fatalf("body = %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "errcode") {
		t.Fatalf("non-matrix 404 gained an errcode: %s", w.Body.String())
	}

	w = httptest.NewRecorder()
	app.ServeHTTP(w, matrixRequest(http.MethodGet, "/_matrix", "https://client.example"))
	if w.Code != http.StatusNotFound || w.Body.String() != `{"error":"Not found"}` {
		t.Fatalf("exact /_matrix = %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	app.ServeHTTP(w, matrixRequest(http.MethodPost, "/api/v1/instance", "https://client.example"))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
	if w.Body.String() != `{"error":"method not allowed"}` {
		t.Fatalf("body = %s", w.Body.String())
	}
}
