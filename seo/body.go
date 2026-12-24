package seo

import (
	"html"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kasuganosora/community/defaultavatar"
	"github.com/kasuganosora/community/htmlsafe"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"github.com/kasuganosora/community/systemsettings"
	xhtml "golang.org/x/net/html"
	"gorm.io/gorm"
)

const (
	defaultArchivePageSize = 40
	maxArchivePageSize     = 80
	threadAncestorLimit    = 40
	threadDescendantLimit  = 60
	profilePreviewLimit    = 20
)

var (
	archivePageSize = defaultArchivePageSize
	shortcodeRe     = regexp.MustCompile(`:([a-zA-Z0-9_]+):`)
)

// RenderSPABody returns the progressive HTML placed inside #app.
func RenderSPABody(conn *gorm.DB, requestPath, rawQuery string) string {
	if conn == nil || visitorUGCClosed() {
		return ""
	}
	p := cleanPath(requestPath)
	kind, arg := classify(p)
	switch kind {
	case routeHome, routeExplore, routeExploreAlias:
		return renderHomeBody(conn)
	case routeProfile:
		return renderProfileBody(conn, arg.acct, false)
	case routeStatus:
		return renderStatusBody(conn, arg.acct, arg.id, false)
	case routeTag:
		return renderTagBody(conn, arg.name, false)
	default:
		return ""
	}
}

// RenderSnapshot returns a self-contained JS-free document for archive.org.
func RenderSnapshot(conn *gorm.DB, requestPath, rawQuery string) string {
	_, page := FinalizeSnapshot(conn, Resolve(conn, requestPath), requestPath, rawQuery)
	return page
}

// FinalizeSnapshot renders the archive.org document and returns the Document
// after privacy stripping so callers can set cache headers from the same meta.
func FinalizeSnapshot(conn *gorm.DB, doc Document, requestPath, rawQuery string) (Document, string) {
	p := cleanPath(requestPath)
	var body string
	if conn != nil && !visitorUGCClosed() {
		kind, arg := classify(p)
		switch kind {
		case routeHome, routeExplore, routeExploreAlias, routeAbout:
			body = renderHomeBody(conn)
		case routeProfile:
			body = renderProfileBody(conn, arg.acct, true)
		case routeStatus:
			body = renderStatusBody(conn, arg.acct, arg.id, true)
		case routeTag:
			body = renderTagBody(conn, arg.name, true)
		case routeUserDirectory, routeProfileArchive, routeTagArchive:
			return doc, RenderArchive(conn, p, rawQuery)
		}
	}
	if body == "" && (classifyKind(p) == routeProfile || classifyKind(p) == routeStatus) {
		doc.Meta.Title = siteName()
		doc.Meta.Description = "Post on " + siteName() + "."
		if classifyKind(p) == routeProfile {
			doc.Meta.Description = "Profile on " + siteName() + "."
		}
		doc.Meta.NoIndex = true
		doc.Meta.Image = ""
	}
	return doc, wrapSnapshot(doc, body)
}

// ArchiveHTMLCacheControl chooses cache headers for an archive.org snapshot.
func ArchiveHTMLCacheControl(doc Document, preview bool) string {
	if preview || doc.Code != 200 || doc.Meta.NoIndex {
		return "no-store"
	}
	return "public, max-age=300"
}

func classifyKind(p string) routeKind {
	kind, _ := classify(p)
	return kind
}

// RenderArchive returns a standalone HTML archive or directory page.
func RenderArchive(conn *gorm.DB, requestPath, rawQuery string) string {
	p := cleanPath(requestPath)
	doc := Resolve(conn, p)
	q, _ := url.ParseQuery(rawQuery)
	maxID, _ := strconv.ParseUint(q.Get("max_id"), 10, 64)
	var body string
	if conn != nil && doc.Code == 200 {
		kind, arg := classify(p)
		switch kind {
		case routeUserDirectory:
			body = renderUserDirectory(conn, maxID)
		case routeProfileArchive:
			body = renderProfileArchive(conn, arg.acct, maxID)
		case routeTagArchive:
			body = renderTagArchive(conn, arg.name, maxID)
		}
	}
	return wrapSnapshot(doc, body)
}

