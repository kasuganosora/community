package homeserver

import (
	"errors"
	"fmt"
	"sort"

	gmsl "github.com/matrix-org/gomatrixserverlib"
	"gorm.io/gorm"
)

// histNode is one DAG event visited while resolving state. Federation JSON is
// not loaded here; only the resolved state set is parsed into PDUs.
type histNode struct {
	id        string
	eventType string
	stateKey  *string
	prev      []string
	auth      []string
	snapshot  bool
	before    []string
	pduLen    int
}

type histLightRow struct {
	EventID            string   `gorm:"column:event_id"`
	RoomID             string   `gorm:"column:room_id"`
	EventType          string   `gorm:"column:event_type"`
	StateKey           *string  `gorm:"column:state_key"`
	PrevEvents         []string `gorm:"column:prev_events;serializer:json"`
	AuthEvents         []string `gorm:"column:auth_events;serializer:json"`
	StateBefore        []string `gorm:"column:state_before;serializer:json"`
	StateSnapshotKnown bool     `gorm:"column:state_snapshot_known"`
	PDULen             int      `gorm:"column:pdu_len"`
}

func (r *historicalStateReader) snapshotFirst(target gmsl.PDU, prevIDs []string) ([]gmsl.PDU, error) {
	if err := r.tx.Statement.Context.Err(); err != nil {
		return nil, err
	}
	nodes := map[string]*histNode{
		target.EventID(): {
			id:        target.EventID(),
			eventType: target.Type(),
			stateKey:  target.StateKey(),
			prev:      append([]string(nil), prevIDs...),
			auth:      target.AuthEventIDs(),
			pduLen:    1,
		},
	}
	if err := r.walkToSnapshots(target.EventID(), nodes); err != nil {
		return nil, err
	}
	return r.replayState(target, nodes)
}

// walkToSnapshots collects the unsnapshotted backward closure. Branches stop at
// a persisted snapshot or a create event. The number of metadata nodes is bounded.
func (r *historicalStateReader) walkToSnapshots(root string, nodes map[string]*histNode) error {
	type frame struct {
		id       string
		expanded bool
	}
	stack := []frame{{id: root}}
	color := map[string]int{} // 1 = on stack, 2 = done
	for len(stack) > 0 {
		if err := r.tx.Statement.Context.Err(); err != nil {
			return err
		}
		top := &stack[len(stack)-1]
		if color[top.id] == 2 {
			stack = stack[:len(stack)-1]
			continue
		}
		node := nodes[top.id]
		if node == nil {
			loaded, err := r.lightByID(top.id)
			if err != nil {
				return err
			}
			if len(nodes) >= historicalStateMaxWalk {
				return errors.New("historical state exceeds walk limit")
			}
			nodes[top.id] = loaded
			node = loaded
		}
		if !top.expanded {
			if color[top.id] == 1 {
				return fmt.Errorf("cycle in historical event DAG at %s", top.id)
			}
			color[top.id] = 1
			top.expanded = true
			if node.pduLen == 0 {
				return fmt.Errorf("historical event %s has no verifiable PDU", node.id)
			}
			if len(node.prev) > historicalStateMaxPredecessors {
				return errors.New("historical event exceeds predecessor limit")
			}
			seen := map[string]bool{}
			for _, prev := range node.prev {
				if seen[prev] {
					return fmt.Errorf("duplicate predecessor %s", prev)
				}
				seen[prev] = true
				if prev == node.id {
					return fmt.Errorf("cycle in historical event DAG at %s", node.id)
				}
			}
			if node.snapshot || len(node.prev) == 0 {
				color[node.id] = 2
				stack = stack[:len(stack)-1]
				continue
			}
			for i := len(node.prev) - 1; i >= 0; i-- {
				prev := node.prev[i]
				if color[prev] == 1 {
					return fmt.Errorf("cycle in historical event DAG at %s", prev)
				}
				if color[prev] != 2 {
					stack = append(stack, frame{id: prev})
				}
			}
			continue
		}
		color[top.id] = 2
		stack = stack[:len(stack)-1]
	}
	return nil
}

