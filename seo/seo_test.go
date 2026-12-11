package seo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/kasuganosora/community/config"
	"github.com/kasuganosora/community/db/database"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"github.com/kasuganosora/community/systemsettings"
	"github.com/kasuganosora/community/tests/pgtest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const shell = `<!doctype html><html><head><title>Community</title></head><body><div id="app"></div></body></html>`

func TestHomeAndAboutCarryDiscoveryTerms(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	home := Resolve(nil, "/")
	about := Resolve(nil, "/about")
	require.Equal(t, 200, home.Code)
	require.False(t, home.Meta.NoIndex)
	require.NotContains(t, home.Meta.Title, "Misskey")
	require.Contains(t, home.Meta.Description, "Misskey")
	require.Contains(t, home.Meta.Description, "Mastodon")
	require.Contains(t, home.Meta.Description, "fediverse")
	require.Contains(t, home.Meta.Description, "ActivityPub")
	require.Contains(t, home.Meta.Description, "A place for notes")
	require.Contains(t, home.Meta.Keywords, "misskey")
	require.Contains(t, home.Meta.Keywords, "mastodon")
	require.Equal(t, "https://social.example/", home.Meta.Canonical)

	require.Equal(t, "About - Example", about.Meta.Title)
	require.Contains(t, about.Meta.Description, "Misskey")
	require.Contains(t, about.Meta.Keywords, "fediverse")
	require.NotEqual(t, home.Meta.Description, about.Meta.Description)
	require.Equal(t, "https://social.example/about", about.Meta.Canonical)

	html := string(Inject([]byte(shell), home))
	require.Contains(t, html, `<meta name="keywords" content="`)
	require.Contains(t, html, `<link rel="canonical" href="https://social.example/" />`)
	require.Contains(t, html, `property="og:title"`)
	require.NotContains(t, html, `name="robots"`)

	admin := Resolve(nil, "/admin/accounts")
	require.True(t, admin.Meta.NoIndex)
	require.Contains(t, string(Inject([]byte(shell), admin)), `name="robots" content="noindex"`)
	settings := Resolve(nil, "/settings/profile")
	require.True(t, settings.Meta.NoIndex)
}

func TestPublicPagesAreIndexableAndMissingOnes404(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll, HiddenTags: []string{"secret"}})
	defer policy()

	alice := makeAccount(t, conn, 1, "alice", func(a *models.Account) {
		a.DisplayName = "Alice"
		a.Note = "Writes poems"
		a.Avatar = "https://cdn.example/alice.png"
	})
	makeAccount(t, conn, 2, "bob", func(a *models.Account) { a.NoIndex = true })
	makeStatus(t, conn, 10, alice.Id, models.StatusVisibilityPublic, "a public poem about the sea")
	makeStatus(t, conn, 11, alice.Id, models.StatusVisibilityPrivate, "secret-private-body")
	makeStatus(t, conn, 12, 2, models.StatusVisibilityPublic, "bob is opted out")
	used := time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)
	require.NoError(t, conn.Create(&models.Tag{Name: "Poetry", StatusCount: 4, LastStatusUsedAt: &used}).Error)
	require.NoError(t, conn.Create(&models.Tag{Name: "secret", StatusCount: 2, LastStatusUsedAt: &used}).Error)

	tag := Resolve(conn, "/tags/poetry")
	require.Equal(t, 200, tag.Code)
	require.False(t, tag.Meta.NoIndex, "public tag pages are indexable")
	require.Equal(t, "https://social.example/tags/Poetry", tag.Meta.Canonical)
	require.Empty(t, tag.Meta.Keywords)
	require.NotContains(t, string(Inject([]byte(shell), tag)), `name="keywords"`)
	require.NotContains(t, string(Inject([]byte(shell), tag)), "noindex")

	hidden := Resolve(conn, "/tags/secret")
	require.Equal(t, 200, hidden.Code)
	require.True(t, hidden.Meta.NoIndex)

	require.Equal(t, 404, Resolve(conn, "/tags/missing").Code)
	require.Equal(t, 404, Resolve(conn, "/tags/").Code)

	profile := Resolve(conn, "/@ALICE")
	require.Equal(t, 200, profile.Code)
	require.False(t, profile.Meta.NoIndex)
	require.Equal(t, "https://social.example/@alice", profile.Meta.Canonical)
	require.Contains(t, profile.Meta.Description, "Writes poems")
	require.Equal(t, "https://cdn.example/alice.png", profile.Meta.Image)
	require.Empty(t, profile.Meta.Keywords)

	optedOut := Resolve(conn, "/@bob")
	require.Equal(t, 200, optedOut.Code)
	require.True(t, optedOut.Meta.NoIndex)
	require.Equal(t, 404, Resolve(conn, "/@nobody").Code)

	post := Resolve(conn, "/@alice/9")
	require.Equal(t, 404, post.Code)
	visible := Resolve(conn, "/@alice/10")
	require.Equal(t, 200, visible.Code)
	require.False(t, visible.Meta.NoIndex)
	require.Contains(t, visible.Meta.Description, "a public poem about the sea")
	require.Equal(t, "https://social.example/@alice/status/10", visible.Meta.Canonical)
	require.Equal(t, visible.Meta.Canonical, Resolve(conn, "/@alice/status/10").Meta.Canonical)
	require.Contains(t, string(Inject([]byte(shell), visible)), `property="og:description"`)
	require.NotContains(t, string(Inject([]byte(shell), visible)), `name="keywords"`)

	secret := string(Inject([]byte(shell), Resolve(conn, "/@alice/status/11")))
	require.Equal(t, 404, Resolve(conn, "/@alice/status/11").Code)
	require.NotContains(t, secret, "secret-private-body")
	require.Contains(t, secret, "noindex")

	alias := Resolve(conn, "/public")
	require.Equal(t, "https://social.example/explore", alias.Meta.Canonical)
	require.Equal(t, 404, Resolve(conn, "/explore/nope").Code)
	require.Equal(t, 404, Resolve(conn, "/some/unknown-page").Code)
}

