package homeserver

import (
	"context"
	"errors"
	"fmt"
	"github.com/kasuganosora/community/db/dialect"
	gmsl "github.com/matrix-org/gomatrixserverlib"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/log"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RoomService 房间服务.
type RoomService struct {
	HS *HomeServer
}

// NewRoomService 创建房间服务.
func NewRoomService(hs *HomeServer) *RoomService {
	return &RoomService{HS: hs}
}

// ===== 房间创建 =====

// CreateRoomRequest 创建房间请求.
type CreateRoomRequest struct {
	// Internal deterministic ID for the trusted local ActivityPub DM bridge; never decoded from client JSON.
	bridgeRoomID string

	Visibility                string                 `json:"visibility"` // public, private
	RoomAliasName             *string                `json:"room_alias_name"`
	Name                      *string                `json:"name"`
	Topic                     *string                `json:"topic"`
	Invite                    []string               `json:"invite"`
	Invite3PID                []Invite3PID           `json:"invite_3pid"`
	RoomVersion               string                 `json:"room_version"`
	CreationContent           map[string]any         `json:"creation_content"`
	InitialState              []CreateRoomStateEvent `json:"initial_state"`
	Preset                    string                 `json:"preset"` // private_chat, trusted_private_chat, public_chat
	IsDirect                  bool                   `json:"is_direct"`
	PowerLevelContentOverride *PowerLevelContent     `json:"power_level_content_override"`
}

// Invite3PID 第三方邀请.
type Invite3PID struct {
	Medium        string `json:"medium"`
	Address       string `json:"address"`
	IDServer      string `json:"id_server"`
	IDAccessToken string `json:"id_access_token"`
}

// CreateRoomStateEvent 初始状态事件.
type CreateRoomStateEvent struct {
	Type     string         `json:"type"`
	StateKey string         `json:"state_key"`
	Content  map[string]any `json:"content"`
}

// PowerLevelContent 权限级别.
type PowerLevelContent struct {
	// Local derived metadata; never serialized into m.room.power_levels.
	privilegedCreators map[string]struct{}
	Users              map[string]int64 `json:"users"`
	UsersDefault       int64            `json:"users_default"`
	Events             map[string]int64 `json:"events"`
	EventsDefault      int64            `json:"events_default"`
	StateDefault       int64            `json:"state_default"`
	Ban                int64            `json:"ban"`
	Kick               int64            `json:"kick"`
	Redact             int64            `json:"redact"`
	Invite             int64            `json:"invite"`
}

// CreateRoomResponse 创建房间响应.
type CreateRoomResponse struct {
	RoomID string `json:"room_id"`
}

// CreateRoom 创建房间.
func (r *RoomService) CreateRoom(creatorID string, req *CreateRoomRequest) (*CreateRoomResponse, *MatrixError) { //nolint:gocyclo // Matrix room creation protocol requires sequential event creation
	if response, matrixErr, handled := r.HS.createNativeAPConversation(creatorID, req); handled {
		return response, matrixErr
	}
	// 生成房间 ID
	roomID := "!" + uuid.New().String() + ":" + r.HS.Config.ServerName
	if req.bridgeRoomID != "" {
		roomID = req.bridgeRoomID
	}

	// 默认房间版本
	roomVersion := req.RoomVersion
	if roomVersion == "" {
		roomVersion = "10"
	}

	// 验证房间版本（Matrix stable room versions 1-12）
	validVersions := map[string]bool{
		"1": true, "2": true, "3": true, "4": true, "5": true,
		"6": true, "7": true, "8": true, "9": true, "10": true, "11": true, "12": true,
	}
	if !validVersions[roomVersion] {
		return nil, &MatrixError{
			ErrCode: "M_UNSUPPORTED_ROOM_VERSION",
			Error:   fmt.Sprintf("Room version %q is not supported", roomVersion),
		}
	}

	creatorProfile := memberProfile{}
	inviteProfiles := map[string]memberProfile{}
	if r.HS != nil {
		creatorProfile = r.HS.memberProfileContent(context.Background(), creatorID)
		for _, inviteeID := range req.Invite {
			inviteProfiles[inviteeID] = r.HS.memberProfileContent(context.Background(), inviteeID)
		}
	}

	// 开始事务
	tx := db.GetDB().Set("matrix:signer", r.HS).Begin()

	// 创建房间记录
	visibility := req.Visibility
	if visibility == "" {
		visibility = "private"
	}

	room := &MatrixRoom{
		RoomID:      roomID,
		RoomVersion: roomVersion,
		Creator:     creatorID,
		IsDirect:    req.IsDirect,
		Visibility:  visibility,
	}

	if req.Name != nil {
		room.Name = sanitizeMatrixRoomSummaryPtr(req.Name, MaxMatrixRoomNameRunes)
	}

	if req.Topic != nil {
		room.Topic = sanitizeMatrixRoomSummaryPtr(req.Topic, MaxMatrixRoomTopicRunes)
	}

	err := tx.Create(room).Error
	if err != nil {
		tx.Rollback()

		return nil, ErrInternal
	}

	// 处理预设
	preset := req.Preset
	if preset == "" {
		if req.Visibility == "public" {
			preset = "public_chat"
		} else {
			preset = "private_chat"
		}
	}

	// Set JoinRule on room record based on preset (denormalized for queries)
	if preset == "public_chat" {
		tx.Model(&MatrixRoom{}).Where("room_id = ?", roomID).Update("join_rule", "public")
	}

	// 构建 auth events
	var authEvents []string
	// Use a base timestamp and increment for each event to ensure deterministic ordering
	baseTS := time.Now().UnixMilli()
	tsCounter := int64(0)

	// 1. 创建 m.room.create 事件
	createEvent := &MatrixEvent{
		EventID:   "$" + uuid.New().String(),
		RoomID:    roomID,
		EventType: EventTypeRoomCreate,
		Sender:    creatorID,
		StateKey:  new(""),
		Content: map[string]any{
			"creator":      creatorID,
			"room_version": roomVersion,
		},
		Depth:          1,
		AuthEvents:     []string{},
		OriginServerTS: baseTS + tsCounter,
		SenderDomain:   r.HS.Config.ServerName,
	}
	tsCounter++

	// 添加 creation_content（Matrix spec: room_version in creation_content is ignored）
	if req.CreationContent != nil {
		for k, v := range req.CreationContent {
			if k != "room_version" {
				// 特殊处理 predecessor 字段，确保格式正确
				if k == "predecessor" {
					if predecessor, ok := v.(map[string]any); ok {
						// 验证 predecessor 包含必需的字段
						if roomID, hasRoomID := predecessor["room_id"].(string); hasRoomID && roomID != "" {
							createEvent.Content[k] = predecessor
						}
					}
				} else {
					createEvent.Content[k] = v
				}
			}
		}
	}

	versionImpl, _ := gmsl.GetRoomVersion(gmsl.RoomVersion(roomVersion))
	if !versionImpl.CreatorInCreateEvent() {
		delete(createEvent.Content, "creator")
	}
	if versionImpl.DomainlessRoomIDs() {
		if req.bridgeRoomID != "" {
			tx.Rollback()
			return nil, &MatrixError{ErrCode: "M_INVALID_PARAM", Error: "A version 12 room cannot use a predetermined room ID"}
		}
		if err = r.initializeDomainlessRoom(tx, room, createEvent); err != nil {
			tx.Rollback()
			return nil, &MatrixError{ErrCode: "M_BAD_JSON", Error: "Invalid version 12 room creation content"}
		}
		roomID = room.RoomID
	}

	err = tx.Create(createEvent).Error
	if err != nil {
		tx.Rollback()

		return nil, ErrInternal
	}

	authEvents = append(authEvents, createEvent.EventID)

	// 更新状态表
	r.updateRoomState(tx, roomID, createEvent)

	// Join the creator before sending power levels or other state: those
	// events require an already joined sender under Matrix event auth.
	tsCounter++

	creatorMembership := map[string]any{"membership": "join"} //nolint:goconst
	applyMemberProfile(creatorMembership, creatorProfile)
	memberEvent := &MatrixEvent{
		EventID:        "$" + uuid.New().String(),
		RoomID:         roomID,
		EventType:      EventTypeRoomMember,
		Sender:         creatorID,
		StateKey:       new(creatorID),
		Content:        creatorMembership,
		Depth:          r.getNextDepth(tx, roomID),
		AuthEvents:     append([]string{}, authEvents...),
		OriginServerTS: baseTS + tsCounter,
		SenderDomain:   r.HS.Config.ServerName,
	}
	err = tx.Create(memberEvent).Error
	if err != nil {
		tx.Rollback()

		return nil, ErrInternal
	}

	authEvents = append(authEvents, memberEvent.EventID)
	r.updateRoomState(tx, roomID, memberEvent)
	r.updateRoomMember(tx, roomID, creatorID, MembershipJoin, memberEvent.EventID, memberEvent.Content)

	// 2. 创建 m.room.power_levels 事件
	plContent := r.getDefaultPowerLevels()
	if req.PowerLevelContentOverride != nil {
		plContent = req.PowerLevelContentOverride
	}

	if plContent.Users == nil {
		plContent.Users = make(map[string]int64)
	}

	// Matrix power-level maps must be JSON objects, never null. A partial
	// override commonly supplies only users; federated homeservers validate
	// events as an integer-valued map even when there are no overrides.
	if plContent.Events == nil {
		plContent.Events = make(map[string]int64)
	}

	if !versionImpl.PrivilegedCreators() {
		plContent.Users[creatorID] = 100 // Older versions express creator privileges through power levels.
	}

	plEvent := &MatrixEvent{
		EventID:   "$" + uuid.New().String(),
		RoomID:    roomID,
		EventType: EventTypeRoomPowerLevels,
		Sender:    creatorID,
		StateKey:  new(""),
		Content: map[string]any{
			"users":          plContent.Users,        //nolint:goconst
			"users_default":  plContent.UsersDefault, //nolint:goconst
			"events":         plContent.Events,
			"events_default": plContent.EventsDefault, //nolint:goconst
			"state_default":  plContent.StateDefault,  //nolint:goconst
			"ban":            plContent.Ban,           //nolint:goconst
			"kick":           plContent.Kick,          //nolint:goconst
			"redact":         plContent.Redact,        //nolint:goconst
			"invite":         plContent.Invite,        //nolint:goconst
		},
		Depth:          r.getNextDepth(tx, roomID),
		AuthEvents:     append([]string{}, authEvents...),
		OriginServerTS: baseTS + tsCounter,
		SenderDomain:   r.HS.Config.ServerName,
	}
	tsCounter++

	err = tx.Create(plEvent).Error
	if err != nil {
		tx.Rollback()

		return nil, ErrInternal
	}

	authEvents = append(authEvents, plEvent.EventID)
	r.updateRoomState(tx, roomID, plEvent)

	// 3. 根据 preset 设置其他默认事件
	// Pass tsCounter to ensure deterministic timestamp ordering
	eventTS := baseTS + tsCounter

	switch preset {
	case "private_chat":
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomJoinRules, map[string]any{
			"join_rule": "invite", //nolint:goconst
		}, &authEvents, &eventTS)
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomHistoryVisibility, map[string]any{
			"history_visibility": "shared",
		}, nil, &eventTS)
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomGuestAccess, map[string]any{
			"guest_access": "forbidden",
		}, nil, &eventTS)
	case "trusted_private_chat":
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomJoinRules, map[string]any{
			"join_rule": "invite",
		}, &authEvents, &eventTS)
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomHistoryVisibility, map[string]any{
			"history_visibility": "shared",
		}, nil, &eventTS)
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomGuestAccess, map[string]any{
			"guest_access": "forbidden",
		}, nil, &eventTS)
	case "public_chat":
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomJoinRules, map[string]any{
			"join_rule": "public",
		}, &authEvents, &eventTS)
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomHistoryVisibility, map[string]any{
			"history_visibility": "shared",
		}, nil, &eventTS)
		r.createDefaultEventTS(tx, roomID, creatorID, EventTypeRoomGuestAccess, map[string]any{
			"guest_access": "can_join",
		}, nil, &eventTS)
	}

	tsCounter = eventTS - baseTS

	// 4. 处理 initial_state
	for _, state := range req.InitialState {
		tsCounter++

		event := &MatrixEvent{
			EventID:        "$" + uuid.New().String(),
			RoomID:         roomID,
			EventType:      EventType(state.Type),
			Sender:         creatorID,
			StateKey:       &state.StateKey,
			Content:        state.Content,
			Depth:          r.getNextDepth(tx, roomID),
			OriginServerTS: baseTS + tsCounter,
			SenderDomain:   r.HS.Config.ServerName,
		}
		err := tx.Create(event).Error
		if err != nil {
			continue // 忽略错误
		}

		r.updateRoomState(tx, roomID, event)
	}

	// 6. 设置房间名称和主题
	if req.Name != nil {
		tsCounter++

		nameEvent := &MatrixEvent{
			EventID:   "$" + uuid.New().String(),
			RoomID:    roomID,
			EventType: EventTypeRoomName,
			Sender:    creatorID,
			StateKey:  new(""),
			Content: map[string]any{
				"name": *req.Name, //nolint:goconst
			},
			Depth:          r.getNextDepth(tx, roomID),
			AuthEvents:     append([]string{}, authEvents...),
			OriginServerTS: baseTS + tsCounter,
			SenderDomain:   r.HS.Config.ServerName,
		}
		err := tx.Create(nameEvent).Error
		if err != nil {
			tx.Rollback()

			return nil, ErrInternal
		}

		if err := r.updateRoomState(tx, roomID, nameEvent); err != nil {
			tx.Rollback()

			return nil, ErrInternal
		}
	}

	if req.Topic != nil {
		tsCounter++

		topicEvent := &MatrixEvent{
			EventID:   "$" + uuid.New().String(),
			RoomID:    roomID,
			EventType: EventTypeRoomTopic,
			Sender:    creatorID,
			StateKey:  new(""),
			Content: map[string]any{
				"topic": *req.Topic,
				"m.topic": map[string]any{
					"m.text": []any{ //nolint:goconst
						map[string]any{"body": *req.Topic}, //nolint:goconst
					},
				},
			},
			Depth:          r.getNextDepth(tx, roomID),
			AuthEvents:     append([]string{}, authEvents...),
			OriginServerTS: baseTS + tsCounter,
			SenderDomain:   r.HS.Config.ServerName,
		}
		err := tx.Create(topicEvent).Error
		if err != nil {
			tx.Rollback()

			return nil, ErrInternal
		}

		if err := r.updateRoomState(tx, roomID, topicEvent); err != nil {
			tx.Rollback()

			return nil, ErrInternal
		}
	}

	// 7. Set canonical alias state event if alias requested
	var pendingAlias string
	if req.RoomAliasName != nil && *req.RoomAliasName != "" {
		pendingAlias = "#" + *req.RoomAliasName + ":" + r.HS.Config.ServerName
		if !validGroupAlias(pendingAlias) || extractServerName(pendingAlias) != r.HS.Config.ServerName {
			tx.Rollback()
			return nil, ErrInvalidParam
		}
		if err := claimRoomAlias(tx, pendingAlias, roomID, creatorID); err != nil {
			tx.Rollback()
			if errors.Is(err, errRoomAliasTaken) {
				return nil, &MatrixError{ErrCode: "M_ROOM_IN_USE", Error: "Room alias is already in use"}
			}
			return nil, ErrInternal
		}
		tsCounter++

		canonicalAliasEvent := &MatrixEvent{
			EventID:   "$" + uuid.New().String(),
			RoomID:    roomID,
			EventType: EventTypeRoomCanonicalAlias,
			Sender:    creatorID,
			StateKey:  new(""),
			Content: map[string]any{
				"alias": pendingAlias,
			},
			Depth:          r.getNextDepth(tx, roomID),
			AuthEvents:     append([]string{}, authEvents...),
			OriginServerTS: baseTS + tsCounter,
			SenderDomain:   r.HS.Config.ServerName,
		}
		err := tx.Create(canonicalAliasEvent).Error
		if err != nil {
			tx.Rollback()

			return nil, ErrInternal
		}

		if err := r.updateRoomState(tx, roomID, canonicalAliasEvent); err != nil {
			tx.Rollback()
			return nil, ErrInternal
		}
	}

	// 8. 处理邀请
	for _, inviteeID := range req.Invite {
		err := r.inviteUser(tx, roomID, creatorID, inviteeID, inviteProfiles[inviteeID])
		if err != nil {
			continue // 忽略邀请错误
		}
	}

	err = tx.Commit().Error
	if err != nil {
		return nil, ErrInternal
	}
	r.HS.syncRoomAvatar(roomID)

	return &CreateRoomResponse{RoomID: roomID}, nil
}