func wrapSnapshot(doc Document, body string) string {
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html lang=\"en\"><head><meta charset=\"utf-8\">")
	if doc.Meta.Title != "" {
		b.WriteString("<title>" + html.EscapeString(doc.Meta.Title) + "</title>")
	}
	b.WriteString(renderMeta(doc.Meta))
	b.WriteString(`<style>body{font-family:sans-serif;line-height:1.45;max-width:46rem;margin:1.5rem auto;padding:0 1rem;color:#111}img,video{max-width:100%;height:auto}nav,footer{margin:1rem 0}article,section{margin:1rem 0}time{color:#555}</style>`)
	b.WriteString("</head><body>")
	b.WriteString(snapshotChrome())
	if doc.Code == 404 {
		b.WriteString("<p>Page not found.</p>")
	} else {
		b.WriteString(body)
	}
	b.WriteString(snapshotFooter())
	b.WriteString("</body></html>")
	return b.String()
}

func snapshotChrome() string {
	return `<header><nav><a href="/">Home</a> · <a href="/archive/users">Public users</a> · <a href="/about">About</a> · <a href="/explore">Explore</a></nav></header>`
}

func snapshotFooter() string {
	return `<footer><nav><a href="/archive/users">Public users</a> · <a href="/">Home</a></nav></footer>`
}

func renderHomeBody(conn *gorm.DB) string {
	var b strings.Builder
	b.WriteString(`<main><p><a href="/archive/users">Browse public users</a></p>`)
	posts := listEligibleStatuses(conn, 0, 0, "", 10)
	b.WriteString(renderStatusList(posts))
	b.WriteString("</main>")
	return b.String()
}

func renderProfileBody(conn *gorm.DB, acct string, rich bool) string {
	account, missing, err := findAccount(conn, acct)
	if err != nil || missing || !ArchiveAccountEligible(conn, account) {
		return ""
	}
	_ = conn.Preload("Extra").Preload("Emojis").First(account, account.Id).Error
	var b strings.Builder
	b.WriteString("<article class=\"profile\">")
	if rich {
		if src := headerSrc(account); src != "" {
			b.WriteString(`<img src="` + html.EscapeString(src) + `" alt="">`)
		}
		if src := avatarSrc(account); src != "" {
			b.WriteString(`<img src="` + html.EscapeString(src) + `" alt="` + html.EscapeString(displayName(account)) + `">`)
		}
	} else if src := avatarSrc(account); src != "" {
		b.WriteString(`<img src="` + html.EscapeString(src) + `" alt="` + html.EscapeString(displayName(account)) + `">`)
	}
	b.WriteString("<h1>" + html.EscapeString(displayName(account)) + "</h1>")
	b.WriteString("<p>@" + html.EscapeString(account.Username) + "</p>")
	if rich && account.CreatedAt != nil {
		b.WriteString(`<p>Joined <time datetime="` + account.CreatedAt.UTC().Format(time.RFC3339) + `">` + html.EscapeString(account.CreatedAt.UTC().Format("2006-01-02")) + `</time></p>`)
	}
	if rich && account.Extra != nil {
		b.WriteString("<p>Posts " + strconv.Itoa(account.Extra.StatusesCount) + " · Followers " + strconv.Itoa(account.Extra.FollowersCount) + " · Following " + strconv.Itoa(account.Extra.FollowingCount) + "</p>")
	}
	note := account.NoteHTML(htmlsafe.OptionsForBaseURL(systemsettings.GetBaseURL()))
	if rich {
		note = injectEmojis(note, account.Emojis)
	} else {
		note = htmlsafe.PlainText(note)
		note = html.EscapeString(note)
	}
	if strings.TrimSpace(note) != "" {
		b.WriteString(`<div class="bio">` + note + `</div>`)
	}
	if rich && account.Extra != nil && len(account.Extra.Fields) > 0 {
		b.WriteString("<dl>")
		for _, field := range account.Extra.Fields {
			b.WriteString("<dt>" + html.EscapeString(field.Name) + "</dt><dd>")
			b.WriteString(fieldValueHTML(field.Val))
			if field.VerifiedAt != nil {
				b.WriteString(" (verified)")
			}
			b.WriteString("</dd>")
		}
		b.WriteString("</dl>")
	}
	if rich {
		pinned := listPinnedStatuses(conn, account)
		if len(pinned) > 0 {
			b.WriteString("<section><h2>Pinned</h2>")
			b.WriteString(renderStatusList(pinned))
			b.WriteString("</section>")
		}
	}
	posts := listEligibleStatuses(conn, account.Id, 0, "", profilePreviewLimit)
	b.WriteString("<section><h2>Posts</h2>")
	b.WriteString(renderStatusList(posts))
	b.WriteString(`<p><a href="` + html.EscapeString(profilePath(account)+"/archive") + `">Archive</a></p></section></article>`)
	return b.String()
}

