package homeserver

import (
	"context"
	"fmt"
	"sort"
)

type slidingRoomNeed struct {
	TimelineLimit int
	Required      []slidingStateSel
	Lists         []string
}

func (s *SyncService) buildSlidingRoom(userID, deviceID string, meta slidingRoomMeta, need slidingRoomNeed, since int64, prev *slidingSentRoom) (*slidingRoomResult, slidingSentRoom, bool) {
	limit := need.TimelineLimit
	if limit < 0 {
		limit = 0
	}
	if limit > slidingSyncMaxTimeline {
		limit = slidingSyncMaxTimeline
	}
	fp := stateFingerprint(need.Required)
	force := prev == nil || prev.TimelineLimit < limit || prev.StateFP != fp || prev.Membership != meta.Membership
	membership := meta.Membership
	if membership == string(MembershipInvite) || membership == string(MembershipKnock) {
		return s.buildSlidingInvite(userID, meta, need, prev, force)
	}
	room := &slidingRoomResult{Membership: membership}
	cutoff := int64(0)
	if membership != string(MembershipJoin) && meta.EventTS > 0 {
		cutoff = meta.EventTS
	}
	events, limited, prevBatch, numLive, err := s.slidingTimeline(meta.ID, userID, deviceID, since, limit, force || since <= 0, cutoff)
	if err != nil {
		s.noteReadError(err)
		events = nil
	}
	lazy := s.slidingLazyKeys(meta.ID, userID, events)
	var state []*ClientEvent
	if len(need.Required) > 0 {
		if force || prev == nil {
			state = s.slidingCurrentState(meta.ID, userID, need.Required, lazy)
		} else if since > 0 {
			state = s.slidingStateDelta(meta.ID, userID, since, need.Required, lazy)
		}
	}
	unread := &UnreadNotifications{}
	joined, invited := int64(0), int64(0)
	if membership == string(MembershipJoin) || membership == string(MembershipLeave) || membership == string(MembershipBan) {
		unread = s.getUnreadNotifications(meta.ID, userID)
		s.syncDB().Model(&MatrixRoomMember{}).Where("room_id = ? AND membership = ?", meta.ID, MembershipJoin).Count(&joined)
		s.syncDB().Model(&MatrixRoomMember{}).Where("room_id = ? AND membership = ?", meta.ID, MembershipInvite).Count(&invited)
	}
	sent := slidingSentRoom{
		TimelineLimit: limit,
		StateFP:       fp,
		Membership:    membership,
		Name:          meta.Name,
		Avatar:        meta.Avatar,
		Direct:        meta.Direct,
		Bump:          meta.Bump,
		Notif:         unread.NotificationCount,
		Highlight:     unread.HighlightCount,
		Joined:        joined,
		Invited:       invited,
	}
	changedSummary := prev == nil || prev.Name != meta.Name || prev.Avatar != meta.Avatar || prev.Direct != meta.Direct ||
		prev.Bump != meta.Bump || prev.Notif != unread.NotificationCount || prev.Highlight != unread.HighlightCount ||
		prev.Joined != joined || prev.Invited != invited || prev.Membership != membership
	if !force && len(events) == 0 && len(state) == 0 && !changedSummary {
		return nil, sent, false
	}
	if force || prev == nil || (prev.Name == "" && meta.Name != "") || (prev.Name != "" && meta.Name == "") {
		room.Initial = force || prev == nil
	}
	if room.Initial || prev == nil || prev.Name != meta.Name {
		if meta.Name != "" {
			room.Name = &meta.Name
		}
	}
	if room.Initial || prev == nil || prev.Avatar != meta.Avatar {
		if meta.Avatar != "" {
			room.Avatar = &meta.Avatar
		}
	}
	if (room.Initial || prev == nil || prev.Direct != meta.Direct) && meta.Direct {
		room.IsDM = boolPtr(true)
	} else if prev != nil && prev.Direct && !meta.Direct {
		room.IsDM = boolPtr(false)
	}
	if meta.Name == "" && (room.Initial || prev == nil) {
		room.Heroes = s.slidingHeroes(meta.ID, userID)
	}
	if len(state) > 0 {
		room.RequiredState = state
	}
	if len(events) > 0 {
		room.Timeline = events
		room.PrevBatch = prevBatch
		room.NumLive = intPtr(numLive)
	} else if room.Initial {
		room.NumLive = intPtr(0)
	}
	if limited {
		room.Limited = true
	}
	if room.Initial || prev == nil || prev.Notif != unread.NotificationCount {
		room.NotificationCount = int64Ptr(unread.NotificationCount)
	}
	if room.Initial || prev == nil || prev.Highlight != unread.HighlightCount {
		room.HighlightCount = int64Ptr(unread.HighlightCount)
	}
	if room.Initial || prev == nil || prev.Joined != joined {
		room.JoinedCount = int64Ptr(joined)
	}
	if room.Initial || prev == nil || prev.Invited != invited {
		room.InvitedCount = int64Ptr(invited)
	}
	if meta.Bump > 0 && (room.Initial || prev == nil || prev.Bump != meta.Bump) {
		room.BumpStamp = int64Ptr(meta.Bump)
		room.Timestamp = int64Ptr(meta.Bump)
	}
	if len(need.Lists) > 0 {
		room.Lists = append([]string(nil), need.Lists...)
	}
	return room, sent, true
}

