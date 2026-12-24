package community

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/controllers"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"github.com/kasuganosora/community/systemsettings"
)

// ugcOpenPaths stay available to logged-out visitors in every mode: they
// carry no user-generated posts or profiles.
var ugcOpenPaths = map[string]bool{
	"/api/v1/custom_emojis":     true,
	"/api/v1/instance/peers":    true,
	"/api/v1/instance/activity": true,
	"/api/v1/announcements":     true,
	"/api/v1/trends/tags":       true,
	"/api/v1/tags/:id":          true,
}

// ugcRemoteStreams are streams that would carry remote posts.
var ugcRemoteStreams = map[string]bool{
	"/streaming/public":         true,
	"/streaming/public/remote":  true,
	"/streaming/hashtag":        true,
	"/streaming/hashtag/remote": true,
}

const ugcRestrictedMessage = "This content is restricted by the server for visitors. Please sign in."

// UGCVisitorGuard enforces Misskey's ugcVisibilityForVisitor on the public
// (optionally authenticated) API for logged-out requests:
//
//   - "none": user-generated content endpoints answer 401
//     (Misskey contentRestrictedByServer);
//   - "local": public timelines are forced to local posts, remote streams
//     are refused, and JSON responses are filtered so remote statuses and
//     accounts are dropped (a single remote status or account is a 404).
//     A direct status permalink and its thread are exempt: the HTML page
//     already serves that post, and hiding it here made the API say the
//     row was missing and stripped stored ancestors from /context;
//   - "all": no change.
//
// Signed-in users are never affected.
func UGCVisitorGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		if controllers.GetAccount(c) != nil || ugcOpenPaths[c.FullPath()] {
			c.Next()
			return
		}
		path := c.FullPath()
		if signinRequiredTarget(c, path) {
			c.Header("Cache-Control", "private, no-store")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": signinRequiredMessage, "code": "SIGNIN_REQUIRED"})
			return
		}
		mode := moderation.Current().UGCVisibilityForVisitor
		if mode == moderation.UGCNone {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": ugcRestrictedMessage, "code": "CONTENT_RESTRICTED_BY_SERVER"})
			return
		}
		trimmed := strings.TrimPrefix(strings.TrimPrefix(path, "/api/v1"), "/api/v2")
		if strings.HasPrefix(trimmed, "/streaming") {
			if mode == moderation.UGCLocal && ugcRemoteStreams[trimmed] {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": ugcRestrictedMessage, "code": "CONTENT_RESTRICTED_BY_SERVER"})
				return
			}
			c.Next() // stream events are filtered per event
			return
		}
		if mode == moderation.UGCLocal && trimmed == "/polls/:id" && remotePollTarget(c) {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": controllers.RecordNotFoundMessage})
			return
		}
		if mode == moderation.UGCLocal && (trimmed == "/timelines/public" || trimmed == "/timelines/tag/:tag" || trimmed == "/directory" || trimmed == "/explore/groups") {
			q := c.Request.URL.Query()
			q.Set("local", "true")
			q.Del("remote")
			c.Request.URL.RawQuery = q.Encode()
		}
		// Permalinks stay readable. Timelines, search and profiles still drop
		// remote posts for logged-out visitors.
		remoteHidden := mode == moderation.UGCLocal && !visitorStatusPermalink(path)
		w := &bufferedWriter{ResponseWriter: c.Writer, remoteHidden: remoteHidden}
		c.Writer = w
		// Handlers stop with controllers.AbortPanic after writing an error
		// (404 for a missing status, 400 for a bad id). The buffered response
		// must still be flushed then, or the visitor got an empty 200.
		defer func() {
			r := recover()
			c.Writer = w.ResponseWriter
			if r == nil || controllers.IsAbortSentinel(r) {
				w.flush(c)
			}
			if r != nil {
				panic(r)
			}
		}()
		c.Next()
	}
}

// visitorStatusPermalink is a status the visitor opened by id: the post
// itself, its thread, card and reactions. "local" mode does not pretend
// those are missing.
func visitorStatusPermalink(path string) bool {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(path, "/api/v1"), "/api/v2")
	switch trimmed {
	case "/statuses/:id", "/statuses/:id/context", "/statuses/:id/card", "/statuses/:id/reactions":
		return true
	default:
		return false
	}
}

