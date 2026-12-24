package seo

import (
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/kasuganosora/community/htmlsafe"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"github.com/kasuganosora/community/systemsettings"
	"gorm.io/gorm"
)

// Resolve decides the status code and <head> for a frontend path.
//
// Profiles, tags, and posts a guest can actually open are indexable when
// they are not private: public and unlisted posts, local accounts, and
// remote accounts mirrored here. A separate admin switch may also allow a
// non-private remote mirror profile to be indexed while visitor visibility
// stays "local"; that switch does not reveal the page to logged-out
// visitors. Followers-only and direct posts, boosts, sign-in-only content,
// the sign-in wall when visitor visibility is "none", banned or deleted
// accounts, suspended domains, an account's own noindex opt-out, and
// signed-in surfaces (login, settings, admin) stay out of the index.
// Missing profiles, tags, and posts are a real HTTP 404 (not a 200 shell
// that search engines treat as a soft 404). A nil database keeps the
// previous shell for entity URLs so the process can still boot.
func Resolve(conn *gorm.DB, requestPath string) Document {
	p := cleanPath(requestPath)
	site := siteName()
	base := strings.TrimRight(systemsettings.GetBaseURL(), "/")
	kind, arg := classify(p)
	switch kind {
	case routeHome:
		return homeDoc(base, site)
	case routeAbout:
		return aboutDoc(base, site)
	case routeExplore:
		return pageDoc(base, site, "/explore", "Explore", "Public posts on "+site+".", "website", false)
	case routeTopics:
		return pageDoc(base, site, "/explore/topics", "Topics", "Hashtags people are posting about on "+site+".", "website", false)
	case routeAnnouncements:
		return pageDoc(base, site, "/announcements", "Announcements", "Announcements from "+site+".", "website", false)
	case routeExploreAlias:
		return pageDoc(base, site, "/explore", "Explore", "Public posts on "+site+".", "website", false)
	case routePrivate:
		return Document{Code: 200, Meta: Meta{Title: site, SiteName: site, NoIndex: true}}
	case routeBare:
		return Document{Code: 200}
	case routeNotFound:
		return notFound(site)
	case routeTag:
		if conn == nil {
			return Document{Code: 200}
		}
		return resolveTag(conn, base, site, arg.name)
	case routeProfile:
		if conn == nil {
			return Document{Code: 200}
		}
		return resolveProfile(conn, base, site, arg.acct)
	case routeStatus:
		if conn == nil {
			return Document{Code: 200}
		}
		return resolveStatus(conn, base, site, arg.acct, arg.id)
	case routeNote:
		if conn == nil {
			return Document{Code: 200}
		}
		return resolveNote(conn, base, site, arg.name)
	case routeCollection:
		if conn == nil {
			return Document{Code: 200}
		}
		return resolveCollection(conn, base, site, arg.acct, arg.collection)
	case routeUserDirectory:
		return resolveUserDirectory(base, site)
	case routeProfileArchive:
		if conn == nil {
			return Document{Code: 200}
		}
		return resolveProfileArchive(conn, base, site, arg.acct)
	case routeTagArchive:
		if conn == nil {
			return Document{Code: 200}
		}
		return resolveTagArchive(conn, base, site, arg.name)
	default:
		return notFound(site)
	}
}

type routeKind int

const (
	routeNotFound routeKind = iota
	routeHome
	routeAbout
	routeExplore
	routeTopics
	routeAnnouncements
	routeExploreAlias
	routePrivate
	routeBare
	routeTag
	routeProfile
	routeStatus
	routeNote
	routeCollection
	routeUserDirectory
	routeProfileArchive
	routeTagArchive
)

type routeArg struct {
	name       string
	acct       string
	id         uint64
	collection string
}