func (r *RoomService) createDefaultEventTS(tx *gorm.DB, roomID, sender string, eventType EventType, content map[string]any, authEvents *[]string, tsCounter *int64) {
	// 收集当前 auth events
	var currentAuth []string
	if authEvents != nil {
		currentAuth = append([]string{}, *authEvents...)
	}

	ts := time.Now().UnixMilli()
	if tsCounter != nil {
		ts = *tsCounter
		*tsCounter++
	}

	event := &MatrixEvent{
		EventID:        "$" + uuid.New().String(),
		RoomID:         roomID,
		EventType:      eventType,
		Sender:         sender,
		StateKey:       new(""),
		Content:        content,
		Depth:          r.getNextDepth(tx, roomID),
		AuthEvents:     currentAuth,
		OriginServerTS: ts,
		SenderDomain:   r.HS.Config.ServerName,
	}
	err := tx.Create(event).Error
	if err == nil {
		r.updateRoomState(tx, roomID, event)

		if authEvents != nil {
			*authEvents = append(*authEvents, event.EventID)
		}
	}
}

// ===== 房间加入 =====

// JoinRoomRequest 加入房间请求.
type JoinRoomRequest struct {
	Reason            string         `json:"reason"`
	AdditionalContent map[string]any `json:"-"` // extra fields from request body
	Servers           []string       `json:"-"` // via and legacy server_name query parameters for federation
}

