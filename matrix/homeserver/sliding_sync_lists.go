package homeserver

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// List configuration is the unstable MSC4186 shape: ranges is a list of
// inclusive [start, end] pairs, required_state is [type, state_key] tuples
// (with "*", "$ME" and "$LAZY"), and sort defaults to recency via bump_stamp.

type slidingStateSel struct {
	Type string
	Key  string
}

type slidingTypeMatch struct {
	Null  bool
	Value string
}

type slidingFilters struct {
	Direct    *bool
	Encrypted *bool
	Invite    *bool
	RoomTypes []slidingTypeMatch
	NotTypes  []slidingTypeMatch
	Tags      []string
	NotTags   []string
}

type slidingListConfig struct {
	Ranges        [][2]int
	TimelineLimit int
	Required      []slidingStateSel
	Filters       *slidingFilters
	Sort          []string
}

type slidingRoomSub struct {
	TimelineLimit int
	Required      []slidingStateSel
}

type slidingToDeviceCfg struct {
	Enabled bool
	Limit   int
	Since   string
}

type slidingScopedCfg struct {
	Enabled  bool
	AllLists bool
	Lists    []string
	Rooms    []string
}

type slidingExtConfig struct {
	ToDevice    slidingToDeviceCfg
	E2EE        bool
	AccountData slidingScopedCfg
	Receipts    slidingScopedCfg
	Typing      slidingScopedCfg
}

type slidingRoomMeta struct {
	ID         string
	Membership string
	Direct     bool
	Encrypted  bool
	RoomType   *string
	Tags       map[string]bool
	Bump       int64
	Name       string
	Avatar     string
	Notif      int64
	Highlight  int64
	Kicked     bool
	EventTS    int64
}

type slidingMemberInfo struct {
	Membership string
	Forgotten  bool
	Kicked     bool
	Direct     bool
	EventTS    int64
}

func (m slidingMemberInfo) visible() bool {
	if m.Forgotten || m.Membership == "" {
		return false
	}
	switch m.Membership {
	case string(MembershipJoin), string(MembershipInvite), string(MembershipKnock), string(MembershipLeave), string(MembershipBan):
		return true
	default:
		return false
	}
}

func (m slidingMemberInfo) inSlidingList() bool {
	if m.Forgotten {
		return false
	}
	switch m.Membership {
	case string(MembershipJoin), string(MembershipInvite), string(MembershipKnock), string(MembershipBan):
		return true
	case string(MembershipLeave):
		return m.Kicked
	default:
		return false
	}
}

