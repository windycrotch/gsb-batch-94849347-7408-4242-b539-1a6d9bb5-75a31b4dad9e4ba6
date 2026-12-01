package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// startRealStreamServer starts a plain http.Server (not httptest) wired to
// the fake process chain, so tests can drive the exact server.Shutdown path
// used by main(). It returns the base URL and a shutdown function.
func startRealStreamServer(t *testing.T, ytdlpPath, ffmpegPath string) (string, func(context.Context) error, *sync.Map) {
	t.Helper()

	appCtx, appCancel := context.WithCancel(context.Background())
	streams := &sync.Map{}
	y := newFakeYtDlp(ytdlpPath, ffmpegPath)
	y.OnStart = func(r *StreamResult) { streams.Store(r, struct{}{}) }

	mux := http.NewServeMux()
	mux.HandleFunc("/stream", NewStreamHandlerWithContext(appCtx, y))
	mux.HandleFunc("/health", HealthHandler)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		appCancel()
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)

	baseURL := "http://" + ln.Addr().String()
	shutdown := func(ctx context.Context) error {
		appCancel()
		return srv.Shutdown(ctx)
	}
	t.Cleanup(func() {
		appCancel()
		srv.Close()
	})
	return baseURL, shutdown, streams
}

// TestRealServer_GracefulShutdownBounded drives in-flight streams through a
// real http.Server and proves Shutdown returns within the bounded window and
// every child process is reaped.
func TestRealServer_GracefulShutdownBounded(t *testing.T) {
	baseURL, shutdown, streams := startRealStreamServer(
		t, testBins.YtDlpSlow, testBins.FFmpegOK)

	const n = 3
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(baseURL + "/stream?url=https://example.com/v")
			if err != nil {
				return
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
		}()
	}

	if !waitForCondition(3*time.Second, func() bool { return syncMapLen(streams) == n }) {
		t.Fatalf("only %d of %d streams started", syncMapLen(streams), n)
	}

	start := time.Now()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := shutdown(shutdownCtx); err != nil {
		t.Fatalf("server.Shutdown error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > shutdownTimeout+2*time.Second {
		t.Fatalf("Shutdown took %v, must be bounded", elapsed)
	}

	wg.Wait()
	assertAllStreamsReaped(t, streams)
}

// TestRealServer_NormalRequestThroughServer covers an ordinary end-to-end
// request against the real server stack.
func TestRealServer_NormalRequestThroughServer(t *testing.T) {
	baseURL, _, streams := startRealStreamServer(
		t, testBins.YtDlpOK, testBins.FFmpegOK)

	resp, err := http.Get(baseURL + "/stream?url=https://example.com/v")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || len(body) != 256*1024 {
		t.Fatalf("body len=%d err=%v", len(body), err)
	}
	assertAllStreamsReaped(t, streams)
}

// TestRealServer_UpstreamFailureStatus checks the explicit 502 contract over
// a real HTTP connection.
func TestRealServer_UpstreamFailureStatus(t *testing.T) {
	baseURL, _, streams := startRealStreamServer(
		t, testBins.YtDlpFail, testBins.FFmpegOK)

	resp, err := http.Get(baseURL + "/stream?url=https://example.com/missing")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	assertAllStreamsReaped(t, streams)
}
