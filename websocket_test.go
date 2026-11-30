package main

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// wsURL builds the websocket URL for a test server.
func wsURL(s *httptest.Server) string {
	return "ws" + strings.TrimPrefix(s.URL, "http") + "/websocket"
}

// dial connects a viewer to the test server.
func dial(t *testing.T, s *httptest.Server) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(s), nil)
	if nil != err {
		t.Fatalf("dial: %v", err)
	}
	return conn
}

// expectInit reads the first message and asserts it is the init segment.
func expectInit(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, data, err := conn.ReadMessage()
	if nil != err {
		t.Fatalf("read init: %v", err)
	}
	if _, ok := find(data, "ftyp"); !ok {
		t.Fatal("first message is not the initialization segment")
	}
	if _, ok := find(data, "moov"); !ok {
		t.Fatal("initialization segment missing moov")
	}
}

// readFragment reads one message and decodes it as a fragment.
func readFragment(t *testing.T, conn *websocket.Conn) fragmentInfo {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, data, err := conn.ReadMessage()
	if nil != err {
		t.Fatalf("read fragment: %v", err)
	}
	info, err := parseFragment(data)
	if nil != err {
		t.Fatalf("decode fragment: %v", err)
	}
	return info
}

// feed pushes a sequence of NAL units into the hub and waits for the hub to
// consume each one, so tests do not race the run loop.
func feed(t *testing.T, h *hub, nals ...[]byte) {
	t.Helper()
	for _, n := range nals {
		h.nals <- n
	}
}

// waitClients waits until the hub has exactly n registered viewers.
func waitClients(t *testing.T, h *hub, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.viewerCount() == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d viewers", n)
}

// TestWebsocketViewerFlow exercises a real websocket viewer end to end: it must
// not receive video until a keyframe, then see strictly increasing fragments.
func TestWebsocketViewerFlow(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	go h.run()
	defer h.close()

	srv := httptest.NewServer(newMux(h))
	defer srv.Close()

	conn := dial(t, srv)
	defer conn.Close()
	expectInit(t, conn)

	// Frames before any keyframe are not delivered.
	feed(t, h, makeNAL(nalTypeNonIDRCodedSlice, 1), makeNAL(7, 0x67))

	feed(t, h, makeNAL(nalTypeIDRCodedSlice, 2))
	first := readFragment(t, conn)
	if !first.isIDR || first.seq != 1 {
		t.Fatalf("first fragment seq=%d isIDR=%v, want seq=1 keyframe",
			first.seq, first.isIDR)
	}

	for i := 2; i <= 4; i++ {
		feed(t, h, makeNAL(nalTypeNonIDRCodedSlice, byte(i)))
		info := readFragment(t, conn)
		if info.seq != i {
			t.Fatalf("fragment %d seq=%d, want %d", i, info.seq, i)
		}
		if info.decodeTime != uint64(330*i) {
			t.Fatalf("fragment %d decodeTime=%d, want %d",
				i, info.decodeTime, 330*i)
		}
	}
}

// TestWebsocketDisconnectIsSafe closes a viewer and keeps other viewers alive.
func TestWebsocketDisconnectIsSafe(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	go h.run()
	defer h.close()

	srv := httptest.NewServer(newMux(h))
	defer srv.Close()

	leaving := dial(t, srv)
	expectInit(t, leaving)

	staying := dial(t, srv)
	expectInit(t, staying)
	waitClients(t, h, 2)

	// Start both streams.
	feed(t, h, makeNAL(nalTypeIDRCodedSlice, 1))
	readFragment(t, leaving)
	readFragment(t, staying)

	// The first viewer goes away.
	leaving.Close()
	waitClients(t, h, 1)

	// The remaining viewer keeps receiving an uninterrupted sequence.
	for i := 2; i <= 3; i++ {
		feed(t, h, makeNAL(nalTypeNonIDRCodedSlice, byte(i)))
		info := readFragment(t, staying)
		if info.seq != i {
			t.Fatalf("surviving viewer fragment %d seq=%d, want %d",
				i, info.seq, i)
		}
	}
}

