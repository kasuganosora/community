package homeserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/models"
	gmsl "github.com/matrix-org/gomatrixserverlib"
	"github.com/matrix-org/gomatrixserverlib/spec"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMemberReadsPreferStateThenPublishedProfile(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := createTestHomeServer(t)
	require.NoError(t, db.GetDB().AutoMigrate(&models.Account{}))
	cleanupProfileAccounts(t)
	remoteDomain := "ap.example"
	remoteID, localID := profileAccountIDs()
	require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: remoteID, Username: "alice", Domain: &remoteDomain, Acct: "alice@ap.example", DisplayName: "Remote AP",
	}).Error)
	require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: localID, Username: "alice", Acct: "alice", DisplayName: "Local Alice", Avatar: "mxc://test.local/alicepic",
	}).Error)
	require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: localID + 1, Username: "bob", Acct: "bob", DisplayName: "Account Bob", Avatar: "mxc://test.local/bobpic",
	}).Error)
	var remoteAlice, localAlice models.Account
	require.NoError(t, db.GetDB().Where("username = ? AND domain IS NOT NULL", "alice").First(&remoteAlice).Error)
	require.NoError(t, db.GetDB().Where("username = ? AND domain IS NULL", "alice").First(&localAlice).Error)
	require.Less(t, remoteAlice.Id, localAlice.Id)
	ghostDomain := "remote.example"
	ghost := models.Account{Id: localID + 2, Username: "luna", Domain: &ghostDomain, Acct: "luna@remote.example", DisplayName: "Luna"}
	ghost.MatrixAlias = models.NormalizedMatrixAlias(ghost)
	require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&ghost).Error)
	require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: localID + 3, Username: "erin", Domain: &remoteDomain, Acct: "erin@ap.example", DisplayName: "AP Erin",
	}).Error)

	roomID := "!history-" + randomSuffix() + ":test.local"
	viewer := "@viewer:test.local"
	alice := "@alice:test.local"
	bob := "@bob:test.local"
	carol := "@carol:remote.example"
	dave := "@dave:remote.example"
	erin := "@erin:remote.example"
	ghostID := hs.bridgeAccountID(ghost)
	require.NoError(t, db.GetDB().Create(&MatrixRoom{RoomID: roomID, RoomVersion: "10", Creator: viewer}).Error)
	members := []MatrixRoomMember{
		{RoomID: roomID, UserID: viewer, Membership: MembershipJoin},
		{RoomID: roomID, UserID: alice, Membership: MembershipJoin},
		{RoomID: roomID, UserID: bob, Membership: MembershipJoin},
		{RoomID: roomID, UserID: carol, Membership: MembershipJoin, DisplayName: profileStrPtr("Column Carol"), AvatarURL: profileStrPtr("mxc://remote.example/carol-old")},
		{RoomID: roomID, UserID: ghostID, Membership: MembershipJoin},
		{RoomID: roomID, UserID: dave, Membership: MembershipJoin, DisplayName: profileStrPtr("Column Dave")},
		{RoomID: roomID, UserID: erin, Membership: MembershipJoin},
	}
	require.NoError(t, db.GetDB().Create(&members).Error)
	states := []MatrixRoomState{
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: viewer, Content: map[string]any{"membership": "join"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: alice, Content: map[string]any{"membership": "join"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: bob, Content: map[string]any{"membership": "join", "displayname": "Room Bob"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: carol, Content: map[string]any{"membership": "join", "displayname": "State Carol", "avatar_url": "mxc://remote.example/carol"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: ghostID, Content: map[string]any{"membership": "join"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: dave, Content: map[string]any{"membership": "join"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: erin, Content: map[string]any{"membership": "join"}},
	}
	require.NoError(t, db.GetDB().Create(&states).Error)

	status, body := memberGET(t, "/rooms/"+url.PathEscape(roomID)+"/members", viewer)
	require.Equal(t, http.StatusOK, status)
	aliceContent := chunkContent(t, body, alice)
	require.Equal(t, "Local Alice", aliceContent["displayname"])
	require.Equal(t, "mxc://test.local/alicepic", aliceContent["avatar_url"])
	bobContent := chunkContent(t, body, bob)
	require.Equal(t, "Room Bob", bobContent["displayname"])
	require.Equal(t, "mxc://test.local/bobpic", bobContent["avatar_url"])
	carolContent := chunkContent(t, body, carol)
	require.Equal(t, "State Carol", carolContent["displayname"])
	require.Equal(t, "mxc://remote.example/carol", carolContent["avatar_url"])
	daveContent := chunkContent(t, body, dave)
	require.Equal(t, "Column Dave", daveContent["displayname"])
	ghostContent := chunkContent(t, body, ghostID)
	require.Contains(t, ghostContent["displayname"], "Luna")
	erinContent := chunkContent(t, body, erin)
	require.NotContains(t, erinContent, "displayname")
	require.NotEqual(t, "AP Erin", erinContent["displayname"])

	status, raw := memberGETRaw(t, "/rooms/"+url.PathEscape(roomID)+"/state", viewer)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Local Alice", stateContent(t, raw, alice)["displayname"])
	require.Equal(t, "mxc://test.local/alicepic", stateContent(t, raw, alice)["avatar_url"])
	require.Equal(t, "Room Bob", stateContent(t, raw, bob)["displayname"])
	require.Equal(t, "mxc://test.local/bobpic", stateContent(t, raw, bob)["avatar_url"])
	require.Contains(t, stateContent(t, raw, ghostID)["displayname"], "Luna")
	require.NotEqual(t, "AP Erin", stateContent(t, raw, erin)["displayname"])

	heroes := hs.Sync.slidingHeroes(roomID, viewer)
	require.GreaterOrEqual(t, len(heroes), 5)
	heroByID := map[string]slidingHero{}
	for _, hero := range heroes {
		heroByID[hero.UserID] = hero
	}
	require.Equal(t, "Local Alice", heroByID[alice].DisplayName)
	require.Equal(t, "mxc://test.local/alicepic", heroByID[alice].AvatarURL)
	require.Equal(t, "Room Bob", heroByID[bob].DisplayName)
	require.Equal(t, "State Carol", heroByID[carol].DisplayName)
	require.Equal(t, "mxc://remote.example/carol", heroByID[carol].AvatarURL)
	require.Contains(t, heroByID[ghostID].DisplayName, "Luna")

	required := hs.Sync.slidingCurrentState(roomID, viewer, []slidingStateSel{{Type: string(EventTypeRoomMember), Key: "*"}}, map[string]bool{})
	foundAlice := false
	for _, event := range required {
		if event != nil && event.StateKey != nil && *event.StateKey == alice {
			foundAlice = true
			require.Equal(t, "Local Alice", event.Content["displayname"])
			require.Equal(t, "mxc://test.local/alicepic", event.Content["avatar_url"])
		}
	}
	require.True(t, foundAlice)

	status, joined := memberGET(t, "/rooms/"+url.PathEscape(roomID)+"/joined_members", viewer)
	require.Equal(t, http.StatusOK, status)
	joinedAlice := joined["joined"].(map[string]any)[alice].(map[string]any)
	require.Equal(t, "Local Alice", joinedAlice["display_name"])
}

func TestAsyncJoinAndKnockStoreMemberProfiles(t *testing.T) {
	hs := createTestHomeServer(t)
	require.NoError(t, db.GetDB().AutoMigrate(&MatrixMedia{}))
	roomID := "!join-" + randomSuffix() + ":remote.example"
	user := "@bob:remote.example"
	key := user
	pdu := signedTestPDU(t, hs, roomID, user, "m.room.member", &key, map[string]any{
		"membership":  "join",
		"displayname": "Federated Bob",
		"avatar_url":  "mxc://remote.example/bob",
	})
	require.NoError(t, hs.Room.writeJoinBatch(context.Background(), roomID, []joinRemainderItem{{p: pdu, state: true}}))
	var member MatrixRoomMember
	require.NoError(t, db.GetDB().Where("room_id = ? AND user_id = ?", roomID, user).First(&member).Error)
	require.NotNil(t, member.DisplayName)
	require.Equal(t, "Federated Bob", *member.DisplayName)
	require.NotNil(t, member.AvatarURL)
	require.Equal(t, "mxc://remote.example/bob", *member.AvatarURL)
	require.NoError(t, hs.Room.writeJoinBatch(context.Background(), roomID, []joinRemainderItem{{p: pdu, state: true}}))
	var count int64
	require.NoError(t, db.GetDB().Model(&MatrixRoomMember{}).Where("room_id = ? AND user_id = ?", roomID, user).Count(&count).Error)
	require.Equal(t, int64(1), count)

	knockRoom := "!knock-" + randomSuffix() + ":remote.example"
	knocker := "@knocker:remote.example"
	knockKey := knocker
	knock := signedTestPDU(t, hs, knockRoom, knocker, "m.room.member", &knockKey, map[string]any{
		"membership":  "knock",
		"displayname": "Knocker",
		"avatar_url":  "mxc://remote.example/knocker",
	})
	require.NoError(t, hs.Room.persistKnockPreview(context.Background(), "remote.example", knock, nil))
	member = MatrixRoomMember{}
	require.NoError(t, db.GetDB().Where("room_id = ? AND user_id = ?", knockRoom, knocker).First(&member).Error)
	require.Equal(t, MembershipKnock, member.Membership)
	require.NotNil(t, member.DisplayName)
	require.Equal(t, "Knocker", *member.DisplayName)
	require.NotNil(t, member.AvatarURL)
	require.Equal(t, "mxc://remote.example/knocker", *member.AvatarURL)
}

func TestMemberProfileBackfillIsIdempotentBoundedAndSkippable(t *testing.T) {
	hs := createTestHomeServer(t)
	_ = hs
	previousBatch, previousBudget := memberProfileBackfillBatch, memberProfileBackfillBudget
	t.Cleanup(func() {
		memberProfileBackfillBatch = previousBatch
		memberProfileBackfillBudget = previousBudget
	})
	memberProfileBackfillBatch = 1
	roomID := "!backfill-" + randomSuffix() + ":test.local"
	keepName := "Keep Me"
	keepAvatar := "mxc://test.local/keep"
	setAvatar := "mxc://test.local/already"
	rows := []MatrixRoomMember{
		{RoomID: roomID, UserID: "@empty:remote.example", Membership: MembershipJoin},
		{RoomID: roomID, UserID: "@name-missing:remote.example", Membership: MembershipJoin, AvatarURL: &setAvatar},
		{RoomID: roomID, UserID: "@avatar-missing:remote.example", Membership: MembershipJoin, DisplayName: &keepName},
		{RoomID: roomID, UserID: "@full:remote.example", Membership: MembershipJoin, DisplayName: &keepName, AvatarURL: &keepAvatar},
	}
	require.NoError(t, db.GetDB().Create(&rows).Error)
	require.NoError(t, db.GetDB().Create(&[]MatrixRoomState{
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: "@empty:remote.example", Content: map[string]any{"membership": "join", "displayname": "Filled Name", "avatar_url": "mxc://remote.example/filled"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: "@name-missing:remote.example", Content: map[string]any{"membership": "join", "displayname": "Added Name", "avatar_url": "mxc://remote.example/replaced"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: "@avatar-missing:remote.example", Content: map[string]any{"membership": "join", "displayname": "Replaced Name", "avatar_url": "mxc://remote.example/added"}},
		{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: "@full:remote.example", Content: map[string]any{"membership": "join", "displayname": "Other Name", "avatar_url": "mxc://remote.example/other"}},
	}).Error)

	require.NoError(t, backfillMemberProfileColumns(db.GetDB()))
	require.NoError(t, backfillMemberProfileColumns(db.GetDB()))
	assertMemberProfile(t, roomID, "@empty:remote.example", "Filled Name", "mxc://remote.example/filled")
	assertMemberProfile(t, roomID, "@name-missing:remote.example", "Added Name", setAvatar)
	assertMemberProfile(t, roomID, "@avatar-missing:remote.example", keepName, "mxc://remote.example/added")
	assertMemberProfile(t, roomID, "@full:remote.example", keepName, keepAvatar)

	held := MatrixRoomMember{RoomID: roomID, UserID: "@held:remote.example", Membership: MembershipJoin}
	require.NoError(t, db.GetDB().Create(&held).Error)
	require.NoError(t, db.GetDB().Create(&MatrixRoomState{
		RoomID: roomID, EventType: EventTypeRoomMember, StateKey: held.UserID,
		Content: map[string]any{"membership": "join", "displayname": "Should Wait", "avatar_url": "mxc://remote.example/wait"},
	}).Error)
	memberProfileBackfillBudget = 0
	require.NoError(t, backfillMemberProfileColumns(db.GetDB()))
	var still MatrixRoomMember
	require.NoError(t, db.GetDB().Where("id = ?", held.ID).First(&still).Error)
	require.True(t, memberProfileTextEmpty(still.DisplayName))
	require.True(t, memberProfileTextEmpty(still.AvatarURL))
	memberProfileBackfillBudget = previousBudget
	require.NoError(t, backfillMemberProfileColumns(db.GetDB()))
	assertMemberProfile(t, roomID, held.UserID, "Should Wait", "mxc://remote.example/wait")

	startup := MatrixRoomMember{RoomID: roomID, UserID: "@startup:remote.example", Membership: MembershipJoin}
	require.NoError(t, db.GetDB().Create(&startup).Error)
	require.NoError(t, db.GetDB().Create(&MatrixRoomState{
		RoomID: roomID, EventType: EventTypeRoomMember, StateKey: startup.UserID,
		Content: map[string]any{"displayname": "Startup Name", "avatar_url": "mxc://remote.example/startup"},
	}).Error)
	require.NoError(t, autoMigrate())
	assertMemberProfile(t, roomID, startup.UserID, "Startup Name", "mxc://remote.example/startup")

	empty, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "no-matrix.db")), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	require.NoError(t, backfillMemberProfileColumns(empty))
	require.NoError(t, empty.Exec(`CREATE TABLE matrix_room_members (id integer primary key, room_id text)`).Error)
	require.NoError(t, empty.Exec(`CREATE TABLE matrix_room_state (id integer primary key, room_id text)`).Error)
	require.NoError(t, backfillMemberProfileColumns(empty))
}

func TestProfileEndpointsRejectRemoteAccountCollisions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := createTestHomeServer(t)
	require.NoError(t, db.GetDB().AutoMigrate(&models.Account{}, &MatrixMedia{}))
	cleanupProfileAccounts(t)
	remoteDomain := "ap.example"
	remoteID, localID := profileAccountIDs()
	require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: remoteID, Username: "alice", Domain: &remoteDomain, Acct: "alice@ap.example", DisplayName: "Remote AP", Avatar: "https://ap.example/a.png",
	}).Error)
	require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: localID, Username: "alice", Acct: "alice", DisplayName: "Local Alice", Avatar: "mxc://test.local/alicepic",
	}).Error)
	require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).Omit("Extra").Create(&models.Account{
		Id: localID + 4, Username: "fed", Domain: &remoteDomain, Acct: "fed@ap.example", DisplayName: "Hijacked Fed",
	}).Error)
	var remoteAlice, localAlice models.Account
	require.NoError(t, db.GetDB().Where("username = ? AND domain = ?", "alice", remoteDomain).First(&remoteAlice).Error)
	require.NoError(t, db.GetDB().Where("username = ? AND domain IS NULL", "alice").First(&localAlice).Error)
	require.Less(t, remoteAlice.Id, localAlice.Id)

	localID, err := hs.Auth.GetLocalAccountID("@alice:test.local")
	require.NoError(t, err)
	require.Equal(t, localAlice.Id, localID)
	_, err = hs.Auth.GetLocalAccountID("@alice:remote.example")
	require.Error(t, err)
	_, err = hs.Auth.GetLocalAccountID("@fed:test.local")
	require.Error(t, err)

	var seen []string
	original := newProfileFederationClient
	t.Cleanup(func() { newProfileFederationClient = original })
	newProfileFederationClient = func(server *HomeServer) *FederationClient {
		client := NewFederationClient(server)
		client.fedHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seen = append(seen, r.URL.RequestURI())
			require.Contains(t, r.Header.Get("Authorization"), "X-Matrix")
			require.Contains(t, r.Header.Get("Authorization"), "sig=")
			deadline, ok := r.Context().Deadline()
			require.True(t, ok)
			require.LessOrEqual(t, time.Until(deadline), 4*time.Second)
			userID := r.URL.Query().Get("user_id")
			if strings.Contains(userID, "@down:") || strings.Contains(userID, "@state:") || strings.Contains(userID, "@missing:") {
				return nil, errors.New("unreachable")
			}
			payload := `{"displayname":"Federated Name","avatar_url":"mxc://remote.example/fed"}`
			switch r.URL.Query().Get("field") {
			case "displayname":
				payload = `{"displayname":"Federated Name"}`
			case "avatar_url":
				payload = `{"avatar_url":"mxc://remote.example/fed"}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(payload)),
			}, nil
		})}
		return client
	}
	require.NoError(t, db.GetDB().Create(&MatrixRoomState{
		RoomID: "!remote-profile:test.local", EventType: EventTypeRoomMember, StateKey: "@state:remote.example",
		Content: map[string]any{"membership": "join", "displayname": "State Fallback", "avatar_url": "mxc://remote.example/state"},
	}).Error)

	status, profile := memberGET(t, "/profile/"+url.PathEscape("@alice:test.local"), "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Local Alice", profile["displayname"])
	require.Equal(t, "mxc://test.local/alicepic", profile["avatar_url"])
	require.NotEqual(t, "Remote AP", profile["displayname"])

	status, profile = memberGET(t, "/profile/"+url.PathEscape("@fed:remote.example"), "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Federated Name", profile["displayname"])
	require.Equal(t, "mxc://remote.example/fed", profile["avatar_url"])
	require.NotEqual(t, "Hijacked Fed", profile["displayname"])
	require.Contains(t, strings.Join(seen, " "), "/_matrix/federation/v1/query/profile")
	require.Contains(t, strings.Join(seen, " "), "user_id=")

	seen = nil
	status, profile = memberGET(t, "/profile/"+url.PathEscape("@fed:remote.example")+"/displayname", "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Federated Name", profile["displayname"])
	require.NotContains(t, profile, "avatar_url")
	require.Contains(t, strings.Join(seen, " "), "field=displayname")

	seen = nil
	status, profile = memberGET(t, "/profile/"+url.PathEscape("@fed:remote.example")+"/avatar_url", "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "mxc://remote.example/fed", profile["avatar_url"])
	require.NotContains(t, profile, "displayname")
	require.Contains(t, strings.Join(seen, " "), "field=avatar_url")

	status, profile = memberGET(t, "/profile/"+url.PathEscape("@state:remote.example"), "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "State Fallback", profile["displayname"])
	require.Equal(t, "mxc://remote.example/state", profile["avatar_url"])
	status, profile = memberGET(t, "/profile/"+url.PathEscape("@state:remote.example")+"/displayname", "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "State Fallback", profile["displayname"])

	status, profile = memberGET(t, "/profile/"+url.PathEscape("@missing:remote.example"), "")
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, "M_NOT_FOUND", profile["errcode"])

	status, _ = memberPUT(t, "/profile/"+url.PathEscape("@alice:remote.example")+"/displayname", "@alice:remote.example", `{"displayname":"Stolen"}`)
	require.Equal(t, http.StatusNotFound, status)
	status, _ = memberPUT(t, "/profile/"+url.PathEscape("@alice:remote.example")+"/avatar_url", "@alice:remote.example", `{"avatar_url":"mxc://test.local/stolen"}`)
	require.Equal(t, http.StatusNotFound, status)
	require.NoError(t, db.GetDB().First(&remoteAlice, remoteAlice.Id).Error)
	require.Equal(t, "Remote AP", remoteAlice.DisplayName)
	require.Equal(t, "https://ap.example/a.png", remoteAlice.Avatar)

	status, _ = memberPUT(t, "/profile/"+url.PathEscape("@alice:test.local")+"/displayname", "@alice:test.local", `{"displayname":"Renamed Alice"}`)
	require.Equal(t, http.StatusOK, status)
	status, _ = memberPUT(t, "/profile/"+url.PathEscape("@alice:test.local")+"/avatar_url", "@alice:test.local", `{"avatar_url":"mxc://test.local/newpic"}`)
	require.Equal(t, http.StatusOK, status)
	require.NoError(t, db.GetDB().First(&localAlice, localAlice.Id).Error)
	require.NoError(t, db.GetDB().First(&remoteAlice, remoteAlice.Id).Error)
	require.Equal(t, "Renamed Alice", localAlice.DisplayName)
	require.Equal(t, "mxc://test.local/newpic", localAlice.Avatar)
	require.Equal(t, "Remote AP", remoteAlice.DisplayName)
	require.Equal(t, "https://ap.example/a.png", remoteAlice.Avatar)

	status, profile = memberGET(t, "/profile/"+url.PathEscape("@alice:test.local")+"/displayname", "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Renamed Alice", profile["displayname"])
}

func TestBridgeChatControlProfileAndMembership(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := createTestHomeServer(t)
	control := "@_ap_bridge_chat_" + randomSuffix() + ":test.local"
	status, profile := memberGET(t, "/profile/"+url.PathEscape(control), "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, bridgeChatControlDisplayName, profile["displayname"])
	status, profile = memberGET(t, "/profile/"+url.PathEscape(control)+"/displayname", "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, bridgeChatControlDisplayName, profile["displayname"])
	status, profile = memberGET(t, "/profile/"+url.PathEscape(control)+"/avatar_url", "")
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, profile, "avatar_url")

	published, ok := hs.lookupPublishedProfile(context.Background(), control)
	require.True(t, ok)
	require.Equal(t, bridgeChatControlDisplayName, published.displayName)

	created, matrixErr := hs.Room.CreateRoom(control, &CreateRoomRequest{Preset: "private_chat", Visibility: "private"})
	require.Nil(t, matrixErr)
	var state MatrixRoomState
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, control).First(&state).Error)
	require.Equal(t, "join", state.Content["membership"])
	require.Equal(t, bridgeChatControlDisplayName, state.Content["displayname"])
	var member MatrixRoomMember
	require.NoError(t, db.GetDB().Where("room_id = ? AND user_id = ?", created.RoomID, control).First(&member).Error)
	require.NotNil(t, member.DisplayName)
	require.Equal(t, bridgeChatControlDisplayName, *member.DisplayName)

	status, profile = memberGET(t, "/profile/"+url.PathEscape("@_ap_bridge_chat_other:remote.example"), "")
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, "M_NOT_FOUND", profile["errcode"])
}

func TestFederationClientQueryProfileSignsRequest(t *testing.T) {
	var got *http.Request
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"displayname":"Remote Pat","avatar_url":"mxc://remote.example/pat"}`))
	}))
	t.Cleanup(server.Close)
	client, addr := newTLSFederationClient(server)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	body, err := client.QueryProfile(ctx, addr, "@pat:remote.example", "displayname")
	require.NoError(t, err)
	require.Equal(t, "Remote Pat", body["displayname"])
	require.NotNil(t, got)
	require.Equal(t, "/_matrix/federation/v1/query/profile", got.URL.Path)
	require.Equal(t, "@pat:remote.example", got.URL.Query().Get("user_id"))
	require.Equal(t, "displayname", got.URL.Query().Get("field"))
	require.Contains(t, got.Header.Get("Authorization"), "X-Matrix")
	require.Contains(t, got.Header.Get("Authorization"), "sig=")
}

