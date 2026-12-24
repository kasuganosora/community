package seo

import (
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/moderation"
	"gorm.io/gorm"
)

// ArchiveAccountEligible reports whether a local account may appear in
// archive lists, sitemaps, SSR bodies, and archive.org snapshots.
func ArchiveAccountEligible(conn *gorm.DB, account *models.Account) bool {
	if account == nil || !account.IsLocal() {
		return false
	}
	if moderation.Current().UGCVisibilityForVisitor == moderation.UGCNone {
		return false
	}
	if account.IsBan || account.DeletionRequestedAt != nil || account.NoIndex || account.RequireSigninToView {
		return false
	}
	if account.DeletedAt.Valid {
		return false
	}
	if conn != nil {
		suspended, err := models.AccountSuspended(conn, account)
		if err != nil || suspended {
			return false
		}
	}
	return guestCanSee(account)
}

// ArchiveStatusEligible reports whether a status may be listed or rendered
// for guests as an archive document. Boosts, private/direct, deleted, and
// scheduled posts are excluded. Remote posts are out of archive scope.
func ArchiveStatusEligible(conn *gorm.DB, status *models.Status, account *models.Account) bool {
	if status == nil {
		return false
	}
	if account == nil {
		account = status.Account
	}
	if !ArchiveAccountEligible(conn, account) {
		return false
	}
	if status.DeletedAt != nil || status.ScheduledAt != nil {
		return false
	}
	if status.ReblogId != nil && *status.ReblogId > 0 {
		return false
	}
	if status.Domain != nil && *status.Domain != "" {
		return false
	}
	return indexableVisibility(status.Visibility)
}

func visitorUGCClosed() bool {
	return moderation.Current().UGCVisibilityForVisitor == moderation.UGCNone
}
