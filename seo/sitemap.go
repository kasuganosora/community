package seo

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/log"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"github.com/kasuganosora/community/systemsettings"
	"gorm.io/gorm"
)

const (
	defaultShardSize = 50000
	sitemapBuildWait = 30 * time.Second
)

// shardSize is the sitemap protocol URL cap. Tests may lower it.
var (
	shardSize  = defaultShardSize
	sitemapTTL = 24 * time.Hour
)

// Stats is the sitemap the server is currently serving.
type Stats struct {
	GeneratedAt time.Time `json:"generated_at,omitempty"`
	Profiles    int       `json:"profiles"`
	Tags        int       `json:"tags"`
	Statuses    int       `json:"statuses"`
	URLs        int       `json:"urls"`
	Shards      int       `json:"shards"`
}

type cacheEntry struct {
	at        time.Time
	index     []byte
	shards    map[string][]byte
	stats     Stats
	ugcClosed bool
}

var (
	sitemapMu      sync.Mutex
	sitemapBuildMu sync.Mutex
	sitemapCache   cacheEntry
)

// Start rebuilds the sitemap at boot and then once every 24 hours.
func Start(ctx context.Context) {
	go func() {
		if _, err := Refresh(ctx, false); err != nil {
			log.Warn("sitemap: %v", err)
		}
		ticker := time.NewTicker(sitemapTTL)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := Refresh(ctx, true); err != nil {
					log.Warn("sitemap: %v", err)
				}
			}
		}
	}()
}

// Snapshot returns the sitemap currently in memory. It does not rebuild.
func Snapshot() Stats {
	sitemapMu.Lock()
	defer sitemapMu.Unlock()
	return sitemapCache.stats
}

func cacheFreshLocked() bool {
	return len(sitemapCache.index) > 0 && time.Since(sitemapCache.at) < sitemapTTL && sitemapCache.ugcClosed == visitorUGCClosed()
}

func detachedBuildContext(ctx context.Context) (context.Context, context.CancelFunc) {
	base := context.Background()
	if ctx != nil {
		base = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(base, sitemapBuildWait)
}

func ensureSitemap(ctx context.Context, force bool) error {
	sitemapMu.Lock()
	fresh := !force && cacheFreshLocked()
	sitemapMu.Unlock()
	if fresh {
		return nil
	}
	sitemapBuildMu.Lock()
	defer sitemapBuildMu.Unlock()
	sitemapMu.Lock()
	fresh = !force && cacheFreshLocked()
	sitemapMu.Unlock()
	if fresh {
		return nil
	}
	buildCtx, cancel := detachedBuildContext(ctx)
	defer cancel()
	index, shards, stats, err := build(buildCtx, db.GetDB())
	if err != nil {
		return err
	}
	stats.GeneratedAt = time.Now().UTC()
	sitemapMu.Lock()
	sitemapCache = cacheEntry{at: time.Now(), index: index, shards: shards, stats: stats, ugcClosed: visitorUGCClosed()}
	sitemapMu.Unlock()
	return nil
}

// Refresh returns the cached sitemap, or rebuilds it.
func Refresh(ctx context.Context, force bool) (Stats, error) {
	if err := ensureSitemap(ctx, force); err != nil {
		return Stats{}, err
	}
	return Snapshot(), nil
}

// Body is the sitemap index document. A cold cache is built once.
func Body(ctx context.Context) ([]byte, error) {
	if err := ensureSitemap(ctx, false); err != nil {
		return nil, err
	}
	sitemapMu.Lock()
	defer sitemapMu.Unlock()
	return append([]byte(nil), sitemapCache.index...), nil
}

// Shard returns one generated sitemap shard.
func Shard(name string) ([]byte, bool) {
	if err := ensureSitemap(context.Background(), false); err != nil {
		return nil, false
	}
	sitemapMu.Lock()
	defer sitemapMu.Unlock()
	body, ok := sitemapCache.shards[name]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), body...), true
}

// AllSitemapXML concatenates the index and every shard. Tests use it to
// assert the published URL set.
func AllSitemapXML() string {
	sitemapMu.Lock()
	defer sitemapMu.Unlock()
	var b strings.Builder
	b.Write(sitemapCache.index)
	names := make([]string, 0, len(sitemapCache.shards))
	for name := range sitemapCache.shards {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		b.Write(sitemapCache.shards[name])
	}
	return b.String()
}

// Serve handles GET/HEAD /sitemap.xml.
func Serve(c *gin.Context) {
	if !allowArchiveRequest(c) {
		return
	}
	body, err := Body(c.Request.Context())
	if err != nil {
		c.Header("Cache-Control", "no-store")
		c.Status(http.StatusInternalServerError)
		return
	}
	c.Header("Cache-Control", "public, max-age=300")
	writeMaybeHead(c, http.StatusOK, "application/xml; charset=utf-8", body)
}

