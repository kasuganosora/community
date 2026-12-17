package homeserver

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

type slidingDelta struct {
	Pos        string
	Timeout    int
	ConnID     string
	Presence   string
	TxnID      string
	ListsSet   bool
	ListsClear bool
	Lists      map[string]json.RawMessage
	SubsSet    bool
	SubsClear  bool
	Subs       map[string]json.RawMessage
	ExtSet     bool
	ExtClear   bool
	Ext        json.RawMessage
}

func parseSlidingDelta(body []byte, query url.Values) (slidingDelta, *MatrixError) {
	if len(strings.TrimSpace(string(body))) == 0 {
		body = []byte(`{}`)
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil || probe == nil {
		return slidingDelta{}, &MatrixError{ErrCode: "M_BAD_JSON", Error: "Invalid JSON"}
	}
	var header struct {
		Pos         *string `json:"pos"`
		Timeout     *int    `json:"timeout"`
		ConnID      *string `json:"conn_id"`
		SetPresence *string `json:"set_presence"`
		TxnID       string  `json:"txn_id"`
	}
	if err := json.Unmarshal(body, &header); err != nil {
		return slidingDelta{}, &MatrixError{ErrCode: "M_BAD_JSON", Error: "Invalid JSON"}
	}
	delta := slidingDelta{TxnID: header.TxnID}
	if len(delta.TxnID) > 128 {
		return slidingDelta{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "txn_id is too long"}
	}
	if query.Has("pos") {
		delta.Pos = query.Get("pos")
	} else if header.Pos != nil {
		delta.Pos = *header.Pos
	}
	timeout, err := slidingTimeout(query, header.Timeout)
	if err != nil {
		return slidingDelta{}, err
	}
	delta.Timeout = timeout
	if query.Has("conn_id") {
		delta.ConnID = query.Get("conn_id")
	} else if header.ConnID != nil {
		delta.ConnID = *header.ConnID
	}
	if len(delta.ConnID) > 128 {
		return slidingDelta{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "conn_id is too long"}
	}
	presence := ""
	if query.Has("set_presence") {
		presence = query.Get("set_presence")
	} else if header.SetPresence != nil {
		presence = *header.SetPresence
	}
	switch presence {
	case "", "online", "offline", "unavailable":
		delta.Presence = presence
	default:
		return slidingDelta{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Unknown set_presence value"}
	}
	if raw, ok := probe["lists"]; ok {
		delta.ListsSet = true
		if string(raw) == "null" {
			delta.ListsClear = true
		} else {
			lists := map[string]json.RawMessage{}
			if err := json.Unmarshal(raw, &lists); err != nil {
				return slidingDelta{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "lists must be an object"}
			}
			delta.Lists = lists
		}
	}
	if raw, ok := probe["room_subscriptions"]; ok {
		delta.SubsSet = true
		if string(raw) == "null" {
			delta.SubsClear = true
		} else {
			subs := map[string]json.RawMessage{}
			if err := json.Unmarshal(raw, &subs); err != nil {
				return slidingDelta{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "room_subscriptions must be an object"}
			}
			delta.Subs = subs
		}
	}
	if raw, ok := probe["extensions"]; ok {
		delta.ExtSet = true
		if string(raw) == "null" {
			delta.ExtClear = true
		} else {
			delta.Ext = raw
		}
	}
	return delta, nil
}

func slidingTimeout(query url.Values, body *int) (int, *MatrixError) {
	if raw := query.Get("timeout"); query.Has("timeout") && raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			return 0, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "timeout must be a non-negative integer"}
		}
		if value > slidingSyncMaxTimeoutMS {
			value = slidingSyncMaxTimeoutMS
		}
		return value, nil
	}
	if body == nil {
		return 0, nil
	}
	if *body < 0 {
		return 0, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "timeout must be a non-negative integer"}
	}
	value := *body
	if value > slidingSyncMaxTimeoutMS {
		value = slidingSyncMaxTimeoutMS
	}
	return value, nil
}

