package homeserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/log"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/storage"
	gmsl "github.com/matrix-org/gomatrixserverlib"
	"github.com/matrix-org/gomatrixserverlib/spec"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setMemberJoinStamp(t *testing.T, roomID, userID string, ts, depth int64, stream uint64) {
	t.Helper()
	result := db.GetDB().Model(&MatrixEvent{}).
		Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomMember, userID).
		Updates(map[string]any{"origin_server_ts": ts, "depth": depth, "stream_position": stream})
	require.NoError(t, result.Error)
	require.NotZero(t, result.RowsAffected)
}

func setJoinedAvatar(t *testing.T, hs *HomeServer, roomID, userID, mxc, name string) {
	t.Helper()
	var state MatrixRoomState
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomMember, userID).First(&state).Error)
	content := map[string]any{}
	for key, value := range state.Content {
		content[key] = value
	}
	content["membership"] = "join"
	content["avatar_url"] = mxc
	if name != "" {
		content["displayname"] = name
	}
	_, me := hs.Event.SendRoomEvent(roomID, userID, string(EventTypeRoomMember), nil, content, &userID)
	require.Nil(t, me)
}

func roomAvatarState(t *testing.T, roomID string) MatrixRoomState {
	t.Helper()
	var state MatrixRoomState
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, "m.room.avatar", "").First(&state).Error)
	return state
}

func useAvatarStorage(t *testing.T) {
	t.Helper()
	restore := storage.SetDefault(&storage.LocalBackend{Root: t.TempDir()})
	t.Cleanup(restore)
}

func storeTestAvatar(t *testing.T, hs *HomeServer, userID string, fill color.RGBA) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 30, 18))
	draw.Draw(img, img.Bounds(), &image.Uniform{fill}, image.Point{}, draw.Src)
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	sum := sha256.Sum256(buf.Bytes())
	key := "matrix/local/test-avatars/" + hex.EncodeToString(sum[:8]) + ".png"
	require.NoError(t, storage.Default().Put(context.Background(), key, bytes.NewReader(buf.Bytes()), int64(buf.Len()), "image/png"))
	media := MatrixMedia{MediaID: generateMediaID(), ServerName: hs.Config.ServerName, UploaderID: userID, FilePath: key, FileName: "avatar.png", ContentType: "image/png", FileSize: int64(buf.Len())}
	require.NoError(t, db.GetDB().Create(&media).Error)
	return "mxc://" + hs.Config.ServerName + "/" + media.MediaID
}

func createBridgePair(t *testing.T, hs *HomeServer, kind string) string {
	t.Helper()
	alice, bob := "@alice:test.local", "@bob:test.local"
	var creator, roomID string
	if kind == "apchat" {
		creator = "@_ap_bridge_chat_pair:test.local"
		roomID = "!apchat_pair:test.local"
	} else {
		hash := strings.Repeat("ab", 32)
		creator = "@_ap_bridge_" + hash + ":test.local"
		roomID = "!apdm_" + hash + ":test.local"
	}
	created, me := hs.Room.CreateRoom(creator, &CreateRoomRequest{
		bridgeRoomID: roomID,
		Preset:       "private_chat",
		Invite:       []string{alice, bob},
		PowerLevelContentOverride: &PowerLevelContent{
			Users:        map[string]int64{creator: 100},
			StateDefault: 100,
			Invite:       100,
			Kick:         100,
			Ban:          100,
			Redact:       100,
		},
	})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(alice, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(bob, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	return created.RoomID
}

func assertGeneratedAvatar(t *testing.T, hs *HomeServer, roomID, wantURL, wantSender string) {
	t.Helper()
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), roomID))
	state := roomAvatarState(t, roomID)
	require.Equal(t, wantURL, state.Content["url"])
	require.Equal(t, wantURL, state.Content[bridgeGeneratedRoomAvatarKey])
	require.NotEmpty(t, state.Content[roomAvatarFingerprintKey])
	var event MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", state.EventID).First(&event).Error)
	require.Equal(t, wantSender, event.Sender)
}

func TestGroupAvatarLayoutsAndDimensions(t *testing.T) {
	cases := []struct {
		count int
		rows  []int
	}{
		{3, []int{1, 2}},
		{4, []int{2, 2}},
		{5, []int{2, 3}},
		{6, []int{3, 3}},
		{7, []int{1, 3, 3}},
		{8, []int{2, 3, 3}},
		{9, []int{3, 3, 3}},
		{12, []int{3, 3, 3}},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d", tc.count), func(t *testing.T) {
			shown := tc.count
			if shown > 9 {
				shown = 9
			}
			rects := groupAvatarPlacements(tc.count)
			require.Len(t, rects, shown)
			size := rects[0].Dx()
			require.Equal(t, size, rects[0].Dy())
			minY, maxY := rects[0].Min.Y, rects[0].Max.Y
			for _, rect := range rects {
				require.Equal(t, size, rect.Dx())
				require.Equal(t, size, rect.Dy())
				require.GreaterOrEqual(t, rect.Min.X, groupAvatarPad)
				require.GreaterOrEqual(t, rect.Min.Y, groupAvatarPad)
				require.LessOrEqual(t, rect.Max.X, groupAvatarCanvas-groupAvatarPad)
				require.LessOrEqual(t, rect.Max.Y, groupAvatarCanvas-groupAvatarPad)
				if rect.Min.Y < minY {
					minY = rect.Min.Y
				}
				if rect.Max.Y > maxY {
					maxY = rect.Max.Y
				}
			}
			require.Equal(t, minY, groupAvatarCanvas-maxY, "rows are centered vertically")
			rows := map[int][]image.Rectangle{}
			order := []int{}
			for _, rect := range rects {
				if _, ok := rows[rect.Min.Y]; !ok {
					order = append(order, rect.Min.Y)
				}
				rows[rect.Min.Y] = append(rows[rect.Min.Y], rect)
			}
			require.Len(t, order, len(tc.rows))
			for i, y := range order {
				row := rows[y]
				require.Len(t, row, tc.rows[i])
				left := row[0].Min.X
				right := groupAvatarCanvas - row[len(row)-1].Max.X
				delta := left - right
				if delta < 0 {
					delta = -delta
				}
				require.LessOrEqual(t, delta, 1, "short rows are centered")
				for j := 1; j < len(row); j++ {
					require.Equal(t, groupAvatarGap, row[j].Min.X-row[j-1].Max.X)
					require.True(t, row[j-1].Intersect(row[j]).Empty())
				}
			}
			colors := []color.RGBA{
				{R: 0x10, A: 0xFF}, {R: 0x20, A: 0xFF}, {R: 0x30, A: 0xFF},
				{R: 0x40, A: 0xFF}, {R: 0x50, A: 0xFF}, {R: 0x60, A: 0xFF},
				{R: 0x70, A: 0xFF}, {R: 0x80, A: 0xFF}, {R: 0x90, A: 0xFF},
				{R: 0xA0, A: 0xFF}, {R: 0xB0, A: 0xFF}, {R: 0xC0, A: 0xFF},
			}
			tiles := make([]collageTile, tc.count)
			for i := range tiles {
				src := image.NewRGBA(image.Rect(0, 0, 12, 20))
				draw.Draw(src, src.Bounds(), &image.Uniform{colors[i]}, image.Point{}, draw.Src)
				tiles[i] = collageTile{image: src, userID: string(rune('a' + i)), initial: "X"}
			}
			rendered := renderGroupAvatarCollage(tiles)
			require.Equal(t, image.Rect(0, 0, groupAvatarCanvas, groupAvatarCanvas), rendered.Bounds())
			require.Equal(t, groupAvatarBackground, rendered.RGBAAt(0, 0))
			for i, rect := range rects {
				got := rendered.RGBAAt((rect.Min.X+rect.Max.X)/2, (rect.Min.Y+rect.Max.Y)/2)
				require.Equal(t, colors[i], got)
			}
			if tc.count > 9 {
				extra := colors[9]
				for y := 0; y < groupAvatarCanvas; y++ {
					for x := 0; x < groupAvatarCanvas; x++ {
						require.NotEqual(t, extra, rendered.RGBAAt(x, y))
					}
				}
			}
		})
	}
}

