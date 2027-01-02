package homeserver

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/defaultavatar"
	"github.com/kasuganosora/community/log"
	"gorm.io/gorm"
)

const bridgeGeneratedRoomAvatarKey = "org.community.generated_avatar"

// roomAvatarBeforeRoom, when set, runs before a generated-avatar refresh.
// Tests cancel the batch from here. Production leaves it nil.
var roomAvatarBeforeRoom func(context.Context, string) error

// bridgeMemberRefreshBudget bounds the bridged-profile half of a periodic pass.
// The generated-avatar scan uses its own budget so this one cannot starve it.
var (
	bridgeMemberRefreshBudget = 15 * time.Second
	bridgeRoomScanBudget      = 15 * time.Second
	// One startup pass walks distinct rooms and should finish within a few
	// minutes. The periodic scan continues the same cursor if it does not.
	generatedAvatarBackfillBudget = 3 * time.Minute
	generatedAvatarRoomPage       = 100
	roomAvatarAttemptBudget       = 8 * time.Second
)

// roomAvatarLocks serializes avatar maintenance for one room so a membership
// hook and the periodic scan cannot upload two collages for the same inputs.
var roomAvatarLocks sync.Map

// roomAvatarInFlight is set for the whole lifetime of one refresh attempt,
// including after the caller's deadline. A later pass must not queue another
// attempt behind the same room lock.
var roomAvatarInFlight sync.Map

var errRoomAvatarInFlight = errors.New("generated room avatar attempt already in progress")

// errRoomAvatarNoSender means the room has no joined local user who may publish
// m.room.avatar. The scan records the skip and moves on.
var errRoomAvatarNoSender = errors.New("no eligible sender")

type roomAvatarSubject struct {
	userID    string
	avatarURL string
	initial   string
	joined    bool
	ts        int64
	stream    uint64
	depth     int64
	eventID   string
}

