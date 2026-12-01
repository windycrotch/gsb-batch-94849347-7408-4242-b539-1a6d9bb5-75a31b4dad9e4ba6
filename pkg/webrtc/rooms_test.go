package webrtc

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func resetRooms() {
	RoomsLock.Lock()
	for _, room := range Rooms {
		room.Hub.Stop()
	}
	Rooms = map[string]*Room{}
	Streams = map[string]*Room{}
	RoomsLock.Unlock()
}

func roomByUUID(uuid string) *Room {
	RoomsLock.RLock()
	defer RoomsLock.RUnlock()
	return Rooms[uuid]
}

func streamByUUID(suuid string) *Room {
	RoomsLock.RLock()
	defer RoomsLock.RUnlock()
	return Streams[suuid]
}

func mapsLen() (rooms, streams int) {
	RoomsLock.RLock()
	defer RoomsLock.RUnlock()
	return len(Rooms), len(Streams)
}

func waitForCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestAcquireRoomCreatesRoomAndStreamMapping(t *testing.T) {
	resetRooms()

	room := AcquireRoom("room-a")
	defer room.Release()

	if roomByUUID("room-a") != room {
		t.Fatal("room not registered in Rooms")
	}
	suuid := StreamUUID("room-a")
	if room.StreamUUID() != suuid {
		t.Fatalf("room stream id %q, want %q", room.StreamUUID(), suuid)
	}
	if streamByUUID(suuid) != room {
		t.Fatal("room not registered in Streams")
	}
}

func TestAcquireSameRoomSharesInstance(t *testing.T) {
	resetRooms()

	r1 := AcquireRoom("shared")
	r2 := AcquireRoom("shared")
	if r1 != r2 {
		t.Fatal("concurrent holders of one room id must share the same room")
	}

	r1.Release()
	if roomByUUID("shared") == nil {
		t.Fatal("room was cleaned up while a reference was still held")
	}
	r2.Release()
	if roomByUUID("shared") != nil {
		t.Fatal("room was not cleaned up after the last release")
	}
}

func TestLastReleaseCleansUpRoomStreamAndHub(t *testing.T) {
	resetRooms()

	room := AcquireRoom("doomed")
	suuid := room.StreamUUID()
	hub := room.Hub
	room.Release()

	if rooms, streams := mapsLen(); rooms != 0 || streams != 0 {
		t.Fatalf("expected empty maps after last release, got %d rooms %d streams", rooms, streams)
	}
	if roomByUUID("doomed") != nil || streamByUUID(suuid) != nil {
		t.Fatal("room or stream mapping survived the last release")
	}

	select {
	case <-hub.Done():
	case <-time.After(time.Second):
		t.Fatal("hub was not stopped when the room was cleaned up")
	}
}

func TestRecreateAfterCleanupGetsFreshState(t *testing.T) {
	resetRooms()

	old := AcquireRoom("recycle")
	old.Peers.AddViewer()
	oldSuuid := old.StreamUUID()
	old.Release()

	fresh := AcquireRoom("recycle")
	defer fresh.Release()

	if fresh == old {
		t.Fatal("re-created room must be a new instance")
	}
	if fresh.Hub == old.Hub {
		t.Fatal("re-created room must have a new chat hub")
	}
	if fresh.Peers == old.Peers {
		t.Fatal("re-created room must have new peers state")
	}
	if got := fresh.Peers.ViewerCount(); got != 0 {
		t.Fatalf("new room inherited viewer count %d, want 0", got)
	}
	if got := fresh.Hub.ClientCount(); got != 0 {
		t.Fatalf("new room inherited chat client count %d, want 0", got)
	}
	if fresh.StreamUUID() != oldSuuid {
		t.Fatal("stream id derivation must stay stable across re-creation")
	}
}

func TestAcquireStreamMissingReturnsNil(t *testing.T) {
	resetRooms()
	if room := AcquireStream("no-such-stream"); room != nil {
		t.Fatalf("expected nil for unknown stream, got %v", room)
	}
	if room := AcquireExistingRoom("no-such-room"); room != nil {
		t.Fatalf("expected nil for unknown room, got %v", room)
	}
}

func TestAcquireStreamHoldsRoomAlive(t *testing.T) {
	resetRooms()

	room := AcquireRoom("via-stream")
	suuid := room.StreamUUID()

	viaStream := AcquireStream(suuid)
	if viaStream != room {
		t.Fatal("AcquireStream must return the same room")
	}

	room.Release()
	if roomByUUID("via-stream") == nil {
		t.Fatal("room cleaned up while a stream reference was held")
	}

	viaStream.Release()
	if roomByUUID("via-stream") != nil {
		t.Fatal("room not cleaned up after stream reference released")
	}
}

func TestConcurrentAcquireReleaseConvergesToEmpty(t *testing.T) {
	resetRooms()

	const workers = 8
	const iterations = 200
	uuids := []string{"c1", "c2", "c3"}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				uuid := uuids[(id+j)%len(uuids)]
				room := AcquireRoom(uuid)
				// Also exercise the stream entry point on the same room.
				if s := AcquireStream(room.StreamUUID()); s != nil {
					s.Release()
				}
				room.Release()
			}
		}(i)
	}
	wg.Wait()

	if rooms, streams := mapsLen(); rooms != 0 || streams != 0 {
		t.Fatalf("expected all rooms cleaned up, got %d rooms %d streams", rooms, streams)
	}
}

func TestConcurrentViewerCountNeverNegative(t *testing.T) {
	p := &Peers{}

	const workers = 16
	const iterations = 500

	var wg sync.WaitGroup
	errCh := make(chan error, workers*iterations)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				p.AddViewer()
				if n := p.ViewerCount(); n < 0 {
					errCh <- fmt.Errorf("negative viewer count after add: %d", n)
				}
				p.RemoveViewer()
				if n := p.ViewerCount(); n < 0 {
					errCh <- fmt.Errorf("negative viewer count after remove: %d", n)
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if n := p.ViewerCount(); n != 0 {
		t.Fatalf("viewer count drifted: got %d, want 0", n)
	}
}

func TestRemoveConnectionIsIdempotent(t *testing.T) {
	p := &Peers{}
	// Removing a connection that was never added (or already removed) must
	// not corrupt the list or panic.
	p.RemoveConnection(nil)
	p.RemoveConnection(nil)
	if got := p.ConnectionCount(); got != 0 {
		t.Fatalf("connection count drifted: got %d, want 0", got)
	}
}
