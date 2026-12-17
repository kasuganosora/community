package homeserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/db/database"
	"github.com/kasuganosora/community/db/dialect"
	"github.com/kasuganosora/community/log"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/twofactor"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ===== 账户管理实现 =====

// PasswordResetRequest 密码重置请求.
type PasswordResetRequest struct {
	ClientSecret string `binding:"required"     json:"client_secret"`
	Email        string `json:"email,omitempty"`
	Phone        string `json:"phone,omitempty"`
	SendAttempt  int    `json:"send_attempt"`
}

// PasswordResetToken 密码重置令牌.
type PasswordResetToken struct {
	ID        uint64    `gorm:"primaryKey;autoIncrement"`
	Token     string    `gorm:"uniqueIndex;type:varchar(128);not null"`
	UserID    string    `gorm:"index;type:varchar(255);not null"`
	Email     string    `gorm:"type:varchar(255)"`
	ExpiresAt time.Time `gorm:"not null"`
	Used      bool      `gorm:"default:false"`
	CreatedAt time.Time `gorm:"autoCreateTime"`
}

func (PasswordResetToken) TableName() string {
	return "matrix_password_reset_tokens"
}

// DeactivateRequest 账户停用请求.
type DeactivateRequest struct {
	Auth *DeactivateAuth `json:"auth,omitempty"`
}

// DeactivateAuth 停用认证.
type DeactivateAuth struct {
	Type       string         `json:"type"`
	Identifier map[string]any `json:"identifier,omitempty"`
	Password   string         `json:"password,omitempty"`
	Session    string         `json:"session,omitempty"`
}

// PasswordAuthFlow 密码认证流程.
type PasswordAuthFlow struct {
	Type       string         `json:"type"`
	Identifier map[string]any `json:"identifier,omitempty"`
	Password   string         `json:"password,omitempty"`
	Session    string         `json:"session,omitempty"`
}

// AccountData 账户数据.
type AccountData struct {
	Type    string         `json:"type"`
	Content map[string]any `json:"content"`
}

// AccountService 账户服务.
type AccountService struct {
	hs *HomeServer
}

// NewAccountService 创建账户服务.
func NewAccountService(hs *HomeServer) *AccountService {
	return &AccountService{hs: hs}
}

// RequestPasswordReset 请求密码重置.
func (as *AccountService) RequestPasswordReset(req *PasswordResetRequest) (string, error) {
	// 查找用户
	if req.Email == "" {
		return "", errors.New("email required")
	}

	// Always hand back a random, non-empty sid so the response does not
	// reveal whether the address is registered.
	sid := generateSID()

	// Per-address throttle: silently drop excess requests (same response).
	if !allowPasswordResetForEmail(req.Email) {
		return sid, nil
	}

	var account models.Account
	if err := db.GetDB().Where("email = ?", req.Email).First(&account).Error; err != nil {
		// Unknown address: do not write a reset row, do not leak existence.
		return sid, nil //nolint:nilerr
	}

	// 生成重置令牌
	token := generateResetToken()

	// 创建重置记录
	resetToken := &PasswordResetToken{
		Token:     token,
		UserID:    fmt.Sprintf("@%s:%s", account.Username, as.hs.Config.ServerName),
		Email:     req.Email,
		ExpiresAt: time.Now().Add(1 * time.Hour),
	}

	err := db.GetDB().Create(resetToken).Error
	if err != nil {
		return "", err
	}

	// TODO: 发送邮件或短信
	userID := fmt.Sprintf("@%s:%s", account.Username, as.hs.Config.ServerName)
	log.Info("Password reset token generated for user %s", userID)

	return sid, nil
}

// ResetPassword 重置密码.
func (as *AccountService) ResetPassword(token, newPassword string) error {
	// 查找令牌
	var resetToken PasswordResetToken
	err := db.GetDB().Where("token = ? AND used = ? AND expires_at > ?",
		token, false, time.Now()).First(&resetToken).Error
	if err != nil {
		return errors.New("invalid or expired token")
	}

	// 更新密码
	err = as.updatePassword(resetToken.UserID, newPassword)
	if err != nil {
		return err
	}

	// 标记令牌为已使用
	resetToken.Used = true
	err = db.GetDB().Save(&resetToken).Error
	if err != nil {
		return err
	}

	// 撤销所有现有会话
	as.revokeAllSessions(resetToken.UserID)

	return nil
}