func (s *SyncService) buildSlidingInvite(userID string, meta slidingRoomMeta, need slidingRoomNeed, prev *slidingSentRoom, force bool) (*slidingRoomResult, slidingSentRoom, bool) {
	sent := slidingSentRoom{
		TimelineLimit: need.TimelineLimit,
		StateFP:       stateFingerprint(need.Required),
		Membership:    meta.Membership,
		Name:          meta.Name,
		Avatar:        meta.Avatar,
		Direct:        meta.Direct,
		Bump:          meta.Bump,
	}
	if !force && prev != nil {
		return nil, sent, false
	}
	stripped := s.slidingStrippedState(meta.ID)
	if meta.Name == "" {
		meta.Name = strippedName(stripped)
	}
	if meta.Avatar == "" {
		meta.Avatar = strippedAvatar(stripped)
	}
	sent.Name = meta.Name
	sent.Avatar = meta.Avatar
	room := &slidingRoomResult{
		Initial:           true,
		Membership:        meta.Membership,
		InviteState:       stripped,
		NumLive:           intPtr(0),
		NotificationCount: int64Ptr(0),
		HighlightCount:    int64Ptr(0),
	}
	if meta.Name != "" {
		room.Name = &meta.Name
	} else {
		room.Heroes = heroesFromStripped(stripped, userID)
	}
	if meta.Avatar != "" {
		room.Avatar = &meta.Avatar
	}
	if meta.Direct {
		room.IsDM = boolPtr(true)
	}
	if meta.Bump > 0 {
		room.BumpStamp = int64Ptr(meta.Bump)
		room.Timestamp = int64Ptr(meta.Bump)
	}
	if len(need.Lists) > 0 {
		room.Lists = append([]string(nil), need.Lists...)
	}
	return room, sent, true
}