func renderStatusBody(conn *gorm.DB, acct string, id uint64, rich bool) string {
	account, missing, err := findAccount(conn, acct)
	if err != nil || missing {
		return ""
	}
	status, ok := loadStatus(conn, account.Id, id)
	if !ok || !ArchiveStatusEligible(conn, status, account) {
		return ""
	}
	return renderOneStatus(conn, status, rich, rich, false)
}

func renderTagBody(conn *gorm.DB, name string, rich bool) string {
	tag, err := models.FindTagByName(conn, name)
	if err != nil || moderation.Current().IsHiddenTag(tag.Name) {
		return ""
	}
	posts := listEligibleStatuses(conn, 0, tag.Id, "", profilePreviewLimit)
	var b strings.Builder
	b.WriteString("<section><h1>#" + html.EscapeString(tag.Name) + "</h1>")
	b.WriteString(renderStatusList(posts))
	b.WriteString(`<p><a href="/tags/` + html.EscapeString(url.PathEscape(tag.Name)) + `/archive">Archive</a></p></section>`)
	_ = rich
	return b.String()
}

func renderUserDirectory(conn *gorm.DB, maxID uint64) string {
	limit := archivePageSize
	if limit <= 0 || limit > maxArchivePageSize {
		limit = defaultArchivePageSize
	}
	accounts := listEligibleAccounts(conn, maxID, limit+1)
	hasMore := len(accounts) > limit
	if hasMore {
		accounts = accounts[:limit]
	}
	var b strings.Builder
	b.WriteString("<main><h1>Public users</h1><ol>")
	for _, account := range accounts {
		path := profilePath(account)
		b.WriteString(`<li><a href="` + html.EscapeString(path) + `">` + html.EscapeString(displayName(account)) + `</a> · <a href="` + html.EscapeString(path+"/archive") + `">Archive</a></li>`)
	}
	b.WriteString("</ol>")
	b.WriteString(pager("/archive/users", accountsLastID(accounts), hasMore, maxID > 0))
	b.WriteString("</main>")
	return b.String()
}

func renderProfileArchive(conn *gorm.DB, acct string, maxID uint64) string {
	account, missing, err := findAccount(conn, acct)
	if err != nil || missing || !ArchiveAccountEligible(conn, account) {
		return ""
	}
	limit := archivePageSize
	var posts []*models.Status
	if maxID > 0 {
		posts = listEligibleStatusesBefore(conn, account.Id, 0, maxID, limit+1)
	} else {
		posts = listEligibleStatuses(conn, account.Id, 0, "", limit+1)
	}
	hasMore := len(posts) > limit
	if hasMore {
		posts = posts[:limit]
	}
	var b strings.Builder
	b.WriteString("<main><h1>Archive · @" + html.EscapeString(account.Username) + "</h1>")
	b.WriteString(`<p><a href="` + html.EscapeString(profilePath(account)) + `">Profile</a></p>`)
	b.WriteString(renderStatusList(posts))
	b.WriteString(pager(profilePath(account)+"/archive", statusLastID(posts), hasMore, maxID > 0))
	b.WriteString("</main>")
	return b.String()
}

func renderTagArchive(conn *gorm.DB, name string, maxID uint64) string {
	tag, err := models.FindTagByName(conn, name)
	if err != nil || moderation.Current().IsHiddenTag(tag.Name) {
		return ""
	}
	limit := archivePageSize
	var posts []*models.Status
	if maxID > 0 {
		posts = listEligibleStatusesBefore(conn, 0, tag.Id, maxID, limit+1)
	} else {
		posts = listEligibleStatuses(conn, 0, tag.Id, "", limit+1)
	}
	hasMore := len(posts) > limit
	if hasMore {
		posts = posts[:limit]
	}
	var b strings.Builder
	b.WriteString("<main><h1>#" + html.EscapeString(tag.Name) + " archive</h1>")
	b.WriteString(renderStatusList(posts))
	b.WriteString(pager("/tags/"+url.PathEscape(tag.Name)+"/archive", statusLastID(posts), hasMore, maxID > 0))
	b.WriteString("</main>")
	return b.String()
}

