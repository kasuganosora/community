package seo

import (
	"github.com/kasuganosora/community/models"
	"gorm.io/gorm"
)

func loadStatus(conn *gorm.DB, accountID, id uint64) (*models.Status, bool) {
	var status models.Status
	err := models.StatusLoadAllQuery(conn).
		Where("id = ? AND account_id = ? AND deleted_at IS NULL AND scheduled_at IS NULL", id, accountID).
		First(&status).Error
	if err != nil {
		return nil, false
	}
	return &status, true
}

func loadStatusByID(conn *gorm.DB, id uint64) (*models.Status, bool) {
	var status models.Status
	err := models.StatusLoadAllQuery(conn).
		Where("id = ? AND deleted_at IS NULL AND scheduled_at IS NULL", id).
		First(&status).Error
	if err != nil {
		return nil, false
	}
	return &status, true
}

func eligibleStatusQuery(conn *gorm.DB) *gorm.DB {
	query := conn.Model(&models.Status{}).
		Joins("JOIN accounts ON accounts.id = statuses.account_id").
		Where("statuses.deleted_at IS NULL AND statuses.scheduled_at IS NULL").
		Where("statuses.visibility = ? OR statuses.visibility = ?", models.StatusVisibilityPublic, models.StatusVisibilityUnlisted).
		Where("statuses.reblog_id IS NULL OR statuses.reblog_id = 0").
		Where("statuses.domain IS NULL").
		Where("accounts.domain IS NULL AND accounts.is_ban = ? AND accounts.no_index = ? AND accounts.require_signin_to_view = ? AND accounts.deletion_requested_at IS NULL AND accounts.deleted_at IS NULL", false, false, false)
	if conn.Migrator().HasTable(&models.User{}) {
		query = query.Joins("LEFT JOIN users ON users.id = accounts.user_id").
			Where("users.id IS NULL OR users.is_ban = ?", false)
	}
	return query
}

func listEligibleStatuses(conn *gorm.DB, accountID, tagID uint64, _ string, limit int) []*models.Status {
	return listEligibleStatusesBefore(conn, accountID, tagID, 0, limit)
}

func listEligibleStatusesBefore(conn *gorm.DB, accountID, tagID, maxID uint64, limit int) []*models.Status {
	if limit <= 0 {
		limit = defaultArchivePageSize
	}
	query := eligibleStatusQuery(conn)
	if accountID > 0 {
		query = query.Where("statuses.account_id = ?", accountID)
	}
	if tagID > 0 {
		query = query.Joins("JOIN status_tags ON status_tags.status_id = statuses.id AND status_tags.tag_id = ?", tagID)
	}
	if maxID > 0 {
		query = query.Where("statuses.id < ?", maxID)
	}
	var ids []uint64
	if err := query.Order("statuses.id DESC").Limit(limit).Pluck("statuses.id", &ids).Error; err != nil || len(ids) == 0 {
		return nil
	}
	var posts []*models.Status
	if err := models.StatusLoadAllQuery(conn).Where("id IN ?", ids).Find(&posts).Error; err != nil {
		return nil
	}
	byID := map[uint64]*models.Status{}
	for _, post := range posts {
		byID[post.Id] = post
	}
	out := make([]*models.Status, 0, len(ids))
	for _, id := range ids {
		if post := byID[id]; post != nil && ArchiveStatusEligible(conn, post, post.Account) {
			out = append(out, post)
		}
	}
	return out
}

func listEligibleAccounts(conn *gorm.DB, maxID uint64, limit int) []*models.Account {
	query := conn.Model(&models.Account{}).
		Where("accounts.domain IS NULL AND accounts.is_ban = ? AND accounts.no_index = ? AND accounts.require_signin_to_view = ? AND accounts.deletion_requested_at IS NULL AND accounts.deleted_at IS NULL", false, false, false)
	if conn.Migrator().HasTable(&models.User{}) {
		query = query.Joins("LEFT JOIN users ON users.id = accounts.user_id").
			Where("users.id IS NULL OR users.is_ban = ?", false)
	}
	if maxID > 0 {
		query = query.Where("accounts.id < ?", maxID)
	}
	var accounts []*models.Account
	if err := query.Order("accounts.id DESC").Limit(limit).Find(&accounts).Error; err != nil {
		return nil
	}
	out := make([]*models.Account, 0, len(accounts))
	for _, account := range accounts {
		if ArchiveAccountEligible(conn, account) {
			out = append(out, account)
		}
	}
	return out
}

func listPinnedStatuses(conn *gorm.DB, account *models.Account) []*models.Status {
	if account == nil || !conn.Migrator().HasTable(&models.PinStatus{}) {
		return nil
	}
	var ids []uint64
	if err := conn.Model(&models.PinStatus{}).Where("account_id = ?", account.Id).Order("id DESC").Pluck("status_id", &ids).Error; err != nil || len(ids) == 0 {
		return nil
	}
	var posts []*models.Status
	if err := models.StatusLoadAllQuery(conn).Where("id IN ?", ids).Find(&posts).Error; err != nil {
		return nil
	}
	out := make([]*models.Status, 0, len(posts))
	for _, post := range posts {
		if ArchiveStatusEligible(conn, post, account) {
			out = append(out, post)
		}
	}
	return out
}

func walkAncestors(conn *gorm.DB, status *models.Status) []*models.Status {
	var out []*models.Status
	current := status
	for i := 0; i < threadAncestorLimit && current != nil && current.InReplyToId != nil && *current.InReplyToId > 0; i++ {
		parent, ok := loadStatusByID(conn, *current.InReplyToId)
		if !ok {
			break
		}
		if ArchiveStatusEligible(conn, parent, parent.Account) {
			out = append([]*models.Status{parent}, out...)
		}
		current = parent
	}
	return out
}

func walkDescendants(conn *gorm.DB, status *models.Status) []*models.Status {
	var ids []uint64
	if err := eligibleStatusQuery(conn).Where("statuses.in_reply_to_id = ?", status.Id).Order("statuses.id ASC").Limit(threadDescendantLimit).Pluck("statuses.id", &ids).Error; err != nil {
		return nil
	}
	var posts []*models.Status
	if len(ids) == 0 {
		return nil
	}
	if err := models.StatusLoadAllQuery(conn).Where("id IN ?", ids).Find(&posts).Error; err != nil {
		return nil
	}
	byID := map[uint64]*models.Status{}
	for _, post := range posts {
		byID[post.Id] = post
	}
	out := make([]*models.Status, 0, len(ids))
	if status.PinnedReplyId != nil && *status.PinnedReplyId > 0 {
		if pinned := byID[*status.PinnedReplyId]; pinned != nil && ArchiveStatusEligible(conn, pinned, pinned.Account) {
			out = append(out, pinned)
		}
	}
	for _, id := range ids {
		if status.PinnedReplyId != nil && id == *status.PinnedReplyId {
			continue
		}
		if post := byID[id]; post != nil && ArchiveStatusEligible(conn, post, post.Account) {
			out = append(out, post)
		}
	}
	return out
}

func statusLastID(posts []*models.Status) uint64 {
	if len(posts) == 0 {
		return 0
	}
	return posts[len(posts)-1].Id
}

func accountsLastID(accounts []*models.Account) uint64 {
	if len(accounts) == 0 {
		return 0
	}
	return accounts[len(accounts)-1].Id
}
