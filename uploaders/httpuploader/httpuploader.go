package httpuploader

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// retryableUploadError indicates the upload may succeed if it is retried
// (for instance, the server answered 503 Service Unavailable).
type retryableUploadError struct {
	err error
}

func (e *retryableUploadError) Error() string {
	return e.err.Error()
}

func (e *retryableUploadError) Unwrap() error {
	return e.err
}

func isRetryable(err error) bool {
	var retryableErr *retryableUploadError
	return errors.As(err, &retryableErr)
}

// HTTPUploader HTTP uploader class class
type HTTPUploader struct {
	HTTPClient *http.Client

	Log                     *logrus.Logger
	HTTPSInsecure           bool
	HTTPScheme              string
	HTTPHost                string
	MaxHTTPRetries          int
	InitialHTTPRetryDelayMs int
}

// New Creates a chunk instance
func New(log *logrus.Logger, httpsInsecure bool, httpScheme string, httpHost string, maxHTTPRetries int, initialHTTPRetryDelayMs int) HTTPUploader {
	if log == nil {
		log = logrus.New()
		log.SetLevel(logrus.DebugLevel)
	}

	var tr = http.DefaultTransport
	if (strings.Compare(httpScheme, "https") == 0) && (httpsInsecure) {
		// Setup HTTPS client in dev env, skips CA verification
		log.Warn("Skipping CA cert verification!")
		tlsConfig := &tls.Config{InsecureSkipVerify: true}
		tr = &http.Transport{TLSClientConfig: tlsConfig}
	}
	client := http.Client{
		Transport: tr,
		Timeout:   0,
	}
	h := HTTPUploader{&client, log, httpsInsecure, httpScheme, httpHost, maxHTTPRetries, initialHTTPRetryDelayMs}

	return h
}

// UploadLocalFile Uploads a file from the filesystem
func (h *HTTPUploader) UploadLocalFile(localFilename string, dstPathFile string, headers map[string]string) error {
	// Check the file can be read before starting the retry loop: if it can not
	// be opened there is no point in retrying the upload.
	f, errOpen := os.Open(localFilename)
	if errOpen != nil {
		h.Log.Error("ERROR reading  ", localFilename, "(", dstPathFile, ")")
		return errOpen
	}
	f.Close()

	// A brand new reader is created for every attempt, so a retry always sends
	// the complete file contents (a partially or fully consumed reader would
	// send an empty / truncated body).
	return h.uploadDataRetries(func() (io.ReadCloser, error) {
		return os.Open(localFilename)
	}, dstPathFile, headers)
}

// UploadData Uploads data array
func (h *HTTPUploader) UploadData(data []byte, dstPathFile string, headers map[string]string) error {
	return h.uploadDataRetries(func() (io.ReadCloser, error) {
		return ioutil.NopCloser(bytes.NewReader(data)), nil
	}, dstPathFile, headers)
}

// UploadChunkedTransfer Uploads data as soon as arrives to the returned channel (no retries for chunked transfer, future improvement).
// The second returned channel receives exactly one value when the chunked
// transfer finishes: nil on success, or the error that made it fail.
func (h *HTTPUploader) UploadChunkedTransfer(dstPathFile string, headers map[string]string) (chan []byte, <-chan error) {
	r, w := io.Pipe()
	writeChan := make(chan []byte)
	doneChan := make(chan error, 1)

	// open request
	req := &http.Request{
		Method: "POST",
		URL: &url.URL{
			Scheme: h.HTTPScheme,
			Host:   h.HTTPHost,
			Path:   "/" + dstPathFile,
		},
		ProtoMajor:    1,
		ProtoMinor:    1,
		ContentLength: -1,
		Body:          r,
		Header:        http.Header{},
	}

	// Add headers
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	go func() {
		defer w.Close()

		for buf := range writeChan {
			n, err := w.Write(buf)
			h.Log.Debug("Wrote ", n, " bytes to ", dstPathFile)
			if err != nil {
				// The request body is no longer writable (connection broken or
				// request finished): keep draining so the producer never blocks.
				h.Log.Error("Error writing chunked transfer to ", dstPathFile, ". Error: ", err)
				for range writeChan {
				}
				return
			}
			if n != len(buf) {
				h.Log.Error("Short write to chunked transfer ", dstPathFile)
			}
		}
	}()

	go func() {
		h.Log.Debug("Opening connection to upload to ", dstPathFile)
		h.Log.Debug("Req: ", req)
		resp, err := h.HTTPClient.Do(req)
		if resp != nil {
			io.Copy(ioutil.Discard, io.LimitReader(resp.Body, 64*1024))
			resp.Body.Close()
		}

		var uploadErr error = nil
		if err != nil {
			h.Log.Error("Error uploading to ", dstPathFile, ". Error: ", err)
			uploadErr = fmt.Errorf("error uploading chunked transfer to %s: %w", dstPathFile, err)
		} else if resp.StatusCode >= 400 {
			h.Log.Error("Error server uploading to ", dstPathFile, ". HTTP Error: ", resp.StatusCode)
			uploadErr = fmt.Errorf("error uploading chunked transfer to %s, server returned HTTP status %d", dstPathFile, resp.StatusCode)
		} else {
			h.Log.Debug("Upload to ", dstPathFile, " complete")
		}

		doneChan <- uploadErr
		close(doneChan)
	}()

	return writeChan, doneChan
}

