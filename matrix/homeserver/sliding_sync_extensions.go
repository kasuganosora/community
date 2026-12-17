package homeserver

import (
	"sort"
	"time"
)

func (s *SyncService) buildSlidingExtensions(userID, deviceID string, since, until int64, initial bool, ext slidingExtConfig, windows map[string][]string, joined []string) (*slidingExtResult, bool) {
	result := &slidingExtResult{}
	wake := false
	if ext.ToDevice.Enabled && ext.ToDevice.Limit != 0 {
		events, next, changed := s.slidingToDevice(userID, deviceID, ext.ToDevice)
		if changed {
			result.ToDevice = &slidingToDeviceResult{NextBatch: next, Events: events}
			wake = true
		}
	}
	if ext.E2EE {
		e2ee, changed := s.slidingE2EE(userID, deviceID, since, initial, joined)
		result.E2EE = &e2ee
		if changed {
			wake = true
		}
	}
	if ext.AccountData.Enabled {
		global, rooms := s.slidingAccountData(userID, since, until, initial, ext.AccountData, windows)
		if len(global) > 0 || len(rooms) > 0 {
			result.AccountData = &slidingAccountResult{Global: global, Rooms: rooms}
			wake = true
		}
	}
	if ext.Receipts.Enabled {
		rooms := s.slidingReceipts(userID, since, until, ext.Receipts, windows)
		if len(rooms) > 0 {
			result.Receipts = &slidingReceiptsResult{Rooms: rooms}
			wake = true
		}
	}
	if ext.Typing.Enabled {
		rooms := s.slidingTyping(since, until, initial, ext.Typing, windows)
		if len(rooms) > 0 {
			result.Typing = &slidingTypingResult{Rooms: rooms}
			wake = true
		}
	}
	if result.ToDevice == nil && result.E2EE == nil && result.AccountData == nil && result.Receipts == nil && result.Typing == nil {
		return nil, false
	}
	return result, wake
}

func (s *SyncService) slidingToDevice(userID, deviceID string, cfg slidingToDeviceCfg) ([]*ToDeviceEvent, string, bool) {
	limit := cfg.Limit
	if limit <= 0 {
		limit = 100
	}
	messages, batchID, err := s.getToDeviceMessagesLimited(userID, deviceID, cfg.Since, limit)
	if err != nil || messages == nil || len(messages.Events) == 0 {
		return nil, "", false
	}
	next := ""
	if batchID != "" {
		next = "s0_d" + batchID
	}
	return messages.Events, next, true
}

func (s *SyncService) slidingE2EE(userID, deviceID string, since int64, initial bool, joined []string) (slidingE2EEResult, bool) {
	changed := map[string]bool{}
	left := map[string]bool{}
	if !initial && since > 0 {
		users, gone := s.getDeviceListUpdates(userID, joined, since)
		for _, id := range users {
			if id != "" && id != userID {
				changed[id] = true
			}
		}
		for _, id := range gone {
			if id != "" && id != userID && !changed[id] {
				left[id] = true
			}
		}
		if s.ownDevicesChanged(userID, since) {
			changed[userID] = true
			delete(left, userID)
		}
	}
	if initial {
		changed[userID] = true
	}
	result := slidingE2EEResult{
		OTKCounts:      s.slidingOTKCounts(userID, deviceID),
		UnusedFallback: []string{},
	}
	if len(changed) > 0 || len(left) > 0 {
		result.DeviceLists = &slidingDeviceLists{
			Changed: mapKeys(changed),
			Left:    mapKeys(left),
		}
	}
	return result, len(changed) > 0 || len(left) > 0
}

func (s *SyncService) ownDevicesChanged(userID string, since int64) bool {
	if since <= 0 {
		return false
	}
	sinceAt := sinceTime(since)
	var count int64
	if err := s.syncDB().Model(&DeviceListChange{}).Where("user_id = ? AND changed_at > ?", userID, since).Count(&count).Error; err == nil && count > 0 {
		return true
	}
	if s.countNewer(&MatrixDeviceKey{}, "user_id = ? AND updated_at > ?", userID, sinceAt) > 0 {
		return true
	}
	if s.countNewer(&MatrixCrossSigningKey{}, "user_id = ? AND updated_at > ?", userID, sinceAt) > 0 {
		return true
	}
	return s.countNewer(&MatrixUserSession{}, "user_id = ? AND created_at > ?", userID, sinceAt) > 0
}

func (s *SyncService) countNewer(model any, where string, userID string, since time.Time) int64 {
	var count int64
	if err := s.syncDB().Model(model).Where(where, userID, since).Count(&count).Error; err != nil {
		return 0
	}
	return count
}

func (s *SyncService) slidingOTKCounts(userID, deviceID string) map[string]int64 {
	counts := map[string]int64{"signed_curve25519": 0, "curve25519": 0}
	if s.HS != nil && s.HS.KeyStore != nil {
		for algorithm, count := range s.HS.KeyStore.GetOneTimeKeysCount(userID, deviceID) {
			counts[algorithm] = int64(count)
		}
	}
	return counts
}

func (s *SyncService) slidingAccountData(userID string, since, until int64, initial bool, cfg slidingScopedCfg, windows map[string][]string) ([]slidingAccountEvent, map[string][]slidingAccountEvent) {
	global := s.accountEvents(userID, "", since, until, initial)
	rooms := map[string][]slidingAccountEvent{}
	for _, roomID := range scopedRoomIDs(cfg, windows) {
		events := s.accountEvents(userID, roomID, since, until, initial)
		if len(events) > 0 {
			rooms[roomID] = events
		}
	}
	global = s.attachSlidingPushRules(userID, since, until, initial, global)
	return global, rooms
}