const signinRequiredMessage = "This account's posts are only visible to signed-in users. Please sign in."

// signinRequiredTarget reports whether a logged-out request addresses a
// status (or an account's status list) whose author requires sign-in to view.
func signinRequiredTarget(c *gin.Context, path string) bool {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(path, "/api/v1"), "/api/v2")
	switch {
	case trimmed == "/accounts/:id/statuses":
		id, err := strconv.ParseUint(c.Param("id"), 10, 64)
		if err != nil {
			return false
		}
		var hidden []bool
		db.GetDB().Model(&models.Account{}).Where("id = ?", id).Limit(1).Pluck("require_signin_to_view", &hidden)
		return len(hidden) == 1 && hidden[0]
	case strings.HasPrefix(trimmed, "/statuses/:id"):
		id, err := strconv.ParseUint(c.Param("id"), 10, 64)
		if err != nil {
			return false
		}
		return models.StatusRequiresSignin(db.GetDB(), id)
	case trimmed == "/polls/:id":
		id, err := strconv.ParseUint(c.Param("id"), 10, 64)
		if err != nil {
			return false
		}
		statusID := models.PollStatusID(db.GetDB(), id)
		return statusID != 0 && models.StatusRequiresSignin(db.GetDB(), statusID)
	}
	return false
}

// remotePollTarget reports whether a /polls/:id request addresses a poll of
// a remote status (hidden from visitors in "local" mode; the poll JSON has
// no account the response filter could recognise).
func remotePollTarget(c *gin.Context) bool {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return false
	}
	statusID := models.PollStatusID(db.GetDB(), id)
	return statusID != 0 && models.StatusIsRemote(db.GetDB(), statusID)
}

type bufferedWriter struct {
	gin.ResponseWriter
	buf          bytes.Buffer
	status       int
	remoteHidden bool // ugcVisibilityForVisitor=local: drop remote content
}

func (w *bufferedWriter) WriteHeader(code int) { w.status = code }
func (w *bufferedWriter) WriteHeaderNow()      {}
func (w *bufferedWriter) Write(b []byte) (int, error) {
	return w.buf.Write(b)
}
func (w *bufferedWriter) WriteString(s string) (int, error) { return w.buf.WriteString(s) }
func (w *bufferedWriter) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
func (w *bufferedWriter) Written() bool { return w.buf.Len() > 0 || w.status != 0 }
func (w *bufferedWriter) Size() int     { return w.buf.Len() }

func (w *bufferedWriter) flush(c *gin.Context) {
	if !w.Written() && len(c.Errors) > 0 {
		w.Header().Del("Content-Length")
		w.ResponseWriter.WriteHeader(http.StatusInternalServerError)
		_, _ = w.ResponseWriter.Write([]byte(`{"error":"internal server error"}`))
		return
	}
	status := w.Status()
	body := w.buf.Bytes()
	if status == http.StatusOK && strings.Contains(w.Header().Get("Content-Type"), "json") {
		if filtered, gone := filterVisitorUGC(body, w.remoteHidden); gone {
			w.Header().Del("Content-Length")
			w.ResponseWriter.WriteHeader(http.StatusNotFound)
			_, _ = w.ResponseWriter.Write([]byte(`{"error":"Record not found"}`))
			return
		} else if filtered != nil {
			body = filtered
		}
	}
	w.Header().Del("Content-Length")
	w.ResponseWriter.WriteHeader(status)
	_, _ = w.ResponseWriter.Write(body)
}

// filterRemoteUGC drops remote statuses and accounts from a Mastodon API
// JSON body. It returns gone=true when the body itself is a remote status
// or account, and nil when nothing changed.
func filterRemoteUGC(body []byte) (out []byte, gone bool) { return filterVisitorUGC(body, true) }

