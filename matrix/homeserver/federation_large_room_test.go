package homeserver

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/db"
	gmsl "github.com/matrix-org/gomatrixserverlib"
	"github.com/matrix-org/gomatrixserverlib/spec"
	"github.com/stretchr/testify/require"
)

// A linear gap longer than both the PDU cap and the traversal depth used to be
// rejected. The same walk rejects a 10000-event room when the limits are left
// at their production values; the test lowers both so the fixture stays small.
func TestLargeUnsnapshottedGapStoresInboundMembership(t *testing.T) {
	hs := createTestHomeServer(t)
	roomID := createRoomWithUser(t, hs, "@alice:test.local")
	const gap = 40
	ids := make([]string, 0, gap)
	for i := 0; i < gap; i++ {
		ids = append(ids, sendMessage(t, hs, roomID, "@alice:test.local", "gap"))
	}
	require.NoError(t, db.GetDB().Model(&MatrixEvent{}).Where("event_id IN ?", ids).UpdateColumn("state_snapshot_known", false).Error)

	oldEvents, oldDepth, oldWalk := historicalStateMaxEvents, historicalStateMaxDepth, historicalStateMaxWalk
	historicalStateMaxEvents, historicalStateMaxDepth, historicalStateMaxWalk = 12, 4, 50000
	t.Cleanup(func() {
		historicalStateMaxEvents, historicalStateMaxDepth, historicalStateMaxWalk = oldEvents, oldDepth, oldWalk
	})

	var room MatrixRoom
	require.NoError(t, db.GetDB().Where("room_id = ?", roomID).First(&room).Error)
	state, err := currentStatePDUs(db.GetDB(), roomID, room.RoomVersion)
	require.NoError(t, err)
	var last MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", ids[len(ids)-1]).First(&last).Error)
	remote := remoteTestServer(t, "remote.test")
	join := signRemoteBranch(t, remote, roomID, room.RoomVersion, "@carol:remote.test", strPtr("@carol:remote.test"), "m.room.member", map[string]any{"membership": "join"}, []string{last.EventID}, state, last.Depth+1, time.UnixMilli(last.OriginServerTS+1000))
	wire, err := wirePDU(join)
	require.NoError(t, err)
	calls := 0
	restoreClient := newFederationClient
	newFederationClient = func(h *HomeServer) *FederationClient {
		calls++
		c := NewFederationClient(h)
		c.fedHTTPClient = &http.Client{Timeout: time.Second, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Errorf("historical-state cap must be persistable without a federation fetch")
			return nil, errors.New("unexpected federation fetch")
		})}
		return c
	}
	t.Cleanup(func() { newFederationClient = restoreClient })
	id, err := persistIncomingFederationPDU(hs, wire, "remote.test", newInboundFederationBudget())
	require.Zero(t, calls)
	require.NoError(t, err)
	require.Equal(t, join.EventID(), id)

	var stored MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", join.EventID()).First(&stored).Error)
	require.True(t, stored.StateSnapshotKnown, "persisted PDUs must carry a snapshot so the next walk stays bounded")
	require.NotEmpty(t, stored.StateBefore)
	require.Contains(t, stored.StateBefore, stateEventID(t, state, "m.room.create", ""))

	historicalStateMaxWalk = 2
	msgState := append(append([]gmsl.PDU{}, state...), join)
	message := signRemoteBranch(t, remote, roomID, room.RoomVersion, "@carol:remote.test", nil, "m.room.message", map[string]any{"msgtype": "m.text", "body": "after snapshot"}, []string{join.EventID()}, msgState, last.Depth+2, time.UnixMilli(last.OriginServerTS+2000))
	msgWire, err := wirePDU(message)
	require.NoError(t, err)
	_, err = storeFederationPDU(hs, msgWire)
	require.NoError(t, err)

	assertAliceStillJoined(t, roomID)
}

