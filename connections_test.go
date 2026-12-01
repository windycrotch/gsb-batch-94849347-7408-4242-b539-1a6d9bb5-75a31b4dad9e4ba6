package gopher

import (
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestMaxConnectionsRejectedConnectionsDoNotHoldSlots verifies that when the server is full,
// rejected handshakes do not consume slots, and disconnecting an established connection frees a
// slot that a later connection can immediately use.
func TestMaxConnectionsRejectedConnectionsDoNotHoldSlots(t *testing.T) {
	ensureRoomType()
	const maxConns = 3
	s := testSettings(t, maxConns, "")
	startTestServer(t, s)
	defer func() { _ = ShutDown() }()

	// Fill the server to capacity.
	established := make([]*websocket.Conn, 0, maxConns)
	for i := 0; i < maxConns; i++ {
		c := waitForListener(t, s)
		established = append(established, c)
	}
	if ClientsConnected() != maxConns {
		t.Fatalf("expected %d connections, counter says %d", maxConns, ClientsConnected())
	}

	// Connections beyond the limit must be rejected with 413 and must not change the counter.
	for i := 0; i < 5; i++ {
		dialExpectRejected(t, s, 413)
	}
	if ClientsConnected() != maxConns {
		t.Fatalf("rejected connections leaked slots: counter=%d", ClientsConnected())
	}

	// Close one established connection and wait for its slot to be returned.
	established[0].Close()
	waitForCounter(t, maxConns-1)

	// A new connection can now take the freed slot.
	newConn := waitForListener(t, s)
	defer newConn.Close()
	waitForCounter(t, maxConns)

	// And the server is full again: another attempt is rejected without disturbing the count.
	dialExpectRejected(t, s, 413)
	waitForCounter(t, maxConns)

	// Tear down the rest.
	for _, c := range established[1:] {
		c.Close()
	}
	waitForCounter(t, 1) // only newConn remains
}

// TestConnectionSlotsReturnedOnReadErrors verifies a connection that dies mid-session returns its
// slot, including connections that never logged in.
func TestConnectionSlotsReturnedOnReadErrors(t *testing.T) {
	ensureRoomType()
	s := testSettings(t, 5, "")
	startTestServer(t, s)
	defer func() { _ = ShutDown() }()

	c1 := waitForListener(t, s)
	c2 := waitForListener(t, s)
	waitForCounter(t, 2)

	// Abruptly close both (one without ever logging in): the read loops must release their slots.
	c1.Close()
	c2.Close()
	waitForCounter(t, 0)

	// All capacity is available again.
	c3 := waitForListener(t, s)
	defer c3.Close()
	waitForCounter(t, 1)
}

// TestConnectCallbackRejectionReturnsSlot verifies a connection denied by the client connect
// callback does not permanently occupy a slot.
func TestConnectCallbackRejectionReturnsSlot(t *testing.T) {
	ensureRoomType()
	s := testSettings(t, 2, "")

	// Install a callback that rejects everything. It must be set before Start.
	if err := SetClientConnectCallback(func(w *http.ResponseWriter, r *http.Request) bool {
		return false
	}); err != nil {
		t.Fatalf("SetClientConnectCallback failed: %v", err)
	}

	startTestServer(t, s)
	defer func() {
		_ = ShutDown()
		clientConnectCallback = nil // avoid leaking this test's reject-all callback into others
	}()

	for i := 0; i < 4; i++ {
		dialExpectRejected(t, s, http.StatusForbidden)
	}
	if ClientsConnected() != 0 {
		t.Fatalf("callback-rejected connections held slots: counter=%d", ClientsConnected())
	}
}

// TestPausedServerRejectsConnectionsAndKeepsCountConsistent verifies that while paused, new
// connections are refused, and after resume the counter matches the real set of live connections.
func TestPausedServerRejectsConnectionsAndKeepsCountConsistent(t *testing.T) {
	ensureRoomType()
	s := testSettings(t, 4, "")
	startTestServer(t, s)
	defer func() { _ = ShutDown() }()

	c1 := waitForListener(t, s)
	c2 := waitForListener(t, s)
	waitForCounter(t, 2)

	// Pause: existing sockets get logged off/kicked, and new connections must be refused.
	Pause()
	if !stateIsFrozen() {
		t.Fatal("server did not enter paused state")
	}
	// Kicked connections' read loops should return their slots.
	waitForCounter(t, 0)

	for i := 0; i < 3; i++ {
		dialExpectRejected(t, s, http.StatusServiceUnavailable)
	}
	if ClientsConnected() != 0 {
		t.Fatalf("connections during pause leaked slots: counter=%d", ClientsConnected())
	}

	// Resume: new connections work again and are counted accurately.
	Resume()
	if stateIsFrozen() {
		t.Fatal("server did not resume")
	}
	c3 := waitForListener(t, s)
	defer c3.Close()
	c4 := waitForListener(t, s)
	defer c4.Close()
	waitForCounter(t, 2)

	// The old, kicked sockets closing (their readers already errored during pause) must not drive
	// the counter below the real live count.
	c1.Close()
	c2.Close()
	time.Sleep(100 * time.Millisecond)
	if ClientsConnected() != 2 {
		t.Fatalf("counter inconsistent after resume: got %d, want 2", ClientsConnected())
	}
}

// TestCounterNeverGoesNegative is a focused unit test on the counter's idempotent release.
func TestCounterNeverGoesNegative(t *testing.T) {
	c := connections{}
	// Releasing with no slots held must stay at zero.
	c.release()
	c.release()
	if c.conns != 0 {
		t.Fatalf("counter went negative or drifted: %d", c.conns)
	}
	if !c.add() {
		t.Fatal("add should succeed with no MaxConnections enforced in isolation setup")
	}
	c.release()
	c.release() // double release for the same logical connection
	if c.conns != 0 {
		t.Fatalf("double release drifted counter: %d", c.conns)
	}
}

// waitForCounter polls until ClientsConnected equals want, failing the test on timeout.
func waitForCounter(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ClientsConnected() == want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("connection counter did not reach %d, stuck at %d", want, ClientsConnected())
}
