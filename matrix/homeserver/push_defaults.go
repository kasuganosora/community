package homeserver

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/kasuganosora/community/db"
	"gorm.io/gorm"
)

const (
	masterPushRuleID = ".m.rule.master"
	invitePushRuleID = ".m.rule.invite_for_me"

	// masterRuleRepairWindow is how close updated_at must stay to created_at
	// for a default .m.rule.master row to be treated as untouched.
	//
	// Historical inserts stored Enabled:false, but GORM dropped that zero
	// value and the column default saved true. Those rows were never edited:
	// created_at and updated_at were set together (two time.Now calls, plus
	// whatever precision the database keeps), so they differ only by the
	// insert itself. A user who later enables the rule goes through Update,
	// which moves updated_at to that later write. Two seconds covers the
	// insert skew and database rounding. It does not cover a later explicit
	// enable, so startup and backfill can keep repairing untouched rows
	// without turning the rule back off after the user enables it.
	masterRuleRepairWindow = 2 * time.Second
)

// PushRuleRevision is the sync clock for push-rule edits that do not leave an
// updated row behind, such as deleting the user's last rule.
type PushRuleRevision struct {
	UserID    string    `gorm:"primaryKey;type:varchar(255)"`
	UpdatedAt time.Time `gorm:"index"`
}

func (PushRuleRevision) TableName() string { return "matrix_push_rule_revisions" }

type pushRuleTemplate struct {
	kind       string
	ruleID     string
	enabled    bool
	conditions func(userID string) any
	actions    any
	pattern    func(userID string) string
	priority   int64
}

// defaultPushRuleTemplates is the Matrix Client-Server spec default ruleset
// (v1.7 through v1.11), highest priority first within each kind.
// .m.rule.master uses an empty action list, which the spec defines as "do not
// notify", and is disabled so it does not mute the account.
func defaultPushRuleTemplates() []pushRuleTemplate {
	notifySoundHighlight := []any{"notify", soundTweak("default"), highlightTweak()}
	notifyHighlight := []any{"notify", highlightTweak()}
	notifySound := []any{"notify", soundTweak("default")}
	var priority int64 = 1000
	next := func() int64 {
		priority--
		return priority + 1
	}
	return []pushRuleTemplate{
		{kind: "override", ruleID: masterPushRuleID, enabled: false, conditions: staticConditions([]PushCondition{}), actions: []any{}, priority: next()},
		{kind: "override", ruleID: ".m.rule.suppress_notices", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "content.msgtype", Pattern: patternPtr("m.notice")},
		}), actions: []any{}, priority: next()},
		{kind: "override", ruleID: invitePushRuleID, enabled: true, conditions: func(userID string) any {
			return []PushCondition{
				{Kind: "event_match", Key: "type", Pattern: patternPtr("m.room.member")},
				{Kind: "event_match", Key: "content.membership", Pattern: patternPtr("invite")},
				{Kind: "event_match", Key: "state_key", Pattern: patternPtr(userID)},
			}
		}, actions: notifySound, priority: next()},
		{kind: "override", ruleID: ".m.rule.member_event", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.room.member")},
		}), actions: []any{}, priority: next()},
		{kind: "override", ruleID: ".m.rule.is_user_mention", enabled: true, conditions: func(userID string) any {
			return []PushCondition{{
				Kind:  "event_property_contains",
				Key:   `content.m\.mentions.user_ids`,
				Value: userID,
			}}
		}, actions: notifySoundHighlight, priority: next()},
		{kind: "override", ruleID: ".m.rule.contains_display_name", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "contains_display_name"},
		}), actions: notifySoundHighlight, priority: next()},
		{kind: "override", ruleID: ".m.rule.is_room_mention", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_property_is", Key: `content.m\.mentions.room`, Value: true},
			{Kind: "sender_notification_permission", Key: "room"},
		}), actions: notifyHighlight, priority: next()},
		{kind: "override", ruleID: ".m.rule.roomnotif", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "content.body", Pattern: patternPtr("@room")},
			{Kind: "sender_notification_permission", Key: "room"},
		}), actions: notifyHighlight, priority: next()},
		{kind: "override", ruleID: ".m.rule.tombstone", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.room.tombstone")},
			{Kind: "event_match", Key: "state_key", Pattern: patternPtr("")},
		}), actions: notifyHighlight, priority: next()},
		{kind: "override", ruleID: ".m.rule.reaction", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.reaction")},
		}), actions: []any{}, priority: next()},
		{kind: "override", ruleID: ".m.rule.room.server_acl", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.room.server_acl")},
			{Kind: "event_match", Key: "state_key", Pattern: patternPtr("")},
		}), actions: []any{}, priority: next()},
		{kind: "override", ruleID: ".m.rule.suppress_edits", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_property_is", Key: `content.m\.relates_to.rel_type`, Value: "m.replace"},
		}), actions: []any{}, priority: next()},
		{kind: "content", ruleID: ".m.rule.contains_user_name", enabled: true, actions: notifySoundHighlight, pattern: pushRuleLocalpart, priority: next()},
		{kind: "underride", ruleID: ".m.rule.call", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.call.invite")},
		}), actions: []any{"notify", soundTweak("ring")}, priority: next()},
		{kind: "underride", ruleID: ".m.rule.encrypted_room_one_to_one", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "room_member_count", Is: "2"},
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.room.encrypted")},
		}), actions: notifySound, priority: next()},
		{kind: "underride", ruleID: ".m.rule.room_one_to_one", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "room_member_count", Is: "2"},
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.room.message")},
		}), actions: notifySound, priority: next()},
		{kind: "underride", ruleID: ".m.rule.message", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.room.message")},
		}), actions: []any{"notify"}, priority: next()},
		{kind: "underride", ruleID: ".m.rule.encrypted", enabled: true, conditions: staticConditions([]PushCondition{
			{Kind: "event_match", Key: "type", Pattern: patternPtr("m.room.encrypted")},
		}), actions: []any{"notify"}, priority: next()},
	}
}