// JoinRoom 加入房间.
func (r *RoomService) JoinRoom(userID, roomIDOrAlias string, req *JoinRoomRequest) (string, *MatrixError) {
	return r.JoinRoomContext(context.Background(), userID, roomIDOrAlias, req)
}

// JoinRoomContext is JoinRoom bound to ctx. A remote join (alias lookup,
// make_join/send_join, validation) stops when ctx is done and is additionally
// limited by MATRIX_JOIN_TOTAL_TIMEOUT.
func (r *RoomService) JoinRoomContext(ctx context.Context, userID, roomIDOrAlias string, req *JoinRoomRequest) (string, *MatrixError) {
	settings := joinSettingsSource()
	ctx, cancelJoin := context.WithTimeout(ctx, settings.Total)
	defer cancelJoin()
	if ctx.Err() != nil {
		return "", joinContextError(ctx, 0, settings.Total)
	}
	if req == nil {
		req = &JoinRoomRequest{}
	}
	clone := *req
	clone.Servers = append([]string(nil), req.Servers...)
	req = &clone
	roomID := roomIDOrAlias
	var directoryServers []string
	if strings.HasPrefix(roomIDOrAlias, "#") {
		resolved, matrixErr := NewAliasService(r.HS).ResolveAliasContext(ctx, roomIDOrAlias)
		aliasExpired := ctx.Err() != nil
		if matrixErr != nil {
			if aliasExpired {
				return "", joinContextError(ctx, 0, settings.Total)
			}
			return "", matrixErr
		}
		roomID = resolved.RoomID
		directoryServers = resolved.Servers
	}
	inviter := ""
	var invitation MatrixRoomMember
	if db.GetDB().WithContext(ctx).Where("room_id = ? AND user_id = ? AND membership = ?", roomID, userID, MembershipInvite).First(&invitation).Error == nil {
		var event MatrixEvent
		if db.GetDB().WithContext(ctx).Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomMember, userID).Order("origin_server_ts DESC").First(&event).Error == nil {
			inviter = extractServerName(event.Sender)
		}
	}
	// Candidate order: room ID domain, via/server_name hints, directory servers, inviter.
	req.Servers = orderJoinServers(r.HS.Config.ServerName, roomID, req.Servers, directoryServers, inviter)

	// 检查房间是否存在
	var room MatrixRoom

	err := db.GetDB().WithContext(ctx).Where("room_id = ?", roomID).First(&room).Error
	if ctx.Err() != nil {
		return "", joinContextError(ctx, 0, settings.Total)
	}
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return "", ErrInternal
		}
		// Room not found locally; attempt federation join if server hints provided
		if len(req.Servers) > 0 {
			return r.federationJoinContext(ctx, userID, roomID, req.Servers)
		}

		return "", ErrNotFound
	}

	// A known room whose state sync was interrupted gets its writer back.
	r.resumePartialJoinIfNeeded(roomID)
	var member MatrixRoomMember
	memberErr := db.GetDB().WithContext(ctx).Where("room_id = ? AND user_id = ?", roomID, userID).First(&member).Error
	if memberErr != nil && !errors.Is(memberErr, gorm.ErrRecordNotFound) {
		return "", ErrInternal
	}
	if memberErr == nil {
		if member.Membership == MembershipBan {
			return "", ErrForbidden
		}
		if member.Membership == MembershipJoin {
			return roomID, nil
		}
	}
	// An invitation/knock preview is not a joined room. Obtain authoritative
	// state through federation, even when a metadata room row already exists.
	var create MatrixEvent
	createErr := db.GetDB().WithContext(ctx).Where("room_id = ? AND event_type = ?", roomID, EventTypeRoomCreate).First(&create).Error
	previewServer := knockPreviewServer(&room)
	remoteCreator := room.Creator != "" && extractServerName(room.Creator) != r.HS.Config.ServerName
	needsRemote := previewServer != "" || remoteCreator || errors.Is(createErr, gorm.ErrRecordNotFound) && len(req.Servers) > 0
	if needsRemote {
		hints := append(req.Servers, previewServer, extractServerName(room.Creator))
		hints = append(hints, r.remoteLeaveCandidates(roomID, &member, &room)...)
		candidates := orderJoinServers(r.HS.Config.ServerName, roomID, hints, directoryServers, inviter)
		if len(candidates) == 0 {
			return "", ErrNotFound
		}
		return r.federationJoinContext(ctx, userID, roomID, candidates)
	}
	if createErr != nil && !errors.Is(createErr, gorm.ErrRecordNotFound) {
		return "", ErrInternal
	}
	joinContent := map[string]any{"membership": "join"}
	if r.HS != nil {
		applyMemberProfile(joinContent, r.HS.memberProfileContent(ctx, userID))
	}
	event := &MatrixEvent{RoomID: roomID, EventType: EventTypeRoomMember, Sender: userID, StateKey: &userID, Content: joinContent, SenderDomain: r.HS.Config.ServerName}
	for k, v := range req.AdditionalContent {
		if k != "membership" && k != "join_authorised_via_users_server" {
			event.Content[k] = v
		}
	}
	var joinDenied *MatrixError
	// Membership and join rules are rechecked under the room lock. A previous
	// leave row never grants permission to rejoin an invitation-only room.
	err = db.GetDB().WithContext(ctx).Set("matrix:signer", r.HS).Transaction(func(tx *gorm.DB) error {
		if e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("room_id = ?", roomID).First(&room).Error; e != nil {
			return e
		}
		member = MatrixRoomMember{}
		e := tx.Where("room_id = ? AND user_id = ?", roomID, userID).First(&member).Error
		if e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		if member.Membership == MembershipBan {
			joinDenied = ErrForbidden
			return errors.New("join forbidden")
		}
		if member.Membership == MembershipJoin {
			return nil
		}
		rule := room.JoinRule
		var joinState MatrixRoomState
		e = tx.Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomJoinRules, "").First(&joinState).Error
		if e == nil {
			if v, ok := joinState.Content["join_rule"].(string); ok {
				rule = v
			}
		} else if !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		if member.Membership != MembershipInvite && rule != "public" {
			if rule == "restricted" || rule == "knock_restricted" {
				joinDenied = &MatrixError{ErrCode: "M_UNABLE_TO_AUTHORISE_JOIN", Error: "An invitation or eligible room server is required"}
				return errors.New("join restricted")
			}
			joinDenied = ErrForbidden
			return errors.New("join forbidden")
		}
		if e = tx.Create(event).Error; e != nil {
			return e
		}
		if e = tx.Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomMember, userID).Delete(&MatrixRoomState{}).Error; e != nil {
			return e
		}
		if e = tx.Create(&MatrixRoomState{RoomID: roomID, EventType: EventTypeRoomMember, StateKey: userID, EventID: event.EventID, Content: event.Content}).Error; e != nil {
			return e
		}
		if member.ID == 0 {
			created := &MatrixRoomMember{RoomID: roomID, UserID: userID, Membership: MembershipJoin, EventID: event.EventID}
			assignMemberProfile(created, event.Content)
			e = tx.Create(created).Error
		} else {
			updates := map[string]any{"membership": MembershipJoin, "event_id": event.EventID, "forgotten": false}
			for key, value := range memberProfileColumnUpdates(event.Content) {
				updates[key] = value
			}
			e = tx.Model(&member).Updates(updates).Error
		}
		if e != nil {
			return e
		}
		if !isBridgeDepartureRoom(roomID) && room.ConversationID == nil {
			return r.HS.queueNativeFederation(tx, event)
		}
		return nil
	})
	if err != nil {
		if joinDenied != nil {
			return "", joinDenied
		}
		return "", ErrInternal
	}
	if event.EventID != "" {
		_ = syncMemberProfileColumns(db.GetDB().WithContext(ctx), roomID, userID, event.Content)
		r.HS.syncRoomAvatar(roomID)
	}
	go r.HS.NotifyRoomEvent(roomID)
	if event.EventID != "" && r.HS.Event != nil && (isBridgeDepartureRoom(roomID) || room.ConversationID != nil) {
		go r.HS.Event.federateEvent(event)
	}
	return roomID, nil
}