// TestWebsocketReconnectFreshTimeline verifies a reconnect is a new playback:
// sequence restarts at 1 and no old frames leak in.
func TestWebsocketReconnectFreshTimeline(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	go h.run()
	defer h.close()

	srv := httptest.NewServer(newMux(h))
	defer srv.Close()

	conn := dial(t, srv)
	expectInit(t, conn)
	feed(t, h, makeNAL(nalTypeIDRCodedSlice, 1), makeNAL(nalTypeNonIDRCodedSlice, 2))
	if got := readFragment(t, conn); got.seq != 1 {
		t.Fatalf("first connection seq=%d, want 1", got.seq)
	}
	conn.Close()
	waitClients(t, h, 0)

	// Reconnect. It must wait for a keyframe and start again at sequence 1.
	conn2 := dial(t, srv)
	defer conn2.Close()
	expectInit(t, conn2)
	feed(t, h, makeNAL(nalTypeNonIDRCodedSlice, 3))
	feed(t, h, makeNAL(nalTypeIDRCodedSlice, 4))
	info := readFragment(t, conn2)
	if info.seq != 1 || !info.isIDR {
		t.Fatalf("reconnected viewer seq=%d isIDR=%v, want seq=1 keyframe",
			info.seq, info.isIDR)
	}
}

// TestConcurrentViewersNoCrosstalk registers, disconnects and reconnects many
// viewers at once while the stream runs. Every surviving viewer must see its
// own gapless, monotonically increasing sequence.
func TestConcurrentViewersNoCrosstalk(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	go h.run()
	defer h.close()

	srv := httptest.NewServer(newMux(h))
	defer srv.Close()

	const numStable = 4
	const numChurn = 12

	// Stable viewers stay connected for the whole test.
	stable := make([]*websocket.Conn, numStable)
	for i := range stable {
		stable[i] = dial(t, srv)
		expectInit(t, stable[i])
	}
	waitClients(t, h, numStable)

	// A churner connects, receives a frame or two, and disconnects.
	var churn sync.WaitGroup
	for i := 0; i < numChurn; i++ {
		churn.Add(1)
		go func() {
			defer churn.Done()
			conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), nil)
			if nil != err {
				return
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, _, err := conn.ReadMessage(); nil != err { // init
				return
			}
			// Read whatever arrives, then leave. The server must not crash
			// and the stable viewers must not notice.
			_, _, _ = conn.ReadMessage()
		}()
	}

	// Stable viewers read concurrently for the whole run, so they keep up
	// with the broadcast and must each see one contiguous sequence. The feed
	// loop below sends exactly feedFrames frames, every one of which reaches a
	// viewer that is still connected.
	const feedFrames = 200
	var readers sync.WaitGroup
	errs := make(chan error, numStable)
	for i, conn := range stable {
		readers.Add(1)
		go func(i int, conn *websocket.Conn) {
			defer readers.Done()
			prev := 0
			seen := 0
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			for seen < feedFrames {
				_, data, err := conn.ReadMessage()
				if nil != err {
					errs <- fmt.Errorf("viewer %d stopped after %d frames: %v",
						i, seen, err)
					return
				}
				info, err := parseFragment(data)
				if nil != err {
					errs <- fmt.Errorf("viewer %d: %v", i, err)
					return
				}
				if info.seq != prev+1 {
					errs <- fmt.Errorf("viewer %d seq jumped %d -> %d",
						i, prev, info.seq)
					return
				}
				prev = info.seq
				seen++
			}
		}(i, conn)
	}

	// Drive video at roughly real-time rate while the churn happens. Feeding
	// faster than a viewer can drain would legitimately drop it as slow, which
	// is not what this test is about.
	for i := 0; i < feedFrames; i++ {
		typ := byte(nalTypeNonIDRCodedSlice)
		if i%10 == 0 {
			typ = nalTypeIDRCodedSlice
		}
		h.nals <- makeNAL(typ, byte(i))
		time.Sleep(time.Millisecond)
	}

	readers.Wait()
	churn.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// All stable viewers are still registered after the churn.
	waitClients(t, h, numStable)
}