// attachSlidingPushRules publishes m.push_rules on initial sliding sync and
// on an incremental poll whose since/pos window contains a push-rule change.
func (s *SyncService) attachSlidingPushRules(userID string, since, until int64, initial bool, global []slidingAccountEvent) []slidingAccountEvent {
	if s.HS == nil || s.HS.Push == nil {
		return global
	}
	include := initial || since <= 0
	if !include {
		changed, err := s.HS.Push.EnsureDefaultRules(userID)
		if err != nil || (!changed && !s.pushRulesChangedSince(userID, since, until)) {
			return global
		}
	}
	rules, err := s.HS.Push.GetPushRules(userID)
	if err != nil {
		return global
	}
	content := map[string]any{"global": rules.Global}
	for i := range global {
		if global[i].Type == "m.push_rules" {
			global[i].Content = content
			return global
		}
	}
	return append(global, slidingAccountEvent{Type: "m.push_rules", Content: content})
}

func (s *SyncService) accountEvents(userID, roomID string, since, until int64, initial bool) []slidingAccountEvent {
	query := s.syncDB().Where("user_id = ? AND data_type <> ''", userID)
	if roomID == "" {
		query = query.Where("room_id IS NULL")
	} else {
		query = query.Where("room_id = ?", roomID)
	}
	if !initial && since > 0 {
		query = query.Where("updated_at > ?", sinceTime(since))
		if until > 0 {
			query = query.Where("updated_at <= ?", sinceTime(until))
		}
	}
	var rows []MatrixAccountData
	if err := query.Find(&rows).Error; err != nil {
		return nil
	}
	events := make([]slidingAccountEvent, 0, len(rows))
	for _, row := range rows {
		content := row.Content
		if content == nil {
			content = map[string]any{}
		}
		events = append(events, slidingAccountEvent{Type: row.DataType, Content: content})
	}
	return events
}

func (s *SyncService) slidingReceipts(userID string, since, until int64, cfg slidingScopedCfg, windows map[string][]string) map[string]slidingEphemeral {
	out := map[string]slidingEphemeral{}
	for _, roomID := range scopedRoomIDs(cfg, windows) {
		content := s.getReceiptsForUser(roomID, userID, since)
		if until > 0 && since > 0 {
			content = receiptsUntil(content, until)
		}
		if len(content) == 0 {
			continue
		}
		out[roomID] = slidingEphemeral{Type: "m.receipt", Content: content}
	}
	return out
}

func receiptsUntil(content map[string]any, until int64) map[string]any {
	if len(content) == 0 {
		return content
	}
	filtered := map[string]any{}
	for eventID, raw := range content {
		types, ok := raw.(map[string]any)
		if !ok {
			filtered[eventID] = raw
			continue
		}
		keptTypes := map[string]any{}
		for kind, usersRaw := range types {
			users, ok := usersRaw.(map[string]any)
			if !ok {
				keptTypes[kind] = usersRaw
				continue
			}
			keptUsers := map[string]any{}
			for userID, dataRaw := range users {
				data, ok := dataRaw.(map[string]any)
				if !ok {
					keptUsers[userID] = dataRaw
					continue
				}
				ts, _ := data["ts"].(int64)
				if ts == 0 {
					if n, ok := data["ts"].(float64); ok {
						ts = int64(n)
					}
				}
				if ts == 0 || ts <= until {
					keptUsers[userID] = data
				}
			}
			if len(keptUsers) > 0 {
				keptTypes[kind] = keptUsers
			}
		}
		if len(keptTypes) > 0 {
			filtered[eventID] = keptTypes
		}
	}
	return filtered
}

func (s *SyncService) slidingTyping(since, until int64, initial bool, cfg slidingScopedCfg, windows map[string][]string) map[string]slidingEphemeral {
	out := map[string]slidingEphemeral{}
	for _, roomID := range scopedRoomIDs(cfg, windows) {
		changed := getLastTypingChange(roomID)
		if !initial && since > 0 && (changed <= since || (until > 0 && changed > until)) {
			continue
		}
		users := s.getTypingUsers(roomID)
		if users == nil {
			users = []string{}
		}
		if initial && len(users) == 0 {
			continue
		}
		if !initial && since > 0 && changed == 0 && len(users) == 0 {
			continue
		}
		out[roomID] = slidingEphemeral{Type: "m.typing", Content: map[string]any{"user_ids": users}}
	}
	return out
}

func scopedRoomIDs(cfg slidingScopedCfg, windows map[string][]string) []string {
	if !cfg.Enabled {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0)
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	if cfg.AllLists {
		names := make([]string, 0, len(windows))
		for name := range windows {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			for _, id := range windows[name] {
				add(id)
			}
		}
	} else {
		for _, name := range cfg.Lists {
			for _, id := range windows[name] {
				add(id)
			}
		}
	}
	for _, id := range cfg.Rooms {
		add(id)
	}
	return out
}

func mapKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func joinedRoomIDs(metas []slidingRoomMeta) []string {
	out := make([]string, 0)
	for _, meta := range metas {
		if meta.Membership == string(MembershipJoin) {
			out = append(out, meta.ID)
		}
	}
	sort.Strings(out)
	return out
}
