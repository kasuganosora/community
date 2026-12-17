package homeserver

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/db/database"
	"github.com/kasuganosora/community/models"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSyncDeviceListsIncludeOwnUserChange(t *testing.T) {
	hs := createTestHomeServer(t)
	hs.Config.ServerName = "example.com"
	require.NoError(t, database.DB.AutoMigrate(&DeviceListChange{}))
	alice := "@alice-devices:example.com"
	bob := "@bob-devices:example.com"
	carol := "@carol-devices:example.com"
	room := createRoomWithUser(t, hs, alice)
	joinUser(t, hs, room, bob)
	since := time.Now().UnixMilli()

	changed, left := hs.Sync.getDeviceListUpdates(alice, []string{room}, since)
	require.NotContains(t, changed, alice)
	require.NotContains(t, left, alice)

	require.NoError(t, database.DB.Create(&DeviceListChange{
		UserID: alice, DeviceID: "ALICE", StreamID: 1, ChangeType: "changed", ChangedAt: since + 1, SyncedTo: "[]",
	}).Error)
	changed, left = hs.Sync.getDeviceListUpdates(alice, []string{room}, since)
	require.Contains(t, changed, alice)
	require.NotContains(t, left, alice)

	require.NoError(t, database.DB.Create(&DeviceListChange{
		UserID: bob, DeviceID: "BOB", StreamID: 1, ChangeType: "changed", ChangedAt: since + 1, SyncedTo: "[]",
	}).Error)
	changed, _ = hs.Sync.getDeviceListUpdates(alice, []string{room}, since)
	require.Contains(t, changed, alice)
	require.Contains(t, changed, bob)

	require.NoError(t, database.DB.Create(&DeviceListChange{
		UserID: carol, DeviceID: "CAROL", StreamID: 1, ChangeType: "changed", ChangedAt: since + 1, SyncedTo: "[]",
	}).Error)
	changed, _ = hs.Sync.getDeviceListUpdates(alice, []string{room}, since)
	require.NotContains(t, changed, carol)

	// A device removal is still a change the user's own clients must refetch.
	require.NoError(t, database.DB.Create(&DeviceListChange{
		UserID: alice, DeviceID: "ALICE", StreamID: 2, ChangeType: "removed", ChangedAt: since + 2, SyncedTo: "[]",
	}).Error)
	changed, left = hs.Sync.getDeviceListUpdates(alice, nil, since)
	require.Contains(t, changed, alice)
	require.NotContains(t, left, alice)
	require.NotContains(t, changed, bob, "peers are not tracked when the user shares no room")
}

func TestSyncDeviceListsIncludeOwnNewSession(t *testing.T) {
	hs := createTestHomeServer(t)
	hs.Config.ServerName = "example.com"
	alice := "@alice-sessions:example.com"
	bob := "@bob-sessions:example.com"
	room := createRoomWithUser(t, hs, alice)
	joinUser(t, hs, room, bob)
	// Token is after room creation so membership events are not "new", and the
	// user ids are unique so rows from other tests in this process cannot match.
	since := time.Now().UnixMilli()
	old := time.UnixMilli(since - 60_000)

	require.NoError(t, database.DB.Create(&MatrixUserSession{
		UserID: alice, DeviceID: "OLD", AccessToken: "own-old-session-alice-sessions", CreatedAt: &old,
	}).Error)
	changed, left := hs.Sync.getDeviceListUpdates(alice, []string{room}, since)
	require.NotContains(t, changed, alice)
	require.NotContains(t, left, alice)
	time.Sleep(5 * time.Millisecond)

	require.NoError(t, database.DB.Create(&MatrixUserSession{
		UserID: alice, DeviceID: "NEW", AccessToken: "own-new-session-alice-sessions",
	}).Error)
	require.NoError(t, database.DB.Create(&MatrixUserSession{
		UserID: bob, DeviceID: "BOBNEW", AccessToken: "peer-new-session-bob-sessions",
	}).Error)
	changed, left = hs.Sync.getDeviceListUpdates(alice, []string{room}, since)
	require.Contains(t, changed, alice)
	require.Contains(t, changed, bob)
	require.NotContains(t, left, alice)

	changed, _ = hs.Sync.getDeviceListUpdates(alice, nil, since)
	require.Contains(t, changed, alice, "a new session is part of the user's own device list without a shared room")
	require.NotContains(t, changed, bob)
}

func TestDeviceSigningUploadNotifiesOwnIncrementalSync(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs, user := setupIdentitySyncUser(t)
	room := createRoomWithUser(t, hs, user)
	first, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{})
	require.Nil(t, matrixErr)
	require.NotContains(t, first.DeviceLists.Changed, user)
	// The sync token is a millisecond timestamp captured when the sync starts.
	time.Sleep(5 * time.Millisecond)

	request, _, _ := signingBundle(t, user)
	code, challenge := postDeviceSigning(t, user, request)
	require.Equal(t, 401, code)
	request.Auth = &signingAuth{Type: "m.login.password", Session: challenge["session"].(string), Password: "local-test-password"}
	code, body := postDeviceSigning(t, user, request)
	require.Equal(t, 200, code, "%v", body)

	second, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{Since: first.NextBatch})
	require.Nil(t, matrixErr)
	require.Contains(t, second.DeviceLists.Changed, user)
	require.NotContains(t, second.DeviceLists.Left, user)
	require.NotEmpty(t, room)
}