// syncBridgeRoomAvatar maintains m.room.avatar for every room that does not
// have a manually chosen avatar. Two non-bridge participants use one member's
// avatar: when exactly one of them is a remote user, that remote avatar is
// chosen regardless of join order. Otherwise the earliest join wins, with the
// non-bridge room creator breaking a timestamp tie. Three or more use a
// generated collage. Fewer than two clears a previously generated avatar. The
// historical marker org.community.generated_avatar, whose value is the MXC
// itself, still identifies events written before fingerprints existed.
func (hs *HomeServer) syncBridgeRoomAvatar(ctx context.Context, roomID string) error {
	if hs == nil || roomID == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock := lockRoomAvatar(roomID)
	defer unlock()
	conn := db.GetDB().WithContext(ctx)
	var room MatrixRoom
	if err := conn.First(&room, "room_id = ?", roomID).Error; err != nil {
		return err
	}
	var rows []MatrixRoomMember
	if err := conn.Where("room_id = ? AND membership IN ?", roomID, []MembershipState{MembershipJoin, MembershipInvite}).Find(&rows).Error; err != nil {
		return err
	}
	people := make([]MatrixRoomMember, 0, len(rows))
	for _, member := range rows {
		if isBridgeControlUser(member.UserID) {
			continue
		}
		people = append(people, member)
	}
	current, err := loadRoomAvatarState(conn, roomID)
	if err != nil {
		return err
	}
	manual, generated := roomAvatarDisposition(current.Content)
	if manual {
		return nil
	}
	if len(people) < 2 {
		if !generated {
			return nil
		}
		return hs.sendGeneratedRoomAvatar(roomID, rows, map[string]any{"url": ""})
	}
	creator := roomCreateActor(conn, &room)
	ordered, err := orderRoomAvatarMembers(ctx, conn, roomID, people, creator)
	if err != nil {
		return err
	}
	if len(ordered) < 2 {
		return nil
	}
	subjects, err := hs.resolveRoomAvatarSubjects(ctx, conn, roomID, ordered)
	if err != nil {
		return err
	}
	if len(people) == 2 {
		return hs.syncPairRoomAvatar(roomID, rows, current.Content, generated, hs.pairRoomAvatarSubject(subjects))
	}
	chosen := subjects
	if len(chosen) > 9 {
		chosen = chosen[:9]
	}
	fingerprint := roomAvatarFingerprint(groupAvatarLayoutVersion, chosen)
	if generated && roomAvatarFingerprintOf(current.Content) == fingerprint {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	sender := hs.roomAvatarSender(&room, rows)
	if sender == "" {
		return roomAvatarNoSender(roomID)
	}
	tiles := make([]collageTile, len(chosen))
	for i, subject := range chosen {
		tiles[i] = collageTile{initial: subject.initial, userID: subject.userID}
		if subject.avatarURL == "" {
			continue
		}
		img, err := hs.loadCollageImage(ctx, subject.avatarURL)
		if err != nil {
			continue
		}
		tiles[i].image = img
	}
	encoded, err := encodeCollagePNG(renderGroupAvatarCollage(tiles))
	if err != nil {
		return err
	}
	mxc, err := hs.storeGeneratedRoomAvatar(ctx, sender, encoded)
	if err != nil {
		return err
	}
	if generated && avatarURLOf(current.Content) == mxc && roomAvatarFingerprintOf(current.Content) == fingerprint {
		return nil
	}
	return hs.sendGeneratedRoomAvatar(roomID, rows, map[string]any{
		"url":                        mxc,
		bridgeGeneratedRoomAvatarKey: mxc,
		roomAvatarFingerprintKey:     fingerprint,
	})
}

func (hs *HomeServer) syncPairRoomAvatar(roomID string, members []MatrixRoomMember, current map[string]any, generated bool, subject roomAvatarSubject) error {
	desired := subject.avatarURL
	fingerprint := roomAvatarFingerprint(pairAvatarLayoutVersion, []roomAvatarSubject{subject})
	if desired == "" {
		if !generated {
			return nil
		}
		return hs.sendGeneratedRoomAvatar(roomID, members, map[string]any{"url": ""})
	}
	if generated && avatarURLOf(current) == desired {
		have := roomAvatarFingerprintOf(current)
		if have == "" || have == fingerprint {
			return nil
		}
	}
	return hs.sendGeneratedRoomAvatar(roomID, members, map[string]any{
		"url":                        desired,
		bridgeGeneratedRoomAvatarKey: desired,
		roomAvatarFingerprintKey:     fingerprint,
	})
}

func (hs *HomeServer) sendGeneratedRoomAvatar(roomID string, members []MatrixRoomMember, content map[string]any) error {
	if hs.Room == nil || hs.Event == nil {
		return nil
	}
	var room MatrixRoom
	if err := db.GetDB().First(&room, "room_id = ?", roomID).Error; err != nil {
		return err
	}
	sender := hs.roomAvatarSender(&room, members)
	if sender == "" {
		return roomAvatarNoSender(roomID)
	}
	key := ""
	if _, me := hs.Event.SendRoomEvent(roomID, sender, "m.room.avatar", nil, content, &key); me != nil {
		return errors.New(me.Error)
	}
	return nil
}

func lockRoomAvatar(roomID string) func() {
	value, _ := roomAvatarLocks.LoadOrStore(roomID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func loadRoomAvatarState(conn *gorm.DB, roomID string) (MatrixRoomState, error) {
	var current MatrixRoomState
	err := conn.Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, "m.room.avatar", "").First(&current).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return MatrixRoomState{}, nil
	}
	return current, err
}

// roomAvatarDisposition reports whether the current avatar was chosen by a
// person. A generated event stores the MXC in org.community.generated_avatar.
// A marker that does not match the URL is treated as a manual edit so an
// older generated event cannot be replaced after a person changes it.
func roomAvatarDisposition(content map[string]any) (manual, generated bool) {
	url := avatarURLOf(content)
	if url == "" {
		return false, false
	}
	marker, _ := content[bridgeGeneratedRoomAvatarKey].(string)
	if marker != "" && marker == url {
		return false, true
	}
	return true, false
}

func avatarURLOf(content map[string]any) string {
	if content == nil {
		return ""
	}
	url, _ := content["url"].(string)
	return strings.TrimSpace(url)
}

func roomAvatarFingerprintOf(content map[string]any) string {
	if content == nil {
		return ""
	}
	fingerprint, _ := content[roomAvatarFingerprintKey].(string)
	return fingerprint
}

func isBridgeControlUser(userID string) bool {
	localpart, _, ok := ParseMatrixUserID(userID)
	return ok && strings.HasPrefix(localpart, "_ap_bridge_")
}

func isDefaultAvatarMXC(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	if strings.Contains(raw, "/"+defaultavatar.MediaPrefix) {
		return true
	}
	return false
}

func usableRoomAvatarURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || isDefaultAvatarMXC(raw) || !validBridgeMXC(raw) {
		return ""
	}
	return raw
}