// ===== 联邦加入 =====

func (r *RoomService) processRemoteStateEvent(stateMap map[string]any) {
	roomID, _ := stateMap["room_id"].(string)
	version, err := federationRoomVersion(roomID)
	if err != nil {
		return
	}
	p, err := decodeWirePDU(version, stateMap)
	if err != nil {
		return
	}
	if validateIncomingPDU(context.Background(), r.HS, p, true) != nil {
		return
	}
	if err := db.GetDB().Transaction(func(tx *gorm.DB) error { return persistVerifiedPDU(tx, r.HS, p, true) }); err == nil && p.Type() == string(EventTypeRoomMember) {
		r.HS.syncRoomAvatar(p.RoomID().String())
	}
}

// backfillFromRemote fetches message history from a remote server after joining.
func (r *RoomService) backfillFromRemote(fedClient *FederationClient, serverName, roomID string) {
	r.backfillFromRemoteWithLimit(fedClient, serverName, roomID, 0)
}

// backfillFromRemoteWithLimit 从远程服务器 backfill 事件，支持指定最大事件数
// maxEvents: 最大要获取的事件数，0 表示使用默认值（1000）.
func (r *RoomService) backfillFromRemoteWithLimit(fedClient *FederationClient, serverName, roomID string, maxEvents int) {
	r.backfillFromEvent(fedClient, serverName, roomID, maxEvents, "")
}

