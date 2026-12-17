package homeserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/db/database"
	"github.com/kasuganosora/community/tests/pgtest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestDefaultPushRulesMatchSpecAndMasterStaysDisabled(t *testing.T) {
	hs := createTestHomeServer(t)
	hs.Push = NewPushService(hs)
	user := "@alice:example.com"
	rules := mustPushRules(t, hs, user)

	require.Equal(t, []string{
		".m.rule.master",
		".m.rule.suppress_notices",
		".m.rule.invite_for_me",
		".m.rule.member_event",
		".m.rule.is_user_mention",
		".m.rule.contains_display_name",
		".m.rule.is_room_mention",
		".m.rule.roomnotif",
		".m.rule.tombstone",
		".m.rule.reaction",
		".m.rule.room.server_acl",
		".m.rule.suppress_edits",
	}, ruleIDs(rules.Global.Override))
	require.Equal(t, []string{".m.rule.contains_user_name"}, ruleIDs(rules.Global.Content))
	require.Empty(t, rules.Global.Room)
	require.Empty(t, rules.Global.Sender)
	require.Equal(t, []string{
		".m.rule.call",
		".m.rule.encrypted_room_one_to_one",
		".m.rule.room_one_to_one",
		".m.rule.message",
		".m.rule.encrypted",
	}, ruleIDs(rules.Global.Underride))

	encoded := pushRulesJSON(t, rules)
	global := encoded["global"].(map[string]any)
	master := findRuleJSON(t, global["override"].([]any), ".m.rule.master")
	require.Equal(t, false, master["enabled"])
	require.Equal(t, true, master["default"])
	require.Empty(t, master["conditions"].([]any))
	require.Empty(t, master["actions"].([]any))

	mention := findRuleJSON(t, global["override"].([]any), ".m.rule.is_user_mention")
	require.Equal(t, user, mention["conditions"].([]any)[0].(map[string]any)["value"])
	roomMention := findRuleJSON(t, global["override"].([]any), ".m.rule.is_room_mention")
	require.Equal(t, true, roomMention["conditions"].([]any)[0].(map[string]any)["value"])
	tombstone := findRuleJSON(t, global["override"].([]any), ".m.rule.tombstone")
	require.Equal(t, "", tombstone["conditions"].([]any)[1].(map[string]any)["pattern"])
	acl := findRuleJSON(t, global["override"].([]any), ".m.rule.room.server_acl")
	require.Equal(t, "", acl["conditions"].([]any)[1].(map[string]any)["pattern"])

	content := findRuleJSON(t, global["content"].([]any), ".m.rule.contains_user_name")
	require.Equal(t, "alice", content["pattern"])
	require.Equal(t, true, content["enabled"])
	message := findRuleJSON(t, global["underride"].([]any), ".m.rule.message")
	require.Equal(t, []any{"notify"}, message["actions"])
	oneToOne := findRuleJSON(t, global["underride"].([]any), ".m.rule.room_one_to_one")
	require.Equal(t, "2", oneToOne["conditions"].([]any)[0].(map[string]any)["is"])
	encrypted := findRuleJSON(t, global["underride"].([]any), ".m.rule.encrypted_room_one_to_one")
	require.Equal(t, "m.room.encrypted", encrypted["conditions"].([]any)[1].(map[string]any)["pattern"])
	call := findRuleJSON(t, global["underride"].([]any), ".m.rule.call")
	require.Equal(t, "ring", call["actions"].([]any)[1].(map[string]any)["value"])

	for _, list := range [][]PushRuleResponse{rules.Global.Override, rules.Global.Content, rules.Global.Underride} {
		for _, rule := range list {
			require.True(t, rule.Default)
			if rule.RuleID == masterPushRuleID {
				require.False(t, rule.Enabled)
				continue
			}
			require.True(t, rule.Enabled)
		}
	}

	var stored PushRule
	require.NoError(t, db.GetDB().Where("user_id = ? AND rule_id = ?", user, masterPushRuleID).First(&stored).Error)
	require.False(t, stored.Enabled, "master rule must be stored disabled")

	again := mustPushRules(t, hs, user)
	require.Equal(t, ruleIDs(rules.Global.Override), ruleIDs(again.Global.Override))
	var count int64
	require.NoError(t, db.GetDB().Model(&PushRule{}).Where("user_id = ?", user).Count(&count).Error)
	require.Equal(t, int64(18), count)

	require.NoError(t, hs.Push.SetPushRule(user, "global", "override", "custom.highlight", &PushRule{Enabled: true, Actions: `["notify"]`, Conditions: "[]"}))
	require.NoError(t, hs.Push.SetPushRule(user, "global", "content", "custom.word", &PushRule{Enabled: true, Actions: `["notify"]`, Pattern: "tea"}))
	require.NoError(t, hs.Push.SetPushRule(user, "global", "underride", "custom.low", &PushRule{Enabled: true, Actions: `["notify"]`, Conditions: "[]"}))
	withUserRules := mustPushRules(t, hs, user)
	require.Equal(t, []string{masterPushRuleID, "custom.highlight", ".m.rule.suppress_notices"}, ruleIDs(withUserRules.Global.Override)[:3])
	require.Equal(t, []string{"custom.word", ".m.rule.contains_user_name"}, ruleIDs(withUserRules.Global.Content))
	require.Equal(t, "custom.low", withUserRules.Global.Underride[0].RuleID)
	require.Equal(t, ".m.rule.call", withUserRules.Global.Underride[1].RuleID)
}