func roomCreateActor(conn *gorm.DB, room *MatrixRoom) string {
	if room == nil {
		return ""
	}
	var state MatrixRoomState
	if err := conn.Where("room_id = ? AND event_type = ? AND state_key = ?", room.RoomID, EventTypeRoomCreate, "").First(&state).Error; err != nil {
		return room.Creator
	}
	if creator, ok := state.Content["creator"].(string); ok && strings.TrimSpace(creator) != "" {
		return creator
	}
	var event MatrixEvent
	if state.EventID != "" && conn.Select("sender").Where("event_id = ?", state.EventID).First(&event).Error == nil && event.Sender != "" {
		return event.Sender
	}
	return room.Creator
}

func orderRoomAvatarMembers(ctx context.Context, conn *gorm.DB, roomID string, people []MatrixRoomMember, creator string) ([]MatrixRoomMember, error) {
	keys := map[string]*roomAvatarSubject{}
	var cursor roomAvatarSubject
	haveCursor := false
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var events []MatrixEvent
		query := conn.Select("event_id", "state_key", "content", "origin_server_ts", "stream_position", "depth").
			Where("room_id = ? AND event_type = ?", roomID, EventTypeRoomMember).
			Order("origin_server_ts ASC, stream_position ASC, depth ASC, event_id ASC").
			Limit(200)
		if haveCursor {
			query = query.Where(
				"origin_server_ts > ? OR (origin_server_ts = ? AND stream_position > ?) OR (origin_server_ts = ? AND stream_position = ? AND depth > ?) OR (origin_server_ts = ? AND stream_position = ? AND depth = ? AND event_id > ?)",
				cursor.ts, cursor.ts, cursor.stream, cursor.ts, cursor.stream, cursor.depth, cursor.ts, cursor.stream, cursor.depth, cursor.eventID,
			)
		}
		if err := query.Find(&events).Error; err != nil {
			return nil, err
		}
		if len(events) == 0 {
			break
		}
		finished := false
		for _, event := range events {
			cursor = roomAvatarSubject{ts: event.OriginServerTS, stream: event.StreamPosition, depth: event.Depth, eventID: event.EventID}
			haveCursor = true
			if event.StateKey == nil {
				continue
			}
			userID := *event.StateKey
			if _, want := indexRoomAvatarMember(people, userID); !want {
				continue
			}
			membership, _ := event.Content["membership"].(string)
			current := keys[userID]
			switch membership {
			case string(MembershipJoin):
				if current == nil || !current.joined {
					keys[userID] = &roomAvatarSubject{userID: userID, joined: true, ts: event.OriginServerTS, stream: event.StreamPosition, depth: event.Depth, eventID: event.EventID}
				}
			case string(MembershipInvite):
				if current == nil {
					keys[userID] = &roomAvatarSubject{userID: userID, joined: false, ts: event.OriginServerTS, stream: event.StreamPosition, depth: event.Depth, eventID: event.EventID}
				}
			}
			if roomAvatarJoinsComplete(people, keys) {
				finished = true
				break
			}
		}
		if finished || len(events) < 200 {
			break
		}
	}
	sort.Slice(people, func(i, j int) bool {
		return roomAvatarEarlier(people[i].UserID, people[j].UserID, keys, creator)
	})
	return people, nil
}

func roomAvatarJoinsComplete(people []MatrixRoomMember, keys map[string]*roomAvatarSubject) bool {
	for _, member := range people {
		key := keys[member.UserID]
		if key == nil || !key.joined {
			return false
		}
	}
	return true
}

func indexRoomAvatarMember(people []MatrixRoomMember, userID string) (int, bool) {
	for i := range people {
		if people[i].UserID == userID {
			return i, true
		}
	}
	return 0, false
}

func roomAvatarEarlier(leftID, rightID string, keys map[string]*roomAvatarSubject, creator string) bool {
	left, leftOK := keys[leftID]
	right, rightOK := keys[rightID]
	if leftOK != rightOK {
		return leftOK
	}
	if !leftOK {
		return leftID < rightID
	}
	if left.joined != right.joined {
		return left.joined
	}
	if left.ts != right.ts {
		return left.ts < right.ts
	}
	leftCreator := leftID == creator && !isBridgeControlUser(creator)
	rightCreator := rightID == creator && !isBridgeControlUser(creator)
	if leftCreator != rightCreator {
		return leftCreator
	}
	if left.stream != right.stream {
		return left.stream < right.stream
	}
	if left.depth != right.depth {
		return left.depth < right.depth
	}
	if left.eventID != right.eventID {
		return left.eventID < right.eventID
	}
	return leftID < rightID
}

