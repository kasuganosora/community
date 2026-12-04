package notifications

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/db/dialect"
	"github.com/kasuganosora/community/event"
	"github.com/kasuganosora/community/log"
	"github.com/kasuganosora/community/models"
	"github.com/pkg/errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func init() {
	models.SetRelationshipNotifier(relationshipNotificationInTx)

	event.Register("account", "follow", &event.Handler{Exec: func(event event.Event) bool {
		follow, ok := event.Data.(*models.Follow)
		if !ok {
			return true
		}

		safeGo("followNotification", func() { followNotification(follow) })

		return true
	}})

	event.Register("account", "follow-request", &event.Handler{Exec: func(event event.Event) bool {
		follow, ok := event.Data.(*models.Follow)
		if !ok {
			return true
		}

		safeGo("followRequestNotification", func() { followRequestNotification(follow) })

		return true
	}})
}

func followRequestNotification(follow *models.Follow) {
	deliverRelationshipNotification(follow, models.NotificationTypeFollowRequest, "followRequestNotification")
}

func followNotification(follow *models.Follow) {
	deliverRelationshipNotification(follow, models.NotificationTypeFollow, "followNotification")
}

func deliverRelationshipNotification(follow *models.Follow, notifType uint8, label string) {
	// 自己关注自己不通知
	if follow == nil || follow.AccountId == follow.FollowId {
		return
	}

	// 只通知本地用户
	isLocal, err := isLocalAccount(follow.FollowId)
	if err != nil {
		log.ErrorV(errors.Wrap(err, fmt.Sprintf("[%s] check local account faild, follow id %d", label, follow.Id)))
		return
	}
	if !isLocal {
		return
	}

	err = insertRelationshipNotification(db.GetDB(), follow, notifType)
	if err == nil {
		return
	}
	// The follower row can still be uncommitted on the connection that created
	// it. A foreign-key failure here is not final: wait until that transaction
	// ends, then insert once more.
	if isForeignKeyViolation(err) {
		retryErr := retryRelationshipNotificationAfterCommit(follow, notifType)
		if retryErr != nil && !errors.Is(retryErr, gorm.ErrRecordNotFound) {
			log.ErrorV(errors.Wrap(retryErr, fmt.Sprintf("[%s] create notification failed after commit retry, follow id %d", label, follow.Id)))
		}
		return
	}
	log.ErrorV(errors.Wrap(err, fmt.Sprintf("[%s] create notification faild, follow id %d", label, follow.Id)))
}

func insertRelationshipNotification(conn *gorm.DB, follow *models.Follow, notifType uint8) error {
	// 防重复关注通知：Follow.AfterUpdate 会再次触发 follow 事件。
	// 关注请求不合并，否则同一个人再次申请时不会再通知。
	if notifType == models.NotificationTypeFollow {
		var count int64
		err := conn.Model(&models.Notification{}).
			Where("account_id = ? AND from_account_id = ? AND type = ?", follow.FollowId, follow.AccountId, notifType).
			Count(&count).Error
		if err != nil {
			return err
		}
		if count > 0 {
			return nil
		}
	}
	return conn.Create(&models.Notification{
		AccountId:     follow.FollowId,
		FromAccountId: follow.AccountId,
		Type:          notifType,
	}).Error
}

// retryRelationshipNotificationAfterCommit waits until the follower account
// is committed (row lock on PostgreSQL and MySQL) and inserts one more time.
func retryRelationshipNotificationAfterCommit(follow *models.Follow, notifType uint8) error {
	return db.GetDB().Transaction(func(tx *gorm.DB) error {
		query := tx.Select("id")
		if dialect.IsPostgres(tx) || dialect.IsMySQL(tx) {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var account models.Account
		err := query.First(&account, follow.AccountId).Error
		if err != nil {
			return err
		}
		return insertRelationshipNotification(tx, follow, notifType)
	})
}

func isForeignKeyViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLSTATE 23503") || strings.Contains(msg, "Error 1452") || strings.Contains(msg, "FOREIGN KEY constraint failed")
}