func signedTestPDU(t *testing.T, hs *HomeServer, roomID, sender, eventType string, stateKey *string, content map[string]any) gmsl.PDU {
	t.Helper()
	version, err := gmsl.GetRoomVersion("10")
	require.NoError(t, err)
	builder := version.NewEventBuilder()
	builder.RoomID = roomID
	builder.SenderID = sender
	builder.Type = eventType
	builder.StateKey = stateKey
	builder.Depth = 1
	require.NoError(t, builder.SetContent(content))
	pdu, err := builder.Build(time.Now(), spec.ServerName(hs.Config.ServerName), gmsl.KeyID(hs.keyID), hs.privateKey)
	require.NoError(t, err)
	return pdu
}

func memberEngine() *gin.Engine {
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if user := c.GetHeader("X-User"); user != "" {
			c.Set("user_id", user)
		}
		c.Next()
	})
	router.GET("/profile/:userId", handleGetProfile)
	router.GET("/profile/:userId/displayname", handleGetDisplayName)
	router.GET("/profile/:userId/avatar_url", handleGetAvatarURL)
	router.PUT("/profile/:userId/displayname", handleSetDisplayName)
	router.PUT("/profile/:userId/avatar_url", handleSetAvatarURL)
	router.GET("/rooms/:roomId/members", handleGetRoomMembers)
	router.GET("/rooms/:roomId/joined_members", handleGetJoinedMembers)
	router.GET("/rooms/:roomId/state", handleGetRoomState)
	return router
}