func TestSigninOnlyPostIsNotDescribed(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()
	author := makeAccount(t, conn, 1, "ada", func(a *models.Account) { a.RequireSigninToView = true })
	makeStatus(t, conn, 5, author.Id, models.StatusVisibilityPublic, "hidden-from-visitors")
	doc := Resolve(conn, "/@ada/status/5")
	require.Equal(t, 200, doc.Code)
	require.True(t, doc.Meta.NoIndex)
	html := string(Inject([]byte(shell), doc))
	require.NotContains(t, html, "hidden-from-visitors")
	require.NotContains(t, doc.Meta.Description, "hidden-from-visitors")
}

func TestSitemapListsHomeAboutProfilesAndTagsOnly(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	resetSitemap(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll, HiddenTags: []string{"secret"}})
	defer policy()
	profileLimit = 2
	tagLimit = 10

	alice := makeAccount(t, conn, 1, "alice", nil)
	bob := makeAccount(t, conn, 2, "bob", nil)
	carol := makeAccount(t, conn, 3, "carol", func(a *models.Account) { a.NoIndex = true })
	makeStatus(t, conn, 1, alice.Id, models.StatusVisibilityPublic, "one")
	makeStatus(t, conn, 2, alice.Id, models.StatusVisibilityPublic, "two")
	makeStatus(t, conn, 3, bob.Id, models.StatusVisibilityPublic, "one")
	makeStatus(t, conn, 4, carol.Id, models.StatusVisibilityPublic, "skip")
	makeStatus(t, conn, 5, alice.Id, models.StatusVisibilityPrivate, "nope")

	// last_status_used_at stays unset: nothing in the server writes it, which
	// used to exclude every tag. Recency comes from the linked public post.
	older := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	mid := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)
	makeStatusAt(t, conn, 10, alice.Id, models.StatusVisibilityPublic, older, nil)
	makeStatusAt(t, conn, 11, alice.Id, models.StatusVisibilityPublic, mid, nil)
	makeStatusAt(t, conn, 12, alice.Id, models.StatusVisibilityPublic, newer, nil)
	linkTag(t, conn, 10, "older")
	linkTag(t, conn, 11, "mid")
	linkTag(t, conn, 12, "newer")
	linkTag(t, conn, 12, "secret")
	require.NoError(t, conn.Create(&models.Tag{Name: "empty"}).Error)
	remoteDomain := "remote.example"
	remote := makeAccount(t, conn, 4, "erin", func(a *models.Account) { a.Domain = &remoteDomain })
	makeStatusAt(t, conn, 13, remote.Id, models.StatusVisibilityPublic, newer, &remoteDomain)
	linkTag(t, conn, 13, "abroad")
	makeStatusAt(t, conn, 14, alice.Id, models.StatusVisibilityPrivate, newer, nil)
	linkTag(t, conn, 14, "quiet")
	deleting := makeAccount(t, conn, 5, "deleting", func(a *models.Account) { a.DeletionRequestedAt = &newer })
	makeStatusAt(t, conn, 15, deleting.Id, models.StatusVisibilityPublic, newer, nil)
	linkTag(t, conn, 15, "deleted-account-tag")

	stats, err := Refresh(context.Background(), true)
	require.NoError(t, err)
	require.Equal(t, 2, stats.Profiles)
	require.Equal(t, 3, stats.Tags)
	require.Equal(t, 7, stats.URLs) // home, about, 2 profiles, 3 tags

	body, err := Body(context.Background())
	require.NoError(t, err)
	xml := string(body)
	require.Contains(t, xml, "<loc>https://social.example/</loc>")
	require.Contains(t, xml, "<loc>https://social.example/about</loc>")
	require.Contains(t, xml, "<loc>https://social.example/@alice</loc>")
	require.Contains(t, xml, "<loc>https://social.example/@bob</loc>")
	require.NotContains(t, xml, "/@carol")
	require.NotContains(t, xml, "deleted-account-tag")
	require.Contains(t, xml, "<loc>https://social.example/tags/newer</loc>")
	require.Contains(t, xml, "<loc>https://social.example/tags/mid</loc>")
	require.Contains(t, xml, "<loc>https://social.example/tags/older</loc>")
	require.NotContains(t, xml, "/tags/secret")
	require.NotContains(t, xml, "/tags/empty")
	require.NotContains(t, xml, "/tags/abroad")
	require.NotContains(t, xml, "/tags/quiet")
	require.NotContains(t, xml, "/status/")
	require.Less(t, strings.Index(xml, "/@alice"), strings.Index(xml, "/@bob"))
	require.Less(t, strings.Index(xml, "/tags/newer"), strings.Index(xml, "/tags/mid"))

	later := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	makeStatusAt(t, conn, 20, alice.Id, models.StatusVisibilityPublic, later, nil)
	linkTag(t, conn, 20, "later")
	cached, err := Refresh(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, stats.Tags, cached.Tags, "a request inside the daily window must not rebuild")
	forced, err := Refresh(context.Background(), true)
	require.NoError(t, err)
	require.Equal(t, 4, forced.Tags)
	again, err := Body(context.Background())
	require.NoError(t, err)
	require.Contains(t, string(again), "/tags/later")

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	Serve(c)
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Header().Get("Content-Type"), "xml")
	require.Contains(t, w.Body.String(), "https://social.example/about")
}

