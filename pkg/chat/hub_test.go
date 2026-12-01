package chat

import (
	"testing"
	"time"
)

func waitFor(t *testing.T, what string, cond func() bool) {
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

func newTestClient(hub *Hub, buf int) *Client {
	return &Client{Hub: hub, Send: make(chan []byte, buf)}
}

func mustRegister(t *testing.T, hub *Hub, c *Client) {
	t.Helper()
	select {
	case hub.register <- c:
	case <-time.After(time.Second):
		t.Fatal("register blocked")
	}
}

func TestUnregisterRemovesClientAndClosesSend(t *testing.T) {
	hub := NewHub()
	go hub.Run()
	defer hub.Stop()

	c := newTestClient(hub, 1)
	mustRegister(t, hub, c)
	waitFor(t, "client to be registered", func() bool { return hub.ClientCount() == 1 })

	select {
	case hub.unregister <- c:
	case <-time.After(time.Second):
		t.Fatal("unregister blocked")
	}
	waitFor(t, "client to be unregistered", func() bool { return hub.ClientCount() == 0 })

	select {
	case _, open := <-c.Send:
		if open {
			t.Fatal("Send channel should be closed after unregister")
		}
	case <-time.After(time.Second):
		t.Fatal("Send channel was not closed after unregister")
	}

	// Unregistering the same client again must be a no-op (no double close).
	select {
	case hub.unregister <- c:
	case <-time.After(time.Second):
		t.Fatal("second unregister blocked")
	}
	waitFor(t, "count to stay zero", func() bool { return hub.ClientCount() == 0 })
}

func TestBroadcastReachesAllClients(t *testing.T) {
	hub := NewHub()
	go hub.Run()
	defer hub.Stop()

	a := newTestClient(hub, 1)
	b := newTestClient(hub, 1)
	mustRegister(t, hub, a)
	mustRegister(t, hub, b)
	waitFor(t, "both clients registered", func() bool { return hub.ClientCount() == 2 })

	select {
	case hub.broadcast <- []byte("hello"):
	case <-time.After(time.Second):
		t.Fatal("broadcast blocked")
	}

	for name, c := range map[string]*Client{"a": a, "b": b} {
		select {
		case msg := <-c.Send:
			if string(msg) != "hello" {
				t.Fatalf("client %s got %q, want %q", name, msg, "hello")
			}
		case <-time.After(time.Second):
			t.Fatalf("client %s did not receive broadcast", name)
		}
	}
}

func TestBlockedReceiverDoesNotStallBroadcast(t *testing.T) {
	hub := NewHub()
	go hub.Run()
	defer hub.Stop()

	// Unbuffered Send and never drained: this client simulates a receiver
	// whose connection is stuck.
	blocked := newTestClient(hub, 0)
	fast := newTestClient(hub, 1)
	mustRegister(t, hub, blocked)
	mustRegister(t, hub, fast)
	waitFor(t, "both clients registered", func() bool { return hub.ClientCount() == 2 })

	done := make(chan struct{})
	go func() {
		defer close(done)
		hub.broadcast <- []byte("first")
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("broadcast call itself was stalled by the blocked client")
	}

	select {
	case msg := <-fast.Send:
		if string(msg) != "first" {
			t.Fatalf("fast client got %q, want %q", msg, "first")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked receiver stalled delivery to other clients")
	}

	// The blocked client must be dropped from the broadcast set.
	waitFor(t, "blocked client to be dropped", func() bool { return hub.ClientCount() == 1 })
	select {
	case _, open := <-blocked.Send:
		if open {
			t.Fatal("dropped client's Send channel should be closed")
		}
	case <-time.After(time.Second):
		t.Fatal("dropped client's Send channel was not closed")
	}

	// Broadcasting again still works for the remaining client.
	select {
	case hub.broadcast <- []byte("second"):
	case <-time.After(time.Second):
		t.Fatal("second broadcast blocked")
	}
	select {
	case msg := <-fast.Send:
		if string(msg) != "second" {
			t.Fatalf("fast client got %q, want %q", msg, "second")
		}
	case <-time.After(time.Second):
		t.Fatal("fast client did not receive second broadcast")
	}
}

func TestStopShutsDownHubAndClients(t *testing.T) {
	hub := NewHub()
	go hub.Run()

	c := newTestClient(hub, 1)
	mustRegister(t, hub, c)
	waitFor(t, "client registered", func() bool { return hub.ClientCount() == 1 })

	hub.Stop()
	hub.Stop() // must be idempotent

	select {
	case <-hub.Done():
	default:
		t.Fatal("Done channel should be closed after Stop")
	}

	select {
	case _, open := <-c.Send:
		if open {
			t.Fatal("Stop should close remaining clients' Send channels")
		}
	case <-time.After(time.Second):
		t.Fatal("Stop did not close remaining clients' Send channels")
	}

	waitFor(t, "client count to drop to zero", func() bool { return hub.ClientCount() == 0 })

	// Sends guarded with Done must never block, even after shutdown.
	broadcastDone := make(chan struct{})
	go func() {
		defer close(broadcastDone)
		select {
		case hub.broadcast <- []byte("late"):
		case <-hub.Done():
		}
	}()
	select {
	case <-broadcastDone:
	case <-time.After(time.Second):
		t.Fatal("guarded broadcast blocked after hub shutdown")
	}

	registerDone := make(chan struct{})
	go func() {
		defer close(registerDone)
		select {
		case hub.register <- newTestClient(hub, 1):
		case <-hub.Done():
		}
	}()
	select {
	case <-registerDone:
	case <-time.After(time.Second):
		t.Fatal("guarded register blocked after hub shutdown")
	}
}