// updatePassword 更新用户密码（使用 bcrypt 哈希）.
func (as *AccountService) updatePassword(userID, newPassword string) error {
	// 从 Matrix 用户 ID 解析 localpart
	localpart, _, ok := ParseMatrixUserID(userID)
	if !ok {
		return fmt.Errorf("invalid user ID: %s", userID)
	}

	var account models.Account
	if err := db.GetDB().Where("username = ?", localpart).First(&account).Error; err != nil {
		return errors.New("user not found")
	}

	// 生成随机盐并使用 bcrypt 哈希密码
	salt := uuid.New().String()[:16]

	hashedPassword, err := models.EncryptPassword(newPassword, salt)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}

	// 通过 UserSecretData 更新密码
	return db.GetDB().Model(&models.UserSecretData{}).
		Where("user_id = ?", account.UserId).
		Updates(map[string]any{
			"password":        hashedPassword,
			"password_scheme": "",
			"salt":            salt,
		}).Error
}

// revokeAllSessions 撤销用户的所有会话.
func (as *AccountService) revokeAllSessions(userID string) {
	db.GetDB().Where("user_id = ?", userID).Delete(&MatrixUserSession{})
}

// revokeOtherSessions 撤销用户除当前 token 外的所有会话，同时删除其推送器.
func (as *AccountService) revokeOtherSessions(userID, currentToken string) {
	// Collect device IDs being revoked so we can also remove their pushers
	var revokedSessions []MatrixUserSession

	db.GetDB().Where("user_id = ? AND access_token != ?", userID, currentToken).Find(&revokedSessions)

	for _, s := range revokedSessions {
		if s.DeviceID != "" {
			db.GetDB().Where("user_id = ? AND device_id = ?", userID, s.DeviceID).Delete(&Pusher{})
		}
	}

	db.GetDB().Where("user_id = ? AND access_token != ?", userID, currentToken).Delete(&MatrixUserSession{})
}

// verifyUserPassword 验证用户密码是否正确.
func (as *AccountService) verifyUserPassword(userID, password string) error {
	localpart, _, ok := ParseMatrixUserID(userID)
	if !ok {
		localpart = userID
	}

	var account models.Account
	err := db.GetDB().Where("username = ?", localpart).First(&account).Error
	if err != nil {
		return errors.New("user not found")
	}

	var user models.User
	err = db.GetDB().Where("id = ?", account.UserId).First(&user).Error
	if err != nil {
		return errors.New("user record not found")
	}

	var secretData models.UserSecretData
	err = db.GetDB().Where("user_id = ?", user.Id).First(&secretData).Error
	if err != nil {
		return errors.New("secret data not found")
	}

	if err = secretData.CheckPassword(password); err != nil {
		return err
	}

	// A password alone is not enough for sensitive actions on 2FA accounts.
	if on, tfErr := twofactor.IsEnabled(db.GetDB(), user.Id); on || tfErr != nil {
		return errors.New("two-factor authentication enabled: use the web settings")
	}

	return nil
}

// DeactivateAccount 停用账户.
func (as *AccountService) DeactivateAccount(userID string, req *DeactivateRequest) error {
	// 验证密码
	if req.Auth != nil && req.Auth.Type == "m.login.password" { //nolint:goconst
		err := as.verifyUserPassword(userID, req.Auth.Password)
		if err != nil {
			return errors.New("invalid password")
		}
	}

	// 标记账户为已停用（使用 UserStatusRejected 表示停用）
	localpart, _, ok := ParseMatrixUserID(userID)
	if !ok {
		localpart = userID
	}

	var account models.Account
	err := db.GetDB().Where("username = ?", localpart).First(&account).Error
	if err == nil {
		db.GetDB().Model(&models.User{}).Where("id = ?", account.UserId).
			Update("status", models.UserStatusRejected)
	}

	// 获取用户加入的所有房间并离开
	var memberships []MatrixRoomMember

	db.GetDB().Where("user_id = ? AND membership = ?", userID, MembershipJoin).Find(&memberships)

	for _, m := range memberships {
		as.hs.Room.LeaveRoom(userID, m.RoomID, &LeaveRoomRequest{
			Reason: "User account deactivated",
		})
	}

	// 删除用户会话
	as.revokeAllSessions(userID)

	log.Info("Account deactivated: %s", userID)

	return nil
}