// relationshipNotificationInTx inserts the notification on the follow's own
// transaction, where the newly created follower account is visible. A separate
// connection cannot see that row yet and fails fk_notifications_from_account.
func relationshipNotificationInTx(tx *gorm.DB, follow *models.Follow, kind string) (bool, error) {
	if follow == nil || follow.AccountId == 0 || follow.FollowId == 0 || follow.AccountId == follow.FollowId {
		return false, nil
	}
	notifType, ok := relationshipKind(kind)
	if !ok {
		return false, nil
	}
	// Each query needs its own statement. The follow insert's statement still
	// describes that row; reusing it to insert a notification panics, and a
	// later query leaves clauses behind that swallow the insert.
	sess := sameTransaction(tx)
	if sess == nil || !sess.Migrator().HasTable(&models.Notification{}) {
		return false, nil
	}
	var target models.Account
	err := sameTransaction(tx).Select("id", "domain").First(&target, follow.FollowId).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && target.Domain != nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if notifType == models.NotificationTypeFollow {
		var count int64
		if err = sameTransaction(tx).Model(&models.Notification{}).
			Where("account_id = ? AND from_account_id = ? AND type = ?", follow.FollowId, follow.AccountId, notifType).
			Count(&count).Error; err != nil {
			return false, err
		}
		if count > 0 {
			return true, nil
		}
	}

	savepoint := fmt.Sprintf("sp_rel_note_%d_%d", follow.Id, notifType)
	useSavepoint := false
	sp := sameTransaction(tx)
	if _, ok := sp.Dialector.(gorm.SavePointerDialectorInterface); ok {
		if err = sp.SavePoint(savepoint).Error; err != nil {
			return false, err
		}
		useSavepoint = true
	}
	// NewDB makes Create build a statement instead of cloning the follow schema.
	// Skip notification hooks when the feed outbox is absent; those hooks would
	// fail the insert in schemas that do not have it.
	writer := sameTransaction(tx).Session(&gorm.Session{NewDB: true, SkipHooks: !models.HasFeedOutbox(sameTransaction(tx))})
	err = writer.Create(&models.Notification{
		AccountId:     follow.FollowId,
		FromAccountId: follow.AccountId,
		Type:          notifType,
	}).Error
	if err != nil {
		if useSavepoint {
			sp.Error = nil
			rbErr := sp.RollbackTo(savepoint).Error
			sp.Error = nil
			if rbErr != nil {
				return false, rbErr
			}
		} else if dialect.IsPostgres(sp) {
			return false, err
		}
		log.Error("relationship notification insert failed, follow id %d: %v", follow.Id, err)
		return false, nil
	}
	return true, nil
}

func relationshipKind(kind string) (uint8, bool) {
	switch kind {
	case "follow":
		return models.NotificationTypeFollow, true
	case "follow-request":
		return models.NotificationTypeFollowRequest, true
	default:
		return 0, false
	}
}

// sameTransaction returns a session that keeps tx's connection and transaction
// but does not reuse the statement GORM is still using for the follow insert.
func sameTransaction(tx *gorm.DB) *gorm.DB {
	if tx == nil || tx.Statement == nil {
		return tx
	}
	ctx := tx.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return tx.Session(&gorm.Session{Context: ctx, NewDB: true, Initialized: true})
}

// isLocalAccount 检查指定 id 的账号是否是本地账号 (Domain 为 nil)。
// 避免直接使用 Association("Account").Find() 的两个问题：
//  1. 当关联不存在时返回 nil pointer，后续访问 .Domain 会 panic；
//  2. 在 goroutine 中修改传入的共享 model 指针，产生 data race。
func isLocalAccount(accountId uint64) (bool, error) {
	if accountId == 0 {
		return false, nil
	}

	var account models.Account

	err := db.GetDB().Select("domain").Where("id = ?", accountId).First(&account).Error
	if err != nil {
		// 账号不存在，不发送通知
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}

		return false, err
	}

	// Domain 为 nil 表示本地账号
	return account.Domain == nil, nil
}