func TestMasterEnabledFalseOverridesColumnDefault(t *testing.T) {
	// Own database: the legacy table replaces matrix_push_rules, and the
	// shared in-memory database used by other tests must keep its schema.
	dsn := fmt.Sprintf("file:pushlegacy_%d?mode=memory&cache=shared&_busy_timeout=5000", time.Now().UnixNano())
	conn, err := pgtest.GormOpen(t, sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	database.DB = conn
	hs := &HomeServer{Config: &HSConfig{ServerName: "example.com"}}
	hs.Push = NewPushService(hs)
	switch conn.Dialector.Name() {
	case "postgres":
		require.NoError(t, conn.AutoMigrate(&PushRule{}))
		require.NoError(t, conn.Exec("ALTER TABLE matrix_push_rules ALTER COLUMN enabled SET DEFAULT true").Error)
	default:
		require.NoError(t, conn.Exec(`CREATE TABLE matrix_push_rules (
			id integer PRIMARY KEY AUTOINCREMENT,
			user_id varchar(255) NOT NULL,
			scope varchar(16) NOT NULL,
			kind varchar(32) NOT NULL,
			rule_id varchar(128) NOT NULL,
			"default" numeric DEFAULT 0,
			enabled numeric DEFAULT 1,
			conditions text,
			actions text,
			pattern varchar(255),
			priority_class integer,
			created_at datetime,
			updated_at datetime
		)`).Error)
	}
	user := "@alice:example.com"
	_, err = hs.Push.EnsureDefaultRules(user)
	require.NoError(t, err)
	var master PushRule
	require.NoError(t, conn.Where("user_id = ? AND rule_id = ?", user, masterPushRuleID).First(&master).Error)
	require.False(t, master.Enabled)
}

func TestBackfillPreservesCustomRulesAndMovesInvite(t *testing.T) {
	hs := createTestHomeServer(t)
	hs.Push = NewPushService(hs)
	user := "@bob:example.com"
	created := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	seedPushRule(t, PushRule{
		UserID: user, Scope: "global", Kind: "override", RuleID: masterPushRuleID,
		Default: true, Enabled: true, Actions: `["dont_notify"]`, CreatedAt: created, UpdatedAt: created,
	})
	seedPushRule(t, PushRule{
		UserID: user, Scope: "global", Kind: "override", RuleID: ".m.rule.suppress_notices",
		Default: true, Enabled: false, Actions: `["dont_notify"]`,
		Conditions: `[{"kind":"event_match","key":"content.msgtype","pattern":"m.notice"}]`,
		CreatedAt:  created, UpdatedAt: created.Add(time.Minute),
	})
	seedPushRule(t, PushRule{
		UserID: user, Scope: "global", Kind: "underride", RuleID: invitePushRuleID,
		Default: true, Enabled: false, Actions: `["dont_notify"]`,
		Conditions: `[{"kind":"event_match","key":"type","pattern":"m.room.member"}]`,
		CreatedAt:  created, UpdatedAt: created.Add(time.Minute),
	})
	seedPushRule(t, PushRule{
		UserID: user, Scope: "global", Kind: "override", RuleID: ".m.rule.contains_display_name",
		Default: true, Enabled: true, Actions: `["notify"]`, CreatedAt: created, UpdatedAt: created,
	})
	seedPushRule(t, PushRule{
		UserID: user, Scope: "global", Kind: "override", RuleID: ".m.rule.roomnotif",
		Default: true, Enabled: true, Actions: `["dont_notify"]`,
		Conditions: `[{"kind":"event_match","key":"content.body","pattern":"@room"}]`,
		CreatedAt:  created, UpdatedAt: created.Add(time.Minute),
	})
	seedPushRule(t, PushRule{
		UserID: user, Scope: "global", Kind: "room", RuleID: "!room:example.com",
		Default: false, Enabled: true, Actions: `["dont_notify"]`, CreatedAt: created, UpdatedAt: created,
	})

	changed, err := hs.Push.EnsureDefaultRules(user)
	require.NoError(t, err)
	require.True(t, changed)
	rules := mustPushRules(t, hs, user)

	master := findResponse(t, rules.Global.Override, masterPushRuleID)
	require.False(t, master.Enabled)
	notices := findResponse(t, rules.Global.Override, ".m.rule.suppress_notices")
	require.False(t, notices.Enabled)
	roomNotif := findResponse(t, rules.Global.Override, ".m.rule.roomnotif")
	require.Equal(t, []any{"dont_notify"}, roomNotif.Actions)
	invite := findResponse(t, rules.Global.Override, invitePushRuleID)
	require.False(t, invite.Enabled)
	require.Equal(t, []any{"dont_notify"}, invite.Actions)
	require.Nil(t, findResponseOptional(rules.Global.Underride, invitePushRuleID))
	require.NotNil(t, findResponseOptional(rules.Global.Room, "!room:example.com"))
	require.NotNil(t, findResponseOptional(rules.Global.Underride, ".m.rule.message"))
	require.NotNil(t, findResponseOptional(rules.Global.Override, ".m.rule.is_user_mention"))
	require.NotNil(t, findResponseOptional(rules.Global.Content, ".m.rule.contains_user_name"))
	require.Equal(t, masterPushRuleID, rules.Global.Override[0].RuleID)

	var count int64
	require.NoError(t, db.GetDB().Model(&PushRule{}).Where("user_id = ?", user).Count(&count).Error)
	changed, err = hs.Push.EnsureDefaultRules(user)
	require.NoError(t, err)
	require.False(t, changed)
	var again int64
	require.NoError(t, db.GetDB().Model(&PushRule{}).Where("user_id = ?", user).Count(&again).Error)
	require.Equal(t, count, again)
	require.Equal(t, int64(19), count)
}

func TestRepairMasterLeavesExplicitEnableAlone(t *testing.T) {
	hs := createTestHomeServer(t)
	conn := db.GetDB()
	created := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Millisecond)
	untouchedUser := "@untouched:example.com"
	explicitUser := "@explicit:example.com"
	seedPushRule(t, PushRule{
		UserID: untouchedUser, Scope: "global", Kind: "override", RuleID: masterPushRuleID,
		Default: true, Enabled: true, Actions: `["dont_notify"]`, Conditions: "[]",
		CreatedAt: created, UpdatedAt: created.Add(time.Millisecond),
	})
	seedPushRule(t, PushRule{
		UserID: explicitUser, Scope: "global", Kind: "override", RuleID: masterPushRuleID,
		Default: true, Enabled: true, Actions: `["dont_notify"]`, Conditions: "[]",
		CreatedAt: created, UpdatedAt: created.Add(time.Hour),
	})

	repaired, err := repairUntouchedMasterRules(conn, "")
	require.NoError(t, err)
	require.True(t, repaired)
	require.False(t, loadMasterEnabled(t, untouchedUser))
	require.True(t, loadMasterEnabled(t, explicitUser))

	repaired, err = repairUntouchedMasterRules(conn, "")
	require.NoError(t, err)
	require.False(t, repaired)
	require.False(t, loadMasterEnabled(t, untouchedUser))
	require.True(t, loadMasterEnabled(t, explicitUser))

	hs.Push = NewPushService(hs)
	_, err = hs.Push.EnsureDefaultRules(explicitUser)
	require.NoError(t, err)
	require.True(t, loadMasterEnabled(t, explicitUser))
}

