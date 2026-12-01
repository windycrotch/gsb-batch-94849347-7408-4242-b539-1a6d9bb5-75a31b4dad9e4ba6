package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"sync"
)

// NewStreamHandler creates an HTTP handler for streaming audio.
//
// The handler binds the lifetime of every on-demand yt-dlp/ffmpeg process pair
// to the request: finishing the response, the receiver disconnecting, an
// upstream process exiting or the server shutting down all trigger a single,
// idempotent cleanup that terminates and reaps both processes.
func NewStreamHandler(ytdlp *YtDlp) http.HandlerFunc {
	return NewStreamHandlerWithContext(context.Background(), ytdlp)
}

// NewStreamHandlerWithContext is like NewStreamHandler but the supplied
// context is used as the application-lifetime parent: cancelling it (e.g. on
// server shutdown) cancels every in-flight stream.
func NewStreamHandlerWithContext(appCtx context.Context, ytdlp *YtDlp) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Log incoming request details for debugging
		log.Printf("Request: %s %s", r.Method, r.URL.String())
		if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
			log.Printf("Range header: %s", rangeHeader)
		}

		// Allow HEAD requests for probing
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		rawURL := r.URL.Query().Get("url")
		if rawURL == "" {
			http.Error(w, "Missing 'url' query parameter", http.StatusBadRequest)
			return
		}

		// Basic URL validation
		parsedURL, err := url.Parse(rawURL)
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
			http.Error(w, "Invalid URL", http.StatusBadRequest)
			return
		}

		// A stream is cancelled when either the receiver goes away (request
		// context) or the whole application is shutting down (app context).
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stopAppWatch := context.AfterFunc(appCtx, cancel)
		defer stopAppWatch()

		log.Printf("Streaming: %s", rawURL)

		result, err := ytdlp.Stream(ctx, rawURL)
		if err != nil {
			log.Printf("Failed to start stream: %v", err)
			http.Error(w, "Failed to start stream", http.StatusInternalServerError)
			return
		}

		// Single idempotent cleanup. Any of: the deferred call below, request
		// cancellation (receiver disconnect) or app shutdown, triggers Close;
		// all further calls are cheap no-ops. sync.Once makes concurrent
		// triggers safe (a hand-rolled channel close here can double-close).
		var cleanupOnce sync.Once
		cleanup := func() {
			cleanupOnce.Do(func() { result.Close() })
		}
		defer cleanup()
		stopDisconnectWatch := context.AfterFunc(ctx, cleanup)
		defer stopDisconnectWatch()

		// Set headers for audio streaming
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Accept-Ranges", "none")
		w.Header().Set("Cache-Control", "no-cache, no-store")

		// For HEAD requests, just return headers
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}

		flusher, _ := w.(http.Flusher)
		headerSent := false
		written := int64(0)
		buf := make([]byte, 32*1024)
		for {
			n, readErr := result.Stdout.Read(buf)
			if n > 0 {
				// The status line goes out with the first body byte. Holding it
				// back keeps the failure path open: if upstream dies before
				// producing anything, we can still answer with a 502 below.
				if !headerSent {
					w.WriteHeader(http.StatusOK)
					headerSent = true
				}
				wn, writeErr := w.Write(buf[:n])
				written += int64(wn)
				if flusher != nil {
					flusher.Flush()
				}
				if writeErr != nil {
					// Receiver went away mid-stream: treat as an interruption,
					// record how many bytes made it out, then clean up.
					log.Printf("Stream interrupted after %d bytes (client disconnected): %v", written, writeErr)
					cancel()
					cleanup()
					return
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					log.Printf("Stream read interrupted after %d bytes: %v", written, readErr)
				}
				break
			}
		}

		// The pipe is drained (or broken). Wait for both child processes to be
		// reaped and inspect how they actually ended.
		upstreamErr := result.Err()
		cancelled := ctx.Err() != nil
		cleanup()

		switch {
		case written == 0 && cancelled:
			// Shutdown or disconnect before any byte: not an upstream failure.
			// The response is likely undeliverable; try to report it anyway.
			log.Printf("Stream cancelled before any audio byte: %v", ctx.Err())
			http.Error(w, "Stream cancelled", http.StatusServiceUnavailable)
		case written == 0 && upstreamErr != nil:
			// Nothing was sent yet: the status line is still ours to set,
			// so surface a clear failure instead of a successful empty body.
			log.Printf("Upstream failed before any audio byte: %v", upstreamErr)
			http.Error(w, "Upstream stream failed", http.StatusBadGateway)
		case written == 0:
			// Processes exited cleanly but produced nothing - still a failure
			// from the caller's point of view, not a successful empty stream.
			log.Printf("Upstream produced no audio data")
			http.Error(w, "Upstream produced no audio data", http.StatusBadGateway)
		case upstreamErr != nil || cancelled:
			// Headers/body were already sent: this is an interruption. The
			// status cannot change anymore, so record the byte count and log.
			if upstreamErr != nil {
				log.Printf("Stream interrupted after %d bytes: %v", written, upstreamErr)
			} else {
				log.Printf("Stream cancelled after %d bytes", written)
			}
		default:
			log.Printf("Stream completed: %d bytes", written)
		}
	}
}