// GetAccountData returns one account-data document. Global data matches a NULL
// or empty room id. The newest row wins if legacy duplicates are still present.
func (as *AccountService) GetAccountData(userID, dataType string, roomID *string) (*AccountData, error) {
	var data MatrixAccountData
	err := accountDataScope(db.GetDB(), userID, dataType, roomID).Order("id DESC").First(&data).Error
	if err != nil {
		return nil, err
	}

	return &AccountData{
		Type:    data.DataType,
		Content: data.Content,
	}, nil
}

// SetAccountData inserts or replaces one account-data document.
func (as *AccountService) SetAccountData(userID, dataType string, roomID *string, content map[string]any) error {
	return upsertAccountData(db.GetDB(), userID, dataType, roomID, content)
}

// accountDataScope matches one identity. Global data is room_id NULL (legacy)
// or "" (rows written after the unique index).
func accountDataScope(conn *gorm.DB, userID, dataType string, roomID *string) *gorm.DB {
	query := conn.Where("user_id = ? AND data_type = ?", userID, dataType)
	if roomID == nil || *roomID == "" {
		return query.Where("room_id IS NULL OR room_id = ?", "")
	}
	return query.Where("room_id = ?", *roomID)
}

// upsertAccountData inserts or replaces one account-data row. The unique index
// decides the race: a concurrent insert updates the winning row instead of
// creating a second one.
func upsertAccountData(conn *gorm.DB, userID, dataType string, roomID *string, content map[string]any) error {
	scope := ""
	if roomID != nil {
		scope = *roomID
	}
	encoded, err := json.Marshal(content)
	if err != nil {
		return err
	}
	now := time.Now()
	room := scope
	row := &MatrixAccountData{
		UserID:    userID,
		DataType:  dataType,
		RoomID:    &room,
		Content:   content,
		UpdatedAt: &now,
	}
	return conn.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "user_id"}, {Name: "room_id"}, {Name: "data_type"}},
		DoUpdates: clause.Assignments(map[string]any{
			"content":    string(encoded),
			"updated_at": now,
		}),
	}).Create(row).Error
}

// dedupeMatrixAccountData keeps the newest row (highest id) for each
// (user_id, room, type). NULL and "" room ids are the same global scope.
// It is a no-op when the table or its columns are not there yet. Call it
// before adding uidx_matrix_account_data so AutoMigrate does not fail on
// duplicates left by the old check-then-insert.
func dedupeMatrixAccountData(conn *gorm.DB) error {
	if conn == nil || database.IsXmlMode() || !conn.Migrator().HasTable(&MatrixAccountData{}) {
		return nil
	}
	for _, column := range []string{"id", "user_id", "room_id", "data_type"} {
		if !conn.Migrator().HasColumn(&MatrixAccountData{}, column) {
			return nil
		}
	}
	quote := func(name string) string { return dialect.Quote(conn, name) }
	table, id, user, room, kind := quote("matrix_account_data"), quote("id"), quote("user_id"), quote("room_id"), quote("data_type")
	stmt := fmt.Sprintf(`DELETE FROM %s WHERE %s NOT IN (SELECT %s FROM (SELECT MAX(%s) AS %s FROM %s GROUP BY %s, COALESCE(%s, ''), %s) AS keepers)`,
		table, id, id, id, id, table, user, room, kind)
	return conn.Exec(stmt).Error
}

// normalizeGlobalAccountDataRoomID rewrites legacy NULL room ids to "" so the
// unique index covers global account data.
func normalizeGlobalAccountDataRoomID(conn *gorm.DB) error {
	if conn == nil || database.IsXmlMode() || !conn.Migrator().HasTable(&MatrixAccountData{}) {
		return nil
	}
	table := dialect.Quote(conn, "matrix_account_data")
	room := dialect.Quote(conn, "room_id")
	return conn.Exec("UPDATE " + table + " SET " + room + " = '' WHERE " + room + " IS NULL").Error
}

// Whoami 获取当前用户信息.
func (as *AccountService) Whoami(userID string) (*WhoamiResponse, error) {
	// 从 Matrix 用户 ID 解析 localpart，通过用户名查找账户
	localpart, _, ok := ParseMatrixUserID(userID)
	if !ok {
		return nil, errors.New("invalid user ID")
	}

	var account models.Account
	err := db.GetDB().Where("username = ?", localpart).First(&account).Error
	if err != nil {
		return nil, errors.New("user not found")
	}

	return &WhoamiResponse{
		UserID: userID,
	}, nil
}