func TestGroupAvatarFallbackTile(t *testing.T) {
	solid := func(c color.RGBA) image.Image {
		img := image.NewRGBA(image.Rect(0, 0, 8, 8))
		draw.Draw(img, img.Bounds(), &image.Uniform{c}, image.Point{}, draw.Src)
		return img
	}
	red := color.RGBA{R: 0xE0, A: 0xFF}
	blue := color.RGBA{B: 0xE0, A: 0xFF}
	tiles := []collageTile{
		{image: solid(red), userID: "@ada:example.org", initial: "A"},
		{userID: "@bea:example.org", initial: "B"},
		{image: solid(blue), userID: "@cam:example.org", initial: "C"},
	}
	rendered := renderGroupAvatarCollage(tiles)
	rects := groupAvatarPlacements(3)
	require.Equal(t, red, rendered.RGBAAt((rects[0].Min.X+rects[0].Max.X)/2, (rects[0].Min.Y+rects[0].Max.Y)/2))
	white, filled := 0, 0
	tileColor := groupAvatarTileColor(tiles[1].userID)
	for y := rects[1].Min.Y; y < rects[1].Max.Y; y++ {
		for x := rects[1].Min.X; x < rects[1].Max.X; x++ {
			pixel := rendered.RGBAAt(x, y)
			switch pixel {
			case color.RGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}:
				white++
			case tileColor:
				filled++
			}
		}
	}
	require.Greater(t, white, 0, "missing avatar still draws an initial")
	require.Greater(t, filled, 0)
	require.Equal(t, blue, rendered.RGBAAt((rects[2].Min.X+rects[2].Max.X)/2, (rects[2].Min.Y+rects[2].Max.Y)/2))
}

func TestLocalBridgePairUsesFirstJoinedMember(t *testing.T) {
	for _, kind := range []string{"apchat", "apdm"} {
		t.Run(kind, func(t *testing.T) {
			hs, _ := directBridgeDB(t)
			roomID := createBridgePair(t, hs, kind)
			require.True(t, strings.HasPrefix(roomID, "!"+kind+"_"))
			alice, bob := "@alice:test.local", "@bob:test.local"
			setMemberJoinStamp(t, roomID, bob, 10, 1, 0)
			setMemberJoinStamp(t, roomID, alice, 20, 5, 5)
			setJoinedAvatar(t, hs, roomID, bob, "mxc://test.local/bob-face", "Bob")
			setJoinedAvatar(t, hs, roomID, alice, "mxc://test.local/alice-face", "Alice")
			var room MatrixRoom
			require.NoError(t, db.GetDB().First(&room, "room_id = ?", roomID).Error)
			assertGeneratedAvatar(t, hs, roomID, "mxc://test.local/bob-face", room.Creator)
			require.True(t, isBridgeControlUser(room.Creator))
		})
	}
}

func TestNativePairAvatarUsesFirstJoinedMember(t *testing.T) {
	hs := createTestHomeServer(t)
	alice, bob := "@alice:test.local", "@bob:test.local"
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "private_chat", Invite: []string{bob}})
	require.Nil(t, me)
	require.False(t, strings.HasPrefix(created.RoomID, "!ap"))
	_, me = hs.Room.JoinRoom(bob, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	setMemberJoinStamp(t, created.RoomID, alice, 10, 1, 0)
	setMemberJoinStamp(t, created.RoomID, bob, 20, 1, 0)
	setJoinedAvatar(t, hs, created.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, created.RoomID, bob, "mxc://test.local/bob-face", "Bob")
	assertGeneratedAvatar(t, hs, created.RoomID, "mxc://test.local/alice-face", alice)
}

