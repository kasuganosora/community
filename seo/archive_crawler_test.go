package seo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"github.com/stretchr/testify/require"
)

func TestArchiveOrgDetection(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/@alice", nil)
	require.False(t, IsArchiveOrgRequest(req))

	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; archive.org_bot/1.0)")
	require.True(t, IsArchiveOrgRequest(req))

	req = httptest.NewRequest(http.MethodGet, "/@alice", nil)
	req.Header.Set("User-Agent", "ia_archiver")
	require.True(t, IsArchiveOrgRequest(req))

	req = httptest.NewRequest(http.MethodGet, "/@alice", nil)
	req.Header.Set("Via", "1.1 web.archive.org (archive.org_bot)")
	require.True(t, IsArchiveOrgRequest(req))
}

func TestClassifyArchiveRoutes(t *testing.T) {
	kind, arg := classify("/archive/users")
	require.Equal(t, routeUserDirectory, kind)

	kind, arg = classify("/@alice/archive")
	require.Equal(t, routeProfileArchive, kind)
	require.Equal(t, "alice", arg.acct)

	kind, arg = classify("/tags/poetry/archive")
	require.Equal(t, routeTagArchive, kind)
	require.Equal(t, "poetry", arg.name)
}

func TestSSRAndSnapshotPrivacy(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()

	alice := makeAccount(t, conn, 1, "alice", func(a *models.Account) {
		a.DisplayName = "Alice"
		a.Note = "Writes poems"
		a.Avatar = "https://social.example/media/2/avatar.png"
		a.Header = "https://social.example/media/3/banner.jpg"
	})
	require.NoError(t, conn.Create(&models.AccountExtra{AccountId: alice.Id, StatusesCount: 2, FollowersCount: 4, FollowingCount: 1, Fields: []models.AccountField{{Name: "Site", Val: "https://remote.example/alice"}}}).Error)
	makeStatus(t, conn, 10, alice.Id, models.StatusVisibilityPublic, "a public poem about the sea")
	makeStatus(t, conn, 11, alice.Id, models.StatusVisibilityUnlisted, "an unlisted note")
	makeStatus(t, conn, 12, alice.Id, models.StatusVisibilityPrivate, "secret-private-body")
	makeStatus(t, conn, 13, alice.Id, models.StatusVisibilityDirect, "secret-direct-body")
	makeAccount(t, conn, 2, "bob", func(a *models.Account) { a.NoIndex = true })
	makeStatus(t, conn, 20, 2, models.StatusVisibilityPublic, "opted-out-body")
	makeAccount(t, conn, 3, "ada", func(a *models.Account) { a.RequireSigninToView = true })
	makeStatus(t, conn, 30, 3, models.StatusVisibilityPublic, "signin-only-body")
	banned := makeAccount(t, conn, 4, "banned", func(a *models.Account) { a.IsBan = true })
	makeStatus(t, conn, 40, banned.Id, models.StatusVisibilityPublic, "banned-body")

	profile := RenderSPABody(conn, "/@alice", "")
	require.Contains(t, profile, "Writes poems")
	require.Contains(t, profile, `href="/@alice/status/10"`)
	require.Contains(t, profile, `href="/@alice/status/11"`)
	require.Contains(t, profile, `href="/@alice/archive"`)
	require.NotContains(t, profile, "secret-private-body")
	require.NotContains(t, profile, "secret-direct-body")

	post := RenderSPABody(conn, "/@alice/status/10", "")
	require.Contains(t, post, "a public poem about the sea")
	require.Contains(t, post, `<time datetime=`)
	require.NotContains(t, RenderSPABody(conn, "/@alice/status/12", ""), "secret-private-body")
	require.NotContains(t, RenderSPABody(conn, "/@bob", ""), "opted-out-body")
	require.NotContains(t, RenderSPABody(conn, "/@ada/status/30", ""), "signin-only-body")

	snap := RenderSnapshot(conn, "/@alice", "")
	require.Contains(t, snap, "<!doctype html>")
	require.NotContains(t, snap, "<script")
	require.NotContains(t, snap, "modulepreload")
	require.Contains(t, snap, `src="/media/2/avatar.png"`)
	require.Contains(t, snap, `src="/media/3/banner.jpg"`)
	require.Contains(t, snap, "Writes poems")
	require.Contains(t, snap, "Site")
	require.Contains(t, snap, "remote.example/alice")
	require.Contains(t, snap, `href="/@alice/archive"`)
	require.Contains(t, snap, `href="/archive/users"`)

	postSnap := RenderSnapshot(conn, "/@alice/status/11", "")
	require.Contains(t, postSnap, "an unlisted note")
	require.NotContains(t, postSnap, "<script")
	require.NotContains(t, RenderSnapshot(conn, "/@alice/status/12", ""), "secret-private-body")
	require.NotContains(t, RenderSnapshot(conn, "/@bob/status/20", ""), "opted-out-body")

	closed := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCNone})
	defer closed()
	require.NotContains(t, RenderSPABody(conn, "/@alice/status/10", ""), "a public poem about the sea")
	require.NotContains(t, RenderSnapshot(conn, "/@alice", ""), "Writes poems")
}

