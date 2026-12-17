package main

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/matrix/homeserver"
)

// Preflight values from middleware.CORSMiddleware. Ordinary Matrix responses
// only receive Allow-Origin; unmatched routes also advertise methods and
// headers so a browser can read the error body.
const (
	matrixCORSAllowMethods = "GET,POST,PUT,PATCH,DELETE,HEAD,OPTIONS"
	matrixCORSAllowHeaders = "Origin,Content-Length,Content-Type,Authorization,Accept,X-Requested-With,X-Csrf-Token,X-Request-Id"
)

// respondMatrixUnrecognized writes the standard Matrix M_UNRECOGNIZED error
// for a path under /_matrix/. Other paths are left untouched.
func respondMatrixUnrecognized(c *gin.Context, status int) bool {
	if c.Request == nil || c.Request.URL == nil || !strings.HasPrefix(c.Request.URL.Path, "/_matrix/") {
		return false
	}
	header := c.Writer.Header()
	if header.Get("Access-Control-Allow-Origin") == "" {
		header.Set("Access-Control-Allow-Origin", "*")
	}
	if header.Get("Access-Control-Allow-Methods") == "" {
		header.Set("Access-Control-Allow-Methods", matrixCORSAllowMethods)
	}
	if header.Get("Access-Control-Allow-Headers") == "" {
		header.Set("Access-Control-Allow-Headers", matrixCORSAllowHeaders)
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(status, homeserver.ErrUnrecognized)

	return true
}

// matrixOnlyNoRoute is the NoRoute handler used when the frontend shell is
// not mounted. Non-Matrix paths still fall through to Gin's default 404.
func matrixOnlyNoRoute(c *gin.Context) {
	respondMatrixUnrecognized(c, http.StatusNotFound)
}

// communityNoMethod answers a registered path called with the wrong verb.
func communityNoMethod(c *gin.Context) {
	if respondMatrixUnrecognized(c, http.StatusMethodNotAllowed) {
		return
	}
	c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method not allowed"})
}