// uploadDataRetries uploads data creating a fresh reader for every attempt.
// It returns an error if the upload could not be completed, so callers can
// decide what to do with the failure (retrying has already been exhausted).
func (h *HTTPUploader) uploadDataRetries(newReader func() (io.ReadCloser, error), dstPathFile string, headers map[string]string) error {
	maxAttempts := h.MaxHTTPRetries
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	retryPauseInitialMs := h.InitialHTTPRetryDelayMs

	var lastErr error = nil

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 && retryPauseInitialMs > 0 {
			time.Sleep(time.Duration(retryPauseInitialMs*attempt) * time.Millisecond)
		}

		dataReader, errReader := newReader()
		if errReader != nil {
			h.Log.Error("ERROR reading upload source for ", dstPathFile, ". Error: ", errReader)
			return errReader
		}

		lastErr = h.uploadData(dataReader, dstPathFile, headers)
		if lastErr == nil {
			return nil
		}

		if !isRetryable(lastErr) {
			h.Log.Error("Error uploading to ", dstPathFile, ". Not retryable. Error: ", lastErr)
			return lastErr
		}

		h.Log.Warn("Server busy uploading to ", dstPathFile, ", RETRYING (attempt ", attempt+1, " of ", maxAttempts, ")")
	}

	h.Log.Error("ERROR data lost because server busy, ", dstPathFile, ". Giving up after ", maxAttempts, " attempts. Last error: ", lastErr)
	return fmt.Errorf("upload to %s failed after %d attempts: %w", dstPathFile, maxAttempts, lastErr)
}

func (h *HTTPUploader) uploadData(fileData io.ReadCloser, dstPathFile string, headers map[string]string) error {
	var ret error = nil

	req := &http.Request{
		Method: "POST",
		URL: &url.URL{
			Scheme: h.HTTPScheme,
			Host:   h.HTTPHost,
			Path:   "/" + dstPathFile,
		},
		ProtoMajor:    1,
		ProtoMinor:    1,
		ContentLength: -1,
		Body:          fileData,
		Header:        http.Header{},
	}

	// Add headers
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, errReq := h.HTTPClient.Do(req)
	if errReq != nil {
		if resp != nil && resp.Body != nil {
			io.Copy(ioutil.Discard, io.LimitReader(resp.Body, 64*1024))
			resp.Body.Close()
		}
		h.Log.Error("Error uploading to ", dstPathFile, ")", "Error: ", errReq)
		// Connection level error: worth retrying
		return &retryableUploadError{fmt.Errorf("error requesting upload to %s: %w", dstPathFile, errReq)}
	}
	defer resp.Body.Close()

	// Drain (bounded) the response body so the connection can be reused
	io.Copy(ioutil.Discard, io.LimitReader(resp.Body, 64*1024))

	if resp.StatusCode < 400 {
		// Done
		h.Log.Info("Upload to ", dstPathFile, " complete")
	} else if resp.StatusCode == http.StatusServiceUnavailable {
		// Need to retry
		h.Log.Debug("Warning server busy, uploading to ", dstPathFile, ", RETRYING!")
		ret = &retryableUploadError{errors.New("Retryable upload error: HTTP 503")}
	} else {
		// Not retriable error
		h.Log.Error("Error server uploading to ", dstPathFile, ")", "HTTP Error: ", resp.StatusCode)
		ret = fmt.Errorf("error uploading to %s, server returned HTTP status %d", dstPathFile, resp.StatusCode)
	}

	return ret
}