func useExampleSite(t *testing.T) func() {
	t.Helper()
	prevURL := config.C.AppBaseURL
	prevConfigured := config.AppBaseURLConfigured()
	config.SetAppBaseURL("https://social.example", true)
	systemsettings.Set(systemsettings.KeyTitle, "Example")
	systemsettings.Set(systemsettings.KeyDescription, "A place for notes")
	return func() {
		config.SetAppBaseURL(prevURL, prevConfigured)
		systemsettings.Unset(systemsettings.KeyTitle)
		systemsettings.Unset(systemsettings.KeyDescription)
	}
}

func openSEO(t *testing.T) *gorm.DB {
	t.Helper()
	conn, err := pgtest.GormOpen(t, sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	sqlDB, err := conn.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, conn.AutoMigrate(&models.Account{}, &models.AccountExtra{}, &models.Status{}, &models.StatusContent{}, &models.Tag{}, &models.StatusTag{}, &models.MediaAttachment{}))
	database.SetTestDB(conn)
	t.Cleanup(database.ResetTestDB)
	return conn
}

func resetSitemap(t *testing.T) {
	t.Helper()
	sitemapMu.Lock()
	sitemapCache = cacheEntry{}
	profileLimit = defaultProfileLimit
	tagLimit = defaultTagLimit
	sitemapMu.Unlock()
	t.Cleanup(func() {
		sitemapMu.Lock()
		sitemapCache = cacheEntry{}
		profileLimit = defaultProfileLimit
		tagLimit = defaultTagLimit
		sitemapMu.Unlock()
	})
}