func TestNativePairRemoteCreatorUsesLocalSender(t *testing.T) {
	hs := createTestHomeServer(t)
	carol, alice := "@carol:example.org", "@alice:test.local"
	created, me := hs.Room.CreateRoom(carol, &CreateRoomRequest{
		Preset: "private_chat",
		Invite: []string{alice},
		PowerLevelContentOverride: &PowerLevelContent{
			Users:        map[string]int64{carol: 100, alice: 100},
			StateDefault: 50,
		},
	})
	require.Nil(t, me)
	// JoinRoom federates when the stored creator is remote. The room already
	// exists locally, so the join itself is local once the column is local.
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", created.RoomID).Update("creator", alice).Error)
	_, me = hs.Room.JoinRoom(alice, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", created.RoomID).Update("creator", carol).Error)
	setMemberJoinStamp(t, created.RoomID, carol, 10, 1, 0)
	setMemberJoinStamp(t, created.RoomID, alice, 30, 1, 0)
	setJoinedAvatar(t, hs, created.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	var member MatrixRoomState
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, carol).First(&member).Error)
	content := map[string]any{}
	for key, value := range member.Content {
		content[key] = value
	}
	content["membership"] = "join"
	content["avatar_url"] = "mxc://example.org/carol-face"
	content["displayname"] = "Carol"
	_, me = hs.Event.SendRoomEvent(created.RoomID, carol, string(EventTypeRoomMember), nil, content, &carol)
	require.Nil(t, me)
	assertGeneratedAvatar(t, hs, created.RoomID, "mxc://example.org/carol-face", alice)
}

func TestV12AdditionalCreatorSendsPairAvatar(t *testing.T) {
	hs := createTestHomeServer(t)
	useAvatarStorage(t)
	alice, bob, carol := "@alice:test.local", "@bob:test.local", "@carol:example.org"
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{
		Preset:          "public_chat",
		RoomVersion:     "12",
		CreationContent: map[string]any{"additional_creators": []string{bob}},
	})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(bob, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(carol, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	setMemberJoinStamp(t, created.RoomID, carol, 10, 1, 0)
	setMemberJoinStamp(t, created.RoomID, bob, 20, 1, 0)
	setMemberJoinStamp(t, created.RoomID, alice, 30, 1, 0)
	setJoinedAvatar(t, hs, created.RoomID, bob, "mxc://test.local/bob-face", "Bob")
	var member MatrixRoomState
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, carol).First(&member).Error)
	content := map[string]any{}
	for key, value := range member.Content {
		content[key] = value
	}
	content["membership"] = "join"
	content["avatar_url"] = "mxc://example.org/carol-face"
	_, me = hs.Event.SendRoomEvent(created.RoomID, carol, string(EventTypeRoomMember), nil, content, &carol)
	require.Nil(t, me)
	require.Nil(t, hs.Room.LeaveRoom(alice, created.RoomID, &LeaveRoomRequest{}))
	assertGeneratedAvatar(t, hs, created.RoomID, "mxc://example.org/carol-face", bob)
}

func TestEqualJoinTimestampPrefersRoomCreator(t *testing.T) {
	hs := createTestHomeServer(t)
	alice, bob := "@alice:test.local", "@bob:test.local"
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "private_chat", Invite: []string{bob}})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(bob, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	// Bob's event sorts first by depth and stream. The shared timestamp must
	// still select Alice because she created the room.
	setMemberJoinStamp(t, created.RoomID, bob, 5000, 1, 0)
	setMemberJoinStamp(t, created.RoomID, alice, 5000, 100, 50)
	setJoinedAvatar(t, hs, created.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, created.RoomID, bob, "mxc://test.local/bob-face", "Bob")
	assertGeneratedAvatar(t, hs, created.RoomID, "mxc://test.local/alice-face", alice)
}

func TestManualPairAvatarIsNotOverwritten(t *testing.T) {
	hs := createTestHomeServer(t)
	alice, bob := "@alice:test.local", "@bob:test.local"
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "private_chat", Invite: []string{bob}})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(bob, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	setJoinedAvatar(t, hs, created.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, created.RoomID, bob, "mxc://test.local/bob-face", "Bob")
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	key := ""
	sent, me := hs.Event.SendRoomEvent(created.RoomID, alice, "m.room.avatar", nil, map[string]any{"url": "mxc://test.local/manual"}, &key)
	require.Nil(t, me)
	setJoinedAvatar(t, hs, created.RoomID, alice, "mxc://test.local/alice-new", "Alice")
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	state := roomAvatarState(t, created.RoomID)
	require.Equal(t, "mxc://test.local/manual", state.Content["url"])
	require.Equal(t, sent.EventID, state.EventID)
	_, generated := roomAvatarDisposition(state.Content)
	require.False(t, generated)
}

func TestSlidingSyncRequiredStateIncludesGeneratedAvatar(t *testing.T) {
	hs := slidingHS(t)
	alice, bob := "@alice:test.local", "@bob:test.local"
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "private_chat", Invite: []string{bob}})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(bob, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	setMemberJoinStamp(t, created.RoomID, alice, 10, 1, 0)
	setMemberJoinStamp(t, created.RoomID, bob, 20, 1, 0)
	setJoinedAvatar(t, hs, created.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, created.RoomID, bob, "mxc://test.local/bob-face", "Bob")
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	code, resp := slidingPost(t, alice, "DEV", "conn_id=main&timeout=0", slidingListBody(1, []any{[]any{"m.room.avatar", ""}}, nil))
	require.Equal(t, 200, code)
	room := roomObject(t, resp, created.RoomID)
	raw, _ := room["required_state"].([]any)
	require.NotEmpty(t, raw)
	event := raw[0].(map[string]any)
	require.Equal(t, "m.room.avatar", event["type"])
	require.Equal(t, "", event["state_key"])
	content := event["content"].(map[string]any)
	require.Equal(t, "mxc://test.local/alice-face", content["url"])
	require.Equal(t, "mxc://test.local/alice-face", content[bridgeGeneratedRoomAvatarKey])
}