func TestEnabledMasterSuppressesAndDisabledMasterDoesNot(t *testing.T) {
	hs := createTestHomeServer(t)
	hs.Push = NewPushService(hs)
	user := "@alice:example.com"
	mustPushRules(t, hs, user)
	event := &MatrixEvent{EventType: "m.room.message", Sender: "@bob:example.com", RoomID: "!r:example.com", Content: map[string]any{"msgtype": "m.text", "body": "hello"}}
	notify, _ := hs.Push.evaluateRules(user, event, nil)
	require.True(t, notify)

	require.NoError(t, db.GetDB().Model(&PushRule{}).
		Where("user_id = ? AND rule_id = ?", user, masterPushRuleID).
		Updates(map[string]any{"enabled": true, "actions": "[]", "conditions": "[]"}).Error)
	notify, _ = hs.Push.evaluateRules(user, event, nil)
	require.False(t, notify)
}

func TestPushRuleWritesRejectMissingRulesAndPreserveEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupMinimalTestDB(t)
	hs := fullHS("example.com")
	restore := resetGlobalHS(hs)
	defer restore()
	user := "@alice:example.com"
	router := gin.New()
	asUser := func(c *gin.Context) { c.Set("user_id", user) }
	router.PUT("/pushrules/:scope/:kind/:ruleId", func(c *gin.Context) { asUser(c); handleSetPushRule(c) })
	router.PUT("/pushrules/:scope/:kind/:ruleId/actions", func(c *gin.Context) { asUser(c); handleSetPushRuleActions(c) })
	router.PUT("/pushrules/:scope/:kind/:ruleId/enabled", func(c *gin.Context) { asUser(c); handleSetPushRuleEnabled(c) })

	status, body := putPushRule(t, router, "/pushrules/global/override/.m.rule.missing/actions", `{"actions":["dont_notify"]}`)
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, "M_NOT_FOUND", body["errcode"])
	status, body = putPushRule(t, router, "/pushrules/global/override/.m.rule.missing/enabled", `{"enabled":false}`)
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, "M_NOT_FOUND", body["errcode"])

	status, body = putPushRule(t, router, "/pushrules/global/underride/.m.rule.message/enabled", `{"enabled":false}`)
	require.Equal(t, http.StatusOK, status, body)
	status, body = putPushRule(t, router, "/pushrules/global/underride/.m.rule.message/actions", `{"actions":["dont_notify"]}`)
	require.Equal(t, http.StatusOK, status, body)
	message := findResponse(t, mustPushRules(t, hs, user).Global.Underride, ".m.rule.message")
	require.False(t, message.Enabled)
	require.Equal(t, []any{"dont_notify"}, message.Actions)

	status, body = putPushRule(t, router, "/pushrules/global/underride/.m.rule.message", `{"actions":["notify"],"conditions":[{"kind":"event_match","key":"type","pattern":"m.room.message"}]}`)
	require.Equal(t, http.StatusOK, status, body)
	message = findResponse(t, mustPushRules(t, hs, user).Global.Underride, ".m.rule.message")
	require.False(t, message.Enabled)
	require.Equal(t, []any{"notify"}, message.Actions)

	status, body = putPushRule(t, router, "/pushrules/global/room/!room:example.com", `{"actions":["dont_notify"]}`)
	require.Equal(t, http.StatusOK, status, body)
	roomRule := findResponse(t, mustPushRules(t, hs, user).Global.Room, "!room:example.com")
	require.True(t, roomRule.Enabled)
}

