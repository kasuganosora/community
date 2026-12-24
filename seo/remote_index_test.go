package seo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// The remote-indexing switch is independent of visitor visibility. Off
// preserves today's pages. On may drop noindex from a non-private remote
// mirror profile while visitor visibility stays local, without putting the
// biography into the document a logged-out crawler receives.
func TestRemoteIndexingSwitch(t *testing.T) {
	restore := useExampleSite(t)
	defer restore()
	conn := openSEO(t)

	alice := makeAccount(t, conn, 1, "alice", func(a *models.Account) {
		a.DisplayName = "Alice"
		a.Note = "local-profile-note"
	})
	makeStatus(t, conn, 10, alice.Id, models.StatusVisibilityPublic, "local-public-body")
	makeStatus(t, conn, 11, alice.Id, models.StatusVisibilityUnlisted, "local-unlisted-body")
	makeStatus(t, conn, 12, alice.Id, models.StatusVisibilityPrivate, "local-followers-body")
	makeStatus(t, conn, 13, alice.Id, models.StatusVisibilityDirect, "local-direct-body")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 10).UpdateColumn("local_object_uri", "https://social.example/notes/local-public-note").Error)
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 12).UpdateColumn("local_object_uri", "https://social.example/notes/local-followers-note").Error)

	makeAccount(t, conn, 2, "booster", nil)
	makeStatus(t, conn, 20, 2, models.StatusVisibilityPublic, "")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 20).UpdateColumn("reblog_id", 10).Error)
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 20).UpdateColumn("local_object_uri", "https://social.example/notes/local-boost-note").Error)

	remoteDomain := "remote.example"
	makeAccount(t, conn, 4, "erin", func(a *models.Account) {
		a.Domain = &remoteDomain
		a.DisplayName = "Erin"
		a.Note = "remote-profile-note"
		a.Avatar = "https://cdn.example/erin.png"
	})
	makeStatus(t, conn, 40, 4, models.StatusVisibilityPublic, "remote-public-body")
	makeStatus(t, conn, 41, 4, models.StatusVisibilityUnlisted, "remote-unlisted-body")
	makeStatus(t, conn, 42, 4, models.StatusVisibilityPrivate, "remote-followers-body")
	makeStatus(t, conn, 43, 4, models.StatusVisibilityDirect, "remote-direct-body")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 40).UpdateColumn("local_object_uri", "https://social.example/notes/remote-public-note").Error)
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 41).UpdateColumn("local_object_uri", "https://social.example/notes/remote-unlisted-note").Error)
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 42).UpdateColumn("local_object_uri", "https://social.example/notes/remote-followers-note").Error)
	makeStatus(t, conn, 45, 4, models.StatusVisibilityPublic, "")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 45).UpdateColumn("reblog_id", 40).Error)
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 45).UpdateColumn("local_object_uri", "https://social.example/notes/remote-boost-note").Error)

	optOutDomain := "optout.example"
	makeAccount(t, conn, 5, "nora", func(a *models.Account) {
		a.Domain = &optOutDomain
		a.NoIndex = true
		a.Note = "opted-out-remote-note"
		a.DisplayName = "Nora"
	})
	makeStatus(t, conn, 50, 5, models.StatusVisibilityPublic, "opted-out-remote-body")
	require.NoError(t, conn.Model(&models.Status{}).Where("id = ?", 50).UpdateColumn("local_object_uri", "https://social.example/notes/opted-out-remote-note").Error)

	signinDomain := "signin.example"
	makeAccount(t, conn, 6, "ada", func(a *models.Account) {
		a.Domain = &signinDomain
		a.RequireSigninToView = true
		a.Note = "signin-remote-note"
	})
	makeStatus(t, conn, 60, 6, models.StatusVisibilityPublic, "remote-signin-body")

	when := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	deletedDomain := "deleted.example"
	makeAccount(t, conn, 7, "gone", func(a *models.Account) {
		a.Domain = &deletedDomain
		a.DeletionRequestedAt = &when
		a.Note = "deleted-remote-note"
	})
	bannedDomain := "banned.example"
	makeAccount(t, conn, 8, "bea", func(a *models.Account) {
		a.Domain = &bannedDomain
		a.IsBan = true
		a.Note = "banned-remote-note"
	})

	sameEitherWay := []string{
		"/@alice",
		"/@alice/status/10",
		"/@alice/11",
		"/@alice/status/12",
		"/@alice/status/13",
		"/notes/local-public-note",
		"/notes/local-followers-note",
		"/@booster/status/20",
		"/notes/local-boost-note",
		"/@erin@remote.example/status/40",
		"/@erin@remote.example/status/41",
		"/@erin@remote.example/status/42",
		"/@erin@remote.example/status/43",
		"/@erin@remote.example/status/45",
		"/notes/remote-public-note",
		"/notes/remote-unlisted-note",
		"/notes/remote-followers-note",
		"/notes/remote-boost-note",
		"/@nora@optout.example",
		"/@nora@optout.example/status/50",
		"/notes/opted-out-remote-note",
		"/@ada@signin.example",
		"/@ada@signin.example/status/60",
		"/@gone@deleted.example",
		"/@bea@banned.example",
		"/login",
		"/settings",
		"/admin",
		"/@alice/followers",
		"/@erin@remote.example/following",
	}

	for _, mode := range []string{moderation.UGCLocal, moderation.UGCNone, moderation.UGCAll} {
		t.Run(mode, func(t *testing.T) {
			off := renderPaths(t, conn, mode, false)
			on := renderPaths(t, conn, mode, true)
			for _, path := range sameEitherWay {
				require.Equal(t, off[path], on[path], "switch must not change %s while visitor visibility is %s", path, mode)
			}
			profileOff := off["/@erin@remote.example"]
			profileOn := on["/@erin@remote.example"]
			require.Equal(t, 200, profileOff.code)
			require.Equal(t, "Erin (@erin@remote.example) - Example", profileOff.title)
			require.Contains(t, profileOff.html, `property="og:image" content="https://cdn.example/erin.png"`)
			require.Equal(t, profileOff.desc, profileOn.desc)
			require.Equal(t, profileOff.title, profileOn.title)
			require.Equal(t, documentBody(profileOff.html), documentBody(profileOn.html))

			switch mode {
			case moderation.UGCLocal:
				require.True(t, profileOff.noindex)
				require.Contains(t, profileOff.html, `name="robots" content="noindex"`)
				require.Equal(t, "Profile on Example.", profileOff.desc)
				require.NotContains(t, profileOff.html, "remote-profile-note")
				require.NotContains(t, profileOn.html, "remote-profile-note")
				require.False(t, profileOn.noindex)
				require.NotContains(t, profileOn.html, "noindex")
				require.Equal(t, stripRobots(profileOff.html), profileOn.html)
				require.NotContains(t, on["/@nora@optout.example"].html, "opted-out-remote-note")
				require.NotContains(t, on["/@ada@signin.example"].html, "signin-remote-note")
			case moderation.UGCNone:
				require.True(t, profileOff.noindex)
				require.True(t, profileOn.noindex)
				require.Equal(t, profileOff.html, profileOn.html)
				require.Equal(t, "Profile on Example.", profileOff.desc)
				require.NotContains(t, profileOn.html, "remote-profile-note")
				require.True(t, on["/@alice"].noindex)
				require.True(t, on["/@alice/status/10"].noindex)
				require.NotContains(t, on["/@alice/status/10"].html, "local-public-body")
				require.True(t, on["/@erin@remote.example/status/40"].noindex)
				require.NotContains(t, on["/@erin@remote.example/status/40"].html, "remote-public-body")
				require.True(t, on["/notes/remote-public-note"].noindex)
				require.Equal(t, on["/@erin@remote.example/status/40"].noindex, on["/notes/remote-public-note"].noindex)
				require.NotContains(t, on["/@nora@optout.example"].html, "opted-out-remote-note")
				require.NotContains(t, on["/@ada@signin.example"].html, "signin-remote-note")
			case moderation.UGCAll:
				require.False(t, profileOff.noindex)
				require.False(t, profileOn.noindex)
				require.Equal(t, profileOff.html, profileOn.html)
				require.Contains(t, profileOff.desc, "remote-profile-note")
			}

			if mode != moderation.UGCNone {
				post := on["/@erin@remote.example/status/40"]
				require.Equal(t, 200, post.code)
				require.False(t, post.noindex)
				require.Contains(t, post.desc, "remote-public-body")
				require.False(t, on["/@erin@remote.example/status/41"].noindex)
				require.Contains(t, on["/@erin@remote.example/status/41"].desc, "remote-unlisted-body")
				note := on["/notes/remote-public-note"]
				require.Equal(t, post.noindex, note.noindex)
				require.Equal(t, post.canonical, note.canonical)
				require.Contains(t, note.desc, "remote-public-body")
				unlistedNote := on["/notes/remote-unlisted-note"]
				require.False(t, unlistedNote.noindex)
				require.Equal(t, on["/@erin@remote.example/status/41"].canonical, unlistedNote.canonical)
				require.False(t, off["/@erin@remote.example/status/40"].noindex)
				require.False(t, on["/@alice"].noindex)
				require.Contains(t, on["/@alice"].desc, "local-profile-note")
			}

			require.Equal(t, 404, on["/@erin@remote.example/status/42"].code)
			require.True(t, on["/@erin@remote.example/status/42"].noindex)
			require.NotContains(t, on["/@erin@remote.example/status/42"].html, "remote-followers-body")
			require.Equal(t, 404, on["/@erin@remote.example/status/43"].code)
			require.True(t, on["/@erin@remote.example/status/43"].noindex)
			require.NotContains(t, on["/@erin@remote.example/status/43"].html, "remote-direct-body")
			require.Equal(t, 404, on["/notes/remote-followers-note"].code)
			require.True(t, on["/notes/remote-followers-note"].noindex)
			require.NotContains(t, on["/notes/remote-followers-note"].html, "remote-followers-body")

			require.Equal(t, 200, on["/@erin@remote.example/status/45"].code)
			require.True(t, on["/@erin@remote.example/status/45"].noindex)
			require.Contains(t, on["/@erin@remote.example/status/45"].html, `name="robots" content="noindex"`)
			require.True(t, on["/notes/remote-boost-note"].noindex)
			require.True(t, on["/@booster/status/20"].noindex)
			require.True(t, on["/notes/local-boost-note"].noindex)

			require.True(t, on["/@nora@optout.example"].noindex)
			require.Contains(t, on["/@nora@optout.example"].html, "noindex")
			require.True(t, on["/@nora@optout.example/status/50"].noindex)
			require.True(t, on["/notes/opted-out-remote-note"].noindex)
			require.Contains(t, on["/notes/opted-out-remote-note"].html, "noindex")

			require.True(t, on["/@ada@signin.example"].noindex)
			require.True(t, on["/@ada@signin.example/status/60"].noindex)
			require.NotContains(t, on["/@ada@signin.example/status/60"].html, "remote-signin-body")

			require.Equal(t, 404, on["/@gone@deleted.example"].code)
			require.True(t, on["/@gone@deleted.example"].noindex)
			require.NotContains(t, on["/@gone@deleted.example"].html, "deleted-remote-note")
			require.Equal(t, 404, on["/@bea@banned.example"].code)
			require.True(t, on["/@bea@banned.example"].noindex)
			require.NotContains(t, on["/@bea@banned.example"].html, "banned-remote-note")

			for _, path := range []string{"/login", "/settings", "/admin", "/@alice/followers", "/@erin@remote.example/following"} {
				require.Equal(t, 200, on[path].code, path)
				require.True(t, on[path].noindex, path)
			}
		})
	}

	withheld := moderation.SetForTesting(moderation.Snapshot{
		UGCVisibilityForVisitor: moderation.UGCLocal,
		IndexRemoteContent:      true,
		BlockedHosts:            []string{"blocked.example"},
	})
	defer withheld()
	blockedDomain := "blocked.example"
	makeAccount(t, conn, 9, "fay", func(a *models.Account) {
		a.Domain = &blockedDomain
		a.Note = "blocked-profile-note"
	})
	makeStatus(t, conn, 80, 9, models.StatusVisibilityPublic, "blocked-domain-body")
	blockedProfile := Resolve(conn, "/@fay@blocked.example")
	require.Equal(t, 404, blockedProfile.Code)
	require.True(t, blockedProfile.Meta.NoIndex)
	require.NotContains(t, string(Inject([]byte(shell), blockedProfile)), "blocked-profile-note")
	blockedPost := Resolve(conn, "/@fay@blocked.example/status/80")
	require.Equal(t, 200, blockedPost.Code)
	require.True(t, blockedPost.Meta.NoIndex)
	require.NotContains(t, string(Inject([]byte(shell), blockedPost)), "blocked-domain-body")

	originDomain := "mirror.example"
	makeAccount(t, conn, 10, "cleo", func(a *models.Account) {
		a.Domain = &originDomain
		a.OriginId = "https://blocked.example/users/cleo"
		a.Note = "origin-blocked-note"
		a.DisplayName = "Cleo"
	})
	makeStatus(t, conn, 90, 10, models.StatusVisibilityPublic, "origin-blocked-body")
	originProfile := Resolve(conn, "/@cleo@mirror.example")
	require.Equal(t, 200, originProfile.Code)
	require.True(t, originProfile.Meta.NoIndex)
	require.Equal(t, "Profile on Example.", originProfile.Meta.Description)
	require.NotContains(t, string(Inject([]byte(shell), originProfile)), "origin-blocked-note")
	originPost := Resolve(conn, "/@cleo@mirror.example/status/90")
	require.Equal(t, 200, originPost.Code)
	require.True(t, originPost.Meta.NoIndex)
	require.NotContains(t, originPost.Meta.Description, "origin-blocked-body")

	resetSitemap(t)
	_, err := Refresh(context.Background(), true)
	require.NoError(t, err)
	xml := AllSitemapXML()
	require.NotContains(t, xml, "@erin")
	require.NotContains(t, xml, "@nora")
	require.NotContains(t, xml, "@cleo")
	require.NotContains(t, xml, "remote.example")
	require.Contains(t, xml, "https://social.example/@alice")
}