func classify(p string) (routeKind, routeArg) {
	switch p {
	case "/archive/users":
		return routeUserDirectory, routeArg{}
	case "/":
		return routeHome, routeArg{}
	case "/about":
		return routeAbout, routeArg{}
	case "/explore":
		return routeExplore, routeArg{}
	case "/explore/topics":
		return routeTopics, routeArg{}
	case "/announcements":
		return routeAnnouncements, routeArg{}
	case "/public", "/public/local", "/federated", "/timeline/public":
		return routeExploreAlias, routeArg{}
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return routeNotFound, routeArg{}
	}
	switch parts[0] {
	case "admin", "settings", "login", "register", "notifications", "messages", "bookmarks", "bookmark_folders", "history", "lists", "search", "appeal", "groups":
		return routePrivate, routeArg{}
	case "notes":
		// ActivityPub owns /notes/:id and redirects browsers to the post.
		// If the shell is still asked for one, follow that post instead of
		// answering 404 for an id this process has not stored.
		if len(parts) == 2 && parts[1] != "" {
			return routeNote, routeArg{name: parts[1]}
		}
		return routePrivate, routeArg{}
	case "tags":
		if len(parts) == 3 && parts[2] == "archive" && strings.Trim(parts[1], "#") != "" {
			return routeTagArchive, routeArg{name: strings.TrimPrefix(parts[1], "#")}
		}
		if len(parts) != 2 || strings.Trim(parts[1], "#") == "" {
			return routeNotFound, routeArg{}
		}
		return routeTag, routeArg{name: strings.TrimPrefix(parts[1], "#")}
	}
	if !strings.HasPrefix(parts[0], "@") {
		return routeNotFound, routeArg{}
	}
	acct := strings.TrimPrefix(parts[0], "@")
	switch len(parts) {
	case 1:
		return routeProfile, routeArg{acct: acct}
	case 2:
		if parts[1] == "followers" || parts[1] == "following" {
			return routeCollection, routeArg{acct: acct, collection: parts[1]}
		}
		if parts[1] == "archive" {
			return routeProfileArchive, routeArg{acct: acct}
		}
		if id, ok := parseID(parts[1]); ok {
			return routeStatus, routeArg{acct: acct, id: id}
		}
	case 3:
		if parts[1] == "status" {
			if id, ok := parseID(parts[2]); ok {
				return routeStatus, routeArg{acct: acct, id: id}
			}
		}
	}
	return routeNotFound, routeArg{}
}

func cleanPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	cleaned := p
	if c := strings.TrimSuffix(p, "/"); c != "" {
		cleaned = c
	}
	// path.Clean would rewrite "@" routes; only drop a trailing slash and
	// collapse duplicate slashes.
	for strings.Contains(cleaned, "//") {
		cleaned = strings.ReplaceAll(cleaned, "//", "/")
	}
	if cleaned == "" {
		return "/"
	}
	return cleaned
}

func parseID(s string) (uint64, bool) {
	id, err := strconv.ParseUint(s, 10, 64)
	if err != nil || id == 0 {
		return 0, false
	}
	return id, true
}

func siteName() string {
	name := strings.TrimSpace(systemsettings.GetString(systemsettings.KeyTitle, ""))
	if name == "" {
		return "Community"
	}
	return name
}

func siteBlurb() string {
	return strings.TrimSpace(systemsettings.GetString(systemsettings.KeyDescription, ""))
}

func homeDoc(base, site string) Document {
	return Document{Code: 200, Meta: Meta{
		Title:       site,
		Description: withDiscovery(siteBlurb(), homeDiscovery),
		Keywords:    siteKeywords,
		Canonical:   base + "/",
		Type:        "website",
		Image:       siteImage(base),
		SiteName:    site,
	}}
}

func aboutDoc(base, site string) Document {
	return Document{Code: 200, Meta: Meta{
		Title:       "About - " + site,
		Description: withDiscovery(siteBlurb(), aboutDiscovery),
		Keywords:    siteKeywords,
		Canonical:   base + "/about",
		Type:        "website",
		Image:       siteImage(base),
		SiteName:    site,
	}}
}

func pageDoc(base, site, path, title, description, kind string, noindex bool) Document {
	return Document{Code: 200, Meta: Meta{
		Title:       title + " - " + site,
		Description: description,
		Canonical:   base + path,
		Type:        kind,
		Image:       siteImage(base),
		SiteName:    site,
		NoIndex:     noindex,
	}}
}