func makeAccount(t *testing.T, conn *gorm.DB, id uint64, name string, fn func(*models.Account)) *models.Account {
	t.Helper()
	account := &models.Account{Id: id, Username: name, DisplayName: name, Acct: name}
	if fn != nil {
		fn(account)
	}
	require.NoError(t, conn.Session(&gorm.Session{SkipHooks: true}).Create(account).Error)
	return account
}

func makeStatus(t *testing.T, conn *gorm.DB, id, accountID uint64, visibility uint8, text string) {
	t.Helper()
	makeStatusAt(t, conn, id, accountID, visibility, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
	require.NoError(t, conn.Session(&gorm.Session{SkipHooks: true}).Create(&models.StatusContent{StatusId: id, Content: text}).Error)
}

func makeStatusAt(t *testing.T, conn *gorm.DB, id, accountID uint64, visibility uint8, at time.Time, domain *string) {
	t.Helper()
	status := &models.Status{Id: id, AccountId: accountID, Visibility: visibility, CreatedAt: &at, UpdatedAt: &at, Domain: domain}
	require.NoError(t, conn.Session(&gorm.Session{SkipHooks: true}).Omit("Content").Create(status).Error)
}

func linkTag(t *testing.T, conn *gorm.DB, statusID uint64, name string) {
	t.Helper()
	tag := &models.Tag{Name: name}
	require.NoError(t, conn.Create(tag).Error)
	require.Nil(t, tag.LastStatusUsedAt)
	require.NoError(t, conn.Create(&models.StatusTag{StatusId: statusID, TagId: tag.Id}).Error)
}

func TestProfileDocumentHidesSuspendedNodesWithoutPrivateRemarks(t *testing.T) {
	defer useExampleSite(t)()
	conn := openSEO(t)
	require.NoError(t, conn.AutoMigrate(&models.DomainBlock{}))
	systemsettings.Set(moderation.KeyBlockedHosts, []string{"https://Blocked.Example/path"})
	moderation.Invalidate()
	t.Cleanup(func() {
		systemsettings.Set(moderation.KeyBlockedHosts, []string{})
		moderation.Invalidate()
	})

	healthyDomain := "healthy.example"
	makeAccount(t, conn, 1, "helen", func(a *models.Account) {
		a.Domain = &healthyDomain
		a.Note = "healthy-profile-note"
	})
	blockedDomain := "blocked.example"
	makeAccount(t, conn, 2, "ada", func(a *models.Account) {
		a.Domain = &blockedDomain
		a.Note = "cached-profile-note"
	})
	child := "a.blocked.example"
	makeAccount(t, conn, 3, "ada", func(a *models.Account) {
		a.Domain = &child
		a.Note = "child-profile-note"
	})
	quiet := "quiet-node.example"
	makeAccount(t, conn, 4, "dee", func(a *models.Account) {
		a.Domain = &quiet
		a.Note = "quiet-profile-note"
	})
	require.NoError(t, conn.Create(&models.DomainBlock{Domain: quiet, Severity: "silence", PrivateComment: "synthetic-private-remark", PublicComment: "synthetic-public-remark"}).Error)
	dbDomain := "db.example"
	makeAccount(t, conn, 5, "bea", func(a *models.Account) {
		a.Domain = &dbDomain
		a.Note = "db-profile-note"
	})
	require.NoError(t, conn.Create(&models.DomainBlock{Domain: "DB.Example", Severity: "suspend", PrivateComment: "synthetic-private-remark", PublicComment: "synthetic-public-remark"}).Error)

	healthy := Resolve(conn, "/@helen@healthy.example")
	require.Equal(t, 200, healthy.Code)
	require.Contains(t, healthy.Meta.Description, "healthy-profile-note")

	for _, path := range []string{"/@ada@blocked.example", "/@ada@a.blocked.example", "/@bea@db.example"} {
		doc := Resolve(conn, path)
		html := string(Inject([]byte(shell), doc))
		require.Equal(t, 404, doc.Code, path)
		require.NotContains(t, html, "cached-profile-note")
		require.NotContains(t, html, "child-profile-note")
		require.NotContains(t, html, "db-profile-note")
		require.NotContains(t, html, "synthetic-private-remark")
		require.NotContains(t, html, "synthetic-public-remark")
		require.NotContains(t, html, "domain_suspended")
	}

	quietDoc := Resolve(conn, "/@dee@quiet-node.example")
	require.Equal(t, 200, quietDoc.Code)
	require.Contains(t, quietDoc.Meta.Description, "quiet-profile-note")
}

func TestLocalLoginBanIsUnavailableLikeAccountBan(t *testing.T) {
	defer useExampleSite(t)()
	conn := openSEO(t)
	require.NoError(t, conn.AutoMigrate(&models.User{}))
	user := &models.User{UserName: "syntheticlocal", EmailHash: "syntheticlocal-hash", Properties: map[string]any{}, IsBan: true}
	require.NoError(t, conn.Create(user).Error)
	makeAccount(t, conn, 8, "syntheticlocal", func(a *models.Account) {
		a.UserId = user.Id
		a.IsBan = false
		a.Note = "login-ban-biography"
		a.DisplayName = "Synthetic Local"
	})
	makeAccount(t, conn, 9, "healthy", func(a *models.Account) {
		a.Note = "healthy-biography"
		a.DisplayName = "Healthy"
	})

	banned := Resolve(conn, "/@syntheticlocal")
	html := string(Inject([]byte(shell), banned))
	require.Equal(t, 404, banned.Code)
	require.True(t, banned.Meta.NoIndex)
	require.NotContains(t, html, "login-ban-biography")
	require.NotContains(t, banned.Meta.Description, "login-ban-biography")

	healthy := Resolve(conn, "/@healthy")
	require.Equal(t, 200, healthy.Code)
	require.False(t, healthy.Meta.NoIndex)
	require.Contains(t, healthy.Meta.Description, "healthy-biography")

	makeStatus(t, conn, 80, 8, models.StatusVisibilityPublic, "login-ban-post")
	makeStatus(t, conn, 81, 9, models.StatusVisibilityPublic, "healthy-post")
	resetSitemap(t)
	raw, err := Body(context.Background())
	require.NoError(t, err)
	require.NotContains(t, string(raw), "/@syntheticlocal")
	require.Contains(t, string(raw), "/@healthy")
}

func TestNonPrivateGuestVisibleContentIsIndexable(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)
	policy := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCAll})
	defer policy()

	alice := makeAccount(t, conn, 1, "alice", func(a *models.Account) { a.DisplayName = "Alice" })
	makeStatus(t, conn, 10, alice.Id, models.StatusVisibilityPublic, "local-public-body")
	makeStatus(t, conn, 11, alice.Id, models.StatusVisibilityUnlisted, "local-unlisted-body")
	makeStatus(t, conn, 12, alice.Id, models.StatusVisibilityPrivate, "local-followers-body")
	makeStatus(t, conn, 13, alice.Id, models.StatusVisibilityDirect, "local-direct-body")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 10).UpdateColumn("local_object_uri", "https://social.example/notes/public-note").Error)
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 11).UpdateColumn("local_object_uri", "https://social.example/notes/unlisted-note").Error)
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 12).UpdateColumn("local_object_uri", "https://social.example/notes/followers-note").Error)

	makeAccount(t, conn, 2, "booster", nil)
	makeStatus(t, conn, 20, 2, models.StatusVisibilityPublic, "")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 20).UpdateColumn("reblog_id", 10).Error)
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 20).UpdateColumn("local_object_uri", "https://social.example/notes/boost-note").Error)
	makeStatus(t, conn, 21, 2, models.StatusVisibilityUnlisted, "")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 21).UpdateColumn("reblog_id", 11).Error)

	makeAccount(t, conn, 3, "quiet", func(a *models.Account) { a.NoIndex = true })
	makeStatus(t, conn, 30, 3, models.StatusVisibilityPublic, "opted-out-body")
	makeStatus(t, conn, 31, 3, models.StatusVisibilityUnlisted, "opted-out-unlisted-body")

	remoteDomain := "remote.example"
	makeAccount(t, conn, 4, "erin", func(a *models.Account) {
		a.Domain = &remoteDomain
		a.DisplayName = "Erin"
		a.Note = "remote-profile-note"
	})
	makeStatus(t, conn, 40, 4, models.StatusVisibilityPublic, "remote-public-body")
	makeStatus(t, conn, 41, 4, models.StatusVisibilityUnlisted, "remote-unlisted-body")
	makeStatus(t, conn, 42, 4, models.StatusVisibilityPrivate, "remote-followers-body")
	makeStatus(t, conn, 43, 4, models.StatusVisibilityDirect, "remote-direct-body")
	origin := "https://origin.example/notes/abc"
	makeStatus(t, conn, 44, 4, models.StatusVisibilityPublic, "remote-canonical-body")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 44).UpdateColumn("origin_url", origin).Error)

	optOutDomain := "optout.example"
	makeAccount(t, conn, 5, "nora", func(a *models.Account) {
		a.Domain = &optOutDomain
		a.NoIndex = true
		a.Note = "opted-out-remote-note"
	})
	makeStatus(t, conn, 50, 5, models.StatusVisibilityPublic, "opted-out-remote-body")

	signinDomain := "signin.example"
	makeAccount(t, conn, 6, "ada", func(a *models.Account) {
		a.Domain = &signinDomain
		a.RequireSigninToView = true
	})
	makeStatus(t, conn, 60, 6, models.StatusVisibilityPublic, "remote-signin-body")

	when := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	makeAccount(t, conn, 7, "gone", func(a *models.Account) { a.DeletionRequestedAt = &when })
	makeStatus(t, conn, 70, 7, models.StatusVisibilityPublic, "deleted-account-body")

	publicPost := Resolve(conn, "/@alice/status/10")
	require.Equal(t, 200, publicPost.Code)
	require.False(t, publicPost.Meta.NoIndex)
	require.Contains(t, publicPost.Meta.Description, "local-public-body")
	require.Equal(t, "https://social.example/@alice/status/10", publicPost.Meta.Canonical)
	require.NotContains(t, string(Inject([]byte(shell), publicPost)), `name="robots"`)

	unlisted := Resolve(conn, "/@alice/11")
	require.Equal(t, 200, unlisted.Code)
	require.False(t, unlisted.Meta.NoIndex)
	require.Contains(t, unlisted.Meta.Description, "local-unlisted-body")
	require.Equal(t, "https://social.example/@alice/status/11", unlisted.Meta.Canonical)
	require.NotContains(t, string(Inject([]byte(shell), unlisted)), "noindex")

	for _, tc := range []struct {
		path string
		body string
	}{
		{"/@alice/status/12", "local-followers-body"},
		{"/@alice/status/13", "local-direct-body"},
		{"/@erin@remote.example/status/42", "remote-followers-body"},
		{"/@erin@remote.example/status/43", "remote-direct-body"},
		{"/@gone/status/70", "deleted-account-body"},
	} {
		doc := Resolve(conn, tc.path)
		html := string(Inject([]byte(shell), doc))
		require.Equal(t, 404, doc.Code, tc.path)
		require.True(t, doc.Meta.NoIndex, tc.path)
		require.NotContains(t, html, tc.body)
	}

	boost := Resolve(conn, "/@booster/status/20")
	require.Equal(t, 200, boost.Code)
	require.True(t, boost.Meta.NoIndex)
	require.Contains(t, string(Inject([]byte(shell), boost)), `name="robots" content="noindex"`)
	unlistedBoost := Resolve(conn, "/@booster/status/21")
	require.Equal(t, 200, unlistedBoost.Code)
	require.True(t, unlistedBoost.Meta.NoIndex)

	optedOut := Resolve(conn, "/@quiet")
	require.Equal(t, 200, optedOut.Code)
	require.True(t, optedOut.Meta.NoIndex)
	optedOutPost := Resolve(conn, "/@quiet/status/30")
	require.Equal(t, 200, optedOutPost.Code)
	require.True(t, optedOutPost.Meta.NoIndex)
	require.Contains(t, string(Inject([]byte(shell), optedOutPost)), `name="robots" content="noindex"`)
	require.True(t, Resolve(conn, "/@quiet/status/31").Meta.NoIndex)

	profile := Resolve(conn, "/@erin@remote.example")
	require.Equal(t, 200, profile.Code)
	require.False(t, profile.Meta.NoIndex)
	require.Contains(t, profile.Meta.Description, "remote-profile-note")
	require.Equal(t, "https://social.example/@erin@remote.example", profile.Meta.Canonical)
	require.NotContains(t, string(Inject([]byte(shell), profile)), "noindex")

	remotePost := Resolve(conn, "/@erin@remote.example/status/40")
	require.Equal(t, 200, remotePost.Code)
	require.False(t, remotePost.Meta.NoIndex)
	require.Contains(t, remotePost.Meta.Description, "remote-public-body")
	require.Equal(t, "https://social.example/@erin@remote.example/status/40", remotePost.Meta.Canonical, "no origin web URL is stored, so the canonical stays on this site")

	remoteUnlisted := Resolve(conn, "/@erin@remote.example/status/41")
	require.Equal(t, 200, remoteUnlisted.Code)
	require.False(t, remoteUnlisted.Meta.NoIndex)
	require.Contains(t, remoteUnlisted.Meta.Description, "remote-unlisted-body")

	canonicalOffSite := Resolve(conn, "/@erin@remote.example/status/44")
	require.Equal(t, 200, canonicalOffSite.Code)
	require.False(t, canonicalOffSite.Meta.NoIndex)
	require.Equal(t, origin, canonicalOffSite.Meta.Canonical)
	require.Contains(t, string(Inject([]byte(shell), canonicalOffSite)), `<link rel="canonical" href="`+origin+`" />`)
	require.NotContains(t, string(Inject([]byte(shell), canonicalOffSite)), "noindex")

	require.Equal(t, 200, Resolve(conn, "/@nora@optout.example").Code)
	require.True(t, Resolve(conn, "/@nora@optout.example").Meta.NoIndex)
	noraPost := Resolve(conn, "/@nora@optout.example/status/50")
	require.Equal(t, 200, noraPost.Code)
	require.True(t, noraPost.Meta.NoIndex)
	require.Contains(t, string(Inject([]byte(shell), noraPost)), "noindex")
	adaPost := Resolve(conn, "/@ada@signin.example/status/60")
	require.Equal(t, 200, adaPost.Code)
	require.True(t, adaPost.Meta.NoIndex)
	require.NotContains(t, adaPost.Meta.Description, "remote-signin-body")

	note := Resolve(conn, "/notes/public-note")
	require.Equal(t, 200, note.Code)
	require.Equal(t, publicPost.Meta.NoIndex, note.Meta.NoIndex)
	require.False(t, note.Meta.NoIndex)
	require.Equal(t, publicPost.Meta.Canonical, note.Meta.Canonical)
	require.Contains(t, note.Meta.Description, "local-public-body")
	unlistedNote := Resolve(conn, "/notes/unlisted-note")
	require.False(t, unlistedNote.Meta.NoIndex)
	require.Equal(t, unlisted.Meta.Canonical, unlistedNote.Meta.Canonical)
	followersNote := Resolve(conn, "/notes/followers-note")
	require.Equal(t, 404, followersNote.Code)
	require.True(t, followersNote.Meta.NoIndex)
	require.NotContains(t, string(Inject([]byte(shell), followersNote)), "local-followers-body")
	boostNote := Resolve(conn, "/notes/boost-note")
	require.Equal(t, 200, boostNote.Code)
	require.True(t, boostNote.Meta.NoIndex)
	missingNote := Resolve(conn, "/notes/missing-note")
	require.Equal(t, 200, missingNote.Code)
	require.True(t, missingNote.Meta.NoIndex)

	for _, path := range []string{"/login", "/settings", "/admin", "/@alice/followers", "/@erin@remote.example/following"} {
		doc := Resolve(conn, path)
		require.Equal(t, 200, doc.Code, path)
		require.True(t, doc.Meta.NoIndex, path)
	}

	localOnly := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCLocal})
	localProfile := Resolve(conn, "/@alice")
	require.False(t, localProfile.Meta.NoIndex)
	require.False(t, Resolve(conn, "/@alice/status/11").Meta.NoIndex)
	require.True(t, Resolve(conn, "/@erin@remote.example").Meta.NoIndex)
	require.NotContains(t, Resolve(conn, "/@erin@remote.example").Meta.Description, "remote-profile-note")
	// A logged-out visitor can still open a remote post permalink in local mode.
	localRemotePost := Resolve(conn, "/@erin@remote.example/status/40")
	require.Equal(t, 200, localRemotePost.Code)
	require.False(t, localRemotePost.Meta.NoIndex)
	require.Contains(t, localRemotePost.Meta.Description, "remote-public-body")
	localOnly()

	closed := moderation.SetForTesting(moderation.Snapshot{UGCVisibilityForVisitor: moderation.UGCNone})
	closedPost := Resolve(conn, "/@alice/status/10")
	require.True(t, closedPost.Meta.NoIndex)
	require.NotContains(t, closedPost.Meta.Description, "local-public-body")
	closedRemote := Resolve(conn, "/@erin@remote.example/status/41")
	require.True(t, closedRemote.Meta.NoIndex)
	require.NotContains(t, closedRemote.Meta.Description, "remote-unlisted-body")
	require.True(t, Resolve(conn, "/@alice").Meta.NoIndex)
	require.True(t, Resolve(conn, "/@erin@remote.example").Meta.NoIndex)
	closed()

	systemsettings.Set(moderation.KeyBlockedHosts, []string{"blocked.example"})
	moderation.Invalidate()
	t.Cleanup(func() {
		systemsettings.Set(moderation.KeyBlockedHosts, []string{})
		moderation.Invalidate()
	})
	blockedDomain := "blocked.example"
	makeAccount(t, conn, 8, "bea", func(a *models.Account) {
		a.Domain = &blockedDomain
		a.Note = "blocked-profile-note"
	})
	makeStatus(t, conn, 80, 8, models.StatusVisibilityPublic, "blocked-domain-body")
	blockedProfile := Resolve(conn, "/@bea@blocked.example")
	require.Equal(t, 404, blockedProfile.Code)
	blockedPost := Resolve(conn, "/@bea@blocked.example/status/80")
	blockedHTML := string(Inject([]byte(shell), blockedPost))
	require.Equal(t, 200, blockedPost.Code)
	require.True(t, blockedPost.Meta.NoIndex)
	require.NotContains(t, blockedHTML, "blocked-domain-body")
	require.NotContains(t, blockedPost.Meta.Description, "blocked-domain-body")

	// The acct domain is visible, but the cached actor host is suspended.
	// The profile stays up without the biography and stays out of the index.
	// The post follows that: no body in the head, and noindex.
	originDomain := "mirror.example"
	makeAccount(t, conn, 9, "cleo", func(a *models.Account) {
		a.Domain = &originDomain
		a.OriginId = "https://blocked.example/users/cleo"
		a.Note = "origin-blocked-note"
	})
	makeStatus(t, conn, 90, 9, models.StatusVisibilityPublic, "origin-blocked-body")
	originProfile := Resolve(conn, "/@cleo@mirror.example")
	require.Equal(t, 200, originProfile.Code)
	require.True(t, originProfile.Meta.NoIndex)
	require.NotContains(t, originProfile.Meta.Description, "origin-blocked-note")
	originPost := Resolve(conn, "/@cleo@mirror.example/status/90")
	require.Equal(t, 200, originPost.Code)
	require.True(t, originPost.Meta.NoIndex)
	require.NotContains(t, originPost.Meta.Description, "origin-blocked-body")
	require.NotContains(t, string(Inject([]byte(shell), originPost)), "origin-blocked-body")

	resetSitemap(t)
	raw, err := Body(context.Background())
	require.NoError(t, err)
	xml := string(raw)
	require.NotContains(t, xml, "/status/")
	require.NotContains(t, xml, "/notes/")
	require.NotContains(t, xml, "@erin")
	require.NotContains(t, xml, "@nora")
	require.Contains(t, xml, "https://social.example/@alice")
}