func (s *SyncService) slidingTimeline(roomID, userID, deviceID string, since int64, limit int, latest bool, cutoff int64) ([]*ClientEvent, bool, string, int, error) {
	if limit <= 0 {
		return nil, false, "", 0, nil
	}
	var reader *clientHistoryReader
	query := s.syncDB().Where("room_id = ?", roomID)
	if cutoff > 0 {
		query = query.Where("origin_server_ts <= ?", cutoff)
	}
	useLatest := latest || since <= 0
	if !useLatest {
		// since is the clock captured for the previous response. Events that
		// arrived after it belong in this timeline, including ones written
		// while the client was long-polling.
		query = query.Where("created_at > ?", sinceTime(since))
	}
	rows, err := s.readSyncTimeline(query, roomID, userID, limit+1, !useLatest, &reader, nil)
	if err != nil {
		return nil, false, "", 0, err
	}
	if !useLatest && since > 0 {
		arrived := rows[:0]
		for _, row := range rows {
			if eventArrivedAfter(row, since) {
				arrived = append(arrived, row)
			}
		}
		rows = arrived
	}
	limited := len(rows) > limit
	if limited {
		rows = rows[:limit]
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	numLive := 0
	if since > 0 {
		for i := len(rows) - 1; i >= 0; i-- {
			if eventArrivedAfter(rows[i], since) {
				numLive++
				continue
			}
			break
		}
	}
	prev := ""
	if len(rows) > 0 {
		prev = fmt.Sprintf("t%d_%s", rows[0].OriginServerTS, rows[0].EventID)
	}
	return s.clientEvents(rows, deviceID), limited, prev, numLive, nil
}

func (s *SyncService) slidingLazyKeys(roomID, userID string, timeline []*ClientEvent) map[string]bool {
	keep := map[string]bool{userID: true}
	for _, ev := range timeline {
		if ev != nil && ev.Sender != "" {
			keep[ev.Sender] = true
		}
		if ev != nil && ev.StateKey != nil && ev.Type == string(EventTypeRoomMember) {
			keep[*ev.StateKey] = true
		}
	}
	for _, hero := range s.slidingHeroes(roomID, userID) {
		keep[hero.UserID] = true
	}
	return keep
}

func (s *SyncService) slidingCurrentState(roomID, userID string, sels []slidingStateSel, lazy map[string]bool) []*ClientEvent {
	if s.HS == nil || s.HS.Room == nil {
		return nil
	}
	allMembers := false
	keep := map[string]bool{}
	for _, sel := range sels {
		if sel.Type != "*" && sel.Type != string(EventTypeRoomMember) {
			continue
		}
		switch sel.Key {
		case "*":
			allMembers = true
		case "$ME":
			keep[userID] = true
		case "$LAZY":
			for id := range lazy {
				keep[id] = true
			}
		default:
			keep[sel.Key] = true
		}
	}
	var events []*ClientEvent
	var err *MatrixError
	ctx := s.syncDB().Statement.Context
	if allMembers {
		events, err = s.HS.Room.GetRoomStateAllContext(ctx, roomID)
	} else {
		events, err = s.HS.Room.GetRoomStateLazyContext(ctx, roomID, keep)
	}
	if err != nil {
		return nil
	}
	return filterClientState(events, sels, userID, lazy)
}

func (s *SyncService) slidingStateDelta(roomID, userID string, since int64, sels []slidingStateSel, lazy map[string]bool) []*ClientEvent {
	query := s.syncDB().Where("room_id = ? AND state_key IS NOT NULL AND created_at > ?", roomID, sinceTime(since))
	var rows []MatrixEvent
	if err := query.Order("origin_server_ts ASC, event_id ASC").Find(&rows).Error; err != nil {
		s.noteReadError(err)
		return nil
	}
	latest := map[string]MatrixEvent{}
	order := make([]string, 0)
	for _, row := range rows {
		if row.StateKey == nil {
			continue
		}
		if !selectorsMatch(string(row.EventType), *row.StateKey, sels, userID, lazy) {
			continue
		}
		key := string(row.EventType) + "\x00" + *row.StateKey
		if _, ok := latest[key]; !ok {
			order = append(order, key)
		}
		latest[key] = row
	}
	out := make([]*ClientEvent, 0, len(order))
	for _, key := range order {
		row := latest[key]
		out = append(out, row.ToClientEventForDevice(""))
	}
	return out
}

func filterClientState(events []*ClientEvent, sels []slidingStateSel, userID string, lazy map[string]bool) []*ClientEvent {
	out := make([]*ClientEvent, 0)
	seen := map[string]bool{}
	for _, ev := range events {
		if ev == nil || ev.StateKey == nil {
			continue
		}
		if !selectorsMatch(ev.Type, *ev.StateKey, sels, userID, lazy) {
			continue
		}
		key := ev.Type + "\x00" + *ev.StateKey
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ev)
	}
	return out
}

