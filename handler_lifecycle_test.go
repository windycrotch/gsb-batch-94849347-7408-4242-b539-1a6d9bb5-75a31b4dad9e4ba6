package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newStreamTestServer wires the real handler to a fake process chain and
// records every started StreamResult so tests can assert process cleanup.
func newStreamTestServer(t *testing.T, ytdlpPath, ffmpegPath string) (server *httptest.Server, appCancel context.CancelFunc, streams *sync.Map) {
	t.Helper()

	appCtx, cancel := context.WithCancel(context.Background())
	streams = &sync.Map{}
	y := newFakeYtDlp(ytdlpPath, ffmpegPath)
	y.OnStart = func(r *StreamResult) {
		streams.Store(r, struct{}{})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/stream", NewStreamHandlerWithContext(appCtx, y))
	mux.HandleFunc("/health", HealthHandler)
	server = httptest.NewServer(mux)

	t.Cleanup(func() {
		cancel()
		server.Close()
	})
	return server, cancel, streams
}

func streamURL(server *httptest.Server) string {
	return server.URL + "/stream?url=https://example.com/watch?v=test"
}

func assertAllStreamsReaped(t *testing.T, streams *sync.Map) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		leaked := 0
		streams.Range(func(key, _ any) bool {
			r := key.(*StreamResult)
			if processAlive(r.YtDlpPID()) || processAlive(r.FFmpegPID()) {
				leaked++
			}
			return true
		})
		if leaked == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	streams.Range(func(key, _ any) bool {
		r := key.(*StreamResult)
		t.Errorf("process leak: yt-dlp pid=%d alive=%v, ffmpeg pid=%d alive=%v",
			r.YtDlpPID(), processAlive(r.YtDlpPID()),
			r.FFmpegPID(), processAlive(r.FFmpegPID()))
		return true
	})
}

// TestHandler_NormalPlayback: full request returns 200, all bytes, and leaves
// no processes behind.
func TestHandler_NormalPlayback(t *testing.T) {
	server, _, streams := newStreamTestServer(t, testBins.YtDlpOK, testBins.FFmpegOK)

	resp, err := http.Get(streamURL(server))
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mpeg" {
		t.Errorf("Content-Type = %q, want audio/mpeg", ct)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if len(body) != 256*1024 {
		t.Errorf("body size = %d, want %d", len(body), 256*1024)
	}

	if !waitForCondition(3*time.Second, func() bool {
		allDead := true
		streams.Range(func(key, _ any) bool {
			r := key.(*StreamResult)
			if processAlive(r.YtDlpPID()) || processAlive(r.FFmpegPID()) {
				allDead = false
			}
			return true
		})
		return allDead
	}) {
		t.Fatal("child processes survived a completed request")
	}
	assertAllStreamsReaped(t, streams)
}

// TestHandler_UpstreamFailsBeforeAnyByte: the caller must see an explicit
// failure status, not a 200 with an empty body.
func TestHandler_UpstreamFailsBeforeAnyByte(t *testing.T) {
	server, _, streams := newStreamTestServer(t, testBins.YtDlpFail, testBins.FFmpegOK)

	resp, err := http.Get(streamURL(server))
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	body, _ := io.ReadAll(resp.Body)
	if len(body) == 0 {
		t.Error("failure response should carry an error message")
	}
	assertAllStreamsReaped(t, streams)
}

// TestHandler_FFmpegFailsBeforeAnyByte: same guarantee when ffmpeg is the
// failing side.
func TestHandler_FFmpegFailsBeforeAnyByte(t *testing.T) {
	server, _, streams := newStreamTestServer(t, testBins.YtDlpSlow, testBins.FFmpegFail)

	resp, err := http.Get(streamURL(server))
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	assertAllStreamsReaped(t, streams)
}

// TestHandler_ClientDisconnectsMidStream: abandoning the response must kill
// and reap both processes promptly even though the mock source streams forever.
func TestHandler_ClientDisconnectsMidStream(t *testing.T) {
	server, _, streams := newStreamTestServer(t, testBins.YtDlpSlow, testBins.FFmpegOK)

	resp, err := http.Get(streamURL(server))
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}

	// Read a little to prove bytes are flowing, then abandon the request.
	buf := make([]byte, 16*1024)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatalf("initial read: %v", err)
	}
	resp.Body.Close()

	if !waitForCondition(5*time.Second, func() bool {
		allDead := true
		streams.Range(func(key, _ any) bool {
			r := key.(*StreamResult)
			if processAlive(r.YtDlpPID()) || processAlive(r.FFmpegPID()) {
				allDead = false
			}
			return true
		})
		return allDead
	}) {
		t.Fatal("child processes survived a client disconnect")
	}
	assertAllStreamsReaped(t, streams)
}

