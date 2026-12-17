package homeserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/db"
	"github.com/stretchr/testify/require"
)

func slidingUser(name string) string {
	return fmt.Sprintf("@%s-%d:test.local", name, time.Now().UnixNano())
}

func slidingHS(t *testing.T) *HomeServer {
	t.Helper()
	hs := createTestHomeServer(t)
	hs.Config.Enabled = true
	hs.SyncNotifier = NewSyncNotifier()
	hs.KeyStore = &KeyStore{hs: hs}
	hs.DeviceList = NewDeviceListService(hs)
	require.NoError(t, db.GetDB().AutoMigrate(&DeviceListChange{}, &MatrixDeviceKey{}, &MatrixOneTimeKey{}, &MatrixCrossSigningKey{}, &MatrixRoomTag{}))
	resetSlidingSyncForTest()
	t.Cleanup(resetSlidingSyncForTest)
	return hs
}

func slidingPost(t *testing.T, user, device, rawQuery string, body any) (int, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	payload := []byte(`{}`)
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		payload = encoded
	}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, slidingSyncPath+"?"+rawQuery, bytes.NewReader(payload))
	ctx.Request.Header.Set("Content-Type", "application/json")
	ctx.Set("user_id", user)
	ctx.Set("device_id", device)
	handleSlidingSync(ctx)
	resp := map[string]any{}
	if recorder.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
	}
	return recorder.Code, resp
}

func slidingListBody(limit int, state []any, filters map[string]any) map[string]any {
	list := map[string]any{
		"ranges":         []any{[]any{0, 19}},
		"timeline_limit": limit,
		"required_state": state,
	}
	if filters != nil {
		list["filters"] = filters
	}
	return map[string]any{"conn_id": "main", "lists": map[string]any{"rooms": list}}
}

func listResult(t *testing.T, resp map[string]any, name string) map[string]any {
	t.Helper()
	lists, ok := resp["lists"].(map[string]any)
	require.True(t, ok)
	item, ok := lists[name].(map[string]any)
	require.True(t, ok)
	return item
}

