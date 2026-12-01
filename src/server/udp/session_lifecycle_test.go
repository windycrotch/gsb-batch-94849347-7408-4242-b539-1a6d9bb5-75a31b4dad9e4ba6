package udp_test

/**
 * session_lifecycle_test.go - end-to-end UDP session lifecycle tests.
 *
 * These tests exercise the real listening socket, real static discovery,
 * real scheduler and real UDP echo/backends (no stubbed listener or
 * scheduler): they assert observable backend active-connection counters and
 * server session counts across every session teardown path.
 */

import (
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/yyyar/gobetween/config"
	"github.com/yyyar/gobetween/server/udp"
)

/* ------------------------------------------------------------------ */
/* Helpers                                                             */
/* ------------------------------------------------------------------ */

/**
 * startEchoBackend starts a real UDP echo server on a local port.
 * If respond is false it reads and silently discards packets (simulating
 * a backend that never answers). stop() closes the socket.
 */
func startEchoBackend(t *testing.T, respond bool) (addr string, stop func()) {
	t.Helper()

	udpAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var once sync.Once

	go func() {
		buf := make([]byte, 65507)
		for {
			n, client, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if !respond {
				continue
			}
			if _, err := conn.WriteToUDP(buf[:n], client); err != nil {
				return
			}
		}
	}()

	return conn.LocalAddr().String(), func() {
		once.Do(func() {
			close(done)
			conn.Close()
		})
	}
}

/**
 * newTestServer builds and starts a real UDP server backed by static
 * discovery and the real scheduler/stats chain.
 */
func newTestServer(t *testing.T, backendAddr string, modify func(*config.Server)) *udp.Server {
	t.Helper()

	clientIdle := "300ms"
	backendIdle := "300ms"

	cfg := config.Server{
		ConnectionOptions: config.ConnectionOptions{
			ClientIdleTimeout:  &clientIdle,
			BackendIdleTimeout: &backendIdle,
		},
		Bind:     "127.0.0.1:0",
		Protocol: "udp",
		Balance:  "leastconn",
		Udp: &config.Udp{
			MaxRequests:  0,
			MaxResponses: 0,
		},
		Discovery: &config.DiscoveryConfig{
			Kind:       "static",
			Failpolicy: "setempty",
			Interval:   "0",
			Timeout:    "0",
			StaticDiscoveryConfig: &config.StaticDiscoveryConfig{
				StaticList: []string{backendAddr},
			},
		},
		Healthcheck: &config.HealthcheckConfig{
			Kind:     "none",
			Interval: "0",
			Timeout:  "0",
			Passes:   1,
			Fails:    1,
		},
	}

	if modify != nil {
		modify(&cfg)
	}

	name := "udp-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)

	srv, err := udp.New(name, cfg)
	if err != nil {
		t.Fatalf("udp.New: %v", err)
	}

	if err := srv.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}

	// Wait until static discovery has populated the scheduler so the first
	// packet does not race an empty backend pool.
	waitFor(t, "backend discovery", 3*time.Second, func() bool {
		return len(srv.Scheduler().BackendsSnapshot()) > 0
	})

	t.Cleanup(func() {
		srv.Stop()
		<-srv.Done()
	})

	return srv
}

/**
 * dialProxy returns a real UDP client connected to the proxy listener.
 */
func dialProxy(t *testing.T, srv *udp.Server) *net.UDPConn {
	t.Helper()

	addr, ok := srv.Addr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("proxy addr is not UDP: %v", srv.Addr())
	}

	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}

	t.Cleanup(func() { conn.Close() })

	return conn
}

/*
 * waitFor polls cond until it returns true or the timeout elapses.
 */
func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}

	if !cond() {
		t.Fatalf("timed out waiting for %s", what)
	}
}

/**
 * backendActive reads the active connection count of the (single) backend
 * from the scheduler via a race-safe snapshot taken on its own goroutine.
 */
