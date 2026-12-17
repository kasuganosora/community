package homeserver

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/kasuganosora/community/activitypub"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/log"
)

// ===== Push Gateway / Notifications 实现 =====

// Pusher 推送器配置.
type Pusher struct {
	ID                uint64         `gorm:"primaryKey;autoIncrement"         json:"-"`
	UserID            string         `gorm:"index;type:varchar(255);not null" json:"-"`
	Pushkey           string         `gorm:"type:varchar(512);not null"       json:"pushkey"` // 设备推送令牌
	Kind              string         `gorm:"type:varchar(32);not null"        json:"kind"`    // http, email
	AppID             string         `gorm:"type:varchar(128);not null"       json:"app_id"`  // 应用 ID
	AppDisplayName    string         `gorm:"type:varchar(128)"                json:"app_display_name"`
	DeviceDisplayName string         `gorm:"type:varchar(128)"                json:"device_display_name"`
	ProfileTag        string         `gorm:"type:varchar(32)"                 json:"profile_tag,omitempty"`
	Lang              string         `gorm:"type:varchar(16)"                 json:"lang"`
	Data              map[string]any `gorm:"type:text;serializer:json"        json:"data"`
	DeviceID          string         `gorm:"type:varchar(255);index"          json:"-"`
	Enabled           bool           `gorm:"default:true"                     json:"-"`
	CreatedAt         time.Time      `json:"-"`
	UpdatedAt         time.Time      `json:"-"`
}

func (Pusher) TableName() string {
	return "matrix_pushers"
}

// PusherData 推送器数据.
type PusherData struct {
	URL    string `json:"url,omitempty"`
	Format string `json:"format,omitempty"` // event_id_only, full
	Brand  string `json:"brand,omitempty"`
}

// PushRule 推送规则.
type PushRule struct {
	ID      uint64 `gorm:"primaryKey;autoIncrement"         json:"-"`
	UserID  string `gorm:"index;type:varchar(255);not null" json:"-"`
	Scope   string `gorm:"index;type:varchar(16);not null"  json:"-"` // global, device
	Kind    string `gorm:"index;type:varchar(32);not null"  json:"-"` // override, content, room, sender, underride
	RuleID  string `gorm:"type:varchar(128);not null"       json:"rule_id"`
	Default bool   `gorm:"default:false" json:"default"`
	// Enabled has no database default. GORM treats false as a zero value and,
	// with default:true, omitted it on insert so the column default stored
	// true. That enabled .m.rule.master and muted every client. insertPushRule
	// writes the column explicitly so false survives on SQLite and PostgreSQL.
	Enabled       bool      `json:"enabled"`
	Conditions    string    `gorm:"type:text"                        json:"-"` // JSON
	Actions       string    `gorm:"type:text"                        json:"-"` // JSON
	Pattern       string    `gorm:"type:varchar(255)"                json:"pattern,omitempty"`
	PriorityClass int64     `json:"-"`
	CreatedAt     time.Time `json:"-"`
	UpdatedAt     time.Time `json:"-"`
}

func (PushRule) TableName() string {
	return "matrix_push_rules"
}

// PushCondition is one Matrix push condition.
// Value is a string or bool for event_property_is and event_property_contains.
type PushCondition struct {
	Kind    string  `json:"kind"`
	Key     string  `json:"key,omitempty"`
	Pattern *string `json:"pattern,omitempty"`
	Is      string  `json:"is,omitempty"`
	Value   any     `json:"value,omitempty"`
}

// PushAction 推送动作.
type PushAction struct {
	Action string         `json:"action"` // notify, dont_notify, coalesce, set_tweak
	Tweak  map[string]any `json:"tweak,omitempty"`
}

// PushNotification 推送通知.
type PushNotification struct {
	Notification PushNotificationData `json:"notification"`
}

// PushNotificationData 通知数据.
type PushNotificationData struct {
	EventID           string         `json:"event_id"`
	RoomID            string         `json:"room_id"`
	Type              string         `json:"type"`
	Sender            string         `json:"sender"`
	SenderDisplayName string         `json:"sender_display_name,omitempty"`
	RoomName          string         `json:"room_name,omitempty"`
	RoomAlias         string         `json:"room_alias,omitempty"`
	Content           map[string]any `json:"content,omitempty"`
	Unread            int            `json:"unread,omitempty"`
	Counts            *PushCounts    `json:"counts,omitempty"`
	Devices           []PushDevice   `json:"devices,omitempty"`
}

// PushCounts 未读计数.
type PushCounts struct {
	Unread      int `json:"unread,omitempty"`
	MissedCalls int `json:"missed_calls,omitempty"`
}