func (hs *HomeServer) resolveRoomAvatarSubjects(ctx context.Context, conn *gorm.DB, roomID string, members []MatrixRoomMember) ([]roomAvatarSubject, error) {
	ids := make([]string, len(members))
	for i := range members {
		ids[i] = members[i].UserID
	}
	var states []MatrixRoomState
	if err := conn.Where("room_id = ? AND event_type = ? AND state_key IN ?", roomID, EventTypeRoomMember, ids).Find(&states).Error; err != nil {
		return nil, err
	}
	byUser := map[string]map[string]any{}
	for _, state := range states {
		byUser[state.StateKey] = state.Content
	}
	published := map[string]memberProfile{}
	if hs != nil {
		published = hs.publishedProfilesFor(ctx, ids)
	}
	out := make([]roomAvatarSubject, len(members))
	for i, member := range members {
		profile := published[member.UserID]
		url, name := resolveMemberAvatar(member, byUser[member.UserID], profile)
		out[i] = roomAvatarSubject{userID: member.UserID, avatarURL: url, initial: memberInitial(name, member.UserID)}
	}
	return out, nil
}

func resolveMemberAvatar(member MatrixRoomMember, state map[string]any, published memberProfile) (avatarURL, name string) {
	if state != nil {
		if value, ok := state["avatar_url"].(string); ok {
			avatarURL = usableRoomAvatarURL(value)
		}
		if value, ok := state["displayname"].(string); ok {
			name = strings.TrimSpace(value)
		}
	}
	if avatarURL == "" && member.AvatarURL != nil {
		avatarURL = usableRoomAvatarURL(*member.AvatarURL)
	}
	if name == "" && member.DisplayName != nil {
		name = strings.TrimSpace(*member.DisplayName)
	}
	if avatarURL == "" {
		avatarURL = usableRoomAvatarURL(published.avatarURL)
	}
	if name == "" {
		name = strings.TrimSpace(published.displayName)
	}
	return avatarURL, name
}

func memberInitial(name, userID string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		if localpart, _, ok := ParseMatrixUserID(userID); ok {
			name = localpart
		}
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return string(unicode.ToUpper(r))
		}
	}
	return "?"
}

// roomAvatarSender chooses who may publish m.room.avatar. Bridge rooms and
// rooms that still contain a bridge control account use that account. Native
// rooms use a local joined member allowed by power levels, including room v12
// creators derived by getRoomPowerLevels. An empty result means the update is
// skipped.
func (hs *HomeServer) roomAvatarSender(room *MatrixRoom, members []MatrixRoomMember) string {
	if hs == nil || hs.Event == nil || room == nil {
		return ""
	}
	bridge := strings.HasPrefix(room.RoomID, "!apdm_") || strings.HasPrefix(room.RoomID, "!apchat_")
	controls := make([]string, 0, 1)
	locals := make([]string, 0, len(members))
	for _, member := range members {
		if isBridgeControlUser(member.UserID) {
			bridge = true
			if member.Membership == MembershipJoin {
				controls = append(controls, member.UserID)
			}
			continue
		}
		if member.Membership == MembershipJoin && hs.isLocalMatrixUser(member.UserID) {
			locals = append(locals, member.UserID)
		}
	}
	if bridge {
		sort.Strings(controls)
		for _, id := range controls {
			if id == room.Creator {
				return id
			}
		}
		if len(controls) > 0 {
			return controls[0]
		}
		return ""
	}
	sort.Strings(locals)
	ordered := make([]string, 0, len(locals)+1)
	if hs.isLocalMatrixUser(room.Creator) {
		ordered = append(ordered, room.Creator)
	}
	for _, id := range locals {
		if id != room.Creator {
			ordered = append(ordered, id)
		}
	}
	for _, id := range ordered {
		joined := false
		for _, member := range members {
			if member.UserID == id && member.Membership == MembershipJoin {
				joined = true
				break
			}
		}
		if !joined {
			continue
		}
		if hs.Event.canUserSendStateEvent(room.RoomID, id, EventTypeRoomAvatar) {
			return id
		}
	}
	return ""
}

func (hs *HomeServer) isLocalMatrixUser(userID string) bool {
	_, server, ok := ParseMatrixUserID(userID)
	return ok && hs != nil && hs.Config != nil && server == hs.Config.ServerName
}

