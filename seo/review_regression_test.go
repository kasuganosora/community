package seo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"github.com/stretchr/testify/require"
)

func TestInjectEmojisLeavesAttributeShortcodesAlone(t *testing.T) {
	emoji := &models.Emoji{Shortcode: "blob", Url: "https://community.example/emoji-assets/blob.png"}
	got := injectEmojis(`<a href="https://community.example/:blob:/path">:blob:</a>`, models.Emojis{emoji})
	require.Contains(t, got, `href="https://community.example/:blob:/path"`)
	require.Contains(t, got, `alt=":blob:"`)
	require.NotContains(t, got, `href="https://community.example/<img`)
	require.Equal(t, 1, strings.Count(got, "<img "))
}

func TestSitemapRebuildsWhenVisitorUGCCloses(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	resetSitemap(t)
	open := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer open()
	makeAccount(t, conn, 1, "alice", nil)
	makeStatus(t, conn, 10, 1, models.StatusVisibilityPublic, "public-body")
	_, err := Refresh(context.Background(), true)
	require.NoError(t, err)
	require.Contains(t, AllSitemapXML(), "/@alice")

	closed := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCNone})
	defer closed()
	body, err := Body(context.Background())
	require.NoError(t, err)
	require.NotContains(t, string(body), "profiles-")
	require.NotContains(t, AllSitemapXML(), "/@alice")

	gin.SetMode(gin.TestMode)
	app := gin.New()
	app.GET("/sitemaps/:name", ServeShard)
	w := httptest.NewRecorder()
	app.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sitemaps/profiles-1.xml", nil))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
}

func TestShardHonorsSitemapTTL(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	resetSitemap(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()
	makeAccount(t, conn, 1, "alice", nil)
	makeStatus(t, conn, 10, 1, models.StatusVisibilityPublic, "one")
	_, err := Refresh(context.Background(), true)
	require.NoError(t, err)

	sitemapMu.Lock()
	sitemapCache.at = time.Now().Add(-sitemapTTL - time.Minute)
	sitemapCache.shards["profiles-1.xml"] = []byte("stale-shard")
	sitemapMu.Unlock()

	body, ok := Shard("profiles-1.xml")
	require.True(t, ok)
	require.NotEqual(t, "stale-shard", string(body))
	require.Contains(t, string(body), "/@alice")
}

func TestCollectTagsUsesRFC3339AndSkipsLoginBan(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	resetSitemap(t)
	require.NoError(t, conn.AutoMigrate(&models.User{}))
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()

	alice := makeAccount(t, conn, 1, "alice", nil)
	when := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	makeStatusAt(t, conn, 10, alice.Id, models.StatusVisibilityPublic, when, nil)
	linkTag(t, conn, 10, "poetry")

	banned := &models.User{UserName: "bannedlogin", EmailHash: "bannedlogin-hash", Properties: map[string]any{}, IsBan: true}
	require.NoError(t, conn.Create(banned).Error)
	hidden := makeAccount(t, conn, 2, "hiddenlogin", func(a *models.Account) { a.UserId = banned.Id })
	makeStatusAt(t, conn, 11, hidden.Id, models.StatusVisibilityPublic, when, nil)
	linkTag(t, conn, 11, "secretlogin")

	_, err := Refresh(context.Background(), true)
	require.NoError(t, err)
	all := AllSitemapXML()
	require.Contains(t, all, "/tags/poetry")
	require.Contains(t, all, "<lastmod>2026-03-04T05:06:07Z</lastmod>")
	require.NotContains(t, all, "/tags/secretlogin")
	require.NotRegexp(t, `<lastmod>2026-03-04 05:06:07`, all)
}

func TestFinalizeSnapshotStripsNoIndexMeta(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()
	makeAccount(t, conn, 2, "bob", func(a *models.Account) {
		a.NoIndex = true
		a.Avatar = "https://social.example/media/9/bob.png"
	})
	makeStatus(t, conn, 20, 2, models.StatusVisibilityPublic, "opted-out-body")

	doc := Resolve(conn, "/@bob/status/20")
	final, page := FinalizeSnapshot(conn, doc, "/@bob/status/20", "")
	require.True(t, final.Meta.NoIndex)
	require.Empty(t, final.Meta.Image)
	require.NotContains(t, page, "opted-out-body")
	require.Equal(t, "no-store", ArchiveHTMLCacheControl(final, false))
	require.Equal(t, "no-store", ArchiveHTMLCacheControl(Document{Code: 200}, true))
}

func TestArchiveLimitsEvictExpiredAndStayBounded(t *testing.T) {
	archiveLimitMu.Lock()
	archiveLimits = map[string]*ipWindow{}
	archiveLimitMu.Unlock()
	t.Cleanup(func() {
		archiveLimitMu.Lock()
		archiveLimits = map[string]*ipWindow{}
		archiveLimitMu.Unlock()
	})

	now := time.Now()
	archiveLimitMu.Lock()
	archiveLimits["expired"] = &ipWindow{count: 1, resetAt: now.Add(-time.Second)}
	for i := 0; i < maxArchiveLimitKeys+5; i++ {
		archiveLimits["ip-"+itoa(i)] = &ipWindow{count: 1, resetAt: now.Add(time.Duration(i+1) * time.Minute)}
	}
	sweepArchiveLimitsLocked(now)
	_, expiredPresent := archiveLimits["expired"]
	size := len(archiveLimits)
	archiveLimitMu.Unlock()
	require.False(t, expiredPresent)
	require.LessOrEqual(t, size, maxArchiveLimitKeys)
}