func TestFederationSendFetchesMissingPrevOnce(t *testing.T) {
	hs := createTestHomeServer(t)
	restore := resetGlobalHS(hs)
	t.Cleanup(restore)
	roomID := createRoomWithUser(t, hs, "@alice:test.local")
	var room MatrixRoom
	require.NoError(t, db.GetDB().Where("room_id = ?", roomID).First(&room).Error)
	state, err := currentStatePDUs(db.GetDB(), roomID, room.RoomVersion)
	require.NoError(t, err)
	anchor := sendMessage(t, hs, roomID, "@alice:test.local", "anchor")
	var last MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", anchor).First(&last).Error)
	remote := remoteTestServer(t, "remote.test")
	at := time.UnixMilli(last.OriginServerTS + 1000)
	join := signRemoteBranch(t, remote, roomID, room.RoomVersion, "@carol:remote.test", strPtr("@carol:remote.test"), "m.room.member", map[string]any{"membership": "join"}, []string{last.EventID}, state, last.Depth+1, at)
	msgState := append(append([]gmsl.PDU{}, state...), join)
	message := signRemoteBranch(t, remote, roomID, room.RoomVersion, "@carol:remote.test", nil, "m.room.message", map[string]any{"msgtype": "m.text", "body": "fetched"}, []string{join.EventID()}, msgState, last.Depth+2, at.Add(time.Second))
	gap := newFederationGap(t, "remote.test", []gmsl.PDU{join, message})
	installFederationGapClient(t, gap)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("origin", "remote.test"); c.Next() })
	router.PUT("/send/:txnId", handleFederationSend)
	body, err := json.Marshal(map[string]any{"origin": "remote.test", "pdus": []json.RawMessage{message.JSON()}})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/send/txn-gap", strings.NewReader(string(body))))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var response struct {
		PDUs map[string]map[string]any `json:"pdus"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Empty(t, response.PDUs[message.EventID()])
	require.Equal(t, int64(1), eventCount(t, join.EventID()))
	require.Equal(t, int64(1), eventCount(t, message.EventID()))
	gap.mu.Lock()
	defer gap.mu.Unlock()
	require.Equal(t, 1, gap.missing, "one get_missing_events call covers the hole")
	require.LessOrEqual(t, gap.events, 8)
	assertAliceStillJoined(t, roomID)
}

func TestFederationSendDoesNotAmplifyFetches(t *testing.T) {
	hs := createTestHomeServer(t)
	restore := resetGlobalHS(hs)
	t.Cleanup(restore)
	roomID := createRoomWithUser(t, hs, "@alice:test.local")
	var room MatrixRoom
	require.NoError(t, db.GetDB().Where("room_id = ?", roomID).First(&room).Error)
	state, err := currentStatePDUs(db.GetDB(), roomID, room.RoomVersion)
	require.NoError(t, err)
	anchor := sendMessage(t, hs, roomID, "@alice:test.local", "anchor")
	var last MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", anchor).First(&last).Error)
	at := time.UnixMilli(last.OriginServerTS + 1000)
	first := makeHistoricalBranch(t, hs, roomID, room.RoomVersion, "m.room.message", nil, map[string]any{"msgtype": "m.text", "body": "one"}, []string{"$missing-prev-one"}, state, last.Depth+1, at, "")
	second := makeHistoricalBranch(t, hs, roomID, room.RoomVersion, "m.room.message", nil, map[string]any{"msgtype": "m.text", "body": "two"}, []string{"$missing-prev-two"}, state, last.Depth+2, at.Add(time.Second), "")
	gap := newFederationGap(t, "remote.test", nil)
	gap.emptyMissing = true
	installFederationGapClient(t, gap)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("origin", "remote.test"); c.Next() })
	router.PUT("/send/:txnId", handleFederationSend)
	body, err := json.Marshal(map[string]any{"origin": "remote.test", "pdus": []json.RawMessage{first.JSON(), second.JSON()}})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/send/txn-amp", strings.NewReader(string(body))))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	gap.mu.Lock()
	defer gap.mu.Unlock()
	require.Equal(t, 1, gap.missing)
	require.LessOrEqual(t, gap.events, federationInboundEventGets)
	require.Equal(t, int64(0), eventCount(t, first.EventID()))
	assertAliceStillJoined(t, roomID)
}

func TestFederationRepairBackfillFillsSyntheticHole(t *testing.T) {
	hs := createTestHomeServer(t)
	roomID := createRoomWithUser(t, hs, "@alice:test.local")
	var room MatrixRoom
	require.NoError(t, db.GetDB().Where("room_id = ?", roomID).First(&room).Error)
	state, err := currentStatePDUs(db.GetDB(), roomID, room.RoomVersion)
	require.NoError(t, err)
	anchor := sendMessage(t, hs, roomID, "@alice:test.local", "anchor")
	var last MatrixEvent
	require.NoError(t, db.GetDB().Where("event_id = ?", anchor).First(&last).Error)
	remote := remoteTestServer(t, "remote.test")
	at := time.UnixMilli(last.OriginServerTS + 1000)
	join := signRemoteBranch(t, remote, roomID, room.RoomVersion, "@carol:remote.test", strPtr("@carol:remote.test"), "m.room.member", map[string]any{"membership": "join"}, []string{last.EventID}, state, last.Depth+1, at)
	msgState := append(append([]gmsl.PDU{}, state...), join)
	message := signRemoteBranch(t, remote, roomID, room.RoomVersion, "@carol:remote.test", nil, "m.room.message", map[string]any{"msgtype": "m.text", "body": "repaired"}, []string{join.EventID()}, msgState, last.Depth+2, at.Add(time.Second))
	gap := newFederationGap(t, "remote.test", []gmsl.PDU{join, message})
	installFederationGapClient(t, gap)

	result, err := RepairFederationBackfill(context.Background(), hs, FederationRepairRequest{
		RoomID: roomID, EventID: join.EventID(), Server: "remote.test", Limit: 10,
	})
	require.NoError(t, err)
	require.False(t, result.Incomplete)
	require.Equal(t, int64(1), eventCount(t, join.EventID()))
	require.Equal(t, int64(1), eventCount(t, message.EventID()))
	gap.mu.Lock()
	require.LessOrEqual(t, gap.missing, 2)
	require.LessOrEqual(t, gap.events, 2)
	require.Equal(t, 1, gap.timestamps)
	gap.mu.Unlock()
	assertAliceStillJoined(t, roomID)
}

func eventCount(t *testing.T, eventID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.GetDB().Model(&MatrixEvent{}).Where("event_id = ?", eventID).Count(&n).Error)
	return n
}

type federationGap struct {
	mu           sync.Mutex
	name         string
	pdus         map[string]json.RawMessage
	order        []string
	missing      int
	events       int
	timestamps   int
	emptyMissing bool
}

func newFederationGap(t *testing.T, name string, pdus []gmsl.PDU) *federationGap {
	t.Helper()
	gap := &federationGap{name: name, pdus: map[string]json.RawMessage{}}
	for _, pdu := range pdus {
		gap.pdus[pdu.EventID()] = json.RawMessage(pdu.JSON())
		gap.order = append(gap.order, pdu.EventID())
	}
	return gap
}

func installFederationGapClient(t *testing.T, gap *federationGap) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(gap.serve))
	t.Cleanup(server.Close)
	dest, err := url.Parse(server.URL)
	require.NoError(t, err)
	previous := newFederationClient
	newFederationClient = func(h *HomeServer) *FederationClient {
		c := NewFederationClient(h)
		c.fedHTTPClient = &http.Client{Transport: &rewriteHostTransport{base: server.Client().Transport, dest: dest}, Timeout: 5 * time.Second}
		return c
	}
	t.Cleanup(func() { newFederationClient = previous })
}

func (g *federationGap) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.Contains(r.URL.Path, "/get_missing_events/"):
		g.missing++
		if g.emptyMissing {
			_, _ = io.WriteString(w, `{"events":[]}`)
			return
		}
		var req struct {
			Limit int `json:"limit"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Limit <= 0 || req.Limit > len(g.order) {
			req.Limit = len(g.order)
		}
		events := make([]json.RawMessage, 0, req.Limit)
		for _, id := range g.order {
			if len(events) >= req.Limit {
				break
			}
			events = append(events, g.pdus[id])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"events": events})
	case strings.Contains(r.URL.Path, "/timestamp_to_event/"):
		g.timestamps++
		id := ""
		if len(g.order) > 0 {
			id = g.order[len(g.order)-1]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"event_id": id, "origin_server_ts": 1})
	case strings.Contains(r.URL.Path, "/event/"):
		g.events++
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if decoded, err := url.PathUnescape(id); err == nil {
			id = decoded
		}
		raw, ok := g.pdus[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"origin": g.name, "pdus": []json.RawMessage{raw}})
	default:
		http.NotFound(w, r)
	}
}