// isRemoteRoomAvatarUser reports a counterpart from another Matrix server, or
// an ActivityPub shadow account on this server (localpart suffix _ap). Bridge
// control accounts are not counterparts; callers exclude them first.
func (hs *HomeServer) isRemoteRoomAvatarUser(userID string) bool {
	if isBridgeControlUser(userID) {
		return false
	}
	localpart, server, ok := ParseMatrixUserID(userID)
	if !ok || hs == nil || hs.Config == nil || server == "" {
		return false
	}
	if server != hs.Config.ServerName {
		return true
	}
	return strings.HasSuffix(localpart, "_ap")
}

// pairRoomAvatarSubject selects the remote member when the pair has exactly
// one. Two local accounts, or two remote accounts, keep the join order already
// applied to subjects.
func (hs *HomeServer) pairRoomAvatarSubject(subjects []roomAvatarSubject) roomAvatarSubject {
	if len(subjects) >= 2 {
		leftRemote := hs.isRemoteRoomAvatarUser(subjects[0].userID)
		rightRemote := hs.isRemoteRoomAvatarUser(subjects[1].userID)
		if leftRemote != rightRemote && rightRemote {
			return subjects[1]
		}
	}
	if len(subjects) == 0 {
		return roomAvatarSubject{}
	}
	return subjects[0]
}

func (hs *HomeServer) syncRoomAvatar(roomID string) {
	if hs == nil || roomID == "" {
		return
	}
	_ = hs.syncBridgeRoomAvatar(context.Background(), roomID)
}

// Repair already-imported avatars too, independently of retrying downloads.
// The bridged-profile walk and the generated-avatar scan have separate time
// budgets. A slow remote profile fetch cannot skip native rooms or the tail of
// matrix_room_members.
func (hs *HomeServer) refreshBridgeRoomAvatarBatch(ctx context.Context, after uint64) uint64 {
	if ctx.Err() != nil {
		return after
	}
	memberCtx, cancelMember := context.WithTimeout(ctx, bridgeMemberRefreshBudget)
	after = hs.refreshJoinedBridgeAvatars(memberCtx, after)
	cancelMember()
	if ctx.Err() != nil {
		return after
	}
	scanCtx, cancelScan := context.WithTimeout(ctx, bridgeRoomScanBudget)
	defer cancelScan()
	hs.scanGeneratedRoomAvatars(scanCtx)
	return after
}

func (hs *HomeServer) refreshJoinedBridgeAvatars(ctx context.Context, after uint64) uint64 {
	if hs == nil || hs.Config == nil || ctx.Err() != nil {
		return after
	}
	pattern := "%!_ap:" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(hs.Config.ServerName)
	var members []MatrixRoomMember
	if err := db.GetDB().WithContext(ctx).Where("id > ? AND membership = ? AND user_id LIKE ? ESCAPE '!'", after, MembershipJoin, pattern).Order("id").Limit(10).Find(&members).Error; err != nil {
		return after
	}
	if len(members) == 0 {
		return 0
	}
	for _, member := range members {
		if ctx.Err() != nil {
			return after
		}
		after = member.ID
		// Successful imports also need to follow later actor profile updates.
		// syncBridgeProfile fingerprints sources, so unchanged images incur no
		// download. Default-image retries belong to the separate retry pass.
		conn := db.GetDB().WithContext(ctx)
		account, err := hs.resolveBridgeAccount(conn, member.UserID)
		if err == nil && account != nil {
			var state MatrixRoomState
			if conn.Where("room_id = ? AND event_type = ? AND state_key = ?", member.RoomID, EventTypeRoomMember, member.UserID).First(&state).Error == nil {
				avatar, _ := state.Content["avatar_url"].(string)
				fallback := "mxc://" + hs.Config.ServerName + "/" + defaultavatar.MediaPrefix
				if state.Content["membership"] == "join" && validBridgeMXC(avatar) && !strings.HasPrefix(avatar, fallback) {
					_ = hs.syncBridgeProfile(ctx, ctx, member.RoomID, member.UserID, *account)
				}
			}
		}
		if err = hs.syncBridgeRoomAvatar(ctx, member.RoomID); err != nil {
			logGeneratedRoomAvatarErr(member.RoomID, err)
		}
	}
	return after
}