func TestSignatureUploadNotifiesOwnSyncAndRefreshesQueriedDeviceKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs, user := setupIdentitySyncUser(t)
	createRoomWithUser(t, hs, user)
	request, selfPrivate, _ := signingBundle(t, user)
	require.NoError(t, storeClientSigningKeys(database.DB, user, request))
	public, devicePrivate, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	device := map[string]any{
		"user_id": user, "device_id": "DEV",
		"algorithms": []any{"m.olm.v1.curve25519-aes-sha2"},
		"keys":       map[string]any{"ed25519:DEV": base64.RawStdEncoding.EncodeToString(public)},
	}
	addTestSignature(t, device, user, "ed25519:DEV", devicePrivate)
	raw, err := json.Marshal(device)
	require.NoError(t, err)
	require.NoError(t, database.DB.Create(&MatrixDeviceKey{UserID: user, DeviceID: "DEV", DeviceKey: string(raw)}).Error)

	first, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{})
	require.Nil(t, matrixErr)
	time.Sleep(5 * time.Millisecond)
	cached, err := hs.KeyStore.QueryDeviceKeys(&QueryKeysRequest{DeviceKeys: map[string][]string{user: {"DEV"}}})
	require.NoError(t, err)
	selfID, _, err := decodeSigningPublic(request.Self, user, "self_signing")
	require.NoError(t, err)
	require.NotContains(t, cached.DeviceKeys[user]["DEV"].Signatures[user], selfID)

	addTestSignature(t, device, user, selfID, selfPrivate)
	body, err := json.Marshal(map[string]map[string]map[string]any{user: {"DEV": device}})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "/_matrix/client/v3/keys/signatures/upload", bytes.NewReader(body))
	context.Set("user_id", user)
	context.Set("device_id", "DEV")
	handleClientSignaturesUpload(context)
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	var uploaded struct {
		Failures map[string]map[string]any `json:"failures"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &uploaded))
	require.Empty(t, uploaded.Failures)

	second, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{Since: first.NextBatch})
	require.Nil(t, matrixErr)
	require.Contains(t, second.DeviceLists.Changed, user)

	refreshed, err := hs.KeyStore.QueryDeviceKeys(&QueryKeysRequest{DeviceKeys: map[string][]string{user: {"DEV"}}})
	require.NoError(t, err)
	require.NotEmpty(t, deviceKeySignature(t, refreshed, user, selfID))

	queryPayload, err := json.Marshal(map[string]any{"device_keys": map[string][]string{user: {"DEV"}}})
	require.NoError(t, err)
	queryBody := queryPayload
	queryRecorder := httptest.NewRecorder()
	queryCtx, _ := gin.CreateTestContext(queryRecorder)
	queryCtx.Request = httptest.NewRequest(http.MethodPost, "/_matrix/client/v3/keys/query", bytes.NewReader(queryBody))
	queryCtx.Set("user_id", user)
	queryCtx.Set("device_id", "DEV")
	handleKeysQuery(queryCtx)
	require.Equal(t, 200, queryRecorder.Code, queryRecorder.Body.String())
	var queried QueryKeysResponse
	require.NoError(t, json.Unmarshal(queryRecorder.Body.Bytes(), &queried))
	require.Equal(t, deviceKeySignature(t, refreshed, user, selfID), deviceKeySignature(t, &queried, user, selfID))
}

func deviceKeySignature(t *testing.T, response *QueryKeysResponse, user, keyID string) string {
	t.Helper()
	require.NotNil(t, response)
	require.NotNil(t, response.DeviceKeys[user])
	require.NotNil(t, response.DeviceKeys[user]["DEV"])
	require.NotNil(t, response.DeviceKeys[user]["DEV"].Signatures)
	return response.DeviceKeys[user]["DEV"].Signatures[user][keyID]
}

func setupIdentitySyncUser(t *testing.T) (*HomeServer, string) {
	t.Helper()
	hs := createTestHomeServer(t)
	hs.Config.ServerName = "example.com"
	hs.DeviceList = NewDeviceListService(hs)
	hs.KeyStore = &KeyStore{hs: hs}
	require.NoError(t, database.DB.AutoMigrate(
		&models.Account{}, &models.User{}, &models.UserSecretData{}, &models.UserTwoFactor{},
		&MatrixCrossSigningKey{}, &MatrixDeviceKey{}, &DeviceListChange{}, &DeviceListStream{}, &MatrixFederationKey{},
	))
	var account models.Account
	err := database.DB.Where("username = ? AND domain IS NULL", "alice").First(&account).Error
	if err != nil {
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		password := "local-test-password"
		salt := "local-test-salt"
		hash, hashErr := models.EncryptPassword(password, salt)
		require.NoError(t, hashErr)
		require.NoError(t, database.DB.Session(&gorm.Session{SkipHooks: true}).Create(&models.Account{Id: 41, UserId: 41, Username: "alice"}).Error)
		require.NoError(t, database.DB.Create(&models.User{Id: 41, UserName: "alice"}).Error)
		require.NoError(t, database.DB.Create(&models.UserSecretData{UserId: 41, Password: hash, Salt: salt}).Error)
	}
	return hs, "@alice:example.com"
}

func postDeviceSigning(t *testing.T, user string, request *signingUpload) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(request)
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "/_matrix/client/v3/keys/device_signing/upload", bytes.NewReader(raw))
	context.Set("user_id", user)
	context.Set("device_id", "DEV")
	handleDeviceSigningUpload(context)
	var body map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	return recorder.Code, body
}
