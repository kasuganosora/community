package admin

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kasuganosora/community/moderation"
	"github.com/kasuganosora/community/systemsettings"
	"github.com/stretchr/testify/require"
)

func TestRemoteIndexingSwitchDoesNotChangeVisitorVisibility(t *testing.T) {
	newAdminTestEnv(t)
	t.Cleanup(func() {
		systemsettings.Unset(moderation.KeyIndexRemoteContent)
		systemsettings.Unset(moderation.KeyUGCVisibilityForVisitor)
		moderation.Invalidate()
	})
	moderation.Invalidate()

	before := getModeration(t)
	require.Equal(t, false, before["index_remote_content"])

	body := putModeration(t, map[string]any{"ugc_visibility_for_visitor": "local"})
	require.Equal(t, "local", body["ugc_visibility_for_visitor"])
	require.Equal(t, false, body["index_remote_content"])

	body = putModeration(t, map[string]any{"index_remote_content": true})
	require.Equal(t, true, body["index_remote_content"])
	require.Equal(t, "local", body["ugc_visibility_for_visitor"])

	got := getModeration(t)
	require.Equal(t, true, got["index_remote_content"])
	require.Equal(t, "local", got["ugc_visibility_for_visitor"])

	body = putModeration(t, map[string]any{"ugc_visibility_for_visitor": "none"})
	require.Equal(t, "none", body["ugc_visibility_for_visitor"])
	require.Equal(t, true, body["index_remote_content"])

	body = putModeration(t, map[string]any{"index_remote_content": false})
	require.Equal(t, false, body["index_remote_content"])
	require.Equal(t, "none", body["ugc_visibility_for_visitor"])
}

func putModeration(t *testing.T, payload map[string]any) map[string]any {
	t.Helper()
	c, w := newJSONContext(t, http.MethodPut, nil, payload)
	UpdateModerationSettings(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return body
}

func getModeration(t *testing.T) map[string]any {
	t.Helper()
	c, w := newGetContext(t, nil, "")
	GetModerationSettings(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return body
}