func syncRoomIDs(t *testing.T, resp map[string]any, name string) []string {
	t.Helper()
	ops, _ := listResult(t, resp, name)["ops"].([]any)
	ids := make([]string, 0)
	for _, raw := range ops {
		op := raw.(map[string]any)
		switch op["op"] {
		case "SYNC":
			rawIDs, _ := op["room_ids"].([]any)
			for _, id := range rawIDs {
				ids = append(ids, id.(string))
			}
		case "INSERT":
			if id, ok := op["room_id"].(string); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func roomObject(t *testing.T, resp map[string]any, roomID string) map[string]any {
	t.Helper()
	rooms, ok := resp["rooms"].(map[string]any)
	require.True(t, ok, "rooms missing: %s", resp)
	room, ok := rooms[roomID].(map[string]any)
	require.True(t, ok, "room %s missing", roomID)
	return room
}

func stateKeysOf(t *testing.T, room map[string]any, eventType string) []string {
	t.Helper()
	raw, _ := room["required_state"].([]any)
	keys := make([]string, 0)
	for _, item := range raw {
		ev := item.(map[string]any)
		if ev["type"] == eventType {
			key, _ := ev["state_key"].(string)
			keys = append(keys, key)
		}
	}
	return keys
}

func setCreateTS(t *testing.T, roomID string, ts int64) {
	t.Helper()
	require.NoError(t, db.GetDB().Model(&MatrixEvent{}).Where("room_id = ? AND event_type = ?", roomID, EventTypeRoomCreate).Update("origin_server_ts", ts).Error)
}

func TestSlidingSyncVersionsAndAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/_matrix/client/versions", nil)
	handleVersions(ctx)
	var body map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	unstable := body["unstable_features"].(map[string]any)
	require.Equal(t, true, unstable["org.matrix.simplified_msc3575"])

	router := gin.New()
	router.POST(slidingSyncPath, matrixAuthMiddleware(), handleSlidingSync)
	missing := httptest.NewRecorder()
	router.ServeHTTP(missing, httptest.NewRequest(http.MethodPost, slidingSyncPath, bytes.NewReader([]byte(`{}`))))
	require.Equal(t, http.StatusUnauthorized, missing.Code)
	require.Contains(t, missing.Body.String(), "M_MISSING_TOKEN")
}

func TestSlidingListOpsAndStateSelectors(t *testing.T) {
	ranges := [][2]int{{0, 19}}
	ops, window := slidingListOps(true, false, nil, nil, ranges, []string{"!a:example.com", "!b:example.com"})
	require.Equal(t, []string{"!a:example.com", "!b:example.com"}, window)
	require.Equal(t, "SYNC", ops[0].Op)
	require.Equal(t, []string{"!a:example.com", "!b:example.com"}, ops[0].RoomIDs)

	inserted, _ := slidingListOps(false, false, ranges, []string{"!a:example.com"}, ranges, []string{"!b:example.com", "!a:example.com"})
	require.Equal(t, "INSERT", inserted[0].Op)
	require.Equal(t, 0, *inserted[0].Index)
	require.Equal(t, "!b:example.com", inserted[0].RoomID)

	deleted, _ := slidingListOps(false, false, ranges, []string{"!b:example.com", "!a:example.com"}, ranges, []string{"!a:example.com"})
	require.Equal(t, "DELETE", deleted[0].Op)
	require.Equal(t, 0, *deleted[0].Index)

	reordered, _ := slidingListOps(false, false, ranges, []string{"!a:example.com", "!b:example.com"}, ranges, []string{"!b:example.com", "!a:example.com"})
	require.Equal(t, "INVALIDATE", reordered[0].Op)
	require.Equal(t, "SYNC", reordered[1].Op)

	lazy := map[string]bool{"@alice:example.com": true, "@bob:example.com": true}
	me := slidingStateSel{Type: "m.room.member", Key: "$ME"}
	lazySel := slidingStateSel{Type: "m.room.member", Key: "$LAZY"}
	all := slidingStateSel{Type: "*", Key: "*"}
	require.True(t, slidingStateMatch("m.room.member", "@alice:example.com", me, "@alice:example.com", nil))
	require.False(t, slidingStateMatch("m.room.member", "@bob:example.com", me, "@alice:example.com", nil))
	require.True(t, slidingStateMatch("m.room.member", "@bob:example.com", lazySel, "@alice:example.com", lazy))
	require.False(t, slidingStateMatch("m.room.member", "@carol:example.com", lazySel, "@alice:example.com", lazy))
	require.True(t, slidingStateMatch("m.room.name", "", all, "@alice:example.com", nil))
	require.False(t, slidingStateMatch("m.room.name", "", slidingStateSel{Type: "m.room.member", Key: "*"}, "@alice:example.com", nil))
}

func TestSlidingSyncInitialIncrementalAndUnknownPos(t *testing.T) {
	hs := slidingHS(t)
	alice := slidingUser("ss-init")
	bob := slidingUser("ss-init-bob")
	room := createRoomWithUser(t, hs, alice)
	joinUser(t, hs, room, bob)
	sendMessage(t, hs, room, alice, "one")
	sendMessage(t, hs, room, alice, "two")
	sendMessage(t, hs, room, alice, "three")

	body := slidingListBody(1, []any{[]any{"m.room.member", "$ME"}, []any{"m.room.create", ""}}, nil)
	code, resp := slidingPost(t, alice, "DEV", "conn_id=main&timeout=0", body)
	require.Equal(t, http.StatusOK, code)
	pos, _ := resp["pos"].(string)
	require.NotEmpty(t, pos)
	require.Equal(t, float64(1), listResult(t, resp, "rooms")["count"])
	require.Equal(t, []string{room}, syncRoomIDs(t, resp, "rooms"))
	initial := roomObject(t, resp, room)
	require.Equal(t, true, initial["initial"])
	require.Equal(t, true, initial["limited"])
	timeline := initial["timeline"].([]any)
	require.Len(t, timeline, 1)
	require.NotEmpty(t, initial["prev_batch"])
	require.Equal(t, []string{alice}, stateKeysOf(t, initial, "m.room.member"))
	require.NotContains(t, stateKeysOf(t, initial, "m.room.member"), bob)
	require.Equal(t, "join", initial["membership"])
	require.Contains(t, initial, "notification_count")
	require.Contains(t, initial, "bump_stamp")

	code, bad := slidingPost(t, alice, "DEV", "pos=not-a-real-pos&conn_id=main", body)
	require.Equal(t, http.StatusBadRequest, code)
	require.Equal(t, "M_UNKNOWN_POS", bad["errcode"])

	sendMessage(t, hs, room, bob, "four")
	code, next := slidingPost(t, alice, "DEV", "pos="+url.QueryEscape(pos)+"&conn_id=main&timeout=0", body)
	require.Equal(t, http.StatusOK, code)
	require.NotEqual(t, pos, next["pos"])
	updated := roomObject(t, next, room)
	require.NotEqual(t, true, updated["initial"])
	require.NotEmpty(t, updated["timeline"])

	code, wildcard := slidingPost(t, alice, "DEV", "conn_id=other&timeout=0", slidingListBody(5, []any{[]any{"*", "*"}}, nil))
	require.Equal(t, http.StatusOK, code)
	full := roomObject(t, wildcard, room)
	require.Contains(t, stateKeysOf(t, full, "m.room.member"), bob)
	require.GreaterOrEqual(t, len(full["timeline"].([]any)), 2)
}

func TestSlidingSyncFiltersRangesSortAndSubscription(t *testing.T) {
	hs := slidingHS(t)
	alice := slidingUser("ss-filter")
	bob := slidingUser("ss-filter-bob")
	dm := createPrivateRoom(t, hs, alice)
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", dm).Update("is_direct", true).Error)
	plain := createRoomWithUser(t, hs, alice)
	encrypted := createRoomWithUser(t, hs, alice)
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", encrypted).Update("is_encrypted", true).Error)
	space := createRoomWithUser(t, hs, alice)
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", space).Update("room_type", "m.space").Error)
	setCreateTS(t, plain, 100)
	setCreateTS(t, dm, 200)
	setCreateTS(t, encrypted, 300)
	setCreateTS(t, space, 400)
	message := sendMessage(t, hs, plain, alice, "bump")
	require.NoError(t, db.GetDB().Model(&MatrixEvent{}).Where("event_id = ?", message).Update("origin_server_ts", 900).Error)
	require.NoError(t, db.GetDB().Create(&MatrixAccountData{
		UserID:   alice,
		DataType: "m.direct",
		Content:  map[string]any{bob: []any{dm}},
	}).Error)
	require.NoError(t, db.GetDB().Create(&MatrixRoomTag{UserID: alice, RoomID: plain, Tag: "m.favourite"}).Error)

	onlyDM := slidingListBody(1, []any{[]any{"m.room.create", ""}}, map[string]any{"is_dm": true})
	code, resp := slidingPost(t, alice, "DEV", "conn_id=dm&timeout=0", onlyDM)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{dm}, syncRoomIDs(t, resp, "rooms"))

	notSpace := slidingListBody(1, []any{[]any{"m.room.create", ""}}, map[string]any{"not_room_types": []any{"m.space"}})
	_, resp = slidingPost(t, alice, "DEV", "conn_id=space&timeout=0", notSpace)
	ids := syncRoomIDs(t, resp, "rooms")
	require.NotContains(t, ids, space)
	require.Contains(t, ids, plain)

	onlyEncrypted := slidingListBody(1, []any{[]any{"m.room.create", ""}}, map[string]any{"is_encrypted": true})
	_, resp = slidingPost(t, alice, "DEV", "conn_id=enc&timeout=0", onlyEncrypted)
	require.Equal(t, []string{encrypted}, syncRoomIDs(t, resp, "rooms"))

	favourites := slidingListBody(1, []any{[]any{"m.room.create", ""}}, map[string]any{"tags": []any{"m.favourite"}, "not_tags": []any{"m.lowpriority"}})
	_, resp = slidingPost(t, alice, "DEV", "conn_id=tags&timeout=0", favourites)
	require.Equal(t, []string{plain}, syncRoomIDs(t, resp, "rooms"))

	ranged := map[string]any{"conn_id": "order", "lists": map[string]any{"rooms": map[string]any{
		"ranges": []any{[]any{1, 2}}, "timeline_limit": 1, "required_state": []any{}, "sort": []any{"bump_stamp"},
	}}}
	_, resp = slidingPost(t, alice, "DEV", "conn_id=order&timeout=0", ranged)
	require.Equal(t, float64(4), listResult(t, resp, "rooms")["count"])
	window := syncRoomIDs(t, resp, "rooms")
	require.Len(t, window, 2)
	require.NotContains(t, window, plain)

	inviteRoom := createPrivateRoom(t, hs, bob)
	require.Nil(t, hs.Room.InviteUser(inviteRoom, bob, &InviteUserRequest{UserID: alice}))
	invites := slidingListBody(1, []any{}, map[string]any{"is_invite": true})
	_, resp = slidingPost(t, alice, "DEV", "conn_id=inv&timeout=0", invites)
	require.Equal(t, []string{inviteRoom}, syncRoomIDs(t, resp, "rooms"))
	invited := roomObject(t, resp, inviteRoom)
	require.Equal(t, "invite", invited["membership"])
	require.NotEmpty(t, invited["invite_state"])

	sub := map[string]any{
		"conn_id": "sub",
		"lists": map[string]any{"rooms": map[string]any{
			"ranges": []any{[]any{0, 0}}, "timeline_limit": 1, "required_state": []any{[]any{"m.room.create", ""}},
		}},
		"room_subscriptions": map[string]any{
			plain: map[string]any{"timeline_limit": 10, "required_state": []any{[]any{"m.room.create", ""}}},
		},
	}
	_, resp = slidingPost(t, alice, "DEV", "conn_id=sub&timeout=0", sub)
	subscribed := roomObject(t, resp, plain)
	require.GreaterOrEqual(t, len(subscribed["timeline"].([]any)), 2)

	// Sticky parameters survive a request that omits lists.
	_, first := slidingPost(t, alice, "DEV", "conn_id=sticky&timeout=0", onlyDM)
	pos := first["pos"].(string)
	extra := createPrivateRoom(t, hs, alice)
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", extra).Update("is_direct", true).Error)
	_, sticky := slidingPost(t, alice, "DEV", "pos="+url.QueryEscape(pos)+"&conn_id=sticky&timeout=0", map[string]any{})
	require.Contains(t, syncRoomIDs(t, sticky, "rooms"), extra)
	require.NotContains(t, syncRoomIDs(t, sticky, "rooms"), plain)
}

func TestSlidingSyncExtensions(t *testing.T) {
	hs := slidingHS(t)
	alice := slidingUser("ss-ext")
	bob := slidingUser("ss-ext-bob")
	room := createRoomWithUser(t, hs, alice)
	joinUser(t, hs, room, bob)
	eventID := sendMessage(t, hs, room, alice, "hello "+alice)
	require.NoError(t, db.GetDB().Create(&MatrixOneTimeKey{
		UserID: alice, DeviceID: "DEV", KeyID: "k1", Algorithm: "signed_curve25519", PublicKey: `"abc"`, CreatedAt: time.Now(),
	}).Error)
	require.NoError(t, db.GetDB().Create(&MatrixAccountData{
		UserID: alice, DataType: "m.direct", Content: map[string]any{bob: []any{room}},
	}).Error)
	require.NoError(t, db.GetDB().Create(&MatrixAccountData{
		UserID: alice, RoomID: &room, DataType: "m.fully_read", Content: map[string]any{"event_id": eventID},
	}).Error)
	require.NoError(t, db.GetDB().Create(&MatrixReceipt{
		RoomID: room, EventID: eventID, UserID: bob, ReceiptType: "m.read", TS: time.Now().UnixMilli(),
	}).Error)
	require.Nil(t, hs.Sync.SetTyping(room, bob, true, 60000))
	require.NoError(t, db.GetDB().Create(&MatrixToDeviceMessage{
		Sender: bob, TargetUser: alice, TargetDevice: "DEV", EventType: "m.room.encrypted", Content: map[string]any{"body": "secret"},
	}).Error)

	body := map[string]any{
		"conn_id": "ext",
		"lists": map[string]any{"rooms": map[string]any{
			"ranges": []any{[]any{0, 19}}, "timeline_limit": 1,
			"required_state": []any{[]any{"m.room.member", "$LAZY"}, []any{"m.room.member", "$ME"}},
		}},
		"extensions": map[string]any{
			"e2ee":         map[string]any{"enabled": true},
			"to_device":    map[string]any{"enabled": true, "limit": 10},
			"account_data": map[string]any{"enabled": true, "lists": []any{"rooms"}},
			"receipts":     map[string]any{"enabled": true, "lists": []any{"rooms"}},
			"typing":       map[string]any{"enabled": true, "lists": []any{"rooms"}},
		},
	}
	code, resp := slidingPost(t, alice, "DEV", "conn_id=ext&timeout=0", body)
	require.Equal(t, http.StatusOK, code)
	ext := resp["extensions"].(map[string]any)
	e2ee := ext["e2ee"].(map[string]any)
	changed := e2ee["device_lists"].(map[string]any)["changed"].([]any)
	require.Contains(t, changed, alice)
	counts := e2ee["device_one_time_keys_count"].(map[string]any)
	require.Equal(t, float64(1), counts["signed_curve25519"])
	require.NotNil(t, e2ee["device_unused_fallback_key_types"])
	toDevice := ext["to_device"].(map[string]any)
	require.Len(t, toDevice["events"].([]any), 1)
	nextBatch := toDevice["next_batch"].(string)
	require.NotEmpty(t, nextBatch)
	var left int64
	require.NoError(t, db.GetDB().Model(&MatrixToDeviceMessage{}).Where("target_user = ?", alice).Count(&left).Error)
	require.Equal(t, int64(1), left)

	global := ext["account_data"].(map[string]any)["global"].([]any)
	foundDirect := false
	for _, raw := range global {
		if raw.(map[string]any)["type"] == "m.direct" {
			foundDirect = true
		}
	}
	require.True(t, foundDirect)
	roomData := ext["account_data"].(map[string]any)["rooms"].(map[string]any)[room].([]any)
	require.Equal(t, "m.fully_read", roomData[0].(map[string]any)["type"])
	receipt := ext["receipts"].(map[string]any)["rooms"].(map[string]any)[room].(map[string]any)
	require.Equal(t, "m.receipt", receipt["type"])
	typing := ext["typing"].(map[string]any)["rooms"].(map[string]any)[room].(map[string]any)
	require.Contains(t, typing["content"].(map[string]any)["user_ids"], bob)
	lazyRoom := roomObject(t, resp, room)
	require.Contains(t, stateKeysOf(t, lazyRoom, "m.room.member"), alice)
	require.Contains(t, stateKeysOf(t, lazyRoom, "m.room.member"), bob)

	pos := resp["pos"].(string)
	_, again := slidingPost(t, alice, "DEV", "pos="+url.QueryEscape(pos)+"&conn_id=ext&timeout=0", map[string]any{})
	againExt := again["extensions"].(map[string]any)
	againDevice := againExt["to_device"].(map[string]any)
	require.Len(t, againDevice["events"].([]any), 1)
	require.NoError(t, db.GetDB().Model(&MatrixToDeviceMessage{}).Where("target_user = ?", alice).Count(&left).Error)
	require.Equal(t, int64(1), left)
	e2eeAgain := againExt["e2ee"].(map[string]any)
	if lists, ok := e2eeAgain["device_lists"].(map[string]any); ok {
		changedAgain, _ := lists["changed"].([]any)
		require.NotContains(t, changedAgain, alice)
	}

	ackedBody := map[string]any{"extensions": map[string]any{"to_device": map[string]any{"since": nextBatch}}}
	pos = again["pos"].(string)
	_, acked := slidingPost(t, alice, "DEV", "pos="+url.QueryEscape(pos)+"&conn_id=ext&timeout=0", ackedBody)
	if to, ok := acked["extensions"].(map[string]any)["to_device"].(map[string]any); ok {
		events, _ := to["events"].([]any)
		require.Empty(t, events)
	}
	require.NoError(t, db.GetDB().Model(&MatrixToDeviceMessage{}).Where("target_user = ?", alice).Count(&left).Error)
	require.Zero(t, left)

	require.NoError(t, db.GetDB().Create(&DeviceListChange{
		UserID: alice, DeviceID: "DEV", StreamID: 1, ChangeType: "changed", ChangedAt: time.Now().Add(time.Second).UnixMilli(), SyncedTo: "[]",
	}).Error)
	pos = acked["pos"].(string)
	_, changedSync := slidingPost(t, alice, "DEV", "pos="+url.QueryEscape(pos)+"&conn_id=ext&timeout=0", map[string]any{})
	changedLists := changedSync["extensions"].(map[string]any)["e2ee"].(map[string]any)["device_lists"].(map[string]any)["changed"].([]any)
	require.Contains(t, changedLists, alice)
}

func TestSlidingSyncLongPollWakeAndEviction(t *testing.T) {
	hs := slidingHS(t)
	alice := slidingUser("ss-poll")
	require.NoError(t, db.GetDB().Create(&MatrixUserSession{UserID: alice, DeviceID: "DEV", AccessToken: "token-" + alice}).Error)
	room := createRoomWithUser(t, hs, alice)
	body := slidingListBody(5, []any{[]any{"m.room.create", ""}}, nil)
	_, first := slidingPost(t, alice, "DEV", "conn_id=poll&timeout=0", body)
	pos := first["pos"].(string)

	entered := make(chan struct{})
	slidingBeforeWait = func() { close(entered) }
	type result struct {
		code int
		body map[string]any
	}
	done := make(chan result, 1)
	go func() {
		code, resp := slidingPost(t, alice, "DEV", "pos="+url.QueryEscape(pos)+"&timeout=2000&conn_id=poll", body)
		done <- result{code, resp}
	}()
	select {
	case <-entered:
	case got := <-done:
		raw, _ := json.Marshal(got.body)
		t.Fatalf("returned before long poll: %d %s", got.code, raw)
	case <-time.After(2 * time.Second):
		t.Fatal("incremental sync did not start long polling")
	}
	sendMessage(t, hs, room, alice, "wake")
	select {
	case got := <-done:
		require.Equal(t, http.StatusOK, got.code)
		require.Contains(t, got.body["rooms"], room)
	case <-time.After(3 * time.Second):
		t.Fatal("long poll was not woken by the new event")
	}

	slidingConnTTL = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	code, expired := slidingPost(t, alice, "DEV", "pos="+url.QueryEscape(pos)+"&conn_id=poll&timeout=0", body)
	require.Equal(t, http.StatusBadRequest, code)
	require.Equal(t, "M_UNKNOWN_POS", expired["errcode"])
	require.Zero(t, slidingConnCount())

	slidingConnTTL = time.Minute
	slidingMaxPerDevice = 1
	_, kept := slidingPost(t, alice, "DEV", "conn_id=one&timeout=0", body)
	_, _ = slidingPost(t, alice, "DEV", "conn_id=two&timeout=0", body)
	code, evicted := slidingPost(t, alice, "DEV", "pos="+url.QueryEscape(kept["pos"].(string))+"&conn_id=one&timeout=0", body)
	require.Equal(t, http.StatusBadRequest, code)
	require.Equal(t, "M_UNKNOWN_POS", evicted["errcode"])
	require.Equal(t, 1, slidingConnCount())
}