func staticConditions(conditions []PushCondition) func(string) any {
	return func(string) any { return conditions }
}

func soundTweak(sound string) map[string]any {
	return map[string]any{"set_tweak": "sound", "value": sound}
}

func highlightTweak() map[string]any {
	return map[string]any{"set_tweak": "highlight"}
}

// patternPtr keeps an explicit empty pattern in JSON. omitempty drops a
// plain empty string, but tombstone and server ACL rules match state_key "".
func patternPtr(v string) *string { return &v }

func pushRuleLocalpart(userID string) string {
	id := strings.TrimPrefix(userID, "@")
	if i := strings.Index(id, ":"); i >= 0 {
		return id[:i]
	}
	return id
}

func (tmpl pushRuleTemplate) materialize(userID string, now time.Time) (PushRule, error) {
	actions, err := json.Marshal(tmpl.actions)
	if err != nil {
		return PushRule{}, err
	}
	conditions := ""
	if tmpl.conditions != nil {
		encoded, encErr := json.Marshal(tmpl.conditions(userID))
		if encErr != nil {
			return PushRule{}, encErr
		}
		conditions = string(encoded)
	}
	pattern := ""
	if tmpl.pattern != nil {
		pattern = tmpl.pattern(userID)
	}
	return PushRule{
		UserID:        userID,
		Scope:         "global",
		Kind:          tmpl.kind,
		RuleID:        tmpl.ruleID,
		Default:       true,
		Enabled:       tmpl.enabled,
		Conditions:    conditions,
		Actions:       string(actions),
		Pattern:       pattern,
		PriorityClass: tmpl.priority,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, nil
}

// EnsureDefaultRules inserts any spec default push rules the user does not
// already have. Existing rows, including user-edited defaults, are left in
// place. A legacy .m.rule.invite_for_me stored under underride is moved to
// override so it is not created a second time.
func (ps *PushService) EnsureDefaultRules(userID string) (bool, error) {
	if userID == "" || db.GetDB() == nil {
		return false, nil
	}
	var changed bool
	err := db.GetDB().Transaction(func(tx *gorm.DB) error {
		var txErr error
		changed, txErr = ensureDefaultRulesTx(tx, userID)
		return txErr
	})
	return changed, err
}

func ensureDefaultRulesTx(tx *gorm.DB, userID string) (bool, error) {
	repaired, err := repairUntouchedMasterRules(tx, userID)
	if err != nil {
		return false, err
	}
	moved, err := migrateLegacyInviteRule(tx, userID)
	if err != nil {
		return false, err
	}
	var existing []PushRule
	if err = tx.Where("user_id = ? AND scope = ?", userID, "global").Find(&existing).Error; err != nil {
		return false, err
	}
	have := make(map[string]struct{}, len(existing))
	for _, rule := range existing {
		have[rule.Kind+"\x00"+rule.RuleID] = struct{}{}
	}
	inserted := false
	now := time.Now()
	for _, tmpl := range defaultPushRuleTemplates() {
		if _, ok := have[tmpl.kind+"\x00"+tmpl.ruleID]; ok {
			continue
		}
		rule, matErr := tmpl.materialize(userID, now)
		if matErr != nil {
			return false, matErr
		}
		if err = insertPushRule(tx, &rule); err != nil {
			return false, err
		}
		inserted = true
	}
	return repaired || moved || inserted, nil
}

// repairUntouchedMasterRules turns off default .m.rule.master rows that were
// saved enabled only by the old GORM zero-value bug.
//
// A row is repaired only when every one of these holds:
//   - it is the server-default override rule .m.rule.master
//   - enabled is still true
//   - actions and conditions are still the factory value (empty, [], or the
//     historical ["dont_notify"] actions)
//   - updated_at is unset or within masterRuleRepairWindow of created_at
//
// An explicit enable updates updated_at, so that row fails the window and is
// not written back to false on a later restart or backfill. Repair itself
// clears enabled, so the same row no longer matches.
func repairUntouchedMasterRules(conn *gorm.DB, userID string) (bool, error) {
	if conn == nil {
		return false, nil
	}
	query := conn.Where("rule_id = ? AND scope = ? AND kind = ? AND enabled = ?", masterPushRuleID, "global", "override", true)
	if userID != "" {
		query = query.Where("user_id = ?", userID)
	}
	var rows []PushRule
	if err := query.Find(&rows).Error; err != nil {
		return false, err
	}
	repaired := false
	now := time.Now()
	for _, row := range rows {
		if !row.Default || !factoryMasterDefinition(row) || !masterTimestampsUntouched(row.CreatedAt, row.UpdatedAt) {
			continue
		}
		err := conn.Model(&PushRule{}).Where("id = ?", row.ID).Updates(map[string]any{
			"enabled":    false,
			"updated_at": now,
		}).Error
		if err != nil {
			return false, err
		}
		repaired = true
	}
	return repaired, nil
}

func factoryMasterDefinition(rule PushRule) bool {
	return factoryMasterActions(rule.Actions) && factoryMasterConditions(rule.Conditions)
}

func factoryMasterActions(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return true
	}
	var actions []any
	if err := json.Unmarshal([]byte(raw), &actions); err != nil {
		return false
	}
	if len(actions) == 0 {
		return true
	}
	if len(actions) == 1 {
		action, ok := actions[0].(string)
		return ok && action == "dont_notify"
	}
	return false
}