// backfillFromEvent backfills up to maxEvents PDUs that precede startEventID.
// An empty startEventID starts from the latest local event (the join event).
func (r *RoomService) backfillFromEvent(fedClient *FederationClient, serverName, roomID string, maxEvents int, startEventID string) {
	if maxEvents <= 0 {
		// A joined room can already have a few hundred messages. Stopping at 100
		// leaves /messages unable to see the rest until something pages further.
		maxEvents = 1000
	}

	if startEventID == "" {
		// Use the LATEST local event as the backfill starting point.
		// After a federation join, the latest event is the join event itself.
		// Backfill returns events at or before this point, giving us the room history.
		var latestEvent MatrixEvent
		err := db.GetDB().Where("room_id = ?", roomID).
			Order("origin_server_ts DESC").First(&latestEvent).Error
		if err != nil {
			return
		}

		startEventID = latestEvent.EventID
	}

	// 迭代 backfill，直到获取足够的事件或没有更多事件
	fetchedCount := 0
	const batchSize = 100
	startEventIDs := []string{startEventID}
	maxIterations := 10 // 防止无限循环

	for i := 0; i < maxIterations && fetchedCount < maxEvents; i++ {
		limit := batchSize
		remaining := maxEvents - fetchedCount
		if remaining < limit {
			limit = remaining
		}

		pdus, err := fedClient.FetchBackfill(serverName, roomID, startEventIDs, limit)
		if err != nil {
			log.Warn("backfillFromRemote: failed to fetch backfill from %s: %v", serverName, err)

			return
		}

		if len(pdus) == 0 {
			// 没有更多事件
			break
		}

		// 整批里最早的事件（含已存储的）作为下一页起点。
		// 只看新事件的话，本地已有最新一批时会直接停住，更早的历史取不回来。
		var (
			oldestTS int64 = -1
			oldestID string
		)

		progressAnchor := ""
		if len(startEventIDs) > 0 {
			progressAnchor = startEventIDs[0]
		}

		valid := make([]gmsl.PDU, 0, len(pdus))
		for _, wire := range pdus {
			version, err := federationRoomVersion(roomID)
			if err != nil {
				return
			}
			p, err := decodeWirePDU(version, wire)
			if err != nil || p.RoomID().String() != roomID {
				continue
			}
			if err = validateIncomingPDU(context.Background(), r.HS, p, false); err != nil {
				continue
			}
			ts := int64(p.OriginServerTS())
			if oldestTS == -1 || ts < oldestTS {
				oldestTS = ts
				oldestID = p.EventID()
			}
			valid = append(valid, p)
		}
		// One existence query per chunk instead of one per event; each new event
		// is still persisted in its own transaction and a failing one is skipped.
		conn := db.GetDB()
		stored, err := persistVerifiedPDUsBulk(conn, r.HS, valid, false, true, func(f func(*gorm.DB) error) error { return conn.Transaction(f) })
		if err != nil {
			return
		}
		fetchedCount += stored

		// 没有更早的事件，或远端又把同一个起点返回来了。
		if oldestID == "" || oldestID == progressAnchor {
			break
		}

		startEventIDs = []string{oldestID}
	}

	log.Info("Backfilled %d events for room %s from %s", fetchedCount, roomID, serverName)
}

// ===== 房间离开 =====

// LeaveRoomRequest 离开房间请求.
type LeaveRoomRequest struct {
	Reason string `json:"reason"`
}

// LeaveRoom 离开房间.
func (r *RoomService) LeaveRoom(userID, roomID string, req *LeaveRoomRequest) *MatrixError {
	return r.LeaveRoomContext(context.Background(), userID, roomID, req)
}

// ===== 邀请 =====

// InviteUserRequest 邀请用户请求.
type InviteUserRequest struct {
	Reason   string         `json:"reason"`
	UserID   string         `json:"user_id"`
	IsDirect *bool          `json:"is_direct"`
	Content  map[string]any `json:"-"`
}

// InviteUser 邀请用户.
func (r *RoomService) InviteUser(roomID, inviterID string, req *InviteUserRequest) *MatrixError {
	// Cannot invite yourself
	if inviterID == req.UserID {
		return ErrForbidden
	}

	// 检查邀请者权限
	if !r.canUserInvite(roomID, inviterID) {
		return ErrForbidden
	}

	// 检查被邀请者是否已在房间中
	var member MatrixRoomMember

	err := db.GetDB().Where("room_id = ? AND user_id = ?", roomID, req.UserID).First(&member).Error
	if err == nil {
		if member.Membership == MembershipJoin {
			return ErrForbidden // Cannot invite user already in room
		}

		if member.Membership == MembershipBan {
			return ErrForbidden
		}
	}

	// 创建邀请
	profile := memberProfile{}
	if r.HS != nil {
		profile = r.HS.memberProfileContent(context.Background(), req.UserID)
	}
	if err := db.GetDB().Set("matrix:signer", r.HS).Transaction(func(tx *gorm.DB) error {
		return r.inviteUser(tx, roomID, inviterID, req.UserID, profile)
	}); err != nil {
		return ErrInternal
	}
	r.HS.syncRoomAvatar(roomID)

	if r.HS.Event != nil && isBridgeDepartureRoom(roomID) {
		var state MatrixRoomState
		if db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomMember, req.UserID).First(&state).Error == nil {
			var event MatrixEvent
			if db.GetDB().Where("event_id = ?", state.EventID).First(&event).Error == nil {
				go r.HS.Event.federateEvent(&event)
			}
		}
	}
	return nil
}