func notFound(site string) Document {
	return Document{Code: 404, Meta: Meta{
		Title:    "Page not found - " + site,
		SiteName: site,
		NoIndex:  true,
	}}
}

func siteImage(base string) string {
	b := systemsettings.GetBranding()
	for _, raw := range []string{b.BannerURL, b.IconURL, b.App512IconURL} {
		if abs := absoluteResource(base, raw); abs != "" {
			return abs
		}
	}
	return ""
}

func absoluteResource(base, raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
		return raw
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return strings.TrimRight(base, "/") + raw
	}
	return ""
}

func resolveTag(conn *gorm.DB, base, site, name string) Document {
	tag, err := models.FindTagByName(conn, name)
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && tag.StatusCount == 0) {
		return notFound(site)
	}
	if err != nil {
		return Document{Code: 200}
	}
	meta := Meta{
		Title:       "#" + tag.Name + " - " + site,
		Description: "Public posts tagged #" + tag.Name + " on " + site + ".",
		Canonical:   base + "/tags/" + url.PathEscape(tag.Name),
		Type:        "website",
		SiteName:    site,
	}
	// Hidden tags and visitor-blocked timelines stay out of the index.
	// Ordinary public tags do not get noindex: they are listed in the sitemap.
	if moderation.Current().IsHiddenTag(tag.Name) || moderation.Current().UGCVisibilityForVisitor == moderation.UGCNone {
		meta.NoIndex = true
		meta.Description = "Posts tagged #" + tag.Name + "."
	}
	return Document{Code: 200, Meta: meta}
}

func resolveProfile(conn *gorm.DB, base, site, acct string) Document {
	account, missing, err := findAccount(conn, acct)
	if err != nil {
		return Document{Code: 200}
	}
	if missing {
		return notFound(site)
	}
	domain := ""
	if account.Domain != nil {
		domain = *account.Domain
	}
	blocked, _, err := models.NodeSuspension(conn, domain)
	if err != nil {
		return Document{Code: 200}
	}
	// The acct domain is already withheld from lookup. The HTML document
	// follows that: no cached biography, same 404 as a suspended account.
	if blocked {
		return notFound(site)
	}
	doc := profileDoc(base, site, account)
	originBlocked, _, err := models.NodeSuspension(conn, models.AccountOriginHost(account))
	if err != nil {
		return Document{Code: 200}
	}
	if originBlocked && !strings.EqualFold(models.AccountOriginHost(account), domain) {
		// Status stays 200. Drop the cached biography without naming the block.
		doc.Meta.Description = "Profile on " + site + "."
		doc.Meta.Image = ""
		doc.Meta.NoIndex = true
	}
	return doc
}

func profileDoc(base, site string, account *models.Account) Document {
	name := strings.TrimSpace(account.DisplayName)
	if name == "" {
		name = account.Username
	}
	handle := "@" + account.Username
	if account.Domain != nil && *account.Domain != "" {
		handle += "@" + *account.Domain
	}
	meta := Meta{
		Title:     name + " (" + handle + ") - " + site,
		Canonical: base + profilePath(account),
		Type:      "profile",
		Image:     absoluteResource(base, first(account.Header, account.Avatar)),
		SiteName:  site,
	}
	meta.Description = profileDescription(site, name, account)
	meta.NoIndex = !profileIndexable(account)
	return Document{Code: 200, Meta: meta}
}

func profileDescription(site, name string, account *models.Account) string {
	if !guestCanSee(account) {
		return "Profile on " + site + "."
	}
	if note := excerpt(plainNote(account), 200); note != "" {
		return note
	}
	return "Posts by " + name + " on " + site + "."
}

func plainNote(account *models.Account) string {
	if account.IsLocal() && account.ImportedNoteHTML == "" {
		return account.Note
	}
	return htmlsafe.PlainText(htmlsafe.Sanitize(account.Note))
}