func (r *historicalStateReader) lightByID(id string) (*histNode, error) {
	if r.absent != nil && r.absent[id] {
		return nil, fmt.Errorf("historical event %s: %w", id, gorm.ErrRecordNotFound)
	}
	if err := r.ensureRoomLights(); err != nil {
		return nil, err
	}
	if node, ok := r.roomLights[id]; ok {
		return node, nil
	}
	var row histLightRow
	err := r.tx.Model(&MatrixEvent{}).
		Select("event_id, room_id, event_type, state_key, prev_events, auth_events, state_before, state_snapshot_known, LENGTH(COALESCE(federation_json, '')) AS pdu_len").
		Where("event_id = ?", id).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("historical event %s: %w", id, gorm.ErrRecordNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("historical event %s: %w", id, err)
	}
	if row.RoomID != r.roomID {
		return nil, fmt.Errorf("historical event %s belongs to another room", id)
	}
	return row.asNode(), nil
}

func (r *historicalStateReader) ensureRoomLights() error {
	if r.roomLights != nil {
		return nil
	}
	var n int64
	if err := r.tx.Model(&MatrixEvent{}).Where("room_id = ?", r.roomID).Count(&n).Error; err != nil {
		return err
	}
	r.roomLights = map[string]*histNode{}
	// A room larger than the walk budget is searched backward one event at a
	// time, still stopping at snapshots and still bounded by the walk limit.
	if n > int64(historicalStateMaxWalk) {
		return nil
	}
	var rows []histLightRow
	err := r.tx.Model(&MatrixEvent{}).
		Select("event_id, room_id, event_type, state_key, prev_events, auth_events, state_before, state_snapshot_known, LENGTH(COALESCE(federation_json, '')) AS pdu_len").
		Where("room_id = ?", r.roomID).
		Find(&rows).Error
	if err != nil {
		return err
	}
	for i := range rows {
		node := rows[i].asNode()
		r.roomLights[node.id] = node
	}
	return nil
}

func (row histLightRow) asNode() *histNode {
	return &histNode{
		id:        row.EventID,
		eventType: row.EventType,
		stateKey:  row.StateKey,
		prev:      append([]string(nil), row.PrevEvents...),
		auth:      append([]string(nil), row.AuthEvents...),
		snapshot:  row.StateSnapshotKnown,
		before:    append([]string(nil), row.StateBefore...),
		pduLen:    row.PDULen,
	}
}

func histAnchor(node *histNode) bool {
	return node.snapshot || len(node.prev) == 0
}

// replayState applies state events forward from snapshot/create anchors.
// Linear segments keep a single state map. Forks use the room version's
// conflict resolution, same as a direct recursive walk.
func (r *historicalStateReader) replayState(target gmsl.PDU, nodes map[string]*histNode) ([]gmsl.PDU, error) {
	after := map[string]map[historicalStateTuple]string{}
	for id, node := range nodes {
		if !histAnchor(node) {
			continue
		}
		before, err := r.anchorState(node)
		if err != nil {
			return nil, err
		}
		after[id] = applyStateID(before, node)
	}
	children := map[string][]string{}
	remain := map[string]int{}
	indeg := map[string]int{}
	for id, node := range nodes {
		if histAnchor(node) {
			continue
		}
		need := 0
		for _, prev := range node.prev {
			if _, ok := nodes[prev]; !ok {
				return nil, fmt.Errorf("historical event %s: %w", prev, gorm.ErrRecordNotFound)
			}
			children[prev] = append(children[prev], id)
			remain[prev]++
			if _, ready := after[prev]; !ready {
				need++
			}
		}
		indeg[id] = need
	}
	ready := make([]string, 0)
	for id, node := range nodes {
		if !histAnchor(node) && indeg[id] == 0 {
			ready = append(ready, id)
		}
	}
	sort.Strings(ready)
	processed := 0
	for len(ready) > 0 {
		id := ready[0]
		ready = ready[1:]
		node := nodes[id]
		before, err := r.combinePrevState(id, node, after)
		if err != nil {
			return nil, err
		}
		if id == target.EventID() {
			return r.materializeState(before, target)
		}
		after[id] = applyStateID(before, node)
		for _, prev := range node.prev {
			remain[prev]--
			if remain[prev] == 0 {
				delete(after, prev)
			}
		}
		next := append([]string(nil), children[id]...)
		sort.Strings(next)
		for _, child := range next {
			indeg[child]--
			if indeg[child] == 0 {
				ready = append(ready, child)
			}
		}
		processed++
		if processed > len(nodes) {
			return nil, fmt.Errorf("cycle in historical event DAG at %s", target.EventID())
		}
	}
	return nil, fmt.Errorf("cycle in historical event DAG at %s", target.EventID())
}

