package notifications

import (
	"errors"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/kasuganosora/community/db/database"
	"github.com/kasuganosora/community/models"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// A follower account created in the same transaction as the follow is not
// visible to other connections until commit. The follow notification still
// has to reference that account.
func TestNewAccountAndFollowInOneTransactionNotifies(t *testing.T) {
	notificationsStateMu.Lock()
	defer notificationsStateMu.Unlock()

	gdb := setupTestDB(t)
	target := createLocalAccount(t, gdb, "followed")
	domain := "remote.example"

	var followerID uint64
	err := gdb.Transaction(func(tx *gorm.DB) error {
		follower := &models.Account{Username: "new-follower", Domain: &domain, OriginId: "https://remote.example/users/new-follower"}
		if err := tx.Create(follower).Error; err != nil {
			return err
		}
		followerID = follower.Id
		follow := &models.Follow{AccountId: follower.Id, FollowId: target.Id, Status: models.FollowStatusFollowed}
		if err := tx.Create(follow).Error; err != nil {
			return err
		}
		var n int64
		if err := tx.Model(&models.Notification{}).
			Where("account_id = ? AND from_account_id = ? AND type = ?", target.Id, follower.Id, models.NotificationTypeFollow).
			Count(&n).Error; err != nil {
			return err
		}
		if n != 1 {
			t.Errorf("follow notification = %d, want 1 while the creating transaction is still open", n)
		}
		return nil
	})
	require.NoError(t, err)
	require.NotZero(t, followerID)

	var committed int64
	require.NoError(t, gdb.Model(&models.Notification{}).
		Where("account_id = ? AND from_account_id = ? AND type = ?", target.Id, followerID, models.NotificationTypeFollow).
		Count(&committed).Error)
	require.EqualValues(t, 1, committed)
}

func TestNewAccountAndFollowRequestInOneTransactionNotifies(t *testing.T) {
	notificationsStateMu.Lock()
	defer notificationsStateMu.Unlock()

	gdb := setupTestDB(t)
	target := createLocalAccount(t, gdb, "locked")
	domain := "remote.example"

	var followerID uint64
	err := gdb.Transaction(func(tx *gorm.DB) error {
		follower := &models.Account{Username: "requester", Domain: &domain, OriginId: "https://remote.example/users/requester"}
		if err := tx.Create(follower).Error; err != nil {
			return err
		}
		followerID = follower.Id
		follow := &models.Follow{AccountId: follower.Id, FollowId: target.Id, Status: models.FollowStatusRequested}
		if err := tx.Create(follow).Error; err != nil {
			return err
		}
		var n int64
		if err := tx.Model(&models.Notification{}).
			Where("account_id = ? AND from_account_id = ? AND type = ?", target.Id, follower.Id, models.NotificationTypeFollowRequest).
			Count(&n).Error; err != nil {
			return err
		}
		if n != 1 {
			t.Errorf("follow request notification = %d, want 1 while the creating transaction is still open", n)
		}
		return nil
	})
	require.NoError(t, err)
	var committed int64
	require.NoError(t, gdb.Model(&models.Notification{}).
		Where("account_id = ? AND from_account_id = ? AND type = ?", target.Id, followerID, models.NotificationTypeFollowRequest).
		Count(&committed).Error)
	require.EqualValues(t, 1, committed)
}

func TestFollowNotificationUsesTheCreatingTransaction(t *testing.T) {
	notificationsStateMu.Lock()
	defer notificationsStateMu.Unlock()

	// SQLite enforces the account foreign key. An insert on another connection
	// cannot see the uncommitted follower and cannot leave a row behind if the
	// follow transaction rolls back.
	conn, err := gorm.Open(sqlite.Open("file::memory:?cache=shared&_pragma=foreign_keys(1)"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := conn.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	migrated := []any{&models.Account{}, &models.AccountExtra{}, &models.Follow{}, &models.Notification{}}
	for _, model := range migrated {
		stmt := &gorm.Statement{DB: conn}
		require.NoError(t, stmt.Parse(model))
		for _, field := range stmt.Schema.Fields {
			if field.AutoIncrement {
				field.DataType = schema.Int
			}
		}
	}
	require.NoError(t, conn.AutoMigrate(migrated...))
	previous := database.GetDB()
	database.SetTestDB(conn)
	t.Cleanup(func() {
		if previous != nil {
			database.SetTestDB(previous)
		} else {
			database.ResetTestDB()
		}
	})

	target := createLocalAccount(t, conn, "target")
	domain := "remote.example"
	var followerID uint64
	err = conn.Transaction(func(tx *gorm.DB) error {
		follower := &models.Account{Username: "rolled-back", Domain: &domain, OriginId: "https://remote.example/users/rolled-back"}
		if err := tx.Create(follower).Error; err != nil {
			return err
		}
		followerID = follower.Id
		follow := &models.Follow{AccountId: follower.Id, FollowId: target.Id, Status: models.FollowStatusFollowed}
		if err := tx.Create(follow).Error; err != nil {
			return err
		}
		var n int64
		if err := tx.Model(&models.Notification{}).
			Where("account_id = ? AND from_account_id = ? AND type = ?", target.Id, follower.Id, models.NotificationTypeFollow).
			Count(&n).Error; err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("notification count %d", n)
		}
		return errors.New("rollback follow")
	})
	require.Error(t, err)
	var accounts, follows, n int64
	require.NoError(t, conn.Model(&models.Account{}).Where("id = ?", followerID).Count(&accounts).Error)
	require.NoError(t, conn.Model(&models.Follow{}).Where("account_id = ?", followerID).Count(&follows).Error)
	require.NoError(t, conn.Model(&models.Notification{}).Where("from_account_id = ?", followerID).Count(&n).Error)
	require.Zero(t, accounts)
	require.Zero(t, follows)
	require.Zero(t, n)
}

func TestFollowNotificationRetriesOnceOnForeignKeyViolation(t *testing.T) {
	notificationsStateMu.Lock()
	defer notificationsStateMu.Unlock()

	gdb := setupTestDB(t)
	target := createLocalAccount(t, gdb, "target")
	follower := createLocalAccount(t, gdb, "follower")
	var attempts int
	require.NoError(t, gdb.Callback().Create().Before("gorm:create").Register("test:fk-once", func(tx *gorm.DB) {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Table != "notifications" {
			return
		}
		attempts++
		if attempts == 1 {
			_ = tx.AddError(fmt.Errorf("insert or update violates foreign key constraint (SQLSTATE 23503)"))
		}
	}))
	t.Cleanup(func() { _ = gdb.Callback().Create().Remove("test:fk-once") })

	followNotification(&models.Follow{AccountId: follower.Id, FollowId: target.Id, Status: models.FollowStatusFollowed})
	require.Equal(t, 2, attempts, "a foreign-key failure must be retried once")
	nf := latestNotificationFor(t, gdb, target.Id, models.NotificationTypeFollow)
	require.NotNil(t, nf)
	require.Equal(t, follower.Id, nf.FromAccountId)
}