// inviteUser 内部邀请函数.
func (r *RoomService) inviteUser(tx *gorm.DB, roomID, inviterID, inviteeID string, profile memberProfile) error {
	content := map[string]any{"membership": "invite"}
	applyMemberProfile(content, profile)
	event := &MatrixEvent{
		EventID:        "$" + uuid.New().String(),
		RoomID:         roomID,
		EventType:      EventTypeRoomMember,
		Sender:         inviterID,
		StateKey:       new(inviteeID),
		Content:        content,
		Depth:          r.getNextDepth(tx, roomID),
		OriginServerTS: time.Now().UnixMilli(),
		SenderDomain:   r.HS.Config.ServerName,
	}

	if err := preparePersistedLocalPDU(tx, event); err != nil {
		return err
	}
	if extractServerName(inviteeID) != r.HS.Config.ServerName {
		if err := r.signRemoteInvite(tx, event); err != nil {
			return err
		}
	}
	err := tx.Create(event).Error
	if err != nil {
		return err
	}

	r.updateRoomState(tx, roomID, event)

	r.updateRoomMember(tx, roomID, inviteeID, MembershipInvite, event.EventID, event.Content)
	go r.HS.NotifyRoomEvent(roomID)
	if !isBridgeDepartureRoom(roomID) {
		return r.HS.queueNativeFederation(tx, event)
	}
	return nil
}

// ===== 踢人/封禁 =====

// KickUserRequest 踢人请求.
type KickUserRequest struct {
	Reason string `json:"reason"`
	UserID string `json:"user_id"`
}

// KickUser 踢出用户.
func (r *RoomService) KickUser(roomID, kickerID string, req *KickUserRequest) *MatrixError {
	// 检查权限
	if !r.canUserKick(roomID, kickerID) {
		return ErrForbidden
	}

	// Kicking an invited user revokes the invitation with a normal leave event.
	var member MatrixRoomMember

	err := db.GetDB().Where("room_id = ? AND user_id = ?", roomID, req.UserID).First(&member).Error
	if err != nil || (member.Membership != MembershipJoin && member.Membership != MembershipInvite && member.Membership != MembershipKnock) {
		return ErrForbidden
	}

	// 创建 leave 事件
	event := &MatrixEvent{
		EventID:   "$" + uuid.New().String(),
		RoomID:    roomID,
		EventType: EventTypeRoomMember,
		Sender:    kickerID,
		StateKey:  new(req.UserID),
		Content: map[string]any{
			"membership": "leave",
			"reason":     req.Reason,
		},
		Depth:          r.getNextDepth(db.GetDB(), roomID),
		OriginServerTS: time.Now().UnixMilli(),
		SenderDomain:   r.HS.Config.ServerName,
	}

	if err := r.persistMembershipDeparture(event); err != nil {
		return ErrInternal
	}
	go r.HS.NotifyRoomEvent(roomID)
	return nil
}

// BanUserRequest 封禁请求.
type BanUserRequest struct {
	Reason string `json:"reason"`
	UserID string `json:"user_id"`
}

// BanUser 封禁用户.
func (r *RoomService) BanUser(roomID, bannerID string, req *BanUserRequest) *MatrixError {
	// 检查权限
	if !r.canUserBan(roomID, bannerID) {
		return ErrForbidden
	}

	// 创建 ban 事件
	event := &MatrixEvent{
		EventID:   "$" + uuid.New().String(),
		RoomID:    roomID,
		EventType: EventTypeRoomMember,
		Sender:    bannerID,
		StateKey:  new(req.UserID),
		Content: map[string]any{
			"membership": "ban",
			"reason":     req.Reason,
		},
		Depth:          r.getNextDepth(db.GetDB(), roomID),
		OriginServerTS: time.Now().UnixMilli(),
		SenderDomain:   r.HS.Config.ServerName,
	}

	if err := r.persistMembershipDeparture(event); err != nil {
		return ErrInternal
	}
	go r.HS.NotifyRoomEvent(roomID)
	return nil
}

// ===== 房间状态 =====

// GetRoomState 获取房间状态.
func (r *RoomService) GetRoomState(roomID string, eventType EventType, stateKey string) (any, *MatrixError) {
	var state MatrixRoomState

	err := db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, eventType, stateKey).First(&state).Error
	if err != nil {
		return nil, ErrNotFound
	}

	return state.Content, nil
}

// GetRoomStateAll 获取所有房间状态（返回完整事件枚举，包含 sender 和 origin_server_ts）.
func (r *RoomService) GetRoomStateAll(roomID string) ([]*ClientEvent, *MatrixError) {
	return r.GetRoomStateAllContext(context.Background(), roomID)
}
func (r *RoomService) GetRoomStateAllContext(ctx context.Context, roomID string) ([]*ClientEvent, *MatrixError) {
	return r.getRoomStateContext(ctx, roomID, nil)
}

// GetRoomStateLazyContext returns the room state with m.room.member events
// limited to keepMembers (lazy_load_members).
func (r *RoomService) GetRoomStateLazyContext(ctx context.Context, roomID string, keepMembers map[string]bool) ([]*ClientEvent, *MatrixError) {
	if keepMembers == nil {
		keepMembers = map[string]bool{}
	}
	return r.getRoomStateContext(ctx, roomID, keepMembers)
}

func (r *RoomService) getRoomStateContext(ctx context.Context, roomID string, keepMembers map[string]bool) ([]*ClientEvent, *MatrixError) {
	conn := db.GetDB().WithContext(ctx)
	var states []MatrixRoomState
	query := conn.Where("room_id = ?", roomID)
	if keepMembers != nil {
		keys := make([]string, 0, len(keepMembers))
		for k := range keepMembers {
			keys = append(keys, k)
		}
		if len(keys) == 0 {
			query = query.Where("event_type <> ?", EventTypeRoomMember)
		} else {
			query = query.Where("(event_type <> ? OR state_key IN ?)", EventTypeRoomMember, keys)
		}
	}
	if err := query.Find(&states).Error; err != nil {
		logHistoryError("state", roomID, "", "state-rows", err)
		return nil, ErrInternal
	}
	ids := make([]string, 0, len(states))
	for _, state := range states {
		if state.EventID != "" {
			ids = append(ids, state.EventID)
		}
	}
	metadata := make(map[string]MatrixEvent, len(ids))
	// Large rooms have thousands of state events: look them up in bounded chunks
	// (a single IN list this long exceeds some drivers' parameter limits).
	const chunk = 1000
	for start := 0; start < len(ids); start += chunk {
		var rows []MatrixEvent
		if err := conn.Select("event_id", "sender", "origin_server_ts").Where("room_id = ? AND event_id IN ?", roomID, ids[start:min(start+chunk, len(ids))]).Find(&rows).Error; err != nil {
			logHistoryError("state", roomID, "", "state-metadata", err)
			return nil, ErrInternal
		}
		for _, row := range rows {
			metadata[row.EventID] = row
		}
	}

	events := make([]*ClientEvent, 0, len(states))
	for _, state := range states {
		stateKey := state.StateKey
		ce := &ClientEvent{
			EventID:  state.EventID,
			RoomID:   state.RoomID,
			Type:     string(state.EventType),
			StateKey: &stateKey,
			Content:  state.Content,
		}
		// Enrich with sender + origin_server_ts from the events table
		if evt, ok := metadata[state.EventID]; ok {
			ce.Sender = evt.Sender
			ce.OriginServerTS = evt.OriginServerTS
		}

		events = append(events, ce)
	}
	applyPublishedMemberProfiles(ctx, r.HS, events)

	return events, nil
}