func pager(base string, lastID uint64, hasMore, hasNewer bool) string {
	var b strings.Builder
	b.WriteString("<nav>")
	if hasNewer {
		b.WriteString(`<a href="` + html.EscapeString(base) + `">Newest</a> `)
	}
	if hasMore && lastID > 0 {
		b.WriteString(`<a href="` + html.EscapeString(base+"?max_id="+strconv.FormatUint(lastID, 10)) + `">Older</a>`)
	}
	b.WriteString("</nav>")
	return b.String()
}

func renderStatusList(posts []*models.Status) string {
	var b strings.Builder
	b.WriteString("<ol>")
	for _, status := range posts {
		if status == nil || status.Account == nil {
			continue
		}
		href := profilePath(status.Account) + "/status/" + strconv.FormatUint(status.Id, 10)
		summary := excerpt(statusPlain(status), 140)
		b.WriteString(`<li><a href="` + html.EscapeString(href) + `">` + html.EscapeString(summary) + `</a>`)
		if status.CreatedAt != nil {
			b.WriteString(` <time datetime="` + status.CreatedAt.UTC().Format(time.RFC3339) + `">` + html.EscapeString(status.CreatedAt.UTC().Format("2006-01-02")) + `</time>`)
		}
		b.WriteString("</li>")
	}
	b.WriteString("</ol>")
	return b.String()
}

func renderOneStatus(conn *gorm.DB, status *models.Status, rich, withThread, prepared bool) string {
	if status.Account == nil {
		return ""
	}
	if !prepared {
		models.AttachEditFlags(conn, []*models.Status{status})
		_ = models.AttachQuotes(conn, []*models.Status{status})
	}
	var b strings.Builder
	href := profilePath(status.Account) + "/status/" + strconv.FormatUint(status.Id, 10)
	b.WriteString("<article>")
	if src := avatarSrc(status.Account); src != "" {
		b.WriteString(`<p><img src="` + html.EscapeString(src) + `" alt="` + html.EscapeString(displayName(status.Account)) + `"> `)
	} else {
		b.WriteString("<p>")
	}
	b.WriteString(`<a href="` + html.EscapeString(profilePath(status.Account)) + `">` + html.EscapeString(displayName(status.Account)) + `</a> `)
	b.WriteString(`<a href="` + html.EscapeString(profilePath(status.Account)) + `">@` + html.EscapeString(status.Account.Username) + `</a></p>`)
	if status.CreatedAt != nil {
		b.WriteString(`<p><a href="` + html.EscapeString(href) + `"><time datetime="` + status.CreatedAt.UTC().Format(time.RFC3339) + `">` + html.EscapeString(status.CreatedAt.UTC().Format(time.RFC3339)) + `</time></a>`)
		if status.Edited && status.UpdatedAt != nil {
			b.WriteString(` <time datetime="` + status.UpdatedAt.UTC().Format(time.RFC3339) + `">edited</time>`)
		}
		b.WriteString("</p>")
	}
	body := injectEmojis(status.ContentHTML(htmlsafe.OptionsForBaseURL(systemsettings.GetBaseURL())), status.Emojis)
	cw := strings.TrimSpace(status.SpoilerTextPlain())
	sensitive := status.Sensitive || mediaSensitive(status)
	if cw != "" || sensitive {
		summary := cw
		if summary == "" {
			summary = "Sensitive content"
		}
		b.WriteString("<details><summary>" + html.EscapeString(summary) + "</summary>")
		b.WriteString(`<div class="status-body">` + body + `</div>`)
		b.WriteString(renderMedia(status))
		b.WriteString("</details>")
	} else {
		b.WriteString(`<div class="status-body">` + body + `</div>`)
		b.WriteString(renderMedia(status))
	}
	if rich {
		b.WriteString(renderPoll(status))
		b.WriteString(renderCard(status))
		b.WriteString(renderQuote(conn, status))
		b.WriteString("<p>Replies " + strconv.FormatUint(status.RepliesCount, 10) + " · Boosts " + strconv.FormatUint(status.ReblogsCount, 10) + " · Favorites " + strconv.FormatUint(status.FavouritesCount, 10) + "</p>")
	}
	if withThread {
		b.WriteString(renderThread(conn, status))
	} else if !prepared && status.InReplyToId != nil && *status.InReplyToId > 0 {
		if parent, ok := loadStatusByID(conn, *status.InReplyToId); ok && ArchiveStatusEligible(conn, parent, parent.Account) {
			b.WriteString(`<p>In reply to <a href="` + html.EscapeString(profilePath(parent.Account)+"/status/"+strconv.FormatUint(parent.Id, 10)) + `">previous post</a></p>`)
		}
	}
	b.WriteString(`<p><a href="` + html.EscapeString(profilePath(status.Account)+"/archive") + `">Author archive</a></p>`)
	b.WriteString("</article>")
	return b.String()
}