func mergeSlidingDelta(prev slidingSticky, delta slidingDelta) (slidingView, *MatrixError) {
	lists, err := mergeLists(prev.Lists, delta)
	if err != nil {
		return slidingView{}, err
	}
	subs, err := mergeSubs(prev.Subs, delta)
	if err != nil {
		return slidingView{}, err
	}
	ext, err := mergeExt(prev.Ext, delta)
	if err != nil {
		return slidingView{}, err
	}
	if len(lists) > slidingSyncMaxLists || len(subs) > slidingSyncMaxSubs {
		return slidingView{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Too many lists or room subscriptions"}
	}
	return slidingView{
		Lists:    lists,
		Subs:     subs,
		Ext:      ext,
		TxnID:    delta.TxnID,
		Pos:      delta.Pos,
		Timeout:  delta.Timeout,
		ConnID:   delta.ConnID,
		Presence: delta.Presence,
	}, nil
}

func mergeLists(prev map[string]slidingListConfig, delta slidingDelta) (map[string]slidingListConfig, *MatrixError) {
	if !delta.ListsSet {
		return cloneListConfigs(prev), nil
	}
	if delta.ListsClear {
		return map[string]slidingListConfig{}, nil
	}
	out := cloneListConfigs(prev)
	if out == nil {
		out = map[string]slidingListConfig{}
	}
	for name, raw := range delta.Lists {
		if err := validateOpaqueName(name, "list name"); err != nil {
			return nil, err
		}
		if string(raw) == "null" {
			delete(out, name)
			continue
		}
		cfg, err := parseListConfig(raw, out[name], listExists(prev, name))
		if err != nil {
			return nil, err
		}
		out[name] = cfg
	}
	return out, nil
}

func listExists(prev map[string]slidingListConfig, name string) bool {
	_, ok := prev[name]
	return ok
}

func mergeSubs(prev map[string]slidingRoomSub, delta slidingDelta) (map[string]slidingRoomSub, *MatrixError) {
	if !delta.SubsSet {
		return cloneRoomSubs(prev), nil
	}
	if delta.SubsClear {
		return map[string]slidingRoomSub{}, nil
	}
	out := cloneRoomSubs(prev)
	if out == nil {
		out = map[string]slidingRoomSub{}
	}
	for roomID, raw := range delta.Subs {
		if !strings.HasPrefix(roomID, "!") {
			return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "room_subscriptions keys must be room IDs"}
		}
		if string(raw) == "null" {
			delete(out, roomID)
			continue
		}
		sub, err := parseRoomSub(raw, out[roomID], subExists(prev, roomID))
		if err != nil {
			return nil, err
		}
		out[roomID] = sub
	}
	return out, nil
}

func subExists(prev map[string]slidingRoomSub, roomID string) bool {
	_, ok := prev[roomID]
	return ok
}

func validateOpaqueName(name, what string) *MatrixError {
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "\r\n\x00") {
		return &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid " + what}
	}
	return nil
}

type listWire struct {
	Ranges        json.RawMessage `json:"ranges"`
	Range         json.RawMessage `json:"range"`
	TimelineLimit json.RawMessage `json:"timeline_limit"`
	RequiredState json.RawMessage `json:"required_state"`
	Filters       json.RawMessage `json:"filters"`
	Sort          json.RawMessage `json:"sort"`
}