// ===== 房间成员 =====

// GetRoomMembers 获取房间成员.
func (r *RoomService) GetRoomMembers(roomID string, membership []MembershipState) ([]*MatrixRoomMember, *MatrixError) {
	query := db.GetDB().Where("room_id = ?", roomID)

	if len(membership) > 0 {
		query = query.Where("membership IN ?", membership)
	}

	var members []*MatrixRoomMember
	err := query.Find(&members).Error
	if err != nil {
		return nil, ErrInternal
	}

	return members, nil
}

// GetUserMembership 获取用户在房间中的状态.
func (r *RoomService) GetUserMembership(roomID, userID string) (MembershipState, error) {
	var member MatrixRoomMember

	err := db.GetDB().Where("room_id = ? AND user_id = ?", roomID, userID).First(&member).Error
	if err != nil {
		return MembershipLeave, nil //nolint:nilerr
	}

	return member.Membership, nil
}

// ===== 权限检查 =====

// canUserInvite 检查用户是否可以邀请.
func (r *RoomService) canUserInvite(roomID, userID string) bool {
	// 检查用户是否在房间中
	membership, _ := r.GetUserMembership(roomID, userID)
	if membership != MembershipJoin {
		return false
	}

	// 获取 power levels
	pl, err := r.getRoomPowerLevels(roomID)
	if err != nil {
		return false
	}

	userPL := r.getUserPowerLevel(pl, userID)

	return userPL >= pl.Invite
}

// canUserKick 检查用户是否可以踢人.
func (r *RoomService) canUserKick(roomID, userID string) bool {
	// User must be a joined member to kick
	var member MatrixRoomMember
	if err := db.GetDB().Where("room_id = ? AND user_id = ? AND membership = ?",
		roomID, userID, MembershipJoin).First(&member).Error; err != nil {
		return false
	}

	pl, err := r.getRoomPowerLevels(roomID)
	if err != nil {
		return false
	}

	userPL := r.getUserPowerLevel(pl, userID)

	return userPL >= pl.Kick
}

// canUserBan 检查用户是否可以封禁.
func (r *RoomService) canUserBan(roomID, userID string) bool {
	// User must be a joined member to ban
	var member MatrixRoomMember
	if err := db.GetDB().Where("room_id = ? AND user_id = ? AND membership = ?",
		roomID, userID, MembershipJoin).First(&member).Error; err != nil {
		return false
	}

	pl, err := r.getRoomPowerLevels(roomID)
	if err != nil {
		return false
	}

	userPL := r.getUserPowerLevel(pl, userID)

	return userPL >= pl.Ban
}

// ===== 辅助函数 =====

// getDefaultPowerLevels 获取默认权限级别.
func (r *RoomService) getDefaultPowerLevels() *PowerLevelContent {
	return &PowerLevelContent{
		Users:         make(map[string]int64),
		UsersDefault:  0,
		Events:        make(map[string]int64),
		EventsDefault: 0,
		StateDefault:  50,
		Ban:           50,
		Kick:          50,
		Redact:        50,
		Invite:        50,
	}
}

// getRoomPowerLevels 获取房间权限级别.
func (r *RoomService) getRoomPowerLevelsContent(roomID string) (*PowerLevelContent, error) { //nolint:unparam // param reserved for future use
	content, err := r.GetRoomState(roomID, EventTypeRoomPowerLevels, "")
	if err != nil {
		return r.getDefaultPowerLevels(), nil
	}

	// Matrix spec defaults: state_default=50, ban=50, kick=50, redact=50, invite=0
	pl := &PowerLevelContent{
		StateDefault: 50,
		Ban:          50,
		Kick:         50,
		Redact:       50,
	}

	if b, ok := content.(map[string]any); ok {
		if users, ok := b["users"].(map[string]any); ok {
			pl.Users = make(map[string]int64)

			for k, v := range users {
				if fv, ok := v.(float64); ok {
					pl.Users[k] = int64(fv)
				}
			}
		}

		if v, ok := b["users_default"].(float64); ok {
			pl.UsersDefault = int64(v)
		}

		if v, ok := b["events_default"].(float64); ok {
			pl.EventsDefault = int64(v)
		}

		if v, ok := b["state_default"].(float64); ok {
			pl.StateDefault = int64(v)
		}

		if v, ok := b["ban"].(float64); ok {
			pl.Ban = int64(v)
		}

		if v, ok := b["kick"].(float64); ok {
			pl.Kick = int64(v)
		}

		if v, ok := b["redact"].(float64); ok {
			pl.Redact = int64(v)
		}

		if v, ok := b["invite"].(float64); ok {
			pl.Invite = int64(v)
		}

		if events, ok := b["events"].(map[string]any); ok {
			pl.Events = make(map[string]int64)

			for k, v := range events {
				if fv, ok := v.(float64); ok {
					pl.Events[k] = int64(fv)
				}
			}
		}
	}

	return pl, nil
}

// getUserPowerLevel 获取用户权限级别.
func (r *RoomService) getUserPowerLevel(pl *PowerLevelContent, userID string) int64 {
	if _, privileged := pl.privilegedCreators[userID]; privileged {
		return gmsl.CreatorPowerLevel
	}
	if level, ok := pl.Users[userID]; ok {
		return level
	}

	return pl.UsersDefault
}