// scanGeneratedRoomAvatars walks distinct rooms that still have a join or
// invite. Paging membership rows left rooms at the end of that table
// unvisited for hours, because one room contributes many rows and each pass
// only stepped a few of them. The cursor is the last room id attempted. It
// stays put when the parent context is already cancelled, and it wraps after
// the last room so later profile changes are noticed.
func (hs *HomeServer) scanGeneratedRoomAvatars(ctx context.Context) {
	if hs == nil || ctx.Err() != nil {
		return
	}
	if !hs.roomAvatarScanGate.TryLock() {
		return
	}
	defer hs.roomAvatarScanGate.Unlock()
	for ctx.Err() == nil {
		hs.roomAvatarScanMu.Lock()
		cursor := hs.roomAvatarScanRoom
		hs.roomAvatarScanMu.Unlock()
		var roomIDs []string
		err := db.GetDB().WithContext(ctx).Model(&MatrixRoomMember{}).
			Where("room_id > ? AND membership IN ?", cursor, []MembershipState{MembershipJoin, MembershipInvite}).
			Group("room_id").
			Order("room_id").
			Limit(generatedAvatarRoomPage).
			Pluck("room_id", &roomIDs).Error
		if err != nil || ctx.Err() != nil {
			return
		}
		if len(roomIDs) == 0 {
			hs.roomAvatarScanMu.Lock()
			if hs.roomAvatarScanRoom == cursor {
				hs.roomAvatarScanRoom = ""
			}
			hs.roomAvatarScanMu.Unlock()
			return
		}
		advanced := false
		for _, roomID := range roomIDs {
			if ctx.Err() != nil {
				return
			}
			if roomID == "" {
				continue
			}
			if err = hs.refreshOneGeneratedRoomAvatar(ctx, roomID); err != nil {
				logGeneratedRoomAvatarErr(roomID, err)
				if ctx.Err() != nil {
					return
				}
			}
			hs.roomAvatarScanMu.Lock()
			hs.roomAvatarScanRoom = roomID
			hs.roomAvatarScanMu.Unlock()
			advanced = true
		}
		if !advanced {
			return
		}
	}
}

// refreshOneGeneratedRoomAvatar applies one room update. A slow remote fetch
// cannot hold the scan: the attempt has its own deadline, and the parent
// cancellation is observed before the cursor moves. Only one attempt for a
// room runs at a time; a timed-out attempt keeps that reservation until it
// finishes instead of stacking another waiter on the room lock.
func (hs *HomeServer) refreshOneGeneratedRoomAvatar(ctx context.Context, roomID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if roomAvatarBeforeRoom != nil {
		if err := roomAvatarBeforeRoom(ctx, roomID); err != nil {
			return err
		}
	}
	if _, loaded := roomAvatarInFlight.LoadOrStore(roomID, struct{}{}); loaded {
		log.Warn("generated room avatar skipped for %s: attempt already in progress", roomID)
		return errRoomAvatarInFlight
	}
	attempt, cancel := context.WithTimeout(ctx, roomAvatarAttemptBudget)
	errCh := make(chan error, 1)
	go func() {
		defer roomAvatarInFlight.Delete(roomID)
		defer cancel()
		errCh <- hs.syncBridgeRoomAvatar(attempt, roomID)
	}()
	select {
	case err := <-errCh:
		return err
	case <-attempt.Done():
		select {
		case err := <-errCh:
			return err
		default:
			return attempt.Err()
		}
	}
}

// backfillGeneratedRoomAvatars walks distinct rooms until the deadline or one
// full pass completes. An unchanged fingerprint does not upload another image.
// The budget is long enough for that pass to finish shortly after startup;
// the periodic scan keeps the same cursor when the budget runs out first.
func (hs *HomeServer) backfillGeneratedRoomAvatars(ctx context.Context) {
	if hs == nil || ctx.Err() != nil {
		return
	}
	deadline, cancel := context.WithTimeout(ctx, generatedAvatarBackfillBudget)
	defer cancel()
	hs.scanGeneratedRoomAvatars(deadline)
}

func roomAvatarNoSender(roomID string) error {
	// Rooms without a joined local sender are a normal skip for the periodic
	// scan; keep this off the warning stream so it cannot dominate logs.
	log.Debug("generated room avatar skipped for %s: no eligible sender", roomID)
	return errRoomAvatarNoSender
}

func logGeneratedRoomAvatarErr(roomID string, err error) {
	if err == nil || errors.Is(err, errRoomAvatarNoSender) || errors.Is(err, errRoomAvatarInFlight) {
		return
	}
	log.Warn("generated room avatar sync failed for %s: %v", roomID, err)
}