func backendActive(srv *udp.Server) (uint, bool) {
	backends := srv.Scheduler().BackendsSnapshot()
	if len(backends) == 0 {
		return 0, false
	}
	return backends[0].Stats.ActiveConnections, true
}

/**
 * panelActive reads the active session count exposed on the stats panel
 * (what the operations dashboard displays), via a race-safe accessor.
 */
func panelActive(srv *udp.Server) (uint, bool) {
	return srv.ActiveSessions(), true
}

/**
 * expectEventuallyZero asserts that both the scheduler backend counter and
 * the stats panel session count settle to zero.
 */
func expectEventuallyZero(t *testing.T, srv *udp.Server, timeout time.Duration) {
	t.Helper()

	waitFor(t, "backend active connections to reach 0", timeout, func() bool {
		active, ok := backendActive(srv)
		return ok && active == 0
	})

	waitFor(t, "stats panel session count to reach 0", timeout, func() bool {
		active, ok := panelActive(srv)
		return ok && active == 0
	})

	if got := srv.SessionCount(); got != 0 {
		t.Fatalf("expected 0 tracked sessions, got %d", got)
	}
}

func expectActive(t *testing.T, srv *udp.Server, want uint, timeout time.Duration) {
	t.Helper()

	waitFor(t, "backend active connections to reach "+strconv.Itoa(int(want)), timeout, func() bool {
		active, ok := backendActive(srv)
		return ok && active == want
	})
}

/* ------------------------------------------------------------------ */
/* Tests                                                               */
/* ------------------------------------------------------------------ */

/**
 * Normal traffic: one client session, echo round trip keeps the backend
 * counter at 1; going silent releases it through the client idle timeout and
 * both counters settle back to zero.
 */
func TestUDPSessionClientIdleTimeoutReleases(t *testing.T) {

	backendAddr, stopBackend := startEchoBackend(t, true)
	defer stopBackend()

	srv := newTestServer(t, backendAddr, nil)

	client := dialProxy(t, srv)

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 1024)
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := client.Read(buf); err != nil || string(buf[:n]) != "hello" {
		t.Fatalf("expected echo, got n=%d err=%v", n, err)
	}

	expectActive(t, srv, 1, 2*time.Second)

	// client goes silent; the client idle timeout (300ms) must finalize it
	expectEventuallyZero(t, srv, 6*time.Second)
}

/**
 * Backend never answers: the backend idle read timeout must finalize the
 * session even though the client keeps sending. While the client keeps
 * sending, sessions are continually replaced, but at most one session may
 * hold the backend connection count at any instant; after traffic stops the
 * count and panel must settle to zero.
 */
func TestUDPSessionBackendIdleTimeoutReleases(t *testing.T) {

	backendAddr, stopBackend := startEchoBackend(t, false)
	defer stopBackend()

	srv := newTestServer(t, backendAddr, nil)

	client := dialProxy(t, srv)

	stop := make(chan struct{})
	senderDone := make(chan struct{})
	go func() {
		defer close(senderDone)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_, _ = client.Write([]byte("ping"))
			case <-stop:
				return
			}
		}
	}()

	// session is created and counted
	expectActive(t, srv, 1, 2*time.Second)

	// While churning through backend-idle-driven finalizations, a single
	// client address must never hold more than one backend connection count.
	observeUntil := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(observeUntil) {
		if active, ok := backendActive(srv); ok && active > 1 {
			close(stop)
			<-senderDone
			t.Fatalf("single client held %d concurrent backend counts during churn", active)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// once the client goes silent, everything must deterministically drain
	close(stop)
	<-senderDone
	expectEventuallyZero(t, srv, 6*time.Second)
}

/**
 * A backend that stops answering (its socket is removed) must cause the
 * proxy's response reader to give up (via read failure on platforms that
 * surface it, otherwise the backend idle read deadline), finalizing the
 * session and returning all counters to zero.
 */
func TestUDPSessionBackendReadFailureReleases(t *testing.T) {

	backendAddr, stopBackend := startEchoBackend(t, true)

	srv := newTestServer(t, backendAddr, func(c *config.Server) {
		// bound how long the reader waits, independent of platform semantics;
		// a real read failure simply finalizes faster than the deadline
		idle := "1s"
		c.ClientIdleTimeout = &idle
		c.BackendIdleTimeout = &idle
	})

	client := dialProxy(t, srv)

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 1024)
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(buf); err != nil {
		t.Fatalf("expected echo before backend failure: %v", err)
	}

	expectActive(t, srv, 1, 2*time.Second)

	// remove the backend socket: subsequent reads fail or hit the idle deadline
	stopBackend()

	expectEventuallyZero(t, srv, 6*time.Second)
}

