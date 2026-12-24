package seo

import (
	"net/http"
	"os"
	"strings"
)

// IsArchiveOrgRequest reports whether the request comes from Internet
// Archive's crawler or a Save Page Now capture. Matching is a substring
// check so minor User-Agent or Via formatting changes still match.
// Detection only selects the HTML representation; it never relaxes privacy.
func IsArchiveOrgRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	if strings.Contains(ua, "archive.org_bot") || strings.Contains(ua, "ia_archiver") {
		return true
	}
	via := strings.ToLower(r.Header.Get("Via"))
	if strings.Contains(via, "archive.org_bot") {
		return true
	}
	if archivePreviewEnabled() && r.Header.Get("X-Archive-Preview") == "1" {
		return true
	}
	return false
}

func archivePreviewEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SEO_ARCHIVE_PREVIEW")))
	return v == "1" || v == "true" || v == "yes"
}

// IsArchivePath reports the pure-HTML archive routes.
func IsArchivePath(p string) bool {
	p = cleanPath(p)
	if p == "/archive/users" {
		return true
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) == 2 && strings.HasPrefix(parts[0], "@") && parts[1] == "archive" {
		return true
	}
	if len(parts) == 3 && parts[0] == "tags" && parts[2] == "archive" && strings.Trim(parts[1], "#") != "" {
		return true
	}
	return false
}