// filterVisitorUGC drops content a logged-out visitor may not see: statuses
// by (or boosting, or quoting) accounts that require sign-in, and with
// remote=true remote statuses and accounts too.
func filterVisitorUGC(body []byte, remote bool) (out []byte, gone bool) {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return nil, false
	}
	changed := false
	switch t := v.(type) {
	case []any:
		v, changed = filterList(t, remote)
	case map[string]any:
		if hiddenUGC(t, remote) {
			return nil, true
		}
		for _, key := range []string{"ancestors", "descendants", "accounts", "statuses"} {
			if list, ok := t[key].([]any); ok {
				next, ch := filterList(list, remote)
				if ch {
					t[key], changed = next, true
				}
			}
		}
	}
	if !changed {
		return nil, false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return b, false
}

func filterList(list []any, remote bool) ([]any, bool) {
	out := make([]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok && hiddenUGC(m, remote) {
			continue
		}
		out = append(out, item)
	}
	return out, len(out) != len(list)
}

func hiddenUGC(m map[string]any, remote bool) bool {
	return (remote && isRemoteUGC(m)) || signinOnlyStatus(m, 0)
}

// signinOnlyStatus recognises a serialized status whose author, boosted
// author, quoted author or embedded reply author has require_signin_to_view set.
func signinOnlyStatus(m map[string]any, depth int) bool {
	if depth > 4 {
		return false
	}
	if _, isStatus := m["content"]; !isStatus {
		return false
	}
	if account, ok := m["account"].(map[string]any); ok {
		if hidden, _ := account["require_signin_to_view"].(bool); hidden {
			return true
		}
	}
	for _, key := range []string{"reblog", "quote", "reply"} {
		if inner, ok := m[key].(map[string]any); ok && signinOnlyStatus(inner, depth+1) {
			return true
		}
	}
	return false
}

// isRemoteUGC recognises a serialized remote account (acct contains "@")
// or a status by / boosting / quoting / embedding a reply from a remote account.
func isRemoteUGC(m map[string]any) bool {
	return isRemoteUGCDepth(m, 0)
}

func isRemoteUGCDepth(m map[string]any, depth int) bool {
	if depth > 4 {
		return false
	}
	if acct, ok := m["acct"].(string); ok {
		_, hasUsername := m["username"]
		return hasUsername && strings.Contains(acct, "@")
	}
	if account, ok := m["account"].(map[string]any); ok {
		if _, isStatus := m["content"]; isStatus {
			if isRemoteUGCDepth(account, depth+1) {
				return true
			}
			for _, key := range []string{"reblog", "quote", "reply"} {
				if inner, ok := m[key].(map[string]any); ok && isRemoteUGCDepth(inner, depth+1) {
					return true
				}
			}
		}
	}
	return false
}

// RobotsTxt serves /robots.txt. Like Misskey, when visitors may not see
// user content ("none"), crawlers are asked to skip profiles and posts.
func RobotsTxt(c *gin.Context) {
	none := moderation.Current().UGCVisibilityForVisitor == moderation.UGCNone
	var b strings.Builder
	b.WriteString("User-agent: *\nDisallow: /admin\nDisallow: /settings\n")
	if none {
		b.WriteString("Disallow: /@\nDisallow: /notes\nDisallow: /tags/\nDisallow: /archive/\n")
	}
	for _, agent := range []string{"archive.org_bot", "ia_archiver"} {
		b.WriteString("\nUser-agent: " + agent + "\n")
		b.WriteString("Disallow: /admin\nDisallow: /settings\n")
		if none {
			b.WriteString("Disallow: /@\nDisallow: /notes\nDisallow: /tags/\nDisallow: /archive/\n")
		} else {
			b.WriteString("Allow: /\nAllow: /@\nAllow: /tags/\nAllow: /archive/\nAllow: /sitemaps/\nAllow: /media/\nAllow: /emoji-assets/\nAllow: /card-images/\nAllow: /api/v1/avatars/default/\n")
		}
	}
	b.WriteString("\nSitemap: " + strings.TrimRight(systemsettings.GetBaseURL(), "/") + "/sitemap.xml\n")
	c.Header("Cache-Control", "public, max-age=300")
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(b.String()))
}

// VisitorContentPolicy serves GET /api/v1/instance/visitor_policy so the
// web client can explain restricted content to logged-out visitors.
func VisitorContentPolicy(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"ugc_visibility_for_visitor": moderation.Current().UGCVisibilityForVisitor})
}
