package homeserver

import (
	"context"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/db"
)

// Simplified Sliding Sync, unstable MSC4186 (org.matrix.simplified_msc3575).
//
// This is the protocol the Matrix Rust SDK (Element X, Sable) negotiates from
// /_matrix/client/versions. It is not the later stable v4 revision: lists use
// ranges, responses carry SYNC / INSERT / DELETE / INVALIDATE ops, and
// required_state is a list of [type, state_key] tuples.

const (
	slidingSyncPath         = "/_matrix/client/unstable/org.matrix.simplified_msc3575/sync"
	slidingSyncMaxTimeline  = 100
	slidingSyncMaxLists     = 100
	slidingSyncMaxSubs      = 100
	slidingSyncMaxSelectors = 64
	slidingSyncMaxTimeoutMS = 30000
	slidingSyncMaxBody      = 1 << 20
)

// slidingBeforeWait is a test hook that runs once an incremental poll is about
// to block. Production leaves it nil.
var slidingBeforeWait func()

type slidingOp struct {
	Op      string   `json:"op"`
	Range   *[2]int  `json:"range,omitempty"`
	Index   *int     `json:"index,omitempty"`
	RoomIDs []string `json:"room_ids,omitempty"`
	RoomID  string   `json:"room_id,omitempty"`
}

type slidingListResult struct {
	Count int         `json:"count"`
	Ops   []slidingOp `json:"ops,omitempty"`
}

