package homeserver

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/log"
	"gorm.io/gorm"
)

// One inbound /send transaction may recover a short hole. The budget is shared
// by every PDU in that transaction so a burst cannot fan out into one federation
// request per event.
const (
	federationInboundMissingCalls = 1
	federationInboundEventGets    = 8
	federationInboundStored       = 20
	federationInboundFetchTimeout = 20 * time.Second
)

type federationFetchBudget struct {
	missing int
	gets    int
	stores  int
}

func newInboundFederationBudget() *federationFetchBudget {
	return &federationFetchBudget{
		missing: federationInboundMissingCalls,
		gets:    federationInboundEventGets,
		stores:  federationInboundStored,
	}
}

// persistIncomingFederationPDU stores one PDU from a federation transaction.
// A missing auth/prev event, or a historical-state walk that still hits its
// cap, triggers one bounded fetch from origin and a single retry. Fetched PDUs
// are stored without a further fetch.
func persistIncomingFederationPDU(hs *HomeServer, event map[string]any, origin string, budget *federationFetchBudget) (string, error) {
	id, err := storeFederationPDU(hs, event)
	if err == nil || budget == nil || hs == nil || hs.Config == nil || origin == "" || origin == hs.Config.ServerName || !federationPersistRecoverable(err) {
		return id, err
	}
	if budget.missing <= 0 && budget.gets <= 0 {
		return id, err
	}
	n := fetchBoundedFederationGap(hs, event, origin, budget)
	if n == 0 {
		return id, err
	}
	return storeFederationPDU(hs, event)
}

func federationPersistRecoverable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if strings.Contains(msg, "historical state exceeds event limit") ||
		strings.Contains(msg, "historical state exceeds traversal depth") ||
		strings.Contains(msg, "historical state exceeds walk limit") {
		return true
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) && !strings.Contains(msg, "record not found") {
		return false
	}
	return strings.Contains(msg, "auth event") || strings.Contains(msg, "historical event")
}

func fetchBoundedFederationGap(hs *HomeServer, event map[string]any, origin string, budget *federationFetchBudget) int {
	roomID, err := federationEventRoomID(event)
	if err != nil || roomID == "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), federationInboundFetchTimeout)
	defer cancel()
	client := newFederationClient(hs)
	var raws []json.RawMessage
	if budget.missing > 0 {
		budget.missing--
		earliest := recentRoomEventIDs(roomID, 10)
		latest := inboundFetchLatest(event)
		if len(earliest) > 0 && len(latest) > 0 {
			limit := budget.stores
			if limit <= 0 || limit > federationInboundStored {
				limit = federationInboundStored
			}
			got, reqErr := client.GetMissingEventsContext(ctx, origin, roomID, earliest, latest, limit)
			if reqErr == nil {
				raws = append(raws, got...)
			}
		}
	}
	have := map[string]bool{}
	for _, raw := range raws {
		if id := rawPDUEventID(raw); id != "" {
			have[id] = true
		}
	}
	for _, id := range missingWireIDs(event) {
		if budget.gets <= 0 || ctx.Err() != nil {
			break
		}
		if have[id] {
			continue
		}
		budget.gets--
		raw, reqErr := client.GetEventContext(ctx, origin, id)
		if reqErr != nil {
			continue
		}
		raws = append(raws, raw)
		have[id] = true
	}
	stored, err := storeFetchedPDUs(ctx, hs, roomID, raws, budget.stores)
	if err != nil && ctx.Err() != nil {
		return len(stored)
	}
	budget.stores -= len(stored)
	if budget.stores < 0 {
		budget.stores = 0
	}
	if len(stored) > 0 {
		log.Info("federation send: stored %d fetched events for room %s from %s", len(stored), roomID, origin)
	}
	return len(stored)
}

func inboundFetchLatest(event map[string]any) []string {
	latest := make([]string, 0, 8)
	seen := map[string]bool{}
	add := func(id string) {
		if id == "" || seen[id] || len(latest) >= 8 {
			return
		}
		seen[id] = true
		latest = append(latest, id)
	}
	if id, _ := event["event_id"].(string); id != "" {
		add(id)
	} else if id = computeReferenceHash(event, fmtEventType(event)); id != "" {
		add(id)
	}
	for _, id := range missingWireIDs(event) {
		add(id)
	}
	return latest
}

func fmtEventType(event map[string]any) string {
	eventType, _ := event["type"].(string)
	return eventType
}

func missingWireIDs(event map[string]any) []string {
	ids := append(parseFedEventIDs(event["prev_events"]), parseFedEventIDs(event["auth_events"])...)
	if len(ids) == 0 {
		return nil
	}
	var known []string
	if err := db.GetDB().Model(&MatrixEvent{}).Where("event_id IN ?", ids).Pluck("event_id", &known).Error; err != nil {
		return nil
	}
	have := make(map[string]bool, len(known))
	for _, id := range known {
		have[id] = true
	}
	missing := make([]string, 0)
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || have[id] || seen[id] {
			continue
		}
		seen[id] = true
		missing = append(missing, id)
	}
	return missing
}

func recentRoomEventIDs(roomID string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	var ids []string
	_ = db.GetDB().Model(&MatrixEvent{}).Where("room_id = ?", roomID).Order("depth DESC, event_id DESC").Limit(limit).Pluck("event_id", &ids).Error
	return ids
}

type pendingFedPDU struct {
	depth int64
	id    string
	event map[string]any
}

func storeFetchedPDUs(ctx context.Context, hs *HomeServer, roomID string, raws []json.RawMessage, limit int) ([]string, error) {
	if limit <= 0 || len(raws) == 0 {
		return nil, nil
	}
	pending := make([]pendingFedPDU, 0, len(raws))
	seen := map[string]bool{}
	for _, raw := range raws {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var event map[string]any
		if err := json.Unmarshal(raw, &event); err != nil || event == nil {
			continue
		}
		gotRoom, err := federationEventRoomID(event)
		if err != nil || gotRoom != roomID {
			continue
		}
		id, _ := event["event_id"].(string)
		if id == "" {
			id = computeReferenceHash(event, fmtEventType(event))
			if id == "" {
				continue
			}
			event["event_id"] = id
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		depth, _ := event["depth"].(float64)
		pending = append(pending, pendingFedPDU{depth: int64(depth), id: id, event: event})
	}
	sort.Slice(pending, func(i, j int) bool {
		if pending[i].depth != pending[j].depth {
			return pending[i].depth < pending[j].depth
		}
		return pending[i].id < pending[j].id
	})
	stored := make([]string, 0, len(pending))
	for _, item := range pending {
		if len(stored) >= limit || ctx.Err() != nil {
			break
		}
		if federationEventStored(item.id) {
			continue
		}
		if _, err := storeFederationPDU(hs, item.event); err != nil {
			continue
		}
		stored = append(stored, item.id)
	}
	return stored, nil
}

func rawPDUEventID(raw json.RawMessage) string {
	var event struct {
		ID string `json:"event_id"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return ""
	}
	return event.ID
}