func TestGroupAvatarFingerprintIsIdempotent(t *testing.T) {
	hs := createTestHomeServer(t)
	useAvatarStorage(t)
	alice := "@alice:test.local"
	var before int64
	require.NoError(t, db.GetDB().Model(&MatrixMedia{}).Count(&before).Error)
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "public_chat", Invite: []string{"@bob:test.local", "@carol:test.local"}})
	require.Nil(t, me)
	for _, user := range []string{"@bob:test.local", "@carol:test.local"} {
		_, me = hs.Room.JoinRoom(user, created.RoomID, &JoinRoomRequest{})
		require.Nil(t, me)
	}
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	state := roomAvatarState(t, created.RoomID)
	require.NotEmpty(t, state.Content[roomAvatarFingerprintKey])
	require.Equal(t, state.Content["url"], state.Content[bridgeGeneratedRoomAvatarKey])
	var media MatrixMedia
	require.NoError(t, db.GetDB().Order("id DESC").First(&media).Error)
	reader, err := openMatrixFile(media.FilePath)
	require.NoError(t, err)
	decoded, err := png.Decode(reader)
	reader.Close()
	require.NoError(t, err)
	require.Equal(t, image.Rect(0, 0, groupAvatarCanvas, groupAvatarCanvas), decoded.Bounds())
	var after int64
	require.NoError(t, db.GetDB().Model(&MatrixMedia{}).Count(&after).Error)
	require.Equal(t, before+1, after)
	var events int64
	require.NoError(t, db.GetDB().Model(&MatrixEvent{}).Where("room_id = ? AND event_type = ?", created.RoomID, "m.room.avatar").Count(&events).Error)
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	var again, eventsAgain int64
	require.NoError(t, db.GetDB().Model(&MatrixMedia{}).Count(&again).Error)
	require.NoError(t, db.GetDB().Model(&MatrixEvent{}).Where("room_id = ? AND event_type = ?", created.RoomID, "m.room.avatar").Count(&eventsAgain).Error)
	require.Equal(t, after, again)
	require.Equal(t, events, eventsAgain)
}

func TestGroupAvatarManualIsNotOverwritten(t *testing.T) {
	hs := createTestHomeServer(t)
	useAvatarStorage(t)
	alice := "@alice:test.local"
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "public_chat", Invite: []string{"@bob:test.local", "@carol:test.local"}})
	require.Nil(t, me)
	for _, user := range []string{"@bob:test.local", "@carol:test.local"} {
		_, me = hs.Room.JoinRoom(user, created.RoomID, &JoinRoomRequest{})
		require.Nil(t, me)
	}
	key := ""
	sent, me := hs.Event.SendRoomEvent(created.RoomID, alice, "m.room.avatar", nil, map[string]any{"url": "mxc://test.local/manual-group"}, &key)
	require.Nil(t, me)
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	state := roomAvatarState(t, created.RoomID)
	require.Equal(t, sent.EventID, state.EventID)
	require.Equal(t, "mxc://test.local/manual-group", state.Content["url"])
	require.Empty(t, state.Content[bridgeGeneratedRoomAvatarKey])
}

func TestGroupAvatarSurvivesMissingImage(t *testing.T) {
	hs := createTestHomeServer(t)
	useAvatarStorage(t)
	alice, bob, carol := "@alice:test.local", "@bob:test.local", "@carol:test.local"
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "public_chat"})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(bob, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(carol, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	setMemberJoinStamp(t, created.RoomID, alice, 10, 1, 0)
	setMemberJoinStamp(t, created.RoomID, bob, 20, 1, 0)
	setMemberJoinStamp(t, created.RoomID, carol, 30, 1, 0)
	red := color.RGBA{R: 0xC0, A: 0xFF}
	blue := color.RGBA{B: 0xC0, A: 0xFF}
	setJoinedAvatar(t, hs, created.RoomID, alice, "mxc://test.local/does-not-exist", "Alice")
	setJoinedAvatar(t, hs, created.RoomID, bob, storeTestAvatar(t, hs, bob, red), "Bob")
	setJoinedAvatar(t, hs, created.RoomID, carol, storeTestAvatar(t, hs, carol, blue), "Carol")
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	state := roomAvatarState(t, created.RoomID)
	require.NotEmpty(t, state.Content[roomAvatarFingerprintKey])
	var media MatrixMedia
	require.NoError(t, db.GetDB().Where("file_name = ?", "room-avatar.png").Order("id DESC").First(&media).Error)
	reader, err := openMatrixFile(media.FilePath)
	require.NoError(t, err)
	decoded, err := png.Decode(reader)
	reader.Close()
	require.NoError(t, err)
	rects := groupAvatarPlacements(3)
	white := 0
	tile := groupAvatarTileColor(alice)
	bounds := decoded.Bounds()
	for y := rects[0].Min.Y; y < rects[0].Max.Y; y++ {
		for x := rects[0].Min.X; x < rects[0].Max.X; x++ {
			pixel := color.RGBAModel.Convert(decoded.At(x, y)).(color.RGBA)
			if pixel == (color.RGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}) || pixel == tile {
				white++
			}
		}
	}
	require.Greater(t, white, 0)
	center := func(rect image.Rectangle) color.RGBA {
		return color.RGBAModel.Convert(decoded.At(bounds.Min.X+(rect.Min.X+rect.Max.X)/2, bounds.Min.Y+(rect.Min.Y+rect.Max.Y)/2)).(color.RGBA)
	}
	require.Equal(t, red, center(rects[1]))
	require.Equal(t, blue, center(rects[2]))
}

