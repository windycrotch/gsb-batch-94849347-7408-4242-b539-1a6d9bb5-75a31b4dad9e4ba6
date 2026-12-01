package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// These tests cover request validation that runs before any child process is
// started, so they need no mock binaries. The full streaming lifecycle is
// exercised by handler_lifecycle_test.go.

func TestNewStreamHandler_MissingURL(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodGet, "/stream", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "Missing 'url' query parameter") {
		t.Errorf("Body = %q, want to contain 'Missing 'url' query parameter'", body)
	}
}

func TestNewStreamHandler_EmptyURL(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodGet, "/stream?url=", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestNewStreamHandler_InvalidURL_NoScheme(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodGet, "/stream?url=example.com/video", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "Invalid URL") {
		t.Errorf("Body = %q, want to contain 'Invalid URL'", body)
	}
}

func TestNewStreamHandler_InvalidURL_FTPScheme(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodGet, "/stream?url=ftp://example.com/video", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "Invalid URL") {
		t.Errorf("Body = %q, want to contain 'Invalid URL'", body)
	}
}

func TestNewStreamHandler_InvalidURL_FileScheme(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodGet, "/stream?url=file:///etc/passwd", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestNewStreamHandler_MethodNotAllowed_POST(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodPost, "/stream?url=https://example.com/video", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestNewStreamHandler_MethodNotAllowed_PUT(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodPut, "/stream?url=https://example.com/video", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestNewStreamHandler_MethodNotAllowed_DELETE(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodDelete, "/stream?url=https://example.com/video", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestNewStreamHandler_MethodNotAllowed_PATCH(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodPatch, "/stream?url=https://example.com/video", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestNewStreamHandler_ValidURLSchemes(t *testing.T) {
	tests := []struct {
		name string
		url  string
	}{
		{"HTTP URL", "http://example.com/video"},
		{"HTTPS URL", "https://example.com/video"},
		{"HTTPS with path", "https://www.youtube.com/watch?v=abc123"},
		{"HTTP with port", "http://localhost:8080/video"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Using nonexistent yt-dlp will cause Stream to fail,
			// but URL validation should pass first
			ytdlp := &YtDlp{Path: "/nonexistent/yt-dlp"}
			handler := NewStreamHandler(ytdlp)

			req := httptest.NewRequest(http.MethodGet, "/stream?url="+tt.url, nil)
			rec := httptest.NewRecorder()

			handler(rec, req)

			// Should fail with 500 (stream error), not 400 (bad URL)
			if rec.Code == http.StatusBadRequest {
				t.Errorf("URL %q was incorrectly rejected as invalid", tt.url)
			}
		})
	}
}

func TestNewStreamHandler_URLEncodedParameter(t *testing.T) {
	ytdlp := &YtDlp{Path: "/nonexistent/yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	// URL-encoded YouTube URL
	encodedURL := "https%3A%2F%2Fwww.youtube.com%2Fwatch%3Fv%3DdQw4w9WgXcQ"
	req := httptest.NewRequest(http.MethodGet, "/stream?url="+encodedURL, nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	// Should fail with 500 (stream error), not 400 (bad URL)
	if rec.Code == http.StatusBadRequest {
		t.Errorf("URL-encoded URL was incorrectly rejected")
	}
}

func TestNewStreamHandler_StreamFailure(t *testing.T) {
	// Use nonexistent path to force stream failure
	ytdlp := &YtDlp{Path: "/nonexistent/yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/video", nil)
	rec := httptest.NewRecorder()

	handler(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "Failed to start stream") {
		t.Errorf("Body = %q, want to contain 'Failed to start stream'", body)
	}
}

// Table-driven test for various invalid URLs
func TestNewStreamHandler_InvalidURLs(t *testing.T) {
	tests := []struct {
		name       string
		urlParam   string
		wantStatus int
		wantBody   string
	}{
		{
			name:       "missing URL",
			urlParam:   "",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Missing 'url'",
		},
		{
			name:       "javascript scheme",
			urlParam:   "javascript:alert(1)",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid URL",
		},
		{
			name:       "data scheme",
			urlParam:   "data:text/html,<h1>test</h1>",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid URL",
		},
		{
			name:       "empty scheme",
			urlParam:   "://example.com",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ytdlp := &YtDlp{Path: "yt-dlp"}
			handler := NewStreamHandler(ytdlp)

			url := "/stream"
			if tt.urlParam != "" {
				url = "/stream?url=" + tt.urlParam
			}

			req := httptest.NewRequest(http.MethodGet, url, nil)
			rec := httptest.NewRecorder()

			handler(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("Status = %d, want %d", rec.Code, tt.wantStatus)
			}

			if !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Errorf("Body = %q, want to contain %q", rec.Body.String(), tt.wantBody)
			}
		})
	}
}

// Table-driven test for HTTP methods
func TestNewStreamHandler_Methods(t *testing.T) {
	tests := []struct {
		method     string
		wantStatus int
	}{
		{http.MethodGet, http.StatusInternalServerError},  // Fails at Stream, not validation
		{http.MethodHead, http.StatusInternalServerError}, // Fails at Stream, not validation
		{http.MethodPost, http.StatusMethodNotAllowed},
		{http.MethodPut, http.StatusMethodNotAllowed},
		{http.MethodDelete, http.StatusMethodNotAllowed},
		{http.MethodPatch, http.StatusMethodNotAllowed},
		{http.MethodOptions, http.StatusMethodNotAllowed},
		{http.MethodConnect, http.StatusMethodNotAllowed},
		{http.MethodTrace, http.StatusMethodNotAllowed},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			ytdlp := &YtDlp{Path: "/nonexistent/yt-dlp"}
			handler := NewStreamHandler(ytdlp)

			req := httptest.NewRequest(tt.method, "/stream?url=https://example.com/video", nil)
			rec := httptest.NewRecorder()

			handler(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("Status = %d, want %d", rec.Code, tt.wantStatus)
			}
		})
	}
}