func TestPushRuleUpdatesAppearInSyncAndSlidingSync(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := createTestHomeServer(t)
	hs.Push = NewPushService(hs)
	hs.SyncNotifier = NewSyncNotifier()
	user := "@alice:example.com"
	restore := resetGlobalHS(hs)
	defer restore()

	router := gin.New()
	router.PUT("/pushrules/:scope/:kind/:ruleId/enabled", func(c *gin.Context) {
		c.Set("user_id", user)
		handleSetPushRuleEnabled(c)
	})
	router.DELETE("/pushrules/:scope/:kind/:ruleId", func(c *gin.Context) {
		c.Set("user_id", user)
		handleDeletePushRule(c)
	})

	first, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{})
	require.Nil(t, matrixErr)
	require.True(t, syncHasRule(t, first, ".m.rule.message", true))
	quiet := drainSyncPushRules(t, hs, user, first.NextBatch)
	status, body := putPushRule(t, router, "/pushrules/global/underride/.m.rule.message/enabled", `{"enabled":false}`)
	require.Equal(t, http.StatusOK, status, body)
	updated, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{Since: quiet})
	require.Nil(t, matrixErr)
	require.True(t, syncHasRule(t, updated, ".m.rule.message", false))

	require.NoError(t, hs.Push.SetPushRule(user, "global", "room", "!room:example.com", &PushRule{Enabled: true, Actions: `["dont_notify"]`}))
	afterCreate, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{Since: updated.NextBatch})
	require.Nil(t, matrixErr)
	require.True(t, syncHasRule(t, afterCreate, "!room:example.com", true))
	status, body = deletePushRule(t, router, "/pushrules/global/room/!room:example.com")
	require.Equal(t, http.StatusOK, status, body)
	afterDelete, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{Since: afterCreate.NextBatch})
	require.Nil(t, matrixErr)
	require.False(t, syncHasRule(t, afterDelete, "!room:example.com", true))
	require.True(t, syncHasRule(t, afterDelete, ".m.rule.message", false))

	resetSlidingSyncForTest()
	t.Cleanup(resetSlidingSyncForTest)
	code, initial := slidingPost(t, user, "DEV", "conn_id=push&timeout=0", slidingPushBody())
	require.Equal(t, http.StatusOK, code)
	require.True(t, slidingHasRule(t, initial, ".m.rule.message", false))
	pos := drainSlidingPushRules(t, user, initial["pos"].(string))
	status, body = putPushRule(t, router, "/pushrules/global/underride/.m.rule.message/enabled", `{"enabled":true}`)
	require.Equal(t, http.StatusOK, status, body)
	code, incremental := slidingPost(t, user, "DEV", "pos="+url.QueryEscape(pos)+"&conn_id=push&timeout=0", map[string]any{})
	require.Equal(t, http.StatusOK, code)
	require.True(t, slidingHasRule(t, incremental, ".m.rule.message", true))
}

