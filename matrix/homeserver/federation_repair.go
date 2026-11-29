package homeserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/kasuganosora/community/db"
)

const (
	federationRepairDefaultLimit = 50
	federationRepairMaxLimit     = 200
	federationRepairPage         = 50
)

// FederationRepairRequest asks one remote server for a dropped PDU and a
// bounded run of later timeline events, then stores them through the normal
// federation checks. It does not leave, kick, or ban anyone locally.
type FederationRepairRequest struct {
	RoomID  string
	EventID string
	Server  string
	Limit   int
}

// FederationRepairResult reports what a single repair call persisted.
// Incomplete means the remote tip was not stored; run the same command again
// after this page. Events past Limit are not fetched.
type FederationRepairResult struct {
	Stored     []string
	Present    int
	Incomplete bool
}

// RepairFederationBackfill retrieves a chain starting at EventID from Server
// and persists it into RoomID. The call performs at most two get_missing_events
// requests, two single-event fetches, and one timestamp_to_event request.
func RepairFederationBackfill(ctx context.Context, hs *HomeServer, req FederationRepairRequest) (FederationRepairResult, error) {
	var result FederationRepairResult
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if hs == nil || hs.Config == nil {
		return result, errors.New("homeserver is not available")
	}
	req.RoomID = strings.TrimSpace(req.RoomID)
	req.EventID = strings.TrimSpace(req.EventID)
	req.Server = strings.TrimSpace(req.Server)
	if !validFederationRepairID(req.RoomID, '!') || !validFederationRepairID(req.EventID, '$') || !validFederationServer(req.Server) {
		return result, errors.New("room id, event id, and server name are required")
	}
	if req.Server == hs.Config.ServerName {
		return result, errors.New("refusing to backfill a room from this server itself")
	}
	if req.Limit <= 0 {
		req.Limit = federationRepairDefaultLimit
	}
	if req.Limit > federationRepairMaxLimit {
		req.Limit = federationRepairMaxLimit
	}
	if _, err := federationRoomVersion(req.RoomID); err != nil {
		return result, fmt.Errorf("room is not known locally: %w", err)
	}
	client := newFederationClient(hs)
	var raws []json.RawMessage
	if federationEventStored(req.EventID) {
		result.Present++
	} else {
		raw, err := client.GetEventContext(ctx, req.Server, req.EventID)
		if err != nil {
			return result, err
		}
		raws = append(raws, raw)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	page := req.Limit
	if page > federationRepairPage {
		page = federationRepairPage
	}
	var fetchErr error
	earliest := recentRoomEventIDs(req.RoomID, 10)
	if len(earliest) > 0 {
		got, err := client.GetMissingEventsContext(ctx, req.Server, req.RoomID, earliest, []string{req.EventID}, page)
		if err != nil {
			fetchErr = err
		} else {
			raws = append(raws, got...)
		}
	}
	tip, _, tipErr := client.TimestampToEventContext(ctx, req.Server, req.RoomID, time.Now().UnixMilli(), "b")
	if tipErr == nil && tip != "" && tip != req.EventID && validFederationRepairID(tip, '$') && ctx.Err() == nil {
		got, err := client.GetMissingEventsContext(ctx, req.Server, req.RoomID, []string{req.EventID}, []string{tip}, page)
		if err != nil && fetchErr == nil {
			fetchErr = err
		} else if err == nil {
			raws = append(raws, got...)
		}
		if !federationEventStored(tip) && !rawBatchHasID(raws, tip) {
			raw, err := client.GetEventContext(ctx, req.Server, tip)
			if err == nil {
				raws = append(raws, raw)
			}
		}
	}
	stored, err := storeFetchedPDUs(ctx, hs, req.RoomID, raws, req.Limit)
	result.Stored = stored
	if err != nil {
		return result, err
	}
	if !federationEventStored(req.EventID) {
		if fetchErr != nil {
			return result, fetchErr
		}
		return result, errors.New("starting event was not stored")
	}
	if tipErr == nil && tip != "" && tip != req.EventID && !federationEventStored(tip) {
		result.Incomplete = true
	}
	if fetchErr != nil {
		result.Incomplete = true
		return result, fetchErr
	}
	return result, nil
}

func validFederationRepairID(id string, prefix byte) bool {
	if len(id) < 2 || len(id) > 512 || id[0] != prefix {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || r == '/' || r == '?' || r == '#' {
			return false
		}
	}
	return true
}

func validFederationServer(server string) bool {
	if server == "" || len(server) > 255 {
		return false
	}
	for _, r := range server {
		if unicode.IsSpace(r) || r == '/' || r == '?' || r == '#' {
			return false
		}
	}
	return true
}

func federationEventStored(eventID string) bool {
	var n int64
	return db.GetDB().Model(&MatrixEvent{}).Where("event_id = ?", eventID).Count(&n).Error == nil && n > 0
}

func rawBatchHasID(raws []json.RawMessage, eventID string) bool {
	for _, raw := range raws {
		if rawPDUEventID(raw) == eventID {
			return true
		}
	}
	return false
}