func renderMedia(status *models.Status) string {
	var b strings.Builder
	for _, media := range status.Attachments {
		if media == nil || !media.ProcessPublishable() || media.FileName == "" || media.FileName == "processing" || media.FilePath == "" {
			continue
		}
		src := "/media/" + strconv.FormatUint(media.Id, 10) + "/" + url.PathEscape(media.FileName)
		alt := media.Description
		switch media.Type {
		case models.MediaTypeVideo:
			poster := ""
			if thumb := media.ThumbPath(); thumb != "" {
				poster = "/media/" + strconv.FormatUint(media.Id, 10) + "/thumbnail/" + url.PathEscape(thumb)
			}
			b.WriteString(`<video src="` + html.EscapeString(src) + `"`)
			if poster != "" {
				b.WriteString(` poster="` + html.EscapeString(poster) + `"`)
			}
			b.WriteString(` controls></video>`)
		case models.MediaTypeAudio:
			b.WriteString(`<audio src="` + html.EscapeString(src) + `" controls></audio>`)
		default:
			preview := src
			if thumb := media.ThumbPath(); thumb != "" {
				preview = "/media/" + strconv.FormatUint(media.Id, 10) + "/thumbnail/" + url.PathEscape(thumb)
			}
			b.WriteString(`<figure><img src="` + html.EscapeString(preview) + `" alt="` + html.EscapeString(alt) + `">`)
		}
		b.WriteString(` <a href="` + html.EscapeString(src) + `">Original</a>`)
		if media.Type != models.MediaTypeVideo && media.Type != models.MediaTypeAudio {
			b.WriteString("</figure>")
		}
	}
	return b.String()
}

func renderPoll(status *models.Status) string {
	if status.Poll == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("<ol class=\"poll\">")
	for _, opt := range status.Poll.Options.SortByIndex() {
		if opt == nil {
			continue
		}
		b.WriteString("<li>" + html.EscapeString(opt.Content) + " — " + strconv.FormatUint(opt.Votes, 10) + " votes</li>")
	}
	b.WriteString("</ol>")
	if status.Poll.Multiple {
		b.WriteString("<p>Multiple choice</p>")
	}
	if status.Poll.ExpiresAt != nil {
		b.WriteString(`<p>Poll closes <time datetime="` + status.Poll.ExpiresAt.UTC().Format(time.RFC3339) + `">` + html.EscapeString(status.Poll.ExpiresAt.UTC().Format(time.RFC3339)) + `</time></p>`)
	}
	return b.String()
}