func TestBoostMetadataDoesNotExposeUnavailableOriginalAuthor(t *testing.T) {
	defer useExampleSite(t)()
	for _, state := range []string{"suspended", "deleting", "deleted"} {
		t.Run(state, func(t *testing.T) {
			conn := openSEO(t)
			makeAccount(t, conn, 1, "booster", nil)
			makeAccount(t, conn, 2, "original", nil)
			makeStatus(t, conn, 10, 2, models.StatusVisibilityPublic, "unavailable-author-secret")
			makeStatus(t, conn, 11, 1, models.StatusVisibilityPublic, "")
			require.NoError(t, conn.Model(&models.Status{}).Where("id = 11").UpdateColumn("reblog_id", 10).Error)
			switch state {
			case "suspended":
				require.NoError(t, conn.Model(&models.Account{}).Where("id = 2").UpdateColumn("is_ban", true).Error)
			case "deleting":
				require.NoError(t, conn.Model(&models.Account{}).Where("id = 2").UpdateColumn("deletion_requested_at", time.Now()).Error)
			case "deleted":
				require.NoError(t, conn.Model(&models.Account{}).Where("id = 2").UpdateColumn("deleted_at", time.Now()).Error)
			}
			doc := Resolve(conn, "/@booster/status/11")
			require.Equal(t, 404, doc.Code)
			require.NotContains(t, string(Inject([]byte(shell), doc)), "unavailable-author-secret")
		})
	}
}