// profileIndexable reports whether a profile may be indexed.
// Local and remote mirrors use the same guest-visibility rule. The
// remote-indexing switch is the only exception: a non-private remote mirror
// may drop noindex while visitor visibility stays "local". The sitemap still
// lists local profiles only. An account's own NoIndex opt-out, a sign-in
// requirement, a ban, or a deletion request keeps the page out. The switch
// never overrides those, and it never opens the "none" sign-in wall.
func profileIndexable(account *models.Account) bool {
	if account == nil || account.IsBan || account.DeletionRequestedAt != nil || account.NoIndex || account.RequireSigninToView {
		return false
	}
	if guestCanSee(account) {
		return true
	}
	return remoteMirrorIndexable(account)
}

// remoteMirrorIndexable reports that this remote mirror may be indexed even
// though a logged-out visitor cannot see it. Visitor visibility "none" stays
// a sign-in wall. A local account is never indexed by this switch.
func remoteMirrorIndexable(account *models.Account) bool {
	if account == nil || account.IsLocal() {
		return false
	}
	policy := moderation.Current()
	return policy.IndexRemoteContent && policy.UGCVisibilityForVisitor == moderation.UGCLocal
}

func guestCanSee(account *models.Account) bool {
	host := ""
	if account != nil && account.Domain != nil {
		host = *account.Domain
	}
	return moderation.Current().GuestCanSee(host)
}

func profilePath(account *models.Account) string {
	if account.Domain != nil && *account.Domain != "" {
		return "/@" + url.PathEscape(account.Username) + "@" + url.PathEscape(*account.Domain)
	}
	return "/@" + url.PathEscape(account.Username)
}

func resolveCollection(conn *gorm.DB, base, site, acct, kind string) Document {
	account, missing, err := findAccount(conn, acct)
	if err != nil {
		return Document{Code: 200}
	}
	if missing {
		return notFound(site)
	}
	label := "Followers"
	if kind == "following" {
		label = "Following"
	}
	return Document{Code: 200, Meta: Meta{
		Title:     label + " - " + site,
		Canonical: base + profilePath(account) + "/" + kind,
		Type:      "website",
		SiteName:  site,
		NoIndex:   true,
	}}
}

func resolveStatus(conn *gorm.DB, base, site, acct string, id uint64) Document {
	account, missing, err := findAccount(conn, acct)
	if err != nil {
		return Document{Code: 200}
	}
	if missing {
		return notFound(site)
	}
	var status models.Status
	err = conn.Preload("Account").Preload("Content").Preload("Attachments").
		Where("id = ? AND account_id = ? AND deleted_at IS NULL AND scheduled_at IS NULL", id, account.Id).
		First(&status).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return notFound(site)
	}
	if err != nil {
		return Document{Code: 200}
	}
	if status.Account == nil {
		status.Account = account
	}
	shown := &status
	if status.ReblogId != nil && *status.ReblogId > 0 {
		var original models.Status
		err = conn.Preload("Account").Preload("Content").Preload("Attachments").
			Where("id = ? AND deleted_at IS NULL AND scheduled_at IS NULL", *status.ReblogId).
			First(&original).Error
		if err != nil {
			return notFound(site)
		}
		if original.Account == nil || original.Account.IsBan || original.Account.DeletionRequestedAt != nil ||
			original.Visibility == models.StatusVisibilityPrivate || original.Visibility == models.StatusVisibilityDirect {
			return notFound(site)
		}
		shown = &original
	}
	if status.Visibility == models.StatusVisibilityPrivate || status.Visibility == models.StatusVisibilityDirect {
		return notFound(site)
	}
	conceal, err := authorWithheld(conn, account)
	if err != nil {
		return Document{Code: 200}
	}
	if shown.Account != nil && shown.Account.Id != account.Id {
		shownConceal, shownErr := authorWithheld(conn, shown.Account)
		if shownErr != nil {
			return Document{Code: 200}
		}
		conceal = conceal || shownConceal
	}
	return statusDoc(base, site, &status, shown, conceal)
}

// authorWithheld reports that the public head must not quote this author.
// A suspended acct domain, or a suspension that covers only the cached actor
// host, is the same withholding the profile document already applies. The
// status URL stays HTTP 200 so a signed-in viewer can still open the shell.
func authorWithheld(conn *gorm.DB, account *models.Account) (bool, error) {
	if account == nil {
		return false, nil
	}
	domain := ""
	if account.Domain != nil {
		domain = *account.Domain
	}
	blocked, _, err := models.NodeSuspension(conn, domain)
	if err != nil || blocked {
		return blocked, err
	}
	origin := models.AccountOriginHost(account)
	originBlocked, _, err := models.NodeSuspension(conn, origin)
	if err != nil || !originBlocked || strings.EqualFold(origin, domain) {
		return false, err
	}
	return true, nil
}