func TestEmojiInjectionAfterSanitizeAndXSS(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	require.NoError(t, conn.AutoMigrate(&models.Emoji{}))
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()

	alice := makeAccount(t, conn, 1, "alice", nil)
	makeStatus(t, conn, 10, alice.Id, models.StatusVisibilityPublic, `hello :blob: <script>alert(1)</script>`)
	require.NoError(t, conn.Create(&models.Emoji{Id: 1, Shortcode: "blob", Url: "https://social.example/emoji-assets/blob.png", StaticUrl: "https://social.example/emoji-assets/blob-static.png"}).Error)
	require.NoError(t, conn.Exec("INSERT INTO status_emojis (status_id, emoji_id) VALUES (?, ?)", 10, 1).Error)

	html := RenderSnapshot(conn, "/@alice/status/10", "")
	require.Contains(t, html, `src="/emoji-assets/blob.png"`)
	require.Contains(t, html, `alt=":blob:"`)
	require.NotContains(t, html, "<script>alert(1)</script>")
	require.Contains(t, html, "&lt;script&gt;")
}

func TestArchivePaginationWalk(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()
	archivePageSize = 2
	t.Cleanup(func() { archivePageSize = defaultArchivePageSize })

	alice := makeAccount(t, conn, 1, "alice", nil)
	bob := makeAccount(t, conn, 2, "bob", nil)
	makeStatus(t, conn, 10, alice.Id, models.StatusVisibilityPublic, "oldest")
	makeStatus(t, conn, 11, alice.Id, models.StatusVisibilityUnlisted, "middle")
	makeStatus(t, conn, 12, alice.Id, models.StatusVisibilityPublic, "newest")
	makeStatus(t, conn, 13, alice.Id, models.StatusVisibilityPrivate, "hidden")
	makeStatus(t, conn, 20, bob.Id, models.StatusVisibilityPublic, "bob-post")

	page := RenderArchive(conn, "/@alice/archive", "")
	require.Contains(t, page, `href="/@alice/status/12"`)
	require.Contains(t, page, `href="/@alice/status/11"`)
	require.NotContains(t, page, "hidden")
	require.Contains(t, page, `href="/@alice/archive?max_id=11"`)
	require.Contains(t, page, `content="noindex,follow"`)

	older := RenderArchive(conn, "/@alice/archive", "max_id=11")
	require.Contains(t, older, `href="/@alice/status/10"`)
	require.NotContains(t, older, `href="/@alice/status/12"`)

	dir := RenderArchive(conn, "/archive/users", "")
	require.Contains(t, dir, `href="/@alice"`)
	require.Contains(t, dir, `href="/@bob"`)
	require.Contains(t, dir, `href="/@alice/archive"`)
}