func (f *slidingFilters) match(meta slidingRoomMeta) bool {
	if f == nil {
		return true
	}
	if f.Invite != nil {
		invited := meta.Membership == string(MembershipInvite)
		if *f.Invite != invited {
			return false
		}
	}
	if f.Direct != nil && *f.Direct != meta.Direct {
		return false
	}
	if f.Encrypted != nil && *f.Encrypted != meta.Encrypted {
		return false
	}
	if len(f.RoomTypes) > 0 && !typeListed(meta.RoomType, f.RoomTypes) {
		return false
	}
	if typeListed(meta.RoomType, f.NotTypes) {
		return false
	}
	for _, tag := range f.NotTags {
		if meta.Tags[tag] {
			return false
		}
	}
	if len(f.Tags) > 0 {
		found := false
		for _, tag := range f.Tags {
			if meta.Tags[tag] {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func typeListed(roomType *string, list []slidingTypeMatch) bool {
	if len(list) == 0 {
		return false
	}
	blank := roomType == nil || *roomType == ""
	for _, item := range list {
		if item.Null {
			if blank {
				return true
			}
			continue
		}
		if !blank && *roomType == item.Value {
			return true
		}
	}
	return false
}

func normalizeSortKey(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "by_recency", "recency", "bump_stamp", "by_bump_stamp":
		return "recency"
	case "by_notification_count", "notification_count":
		return "notification"
	case "by_highlight_count", "highlight_count":
		return "highlight"
	case "by_name", "name":
		return "name"
	default:
		return ""
	}
}

func slidingLess(a, b slidingRoomMeta, keys []string) bool {
	for _, key := range keys {
		switch normalizeSortKey(key) {
		case "recency":
			if a.Bump != b.Bump {
				return a.Bump > b.Bump
			}
		case "notification":
			if a.Notif != b.Notif {
				return a.Notif > b.Notif
			}
		case "highlight":
			if a.Highlight != b.Highlight {
				return a.Highlight > b.Highlight
			}
		case "name":
			an := strings.ToLower(a.Name)
			bn := strings.ToLower(b.Name)
			if an != bn {
				return an < bn
			}
		}
	}
	return a.ID < b.ID
}

func sortNeedsCounts(lists map[string]slidingListConfig) bool {
	for _, cfg := range lists {
		for _, key := range cfg.Sort {
			switch normalizeSortKey(key) {
			case "notification", "highlight":
				return true
			}
		}
	}
	return false
}

func applySlidingList(metas []slidingRoomMeta, cfg slidingListConfig) []string {
	matched := make([]slidingRoomMeta, 0, len(metas))
	for _, meta := range metas {
		if cfg.Filters == nil || cfg.Filters.match(meta) {
			matched = append(matched, meta)
		}
	}
	keys := cfg.Sort
	if len(keys) == 0 {
		keys = []string{"by_recency"}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		return slidingLess(matched[i], matched[j], keys)
	})
	ids := make([]string, len(matched))
	for i, meta := range matched {
		ids[i] = meta.ID
	}
	return ids
}

func roomsInRange(ordered []string, start, end int) []string {
	if start < 0 {
		start = 0
	}
	if start >= len(ordered) || end < start {
		return nil
	}
	if end >= len(ordered) {
		end = len(ordered) - 1
	}
	out := make([]string, end-start+1)
	copy(out, ordered[start:end+1])
	return out
}

func windowRooms(ordered []string, ranges [][2]int) []string {
	if len(ranges) == 0 {
		return append([]string(nil), ordered...)
	}
	seen := map[string]bool{}
	out := make([]string, 0)
	for _, rg := range ranges {
		for _, id := range roomsInRange(ordered, rg[0], rg[1]) {
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func rangesEqual(a, b [][2]int) bool {
	return slices.EqualFunc(a, b, func(x, y [2]int) bool { return x == y })
}

func indexInRanges(index int, ranges [][2]int) bool {
	if len(ranges) == 0 {
		return true
	}
	for _, rg := range ranges {
		if index >= rg[0] && index <= rg[1] {
			return true
		}
	}
	return false
}

func insertedOne(prev, next []string) (int, string, bool) {
	if len(next) != len(prev)+1 || len(next) > 2000 {
		return 0, "", false
	}
	for i := range next {
		rest := make([]string, 0, len(next)-1)
		rest = append(rest, next[:i]...)
		rest = append(rest, next[i+1:]...)
		if slices.Equal(rest, prev) {
			return i, next[i], true
		}
	}
	return 0, "", false
}

func deletedOne(prev, next []string) (int, bool) {
	if len(prev) != len(next)+1 || len(prev) > 2000 {
		return 0, false
	}
	for i := range prev {
		rest := make([]string, 0, len(prev)-1)
		rest = append(rest, prev[:i]...)
		rest = append(rest, prev[i+1:]...)
		if slices.Equal(rest, next) {
			return i, true
		}
	}
	return 0, false
}

func rangePtr(start, end int) *[2]int {
	rg := [2]int{start, end}
	return &rg
}

func syncOps(ranges [][2]int, ordered []string) []slidingOp {
	ops := make([]slidingOp, 0, len(ranges))
	source := ranges
	if len(source) == 0 && len(ordered) > 0 {
		source = [][2]int{{0, len(ordered) - 1}}
	}
	for _, rg := range source {
		ids := roomsInRange(ordered, rg[0], rg[1])
		if len(ids) == 0 {
			continue
		}
		ops = append(ops, slidingOp{Op: "SYNC", Range: rangePtr(rg[0], rg[1]), RoomIDs: ids})
	}
	return ops
}

func invalidateOps(ranges [][2]int) []slidingOp {
	ops := make([]slidingOp, 0, len(ranges))
	for _, rg := range ranges {
		ops = append(ops, slidingOp{Op: "INVALIDATE", Range: rangePtr(rg[0], rg[1])})
	}
	return ops
}

// slidingListOps diffs the previous ordered room list into MSC4186 ops.
// A single insert or delete becomes INSERT or DELETE. Anything else is
// INVALIDATE of the previous ranges followed by SYNC of the requested ranges.
func slidingListOps(initial, definitionChanged bool, prevRanges [][2]int, prevOrdered []string, ranges [][2]int, ordered []string) (ops []slidingOp, window []string) {
	window = windowRooms(ordered, ranges)
	if initial {
		return syncOps(ranges, ordered), window
	}
	if !definitionChanged && rangesEqual(prevRanges, ranges) {
		if idx, id, ok := insertedOne(prevOrdered, ordered); ok && indexInRanges(idx, ranges) {
			index := idx
			return []slidingOp{{Op: "INSERT", Index: &index, RoomID: id}}, window
		}
		if idx, ok := deletedOne(prevOrdered, ordered); ok && indexInRanges(idx, prevRanges) {
			index := idx
			return []slidingOp{{Op: "DELETE", Index: &index}}, window
		}
		if slices.Equal(prevOrdered, ordered) {
			return nil, window
		}
	}
	ops = append(invalidateOps(prevRanges), syncOps(ranges, ordered)...)
	return ops, window
}

func stateFingerprint(sels []slidingStateSel) string {
	if len(sels) == 0 {
		return ""
	}
	cp := append([]slidingStateSel(nil), sels...)
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].Type == cp[j].Type {
			return cp[i].Key < cp[j].Key
		}
		return cp[i].Type < cp[j].Type
	})
	parts := make([]string, len(cp))
	for i, sel := range cp {
		parts[i] = sel.Type + "\x00" + sel.Key
	}
	return strings.Join(parts, "\n")
}

func unionSelectors(parts ...[]slidingStateSel) []slidingStateSel {
	seen := map[slidingStateSel]bool{}
	out := make([]slidingStateSel, 0)
	wildcard := false
	for _, part := range parts {
		for _, sel := range part {
			if sel.Type == "*" && sel.Key == "*" {
				wildcard = true
			}
			if seen[sel] {
				continue
			}
			seen[sel] = true
			out = append(out, sel)
		}
	}
	if wildcard {
		return []slidingStateSel{{Type: "*", Key: "*"}}
	}
	return out
}

func slidingStateMatch(eventType, stateKey string, sel slidingStateSel, userID string, lazy map[string]bool) bool {
	if sel.Type != "*" && sel.Type != eventType {
		return false
	}
	switch sel.Key {
	case "*":
		return true
	case "$ME":
		return stateKey == userID
	case "$LAZY":
		if eventType != string(EventTypeRoomMember) {
			return false
		}
		return lazy[stateKey]
	default:
		return stateKey == sel.Key
	}
}

func selectorsMatch(eventType, stateKey string, sels []slidingStateSel, userID string, lazy map[string]bool) bool {
	for _, sel := range sels {
		if slidingStateMatch(eventType, stateKey, sel, userID, lazy) {
			return true
		}
	}
	return false
}

func (s *SyncService) loadSlidingMembers(userID string) (map[string]slidingMemberInfo, error) {
	var rows []MatrixRoomMember
	if err := s.syncDB().Where("user_id = ?", userID).Find(&rows).Error; err != nil {
		return nil, err
	}
	eventIDs := make([]string, 0)
	for _, row := range rows {
		if row.EventID != "" && (row.Membership == MembershipLeave || row.Membership == MembershipBan) {
			eventIDs = append(eventIDs, row.EventID)
		}
	}
	senders := map[string]MatrixEvent{}
	if len(eventIDs) > 0 {
		var events []MatrixEvent
		if err := s.syncDB().Where("event_id IN ?", eventIDs).Find(&events).Error; err != nil {
			return nil, err
		}
		for i := range events {
			senders[events[i].EventID] = events[i]
		}
	}
	out := make(map[string]slidingMemberInfo, len(rows))
	for _, row := range rows {
		info := slidingMemberInfo{Membership: string(row.Membership), Forgotten: row.Forgotten}
		if row.IsDirect != nil && *row.IsDirect {
			info.Direct = true
		}
		if ev, ok := senders[row.EventID]; ok {
			info.EventTS = ev.OriginServerTS
			if row.Membership == MembershipBan || (row.Membership == MembershipLeave && ev.Sender != "" && ev.Sender != userID) {
				info.Kicked = true
			}
		} else if row.Membership == MembershipBan {
			info.Kicked = true
		}
		out[row.RoomID] = info
	}
	return out, nil
}

var slidingBumpTypes = []EventType{
	EventTypeRoomCreate,
	EventTypeRoomMessage,
	"m.room.encrypted",
	"m.sticker",
	"m.call.invite",
	"m.poll.start",
	"m.beacon_info",
}

func (s *SyncService) loadSlidingMetas(userID string, members map[string]slidingMemberInfo, needCounts bool) ([]slidingRoomMeta, error) {
	ids := make([]string, 0, len(members))
	for roomID, info := range members {
		if info.inSlidingList() {
			ids = append(ids, roomID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var rooms []MatrixRoom
	if err := s.syncDB().Where("room_id IN ?", ids).Find(&rooms).Error; err != nil {
		return nil, err
	}
	byRoom := make(map[string]MatrixRoom, len(rooms))
	for _, room := range rooms {
		byRoom[room.RoomID] = room
	}
	bumps := map[string]int64{}
	var bumpRows []struct {
		RoomID string
		TS     int64
	}
	if err := s.syncDB().Model(&MatrixEvent{}).
		Select("room_id, MAX(origin_server_ts) AS ts").
		Where("room_id IN ? AND event_type IN ?", ids, slidingBumpTypes).
		Group("room_id").Scan(&bumpRows).Error; err != nil {
		return nil, err
	}
	for _, row := range bumpRows {
		bumps[row.RoomID] = row.TS
	}
	encrypted := map[string]bool{}
	var encRows []MatrixRoomState
	if err := s.syncDB().Select("room_id").Where("room_id IN ? AND event_type = ?", ids, EventTypeRoomEncryption).Find(&encRows).Error; err != nil {
		return nil, err
	}
	for _, row := range encRows {
		encrypted[row.RoomID] = true
	}
	createTypes := map[string]string{}
	var creates []MatrixEvent
	if err := s.syncDB().Select("room_id", "content").Where("room_id IN ? AND event_type = ?", ids, EventTypeRoomCreate).Find(&creates).Error; err != nil {
		return nil, err
	}
	for _, ev := range creates {
		if kind, ok := ev.Content["type"].(string); ok {
			createTypes[ev.RoomID] = kind
		}
	}
	tags := map[string]map[string]bool{}
	var tagRows []MatrixRoomTag
	if err := s.syncDB().Where("user_id = ? AND room_id IN ?", userID, ids).Find(&tagRows).Error; err != nil {
		return nil, err
	}
	for _, row := range tagRows {
		if tags[row.RoomID] == nil {
			tags[row.RoomID] = map[string]bool{}
		}
		tags[row.RoomID][row.Tag] = true
	}
	var roomData []MatrixAccountData
	if err := s.syncDB().Where("user_id = ? AND room_id IN ? AND data_type = ?", userID, ids, "m.tag").Find(&roomData).Error; err != nil {
		return nil, err
	}
	for _, row := range roomData {
		if row.RoomID == nil {
			continue
		}
		parsed := tagsFromAccount(row.Content)
		if tags[*row.RoomID] == nil {
			tags[*row.RoomID] = map[string]bool{}
		}
		for tag := range parsed {
			tags[*row.RoomID][tag] = true
		}
	}
	directRooms := s.directRoomSet(userID)
	metas := make([]slidingRoomMeta, 0, len(ids))
	for _, roomID := range ids {
		info := members[roomID]
		room := byRoom[roomID]
		meta := slidingRoomMeta{
			ID:         roomID,
			Membership: info.Membership,
			Direct:     room.IsDirect || info.Direct || directRooms[roomID],
			Encrypted:  room.IsEncrypted || encrypted[roomID],
			Tags:       tags[roomID],
			Bump:       bumps[roomID],
			Kicked:     info.Kicked,
			EventTS:    info.EventTS,
		}
		if meta.Bump == 0 {
			meta.Bump = info.EventTS
		}
		if meta.Bump == 0 && room.LastEventTS != nil {
			meta.Bump = *room.LastEventTS
		}
		if room.Name != nil {
			meta.Name = *room.Name
		}
		if room.AvatarURL != nil {
			meta.Avatar = *room.AvatarURL
		}
		if room.RoomType != nil && *room.RoomType != "" {
			kind := *room.RoomType
			meta.RoomType = &kind
		} else if kind := createTypes[roomID]; kind != "" {
			meta.RoomType = &kind
		}
		if needCounts && info.Membership == string(MembershipJoin) {
			unread := s.getUnreadNotifications(roomID, userID)
			meta.Notif = unread.NotificationCount
			meta.Highlight = unread.HighlightCount
		}
		metas = append(metas, meta)
	}
	return metas, nil
}

func (s *SyncService) directRoomSet(userID string) map[string]bool {
	out := map[string]bool{}
	var rows []MatrixAccountData
	if err := s.syncDB().Where("user_id = ? AND data_type = ? AND room_id IS NULL", userID, "m.direct").Find(&rows).Error; err != nil {
		return out
	}
	for _, row := range rows {
		for id := range directRoomsFromAccount(row.Content) {
			out[id] = true
		}
	}
	return out
}

func directRoomsFromAccount(content map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, raw := range content {
		switch rooms := raw.(type) {
		case []any:
			for _, item := range rooms {
				if id, ok := item.(string); ok && id != "" {
					out[id] = true
				}
			}
		case []string:
			for _, id := range rooms {
				if id != "" {
					out[id] = true
				}
			}
		}
	}
	return out
}

func tagsFromAccount(content map[string]any) map[string]bool {
	out := map[string]bool{}
	raw, _ := content["tags"].(map[string]any)
	for tag := range raw {
		if tag != "" {
			out[tag] = true
		}
	}
	return out
}

func definitionKey(cfg slidingListConfig) string {
	var b strings.Builder
	b.WriteString("sort=")
	b.WriteString(strings.Join(cfg.Sort, ","))
	if cfg.Filters == nil {
		return b.String()
	}
	f := cfg.Filters
	b.WriteString("|d=")
	b.WriteString(boolKey(f.Direct))
	b.WriteString("|e=")
	b.WriteString(boolKey(f.Encrypted))
	b.WriteString("|i=")
	b.WriteString(boolKey(f.Invite))
	for _, item := range f.RoomTypes {
		b.WriteString("|rt=")
		b.WriteString(typeKey(item))
	}
	for _, item := range f.NotTypes {
		b.WriteString("|nt=")
		b.WriteString(typeKey(item))
	}
	b.WriteString("|tags=")
	b.WriteString(strings.Join(f.Tags, ","))
	b.WriteString("|not=")
	b.WriteString(strings.Join(f.NotTags, ","))
	return b.String()
}

func boolKey(v *bool) string {
	if v == nil {
		return ""
	}
	if *v {
		return "1"
	}
	return "0"
}

func typeKey(item slidingTypeMatch) string {
	if item.Null {
		return "null"
	}
	return item.Value
}

func cloneListConfigs(in map[string]slidingListConfig) map[string]slidingListConfig {
	out := make(map[string]slidingListConfig, len(in))
	for key, cfg := range in {
		cfg.Ranges = append([][2]int(nil), cfg.Ranges...)
		cfg.Required = append([]slidingStateSel(nil), cfg.Required...)
		cfg.Sort = append([]string(nil), cfg.Sort...)
		if cfg.Filters != nil {
			filters := *cfg.Filters
			filters.RoomTypes = append([]slidingTypeMatch(nil), cfg.Filters.RoomTypes...)
			filters.NotTypes = append([]slidingTypeMatch(nil), cfg.Filters.NotTypes...)
			filters.Tags = append([]string(nil), cfg.Filters.Tags...)
			filters.NotTags = append([]string(nil), cfg.Filters.NotTags...)
			cfg.Filters = &filters
		}
		out[key] = cfg
	}
	return out
}

func cloneRoomSubs(in map[string]slidingRoomSub) map[string]slidingRoomSub {
	out := make(map[string]slidingRoomSub, len(in))
	for key, sub := range in {
		sub.Required = append([]slidingStateSel(nil), sub.Required...)
		out[key] = sub
	}
	return out
}

func cloneScoped(in slidingScopedCfg) slidingScopedCfg {
	in.Lists = append([]string(nil), in.Lists...)
	in.Rooms = append([]string(nil), in.Rooms...)
	return in
}

func cloneExtConfig(in slidingExtConfig) slidingExtConfig {
	in.AccountData = cloneScoped(in.AccountData)
	in.Receipts = cloneScoped(in.Receipts)
	in.Typing = cloneScoped(in.Typing)
	return in
}

func metaIndex(metas []slidingRoomMeta) map[string]slidingRoomMeta {
	out := make(map[string]slidingRoomMeta, len(metas))
	for _, meta := range metas {
		out[meta.ID] = meta
	}
	return out
}

func sinceTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Unix(0, 0)
	}
	return time.UnixMilli(ms)
}