// ServeShard handles GET/HEAD /sitemaps/:name.
func ServeShard(c *gin.Context) {
	if !allowArchiveRequest(c) {
		return
	}
	name := c.Param("name")
	if visitorUGCClosed() && name != "static.xml" {
		c.Header("Cache-Control", "no-store")
		c.Status(http.StatusNotFound)
		return
	}
	body, ok := Shard(name)
	if !ok {
		c.Header("Cache-Control", "no-store")
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "public, max-age=300")
	writeMaybeHead(c, http.StatusOK, "application/xml; charset=utf-8", body)
}

// AdminStatus is GET /api/v1/admin/seo/sitemap.
func AdminStatus(c *gin.Context) {
	c.JSON(http.StatusOK, Snapshot())
}

// AdminRefresh is POST /api/v1/admin/seo/sitemap.
func AdminRefresh(c *gin.Context) {
	stats, err := Refresh(c.Request.Context(), true)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not rebuild the sitemap"})
		return
	}
	c.JSON(http.StatusOK, stats)
}

type sitemapIndex struct {
	XMLName  xml.Name     `xml:"sitemapindex"`
	Xmlns    string       `xml:"xmlns,attr"`
	Sitemaps []sitemapLoc `xml:"sitemap"`
}

type sitemapLoc struct {
	Loc string `xml:"loc"`
}

type urlset struct {
	XMLName xml.Name `xml:"urlset"`
	Xmlns   string   `xml:"xmlns,attr"`
	URLs    []locURL `xml:"url"`
}

type locURL struct {
	Loc     string `xml:"loc"`
	LastMod string `xml:"lastmod,omitempty"`
}

func build(ctx context.Context, conn *gorm.DB) ([]byte, map[string][]byte, Stats, error) {
	base := strings.TrimRight(systemsettings.GetBaseURL(), "/")
	shards := map[string][]byte{}
	stats := Stats{}
	indexLocs := []string{}

	static := []locURL{
		{Loc: base + "/"},
		{Loc: base + "/about"},
	}
	staticBody, err := marshalURLSet(static)
	if err != nil {
		return nil, nil, Stats{}, err
	}
	shards["static.xml"] = staticBody
	indexLocs = append(indexLocs, base+"/sitemaps/static.xml")
	stats.URLs += len(static)

	if conn != nil && moderation.Current().UGCVisibilityForVisitor != moderation.UGCNone {
		profiles, err := collectProfiles(ctx, conn, base)
		if err != nil {
			return nil, nil, Stats{}, err
		}
		stats.Profiles = len(profiles)
		if err := writeShards(shards, &indexLocs, base, "profiles", profiles); err != nil {
			return nil, nil, Stats{}, err
		}
		stats.URLs += len(profiles)

		statuses, err := collectStatuses(ctx, conn, base)
		if err != nil {
			return nil, nil, Stats{}, err
		}
		stats.Statuses = len(statuses)
		if err := writeShards(shards, &indexLocs, base, "statuses", statuses); err != nil {
			return nil, nil, Stats{}, err
		}
		stats.URLs += len(statuses)

		tags, err := collectTags(ctx, conn, base)
		if err != nil {
			return nil, nil, Stats{}, err
		}
		stats.Tags = len(tags)
		if err := writeShards(shards, &indexLocs, base, "tags", tags); err != nil {
			return nil, nil, Stats{}, err
		}
		stats.URLs += len(tags)
	}

	index, err := marshalIndex(indexLocs)
	if err != nil {
		return nil, nil, Stats{}, err
	}
	stats.Shards = len(shards)
	return index, shards, stats, nil
}

func writeShards(shards map[string][]byte, indexLocs *[]string, base, kind string, urls []locURL) error {
	if len(urls) == 0 {
		return nil
	}
	size := shardSize
	if size <= 0 {
		size = defaultShardSize
	}
	n := 1
	for start := 0; start < len(urls); start += size {
		end := start + size
		if end > len(urls) {
			end = len(urls)
		}
		body, err := marshalURLSet(urls[start:end])
		if err != nil {
			return err
		}
		name := kind + "-" + itoa(n) + ".xml"
		shards[name] = body
		*indexLocs = append(*indexLocs, base+"/sitemaps/"+name)
		n++
	}
	return nil
}