// updateRoomState 更新房间状态.
func (r *RoomService) updateRoomState(tx *gorm.DB, roomID string, event *MatrixEvent) error {
	if !event.IsStateEvent() {
		return nil
	}

	stateKey := ""
	if event.StateKey != nil {
		stateKey = *event.StateKey
	}

	// 删除旧状态
	if err := tx.Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, event.EventType, stateKey).
		Delete(&MatrixRoomState{}).Error; err != nil {
		return err
	}

	// 创建新状态
	state := &MatrixRoomState{
		RoomID:    roomID,
		EventType: event.EventType,
		StateKey:  stateKey,
		Content:   event.Content,
		EventID:   event.EventID,
	}
	if err := tx.Create(state).Error; err != nil {
		return err
	}

	if stateKey != "" {
		return nil
	}

	// Sync denormalized summary fields on MatrixRoom (bounded to each varchar column).
	updates := map[string]any{}

	switch event.EventType {
	case EventTypeRoomJoinRules:
		if v, ok := event.Content["join_rule"].(string); ok {
			updates["join_rule"] = sanitizeMatrixRoomSummaryText(v, 32)
		}
	case EventTypeRoomHistoryVisibility:
		if v, ok := event.Content["history_visibility"].(string); ok {
			updates["history_visibility"] = sanitizeMatrixRoomSummaryText(v, 32)
		}
	case EventTypeRoomGuestAccess:
		if v, ok := event.Content["guest_access"].(string); ok {
			updates["guest_access"] = sanitizeMatrixRoomSummaryText(v, 32)
		}
	case EventTypeRoomName:
		if v, ok := event.Content["name"].(string); ok {
			updates["name"] = sanitizeMatrixRoomSummaryText(v, MaxMatrixRoomNameRunes)
		}
	case EventTypeRoomTopic:
		if v, ok := event.Content["topic"].(string); ok {
			updates["topic"] = sanitizeMatrixRoomSummaryText(v, MaxMatrixRoomTopicRunes)
		}
	case EventTypeRoomAvatar:
		if v, ok := event.Content["url"].(string); ok {
			updates["avatar_url"] = sanitizeMatrixRoomSummaryText(v, MaxMatrixRoomAvatarURLRunes)
		}
	case EventTypeRoomEncryption:
		updates["is_encrypted"] = true
	}

	if len(updates) > 0 {
		return dialect.UpdateChanged(tx.Model(&MatrixRoom{}).Where("room_id = ?", roomID), updates, nil).Error
	}
	return nil
}

// updateRoomMember 更新房间成员.
func (r *RoomService) updateRoomMember(tx *gorm.DB, roomID, userID string, membership MembershipState, eventID string, content map[string]any) error {
	var member MatrixRoomMember

	err := tx.Where("room_id = ? AND user_id = ?", roomID, userID).First(&member).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// 创建新成员
		member = MatrixRoomMember{
			RoomID:     roomID,
			UserID:     userID,
			Membership: membership,
			EventID:    eventID,
		}
		assignMemberProfile(&member, content)
		return tx.Create(&member).Error
	} else if err != nil {
		return err
	} else {
		// 更新成员
		updates := map[string]any{
			"membership": membership,
			"event_id":   eventID, //nolint:goconst
		}
		for key, value := range memberProfileColumnUpdates(content) {
			updates[key] = value
		}
		// Clear forgotten flag when user receives an invite or joins (new membership overrides forget)
		if membership == MembershipInvite || membership == MembershipJoin {
			updates["forgotten"] = false
		}

		if member.Membership == membership && member.EventID == eventID && (updates["forgotten"] == nil || !member.Forgotten) && len(memberProfileColumnUpdates(content)) == 0 {
			return nil
		}
		return tx.Model(&member).Updates(updates).Error
	}
}

// getNextDepth 获取下一个深度.
func (r *RoomService) getNextDepth(tx *gorm.DB, roomID string) int64 {
	var maxDepth int64
	tx.Model(&MatrixEvent{}).Where("room_id = ?", roomID).Select("COALESCE(MAX(depth), 0)").Scan(&maxDepth)

	return maxDepth + 1
}

// GetRoom 获取房间信息.
func (r *RoomService) GetRoom(roomID string) (*MatrixRoom, error) {
	var room MatrixRoom

	err := db.GetDB().Where("room_id = ?", roomID).First(&room).Error
	if err != nil {
		return nil, err
	}

	return &room, nil
}

// GetJoinedRooms 获取用户加入的房间.
func (r *RoomService) GetJoinedRooms(userID string) ([]string, error) {
	var members []MatrixRoomMember
	db.GetDB().Where("user_id = ? AND membership = ?", userID, MembershipJoin).Find(&members)

	roomIDs := make([]string, len(members))
	for i, m := range members {
		roomIDs[i] = m.RoomID
	}

	return roomIDs, nil
}

func isBridgeDepartureRoom(roomID string) bool {
	return strings.HasPrefix(roomID, "!apchat_") || strings.HasPrefix(roomID, "!apdm_")
}

// Persist the event, current membership and bridge generation together. The
// federation recipients are captured before departure, including the departing
// server, so removing its last member does not lose its leave notification.
func (r *RoomService) persistMembershipDeparture(event *MatrixEvent) error {
	err := db.GetDB().Set("matrix:signer", r.HS).Transaction(func(tx *gorm.DB) error {
		var room MatrixRoom
		// An invite to a room we hold no state for has no room row to lock.
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&room, "room_id = ?", event.RoomID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var depth int64
		if err := tx.Model(&MatrixEvent{}).Where("room_id = ?", event.RoomID).Select("COALESCE(MAX(depth), 0)").Scan(&depth).Error; err != nil {
			return err
		}
		event.Depth = depth + 1
		if err := tx.Create(event).Error; err != nil {
			return err
		}
		if isBridgeDepartureRoom(event.RoomID) {
			if err := r.HS.queueBridgeFederation(tx, event); err != nil {
				return err
			}
		} else if err := r.HS.queueNativeFederation(tx, event); err != nil {
			return err
		}
		if err := tx.Where("room_id = ? AND event_type = ? AND state_key = ?", event.RoomID, event.EventType, *event.StateKey).Delete(&MatrixRoomState{}).Error; err != nil {
			return err
		}
		state := MatrixRoomState{RoomID: event.RoomID, EventType: event.EventType, StateKey: *event.StateKey, Content: event.Content, EventID: event.EventID}
		if err := tx.Create(&state).Error; err != nil {
			return err
		}
		var member MatrixRoomMember
		err := tx.Where("room_id = ? AND user_id = ?", event.RoomID, *event.StateKey).First(&member).Error
		membership := MembershipState(event.Content["membership"].(string))
		if errors.Is(err, gorm.ErrRecordNotFound) {
			member = MatrixRoomMember{RoomID: event.RoomID, UserID: *event.StateKey, Membership: membership, EventID: event.EventID}
			assignMemberProfile(&member, event.Content)
			if err = tx.Create(&member).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else {
			updates := map[string]any{"membership": membership, "event_id": event.EventID}
			for key, value := range memberProfileColumnUpdates(event.Content) {
				updates[key] = value
			}
			if err = tx.Model(&member).Updates(updates).Error; err != nil {
				return err
			}
		}
		return r.HS.syncBridgeMembershipDeparture(tx, event)
	})
	if err == nil {
		// Room notifications target joined members; the departing user is no
		// longer among them. Wake all of their devices after the commit too.
		r.HS.NotifyUser(*event.StateKey)
		r.HS.syncRoomAvatar(event.RoomID)
	}
	return err
}