func seedPushRule(t *testing.T, rule PushRule) {
	t.Helper()
	enabled := rule.Enabled
	created, updated := rule.CreatedAt, rule.UpdatedAt
	rule.Enabled = true
	require.NoError(t, db.GetDB().Create(&rule).Error)
	require.NoError(t, db.GetDB().Model(&PushRule{}).Where("id = ?", rule.ID).UpdateColumns(map[string]any{
		"enabled":    enabled,
		"created_at": created,
		"updated_at": updated,
		"default":    rule.Default,
		"actions":    rule.Actions,
		"conditions": rule.Conditions,
	}).Error)
}

func loadMasterEnabled(t *testing.T, user string) bool {
	t.Helper()
	var rule PushRule
	require.NoError(t, db.GetDB().Where("user_id = ? AND rule_id = ?", user, masterPushRuleID).First(&rule).Error)
	return rule.Enabled
}

func mustPushRules(t *testing.T, hs *HomeServer, user string) *PushRulesResponse {
	t.Helper()
	rules, err := hs.Push.GetPushRules(user)
	require.NoError(t, err)
	return rules
}

func ruleIDs(rules []PushRuleResponse) []string {
	ids := make([]string, len(rules))
	for i := range rules {
		ids[i] = rules[i].RuleID
	}
	return ids
}

func findResponse(t *testing.T, rules []PushRuleResponse, ruleID string) PushRuleResponse {
	t.Helper()
	found := findResponseOptional(rules, ruleID)
	require.NotNil(t, found, "missing push rule %s", ruleID)
	return *found
}

func findResponseOptional(rules []PushRuleResponse, ruleID string) *PushRuleResponse {
	for i := range rules {
		if rules[i].RuleID == ruleID {
			return &rules[i]
		}
	}
	return nil
}