func parseListConfig(raw json.RawMessage, prev slidingListConfig, hasPrev bool) (slidingListConfig, *MatrixError) {
	var wire listWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return slidingListConfig{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid list configuration"}
	}
	cfg := prev
	if !hasPrev {
		cfg = slidingListConfig{Ranges: [][2]int{{0, 19}}, TimelineLimit: 1, Sort: []string{"by_recency"}}
	}
	if len(wire.Ranges) > 0 && string(wire.Ranges) != "null" {
		ranges, err := parseRanges(wire.Ranges)
		if err != nil {
			return slidingListConfig{}, err
		}
		cfg.Ranges = ranges
	} else if len(wire.Range) > 0 && string(wire.Range) != "null" {
		var one [2]int
		if err := json.Unmarshal(wire.Range, &one); err != nil || one[0] < 0 || one[1] < one[0] {
			return slidingListConfig{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid list range"}
		}
		if one[1] > 1000000 {
			one[1] = 1000000
		}
		cfg.Ranges = [][2]int{one}
	}
	if len(wire.TimelineLimit) > 0 && string(wire.TimelineLimit) != "null" {
		var limit int
		if err := json.Unmarshal(wire.TimelineLimit, &limit); err != nil || limit < 0 {
			return slidingListConfig{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid timeline_limit"}
		}
		if limit > slidingSyncMaxTimeline {
			limit = slidingSyncMaxTimeline
		}
		cfg.TimelineLimit = limit
	}
	if len(wire.RequiredState) > 0 && string(wire.RequiredState) != "null" {
		sels, err := parseRequiredState(wire.RequiredState)
		if err != nil {
			return slidingListConfig{}, err
		}
		cfg.Required = sels
	}
	if len(wire.Filters) > 0 {
		if string(wire.Filters) == "null" {
			cfg.Filters = nil
		} else {
			filters, err := parseFilters(wire.Filters)
			if err != nil {
				return slidingListConfig{}, err
			}
			cfg.Filters = filters
		}
	}
	if len(wire.Sort) > 0 && string(wire.Sort) != "null" {
		sortKeys, err := parseSort(wire.Sort)
		if err != nil {
			return slidingListConfig{}, err
		}
		cfg.Sort = sortKeys
	}
	if len(cfg.Ranges) == 0 {
		cfg.Ranges = [][2]int{{0, 19}}
	}
	if len(cfg.Sort) == 0 {
		cfg.Sort = []string{"by_recency"}
	}
	return cfg, nil
}

func parseRoomSub(raw json.RawMessage, prev slidingRoomSub, hasPrev bool) (slidingRoomSub, *MatrixError) {
	cfg, err := parseListConfig(raw, slidingListConfig{TimelineLimit: prev.TimelineLimit, Required: prev.Required}, hasPrev)
	if err != nil {
		return slidingRoomSub{}, err
	}
	return slidingRoomSub{TimelineLimit: cfg.TimelineLimit, Required: cfg.Required}, nil
}

func parseRanges(raw json.RawMessage) ([][2]int, *MatrixError) {
	var pairs [][2]int
	if err := json.Unmarshal(raw, &pairs); err != nil {
		return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "ranges must be an array of [start, end] pairs"}
	}
	if len(pairs) > 10 {
		return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Too many list ranges"}
	}
	for i, pair := range pairs {
		if pair[0] < 0 || pair[1] < pair[0] {
			return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid list range"}
		}
		if pair[1] > 1000000 {
			pairs[i][1] = 1000000
		}
	}
	return pairs, nil
}

func parseSort(raw json.RawMessage) ([]string, *MatrixError) {
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		return many, nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil && one != "" {
		return []string{one}, nil
	}
	return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid sort"}
}

func parseRequiredState(raw json.RawMessage) ([]slidingStateSel, *MatrixError) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var pairs [][2]string
		if err := json.Unmarshal(raw, &pairs); err != nil {
			return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "required_state must be a list of [type, state_key] pairs"}
		}
		if len(pairs) > slidingSyncMaxSelectors {
			return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Too many required_state selectors"}
		}
		out := make([]slidingStateSel, 0, len(pairs))
		for _, pair := range pairs {
			eventType := pair[0]
			if eventType == "" {
				eventType = "*"
			}
			out = append(out, slidingStateSel{Type: eventType, Key: pair[1]})
		}
		return out, nil
	}
	var obj struct {
		Include []struct {
			Type     *string `json:"type"`
			StateKey *string `json:"state_key"`
		} `json:"include"`
		LazyMembers bool `json:"lazy_members"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid required_state"}
	}
	out := make([]slidingStateSel, 0, len(obj.Include)+1)
	for _, item := range obj.Include {
		eventType := "*"
		if item.Type != nil && *item.Type != "" {
			eventType = *item.Type
		}
		stateKey := "*"
		if item.StateKey != nil {
			stateKey = *item.StateKey
		}
		out = append(out, slidingStateSel{Type: eventType, Key: stateKey})
	}
	if obj.LazyMembers {
		out = append(out, slidingStateSel{Type: string(EventTypeRoomMember), Key: "$LAZY"})
	}
	if len(out) > slidingSyncMaxSelectors {
		return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Too many required_state selectors"}
	}
	return out, nil
}

func parseFilters(raw json.RawMessage) (*slidingFilters, *MatrixError) {
	var wire struct {
		IsDM         *bool             `json:"is_dm"`
		IsEncrypted  *bool             `json:"is_encrypted"`
		IsInvite     *bool             `json:"is_invite"`
		IsInvited    *bool             `json:"is_invited"`
		RoomTypes    []json.RawMessage `json:"room_types"`
		NotRoomTypes []json.RawMessage `json:"not_room_types"`
		Tags         []string          `json:"tags"`
		NotTags      []string          `json:"not_tags"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid list filters"}
	}
	invite := wire.IsInvite
	if invite == nil {
		invite = wire.IsInvited
	}
	roomTypes, err := parseTypeFilters(wire.RoomTypes)
	if err != nil {
		return nil, err
	}
	notTypes, err := parseTypeFilters(wire.NotRoomTypes)
	if err != nil {
		return nil, err
	}
	return &slidingFilters{
		Direct:    wire.IsDM,
		Encrypted: wire.IsEncrypted,
		Invite:    invite,
		RoomTypes: roomTypes,
		NotTypes:  notTypes,
		Tags:      wire.Tags,
		NotTags:   wire.NotTags,
	}, nil
}