// PushDevice 目标设备.
type PushDevice struct {
	AppID     string           `json:"app_id"`
	Pushkey   string           `json:"pushkey"`
	PushkeyTs int64            `json:"pushkey_ts,omitempty"`
	Data      PusherData       `json:"data"`
	Tweaks    []map[string]any `json:"tweaks,omitempty"`
}

// PushRulesResponse 推送规则响应.
type PushRulesResponse struct {
	Global PushRuleset `json:"global"`
}

// PushRuleset 规则集.
type PushRuleset struct {
	Override  []PushRuleResponse `json:"override"`
	Content   []PushRuleResponse `json:"content"`
	Room      []PushRuleResponse `json:"room"`
	Sender    []PushRuleResponse `json:"sender"`
	Underride []PushRuleResponse `json:"underride"`
}

// PushRuleResponse is one push rule in the client API.
// Conditions is a pointer so an empty list is sent as [] for .m.rule.master,
// while rules that have no conditions omit the field.
type PushRuleResponse struct {
	RuleID     string           `json:"rule_id"`
	Default    bool             `json:"default"`
	Enabled    bool             `json:"enabled"`
	Conditions *[]PushCondition `json:"conditions,omitempty"`
	Actions    []any            `json:"actions"`
	Pattern    string           `json:"pattern,omitempty"`
}

// PushService 推送服务.
type PushService struct {
	hs     *HomeServer
	client *http.Client
}

