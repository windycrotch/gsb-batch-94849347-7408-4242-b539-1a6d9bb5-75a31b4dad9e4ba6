package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// shutdownTimeout bounds the whole graceful shutdown: in-flight requests get
// this long to cancel their streams and reap their child processes before the
// process exits anyway. Shutdown must never wait forever.
const shutdownTimeout = 10 * time.Second

func main() {
	port := flag.String("port", getEnv("PORT", "8080"), "Server port")
	ytdlpPath := flag.String("ytdlp", getEnv("YTDLP_PATH", "yt-dlp"), "Path to yt-dlp binary")
	ffmpegPath := flag.String("ffmpeg", getEnv("FFMPEG_PATH", ""), "Path to ffmpeg binary")
	flag.Parse()

	ytdlp := &YtDlp{Path: *ytdlpPath, FFmpeg: *ffmpegPath}

	// Cancelled on SIGINT/SIGTERM; every in-flight stream derives from this
	// context and will tear its yt-dlp/ffmpeg processes down in response.
	appCtx, stopApp := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopApp()

	mux := http.NewServeMux()
	mux.HandleFunc("/stream", NewStreamHandlerWithContext(appCtx, ytdlp))
	mux.HandleFunc("/health", HealthHandler)

	server := &http.Server{
		Addr:         ":" + *port,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 0, // No timeout for streaming responses
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Printf("Starting server on :%s", *port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
		close(serverErr)
	}()

	select {
	case err := <-serverErr:
		if err != nil {
			log.Fatalf("Server error: %v", err)
		}
	case <-appCtx.Done():
		log.Println("Shutting down...")
	}

	// Bounded graceful shutdown: in-flight handlers observe appCtx
	// cancellation, kill and reap their processes, and return.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Graceful shutdown did not finish in time, forcing exit: %v", err)
		_ = server.Close()
	}

	log.Println("Server stopped")
}

func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func HealthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ok"))
}