func pushRulesJSON(t *testing.T, rules *PushRulesResponse) map[string]any {
	t.Helper()
	return asJSONMap(t, rules)
}

func asJSONMap(t *testing.T, value any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func findRuleJSON(t *testing.T, rules []any, ruleID string) map[string]any {
	t.Helper()
	for _, raw := range rules {
		rule := raw.(map[string]any)
		if rule["rule_id"] == ruleID {
			return rule
		}
	}
	t.Fatalf("rule %s not found", ruleID)
	return nil
}

func putPushRule(t *testing.T, router http.Handler, path, payload string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	body := map[string]any{}
	if rec.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	}
	return rec.Code, body
}

func deletePushRule(t *testing.T, router http.Handler, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, path, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	body := map[string]any{}
	if rec.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	}
	return rec.Code, body
}

func syncPushContent(t *testing.T, resp *SyncResponse) map[string]any {
	t.Helper()
	if resp == nil || resp.AccountData == nil {
		return nil
	}
	for _, event := range resp.AccountData.Events {
		if event != nil && event.Type == "m.push_rules" {
			return asJSONMap(t, event.Content)
		}
	}
	return nil
}

func syncHasRule(t *testing.T, resp *SyncResponse, ruleID string, enabled bool) bool {
	t.Helper()
	content := syncPushContent(t, resp)
	if content == nil {
		return false
	}
	global, _ := content["global"].(map[string]any)
	if global == nil {
		return false
	}
	for _, key := range []string{"override", "content", "room", "sender", "underride"} {
		list, _ := global[key].([]any)
		for _, raw := range list {
			rule, _ := raw.(map[string]any)
			if rule["rule_id"] == ruleID {
				return rule["enabled"] == enabled
			}
		}
	}
	return false
}

func drainSyncPushRules(t *testing.T, hs *HomeServer, user, since string) string {
	t.Helper()
	token := since
	for i := 0; i < 4; i++ {
		resp, matrixErr := hs.Sync.Sync(user, "DEV", &SyncRequest{Since: token})
		require.Nil(t, matrixErr)
		token = resp.NextBatch
		if syncPushContent(t, resp) == nil {
			return token
		}
	}
	t.Fatal("push rules stayed present on incremental sync")
	return token
}

func slidingPushBody() map[string]any {
	return map[string]any{
		"conn_id": "push",
		"lists": map[string]any{"rooms": map[string]any{
			"ranges": []any{[]any{0, 5}},
		}},
		"extensions": map[string]any{"account_data": map[string]any{"enabled": true}},
	}
}

func slidingPushContent(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	ext, _ := resp["extensions"].(map[string]any)
	if ext == nil {
		return nil
	}
	account, _ := ext["account_data"].(map[string]any)
	if account == nil {
		return nil
	}
	global, _ := account["global"].([]any)
	for _, raw := range global {
		event, _ := raw.(map[string]any)
		if event["type"] == "m.push_rules" {
			content, _ := event["content"].(map[string]any)
			return content
		}
	}
	return nil
}

func slidingHasRule(t *testing.T, resp map[string]any, ruleID string, enabled bool) bool {
	t.Helper()
	content := slidingPushContent(t, resp)
	if content == nil {
		return false
	}
	global, _ := content["global"].(map[string]any)
	if global == nil {
		return false
	}
	for _, key := range []string{"override", "content", "room", "sender", "underride"} {
		list, _ := global[key].([]any)
		for _, raw := range list {
			rule, _ := raw.(map[string]any)
			if rule["rule_id"] == ruleID {
				return rule["enabled"] == enabled
			}
		}
	}
	return false
}

func drainSlidingPushRules(t *testing.T, user, pos string) string {
	t.Helper()
	for i := 0; i < 4; i++ {
		code, resp := slidingPost(t, user, "DEV", "pos="+url.QueryEscape(pos)+"&conn_id=push&timeout=0", map[string]any{})
		require.Equal(t, http.StatusOK, code)
		pos, _ = resp["pos"].(string)
		if slidingPushContent(t, resp) == nil {
			return pos
		}
	}
	t.Fatal("sliding sync kept returning push rules")
	return pos
}