func collectProfiles(ctx context.Context, conn *gorm.DB, base string) ([]locURL, error) {
	query := conn.WithContext(ctx).Model(&models.Account{}).
		Where("accounts.domain IS NULL AND accounts.is_ban = ? AND accounts.no_index = ? AND accounts.require_signin_to_view = ? AND accounts.deletion_requested_at IS NULL AND accounts.deleted_at IS NULL", false, false, false)
	if conn.Migrator().HasTable(&models.User{}) {
		query = query.Joins("LEFT JOIN users ON users.id = accounts.user_id").
			Where("users.id IS NULL OR users.is_ban = ?", false)
	}
	var last uint64
	var out []locURL
	for {
		var batch []models.Account
		q := query.Session(&gorm.Session{})
		if last > 0 {
			q = q.Where("accounts.id > ?", last)
		}
		if err := q.Order("accounts.id ASC").Limit(shardSize).Find(&batch).Error; err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for i := range batch {
			account := batch[i]
			if account.Username == "" || !account.IsLocal() || account.IsBan || account.NoIndex || account.RequireSigninToView || account.DeletionRequestedAt != nil {
				continue
			}
			item := locURL{Loc: profileLoc(base, account.Username)}
			if account.UpdatedAt != nil {
				item.LastMod = account.UpdatedAt.UTC().Format(time.RFC3339)
			}
			out = append(out, item)
		}
		last = batch[len(batch)-1].Id
		if len(batch) < shardSize {
			break
		}
	}
	return out, nil
}

func collectStatuses(ctx context.Context, conn *gorm.DB, base string) ([]locURL, error) {
	var last uint64
	var out []locURL
	limit := shardSize
	if limit <= 0 {
		limit = defaultShardSize
	}
	for {
		type row struct {
			Id        uint64
			Username  string
			UpdatedAt *time.Time
			CreatedAt *time.Time
		}
		var batch []row
		q := eligibleStatusQuery(conn.WithContext(ctx)).
			Select("statuses.id, accounts.username, statuses.updated_at, statuses.created_at")
		if last > 0 {
			q = q.Where("statuses.id > ?", last)
		}
		if err := q.Order("statuses.id ASC").Limit(limit).Scan(&batch).Error; err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, item := range batch {
			u := locURL{Loc: base + "/@" + url.PathEscape(item.Username) + "/status/" + itoa64(item.Id)}
			switch {
			case item.UpdatedAt != nil:
				u.LastMod = item.UpdatedAt.UTC().Format(time.RFC3339)
			case item.CreatedAt != nil:
				u.LastMod = item.CreatedAt.UTC().Format(time.RFC3339)
			}
			out = append(out, u)
		}
		last = batch[len(batch)-1].Id
		if len(batch) < limit {
			break
		}
	}
	return out, nil
}

func collectTags(ctx context.Context, conn *gorm.DB, base string) ([]locURL, error) {
	type row struct {
		Name      string
		UpdatedAt string
	}
	var rows []row
	query := conn.WithContext(ctx).Table("tags").
		Select("tags.name, MAX(statuses.updated_at) AS updated_at").
		Joins("JOIN status_tags ON status_tags.tag_id = tags.id").
		Joins("JOIN statuses ON statuses.id = status_tags.status_id AND statuses.deleted_at IS NULL AND statuses.scheduled_at IS NULL AND (statuses.visibility = ? OR statuses.visibility = ?) AND (statuses.reblog_id IS NULL OR statuses.reblog_id = 0) AND statuses.domain IS NULL", models.StatusVisibilityPublic, models.StatusVisibilityUnlisted).
		Joins("JOIN accounts ON accounts.id = statuses.account_id AND accounts.domain IS NULL AND accounts.deleted_at IS NULL AND accounts.deletion_requested_at IS NULL AND accounts.is_ban = ? AND accounts.no_index = ? AND accounts.require_signin_to_view = ?", false, false, false)
	if conn.Migrator().HasTable(&models.User{}) {
		query = query.Joins("LEFT JOIN users ON users.id = accounts.user_id").
			Where("users.id IS NULL OR users.is_ban = ?", false)
	}
	err := query.
		Group("tags.id, tags.name").
		Order("tags.id ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	policy := moderation.Current()
	out := make([]locURL, 0, len(rows))
	for _, row := range rows {
		if row.Name == "" || policy.IsHiddenTag(row.Name) {
			continue
		}
		item := locURL{Loc: base + "/tags/" + url.PathEscape(row.Name)}
		if lastmod := formatSitemapTime(row.UpdatedAt); lastmod != "" {
			item.LastMod = lastmod
		}
		out = append(out, item)
	}
	return out, nil
}

func formatSitemapTime(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC().Format(time.RFC3339)
		}
		if parsed, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return parsed.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

func profileLoc(base, username string) string {
	return base + "/@" + url.PathEscape(username)
}

func marshalURLSet(urls []locURL) ([]byte, error) {
	set := urlset{Xmlns: "http://www.sitemaps.org/schemas/sitemap/0.9", URLs: urls}
	body, err := xml.MarshalIndent(set, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), body...), nil
}

func marshalIndex(locs []string) ([]byte, error) {
	idx := sitemapIndex{Xmlns: "http://www.sitemaps.org/schemas/sitemap/0.9", Sitemaps: make([]sitemapLoc, len(locs))}
	for i, loc := range locs {
		idx.Sitemaps[i] = sitemapLoc{Loc: loc}
	}
	body, err := xml.MarshalIndent(idx, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), body...), nil
}

func itoa(n int) string {
	return itoa64(uint64(n))
}

func itoa64(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