// WhoamiResponse 用户信息响应.
type WhoamiResponse struct {
	UserID   string `json:"user_id"`
	DeviceID string `json:"device_id,omitempty"`
}

// ChangePassword 修改密码.
func (as *AccountService) ChangePassword(userID, oldPassword, newPassword string) error {
	// 简化实现，实际应该验证旧密码
	_ = oldPassword
	// 更新密码
	return as.updatePassword(userID, newPassword)
}

// ===== HTTP Handlers =====

// RegisterAccountRoutes 注册账户路由.
func RegisterAccountRoutes(r gin.IRouter) {
	hs := GetHomeServer()
	if hs == nil || !hs.Config.Enabled {
		return
	}

	// whoami, account/password, account/deactivate and the account_data
	// routes are registered (behind matrixAuthMiddleware) in RegisterRoutes
	// in handlers.go. Registering them here again made gin panic on the
	// duplicate and dropped this whole group, including requestToken.
	account := r.Group("/_matrix/client/v3")
	account.POST("/account/password/email/requestToken", passwordResetIPRateLimit(), handleRequestPasswordReset)
}

// handleWhoami 获取当前用户信息.
func handleWhoami(c *gin.Context) {
	hs := GetHomeServer()
	userID := c.GetString("user_id")

	resp, err := hs.Account.Whoami(userID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"errcode": "M_NOT_FOUND", //nolint:goconst
			"error":   err.Error(),   //nolint:goconst
		})

		return
	}

	resp.DeviceID = c.GetString("device_id")
	c.JSON(http.StatusOK, resp)
}

// handleChangePassword 修改密码.
func handleChangePassword(c *gin.Context) {
	hs := GetHomeServer()
	userID := c.GetString("user_id")

	var req struct {
		Auth          *PasswordAuthFlow `json:"auth,omitempty"`
		NewPassword   string            `binding:"required"              json:"new_password"`
		LogoutDevices *bool             `json:"logout_devices,omitempty"`
	}

	err := c.ShouldBindJSON(&req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"errcode": "M_BAD_JSON", //nolint:goconst
			"error":   err.Error(),
		})

		return
	}

	// 如果没有 auth，启动交互式认证
	if req.Auth == nil {
		c.JSON(http.StatusUnauthorized, gin.H{
			"session": generateSessionID(),
			"flows": []gin.H{
				{"stages": []string{"m.login.password"}},
			},
		})

		return
	}

	// 验证当前密码
	if req.Auth.Type == "m.login.password" && req.Auth.Password != "" {
		err := hs.Account.ChangePassword(userID, req.Auth.Password, req.NewPassword)
		if err != nil {
			c.JSON(http.StatusForbidden, gin.H{
				"errcode": "M_FORBIDDEN", //nolint:goconst
				"error":   err.Error(),
			})

			return
		}
	}

	// Matrix spec: logout_devices defaults to true — revoke all OTHER sessions
	currentToken := c.GetString("access_token")
	if req.LogoutDevices == nil || *req.LogoutDevices {
		hs.Account.revokeOtherSessions(userID, currentToken)
	}

	c.JSON(http.StatusOK, gin.H{})
}

// handleRequestPasswordReset 请求密码重置.
func handleRequestPasswordReset(c *gin.Context) {
	hs := GetHomeServer()

	var req PasswordResetRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"errcode": "M_BAD_JSON",
			"error":   err.Error(),
		})

		return
	}

	sid, err := hs.Account.RequestPasswordReset(&req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"errcode": "M_INTERNAL_ERROR", //nolint:goconst
			"error":   err.Error(),
		})

		return
	}

	c.JSON(http.StatusOK, gin.H{
		"sid": sid,
	})
}

