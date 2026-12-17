package homeserver

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"
)

// Sliding sync connections are in-memory and scoped to a user, device and
// conn_id. Each connection remembers the sticky request, which rooms were
// already sent, and the list order needed to diff the next response.
// Idle connections are evicted so a client cannot grow this map without bound.

const (
	slidingSyncConnTTL      = 30 * time.Minute
	slidingSyncMaxPerDevice = 8
	slidingSyncMaxConns     = 4096
)

var (
	slidingConnTTL      = slidingSyncConnTTL
	slidingMaxPerDevice = slidingSyncMaxPerDevice
	slidingMaxConns     = slidingSyncMaxConns
	slidingConns        = newSlidingConnStore()
)

func newSlidingConnStore() *slidingConnStore {
	return &slidingConnStore{byKey: map[string]*slidingConn{}}
}

func resetSlidingSyncForTest() {
	slidingConnTTL = slidingSyncConnTTL
	slidingMaxPerDevice = slidingSyncMaxPerDevice
	slidingMaxConns = slidingSyncMaxConns
	slidingConns = newSlidingConnStore()
	slidingBeforeWait = nil
}

type slidingConnStore struct {
	mu    sync.Mutex
	byKey map[string]*slidingConn
}

type slidingGen struct {
	epoch        int
	acknowledged string
	issued       string
}

type slidingConn struct {
	userID   string
	deviceID string
	connID   string
	lastUsed atomic.Int64

	mu           sync.Mutex
	epoch        int
	acknowledged string
	issued       string
	hasPending   bool
	committed    slidingSnapshot
	pending      slidingSnapshot
}

type slidingSnapshot struct {
	streamPos int64
	sent      map[string]slidingSentRoom
	lists     map[string]slidingListMemory
	sticky    slidingSticky
}

type slidingSentRoom struct {
	TimelineLimit int
	StateFP       string
	Membership    string
	Name          string
	Avatar        string
	Direct        bool
	Bump          int64
	Notif         int64
	Highlight     int64
	Joined        int64
	Invited       int64
}

type slidingListMemory struct {
	Ranges  [][2]int
	Ordered []string
	Window  []string
	Count   int
	DefKey  string
}

type slidingSticky struct {
	Lists map[string]slidingListConfig
	Subs  map[string]slidingRoomSub
	Ext   slidingExtConfig
}

func slidingConnKey(userID, deviceID, connID string) string {
	return userID + "\n" + deviceID + "\n" + connID
}

func (c *slidingConn) touch() {
	c.lastUsed.Store(time.Now().UnixNano())
}

func (c *slidingConn) idle(now time.Time) bool {
	seen := c.lastUsed.Load()
	if seen == 0 {
		return false
	}
	return now.Sub(time.Unix(0, seen)) > slidingConnTTL
}

func (st *slidingConnStore) evictLocked(now time.Time) {
	for key, conn := range st.byKey {
		if conn.idle(now) {
			delete(st.byKey, key)
		}
	}
}

func (st *slidingConnStore) enforceCapsLocked(keep string) {
	if slidingMaxPerDevice > 0 {
		st.dropOldestLocked(func(conn *slidingConn) bool {
			keepConn := st.byKey[keep]
			return keepConn != nil && conn.userID == keepConn.userID && conn.deviceID == keepConn.deviceID
		}, slidingMaxPerDevice, keep)
	}
	if slidingMaxConns > 0 {
		st.dropOldestLocked(func(*slidingConn) bool { return true }, slidingMaxConns, keep)
	}
}

func (st *slidingConnStore) dropOldestLocked(match func(*slidingConn) bool, maxN int, keep string) {
	type item struct {
		key  string
		used int64
	}
	items := make([]item, 0)
	for key, conn := range st.byKey {
		if match(conn) {
			items = append(items, item{key: key, used: conn.lastUsed.Load()})
		}
	}
	if len(items) <= maxN {
		return
	}
	for i := 1; i < len(items); i++ {
		j := i
		for j > 0 && items[j].used < items[j-1].used {
			items[j], items[j-1] = items[j-1], items[j]
			j--
		}
	}
	extra := len(items) - maxN
	for _, it := range items {
		if extra == 0 {
			return
		}
		if it.key == keep {
			continue
		}
		delete(st.byKey, it.key)
		extra--
	}
}