func memberGET(t *testing.T, path, user string) (int, map[string]any) {
	t.Helper()
	status, raw := memberGETRaw(t, path, user)
	body := map[string]any{}
	if len(raw) > 0 {
		require.NoError(t, json.Unmarshal(raw, &body))
	}
	return status, body
}

func memberGETRaw(t *testing.T, path, user string) (int, []byte) {
	t.Helper()
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if user != "" {
		request.Header.Set("X-User", user)
	}
	memberEngine().ServeHTTP(response, request)
	return response.Code, response.Body.Bytes()
}

func memberPUT(t *testing.T, path, user, payload string) (int, map[string]any) {
	t.Helper()
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, path, bytes.NewBufferString(payload))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-User", user)
	memberEngine().ServeHTTP(response, request)
	body := map[string]any{}
	if response.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	}
	return response.Code, body
}

func chunkContent(t *testing.T, body map[string]any, user string) map[string]any {
	t.Helper()
	chunk, ok := body["chunk"].([]any)
	require.True(t, ok)
	for _, item := range chunk {
		event, ok := item.(map[string]any)
		require.True(t, ok)
		if event["state_key"] == user {
			content, ok := event["content"].(map[string]any)
			require.True(t, ok)
			return content
		}
	}
	t.Fatalf("member %s missing", user)
	return nil
}

