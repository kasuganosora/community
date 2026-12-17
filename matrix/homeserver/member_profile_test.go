package homeserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/db/database"
	"github.com/kasuganosora/community/models"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestHandleQueryProfileReturnsPublishedProfile(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupMinimalTestDB(t)
	require.NoError(t, database.DB.AutoMigrate(&models.Account{}))
	hs := minimalHS("test.local")
	hs.Auth = NewAuthService(hs)
	restore := resetGlobalHS(hs)
	defer restore()
	require.NoError(t, database.DB.Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: 1, Username: "alice", Acct: "alice", DisplayName: "Alice", Avatar: "mxc://test.local/alicepic",
	}).Error)
	require.NoError(t, database.DB.Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: 2, Username: "carol", Acct: "carol", DisplayName: "",
	}).Error)
	domain := "remote.example"
	ghost := models.Account{Id: 9, Username: "luna", Domain: &domain, Acct: "luna@remote.example", DisplayName: "Luna"}
	ghost.MatrixAlias = models.NormalizedMatrixAlias(ghost)
	require.NoError(t, database.DB.Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&ghost).Error)

	router := gin.New()
	router.GET("/query/profile", handleQueryProfile)
	get := func(raw string) (int, map[string]any) {
		t.Helper()
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, raw, nil)
		router.ServeHTTP(response, request)
		body := map[string]any{}
		if response.Body.Len() > 0 {
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
		}
		return response.Code, body
	}

	status, body := get("/query/profile?user_id=%40alice%3Atest.local")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Alice", body["displayname"])
	require.Equal(t, "mxc://test.local/alicepic", body["avatar_url"])

	status, body = get("/query/profile?user_id=%40carol%3Atest.local")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "carol", body["displayname"])
	require.Contains(t, body["avatar_url"], "mxc://test.local/")

	status, body = get("/query/profile?user_id=%40alice%3Atest.local&field=displayname")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Alice", body["displayname"])
	require.NotContains(t, body, "avatar_url")

	status, body = get("/query/profile?user_id=%40alice%3Atest.local&field=avatar_url")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "mxc://test.local/alicepic", body["avatar_url"])
	require.NotContains(t, body, "displayname")

	status, _ = get("/query/profile?user_id=%40alice%3Atest.local&field=email")
	require.Equal(t, http.StatusBadRequest, status)

	status, body = get("/query/profile?user_id=" + hs.bridgeAccountID(ghost))
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body["displayname"], "Luna")
	require.Contains(t, body["displayname"], "luna@remote.example")
	require.Contains(t, body["avatar_url"], "mxc://test.local/")
}

func TestMembershipEventsCarryDisplayNameAndAvatar(t *testing.T) {
	hs := createTestHomeServer(t)
	require.NoError(t, database.DB.AutoMigrate(&models.Account{}, &MatrixMedia{}))
	for _, account := range []models.Account{
		{Id: 41, Username: "alice", Acct: "alice", DisplayName: "Alice", Avatar: "mxc://test.local/alicepic"},
		{Id: 42, Username: "carol", Acct: "carol", DisplayName: "", Avatar: "mxc://test.local/carolpic"},
		{Id: 43, Username: "dave", Acct: "dave", DisplayName: "Dave", Avatar: "mxc://test.local/davepic"},
	} {
		require.NoError(t, database.DB.Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&account).Error)
		t.Cleanup(func() { database.DB.Delete(&models.Account{}, account.Id) })
	}
	created, matrixErr := hs.Room.CreateRoom("@alice:test.local", &CreateRoomRequest{Preset: "public_chat", Visibility: "public", Invite: []string{"@carol:test.local"}})
	require.Nil(t, matrixErr)

	var creator MatrixRoomState
	require.NoError(t, database.DB.Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, "@alice:test.local").First(&creator).Error)
	require.Equal(t, "join", creator.Content["membership"])
	require.Equal(t, "Alice", creator.Content["displayname"])
	require.Equal(t, "mxc://test.local/alicepic", creator.Content["avatar_url"])
	var creatorRow MatrixRoomMember
	require.NoError(t, database.DB.Where("room_id = ? AND user_id = ?", created.RoomID, "@alice:test.local").First(&creatorRow).Error)
	require.NotNil(t, creatorRow.DisplayName)
	require.Equal(t, "Alice", *creatorRow.DisplayName)
	require.NotNil(t, creatorRow.AvatarURL)
	require.Equal(t, "mxc://test.local/alicepic", *creatorRow.AvatarURL)

	var invite MatrixRoomState
	require.NoError(t, database.DB.Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, "@carol:test.local").First(&invite).Error)
	require.Equal(t, "invite", invite.Content["membership"])
	require.Equal(t, "carol", invite.Content["displayname"])
	require.Equal(t, "mxc://test.local/carolpic", invite.Content["avatar_url"])

	_, matrixErr = hs.Room.JoinRoom("@dave:test.local", created.RoomID, &JoinRoomRequest{AdditionalContent: map[string]any{"displayname": "Room Dave"}})
	require.Nil(t, matrixErr)
	var joined MatrixRoomState
	require.NoError(t, database.DB.Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, "@dave:test.local").First(&joined).Error)
	require.Equal(t, "join", joined.Content["membership"])
	require.Equal(t, "Room Dave", joined.Content["displayname"])
	require.Equal(t, "mxc://test.local/davepic", joined.Content["avatar_url"])
	require.NotContains(t, joined.Content, "join_authorised_via_users_server")
	var dave MatrixRoomMember
	require.NoError(t, database.DB.Where("room_id = ? AND user_id = ?", created.RoomID, "@dave:test.local").First(&dave).Error)
	require.NotNil(t, dave.DisplayName)
	require.Equal(t, "Room Dave", *dave.DisplayName)
	require.Equal(t, "mxc://test.local/davepic", *dave.AvatarURL)
}

