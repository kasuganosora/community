package homeserver

import (
	"sync"
	"testing"

	"github.com/kasuganosora/community/db"
	"github.com/stretchr/testify/require"
)

func TestAccountDataRowsAreUniquePerIdentity(t *testing.T) {
	setupMinimalTestDB(t)
	require.NoError(t, db.GetDB().AutoMigrate(&MatrixAccountData{}))
	user := "@alice:example.com"
	room := "!room:example.com"
	require.NoError(t, db.GetDB().Create(&MatrixAccountData{
		UserID: user, DataType: "m.direct", RoomID: &room, Content: map[string]any{"a": "1"},
	}).Error)
	err := db.GetDB().Create(&MatrixAccountData{
		UserID: user, DataType: "m.direct", RoomID: &room, Content: map[string]any{"a": "2"},
	}).Error
	require.Error(t, err, "room account data must reject a second row for the same user, room and type")

	global := ""
	require.NoError(t, db.GetDB().Create(&MatrixAccountData{
		UserID: user, DataType: "m.secret_storage.default_key", RoomID: &global, Content: map[string]any{"key": "abc"},
	}).Error)
	err = db.GetDB().Create(&MatrixAccountData{
		UserID: user, DataType: "m.secret_storage.default_key", RoomID: &global, Content: map[string]any{"key": "def"},
	}).Error
	require.Error(t, err, "global account data must reject a second row for the same user and type")
}

func TestSetAccountDataStoresGlobalScopeAndUpdates(t *testing.T) {
	setupMinimalTestDB(t)
	require.NoError(t, db.GetDB().AutoMigrate(&MatrixAccountData{}))
	as := NewAccountService(minimalHS("example.com"))
	user := "@alice:example.com"
	dataType := "m.secret_storage.default_key"
	require.NoError(t, as.SetAccountData(user, dataType, nil, map[string]any{"key": "abc"}))

	var row MatrixAccountData
	require.NoError(t, db.GetDB().Where("user_id = ? AND data_type = ?", user, dataType).First(&row).Error)
	require.NotNil(t, row.RoomID)
	require.Empty(t, *row.RoomID)
	got, err := as.GetAccountData(user, dataType, nil)
	require.NoError(t, err)
	require.Equal(t, "abc", got.Content["key"])

	require.NoError(t, as.SetAccountData(user, dataType, nil, map[string]any{"key": "def"}))
	var count int64
	require.NoError(t, db.GetDB().Model(&MatrixAccountData{}).Where("user_id = ? AND data_type = ?", user, dataType).Count(&count).Error)
	require.EqualValues(t, 1, count)
	got, err = as.GetAccountData(user, dataType, nil)
	require.NoError(t, err)
	require.Equal(t, "def", got.Content["key"])
}

func TestDedupeAccountDataKeepsNewestRowAndNormalizesGlobalScope(t *testing.T) {
	setupMinimalTestDB(t)
	conn := db.GetDB()
	require.NoError(t, conn.AutoMigrate(&MatrixAccountData{}))
	require.NoError(t, conn.Migrator().DropIndex(&MatrixAccountData{}, "uidx_matrix_account_data"))
	user := "@alice:example.com"
	room := "!room:example.com"
	require.NoError(t, conn.Create(&MatrixAccountData{UserID: user, DataType: "m.direct", RoomID: &room, Content: map[string]any{"v": "old"}}).Error)
	require.NoError(t, conn.Create(&MatrixAccountData{UserID: user, DataType: "m.direct", RoomID: &room, Content: map[string]any{"v": "new"}}).Error)
	require.NoError(t, conn.Create(&MatrixAccountData{UserID: user, DataType: "m.ignored_user_list", Content: map[string]any{"v": "older"}}).Error)
	global := ""
	require.NoError(t, conn.Create(&MatrixAccountData{UserID: user, DataType: "m.ignored_user_list", RoomID: &global, Content: map[string]any{"v": "newer"}}).Error)

	require.NoError(t, dedupeMatrixAccountData(conn))
	require.NoError(t, conn.AutoMigrate(&MatrixAccountData{}))
	require.True(t, conn.Migrator().HasIndex(&MatrixAccountData{}, "uidx_matrix_account_data"))
	require.NoError(t, normalizeGlobalAccountDataRoomID(conn))

	var direct []MatrixAccountData
	require.NoError(t, conn.Where("user_id = ? AND data_type = ?", user, "m.direct").Find(&direct).Error)
	require.Len(t, direct, 1)
	require.Equal(t, "new", direct[0].Content["v"])

	var globals []MatrixAccountData
	require.NoError(t, conn.Where("user_id = ? AND data_type = ?", user, "m.ignored_user_list").Find(&globals).Error)
	require.Len(t, globals, 1)
	require.NotNil(t, globals[0].RoomID)
	require.Empty(t, *globals[0].RoomID)
	require.Equal(t, "newer", globals[0].Content["v"])

	require.NoError(t, dedupeMatrixAccountData(conn))
	require.NoError(t, normalizeGlobalAccountDataRoomID(conn))
}

func TestSetAccountDataConcurrentWritersKeepOneRow(t *testing.T) {
	setupMinimalTestDB(t)
	require.NoError(t, db.GetDB().AutoMigrate(&MatrixAccountData{}))
	sqlDB, err := db.GetDB().DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(4)
	as := NewAccountService(minimalHS("example.com"))
	user := "@alice:example.com"
	room := "!room:example.com"
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			content := map[string]any{"n": i}
			errs <- as.SetAccountData(user, "m.fully_read", &room, content)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	var count int64
	require.NoError(t, db.GetDB().Model(&MatrixAccountData{}).Where("user_id = ? AND data_type = ?", user, "m.fully_read").Count(&count).Error)
	require.EqualValues(t, 1, count)
}