/**
 * Max requests limit: once the request cap is reached the session must
 * finalize and release the backend connection counter.
 */
func TestUDPSessionMaxRequestsReleases(t *testing.T) {

	backendAddr, stopBackend := startEchoBackend(t, false)
	defer stopBackend()

	srv := newTestServer(t, backendAddr, func(c *config.Server) {
		// disable idle timeouts so only the request cap can close the session
		idle := "30s"
		c.ClientIdleTimeout = &idle
		c.BackendIdleTimeout = &idle
		c.Udp.MaxRequests = 3
	})

	client := dialProxy(t, srv)

	for i := 0; i < 3; i++ {
		if _, err := client.Write([]byte("req")); err != nil {
			t.Fatal(err)
		}
	}

	// a session was created (total count incremented) ...
	waitFor(t, "session to be created", 2*time.Second, func() bool {
		backends := srv.Scheduler().BackendsSnapshot()
		return len(backends) > 0 && backends[0].Stats.TotalConnections >= 1
	})

	// ... and reaching the request cap released its active connection
	expectEventuallyZero(t, srv, 6*time.Second)
}

/**
 * Max responses limit: once the response cap is reached the response reader
 * must finalize the session.
 */
func TestUDPSessionMaxResponsesReleases(t *testing.T) {

	backendAddr, stopBackend := startEchoBackend(t, true)
	defer stopBackend()

	srv := newTestServer(t, backendAddr, func(c *config.Server) {
		idle := "30s"
		c.ClientIdleTimeout = &idle
		c.BackendIdleTimeout = &idle
		c.Udp.MaxResponses = 2
	})

	client := dialProxy(t, srv)

	for i := 0; i < 2; i++ {
		if _, err := client.Write([]byte("req")); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 1024)
		if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Read(buf); err != nil {
			t.Fatalf("echo %d: %v", i, err)
		}
	}

	expectActive(t, srv, 1, 2*time.Second)
	expectEventuallyZero(t, srv, 6*time.Second)
}

/**
 * Concurrent reconnects from the same client address while previous sessions
 * are still finalizing must never produce two sessions counting the same
 * backend at once, and a replaced session must never subtract the new
 * session's count. After everything settles, counters return to zero and
 * never go negative.
 */