// resolveNote applies the target post's indexability to a /notes/:id alias.
// An id this server has not stored stays HTTP 200: ActivityPub owns the
// path, and a 404 shell would claim the post is missing.
func resolveNote(conn *gorm.DB, base, site, id string) Document {
	if id == "" || strings.ContainsAny(id, " /?#") {
		return noteUnresolved(site)
	}
	var status models.Status
	err := conn.Preload("Account").
		Where("local_object_uri = ? AND deleted_at IS NULL AND scheduled_at IS NULL", base+"/notes/"+id).
		First(&status).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return noteUnresolved(site)
	}
	if err != nil || status.Account == nil {
		return Document{Code: 200}
	}
	acct := status.Account.Username
	if status.Account.Domain != nil && *status.Account.Domain != "" {
		acct += "@" + *status.Account.Domain
	}
	return resolveStatus(conn, base, site, acct, status.Id)
}

func noteUnresolved(site string) Document {
	return Document{Code: 200, Meta: Meta{
		Title:    site,
		SiteName: site,
		NoIndex:  true,
	}}
}

func statusDoc(base, site string, requested, shown *models.Status, conceal bool) Document {
	author := shown.Account
	if author == nil {
		author = requested.Account
	}
	name := "Post"
	if author != nil && strings.TrimSpace(author.DisplayName) != "" {
		name = strings.TrimSpace(author.DisplayName)
	} else if author != nil {
		name = author.Username
	}
	canonical := base + profilePath(requested.Account) + "/status/" + strconv.FormatUint(requested.Id, 10)
	if requested.ReblogId != nil && shown.Account != nil && shown.Account.Domain == nil && shown.Visibility == models.StatusVisibilityPublic {
		canonical = base + profilePath(shown.Account) + "/status/" + strconv.FormatUint(shown.Id, 10)
	}
	if remote := remoteWebURL(shown); remote != "" && (shown.Account == nil || shown.Account.Domain != nil) {
		canonical = remote
	}
	meta := Meta{
		Title:     statusTitle(name, "", site),
		Canonical: canonical,
		Type:      "article",
		SiteName:  site,
		NoIndex:   conceal || !statusIndexable(requested, shown),
	}
	if conceal {
		meta.Description = "Post on " + site + "."
	} else if !statusTextHidden(requested, shown) {
		text := excerpt(statusPlain(shown), 200)
		meta.Description = text
		meta.Title = statusTitle(name, text, site)
		if !shown.Sensitive {
			meta.Image = statusImage(base, shown)
		}
	} else {
		meta.Description = "This post is only visible after signing in."
	}
	if meta.Image == "" && author != nil && !conceal && statusIndexable(requested, shown) {
		meta.Image = absoluteResource(base, first(author.Avatar, author.Header))
	}
	return Document{Code: 200, Meta: meta}
}

func statusTitle(name, text, site string) string {
	text = excerpt(text, 80)
	if text == "" {
		return name + " - " + site
	}
	return name + ": " + text + " - " + site
}

func statusPlain(status *models.Status) string {
	if cw := strings.TrimSpace(status.SpoilerTextPlain()); cw != "" || status.Sensitive {
		if cw == "" {
			return "Sensitive content"
		}
		return cw
	}
	rendered := status.ContentHTML(htmlsafe.RenderOptions{})
	if strings.TrimSpace(rendered) == "" {
		return status.Content.Content
	}
	return htmlsafe.PlainText(rendered)
}

func statusTextHidden(requested, shown *models.Status) bool {
	if requested.Account != nil && requested.Account.RequireSigninToView {
		return true
	}
	if shown.Account != nil && shown.Account.RequireSigninToView {
		return true
	}
	// "none" hides every post from logged-out visitors. "local" still serves
	// a remote post permalink, so that page is not treated as a sign-in wall.
	return moderation.Current().UGCVisibilityForVisitor == moderation.UGCNone
}

