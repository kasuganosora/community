package seo

import (
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/db"
)

const (
	archiveRPM   = 60
	archiveBurst = 20
)

type ipWindow struct {
	count   int
	resetAt time.Time
}

var (
	archiveLimitMu sync.Mutex
	archiveLimits  = map[string]*ipWindow{}
	archiveLimitOn = true
)

// RegisterRoutes mounts archive HTML pages and sitemap shards.
func RegisterRoutes(app gin.IRoutes) {
	both := []string{http.MethodGet, http.MethodHead}
	app.Match(both, "/archive/users", ServeArchive)
	app.Match(both, "/sitemaps/:name", ServeShard)
	app.Match(both, "/tags/:tag/archive", ServeArchive)
	app.Match(both, "/@:user/archive", ServeArchive)
}

// ServeArchive renders a pure-HTML archive page.
func ServeArchive(c *gin.Context) {
	if !allowArchiveRequest(c) {
		return
	}
	path := c.Request.URL.Path
	doc := Resolve(db.GetDB(), path)
	body := RenderArchive(db.GetDB(), path, c.Request.URL.RawQuery)
	c.Header("Vary", "User-Agent, Via")
	if doc.Code == 200 && !visitorUGCClosed() {
		c.Header("Cache-Control", "public, max-age=300")
	} else {
		c.Header("Cache-Control", "no-store")
	}
	writeMaybeHead(c, doc.Code, "text/html; charset=utf-8", []byte(body))
}

// ServeMaybeArchive handles /@user/archive from the SPA fallback.
func ServeMaybeArchive(c *gin.Context) bool {
	if !IsArchivePath(c.Request.URL.Path) {
		return false
	}
	ServeArchive(c)
	return true
}

func writeMaybeHead(c *gin.Context, code int, contentType string, body []byte) {
	c.Header("Content-Type", contentType)
	c.Status(code)
	if c.Request.Method == http.MethodHead {
		return
	}
	_, _ = c.Writer.Write(body)
}

func allowArchiveRequest(c *gin.Context) bool {
	if !archiveLimitOn {
		return true
	}
	ip := c.ClientIP()
	now := time.Now()
	archiveLimitMu.Lock()
	defer archiveLimitMu.Unlock()
	win := archiveLimits[ip]
	if win == nil || now.After(win.resetAt) {
		archiveLimits[ip] = &ipWindow{count: 1, resetAt: now.Add(time.Minute)}
		return true
	}
	if win.count >= archiveRPM+archiveBurst {
		c.Header("Retry-After", "60")
		c.Header("Cache-Control", "no-store")
		c.AbortWithStatus(http.StatusTooManyRequests)
		return false
	}
	win.count++
	return true
}