func factoryMasterConditions(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return true
	}
	var conditions []any
	if err := json.Unmarshal([]byte(raw), &conditions); err != nil {
		return false
	}
	return len(conditions) == 0
}

func masterTimestampsUntouched(created, updated time.Time) bool {
	if updated.IsZero() {
		return true
	}
	if created.IsZero() {
		return false
	}
	delta := updated.Sub(created)
	if delta < 0 {
		delta = -delta
	}
	return delta <= masterRuleRepairWindow
}

// migrateLegacyInviteRule moves .m.rule.invite_for_me from underride to
// override. The previous defaults inserted it in the wrong kind. The moved
// row keeps its enabled flag, actions, and conditions. If an override copy
// already exists, the underride copy is removed so the rule id is not returned
// twice.
func migrateLegacyInviteRule(conn *gorm.DB, userID string) (bool, error) {
	var rows []PushRule
	err := conn.Where("user_id = ? AND scope = ? AND rule_id = ?", userID, "global", invitePushRuleID).Find(&rows).Error
	if err != nil {
		return false, err
	}
	hasOverride := false
	underrideIDs := make([]uint64, 0, len(rows))
	for _, row := range rows {
		switch row.Kind {
		case "override":
			hasOverride = true
		case "underride":
			underrideIDs = append(underrideIDs, row.ID)
		}
	}
	if len(underrideIDs) == 0 {
		return false, nil
	}
	if !hasOverride {
		err = conn.Model(&PushRule{}).Where("id = ?", underrideIDs[0]).Update("kind", "override").Error
		if err != nil {
			return false, err
		}
		underrideIDs = underrideIDs[1:]
		hasOverride = true
	}
	if len(underrideIDs) == 0 {
		return true, nil
	}
	err = conn.Where("id IN ?", underrideIDs).Delete(&PushRule{}).Error
	return err == nil, err
}