func (r *historicalStateReader) anchorState(node *histNode) (map[historicalStateTuple]string, error) {
	if node.snapshot {
		return r.snapshotIDs(node)
	}
	if node.eventType != "m.room.create" || node.stateKey == nil || *node.stateKey != "" || len(node.auth) != 0 {
		return nil, fmt.Errorf("non-create event %s has no historical predecessors", node.id)
	}
	return map[historicalStateTuple]string{}, nil
}

func (r *historicalStateReader) snapshotIDs(node *histNode) (map[historicalStateTuple]string, error) {
	if len(node.before) > historicalStateMaxEvents {
		return nil, errors.New("historical snapshot exceeds event limit")
	}
	out := make(map[historicalStateTuple]string, len(node.before))
	for _, id := range node.before {
		if id == node.id {
			return nil, fmt.Errorf("event %s occurs in its own before-state", node.id)
		}
		light, err := r.lightByID(id)
		if err != nil {
			return nil, err
		}
		if light.pduLen == 0 {
			return nil, fmt.Errorf("historical event %s has no verifiable PDU", id)
		}
		if light.stateKey == nil {
			return nil, fmt.Errorf("historical state includes non-state event %s", id)
		}
		key := historicalStateTuple{light.eventType, *light.stateKey}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("historical snapshot contains conflicting tuple %s/%s", key.eventType, key.stateKey)
		}
		out[key] = id
	}
	return out, nil
}

func applyStateID(before map[historicalStateTuple]string, node *histNode) map[historicalStateTuple]string {
	if node.stateKey == nil {
		return before
	}
	out := make(map[historicalStateTuple]string, len(before)+1)
	key := historicalStateTuple{node.eventType, *node.stateKey}
	for tuple, id := range before {
		if tuple != key {
			out[tuple] = id
		}
	}
	out[key] = node.id
	return out
}

func (r *historicalStateReader) combinePrevState(id string, node *histNode, after map[string]map[historicalStateTuple]string) (map[historicalStateTuple]string, error) {
	if len(node.prev) == 1 {
		state, ok := after[node.prev[0]]
		if !ok {
			return nil, fmt.Errorf("cycle in historical event DAG at %s", id)
		}
		return state, nil
	}
	sets := make([][]gmsl.PDU, 0, len(node.prev))
	for _, prev := range node.prev {
		state, ok := after[prev]
		if !ok {
			return nil, fmt.Errorf("cycle in historical event DAG at %s", id)
		}
		pdus, err := r.loadStatePDUs(state)
		if err != nil {
			return nil, err
		}
		sets = append(sets, pdus)
	}
	auth, err := r.authChain(sets)
	if err != nil {
		return nil, err
	}
	resolved, err := gmsl.ResolveConflictsNew(r.version, sets, auth, matrixUserIDForSender, func(string) bool { return false })
	if err != nil {
		return nil, fmt.Errorf("resolve historical state for %s: %w", id, err)
	}
	out := make(map[historicalStateTuple]string, len(resolved))
	for _, pdu := range resolved {
		if pdu.StateKey() == nil {
			return nil, fmt.Errorf("historical state includes non-state event %s", pdu.EventID())
		}
		out[historicalStateTuple{pdu.Type(), *pdu.StateKey()}] = pdu.EventID()
	}
	return out, nil
}

func (r *historicalStateReader) materializeState(state map[historicalStateTuple]string, target gmsl.PDU) ([]gmsl.PDU, error) {
	pdus, err := r.loadStatePDUs(state)
	if err != nil {
		return nil, err
	}
	return validateHistoricalState(pdus, target)
}

func (r *historicalStateReader) loadStatePDUs(state map[historicalStateTuple]string) ([]gmsl.PDU, error) {
	if len(state) > historicalStateMaxEvents {
		return nil, errors.New("historical state exceeds event limit")
	}
	keys := make([]historicalStateTuple, 0, len(state))
	for key := range state {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].eventType != keys[j].eventType {
			return keys[i].eventType < keys[j].eventType
		}
		return keys[i].stateKey < keys[j].stateKey
	})
	out := make([]gmsl.PDU, 0, len(keys))
	for _, key := range keys {
		rec, err := r.load(state[key])
		if err != nil {
			return nil, err
		}
		out = append(out, rec.pdu)
	}
	return out, nil
}