func parseTypeFilters(raw []json.RawMessage) ([]slidingTypeMatch, *MatrixError) {
	out := make([]slidingTypeMatch, 0, len(raw))
	for _, item := range raw {
		if string(item) == "null" {
			out = append(out, slidingTypeMatch{Null: true})
			continue
		}
		var value string
		if err := json.Unmarshal(item, &value); err != nil {
			return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "room_types entries must be strings or null"}
		}
		out = append(out, slidingTypeMatch{Value: value})
	}
	return out, nil
}

func mergeExt(prev slidingExtConfig, delta slidingDelta) (slidingExtConfig, *MatrixError) {
	if !delta.ExtSet {
		return cloneExtConfig(prev), nil
	}
	if delta.ExtClear {
		return slidingExtConfig{}, nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(delta.Ext, &probe); err != nil {
		return slidingExtConfig{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "extensions must be an object"}
	}
	ext := cloneExtConfig(prev)
	if raw, ok := probe["to_device"]; ok {
		next, err := mergeToDevice(ext.ToDevice, raw)
		if err != nil {
			return slidingExtConfig{}, err
		}
		ext.ToDevice = next
	}
	if raw, ok := probe["e2ee"]; ok {
		if string(raw) == "null" {
			ext.E2EE = false
		} else {
			var wire struct {
				Enabled *bool `json:"enabled"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				return slidingExtConfig{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid e2ee extension"}
			}
			if wire.Enabled != nil {
				ext.E2EE = *wire.Enabled
			} else if !prev.E2EE {
				ext.E2EE = true
			}
		}
	}
	if raw, ok := probe["account_data"]; ok {
		next, err := mergeScoped(ext.AccountData, raw)
		if err != nil {
			return slidingExtConfig{}, err
		}
		ext.AccountData = next
	}
	if raw, ok := probe["receipts"]; ok {
		next, err := mergeScoped(ext.Receipts, raw)
		if err != nil {
			return slidingExtConfig{}, err
		}
		ext.Receipts = next
	}
	if raw, ok := probe["typing"]; ok {
		next, err := mergeScoped(ext.Typing, raw)
		if err != nil {
			return slidingExtConfig{}, err
		}
		ext.Typing = next
	}
	return ext, nil
}

func mergeToDevice(prev slidingToDeviceCfg, raw json.RawMessage) (slidingToDeviceCfg, *MatrixError) {
	if string(raw) == "null" {
		return slidingToDeviceCfg{}, nil
	}
	var wire struct {
		Enabled *bool   `json:"enabled"`
		Limit   *int    `json:"limit"`
		Since   *string `json:"since"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return slidingToDeviceCfg{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid to_device extension"}
	}
	cfg := prev
	if wire.Enabled != nil {
		cfg.Enabled = *wire.Enabled
	} else if !prev.Enabled {
		cfg.Enabled = true
	}
	if wire.Limit != nil {
		if *wire.Limit < 0 {
			return slidingToDeviceCfg{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid to_device limit"}
		}
		cfg.Limit = *wire.Limit
	}
	if cfg.Limit == 0 && cfg.Enabled {
		cfg.Limit = 100
	}
	if cfg.Limit > 100 {
		cfg.Limit = 100
	}
	if wire.Since != nil {
		cfg.Since = *wire.Since
	}
	return cfg, nil
}

func mergeScoped(prev slidingScopedCfg, raw json.RawMessage) (slidingScopedCfg, *MatrixError) {
	if string(raw) == "null" {
		return slidingScopedCfg{}, nil
	}
	var wire struct {
		Enabled *bool           `json:"enabled"`
		Lists   json.RawMessage `json:"lists"`
		Rooms   json.RawMessage `json:"rooms"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return slidingScopedCfg{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Invalid extension"}
	}
	cfg := prev
	if wire.Enabled != nil {
		cfg.Enabled = *wire.Enabled
	} else if !prev.Enabled {
		cfg.Enabled = true
	}
	if len(wire.Lists) > 0 && string(wire.Lists) != "null" {
		var lists []string
		if err := json.Unmarshal(wire.Lists, &lists); err != nil {
			return slidingScopedCfg{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Extension lists must be an array"}
		}
		cfg.Lists = lists
		cfg.AllLists = false
	} else if !prev.Enabled && len(wire.Lists) == 0 {
		cfg.AllLists = true
	}
	if len(wire.Rooms) > 0 && string(wire.Rooms) != "null" {
		var rooms []string
		if err := json.Unmarshal(wire.Rooms, &rooms); err != nil {
			return slidingScopedCfg{}, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "Extension rooms must be an array"}
		}
		cfg.Rooms = rooms
	}
	return cfg, nil
}