func TestSitemapIndexIncludesUnlistedAndShards(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	resetSitemap(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()
	shardSize = 2
	t.Cleanup(func() { shardSize = defaultShardSize })

	alice := makeAccount(t, conn, 1, "alice", nil)
	makeStatus(t, conn, 10, alice.Id, models.StatusVisibilityPublic, "one")
	makeStatus(t, conn, 11, alice.Id, models.StatusVisibilityUnlisted, "two")
	makeStatus(t, conn, 12, alice.Id, models.StatusVisibilityPrivate, "nope")
	makeAccount(t, conn, 2, "bob", func(a *models.Account) { a.NoIndex = true })
	makeStatus(t, conn, 20, 2, models.StatusVisibilityPublic, "skip")

	stats, err := Refresh(context.Background(), true)
	require.NoError(t, err)
	require.GreaterOrEqual(t, stats.Statuses, 2)

	index, err := Body(context.Background())
	require.NoError(t, err)
	xml := string(index)
	require.Contains(t, xml, "<sitemapindex")
	require.Contains(t, xml, "/sitemaps/static.xml")
	require.Contains(t, xml, "/sitemaps/profiles-")
	require.Contains(t, xml, "/sitemaps/statuses-")

	all := AllSitemapXML()
	require.Contains(t, all, "/@alice/status/10")
	require.Contains(t, all, "/@alice/status/11")
	require.NotContains(t, all, "/@alice/status/12")
	require.NotContains(t, all, "/@bob")
	require.NotContains(t, all, "/status/20")
}

func TestArchiveHTTPHandlersAndHead(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	resetSitemap(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()
	makeAccount(t, conn, 1, "alice", func(a *models.Account) { a.Note = "hello-archive" })
	makeStatus(t, conn, 10, 1, models.StatusVisibilityPublic, "public-body")
	_, err := Refresh(context.Background(), true)
	require.NoError(t, err)

	gin.SetMode(gin.TestMode)
	app := gin.New()
	app.HandleMethodNotAllowed = true
	RegisterRoutes(app)
	app.GET("/sitemap.xml", Serve)
	app.HEAD("/sitemap.xml", Serve)

	for _, path := range []string{"/archive/users", "/@alice/archive", "/sitemap.xml", "/sitemaps/static.xml"} {
		get := httptest.NewRecorder()
		app.ServeHTTP(get, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, 200, get.Code, path)
		head := httptest.NewRecorder()
		app.ServeHTTP(head, httptest.NewRequest(http.MethodHead, path, nil))
		require.Equal(t, 200, head.Code, "HEAD "+path)
		require.NotEqual(t, 405, head.Code)
	}

	page := gin.New()
	page.GET("/@alice", func(c *gin.Context) {
		doc := Resolve(conn, "/@alice")
		c.Header("Vary", "User-Agent, Via")
		if IsArchiveOrgRequest(c.Request) {
			c.Header("Cache-Control", "public, max-age=300")
			c.Data(doc.Code, "text/html; charset=utf-8", []byte(RenderSnapshot(conn, "/@alice", "")))
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Data(doc.Code, "text/html; charset=utf-8", []byte(RenderSPABody(conn, "/@alice", "")))
	})
	normal := httptest.NewRecorder()
	page.ServeHTTP(normal, httptest.NewRequest(http.MethodGet, "/@alice", nil))
	require.Equal(t, "no-store", normal.Header().Get("Cache-Control"))
	require.Contains(t, normal.Header().Get("Vary"), "User-Agent")

	archiveReq := httptest.NewRequest(http.MethodGet, "/@alice", nil)
	archiveReq.Header.Set("User-Agent", "archive.org_bot")
	archive := httptest.NewRecorder()
	page.ServeHTTP(archive, archiveReq)
	require.Equal(t, 200, archive.Code)
	require.Equal(t, "public, max-age=300", archive.Header().Get("Cache-Control"))
	require.Contains(t, archive.Header().Get("Vary"), "Via")
	require.NotContains(t, archive.Body.String(), "<script")
	require.Contains(t, archive.Body.String(), "hello-archive")
}