type slidingHero struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"displayname,omitempty"`
	AvatarURL   string `json:"avatar_url,omitempty"`
}

type slidingStripped struct {
	Type     string         `json:"type"`
	StateKey string         `json:"state_key"`
	Sender   string         `json:"sender"`
	Content  map[string]any `json:"content"`
}

type slidingRoomResult struct {
	Name              *string           `json:"name,omitempty"`
	Avatar            *string           `json:"avatar,omitempty"`
	Heroes            []slidingHero     `json:"heroes,omitempty"`
	Initial           bool              `json:"initial,omitempty"`
	IsDM              *bool             `json:"is_dm,omitempty"`
	RequiredState     []*ClientEvent    `json:"required_state,omitempty"`
	Timeline          []*ClientEvent    `json:"timeline,omitempty"`
	PrevBatch         string            `json:"prev_batch,omitempty"`
	Limited           bool              `json:"limited,omitempty"`
	NotificationCount *int64            `json:"notification_count,omitempty"`
	HighlightCount    *int64            `json:"highlight_count,omitempty"`
	NumLive           *int              `json:"num_live,omitempty"`
	BumpStamp         *int64            `json:"bump_stamp,omitempty"`
	JoinedCount       *int64            `json:"joined_count,omitempty"`
	InvitedCount      *int64            `json:"invited_count,omitempty"`
	InviteState       []slidingStripped `json:"invite_state,omitempty"`
	Timestamp         *int64            `json:"timestamp,omitempty"`
	Membership        string            `json:"membership,omitempty"`
	Lists             []string          `json:"lists,omitempty"`
}

type slidingSyncResponse struct {
	Pos        string                        `json:"pos"`
	TxnID      string                        `json:"txn_id,omitempty"`
	Lists      map[string]slidingListResult  `json:"lists,omitempty"`
	Rooms      map[string]*slidingRoomResult `json:"rooms,omitempty"`
	Extensions *slidingExtResult             `json:"extensions,omitempty"`
}

type slidingExtResult struct {
	ToDevice    *slidingToDeviceResult `json:"to_device,omitempty"`
	E2EE        *slidingE2EEResult     `json:"e2ee,omitempty"`
	AccountData *slidingAccountResult  `json:"account_data,omitempty"`
	Receipts    *slidingReceiptsResult `json:"receipts,omitempty"`
	Typing      *slidingTypingResult   `json:"typing,omitempty"`
}

type slidingToDeviceResult struct {
	NextBatch string           `json:"next_batch,omitempty"`
	Events    []*ToDeviceEvent `json:"events"`
}

type slidingDeviceLists struct {
	Changed []string `json:"changed"`
	Left    []string `json:"left"`
}

type slidingE2EEResult struct {
	DeviceLists    *slidingDeviceLists `json:"device_lists,omitempty"`
	OTKCounts      map[string]int64    `json:"device_one_time_keys_count"`
	UnusedFallback []string            `json:"device_unused_fallback_key_types"`
}

type slidingAccountEvent struct {
	Type    string         `json:"type"`
	Content map[string]any `json:"content"`
}

type slidingAccountResult struct {
	Global []slidingAccountEvent            `json:"global,omitempty"`
	Rooms  map[string][]slidingAccountEvent `json:"rooms,omitempty"`
}

type slidingEphemeral struct {
	Type    string         `json:"type"`
	Content map[string]any `json:"content"`
}

type slidingReceiptsResult struct {
	Rooms map[string]slidingEphemeral `json:"rooms,omitempty"`
}

type slidingTypingResult struct {
	Rooms map[string]slidingEphemeral `json:"rooms,omitempty"`
}

type slidingView struct {
	Lists    map[string]slidingListConfig
	Subs     map[string]slidingRoomSub
	Ext      slidingExtConfig
	TxnID    string
	Pos      string
	Timeout  int
	ConnID   string
	Presence string
}

// RegisterSlidingSyncRoutes mounts the unstable simplified sliding sync endpoint.
func RegisterSlidingSyncRoutes(r gin.IRouter) {
	group := r.Group("/_matrix/client/unstable/org.matrix.simplified_msc3575")
	group.Use(matrixAuthMiddleware())
	group.POST("/sync", handleSlidingSync)
}

func handleSlidingSync(c *gin.Context) {
	userID := getUserID(c)
	deviceID := c.GetString("device_id")
	if userID == "" || deviceID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"errcode": "M_MISSING_TOKEN", "error": "Missing access token"})
		return
	}
	hs := GetHomeServer()
	if hs == nil || hs.Sync == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"errcode": "M_UNKNOWN", "error": "Homeserver unavailable"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, slidingSyncMaxBody+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"errcode": "M_BAD_JSON", "error": "Invalid JSON"})
		return
	}
	if len(body) > slidingSyncMaxBody {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"errcode": "M_TOO_LARGE", "error": "Request body too large"})
		return
	}
	delta, merr := parseSlidingDelta(body, c.Request.URL.Query())
	if merr != nil {
		c.JSON(matrixErrorStatus(merr), merr)
		return
	}
	conn, merr := slidingConns.connFor(userID, deviceID, delta.ConnID, delta.Pos)
	if merr != nil {
		c.JSON(matrixErrorStatus(merr), merr)
		return
	}
	base, gen, merr := conn.begin(delta.Pos)
	if merr != nil {
		c.JSON(matrixErrorStatus(merr), merr)
		return
	}
	view, merr := mergeSlidingDelta(base.sticky, delta)
	if merr != nil {
		c.JSON(matrixErrorStatus(merr), merr)
		return
	}
	presence := view.Presence
	if presence == "" {
		presence = "online"
	}
	if presence != "offline" {
		hs.Sync.setPresence(userID, presence)
	}

	ctx := c.Request.Context()
	var notify <-chan struct{}
	var release func()
	if view.Pos != "" && view.Timeout > 0 && hs.SyncNotifier != nil {
		notify, release = hs.SyncNotifier.Subscribe(userID, deviceID)
		defer release()
	}
	// Advance one millisecond past the clock we just read. Rows created in the
	// same millisecond as this request stay with this response; the next poll
	// does not treat them as new.
	until := time.Now().Add(time.Millisecond).UnixMilli()
	resp, wake, next, merr := hs.Sync.slidingBuild(ctx, userID, deviceID, base, view, until)
	if merr != nil {
		if ctx.Err() != nil {
			return
		}
		c.JSON(matrixErrorStatus(merr), merr)
		return
	}
	if view.Pos != "" && view.Timeout > 0 && !wake && ctx.Err() == nil {
		if slidingBeforeWait != nil {
			slidingBeforeWait()
		}
		timer := time.NewTimer(time.Duration(view.Timeout) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-notify:
		case <-timer.C:
		case <-ctx.Done():
			return
		}
		if ctx.Err() != nil || !conn.current(gen) {
			return
		}
		until = time.Now().Add(time.Millisecond).UnixMilli()
		resp, _, next, merr = hs.Sync.slidingBuild(ctx, userID, deviceID, base, view, until)
		if merr != nil {
			if ctx.Err() != nil {
				return
			}
			c.JSON(matrixErrorStatus(merr), merr)
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	pos, ok := conn.finish(gen, next)
	if !ok {
		return
	}
	if resp == nil {
		resp = &slidingSyncResponse{}
	}
	resp.Pos = pos
	resp.TxnID = view.TxnID
	c.JSON(http.StatusOK, resp)
}

func (s *SyncService) slidingBuild(ctx context.Context, userID, deviceID string, base slidingSnapshot, view slidingView, until int64) (*slidingSyncResponse, bool, slidingSnapshot, *MatrixError) {
	if err := ctx.Err(); err != nil {
		return nil, false, base, nil
	}
	if db.GetDB() == nil {
		return nil, false, base, ErrInternal
	}
	local := *s
	local.connection = db.GetDB().WithContext(ctx)
	local.readError = nil
	resp, wake, next, err := local.assembleSliding(userID, deviceID, base, view, until)
	if err != nil {
		return nil, false, base, ErrInternal
	}
	if ctx.Err() != nil {
		return nil, false, base, nil
	}
	return resp, wake, next, nil
}

func (s *SyncService) assembleSliding(userID, deviceID string, base slidingSnapshot, view slidingView, until int64) (*slidingSyncResponse, bool, slidingSnapshot, error) {
	members, err := s.loadSlidingMembers(userID)
	if err != nil {
		return nil, false, base, err
	}
	metas, err := s.loadSlidingMetas(userID, members, sortNeedsCounts(view.Lists))
	if err != nil {
		return nil, false, base, err
	}
	index := metaIndex(metas)
	resp := &slidingSyncResponse{
		Lists: map[string]slidingListResult{},
		Rooms: map[string]*slidingRoomResult{},
	}
	nextLists := map[string]slidingListMemory{}
	windows := map[string][]string{}
	listNames := map[string][]string{}
	needs := map[string]*slidingRoomNeed{}
	wake := false

	names := make([]string, 0, len(view.Lists))
	for name := range view.Lists {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cfg := view.Lists[name]
		ordered := applySlidingList(metas, cfg)
		prev, seen := base.lists[name]
		ops, window := slidingListOps(!seen, seen && prev.DefKey != definitionKey(cfg), prev.Ranges, prev.Ordered, cfg.Ranges, ordered)
		windows[name] = window
		nextLists[name] = slidingListMemory{
			Ranges:  append([][2]int(nil), cfg.Ranges...),
			Ordered: ordered,
			Window:  window,
			Count:   len(ordered),
			DefKey:  definitionKey(cfg),
		}
		if !seen || len(ops) > 0 || prev.Count != len(ordered) {
			resp.Lists[name] = slidingListResult{Count: len(ordered), Ops: ops}
		}
		if len(ops) > 0 || (seen && prev.Count != len(ordered)) {
			wake = true
		}
		for _, id := range ordered {
			listNames[id] = append(listNames[id], name)
		}
		for _, id := range window {
			addSlidingNeed(needs, id, cfg.TimelineLimit, cfg.Required)
		}
	}
	subNames := make([]string, 0, len(view.Subs))
	for id := range view.Subs {
		subNames = append(subNames, id)
	}
	sort.Strings(subNames)
	for _, id := range subNames {
		info, ok := members[id]
		if !ok || !info.visible() {
			continue
		}
		sub := view.Subs[id]
		addSlidingNeed(needs, id, sub.TimelineLimit, sub.Required)
	}
	for id, info := range members {
		if info.Forgotten || info.Kicked || info.Membership != string(MembershipLeave) {
			continue
		}
		prev, ok := base.sent[id]
		if !ok || prev.Membership == string(MembershipLeave) || prev.Membership == "" {
			continue
		}
		addSlidingNeed(needs, id, 1, nil)
	}

	nextSent := cloneSentRooms(base.sent)
	roomIDs := make([]string, 0, len(needs))
	for id := range needs {
		roomIDs = append(roomIDs, id)
	}
	sort.Strings(roomIDs)
	since := base.streamPos
	for _, id := range roomIDs {
		need := needs[id]
		meta, ok := index[id]
		if !ok {
			meta = s.metaFromMember(id, members[id])
		}
		need.Lists = listNames[id]
		var prevPtr *slidingSentRoom
		if prev, seen := base.sent[id]; seen {
			copyPrev := prev
			prevPtr = &copyPrev
		}
		room, sent, include := s.buildSlidingRoom(userID, deviceID, meta, *need, since, prevPtr)
		if include && room != nil {
			resp.Rooms[id] = room
			nextSent[id] = sent
			wake = true
		}
	}
	initial := since <= 0 && len(base.sent) == 0
	ext, extWake := s.buildSlidingExtensions(userID, deviceID, since, until, initial, view.Ext, windows, joinedRoomIDs(metas))
	if ext != nil {
		resp.Extensions = ext
	}
	if extWake {
		wake = true
	}
	if len(resp.Lists) == 0 {
		resp.Lists = nil
	}
	if len(resp.Rooms) == 0 {
		resp.Rooms = nil
	}
	next := slidingSnapshot{
		streamPos: until,
		sent:      nextSent,
		lists:     nextLists,
		sticky: slidingSticky{
			Lists: cloneListConfigs(view.Lists),
			Subs:  cloneRoomSubs(view.Subs),
			Ext:   cloneExtConfig(view.Ext),
		},
	}
	return resp, wake, next, nil
}

func addSlidingNeed(needs map[string]*slidingRoomNeed, id string, limit int, required []slidingStateSel) {
	cur := needs[id]
	if cur == nil {
		cur = &slidingRoomNeed{}
		needs[id] = cur
	}
	if limit > cur.TimelineLimit {
		cur.TimelineLimit = limit
	}
	cur.Required = unionSelectors(cur.Required, required)
}

func (s *SyncService) metaFromMember(roomID string, info slidingMemberInfo) slidingRoomMeta {
	meta := slidingRoomMeta{
		ID:         roomID,
		Membership: info.Membership,
		Direct:     info.Direct,
		Kicked:     info.Kicked,
		EventTS:    info.EventTS,
		Bump:       info.EventTS,
	}
	var room MatrixRoom
	if err := s.syncDB().Where("room_id = ?", roomID).Limit(1).Find(&room).Error; err == nil && room.RoomID != "" {
		if room.Name != nil {
			meta.Name = *room.Name
		}
		if room.AvatarURL != nil {
			meta.Avatar = *room.AvatarURL
		}
		meta.Direct = meta.Direct || room.IsDirect
		meta.Encrypted = room.IsEncrypted
		if room.RoomType != nil && *room.RoomType != "" {
			kind := *room.RoomType
			meta.RoomType = &kind
		}
		if meta.Bump == 0 && room.LastEventTS != nil {
			meta.Bump = *room.LastEventTS
		}
	}
	return meta
}