// TestHandler_ConcurrentStreams: many simultaneous requests each get their
// own process pair and every pair is cleaned up independently.
func TestHandler_ConcurrentStreams(t *testing.T) {
	const n = 8
	server, _, streams := newStreamTestServer(t, testBins.YtDlpOK, testBins.FFmpegOK)

	var wg sync.WaitGroup
	var failures int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(streamURL(server))
			if err != nil {
				atomic.StoreInt32(&failures, 1)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				atomic.StoreInt32(&failures, 1)
				return
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil || len(body) != 256*1024 {
				atomic.StoreInt32(&failures, 1)
			}
		}()
	}
	wg.Wait()

	if atomic.LoadInt32(&failures) != 0 {
		t.Fatal("one or more concurrent requests failed")
	}
	if count := syncMapLen(streams); count != n {
		t.Errorf("recorded %d streams, want %d", count, n)
	}
	assertAllStreamsReaped(t, streams)
}

// TestHandler_ShutdownCancelsInFlightStreams: long-running streams are
// cancelled and reaped when the application context is cancelled (the same
// thing a SIGTERM triggers in main).
func TestHandler_ShutdownCancelsInFlightStreams(t *testing.T) {
	server, appCancel, streams := newStreamTestServer(t, testBins.YtDlpSlow, testBins.FFmpegOK)

	const n = 4
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(streamURL(server))
			if err != nil {
				return // server shutting down: acceptable
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
		}()
	}

	// Wait until all streams have started, then shut the application down.
	if !waitForCondition(3*time.Second, func() bool { return syncMapLen(streams) == n }) {
		t.Fatalf("only %d of %d streams started", syncMapLen(streams), n)
	}

	start := time.Now()
	appCancel()

	// Drain whatever the clients still hold so the handlers can finish.
	wg.Wait()

	if !waitForCondition(5*time.Second, func() bool {
		allDead := true
		streams.Range(func(key, _ any) bool {
			r := key.(*StreamResult)
			if processAlive(r.YtDlpPID()) || processAlive(r.FFmpegPID()) {
				allDead = false
			}
			return true
		})
		return allDead
	}) {
		t.Fatal("in-flight streams were not reaped on shutdown")
	}
	if elapsed := time.Since(start); elapsed > shutdownTimeout {
		t.Errorf("shutdown cleanup took %v, must be bounded", elapsed)
	}
	assertAllStreamsReaped(t, streams)
}

// TestHandler_ShutdownIsBounded: even with a long-lived stream that would run
// forever, cancelling the application context (the same thing a SIGTERM does
// in main) reaps every child process within the bounded grace period instead
// of waiting forever.
func TestHandler_ShutdownIsBounded(t *testing.T) {
	server, appCancel, streams := newStreamTestServer(t, testBins.YtDlpSlow, testBins.FFmpegHang)

	clientDone := make(chan struct{})
	go func() {
		resp, err := http.Get(streamURL(server))
		if err != nil {
			close(clientDone)
			return
		}
		defer resp.Body.Close()
		// Drain until the server-side shutdown tears the stream down.
		io.Copy(io.Discard, resp.Body)
		close(clientDone)
	}()

	// Wait for the stream to start and prove both processes are alive.
	var r *StreamResult
	if !waitForCondition(3*time.Second, func() bool {
		var found bool
		streams.Range(func(key, _ any) bool {
			r = key.(*StreamResult)
			found = true
			return false
		})
		return found
	}) {
		t.Fatal("stream never started")
	}
	if !waitForCondition(2*time.Second, func() bool {
		return processAlive(r.YtDlpPID()) && processAlive(r.FFmpegPID())
	}) {
		t.Fatal("mock processes never became alive")
	}

	// Trigger application shutdown and assert the cleanup is bounded.
	start := time.Now()
	appCancel()

	select {
	case <-clientDone:
	case <-time.After(shutdownTimeout + 3*time.Second):
		t.Fatal("client request did not return after bounded shutdown")
	}
	if elapsed := time.Since(start); elapsed > shutdownTimeout+3*time.Second {
		t.Fatalf("shutdown path waited %v, must be bounded", elapsed)
	}
	assertAllStreamsReaped(t, streams)
}

// TestHandler_RepeatedRequestsCleanupEachTime makes sure cleanup state never
// leaks between independent requests.
func TestHandler_RepeatedRequestsCleanupEachTime(t *testing.T) {
	server, _, streams := newStreamTestServer(t, testBins.YtDlpOK, testBins.FFmpegOK)

	for i := 0; i < 5; i++ {
		resp, err := http.Get(streamURL(server) + fmt.Sprintf("&n=%d", i))
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || len(body) != 256*1024 {
			t.Fatalf("request %d bad body: len=%d err=%v", i, len(body), err)
		}
	}
	assertAllStreamsReaped(t, streams)
}

func syncMapLen(m *sync.Map) int {
	count := 0
	m.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}