// connFor returns the connection for this device. A pos that arrives after the
// connection was evicted is unknown so the client restarts from a full sync.
func (st *slidingConnStore) connFor(userID, deviceID, connID, pos string) (*slidingConn, *MatrixError) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	st.evictLocked(now)
	key := slidingConnKey(userID, deviceID, connID)
	conn := st.byKey[key]
	if conn == nil {
		if pos != "" {
			return nil, &MatrixError{ErrCode: "M_UNKNOWN_POS", Error: "Unknown position token"}
		}
		conn = &slidingConn{userID: userID, deviceID: deviceID, connID: connID}
		conn.touch()
		st.byKey[key] = conn
		st.enforceCapsLocked(key)
		if st.byKey[key] == nil {
			return nil, &MatrixError{ErrCode: "M_LIMIT_EXCEEDED", Error: "Too many sliding sync connections"}
		}
	}
	conn.touch()
	return conn, nil
}

func (c *slidingConn) begin(pos string) (slidingSnapshot, slidingGen, *MatrixError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pos == "" {
		return slidingSnapshot{}, slidingGen{epoch: c.epoch, acknowledged: c.acknowledged, issued: c.issued}, nil
	}
	if c.hasPending && pos == c.issued {
		c.committed = cloneSnapshot(c.pending)
		c.acknowledged = pos
		c.hasPending = false
		return cloneSnapshot(c.committed), slidingGen{epoch: c.epoch, acknowledged: c.acknowledged, issued: c.issued}, nil
	}
	if pos == c.acknowledged && c.acknowledged != "" {
		return cloneSnapshot(c.committed), slidingGen{epoch: c.epoch, acknowledged: c.acknowledged, issued: c.issued}, nil
	}
	return slidingSnapshot{}, slidingGen{}, &MatrixError{ErrCode: "M_UNKNOWN_POS", Error: "Unknown position token"}
}

func (c *slidingConn) current(gen slidingGen) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch == gen.epoch && c.acknowledged == gen.acknowledged && c.issued == gen.issued
}

func (c *slidingConn) finish(gen slidingGen, next slidingSnapshot) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != gen.epoch || c.acknowledged != gen.acknowledged || c.issued != gen.issued {
		return "", false
	}
	pos, err := newSlidingPos()
	if err != nil {
		return "", false
	}
	c.epoch++
	c.pending = next
	c.hasPending = true
	c.issued = pos
	c.touch()
	return pos, true
}

func newSlidingPos() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "p" + hex.EncodeToString(buf), nil
}

func slidingConnCount() int {
	slidingConns.mu.Lock()
	defer slidingConns.mu.Unlock()
	return len(slidingConns.byKey)
}

func cloneSnapshot(in slidingSnapshot) slidingSnapshot {
	return slidingSnapshot{
		streamPos: in.streamPos,
		sent:      cloneSentRooms(in.sent),
		lists:     cloneListMemory(in.lists),
		sticky:    cloneSticky(in.sticky),
	}
}

func cloneSentRooms(in map[string]slidingSentRoom) map[string]slidingSentRoom {
	if in == nil {
		return map[string]slidingSentRoom{}
	}
	out := make(map[string]slidingSentRoom, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneListMemory(in map[string]slidingListMemory) map[string]slidingListMemory {
	if in == nil {
		return map[string]slidingListMemory{}
	}
	out := make(map[string]slidingListMemory, len(in))
	for key, value := range in {
		value.Ranges = append([][2]int(nil), value.Ranges...)
		value.Ordered = append([]string(nil), value.Ordered...)
		value.Window = append([]string(nil), value.Window...)
		out[key] = value
	}
	return out
}

func cloneSticky(in slidingSticky) slidingSticky {
	return slidingSticky{
		Lists: cloneListConfigs(in.Lists),
		Subs:  cloneRoomSubs(in.Subs),
		Ext:   cloneExtConfig(in.Ext),
	}
}