type renderedDoc struct {
	code      int
	noindex   bool
	title     string
	desc      string
	canonical string
	html      string
}

func renderPaths(t *testing.T, conn *gorm.DB, mode string, indexRemote bool) map[string]renderedDoc {
	t.Helper()
	restore := moderation.SetForTesting(moderation.Snapshot{
		UGCVisibilityForVisitor: mode,
		IndexRemoteContent:      indexRemote,
	})
	defer restore()
	paths := []string{
		"/@alice",
		"/@alice/status/10",
		"/@alice/11",
		"/@alice/status/12",
		"/@alice/status/13",
		"/notes/local-public-note",
		"/notes/local-followers-note",
		"/@booster/status/20",
		"/notes/local-boost-note",
		"/@erin@remote.example",
		"/@erin@remote.example/status/40",
		"/@erin@remote.example/status/41",
		"/@erin@remote.example/status/42",
		"/@erin@remote.example/status/43",
		"/@erin@remote.example/status/45",
		"/notes/remote-public-note",
		"/notes/remote-unlisted-note",
		"/notes/remote-followers-note",
		"/notes/remote-boost-note",
		"/@nora@optout.example",
		"/@nora@optout.example/status/50",
		"/notes/opted-out-remote-note",
		"/@ada@signin.example",
		"/@ada@signin.example/status/60",
		"/@gone@deleted.example",
		"/@bea@banned.example",
		"/login",
		"/settings",
		"/admin",
		"/@alice/followers",
		"/@erin@remote.example/following",
	}
	out := make(map[string]renderedDoc, len(paths))
	for _, path := range paths {
		doc := Resolve(conn, path)
		out[path] = renderedDoc{
			code:      doc.Code,
			noindex:   doc.Meta.NoIndex,
			title:     doc.Meta.Title,
			desc:      doc.Meta.Description,
			canonical: doc.Meta.Canonical,
			html:      string(Inject([]byte(shell), doc)),
		}
	}
	return out
}

func documentBody(html string) string {
	if i := strings.Index(html, "<body>"); i >= 0 {
		return html[i:]
	}
	return html
}

func stripRobots(html string) string {
	return strings.ReplaceAll(html, "<meta name=\"robots\" content=\"noindex\" />\n    ", "")
}