type rewriteHostTransport struct {
	base http.RoundTripper
	dest *url.URL
}

func (t *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = t.dest.Scheme
	clone.URL.Host = t.dest.Host
	return t.base.RoundTrip(clone)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func stateEventID(t *testing.T, state []gmsl.PDU, eventType, key string) string {
	t.Helper()
	p := historicalTuple(state, eventType, key)
	require.NotNil(t, p)
	return p.EventID()
}

func assertAliceStillJoined(t *testing.T, roomID string) {
	t.Helper()
	var member MatrixRoomMember
	require.NoError(t, db.GetDB().Where("room_id = ? AND user_id = ?", roomID, "@alice:test.local").First(&member).Error)
	require.Equal(t, MembershipJoin, member.Membership)
	require.False(t, member.Forgotten)
	var rows []MatrixEvent
	require.NoError(t, db.GetDB().Where("room_id = ? AND event_type = ? AND state_key = ?", roomID, EventTypeRoomMember, "@alice:test.local").Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, "join", rows[0].Content["membership"])
}

type remoteSigner struct {
	name string
	key  ed25519.PrivateKey
	id   string
}

func remoteTestServer(t *testing.T, name string) remoteSigner {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	cacheKeyDocument(name, &ServerKeyResponse{
		ServerName: name,
		ValidUntil: time.Now().Add(24 * time.Hour).UnixMilli(),
		VerifyKeys: map[string]KeyInfo{"ed25519:remote": {Key: base64.RawStdEncoding.EncodeToString(pub)}},
	})
	return remoteSigner{name: name, key: priv, id: "ed25519:remote"}
}

func signRemoteBranch(t *testing.T, remote remoteSigner, roomID, version, sender string, stateKey *string, eventType string, content map[string]any, prev []string, authState []gmsl.PDU, depth int64, at time.Time) gmsl.PDU {
	t.Helper()
	impl, err := gmsl.GetRoomVersion(gmsl.RoomVersion(version))
	require.NoError(t, err)
	builder := impl.NewEventBuilder()
	builder.RoomID = roomID
	builder.SenderID = sender
	builder.Type = eventType
	builder.StateKey = stateKey
	builder.PrevEvents = prev
	builder.Depth = depth
	require.NoError(t, builder.SetContent(content))
	provider, err := gmsl.NewAuthEvents(authState)
	require.NoError(t, err)
	require.NoError(t, builder.AddAuthEvents(provider))
	p, err := builder.Build(at, spec.ServerName(remote.name), gmsl.KeyID(remote.id), remote.key)
	require.NoError(t, err)
	return p
}