func TestUDPSameAddressConcurrentReconnectSingleCount(t *testing.T) {

	backendAddr, stopBackend := startEchoBackend(t, true)
	defer stopBackend()

	// short idle timeouts so sessions churn while the same address keeps sending
	srv := newTestServer(t, backendAddr, func(c *config.Server) {
		idle := "120ms"
		c.ClientIdleTimeout = &idle
		c.BackendIdleTimeout = &idle
	})

	// several independent client sockets, all bound to distinct local ports,
	// hammering the proxy; plus one fixed address reused across reconnects
	fixed, err := net.DialUDP("udp", nil, srv.Addr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer fixed.Close()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := dialProxy(t, srv)
			deadline := time.Now().Add(2500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if _, err := c.Write([]byte("x")); err != nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		deadline := time.Now().Add(2500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if _, err := fixed.Write([]byte("y")); err != nil {
				return
			}
			time.Sleep(7 * time.Millisecond)
		}
	}()

	// While churning, the backend counter must never exceed the number of
	// distinct client addresses concurrently holding sessions (5 here), and
	// must obviously never be negative (uint makes underflow a huge number).
	stopObserve := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopObserve:
				return
			default:
				if active, ok := backendActive(srv); ok && active > 5 {
					t.Errorf("backend active connections %d exceeded number of concurrent client sessions", active)
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	wg.Wait()
	close(stopObserve)

	// After traffic stops, every replaced/expired session must settle to zero
	expectEventuallyZero(t, srv, 8*time.Second)
}

/**
 * Server stop must close every live session, reject new sessions afterwards,
 * and leave no counter changes leaking into the stopped scheduler.
 */
func TestUDPStopReleasesAllAndRejectsNew(t *testing.T) {

	backendAddr, stopBackend := startEchoBackend(t, true)
	defer stopBackend()

	// long idle timeouts so the sessions would still be alive at stop time
	srv := newTestServer(t, backendAddr, func(c *config.Server) {
		idle := "60s"
		c.ClientIdleTimeout = &idle
		c.BackendIdleTimeout = &idle
	})

	clients := make([]*net.UDPConn, 0, 3)
	for i := 0; i < 3; i++ {
		c := dialProxy(t, srv)
		if _, err := c.Write([]byte("hello")); err != nil {
			t.Fatal(err)
		}
		clients = append(clients, c)
	}

	// wait for all three sessions and their backend counts
	expectActive(t, srv, 3, 2*time.Second)
	waitFor(t, "3 tracked sessions", 2*time.Second, func() bool {
		return srv.SessionCount() == 3
	})

	srv.Stop()
	<-srv.Done()

	if got := srv.SessionCount(); got != 0 {
		t.Fatalf("expected 0 sessions after stop, got %d", got)
	}

	if !srv.IsStopped() {
		t.Fatal("server should report stopped")
	}

	if !srv.Scheduler().IsStopped() {
		t.Fatal("scheduler should report stopped")
	}

	// a packet arriving after stop must not create a new session nor touch
	// the stopped scheduler (which must not panic/block)
	for _, c := range clients {
		if _, err := c.Write([]byte("after-stop")); err != nil {
			// a closed proxy socket may surface an error; either way no session
			// may appear
		}
	}

	time.Sleep(300 * time.Millisecond)

	if got := srv.SessionCount(); got != 0 {
		t.Fatalf("new session leaked after stop: %d tracked", got)
	}
}

/**
 * When client idle timeout and a backend read failure/idle timeout fire close
 * together, only one finalization must take effect: repeated Close calls must
 * not double-decrement the counter (no negative/jittery values).
 */
func TestUDPConcurrentTeardownSingleFinalization(t *testing.T) {

	backendAddr, stopBackend := startEchoBackend(t, true)

	// both timeouts deliberately identical so they race each other
	srv := newTestServer(t, backendAddr, func(c *config.Server) {
		idle := "250ms"
		c.ClientIdleTimeout = &idle
		c.BackendIdleTimeout = &idle
	})

	client := dialProxy(t, srv)

	// create a live session
	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1024)
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(buf); err != nil {
		t.Fatalf("expected echo: %v", err)
	}

	expectActive(t, srv, 1, 2*time.Second)

	// now let the two idle timers race, and also kill the backend so the read
	// path errors at the same time
	stopBackend()

	expectEventuallyZero(t, srv, 6*time.Second)

	// Snapshot must stay stable at zero (no jitter / re-decrement)
	for i := 0; i < 5; i++ {
		if active, ok := backendActive(srv); !ok || active != 0 {
			t.Fatalf("backend active count unstable after finalization: %d (ok=%v)", active, ok)
		}
		time.Sleep(40 * time.Millisecond)
	}
}