func renderCard(status *models.Status) string {
	card := statusCard(status)
	if card == nil || card.Url == "" {
		return ""
	}
	if !strings.HasPrefix(card.Url, "http://") && !strings.HasPrefix(card.Url, "https://") {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<aside class="link-card"><a href="` + html.EscapeString(card.Url) + `">`)
	if img := assetPath(card.ImageUrl); strings.HasPrefix(img, "/card-images/") {
		b.WriteString(`<img src="` + html.EscapeString(img) + `" alt="">`)
	}
	b.WriteString("<strong>" + html.EscapeString(card.Title) + "</strong> ")
	b.WriteString("<span>" + html.EscapeString(card.Description) + "</span>")
	b.WriteString("</a></aside>")
	return b.String()
}

func renderQuote(conn *gorm.DB, status *models.Status) string {
	if status.Quote == nil {
		if status.QuoteId != nil && *status.QuoteId > 0 {
			return "<p>Quoted post unavailable.</p>"
		}
		return ""
	}
	if !ArchiveStatusEligible(conn, status.Quote, status.Quote.Account) {
		return "<p>Quoted post unavailable.</p>"
	}
	href := profilePath(status.Quote.Account) + "/status/" + strconv.FormatUint(status.Quote.Id, 10)
	return `<blockquote><a href="` + html.EscapeString(href) + `">@` + html.EscapeString(status.Quote.Account.Username) + ": " + html.EscapeString(excerpt(statusPlain(status.Quote), 140)) + `</a></blockquote>`
}

func renderThread(conn *gorm.DB, status *models.Status) string {
	var b strings.Builder
	ancestors := walkAncestors(conn, status)
	replies := walkDescendants(conn, status)
	thread := append(append([]*models.Status{}, ancestors...), replies...)
	if len(thread) > 0 {
		models.AttachEditFlags(conn, thread)
		_ = models.AttachQuotes(conn, thread)
	}
	if len(ancestors) > 0 {
		b.WriteString("<section><h2>Earlier</h2>")
		for _, item := range ancestors {
			b.WriteString(renderOneStatus(conn, item, true, false, true))
		}
		b.WriteString("</section>")
	}
	if len(replies) > 0 {
		b.WriteString("<section><h2>Replies</h2>")
		for _, item := range replies {
			b.WriteString(renderOneStatus(conn, item, true, false, true))
		}
		b.WriteString("</section>")
	}
	return b.String()
}

func injectEmojis(rendered string, emojis models.Emojis) string {
	if rendered == "" || len(emojis) == 0 {
		return rendered
	}
	byCode := map[string]*models.Emoji{}
	for _, emoji := range emojis {
		if emoji == nil || emoji.Disabled || emoji.Shortcode == "" {
			continue
		}
		byCode[emoji.Shortcode] = emoji
	}
	tokenizer := xhtml.NewTokenizer(strings.NewReader(rendered))
	var b strings.Builder
	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			if tokenizer.Err() == io.EOF {
				return b.String()
			}
			return rendered
		case xhtml.TextToken:
			b.WriteString(replaceShortcodes(string(tokenizer.Raw()), byCode))
		default:
			b.Write(tokenizer.Raw())
		}
	}
}

func replaceShortcodes(text string, byCode map[string]*models.Emoji) string {
	return shortcodeRe.ReplaceAllStringFunc(text, func(tok string) string {
		code := strings.Trim(tok, ":")
		emoji := byCode[code]
		if emoji == nil {
			return tok
		}
		src := assetPath(emoji.Url)
		if src == "" {
			src = assetPath(emoji.StaticUrl)
		}
		if src == "" {
			return tok
		}
		return `<img src="` + html.EscapeString(src) + `" alt=":` + html.EscapeString(code) + `:" width="22" height="22">`
	})
}

func assetPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path == "" {
		return ""
	}
	switch {
	case strings.HasPrefix(u.Path, "/media/"),
		strings.HasPrefix(u.Path, "/emoji-assets/"),
		strings.HasPrefix(u.Path, "/card-images/"),
		strings.HasPrefix(u.Path, "/api/v1/avatars/default/"),
		strings.HasPrefix(u.Path, "/default-assets/"):
		return u.Path
	}
	return ""
}

func avatarSrc(account *models.Account) string {
	if account == nil {
		return ""
	}
	if src := assetPath(account.Avatar); src != "" && defaultavatar.HasCustom(account.Avatar, systemsettings.GetBaseURL()) {
		return src
	}
	return defaultavatar.Path(defaultavatar.Seed(account.Username, ""))
}

func headerSrc(account *models.Account) string {
	if account == nil {
		return ""
	}
	return assetPath(account.Header)
}

func displayName(account *models.Account) string {
	if account == nil {
		return ""
	}
	if name := strings.TrimSpace(account.DisplayName); name != "" {
		return name
	}
	return account.Username
}

func fieldValueHTML(val string) string {
	val = strings.TrimSpace(val)
	if strings.HasPrefix(val, "https://") || strings.HasPrefix(val, "http://") {
		return `<a href="` + html.EscapeString(val) + `">` + html.EscapeString(val) + `</a>`
	}
	return html.EscapeString(htmlsafe.PlainText(htmlsafe.Sanitize(val)))
}

func mediaSensitive(status *models.Status) bool {
	for _, media := range status.Attachments {
		if media != nil && media.Sensitive {
			return true
		}
	}
	return false
}

func statusCard(status *models.Status) *models.StatusCard {
	if status == nil {
		return nil
	}
	if status.Content.Card != nil {
		card := &models.StatusCard{
			Url:         stringFromAny(status.Content.Card["url"]),
			Title:       stringFromAny(status.Content.Card["title"]),
			Description: stringFromAny(status.Content.Card["description"]),
			ImageUrl:    stringFromAny(status.Content.Card["image"]),
		}
		if card.Url != "" {
			return card
		}
	}
	return nil
}

func stringFromAny(v any) string {
	s, _ := v.(string)
	return s
}
