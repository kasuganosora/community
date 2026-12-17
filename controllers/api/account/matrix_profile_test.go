package account

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/kasuganosora/community/db/database"
	cRedis "github.com/kasuganosora/community/db/redis"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/tests/pgtest"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestUpdateCredentialsNotifiesMatrixProfile(t *testing.T) {
	conn, err := pgtest.GormOpen(t, sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := conn.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, conn.AutoMigrate(&models.Account{}, &models.Follow{}, &models.AccountExtra{}, &models.Emoji{}))
	previousDB := database.GetDB()
	database.SetTestDB(conn)
	t.Cleanup(func() { database.SetTestDB(previousDB) })
	accountCacheRedis.once.Do(func() {
		accountCacheRedis.server, accountCacheRedis.err = miniredis.Run()
		if accountCacheRedis.err == nil {
			accountCacheRedis.client = redis.NewClient(&redis.Options{Addr: accountCacheRedis.server.Addr()})
		}
	})
	require.NoError(t, accountCacheRedis.err)
	previousRedis := cRedis.GetRedisesForTest()
	cRedis.SetRedisesForTest([]*redis.Client{accountCacheRedis.client})
	t.Cleanup(func() { cRedis.SetRedisesForTest(previousRedis) })
	account := &models.Account{Id: 909, Username: "alice", Acct: "alice", DisplayName: "Alice"}
	require.NoError(t, conn.Create(account).Error)

	var calls []string
	previous := propagateMatrixAccountProfile
	t.Cleanup(func() { propagateMatrixAccountProfile = previous })
	propagateMatrixAccountProfile = func(_ context.Context, saved *models.Account, nameChanged, avatarChanged bool) {
		calls = append(calls, saved.DisplayName+":"+boolWord(nameChanged)+":"+boolWord(avatarChanged))
	}
	post := func(body string) int {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest("PATCH", "/api/v1/accounts/update_credentials", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("account", account)
		UpdateCredentials(c)
		return recorder.Code
	}

	require.Equal(t, 200, post(`{"note":"only a bio"}`))
	require.Empty(t, calls)
	require.Equal(t, 200, post(`{"display_name":"Alice Example"}`))
	require.Equal(t, []string{"Alice Example:yes:no"}, calls)

	propagateMatrixAccountProfile = func(context.Context, *models.Account, bool, bool) {
		panic("matrix unavailable")
	}
	require.Equal(t, 200, post(`{"display_name":"Still Saved"}`))
	var saved models.Account
	require.NoError(t, conn.First(&saved, account.Id).Error)
	require.Equal(t, "Still Saved", saved.DisplayName)
}

func boolWord(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