func TestGeneratedAvatarClearsBelowTwoMembers(t *testing.T) {
	hs := createTestHomeServer(t)
	useAvatarStorage(t)
	alice, bob, carol := "@alice:test.local", "@bob:test.local", "@carol:test.local"
	created, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "public_chat", Invite: []string{bob, carol}})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(bob, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(carol, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	setJoinedAvatar(t, hs, created.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	require.NotEmpty(t, roomAvatarState(t, created.RoomID).Content[roomAvatarFingerprintKey])
	require.Nil(t, hs.Room.KickUser(created.RoomID, alice, &KickUserRequest{UserID: carol}))
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	pair := roomAvatarState(t, created.RoomID)
	require.Equal(t, "mxc://test.local/alice-face", pair.Content["url"])
	require.Nil(t, hs.Room.KickUser(created.RoomID, alice, &KickUserRequest{UserID: bob}))
	require.NoError(t, hs.syncBridgeRoomAvatar(context.Background(), created.RoomID))
	cleared := roomAvatarState(t, created.RoomID)
	require.Empty(t, cleared.Content["url"])
	require.Empty(t, cleared.Content[bridgeGeneratedRoomAvatarKey])
}

func TestPairAvatarSkipsWhenNobodyCanSend(t *testing.T) {
	hs := createTestHomeServer(t)
	carol, alice := "@carol:example.org", "@alice:test.local"
	created, me := hs.Room.CreateRoom(carol, &CreateRoomRequest{
		Preset: "private_chat",
		Invite: []string{alice},
		PowerLevelContentOverride: &PowerLevelContent{
			Users:        map[string]int64{carol: 100},
			StateDefault: 100,
		},
	})
	require.Nil(t, me)
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", created.RoomID).Update("creator", alice).Error)
	_, me = hs.Room.JoinRoom(alice, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", created.RoomID).Update("creator", carol).Error)
	var member MatrixRoomState
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", created.RoomID, EventTypeRoomMember, carol).First(&member).Error)
	content := map[string]any{}
	for key, value := range member.Content {
		content[key] = value
	}
	content["membership"] = "join"
	content["avatar_url"] = "mxc://example.org/carol-face"
	_, me = hs.Event.SendRoomEvent(created.RoomID, carol, string(EventTypeRoomMember), nil, content, &carol)
	require.Nil(t, me)
	infoLogs := captureRoomAvatarLogs(t)
	err := hs.syncBridgeRoomAvatar(context.Background(), created.RoomID)
	require.ErrorIs(t, err, errRoomAvatarNoSender)
	require.NotContains(t, infoLogs.String(), "no eligible sender")
	require.NotContains(t, infoLogs.String(), "attempt already in progress")
	debugLogs := captureRoomAvatarLogsAt(t, logrus.DebugLevel)
	err = hs.syncBridgeRoomAvatar(context.Background(), created.RoomID)
	require.ErrorIs(t, err, errRoomAvatarNoSender)
	require.Contains(t, debugLogs.String(), created.RoomID)
	require.Contains(t, debugLogs.String(), "no eligible sender")
	var count int64
	require.NoError(t, db.GetDB().Model(&MatrixRoomState{}).Where("room_id = ? AND event_type = ?", created.RoomID, "m.room.avatar").Count(&count).Error)
	require.Zero(t, count)
}

func TestPairAvatarLayoutVersionRefreshChangesFingerprint(t *testing.T) {
	subject := []roomAvatarSubject{{userID: "@bob:example.org", avatarURL: "mxc://example.org/bob", initial: "B"}}
	require.Equal(t, "pair-v2", pairAvatarLayoutVersion)
	require.NotEqual(t, roomAvatarFingerprint("pair-v1", subject), roomAvatarFingerprint(pairAvatarLayoutVersion, subject))
}

func TestAPPairPrefersShadowWhenLocalJoinedFirst(t *testing.T) {
	hs, conn := directBridgeDB(t)
	seedDirectBridge(t, conn, 811, 2)
	require.NoError(t, hs.ProcessDirectMessage(context.Background(), 811))
	var delivery models.MatrixDMDelivery
	require.NoError(t, conn.First(&delivery, "status_id = ?", 811).Error)
	var account models.Account
	require.NoError(t, conn.First(&account, 1).Error)
	alice := "@alice:test.local"
	ghost := hs.bridgeAccountID(account)
	require.True(t, strings.HasSuffix(strings.SplitN(ghost, ":", 2)[0], "_ap"))
	setJoinedAvatar(t, hs, delivery.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, delivery.RoomID, ghost, "mxc://test.local/remote-face", "Remote")
	setMemberJoinStamp(t, delivery.RoomID, alice, 10, 1, 0)
	setMemberJoinStamp(t, delivery.RoomID, ghost, 40, 9, 9)
	var room MatrixRoom
	require.NoError(t, conn.First(&room, "room_id = ?", delivery.RoomID).Error)
	assertGeneratedAvatar(t, hs, delivery.RoomID, "mxc://test.local/remote-face", room.Creator)
}

func TestNativePairPrefersRemoteMemberWhenLocalJoinedFirst(t *testing.T) {
	hs := createTestHomeServer(t)
	alice, bob := "@alice:test.local", "@bob:example.org"
	roomID := createNativePair(t, hs, alice, bob)
	setJoinedAvatar(t, hs, roomID, alice, "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, roomID, bob, "mxc://example.org/bob-face", "Bob")
	clearMemberAvatarColumn(t, roomID, bob)
	var state MatrixRoomState
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomMember, bob).First(&state).Error)
	require.Equal(t, "mxc://example.org/bob-face", state.Content["avatar_url"])
	setMemberJoinStamp(t, roomID, alice, 10, 1, 0)
	setMemberJoinStamp(t, roomID, bob, 40, 9, 9)
	assertGeneratedAvatar(t, hs, roomID, "mxc://example.org/bob-face", alice)
}

func TestV12AdditionalCreatorWritesRemoteStateAvatar(t *testing.T) {
	hs := createTestHomeServer(t)
	carol, alice := "@carol:example.org", "@alice:test.local"
	roomID := importSignedV12Pair(t, hs, carol, alice, "mxc://example.org/carol-face")
	clearMemberAvatarColumn(t, roomID, carol)
	var member MatrixRoomState
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomMember, carol).First(&member).Error)
	require.Equal(t, "mxc://example.org/carol-face", member.Content["avatar_url"])
	var memberEvent MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", member.EventID).First(&memberEvent).Error)
	require.NotEmpty(t, memberEvent.FederationJSON)
	_, err := parseAndValidatePDU("12", []byte(memberEvent.FederationJSON))
	require.NoError(t, err)
	setMemberJoinStamp(t, roomID, alice, 10, 1, 0)
	setMemberJoinStamp(t, roomID, carol, 40, 9, 9)
	stripGeneratedAvatar(t, roomID)
	assertGeneratedAvatar(t, hs, roomID, "mxc://example.org/carol-face", alice)
	state := roomAvatarState(t, roomID)
	var avatar MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", state.EventID).First(&avatar).Error)
	require.NotEmpty(t, avatar.FederationJSON)
	pdu, err := parseAndValidatePDU("12", []byte(avatar.FederationJSON))
	require.NoError(t, err)
	require.Equal(t, avatar.EventID, pdu.EventID())
	require.Equal(t, "m.room.avatar", pdu.Type())
	require.NoError(t, validateIncomingPDU(context.Background(), hs, pdu, false))
	require.NoError(t, validateIncomingPDU(context.Background(), hs, pdu, true))
}