func (s *SyncService) slidingHeroes(roomID, userID string) []slidingHero {
	var rows []MatrixRoomMember
	s.syncDB().Where("room_id = ? AND membership IN ?", roomID, []string{string(MembershipJoin), string(MembershipInvite)}).Find(&rows)
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Membership != rows[j].Membership {
			return rows[i].Membership == MembershipJoin
		}
		return rows[i].ID < rows[j].ID
	})
	picked := make([]MatrixRoomMember, 0, 5)
	for _, row := range rows {
		if row.UserID == "" || row.UserID == userID {
			continue
		}
		picked = append(picked, row)
		if len(picked) == 5 {
			break
		}
	}
	ctx := context.Background()
	if statement := s.syncDB().Statement; statement != nil && statement.Context != nil {
		ctx = statement.Context
	}
	refs := make([]*MatrixRoomMember, len(picked))
	need := make([]string, 0, len(picked))
	for i := range picked {
		refs[i] = &picked[i]
	}
	state := loadMemberStateContent(ctx, roomID, refs)
	for _, row := range picked {
		name, avatar := displayedMemberFields(row.DisplayName, row.AvatarURL, state[row.UserID], nil)
		if name == "" || avatar == "" {
			need = append(need, row.UserID)
		}
	}
	var published map[string]memberProfile
	if s.HS != nil && len(need) > 0 {
		published = s.HS.publishedProfilesFor(ctx, need)
	}
	heroes := make([]slidingHero, 0, len(picked))
	for _, row := range picked {
		var extra *memberProfile
		if profile, ok := published[row.UserID]; ok {
			extra = &profile
		}
		name, avatar := displayedMemberFields(row.DisplayName, row.AvatarURL, state[row.UserID], extra)
		heroes = append(heroes, slidingHero{UserID: row.UserID, DisplayName: name, AvatarURL: avatar})
	}
	return heroes
}

func (s *SyncService) slidingStrippedState(roomID string) []slidingStripped {
	if s.HS == nil || s.HS.Room == nil {
		return nil
	}
	events, err := s.HS.Room.GetRoomStateAllContext(s.syncDB().Statement.Context, roomID)
	if err != nil || len(events) == 0 {
		return nil
	}
	out := make([]slidingStripped, 0, len(events))
	for _, ev := range events {
		if ev == nil {
			continue
		}
		key := ""
		if ev.StateKey != nil {
			key = *ev.StateKey
		}
		content := ev.Content
		if content == nil {
			content = map[string]any{}
		}
		out = append(out, slidingStripped{Type: ev.Type, StateKey: key, Sender: ev.Sender, Content: content})
	}
	return out
}

func strippedName(events []slidingStripped) string {
	for _, ev := range events {
		if ev.Type == string(EventTypeRoomName) && ev.StateKey == "" {
			if name, ok := ev.Content["name"].(string); ok {
				return name
			}
		}
	}
	return ""
}

func strippedAvatar(events []slidingStripped) string {
	for _, ev := range events {
		if ev.Type == string(EventTypeRoomAvatar) && ev.StateKey == "" {
			if url, ok := ev.Content["url"].(string); ok {
				return url
			}
		}
	}
	return ""
}

func heroesFromStripped(events []slidingStripped, self string) []slidingHero {
	heroes := make([]slidingHero, 0, 5)
	for _, ev := range events {
		if ev.Type != string(EventTypeRoomMember) || ev.StateKey == "" || ev.StateKey == self {
			continue
		}
		membership, _ := ev.Content["membership"].(string)
		if membership != string(MembershipJoin) && membership != string(MembershipInvite) {
			continue
		}
		hero := slidingHero{UserID: ev.StateKey}
		if name, ok := ev.Content["displayname"].(string); ok {
			hero.DisplayName = name
		}
		if url, ok := ev.Content["avatar_url"].(string); ok {
			hero.AvatarURL = url
		}
		heroes = append(heroes, hero)
		if len(heroes) == 5 {
			break
		}
	}
	return heroes
}

func boolPtr(v bool) *bool    { return &v }
func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }
