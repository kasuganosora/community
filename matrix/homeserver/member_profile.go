package homeserver

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/db/database"
	"github.com/kasuganosora/community/log"
	"github.com/kasuganosora/community/models"
	"gorm.io/gorm"
)

// memberProfile is the display name and MXC avatar published for a user.
type memberProfile struct {
	displayName string
	avatarURL   string
}

const (
	bridgeChatControlLocalpartPrefix = "_ap_bridge_chat_"
	bridgeChatControlDisplayName     = "ActivityPub Bridge"
	// remoteProfileLookupTimeout bounds a signed profile query. A missed
	// server must not hold the client request open.
	remoteProfileLookupTimeout = 3 * time.Second
)

// newProfileFederationClient builds the client used for remote profile lookups.
// Tests replace it to point that client at a stand-in server.
var newProfileFederationClient = NewFederationClient

// memberProfileBackfillBatch and memberProfileBackfillBudget keep the startup
// copy of empty profile columns from scanning or locking the whole table.
var (
	memberProfileBackfillBatch  = 200
	memberProfileBackfillBudget = 2 * time.Second
)

// lookupPublishedProfile resolves the profile a remote server should see.
// Ghost users use their bridged profile. Local accounts use the stored display
// name, or the localpart when that name is empty, and an mxc:// avatar.
// found is false when this server has no such user.
func (hs *HomeServer) lookupPublishedProfile(ctx context.Context, userID string) (memberProfile, bool) {
	if hs == nil || hs.Config == nil {
		return memberProfile{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if isLocalBridgeChatControl(hs, userID) {
		return memberProfile{displayName: bridgeChatControlDisplayName}, true
	}
	localpart, domain, ok := ParseMatrixUserID(userID)
	if !ok || localpart == "" || domain != hs.Config.ServerName {
		return memberProfile{}, false
	}
	if strings.HasSuffix(localpart, "_ap") {
		if profile, found := hs.bridgeGhostProfile(ctx, userID); found {
			name, _ := profile["displayname"].(string)
			avatar, _ := profile["avatar_url"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				name = localpart
			}
			if !validBridgeMXC(avatar) {
				avatar = ""
			}
			return memberProfile{displayName: name, avatarURL: avatar}, true
		}
	}
	account, err := hs.localAccountForProfile(ctx, userID)
	if err != nil {
		return memberProfile{}, false
	}
	return hs.profileFromLocalAccount(ctx, userID, account), true
}

// localAccountForProfile loads the local login account for a Matrix user on
// this server. A remote Matrix ID never selects an ActivityPub row that
// happens to reuse the username.
func (hs *HomeServer) localAccountForProfile(ctx context.Context, userID string) (models.Account, error) {
	if hs == nil || hs.Auth == nil {
		return models.Account{}, errors.New("not a local account")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	accountID, err := hs.Auth.GetLocalAccountID(userID)
	if err != nil {
		return models.Account{}, err
	}
	var account models.Account
	err = db.GetDB().WithContext(ctx).Where("id = ? AND domain IS NULL", accountID).First(&account).Error
	if err != nil {
		return models.Account{}, err
	}
	return account, nil
}

func (hs *HomeServer) profileFromLocalAccount(ctx context.Context, userID string, account models.Account) memberProfile {
	localpart, _, _ := ParseMatrixUserID(userID)
	name := strings.TrimSpace(account.DisplayName)
	if name == "" {
		name = localpart
	}
	avatar := hs.bridgeCompatibleProfileAvatar(ctx, userID, account)
	if !validBridgeMXC(avatar) {
		avatar = ""
	}
	return memberProfile{displayName: name, avatarURL: avatar}
}

// clientProfile is the public client profile for userID.
// field is "", "displayname", or "avatar_url". Remote Matrix users are
// resolved over federation, then from local room state. They are never
// matched against the local account table.
func (hs *HomeServer) clientProfile(ctx context.Context, userID, field string) (map[string]any, bool) {
	if hs == nil || hs.Config == nil {
		return nil, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if field != "" && field != "displayname" && field != "avatar_url" {
		return nil, false
	}
	if isLocalBridgeChatControl(hs, userID) {
		return profileResponse(memberProfile{displayName: bridgeChatControlDisplayName}, field)
	}
	if ghost, ok := hs.bridgeGhostProfile(ctx, userID); ok {
		name, _ := ghost["displayname"].(string)
		avatar, _ := ghost["avatar_url"].(string)
		return profileResponse(memberProfile{displayName: strings.TrimSpace(name), avatarURL: strings.TrimSpace(avatar)}, field)
	}
	localpart, domain, ok := ParseMatrixUserID(userID)
	if !ok || localpart == "" || domain == "" {
		return nil, false
	}
	if domain != hs.Config.ServerName {
		return hs.remoteClientProfile(ctx, userID, field)
	}
	account, err := hs.localAccountForProfile(ctx, userID)
	if err != nil {
		return nil, false
	}
	return profileResponse(hs.profileFromLocalAccount(ctx, userID, account), field)
}

func profileResponse(profile memberProfile, field string) (map[string]any, bool) {
	switch field {
	case "displayname":
		return map[string]any{"displayname": profile.displayName}, true
	case "avatar_url":
		return map[string]any{"avatar_url": profile.avatarURL}, true
	default:
		return map[string]any{"displayname": profile.displayName, "avatar_url": profile.avatarURL}, true
	}
}

func (hs *HomeServer) remoteClientProfile(ctx context.Context, userID, field string) (map[string]any, bool) {
	fedName, fedAvatar := hs.federatedProfile(ctx, userID, field)
	stateName, stateAvatar := latestStoredMemberProfile(ctx, userID)
	name, avatar := fedName, fedAvatar
	if name == "" {
		name = stateName
	}
	if avatar == "" {
		avatar = stateAvatar
	}
	switch field {
	case "displayname":
		if name == "" {
			return nil, false
		}
		return map[string]any{"displayname": name}, true
	case "avatar_url":
		if avatar == "" {
			return nil, false
		}
		return map[string]any{"avatar_url": avatar}, true
	default:
		if name == "" && avatar == "" {
			return nil, false
		}
		body := map[string]any{}
		if name != "" {
			body["displayname"] = name
		}
		if avatar != "" {
			body["avatar_url"] = avatar
		}
		return body, true
	}
}

// federatedProfile performs a signed federation profile query. An error or an
// empty body yields no fields so the caller can fall back to local state.
func (hs *HomeServer) federatedProfile(ctx context.Context, userID, field string) (name, avatar string) {
	_, domain, ok := ParseMatrixUserID(userID)
	if !ok || domain == "" || hs == nil || hs.Config == nil || domain == hs.Config.ServerName {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, remoteProfileLookupTimeout)
	defer cancel()
	client := newProfileFederationClient(hs)
	if client == nil {
		return "", ""
	}
	body, err := client.QueryProfile(ctx, domain, userID, field)
	if err != nil || body == nil {
		return "", ""
	}
	name, _ = body["displayname"].(string)
	avatar, _ = body["avatar_url"].(string)
	name = strings.TrimSpace(name)
	avatar = strings.TrimSpace(avatar)
	if field == "displayname" {
		avatar = ""
	}
	if field == "avatar_url" {
		name = ""
	}
	return name, avatar
}

// latestStoredMemberProfile reads the newest m.room.member content this server
// has stored for userID. It does not consult the account table.
func latestStoredMemberProfile(ctx context.Context, userID string) (name, avatar string) {
	if ctx == nil {
		ctx = context.Background()
	}
	var state MatrixRoomState
	err := db.GetDB().WithContext(ctx).
		Where("event_type = ? AND state_key = ?", EventTypeRoomMember, userID).
		Order("id DESC").
		First(&state).Error
	if err != nil || state.Content == nil {
		return "", ""
	}
	name, _ = contentString(state.Content, "displayname")
	avatar, _ = contentString(state.Content, "avatar_url")
	return name, avatar
}

func isLocalBridgeChatControl(hs *HomeServer, userID string) bool {
	if hs == nil || hs.Config == nil || hs.Config.ServerName == "" {
		return false
	}
	localpart, domain, ok := ParseMatrixUserID(userID)
	if !ok || domain != hs.Config.ServerName || !strings.HasPrefix(localpart, bridgeChatControlLocalpartPrefix) {
		return false
	}
	if len(localpart) == len(bridgeChatControlLocalpartPrefix) || strings.ContainsAny(localpart, " \r\n\t/") {
		return false
	}
	return true
}

// memberProfileContent is the profile copied onto a locally produced
// membership event. Unknown and remote users contribute nothing; their own
// server remains authoritative. A known local user with an empty display name
// publishes their localpart.
func (hs *HomeServer) memberProfileContent(ctx context.Context, userID string) memberProfile {
	profile, _ := hs.lookupPublishedProfile(ctx, userID)
	return profile
}

// applyMemberProfile sets the membership profile fields. A non-MXC avatar is
// omitted so a membership event never advertises a private or HTTP URL.
func applyMemberProfile(content map[string]any, profile memberProfile) {
	if content == nil {
		return
	}
	if profile.displayName != "" {
		content["displayname"] = profile.displayName
	}
	if validBridgeMXC(profile.avatarURL) {
		content["avatar_url"] = profile.avatarURL
	}
}

// memberProfileColumnUpdates copies event profile fields into the denormalized
// member columns. Missing keys are left untouched. Values are truncated to the
// column limits; the signed event content is not modified.
func memberProfileColumnUpdates(content map[string]any) map[string]any {
	updates := map[string]any{}
	if content == nil {
		return updates
	}
	if name, ok := content["displayname"].(string); ok {
		updates["display_name"] = sanitizeMatrixRoomSummaryText(name, 128)
	}
	if avatar, ok := content["avatar_url"].(string); ok {
		updates["avatar_url"] = sanitizeMatrixRoomSummaryText(avatar, MaxMatrixRoomAvatarURLRunes)
	}
	return updates
}

func assignMemberProfile(member *MatrixRoomMember, content map[string]any) {
	if member == nil {
		return
	}
	cols := memberProfileColumnUpdates(content)
	if name, ok := cols["display_name"].(string); ok {
		member.DisplayName = &name
	}
	if avatar, ok := cols["avatar_url"].(string); ok {
		member.AvatarURL = &avatar
	}
}

// syncMemberProfileColumns updates the denormalized member row after the
// membership transaction has committed. A failure here must not roll back a
// join that already succeeded.
func syncMemberProfileColumns(conn *gorm.DB, roomID, userID string, content map[string]any) error {
	updates := memberProfileColumnUpdates(content)
	if conn == nil || len(updates) == 0 {
		return nil
	}
	return conn.Model(&MatrixRoomMember{}).Where("room_id = ? AND user_id = ?", roomID, userID).Updates(updates).Error
}

func contentString(content map[string]any, key string) (string, bool) {
	if content == nil {
		return "", false
	}
	value, ok := content[key].(string)
	if !ok {
		return "", false
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	return value, true
}

// displayedMemberFields prefers m.room.member state, then the member columns,
// then a published local profile for fields that are still empty.
func displayedMemberFields(columnName, columnAvatar *string, state map[string]any, published *memberProfile) (name, avatar string) {
	if columnName != nil {
		name = strings.TrimSpace(*columnName)
	}
	if columnAvatar != nil {
		avatar = strings.TrimSpace(*columnAvatar)
	}
	if value, ok := contentString(state, "displayname"); ok {
		name = value
	}
	if value, ok := contentString(state, "avatar_url"); ok {
		avatar = value
	}
	if published != nil {
		if name == "" {
			name = published.displayName
		}
		if avatar == "" {
			avatar = published.avatarURL
		}
	}
	return name, avatar
}

func loadMemberStateContent(ctx context.Context, roomID string, members []*MatrixRoomMember) map[string]map[string]any {
	keys := make([]string, 0, len(members))
	for _, member := range members {
		if member != nil && member.UserID != "" {
			keys = append(keys, member.UserID)
		}
	}
	out := make(map[string]map[string]any, len(keys))
	if ctx == nil {
		ctx = context.Background()
	}
	const chunk = 500
	for start := 0; start < len(keys); start += chunk {
		end := min(start+chunk, len(keys))
		var rows []MatrixRoomState
		if err := db.GetDB().WithContext(ctx).Select("state_key", "content").Where("room_id = ? AND event_type = ? AND state_key IN ?", roomID, EventTypeRoomMember, keys[start:end]).Find(&rows).Error; err != nil {
			logHistoryError("members", roomID, "", "member-state", err)
			break
		}
		for _, row := range rows {
			out[row.StateKey] = row.Content
		}
	}
	return out
}

func (hs *HomeServer) publishedProfilesFor(ctx context.Context, userIDs []string) map[string]memberProfile {
	out := map[string]memberProfile{}
	if hs == nil || hs.Config == nil || len(userIDs) == 0 {
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	parts := make([]string, 0, len(userIDs))
	partToID := map[string][]string{}
	seen := map[string]bool{}
	for _, userID := range userIDs {
		if userID == "" || seen[userID] {
			continue
		}
		seen[userID] = true
		if isLocalBridgeChatControl(hs, userID) {
			out[userID] = memberProfile{displayName: bridgeChatControlDisplayName}
			continue
		}
		localpart, domain, ok := ParseMatrixUserID(userID)
		if !ok || localpart == "" || domain != hs.Config.ServerName {
			continue
		}
		if strings.HasSuffix(localpart, "_ap") {
			if profile, found := hs.lookupPublishedProfile(ctx, userID); found {
				out[userID] = profile
			}
			continue
		}
		parts = append(parts, localpart)
		partToID[localpart] = append(partToID[localpart], userID)
	}
	if len(parts) == 0 || !db.GetDB().Migrator().HasTable(&models.Account{}) {
		return out
	}
	for start := 0; start < len(parts); start += 500 {
		var batch []models.Account
		end := min(start+500, len(parts))
		if err := db.GetDB().WithContext(ctx).Where("username IN ? AND domain IS NULL", parts[start:end]).Find(&batch).Error; err != nil {
			logHistoryError("members", "", "", "published-profiles", err)
			break
		}
		for _, account := range batch {
			for _, userID := range partToID[account.Username] {
				out[userID] = hs.profileFromLocalAccount(ctx, userID, account)
			}
		}
	}
	return out
}

func applyPublishedMemberProfiles(ctx context.Context, hs *HomeServer, events []*ClientEvent) {
	if hs == nil || len(events) == 0 {
		return
	}
	need := make([]string, 0)
	for _, event := range events {
		if event == nil || event.Type != string(EventTypeRoomMember) || event.StateKey == nil {
			continue
		}
		name, _ := contentString(event.Content, "displayname")
		avatar, _ := contentString(event.Content, "avatar_url")
		if name == "" || avatar == "" {
			need = append(need, *event.StateKey)
		}
	}
	if len(need) == 0 {
		return
	}
	profiles := hs.publishedProfilesFor(ctx, need)
	for _, event := range events {
		if event == nil || event.Type != string(EventTypeRoomMember) || event.StateKey == nil {
			continue
		}
		profile, ok := profiles[*event.StateKey]
		if !ok {
			continue
		}
		name, _ := contentString(event.Content, "displayname")
		avatar, _ := contentString(event.Content, "avatar_url")
		if (name != "" || profile.displayName == "") && (avatar != "" || profile.avatarURL == "") {
			continue
		}
		content := map[string]any{}
		for key, value := range event.Content {
			content[key] = value
		}
		if name == "" && profile.displayName != "" {
			content["displayname"] = profile.displayName
		}
		if avatar == "" && profile.avatarURL != "" {
			content["avatar_url"] = profile.avatarURL
		}
		event.Content = content
	}
}

func memberProfileTextEmpty(value *string) bool {
	return value == nil || strings.TrimSpace(*value) == ""
}

// backfillMemberProfileColumns copies display name and avatar from current
// member state into empty member columns. Filled columns are left as they are,
// so repeating the pass is a no-op. Rows are read in small batches under a
// short deadline so startup does not lock or scan the table without bound.
// PostgreSQL, MySQL, and SQLite share this path because it uses the ORM
// instead of dialect-specific JSON SQL. Missing tables or columns are skipped.
func backfillMemberProfileColumns(conn *gorm.DB) error {
	if conn == nil || database.IsXmlMode() {
		return nil
	}
	if !conn.Migrator().HasTable(&MatrixRoomMember{}) || !conn.Migrator().HasTable(&MatrixRoomState{}) {
		return nil
	}
	if !conn.Migrator().HasColumn(&MatrixRoomMember{}, "display_name") || !conn.Migrator().HasColumn(&MatrixRoomMember{}, "avatar_url") {
		return nil
	}
	batch := memberProfileBackfillBatch
	if batch < 1 {
		batch = 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), memberProfileBackfillBudget)
	defer cancel()
	conn = conn.WithContext(ctx)
	var lastID uint64
	for {
		if ctx.Err() != nil {
			return nil
		}
		var members []MatrixRoomMember
		err := conn.Select("id", "room_id", "user_id", "display_name", "avatar_url").
			Where("id > ? AND ((display_name IS NULL OR display_name = '') OR (avatar_url IS NULL OR avatar_url = ''))", lastID).
			Order("id ASC").
			Limit(batch).
			Find(&members).Error
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		if len(members) == 0 {
			return nil
		}
		if err := fillEmptyMemberProfiles(conn, members); err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		next := members[len(members)-1].ID
		if next <= lastID {
			return nil
		}
		lastID = next
	}
}

func fillEmptyMemberProfiles(conn *gorm.DB, members []MatrixRoomMember) error {
	roomIDs := make([]string, 0, len(members))
	userIDs := make([]string, 0, len(members))
	seenRoom := map[string]bool{}
	seenUser := map[string]bool{}
	for _, member := range members {
		if member.RoomID != "" && !seenRoom[member.RoomID] {
			seenRoom[member.RoomID] = true
			roomIDs = append(roomIDs, member.RoomID)
		}
		if member.UserID != "" && !seenUser[member.UserID] {
			seenUser[member.UserID] = true
			userIDs = append(userIDs, member.UserID)
		}
	}
	if len(roomIDs) == 0 || len(userIDs) == 0 {
		return nil
	}
	var states []MatrixRoomState
	err := conn.Select("id", "room_id", "state_key", "content").
		Where("event_type = ? AND room_id IN ? AND state_key IN ?", EventTypeRoomMember, roomIDs, userIDs).
		Order("id ASC").
		Find(&states).Error
	if err != nil {
		return err
	}
	byKey := make(map[string]map[string]any, len(states))
	for _, state := range states {
		byKey[state.RoomID+"\x00"+state.StateKey] = state.Content
	}
	for _, member := range members {
		cols := memberProfileColumnUpdates(byKey[member.RoomID+"\x00"+member.UserID])
		updates := map[string]any{}
		if memberProfileTextEmpty(member.DisplayName) {
			if name, ok := cols["display_name"].(string); ok && strings.TrimSpace(name) != "" {
				updates["display_name"] = name
			}
		}
		if memberProfileTextEmpty(member.AvatarURL) {
			if avatar, ok := cols["avatar_url"].(string); ok && strings.TrimSpace(avatar) != "" {
				updates["avatar_url"] = avatar
			}
		}
		if len(updates) == 0 {
			continue
		}
		if err := conn.Model(&MatrixRoomMember{}).Where("id = ?", member.ID).UpdateColumns(updates).Error; err != nil {
			return err
		}
	}
	return nil
}

// logBackfillFailure records a startup backfill problem without embedding row data.
func logBackfillFailure(err error) {
	if err != nil {
		log.Warn("matrix member profile backfill: %v", err)
	}
}
