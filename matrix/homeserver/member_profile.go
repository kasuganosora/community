package homeserver

import (
	"context"

	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/models"
	"gorm.io/gorm"
)

// memberProfile is the display name and MXC avatar published for a user.
type memberProfile struct {
	displayName string
	avatarURL   string
}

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
	localpart, domain, ok := ParseMatrixUserID(userID)
	if !ok || domain != hs.Config.ServerName {
		return memberProfile{}, false
	}
	if profile, ok := hs.bridgeGhostProfile(ctx, userID); ok {
		name, _ := profile["displayname"].(string)
		avatar, _ := profile["avatar_url"].(string)
		if name == "" {
			name = localpart
		}
		if !validBridgeMXC(avatar) {
			avatar = ""
		}
		return memberProfile{displayName: name, avatarURL: avatar}, true
	}
	if hs.Auth == nil {
		return memberProfile{}, false
	}
	accountID, err := hs.Auth.GetLocalAccountID(userID)
	if err != nil {
		return memberProfile{}, false
	}
	var account models.Account
	if err := db.GetDB().WithContext(ctx).First(&account, accountID).Error; err != nil {
		return memberProfile{}, false
	}
	name := account.DisplayName
	if name == "" {
		name = localpart
	}
	avatar := hs.bridgeCompatibleProfileAvatar(ctx, userID, account)
	if !validBridgeMXC(avatar) {
		avatar = ""
	}
	return memberProfile{displayName: name, avatarURL: avatar}, true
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