// importSignedV12Pair stores a room whose create, power, and membership events
// are signed federation PDUs. The remote creator lists the local user in
// additional_creators. The local join is signed by this server.
func importSignedV12Pair(t *testing.T, hs *HomeServer, remoteUser, localUser, remoteAvatar string) string {
	t.Helper()
	remote := minimalHS("example.org")
	GetKeyCache().Set(remote.Config.ServerName, remote.keyID, remote.publicKey, time.Now().Add(time.Hour))
	version, err := gmsl.GetRoomVersion("12")
	require.NoError(t, err)
	var state []gmsl.PDU
	roomID := ""
	add := func(sender, kind string, key *string, content map[string]any, signer *HomeServer) gmsl.PDU {
		t.Helper()
		builder := version.NewEventBuilder()
		builder.RoomID = roomID
		builder.SenderID = sender
		builder.Type = kind
		builder.StateKey = key
		builder.Depth = int64(len(state) + 1)
		if len(state) > 0 {
			builder.PrevEvents = []string{state[len(state)-1].EventID()}
		}
		require.NoError(t, builder.SetContent(content))
		auth, authErr := gmsl.NewAuthEvents(state)
		require.NoError(t, authErr)
		require.NoError(t, builder.AddAuthEvents(auth))
		pdu, buildErr := builder.Build(time.UnixMilli(int64(len(state)+1)*1000), spec.ServerName(signer.Config.ServerName), gmsl.KeyID(signer.keyID), signer.privateKey)
		require.NoError(t, buildErr)
		require.NoError(t, gmsl.Allowed(pdu, auth, matrixUserIDForSender))
		return pdu
	}
	create := add(remoteUser, "m.room.create", new(""), map[string]any{
		"room_version":        "12",
		"additional_creators": []string{localUser},
	}, remote)
	roomID = create.RoomID().String()
	require.NotContains(t, roomID, ":")
	state = append(state, create)
	state = append(state, add(remoteUser, "m.room.member", new(remoteUser), map[string]any{
		"membership": "join", "displayname": "Carol", "avatar_url": remoteAvatar,
	}, remote))
	state = append(state, add(remoteUser, "m.room.power_levels", new(""), map[string]any{
		"users": map[string]any{}, "users_default": 0, "events": map[string]any{}, "events_default": 0,
		"state_default": 50, "ban": 50, "kick": 50, "redact": 50, "invite": 0,
	}, remote))
	state = append(state, add(remoteUser, "m.room.join_rules", new(""), map[string]any{"join_rule": "public"}, remote))
	join := add(localUser, "m.room.member", new(localUser), map[string]any{"membership": "join", "displayname": "Alice"}, hs)
	raw := make([]any, 0, len(state))
	for _, pdu := range state {
		wire, wireErr := wirePDU(pdu)
		require.NoError(t, wireErr)
		raw = append(raw, wire)
	}
	require.NoError(t, hs.Room.processFederationJoinResponse(roomID, localUser, map[string]any{
		"_verified_room_version": "12",
		"_local_join":            json.RawMessage(join.JSON()),
		"state":                  raw,
		"auth_chain":             raw,
	}))
	for _, pdu := range append(state, join) {
		var stored MatrixEvent
		require.NoError(t, db.GetDB().Where("event_id = ?", pdu.EventID()).First(&stored).Error)
		require.NotEmpty(t, stored.FederationJSON)
		parsed, parseErr := parseAndValidatePDU("12", []byte(stored.FederationJSON))
		require.NoError(t, parseErr)
		require.Equal(t, pdu.EventID(), parsed.EventID())
	}
	return roomID
}