func TestProfileChangeIsSignedAndQueuedForFederation(t *testing.T) {
	hs := createTestHomeServer(t)
	hs.Config.Enabled = true
	require.NoError(t, database.DB.AutoMigrate(&models.Account{}, &MatrixMedia{}))
	account := models.Account{Id: 51, Username: "alice", Acct: "alice", DisplayName: "Alice", Avatar: "mxc://test.local/alicepic"}
	require.NoError(t, database.DB.Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&account).Error)
	t.Cleanup(func() { database.DB.Delete(&models.Account{}, account.Id) })
	created, matrixErr := hs.Room.CreateRoom("@alice:test.local", &CreateRoomRequest{Preset: "public_chat", Visibility: "public"})
	require.Nil(t, matrixErr)
	require.NoError(t, database.DB.Create(&MatrixRoomMember{RoomID: created.RoomID, UserID: "@erin:remote.example", Membership: MembershipJoin, EventID: "$erin-join"}).Error)
	t.Cleanup(func() {
		database.DB.Where("server_name = ?", "remote.example").Delete(&BridgeFederationDelivery{})
	})

	var before MatrixRoomState
	require.NoError(t, database.DB.Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, "@alice:test.local").First(&before).Error)
	propagateProfileChange(hs, "@alice:test.local", "displayname", "Alice Updated")

	var after MatrixRoomState
	require.NoError(t, database.DB.Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, "@alice:test.local").First(&after).Error)
	require.NotEqual(t, before.EventID, after.EventID)
	require.Equal(t, "Alice Updated", after.Content["displayname"])
	require.Equal(t, "mxc://test.local/alicepic", after.Content["avatar_url"])
	require.Equal(t, "join", after.Content["membership"])
	var event MatrixEvent
	require.NoError(t, database.DB.Where("event_id = ?", after.EventID).First(&event).Error)
	require.NotEmpty(t, event.FederationJSON)
	var queued []BridgeFederationDelivery
	require.NoError(t, database.DB.Where("event_id = ?", after.EventID).Find(&queued).Error)
	require.Len(t, queued, 1)
	require.True(t, queued[0].Native)
	require.Equal(t, "remote.example", queued[0].ServerName)
	var member MatrixRoomMember
	require.NoError(t, database.DB.Where("room_id = ? AND user_id = ?", created.RoomID, "@alice:test.local").First(&member).Error)
	require.NotNil(t, member.DisplayName)
	require.Equal(t, "Alice Updated", *member.DisplayName)
	require.NotNil(t, member.AvatarURL)
	require.Equal(t, "mxc://test.local/alicepic", *member.AvatarURL)

	account.DisplayName = "Web Alice"
	account.Avatar = "mxc://test.local/webpic"
	PropagateLocalAccountProfile(context.Background(), &account, true, true)
	after = MatrixRoomState{}
	require.NoError(t, database.DB.Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, "@alice:test.local").First(&after).Error)
	require.Equal(t, "Web Alice", after.Content["displayname"])
	require.Equal(t, "mxc://test.local/webpic", after.Content["avatar_url"])
	require.Equal(t, true, after.Content[bridgeAvatarManualKey])
	event = MatrixEvent{}
	require.NoError(t, database.DB.Where("event_id = ?", after.EventID).First(&event).Error)
	require.NotEmpty(t, event.FederationJSON)
	require.NoError(t, database.DB.Where("event_id = ?", after.EventID).Find(&queued).Error)
	require.NotEmpty(t, queued)

	previous := GlobalHS
	GlobalHS = nil
	t.Cleanup(func() { GlobalHS = previous })
	require.NotPanics(t, func() {
		PropagateLocalAccountProfile(context.Background(), &account, true, true)
	})
}

func TestWebGroupJoinPublishesMemberProfile(t *testing.T) {
	hs, conn, router := setupWebGroupCore(t)
	require.NoError(t, conn.Session(&gorm.Session{SkipHooks: true}).Model(&models.Account{}).Where("username = ?", "bob").UpdateColumns(map[string]any{
		"display_name": "Bob",
		"avatar":       "mxc://test.local/bobpic",
	}).Error)
	created, matrixErr := hs.Room.CreateRoom("@alice:test.local", &CreateRoomRequest{Preset: "public_chat", Visibility: "public"})
	require.Nil(t, matrixErr)
	status, body := webGroupTestRequest(t, router, "POST", "/chat/groups/join", `{"target":"`+created.RoomID+`","action":"join"}`, "@bob:test.local")
	require.Equal(t, 200, status, body)
	var state MatrixRoomState
	require.NoError(t, conn.Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, "@bob:test.local").First(&state).Error)
	require.Equal(t, "join", state.Content["membership"])
	require.Equal(t, "Bob", state.Content["displayname"])
	require.Equal(t, "mxc://test.local/bobpic", state.Content["avatar_url"])
	require.NotContains(t, state.Content, "join_authorised_via_users_server")
}