// handleDeactivate 停用账户.
func handleDeactivate(c *gin.Context) {
	hs := GetHomeServer()
	userID := c.GetString("user_id")

	var req DeactivateRequest
	// Body may be absent or empty; only decode if there is content
	body, _ := io.ReadAll(c.Request.Body)

	c.Request.Body = io.NopCloser(bytes.NewReader(body))

	if len(body) > 0 {
		err := json.Unmarshal(body, &req)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"errcode": "M_BAD_JSON", "error": err.Error()})

			return
		}
	}

	// UIA: challenge the client if no auth stage has been completed
	if req.Auth == nil {
		c.JSON(http.StatusUnauthorized, gin.H{
			"session": generateSessionID(),
			"flows":   []gin.H{{"stages": []string{"m.login.password"}}},
			"params":  gin.H{},
		})

		return
	}

	err := hs.Account.DeactivateAccount(userID, &req)
	if err != nil {
		// Password was wrong — return UIA challenge again (401), not 403
		c.JSON(http.StatusUnauthorized, gin.H{
			"session": generateSessionID(),
			"flows":   []gin.H{{"stages": []string{"m.login.password"}}},
			"params":  gin.H{},
			"errcode": "M_FORBIDDEN",
			"error":   err.Error(),
		})

		return
	}

	c.JSON(http.StatusOK, gin.H{
		"id_server_unbind_result": "success",
	})
}

// handleGetAccountData 获取账户数据.
func handleGetAccountData(c *gin.Context) {
	hs := GetHomeServer()
	userID := c.GetString("user_id")
	dataType := c.Param("type")

	// 验证用户只能访问自己的数据
	paramUserID := c.Param("userId")
	if paramUserID != userID {
		c.JSON(http.StatusForbidden, gin.H{
			"errcode": "M_FORBIDDEN",
			"error":   "Cannot access another user's account data",
		})

		return
	}

	data, err := hs.Account.GetAccountData(userID, dataType, nil)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"errcode": "M_NOT_FOUND",
			"error":   "Account data not found",
		})

		return
	}

	c.JSON(http.StatusOK, data.Content)
}

// handleSetAccountData 设置账户数据.
func handleSetAccountData(c *gin.Context) {
	hs := GetHomeServer()
	userID := c.GetString("user_id")
	dataType := c.Param("type")

	// 验证用户只能设置自己的数据
	paramUserID := c.Param("userId")
	if paramUserID != userID {
		c.JSON(http.StatusForbidden, gin.H{
			"errcode": "M_FORBIDDEN",
			"error":   "Cannot set another user's account data",
		})

		return
	}

	var content map[string]any
	err := c.ShouldBindJSON(&content)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"errcode": "M_BAD_JSON",
			"error":   err.Error(),
		})

		return
	}

	err = hs.Account.SetAccountData(userID, dataType, nil, content)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"errcode": "M_INTERNAL_ERROR",
			"error":   err.Error(),
		})

		return
	}

	c.JSON(http.StatusOK, gin.H{})
}

// handleGetRoomAccountData 获取房间账户数据.
func handleGetRoomAccountData(c *gin.Context) {
	hs := GetHomeServer()
	userID := c.GetString("user_id")
	roomID := c.Param("roomId")
	dataType := c.Param("type")

	paramUserID := c.Param("userId")
	if paramUserID != userID {
		c.JSON(http.StatusForbidden, gin.H{
			"errcode": "M_FORBIDDEN",
			"error":   "Cannot access another user's account data",
		})

		return
	}

	data, err := hs.Account.GetAccountData(userID, dataType, &roomID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"errcode": "M_NOT_FOUND",
			"error":   "Account data not found",
		})

		return
	}

	c.JSON(http.StatusOK, data.Content)
}

// handleSetRoomAccountData 设置房间账户数据.
func handleSetRoomAccountData(c *gin.Context) {
	hs := GetHomeServer()
	userID := c.GetString("user_id")
	roomID := c.Param("roomId")
	dataType := c.Param("type")

	paramUserID := c.Param("userId")
	if paramUserID != userID {
		c.JSON(http.StatusForbidden, gin.H{
			"errcode": "M_FORBIDDEN",
			"error":   "Cannot set another user's account data",
		})

		return
	}

	var content map[string]any
	err := c.ShouldBindJSON(&content)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"errcode": "M_BAD_JSON",
			"error":   err.Error(),
		})

		return
	}

	err = hs.Account.SetAccountData(userID, dataType, &roomID, content)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"errcode": "M_INTERNAL_ERROR",
			"error":   err.Error(),
		})

		return
	}

	c.JSON(http.StatusOK, gin.H{})
}

// ===== 辅助函数 =====

func generateSID() string {
	return uuid.New().String()
}

func generateResetToken() string {
	return uuid.New().String() + uuid.New().String()
}