func stateContent(t *testing.T, raw []byte, user string) map[string]any {
	t.Helper()
	var events []map[string]any
	require.NoError(t, json.Unmarshal(raw, &events))
	for _, event := range events {
		if event["type"] == "m.room.member" && event["state_key"] == user {
			content, ok := event["content"].(map[string]any)
			require.True(t, ok)
			return content
		}
	}
	t.Fatalf("state for %s missing", user)
	return nil
}

func assertMemberProfile(t *testing.T, roomID, user, name, avatar string) {
	t.Helper()
	var member MatrixRoomMember
	require.NoError(t, db.GetDB().Where("room_id = ? AND user_id = ?", roomID, user).First(&member).Error)
	require.NotNil(t, member.DisplayName)
	require.Equal(t, name, *member.DisplayName)
	require.NotNil(t, member.AvatarURL)
	require.Equal(t, avatar, *member.AvatarURL)
}

func profileStrPtr(value string) *string { return &value }

func profileAccountIDs() (remoteID, localID uint64) {
	base := uint64(time.Now().UnixNano()%1_000_000_000) + 50_000_000
	return base, base + 1
}

func cleanupProfileAccounts(t *testing.T) {
	t.Helper()
	names := []string{"alice", "bob", "erin", "luna", "fed"}
	wipe := func() {
		_ = db.GetDB().Unscoped().Where("username IN ?", names).Delete(&models.Account{}).Error
	}
	wipe()
	t.Cleanup(wipe)
}