// NewPushService 创建推送服务.
func NewPushService(hs *HomeServer) *PushService {
	return &PushService{
		hs: hs,
		// SSRF-safe transport: every resolved address is checked at dial
		// time. Redirects are not followed.
		client: &http.Client{
			Timeout:   10 * time.Second,
			Transport: activitypub.NewSafeRoundTripper(nil, 10*time.Second),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// GetPushers 获取用户的所有推送器.
func (ps *PushService) GetPushers(userID string) ([]Pusher, error) {
	var pushers []Pusher
	err := db.GetDB().Where("user_id = ? AND enabled = ?", userID, true).Find(&pushers).Error
	if err != nil {
		return nil, err
	}

	return pushers, nil
}

// SetPusher 设置推送器（创建或更新）.
func (ps *PushService) SetPusher(userID string, pusher *Pusher) error {
	// 检查是否已存在
	var existing Pusher

	result := db.GetDB().Where("user_id = ? AND pushkey = ? AND app_id = ?", userID, pusher.Pushkey, pusher.AppID).First(&existing)

	pusher.UserID = userID
	if result.Error == nil {
		// 更新
		existing.AppDisplayName = pusher.AppDisplayName
		existing.DeviceDisplayName = pusher.DeviceDisplayName
		existing.ProfileTag = pusher.ProfileTag
		existing.Lang = pusher.Lang
		existing.Data = pusher.Data
		existing.Enabled = true
		existing.UpdatedAt = time.Now()

		return db.GetDB().Save(&existing).Error
	}

	// 创建
	pusher.CreatedAt = time.Now()
	pusher.UpdatedAt = time.Now()

	return db.GetDB().Create(pusher).Error
}

// RemovePusher 删除推送器.
func (ps *PushService) RemovePusher(userID, pushkey, appID string) error {
	return db.GetDB().Where("user_id = ? AND pushkey = ? AND app_id = ?", userID, pushkey, appID).
		Delete(&Pusher{}).Error
}

// GetPushRules returns the user's global push rules, backfilling any spec
// defaults that are missing.
func (ps *PushService) GetPushRules(userID string) (*PushRulesResponse, error) {
	if _, err := ps.EnsureDefaultRules(userID); err != nil {
		return nil, err
	}
	var rules []PushRule
	if err := db.GetDB().Where("user_id = ? AND scope = ?", userID, "global").Find(&rules).Error; err != nil {
		return nil, err
	}
	return rulesToResponse(rules), nil
}

// ruleToResponse converts a stored rule to the client representation.
func (ps *PushService) ruleToResponse(rule *PushRule) PushRuleResponse {
	return formatPushRule(rule)
}

// SetPushRule 设置推送规则.
func (ps *PushService) SetPushRule(userID, scope, kind, ruleID string, rule *PushRule) error {
	rule.UserID = userID
	rule.Scope = scope
	rule.Kind = kind
	rule.RuleID = ruleID
	rule.UpdatedAt = time.Now()

	// 检查是否已存在
	var existing PushRule

	result := db.GetDB().Where("user_id = ? AND scope = ? AND kind = ? AND rule_id = ?", userID, scope, kind, ruleID).First(&existing)

	if result.Error == nil {
		// Preserve the caller's Enabled value. HTTP PUT /pushrules passes the
		// row's current value so an update does not force the rule on.
		existing.Enabled = rule.Enabled
		existing.Conditions = rule.Conditions
		existing.Actions = rule.Actions
		existing.Pattern = rule.Pattern
		existing.UpdatedAt = time.Now()

		return db.GetDB().Save(&existing).Error
	}

	rule.CreatedAt = time.Now()
	rule.UpdatedAt = rule.CreatedAt
	return insertPushRule(db.GetDB(), rule)
}

// DeletePushRule removes one push rule and advances the sync clock so the
// deletion shows up in /sync and sliding sync even when no row remains.
func (ps *PushService) DeletePushRule(userID, scope, kind, ruleID string) error {
	conn := db.GetDB()
	if _, err := repairUntouchedMasterRules(conn, userID); err != nil {
		return err
	}
	res := conn.Where("user_id = ? AND scope = ? AND kind = ? AND rule_id = ?", userID, scope, kind, ruleID).Delete(&PushRule{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return nil
	}
	if err := bumpPushRuleTimestamps(conn, userID, scope); err != nil {
		return err
	}
	return touchPushRuleRevision(conn, userID)
}

// NotifyEvent 评估事件并发送推送通知.
func (ps *PushService) NotifyEvent(event *MatrixEvent, room *MatrixRoom) {
	// 获取房间中的所有成员
	var members []MatrixRoomMember

	db.GetDB().Where("room_id = ? AND membership = ?", event.RoomID, MembershipJoin).Find(&members)

	for _, member := range members {
		// 不通知发送者自己
		if member.UserID == event.Sender {
			continue
		}

		// 评估规则
		shouldNotify, actions := ps.evaluateRules(member.UserID, event, room)
		if !shouldNotify {
			continue
		}

		// 发送推送
		ps.sendPush(member.UserID, event, room, actions)
	}
}

// evaluateRules returns the actions of the first matching enabled rule.
// Kinds and defaults use the same order as the client ruleset. An empty
// action list does not notify, matching an enabled .m.rule.master.
func (ps *PushService) evaluateRules(userID string, event *MatrixEvent, room *MatrixRoom) (bool, []PushAction) {
	var rules []PushRule
	db.GetDB().Where("user_id = ? AND scope = ? AND enabled = ?", userID, "global", true).Find(&rules)
	sortPushRules(rules)

	for i := range rules {
		if !ps.matchesRule(&rules[i], event, room, userID) {
			continue
		}
		return interpretPushActions(rules[i].Actions)
	}
	return false, nil
}

// matchesRule 检查事件是否匹配规则.
func (ps *PushService) matchesRule(rule *PushRule, event *MatrixEvent, room *MatrixRoom, userID string) bool {
	// 如果是内容规则，检查模式
	if rule.Kind == "content" && rule.Pattern != "" {
		if body, ok := event.Content["body"].(string); ok {
			if strings.Contains(body, rule.Pattern) {
				return true
			}
		}
	}

	// 如果是房间规则，检查房间 ID
	if rule.Kind == "room" {
		return rule.RuleID == event.RoomID
	}

	// 如果是发送者规则，检查发送者
	if rule.Kind == "sender" {
		return rule.RuleID == event.Sender
	}

	if rule.Conditions == "" {
		return false
	}

	var conditions []PushCondition
	if err := json.Unmarshal([]byte(rule.Conditions), &conditions); err != nil {
		return false
	}
	// An empty condition list matches every event. The spec master rule uses
	// that to mute the account when it is enabled. A blank column does not:
	// older rows left it empty because they had no conditions to store.
	if len(conditions) == 0 {
		return rule.Kind == "override" || rule.Kind == "underride"
	}

	for _, cond := range conditions {
		if !ps.matchesCondition(&cond, event, room, userID) {
			return false
		}
	}

	return true
}

// matchesCondition 检查条件是否匹配.
func (ps *PushService) matchesCondition(cond *PushCondition, event *MatrixEvent, room *MatrixRoom, userID string) bool { //nolint:unparam // param reserved for future use
	switch cond.Kind {
	case "event_match":
		pattern := ""
		if cond.Pattern != nil {
			pattern = *cond.Pattern
		}
		return ps.matchEventField(event, cond.Key, pattern)
	case "contains_display_name":
		// 检查消息体是否包含用户的显示名称
		if body, ok := event.Content["body"].(string); ok {
			// 获取用户的显示名称
			var member MatrixRoomMember

			db.GetDB().Where("room_id = ? AND user_id = ?", event.RoomID, userID).First(&member)

			if member.DisplayName != nil && *member.DisplayName != "" {
				return strings.Contains(body, *member.DisplayName)
			}
			// 如果没有显示名称，使用用户 ID 的用户名部分
			parts := strings.Split(userID, ":")
			if len(parts) > 0 {
				username := strings.TrimPrefix(parts[0], "@")

				return strings.Contains(body, username)
			}
		}

		return false
	case "room_member_count":
		// 检查房间成员数
		var count int64

		db.GetDB().Model(&MatrixRoomMember{}).Where("room_id = ? AND membership = ?", event.RoomID, MembershipJoin).Count(&count)

		// 简单解析：只处理 "2" 这样的数字
		if cond.Is == strconv.FormatInt(count, 10) {
			return true
		}

		return false
	}

	return false
}

// matchEventField 匹配事件字段.
func (ps *PushService) matchEventField(event *MatrixEvent, key, pattern string) bool {
	var value string

	switch key {
	case "type": //nolint:goconst
		value = string(event.EventType)
	case "sender":
		value = event.Sender
	case "room_id": //nolint:goconst
		value = event.RoomID
	default:
		// 尝试从 content 获取
		if field, ok := strings.CutPrefix(key, "content."); ok {
			if v, ok := event.Content[field].(string); ok {
				value = v
			}
		}
	}

	return value == pattern
}

// sendPush 发送推送通知.
func (ps *PushService) sendPush(userID string, event *MatrixEvent, room *MatrixRoom, actions []PushAction) { //nolint:unparam // param reserved for future use
	// 获取用户的推送器
	pushers, err := ps.GetPushers(userID)
	if err != nil || len(pushers) == 0 {
		return
	}

	// 构建通知
	notification := ps.buildNotification(userID, event, room, pushers)

	// 发送到每个推送器
	for _, pusher := range pushers {
		if pusher.Kind != "http" {
			continue
		}

		// 解析推送器数据
		url, _ := pusher.Data["url"].(string)
		if url == "" {
			continue
		}

		// 发送 HTTP 请求
		go ps.sendPushRequest(url, notification)
	}
}

// buildNotification 构建推送通知.
func (ps *PushService) buildNotification(userID string, event *MatrixEvent, room *MatrixRoom, pushers []Pusher) *PushNotification {
	// 获取发送者的显示名称
	var senderMember MatrixRoomMember

	db.GetDB().Where("room_id = ? AND user_id = ?", event.RoomID, event.Sender).First(&senderMember)

	senderDisplayName := event.Sender
	if senderMember.DisplayName != nil && *senderMember.DisplayName != "" {
		senderDisplayName = *senderMember.DisplayName
	}

	// 获取房间名称
	roomName := event.RoomID
	if room != nil && room.Name != nil && *room.Name != "" {
		roomName = *room.Name
	}

	// 构建设备列表
	devices := make([]PushDevice, 0, len(pushers))

	for _, pusher := range pushers {
		var data PusherData
		if pusher.Data != nil {
			data.URL, _ = pusher.Data["url"].(string)
			data.Format, _ = pusher.Data["format"].(string)
			data.Brand, _ = pusher.Data["brand"].(string)
		}

		devices = append(devices, PushDevice{
			AppID:     pusher.AppID,
			Pushkey:   pusher.Pushkey,
			PushkeyTs: pusher.UpdatedAt.Unix(),
			Data:      data,
		})
	}

	// 获取未读计数
	var unreadCount int64

	db.GetDB().Model(&MatrixReceipt{}).
		Where("room_id = ? AND user_id = ? AND receipt_type = ?", event.RoomID, userID, "m.read").
		Count(&unreadCount)

	return &PushNotification{
		Notification: PushNotificationData{
			EventID:           event.EventID,
			RoomID:            event.RoomID,
			Type:              string(event.EventType),
			Sender:            event.Sender,
			SenderDisplayName: senderDisplayName,
			RoomName:          roomName,
			Content:           event.Content,
			Counts: &PushCounts{
				Unread: int(unreadCount),
			},
			Devices: devices,
		},
	}
}

// sendPushRequest 发送推送请求.
func (ps *PushService) sendPushRequest(url string, notification *PushNotification) {
	data, err := json.Marshal(notification)
	if err != nil {
		return
	}

	pushReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		log.Error("Failed to create push request: %v", err)

		return
	}
	pushReq.Header.Set("Content-Type", "application/json")
	resp, err := ps.client.Do(pushReq)
	if err != nil {
		log.Error("Failed to send push notification: %v", err)

		return
	}

	defer func() {
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			log.Warn("Failed to drain push response body: %v", err)
		}

		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		log.Error("Push gateway returned error: %d", resp.StatusCode)
	}
}

// ===== HTTP Handlers =====

// RegisterPushRoutes 注册推送 API 路由.
func RegisterPushRoutes(r gin.IRouter) {
	// 推送路由已在 handlers.go 中定义，这里不需要重复
	// 这个函数只是为了保持 API 一致性
}