func indexableVisibility(v uint8) bool {
	return v == models.StatusVisibilityPublic || v == models.StatusVisibilityUnlisted
}

func statusIndexable(requested, shown *models.Status) bool {
	if statusTextHidden(requested, shown) {
		return false
	}
	if !indexableVisibility(requested.Visibility) || !indexableVisibility(shown.Visibility) {
		return false
	}
	// A boost repeats the original. The original's own page carries the index.
	if requested.ReblogId != nil && *requested.ReblogId > 0 {
		return false
	}
	author := shown.Account
	if author == nil {
		author = requested.Account
	}
	if author == nil || author.NoIndex || author.IsBan || author.DeletionRequestedAt != nil {
		return false
	}
	return true
}

func statusImage(base string, status *models.Status) string {
	for _, media := range status.Attachments {
		if media == nil || media.Sensitive || media.Type != models.MediaTypeImage || media.FilePath == "" || media.FileName == "" {
			continue
		}
		return base + "/media/" + strconv.FormatUint(media.Id, 10) + "/" + url.PathEscape(media.FileName)
	}
	return ""
}

func remoteWebURL(status *models.Status) string {
	if status.OriginUrl != nil {
		if abs := httpURL(*status.OriginUrl); abs != "" {
			return abs
		}
	}
	return ""
}

func httpURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return u.String()
}

func findAccount(conn *gorm.DB, raw string) (*models.Account, bool, error) {
	username, domain := splitAcct(raw)
	if username == "" || strings.ContainsAny(username, " /?#") {
		return nil, true, nil
	}
	var account models.Account
	err := models.WhereAcct(conn.Model(&models.Account{}), username, domain, false).Order("accounts.id ASC").First(&account).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	// A local login ban (users.is_ban) is the same public unavailability as
	// accounts.is_ban: the HTML document is a 404 with no biography.
	suspended, suspendErr := models.AccountSuspended(conn, &account)
	if suspendErr != nil {
		return nil, false, suspendErr
	}
	if suspended || account.DeletionRequestedAt != nil {
		return nil, true, nil
	}
	return &account, false, nil
}

func resolveUserDirectory(base, site string) Document {
	if visitorUGCClosed() {
		return notFound(site)
	}
	return Document{Code: 200, Meta: Meta{
		Title:     "Public users - " + site,
		Canonical: base + "/archive/users",
		Type:      "website",
		SiteName:  site,
		NoIndex:   true,
		Follow:    true,
	}}
}

func resolveProfileArchive(conn *gorm.DB, base, site, acct string) Document {
	account, missing, err := findAccount(conn, acct)
	if err != nil {
		return Document{Code: 200}
	}
	if missing || !ArchiveAccountEligible(conn, account) {
		return notFound(site)
	}
	return Document{Code: 200, Meta: Meta{
		Title:     "Archive - @" + account.Username + " - " + site,
		Canonical: base + profilePath(account) + "/archive",
		Type:      "website",
		SiteName:  site,
		NoIndex:   true,
		Follow:    true,
	}}
}

func resolveTagArchive(conn *gorm.DB, base, site, name string) Document {
	if visitorUGCClosed() {
		return notFound(site)
	}
	tag, err := models.FindTagByName(conn, name)
	if err != nil || tag.StatusCount == 0 || moderation.Current().IsHiddenTag(tag.Name) {
		return notFound(site)
	}
	return Document{Code: 200, Meta: Meta{
		Title:     "#" + tag.Name + " archive - " + site,
		Canonical: base + "/tags/" + url.PathEscape(tag.Name) + "/archive",
		Type:      "website",
		SiteName:  site,
		NoIndex:   true,
		Follow:    true,
	}}
}

func splitAcct(raw string) (username, domain string) {
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "@"))
	username, domain, ok := strings.Cut(raw, "@")
	if !ok {
		return raw, ""
	}
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" || domain == strings.ToLower(systemsettings.GetDomain()) {
		return username, ""
	}
	return username, domain
}
