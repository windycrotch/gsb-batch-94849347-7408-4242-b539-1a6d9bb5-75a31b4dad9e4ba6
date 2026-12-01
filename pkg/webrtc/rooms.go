package webrtc

import (
	"crypto/sha256"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v3"

	"v/pkg/chat"
)

var (
	RoomsLock sync.RWMutex
	Rooms     = map[string]*Room{}
	Streams   = map[string]*Room{}
)

// Room holds the shared state for one meeting room and its associated live
// stream. Its lifetime is bound to the connections using it: every websocket
// entry point (peer, viewer, chat) must Acquire a reference and Release it
// when the connection ends. When the last reference is released the room and
// its stream mapping are removed and the chat hub is stopped, so a later
// visit to the same addresses starts from a completely fresh room.
type Room struct {
	Peers *Peers
	Hub   *chat.Hub

	uuid  string
	suuid string
	refs  int64
}

// StreamUUID derives the public stream id for a room id.
func StreamUUID(uuid string) string {
	h := sha256.New()
	h.Write([]byte(uuid))
	return fmt.Sprintf("%x", h.Sum(nil))
}

// UUID returns the room id this room was created for.
func (r *Room) UUID() string { return r.uuid }

// StreamUUID returns the stream id mapping to this room.
func (r *Room) StreamUUID() string { return r.suuid }

func newRoom(uuid string) *Room {
	hub := chat.NewHub()
	room := &Room{
		Peers: &Peers{TrackLocals: make(map[string]*webrtc.TrackLocalStaticRTP)},
		Hub:   hub,
		uuid:  uuid,
		suuid: StreamUUID(uuid),
	}
	go hub.Run()
	return room
}

// getOrCreateRoomLocked returns the room for uuid, creating it together with
// its stream mapping when it does not exist yet. Caller must hold RoomsLock.
func getOrCreateRoomLocked(uuid string) *Room {
	if room := Rooms[uuid]; room != nil {
		if _, ok := Streams[room.suuid]; !ok {
			Streams[room.suuid] = room
		}
		return room
	}

	room := newRoom(uuid)
	Rooms[uuid] = room
	Streams[room.suuid] = room
	return room
}

// GetOrCreateRoom returns the room for uuid, creating it if needed, without
// holding a reference. Used by the HTTP page handlers, which are stateless;
// the room is kept alive by the websocket connections the page opens.
func GetOrCreateRoom(uuid string) *Room {
	RoomsLock.Lock()
	defer RoomsLock.Unlock()
	return getOrCreateRoomLocked(uuid)
}

// AcquireRoom returns the room for uuid (creating it if needed) and holds a
// reference that the caller must release with Release when its connection
// ends.
func AcquireRoom(uuid string) *Room {
	RoomsLock.Lock()
	defer RoomsLock.Unlock()
	room := getOrCreateRoomLocked(uuid)
	atomic.AddInt64(&room.refs, 1)
	return room
}

// AcquireExistingRoom is like AcquireRoom but returns nil instead of creating
// a room when uuid is unknown.
func AcquireExistingRoom(uuid string) *Room {
	RoomsLock.Lock()
	defer RoomsLock.Unlock()
	room := Rooms[uuid]
	if room == nil {
		return nil
	}
	atomic.AddInt64(&room.refs, 1)
	return room
}

// AcquireStream returns the room behind the stream id suuid, or nil when no
// such stream exists. A non-nil room holds a reference that must be released.
func AcquireStream(suuid string) *Room {
	RoomsLock.Lock()
	defer RoomsLock.Unlock()
	room := Streams[suuid]
	if room == nil {
		return nil
	}
	atomic.AddInt64(&room.refs, 1)
	return room
}

// Release drops one reference to the room. When the last reference is gone
// the room and its stream mapping are deleted and the chat hub is stopped.
//
// The reference is dropped atomically before taking RoomsLock, and the
// deletion re-checks the count under the lock: a concurrent Acquire either
// happens before the deletion (and is seen by the re-check) or after it (and
// creates a brand new room). The pointer comparison guarantees a release can
// never delete a room that was re-created under the same id.
func (r *Room) Release() {
	if atomic.AddInt64(&r.refs, -1) > 0 {
		return
	}

	RoomsLock.Lock()
	defer RoomsLock.Unlock()
	if atomic.LoadInt64(&r.refs) > 0 {
		// Re-acquired concurrently; the room is still in use.
		return
	}
	if Rooms[r.uuid] == r {
		delete(Rooms, r.uuid)
	}
	if Streams[r.suuid] == r {
		delete(Streams, r.suuid)
	}
	r.Hub.Stop()
}