// insertPushRule writes every column, including Enabled:false. GORM's struct
// Create omits zero values, and a column default of true then stores the
// master rule as enabled.
func insertPushRule(conn *gorm.DB, rule *PushRule) error {
	now := time.Now()
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = now
	}
	if rule.UpdatedAt.IsZero() {
		rule.UpdatedAt = rule.CreatedAt
	}
	return conn.Model(&PushRule{}).Create(map[string]any{
		"UserID":        rule.UserID,
		"Scope":         rule.Scope,
		"Kind":          rule.Kind,
		"RuleID":        rule.RuleID,
		"Default":       rule.Default,
		"Enabled":       rule.Enabled,
		"Conditions":    rule.Conditions,
		"Actions":       rule.Actions,
		"Pattern":       rule.Pattern,
		"PriorityClass": rule.PriorityClass,
		"CreatedAt":     rule.CreatedAt,
		"UpdatedAt":     rule.UpdatedAt,
	}).Error
}

func dropPushRuleEnabledDefault(conn *gorm.DB) error {
	if conn == nil {
		return nil
	}
	switch conn.Dialector.Name() {
	case "postgres", "mysql":
		// Existing databases still have DEFAULT TRUE from the old model tag.
		// New inserts name the column, and this keeps a raw insert from
		// turning the master rule back on.
		return conn.Exec("ALTER TABLE matrix_push_rules ALTER COLUMN enabled DROP DEFAULT").Error
	default:
		return nil
	}
}

func defaultPushRuleRank(kind, ruleID string) int {
	rank := 0
	for _, tmpl := range defaultPushRuleTemplates() {
		if tmpl.kind != kind {
			continue
		}
		if tmpl.ruleID == ruleID {
			return rank
		}
		rank++
	}
	return 10000
}

func pushKindRank(kind string) int {
	switch kind {
	case "override":
		return 0
	case "content":
		return 1
	case "room":
		return 2
	case "sender":
		return 3
	case "underride":
		return 4
	default:
		return 5
	}
}

// pushRuleComesBefore orders rules the way clients evaluate them.
// .m.rule.master is always first. Other user rules come before server-default
// rules in the same kind. Defaults keep the spec order.
func pushRuleComesBefore(a, b PushRule) bool {
	if rankA, rankB := pushKindRank(a.Kind), pushKindRank(b.Kind); rankA != rankB {
		return rankA < rankB
	}
	return pushRuleComesBeforeSameKind(a, b)
}

func pushRuleComesBeforeSameKind(a, b PushRule) bool {
	if a.RuleID == masterPushRuleID && b.RuleID != masterPushRuleID {
		return true
	}
	if b.RuleID == masterPushRuleID && a.RuleID != masterPushRuleID {
		return false
	}
	if a.Default != b.Default {
		return !a.Default
	}
	if a.Default && b.Default {
		if rankA, rankB := defaultPushRuleRank(a.Kind, a.RuleID), defaultPushRuleRank(b.Kind, b.RuleID); rankA != rankB {
			return rankA < rankB
		}
	}
	if a.PriorityClass != b.PriorityClass {
		return a.PriorityClass > b.PriorityClass
	}
	return a.ID < b.ID
}