func TestGeneratedRoomAvatarAttemptDoesNotOverlap(t *testing.T) {
	hs := createTestHomeServer(t)
	roomID := "!avatar-inflight:test.local"
	unlock := lockRoomAvatar(roomID)
	released := false
	release := func() {
		if !released {
			released = true
			unlock()
		}
	}
	previousBudget := roomAvatarAttemptBudget
	roomAvatarAttemptBudget = 20 * time.Millisecond
	t.Cleanup(func() {
		roomAvatarAttemptBudget = previousBudget
		release()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, ok := roomAvatarInFlight.Load(roomID); !ok {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("in-flight avatar attempt for %s did not finish", roomID)
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	done := make(chan error, 1)
	go func() {
		done <- hs.refreshOneGeneratedRoomAvatar(context.Background(), roomID)
	}()
	deadline := time.Now().Add(time.Second)
	for {
		if _, ok := roomAvatarInFlight.Load(roomID); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("avatar attempt did not start")
		}
		time.Sleep(time.Millisecond)
	}
	started := time.Now()
	logs := captureRoomAvatarLogs(t)
	err := hs.refreshOneGeneratedRoomAvatar(context.Background(), roomID)
	require.ErrorIs(t, err, errRoomAvatarInFlight)
	require.Less(t, time.Since(started), 200*time.Millisecond)
	require.Contains(t, logs.String(), roomID)
	require.Contains(t, logs.String(), "attempt already in progress")
	require.NotContains(t, logs.String(), "no eligible sender")
	release()
	select {
	case first := <-done:
		require.Error(t, first)
	case <-time.After(2 * time.Second):
		t.Fatal("timed-out avatar attempt did not return")
	}
}

// TestScanWritesTailPairsAfterLargeMemberPrefix keeps the rooms that need
// avatars at the end of matrix_room_members, behind tens of thousands of
// join and invite rows. Startup is already finished, and one later scan pass
// still has to publish both tail rooms: a locally created v10 pair and a v12
// pair whose remote creator lists the local user in additional_creators.
func TestScanWritesTailPairsAfterLargeMemberPrefix(t *testing.T) {
	hs := createTestHomeServer(t)
	const prefixRows = 60000
	insertMembershipPrefix(t, prefixRows)
	var prefixed int64
	require.NoError(t, db.GetDB().Model(&MatrixRoomMember{}).Count(&prefixed).Error)
	require.GreaterOrEqual(t, prefixed, int64(prefixRows))
	prefixMax := maxMemberID(t)

	alice, bob := "@alice:test.local", "@bob:example.org"
	v10, me := hs.Room.CreateRoom(alice, &CreateRoomRequest{Preset: "public_chat", RoomVersion: "10"})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(bob, v10.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	setJoinedAvatar(t, hs, v10.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, v10.RoomID, bob, "mxc://example.org/bob-face", "Bob")
	var v10Room MatrixRoom
	require.NoError(t, db.GetDB().First(&v10Room, "room_id = ?", v10.RoomID).Error)
	require.Equal(t, "10", v10Room.RoomVersion)
	require.Equal(t, alice, v10Room.Creator)
	levels, err := hs.Room.getRoomPowerLevels(v10.RoomID)
	require.NoError(t, err)
	require.Equal(t, int64(100), hs.Room.getUserPowerLevel(levels, alice))

	carol := "@carol:example.org"
	v12 := importSignedV12Pair(t, hs, carol, alice, "mxc://example.org/carol-face")
	var v12Room MatrixRoom
	require.NoError(t, db.GetDB().First(&v12Room, "room_id = ?", v12).Error)
	require.Equal(t, "12", v12Room.RoomVersion)
	require.Equal(t, carol, v12Room.Creator)
	v12Levels, err := hs.Room.getRoomPowerLevels(v12)
	require.NoError(t, err)
	require.Equal(t, gmsl.CreatorPowerLevel, hs.Room.getUserPowerLevel(v12Levels, alice))

	// Reinsert the participants after the prefix. A repeated v12 create keeps
	// the same room id, and its original membership rows would otherwise stay
	// ahead of the prefix.
	require.NoError(t, db.GetDB().Where("room_id IN ?", []string{v10.RoomID, v12}).Delete(&MatrixRoomMember{}).Error)
	require.NoError(t, db.GetDB().Create(&[]MatrixRoomMember{
		{RoomID: v10.RoomID, UserID: alice, Membership: MembershipJoin},
		{RoomID: v10.RoomID, UserID: bob, Membership: MembershipJoin},
		{RoomID: v12, UserID: carol, Membership: MembershipJoin},
		{RoomID: v12, UserID: alice, Membership: MembershipJoin},
	}).Error)
	var earliestTail MatrixRoomMember
	require.NoError(t, db.GetDB().Where("room_id IN ?", []string{v10.RoomID, v12}).Order("id").First(&earliestTail).Error)
	require.Greater(t, earliestTail.ID, prefixMax)

	stripGeneratedAvatar(t, v10.RoomID)
	stripGeneratedAvatar(t, v12)
	require.Zero(t, generatedAvatarCount(t, v10.RoomID))
	require.Zero(t, generatedAvatarCount(t, v12))

	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	hs.backfillGeneratedRoomAvatars(stopped)
	require.Zero(t, generatedAvatarCount(t, v10.RoomID))
	require.Zero(t, generatedAvatarCount(t, v12))

	started := time.Now()
	hs.refreshBridgeRoomAvatarBatch(context.Background(), 0)
	require.Less(t, time.Since(started), 25*time.Second)
	assertStoredGeneratedAvatar(t, v10.RoomID, "mxc://example.org/bob-face", alice)
	assertStoredGeneratedAvatar(t, v12, "mxc://example.org/carol-face", alice)
}

func insertMembershipPrefix(t *testing.T, rows int) {
	t.Helper()
	const batchSize = 500
	batch := make([]MatrixRoomMember, 0, batchSize)
	flush := func() {
		t.Helper()
		if len(batch) == 0 {
			return
		}
		require.NoError(t, db.GetDB().Session(&gorm.Session{SkipHooks: true}).CreateInBatches(batch, batchSize).Error)
		batch = batch[:0]
	}
	for n := 0; n < rows; n++ {
		membership := MembershipJoin
		if n%47 == 0 {
			membership = MembershipInvite
		}
		batch = append(batch, MatrixRoomMember{
			RoomID:     fmt.Sprintf("!prefix-%d:test.local", n%8),
			UserID:     fmt.Sprintf("@pad-%d:test.local", n),
			Membership: membership,
		})
		if len(batch) == batchSize {
			flush()
		}
	}
	flush()
	require.NoError(t, db.GetDB().Create(&MatrixRoomMember{
		RoomID:     "!prefix-invite:test.local",
		UserID:     "@guest:example.org",
		Membership: MembershipInvite,
	}).Error)
	t.Cleanup(func() {
		_ = db.GetDB().Where("room_id LIKE ?", "!prefix-%:test.local").Delete(&MatrixRoomMember{}).Error
	})
}

func captureRoomAvatarLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	return captureRoomAvatarLogsAt(t, logrus.InfoLevel)
}

func captureRoomAvatarLogsAt(t *testing.T, level logrus.Level) *bytes.Buffer {
	t.Helper()
	logger := log.GetLogObject()
	var buf bytes.Buffer
	previousOut := logger.Out
	previousLevel := logger.GetLevel()
	logger.SetOutput(&buf)
	logger.SetLevel(level)
	t.Cleanup(func() {
		logger.SetOutput(previousOut)
		logger.SetLevel(previousLevel)
	})
	return &buf
}

func TestPeriodicScanBackfillsTailAfterStartupBackfillStops(t *testing.T) {
	hs := createTestHomeServer(t)
	for range 3 {
		created, me := hs.Room.CreateRoom("@alice:test.local", &CreateRoomRequest{Preset: "private_chat"})
		require.Nil(t, me)
		require.NotEmpty(t, created.RoomID)
	}
	first := createNativePair(t, hs, "@alice:test.local", "@bob:example.org")
	second := createNativePair(t, hs, "@alice:test.local", "@carol:example.org")
	setJoinedAvatar(t, hs, first, "@alice:test.local", "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, first, "@bob:example.org", "mxc://example.org/bob-face", "Bob")
	setJoinedAvatar(t, hs, second, "@alice:test.local", "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, second, "@carol:example.org", "mxc://example.org/carol-face", "Carol")
	setMemberJoinStamp(t, first, "@alice:test.local", 10, 1, 0)
	setMemberJoinStamp(t, first, "@bob:example.org", 40, 2, 0)
	setMemberJoinStamp(t, second, "@alice:test.local", 10, 1, 0)
	setMemberJoinStamp(t, second, "@carol:example.org", 40, 2, 0)
	stripGeneratedAvatar(t, first)
	stripGeneratedAvatar(t, second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	previous := roomAvatarBeforeRoom
	roomAvatarBeforeRoom = func(_ context.Context, roomID string) error {
		if roomID == first || roomID == second {
			cancel()
			return context.Canceled
		}
		return nil
	}
	t.Cleanup(func() { roomAvatarBeforeRoom = previous })
	hs.backfillGeneratedRoomAvatars(ctx)
	require.Zero(t, generatedAvatarCount(t, first))
	require.Zero(t, generatedAvatarCount(t, second))

	roomAvatarBeforeRoom = nil
	for range 6 {
		hs.refreshBridgeRoomAvatarBatch(context.Background(), 0)
	}
	assertStoredGeneratedAvatar(t, first, "mxc://example.org/bob-face", "@alice:test.local")
	assertStoredGeneratedAvatar(t, second, "mxc://example.org/carol-face", "@alice:test.local")
}

func TestRoomAvatarScanContinuesWhenBridgeMemberBudgetIsExhausted(t *testing.T) {
	hs := createTestHomeServer(t)
	roomID := createNativePair(t, hs, "@alice:test.local", "@bob:example.org")
	setJoinedAvatar(t, hs, roomID, "@alice:test.local", "mxc://test.local/alice-face", "Alice")
	setJoinedAvatar(t, hs, roomID, "@bob:example.org", "mxc://example.org/bob-face", "Bob")
	setMemberJoinStamp(t, roomID, "@alice:test.local", 10, 1, 0)
	setMemberJoinStamp(t, roomID, "@bob:example.org", 40, 2, 0)
	stripGeneratedAvatar(t, roomID)
	require.NoError(t, db.GetDB().Create(&MatrixRoomMember{RoomID: "!bridge-only:test.local", UserID: "@remote_example_org_ap:test.local", Membership: MembershipJoin}).Error)
	previous := bridgeMemberRefreshBudget
	bridgeMemberRefreshBudget = -time.Second
	t.Cleanup(func() { bridgeMemberRefreshBudget = previous })
	hs.refreshBridgeRoomAvatarBatch(context.Background(), 0)
	assertStoredGeneratedAvatar(t, roomID, "mxc://example.org/bob-face", "@alice:test.local")
}

func maxMemberID(t *testing.T) uint64 {
	t.Helper()
	var id uint64
	require.NoError(t, db.GetDB().Model(&MatrixRoomMember{}).Select("COALESCE(MAX(id), 0)").Scan(&id).Error)
	return id
}

func createNativePair(t *testing.T, hs *HomeServer, local, remote string) string {
	t.Helper()
	created, me := hs.Room.CreateRoom(local, &CreateRoomRequest{Preset: "public_chat"})
	require.Nil(t, me)
	_, me = hs.Room.JoinRoom(remote, created.RoomID, &JoinRoomRequest{})
	require.Nil(t, me)
	return created.RoomID
}

func clearMemberAvatarColumn(t *testing.T, roomID, userID string) {
	t.Helper()
	require.NoError(t, db.GetDB().Model(&MatrixRoomMember{}).Where("room_id = ? AND user_id = ?", roomID, userID).UpdateColumn("avatar_url", "").Error)
	var member MatrixRoomMember
	require.NoError(t, db.GetDB().Where("room_id = ? AND user_id = ?", roomID, userID).First(&member).Error)
	require.NotNil(t, member.AvatarURL)
	require.Empty(t, *member.AvatarURL)
}

func stripGeneratedAvatar(t *testing.T, roomID string) {
	t.Helper()
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ?", roomID, "m.room.avatar").Delete(&MatrixEvent{}).Error)
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ?", roomID, "m.room.avatar").Delete(&MatrixRoomState{}).Error)
	require.NoError(t, db.GetDB().Model(&MatrixRoom{}).Where("room_id = ?", roomID).Update("avatar_url", nil).Error)
}

func generatedAvatarCount(t *testing.T, roomID string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.GetDB().Model(&MatrixRoomState{}).Where("room_id = ? AND event_type = ?", roomID, "m.room.avatar").Count(&count).Error)
	return count
}

func assertStoredGeneratedAvatar(t *testing.T, roomID, wantURL, wantSender string) {
	t.Helper()
	state := roomAvatarState(t, roomID)
	require.Equal(t, wantURL, state.Content["url"])
	require.Equal(t, wantURL, state.Content[bridgeGeneratedRoomAvatarKey])
	var event MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", state.EventID).First(&event).Error)
	require.Equal(t, wantSender, event.Sender)
}

func TestRealLocalDirectRoomUsesFirstJoinedMember(t *testing.T) {
	hs, conn := directBridgeDB(t)
	status := models.Status{Id: 910, AccountId: 2, Visibility: models.StatusVisibilityDirect}
	require.NoError(t, conn.Session(&gorm.Session{SkipHooks: true}).Omit("Content").Create(&status).Error)
	require.NoError(t, conn.Create(&models.StatusContent{StatusId: 910, Content: "<p>hello</p>"}).Error)
	require.NoError(t, conn.Create(&models.StatusToAccount{StatusId: 910, AccountId: 3}).Error)
	require.NoError(t, models.QueueMatrixDirectMessage(conn, &status))
	require.NoError(t, hs.ProcessDirectMessage(context.Background(), 910))
	var delivery models.MatrixDMDelivery
	require.NoError(t, conn.First(&delivery, "status_id = ?", 910).Error)
	require.True(t, strings.HasPrefix(delivery.RoomID, "!apdm_"))
	alice, bob := "@alice:test.local", "@bob:test.local"
	setMemberJoinStamp(t, delivery.RoomID, bob, 10, 1, 0)
	setMemberJoinStamp(t, delivery.RoomID, alice, 20, 2, 0)
	setJoinedAvatar(t, hs, delivery.RoomID, bob, "mxc://test.local/bob-face", "Bob")
	setJoinedAvatar(t, hs, delivery.RoomID, alice, "mxc://test.local/alice-face", "Alice")
	var room MatrixRoom
	require.NoError(t, conn.First(&room, "room_id = ?", delivery.RoomID).Error)
	assertGeneratedAvatar(t, hs, delivery.RoomID, "mxc://test.local/bob-face", room.Creator)
}
