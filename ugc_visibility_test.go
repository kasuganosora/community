package community

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/config"
	"github.com/kasuganosora/community/moderation"
	"github.com/stretchr/testify/require"
)

func TestFilterRemoteUGC(t *testing.T) {
	local := map[string]any{"id": "1", "content": "x", "account": map[string]any{"username": "a", "acct": "a"}}
	remote := map[string]any{"id": "2", "content": "y", "account": map[string]any{"username": "b", "acct": "b@remote.example"}}
	boost := map[string]any{"id": "3", "content": "", "account": map[string]any{"username": "a", "acct": "a"}, "reblog": remote}
	list, _ := json.Marshal([]any{local, remote, boost})
	out, gone := filterRemoteUGC(list)
	require.False(t, gone)
	var got []map[string]any
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got, 1)
	require.Equal(t, "1", got[0]["id"])

	single, _ := json.Marshal(remote)
	_, gone = filterRemoteUGC(single)
	require.True(t, gone, "a remote status is not found for visitors")
	acct, _ := json.Marshal(map[string]any{"id": "9", "username": "b", "acct": "b@remote.example"})
	_, gone = filterRemoteUGC(acct)
	require.True(t, gone)

	ctx, _ := json.Marshal(map[string]any{"ancestors": []any{local}, "descendants": []any{remote, local}})
	out, gone = filterRemoteUGC(ctx)
	require.False(t, gone)
	var c map[string][]any
	require.NoError(t, json.Unmarshal(out, &c))
	require.Len(t, c["descendants"], 1)

	unchanged, _ := json.Marshal([]any{local})
	out, _ = filterRemoteUGC(unchanged)
	require.Nil(t, out)
}

func TestIndexRemoteContentDoesNotChangeGuestResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevURL := config.C.AppBaseURL
	prevConfigured := config.AppBaseURLConfigured()
	config.SetAppBaseURL("https://social.example", true)
	t.Cleanup(func() { config.SetAppBaseURL(prevURL, prevConfigured) })

	remoteAccount := `{"id":"9","username":"erin","acct":"erin@remote.example","note":"remote-profile-note"}`
	localAccount := `{"id":"1","username":"alice","acct":"alice","note":"local-profile-note"}`
	timeline := `[{"id":"1","content":"local-post","account":{"username":"a","acct":"a"}},{"id":"2","content":"remote-post","account":{"username":"b","acct":"b@remote.example"}}]`

	serve := func(mode string, indexRemote bool) *gin.Engine {
		t.Helper()
		restore := moderation.SetForTesting(moderation.Snapshot{
			UGCVisibilityForVisitor: mode,
			IndexRemoteContent:      indexRemote,
		})
		t.Cleanup(restore)
		app := gin.New()
		app.GET("/api/v1/accounts/lookup", UGCVisitorGuard(), func(c *gin.Context) {
			if c.Query("acct") == "alice" {
				c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(localAccount))
				return
			}
			c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(remoteAccount))
		})
		app.GET("/api/v1/timelines/public", UGCVisitorGuard(), func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(timeline))
		})
		return app
	}
	get := func(app *gin.Engine, path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		app.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}

	var localRobotsOff, localRobotsOn string
	for _, on := range []bool{false, true} {
		app := serve(moderation.UGCLocal, on)
		lookup := get(app, "/api/v1/accounts/lookup?acct=erin@remote.example")
		require.Equal(t, http.StatusNotFound, lookup.Code, "switch=%v", on)
		require.NotContains(t, lookup.Body.String(), "remote-profile-note")
		local := get(app, "/api/v1/accounts/lookup?acct=alice")
		require.Equal(t, http.StatusOK, local.Code, "switch=%v", on)
		require.Contains(t, local.Body.String(), "local-profile-note")
		tl := get(app, "/api/v1/timelines/public")
		require.Equal(t, http.StatusOK, tl.Code, "switch=%v", on)
		require.Contains(t, tl.Body.String(), "local-post")
		require.NotContains(t, tl.Body.String(), "remote-post")

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/robots.txt", nil)
		RobotsTxt(c)
		if on {
			localRobotsOn = w.Body.String()
		} else {
			localRobotsOff = w.Body.String()
		}
	}
	require.Equal(t, localRobotsOff, localRobotsOn)
	require.NotContains(t, localRobotsOn, "Disallow: /@")
	require.Contains(t, localRobotsOn, "Sitemap: https://social.example/sitemap.xml\n")

	var noneOff, noneOn string
	for _, on := range []bool{false, true} {
		app := serve(moderation.UGCNone, on)
		lookup := get(app, "/api/v1/accounts/lookup?acct=erin@remote.example")
		require.Equal(t, http.StatusUnauthorized, lookup.Code, "switch=%v", on)
		require.NotContains(t, lookup.Body.String(), "remote-profile-note")
		local := get(app, "/api/v1/accounts/lookup?acct=alice")
		require.Equal(t, http.StatusUnauthorized, local.Code, "switch=%v", on)
		require.NotContains(t, local.Body.String(), "local-profile-note")
		tl := get(app, "/api/v1/timelines/public")
		require.Equal(t, http.StatusUnauthorized, tl.Code, "switch=%v", on)
		require.NotContains(t, tl.Body.String(), "local-post")
		require.NotContains(t, tl.Body.String(), "remote-post")
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/robots.txt", nil)
		RobotsTxt(c)
		if on {
			noneOn = w.Body.String()
		} else {
			noneOff = w.Body.String()
		}
	}
	require.Equal(t, noneOff, noneOn)
	require.Contains(t, noneOn, "Disallow: /@\n")
	require.Contains(t, noneOn, "Disallow: /notes\n")
	require.Contains(t, noneOn, "Disallow: /tags/\n")
	require.Contains(t, noneOn, "Disallow: /archive/\n")
}

func TestRobotsTxtAdvertisesSitemap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevURL := config.C.AppBaseURL
	prevConfigured := config.AppBaseURLConfigured()
	config.SetAppBaseURL("https://social.example", true)
	t.Cleanup(func() { config.SetAppBaseURL(prevURL, prevConfigured) })
	restore := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	t.Cleanup(restore)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/robots.txt", nil)
	RobotsTxt(c)
	body := w.Body.String()
	require.Contains(t, body, "Disallow: /admin\n")
	require.Contains(t, body, "Disallow: /settings\n")
	require.Contains(t, body, "Sitemap: https://social.example/sitemap.xml\n")
	require.Contains(t, body, "User-agent: archive.org_bot\n")
	require.Contains(t, body, "User-agent: ia_archiver\n")
	require.Contains(t, body, "Allow: /archive/\n")
	require.NotContains(t, body, "noindex")

	head := httptest.NewRecorder()
	hc, _ := gin.CreateTestContext(head)
	hc.Request = httptest.NewRequest(http.MethodHead, "/robots.txt", nil)
	RobotsTxt(hc)
	require.Equal(t, http.StatusOK, head.Code)
}