func sortPushRules(rules []PushRule) {
	sort.SliceStable(rules, func(i, j int) bool {
		return pushRuleComesBefore(rules[i], rules[j])
	})
}

func rulesToResponse(rules []PushRule) *PushRulesResponse {
	ordered := append([]PushRule(nil), rules...)
	sortPushRules(ordered)
	response := &PushRulesResponse{Global: PushRuleset{
		Override:  []PushRuleResponse{},
		Content:   []PushRuleResponse{},
		Room:      []PushRuleResponse{},
		Sender:    []PushRuleResponse{},
		Underride: []PushRuleResponse{},
	}}
	for i := range ordered {
		resp := formatPushRule(&ordered[i])
		switch ordered[i].Kind {
		case "override":
			response.Global.Override = append(response.Global.Override, resp)
		case "content":
			response.Global.Content = append(response.Global.Content, resp)
		case "room":
			response.Global.Room = append(response.Global.Room, resp)
		case "sender":
			response.Global.Sender = append(response.Global.Sender, resp)
		case "underride":
			response.Global.Underride = append(response.Global.Underride, resp)
		}
	}
	return response
}

func formatPushRule(rule *PushRule) PushRuleResponse {
	resp := PushRuleResponse{
		RuleID:  rule.RuleID,
		Default: rule.Default,
		Enabled: rule.Enabled,
		Pattern: rule.Pattern,
		Actions: []any{},
	}
	if rule.Conditions != "" {
		var conditions []PushCondition
		if err := json.Unmarshal([]byte(rule.Conditions), &conditions); err == nil {
			if conditions == nil {
				conditions = []PushCondition{}
			}
			resp.Conditions = &conditions
		}
	}
	if rule.Actions != "" {
		var actions []any
		if err := json.Unmarshal([]byte(rule.Actions), &actions); err == nil && actions != nil {
			resp.Actions = actions
		}
	}
	return resp
}

// interpretPushActions reports whether a matching rule notifies.
// An empty list and dont_notify both consume the event without notifying.
// That is how an enabled .m.rule.master mutes push, including when its actions
// are the spec's empty list rather than ["dont_notify"].
func interpretPushActions(raw string) (bool, []PushAction) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return false, nil
	}
	var items []any
	if err := json.Unmarshal([]byte(raw), &items); err != nil || len(items) == 0 {
		return false, nil
	}
	notify := false
	actions := make([]PushAction, 0, len(items))
	for _, item := range items {
		switch value := item.(type) {
		case string:
			if value == "dont_notify" {
				return false, nil
			}
			if value == "notify" {
				notify = true
			}
			actions = append(actions, PushAction{Action: value})
		case map[string]any:
			actions = append(actions, PushAction{Action: "set_tweak", Tweak: value})
		}
	}
	if !notify {
		return false, nil
	}
	return true, actions
}

func touchPushRuleRevision(conn *gorm.DB, userID string) error {
	if conn == nil || userID == "" {
		return nil
	}
	err := upsertPushRuleRevision(conn, userID)
	if err == nil || !isMissingTable(err) {
		return err
	}
	if migrateErr := conn.AutoMigrate(&PushRuleRevision{}); migrateErr != nil {
		return migrateErr
	}
	return upsertPushRuleRevision(conn, userID)
}

func upsertPushRuleRevision(conn *gorm.DB, userID string) error {
	now := time.Now()
	var rev PushRuleRevision
	err := conn.Where("user_id = ?", userID).First(&rev).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return conn.Create(&PushRuleRevision{UserID: userID, UpdatedAt: now}).Error
	}
	if err != nil {
		return err
	}
	return conn.Model(&PushRuleRevision{}).Where("user_id = ?", userID).Update("updated_at", now).Error
}

func isMissingTable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "doesn't exist") || strings.Contains(msg, "does not exist") || strings.Contains(msg, "42p01")
}

func bumpPushRuleTimestamps(conn *gorm.DB, userID, scope string) error {
	if conn == nil {
		return nil
	}
	return conn.Model(&PushRule{}).Where("user_id = ? AND scope = ?", userID, scope).UpdateColumn("updated_at", time.Now()).Error
}
