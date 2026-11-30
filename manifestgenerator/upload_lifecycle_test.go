package manifestgenerator

import (
	"bufio"
	"io"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/jordicenzano/go-ts-segmenter/manifestgenerator/hls"
	"github.com/jordicenzano/go-ts-segmenter/manifestgenerator/mediachunk"
	"github.com/jordicenzano/go-ts-segmenter/uploaders/httpuploader"
)

// httpOrigin is a fake HTTP origin that keeps what has been uploaded, so the
// tests can check the real content that reached the server.
type httpOrigin struct {
	mu sync.Mutex

	// Body received for every attempt, indexed by request path
	attempts map[string][][]byte

	// Body of the successful upload, indexed by request path
	stored map[string][]byte

	// Path of every successfully uploaded chunk, in completion order
	completedChunks []string

	// Paths referenced by every received manifest
	manifests []string

	// If true every manifest upload is answered with 503
	manifestAlwaysFails bool

	// If true it is checked that a manifest only references chunks that were
	// already completely uploaded (not used for LHLS, that announces growing
	// chunks on purpose)
	checkManifestOrdering bool
}

func newHTTPOrigin() *httpOrigin {
	return &httpOrigin{
		attempts: make(map[string][][]byte),
		stored:   make(map[string][]byte),
		// LHLS tests must disable this: they announce growing chunks on purpose
		checkManifestOrdering: true,
	}
}

func (o *httpOrigin) chunkBody(dst string) []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stored[dst]
}

func (o *httpOrigin) storedManifest() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.manifests) == 0 {
		return ""
	}
	return o.manifests[len(o.manifests)-1]
}

// runSegmenter feeds the test fixture through a manifest generator using the
// passed HTTP uploader, and returns the result of Close.
func runSegmenter(t *testing.T, up *httpuploader.HTTPUploader, manifestType hls.ManifestTypes, chunkOutput mediachunk.OutputTypes, hlsOutput hls.OutputTypes) error {
	t.Helper()

	f, err := os.Open("../fixture/testSmall.ts")
	if err != nil {
		panic("Error opening test file")
	}
	defer f.Close()

	mediaSourceReader := bufio.NewReader(f)
	buf := make([]byte, 0, 4*1024)

	mg := New(nil, chunkOutput, hlsOutput, "out", "chunk_", "chunklist.m3u8", 4.0, ChunkNoIni, false, 256, 257, manifestType, 3, 0, up, nil)

	for {
		n, errRead := mediaSourceReader.Read(buf[:cap(buf)])
		buf = buf[:n]
		if n == 0 {
			if errRead == nil {
				continue
			}
			if errRead == io.EOF {
				break
			}
		} else {
			mg.AddData(buf)
		}
		if errRead != nil && errRead != io.EOF {
			panic("Error reading test file")
		}
	}

	return mg.Close()
}

func newHTTPUploaderFor(t *testing.T, server *httptest.Server, maxRetries int) *httpuploader.HTTPUploader {
	t.Helper()
	u, errURL := url.Parse(server.URL)
	if errURL != nil {
		t.Fatal("Error parsing test server URL. Err ", errURL)
	}
	up := httpuploader.New(nil, false, u.Scheme, u.Host, maxRetries, 1)
	return &up
}

// chunkServerHandler builds a handler that answers chunk uploads according to
// chunkResponses (indexed by path, the value is the number of 503 answers
// before accepting the upload; a negative value means "always 503").
func (o *httpOrigin) chunkServerHandler(t *testing.T, chunkResponses map[string]int) http.HandlerFunc {
	return func(rw http.ResponseWriter, req *http.Request) {
		dst := strings.TrimPrefix(req.URL.Path, "/")

		body, errRead := ioutil.ReadAll(req.Body)
		if errRead != nil {
			t.Error("Error reading the sent body. Err: ", errRead)
		}

		o.mu.Lock()
		o.attempts[dst] = append(o.attempts[dst], body)
		attemptNumber := len(o.attempts[dst])
		o.mu.Unlock()

		if strings.HasSuffix(dst, ".m3u8") {
			if o.manifestAlwaysFails {
				rw.WriteHeader(http.StatusServiceUnavailable)
				return
			}

			// Manifest: check every referenced chunk has already been fully
			// uploaded. This catches a manifest that announces a chunk that is
			// not available yet at the origin. It is not checked for LHLS,
			// where growing chunks are announced on purpose.
			if o.checkManifestOrdering {
				for _, line := range strings.Split(string(body), "\n") {
					line = strings.TrimSpace(line)
					if strings.HasSuffix(line, ".ts") && !strings.HasPrefix(line, "init") {
						o.mu.Lock()
						_, isStored := o.stored[path.Join(path.Dir(dst), line)]
						o.mu.Unlock()
						if !isStored {
							t.Errorf("Manifest references chunk not uploaded yet: %s", line)
						}
					}
				}
			}

			o.mu.Lock()
			o.stored[dst] = body
			o.manifests = append(o.manifests, string(body))
			o.mu.Unlock()
			rw.Write([]byte(`OK`))
			return
		}

		failures := chunkResponses[dst]
		if failures < 0 || attemptNumber <= failures {
			rw.WriteHeader(http.StatusServiceUnavailable)
			rw.Write([]byte(`busy`))
			return
		}

		o.mu.Lock()
		o.stored[dst] = body
		o.completedChunks = append(o.completedChunks, dst)
		o.mu.Unlock()
		rw.Write([]byte(`OK`))
	}
}

func TestHTTPUploadChunkRetriesSendFullContentAndOnlySuccessfulChunksInManifest(t *testing.T) {
	origin := newHTTPOrigin()
	chunkResponses := map[string]int{
		"out/chunk_00000.ts": 2,
		"out/chunk_00001.ts": 1,
	}
	server := httptest.NewServer(origin.chunkServerHandler(t, chunkResponses))
	defer server.Close()

	up := newHTTPUploaderFor(t, server, 5)
	errClose := runSegmenter(t, up, hls.LiveEvent, mediachunk.ChunkOutputModeHTTPRegular, hls.HlsOutputModeHTTP)
	if errClose != nil {
		t.Fatalf("Unexpected error closing segmenter. Err: %v", errClose)
	}

	// Every attempt must have sent the complete chunk body
	expectedSizes := map[string]int{
		"out/chunk_00000.ts": 103024,
		"out/chunk_00001.ts": 108288,
		"out/chunk_00002.ts": 114680,
	}
	for dst, expectedSize := range expectedSizes {
		attempts := origin.attempts[dst]
		if len(attempts) == 0 {
			t.Fatalf("Chunk %s never uploaded", dst)
		}
		for i, body := range attempts {
			if len(body) != expectedSize {
				t.Errorf("Attempt %d of %s sent a partial body, got: %d bytes, want: %d bytes.", i+1, dst, len(body), expectedSize)
			}
		}
	}

	manifest := origin.storedManifest()
	xpectedmanifestStr := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-DISCONTINUITY-SEQUENCE:0
#EXT-X-PLAYLIST-TYPE:EVENT
#EXT-X-TARGETDURATION:4
#EXT-X-INDEPENDENT-SEGMENTS
#EXTINF:4.00000000,
chunk_00000.ts
#EXTINF:4.00000000,
chunk_00001.ts
#EXTINF:2.00000000,
chunk_00002.ts
`
	if manifest != xpectedmanifestStr {
		t.Errorf("Manifest data is different, got %s , expected %s", manifest, xpectedmanifestStr)
	}
}

func TestHTTPUploadChunkPermanentFailureIsReportedAndExcludedFromManifest(t *testing.T) {
	origin := newHTTPOrigin()
	chunkResponses := map[string]int{
		"out/chunk_00001.ts": -1, // always busy
	}
	server := httptest.NewServer(origin.chunkServerHandler(t, chunkResponses))
	defer server.Close()

	up := newHTTPUploaderFor(t, server, 3)
	errClose := runSegmenter(t, up, hls.LiveEvent, mediachunk.ChunkOutputModeHTTPRegular, hls.HlsOutputModeHTTP)
	if errClose == nil {
		t.Fatal("Expected an error when a chunk upload permanently fails, got nil")
	}

	// The failed chunk must never appear in the manifest, but the new chunks
	// created after the failure must still be published normally.
	manifest := origin.storedManifest()
	if strings.Contains(manifest, "chunk_00001.ts") {
		t.Errorf("Manifest references the failed chunk, manifest: %s", manifest)
	}
	if !strings.Contains(manifest, "chunk_00000.ts") {
		t.Errorf("Manifest does not reference the chunk uploaded before the failure, manifest: %s", manifest)
	}
	if !strings.Contains(manifest, "chunk_00002.ts") {
		t.Errorf("Manifest does not reference the chunk uploaded after the failure, manifest: %s", manifest)
	}

	// The failed chunk must not have been stored at the origin
	if body := origin.chunkBody("out/chunk_00001.ts"); body != nil {
		t.Errorf("Origin stored the failed chunk, got %d bytes", len(body))
	}
}

func TestHTTPUploadManifestFailureIsReported(t *testing.T) {
	origin := newHTTPOrigin()
	origin.manifestAlwaysFails = true
	server := httptest.NewServer(origin.chunkServerHandler(t, nil))
	defer server.Close()

	up := newHTTPUploaderFor(t, server, 2)
	errClose := runSegmenter(t, up, hls.LiveEvent, mediachunk.ChunkOutputModeHTTPRegular, hls.HlsOutputModeHTTP)
	if errClose == nil {
		t.Fatal("Expected an error when the manifest upload fails, got nil")
	}
}

func TestHTTPUploadChunkAndManifestOrdering(t *testing.T) {
	origin := newHTTPOrigin()
	server := httptest.NewServer(origin.chunkServerHandler(t, nil))
	defer server.Close()

	up := newHTTPUploaderFor(t, server, 3)
	errClose := runSegmenter(t, up, hls.LiveWindow, mediachunk.ChunkOutputModeHTTPRegular, hls.HlsOutputModeHTTP)
	if errClose != nil {
		t.Fatalf("Unexpected error closing segmenter. Err: %v", errClose)
	}

	// chunkServerHandler already checks, on every manifest reception, that all
	// the referenced chunks are already stored at the origin.
	if len(origin.manifests) == 0 {
		t.Fatal("Manifest was never uploaded")
	}
}

func TestHTTPChunkedTransferPublishesChunkOnlyAfterCompletion(t *testing.T) {
	origin := newHTTPOrigin()
	server := httptest.NewServer(origin.chunkServerHandler(t, nil))
	defer server.Close()

	up := newHTTPUploaderFor(t, server, 3)
	errClose := runSegmenter(t, up, hls.LiveEvent, mediachunk.ChunkOutputModeHTTPChunkedTransfer, hls.HlsOutputModeHTTP)
	if errClose != nil {
		t.Fatalf("Unexpected error closing segmenter. Err: %v", errClose)
	}

	manifest := origin.storedManifest()
	for _, expected := range []string{"chunk_00000.ts", "chunk_00001.ts", "chunk_00002.ts"} {
		if !strings.Contains(manifest, expected) {
			t.Errorf("Manifest does not reference %s, manifest: %s", expected, manifest)
		}
	}
}

func TestHTTPUploadLHLSRemovesFailedChunkFromManifest(t *testing.T) {
	origin := newHTTPOrigin()
	// LHLS announces growing chunks on purpose, so the ordering check does not apply
	origin.checkManifestOrdering = false
	chunkResponses := map[string]int{
		"out/chunk_00001.ts": -1, // always busy
	}
	server := httptest.NewServer(origin.chunkServerHandler(t, chunkResponses))
	defer server.Close()

	up := newHTTPUploaderFor(t, server, 3)

	f, err := os.Open("../fixture/testSmall.ts")
	if err != nil {
		panic("Error opening test file")
	}
	defer f.Close()

	mediaSourceReader := bufio.NewReader(f)
	buf := make([]byte, 0, 4*1024)

	mg := New(nil, mediachunk.ChunkOutputModeHTTPRegular, hls.HlsOutputModeHTTP, "out", "chunk_", "chunklist.m3u8", 4.0, ChunkNoIni, false, 256, 257, hls.LiveWindow, 3, 3, up, nil)

	for {
		n, errRead := mediaSourceReader.Read(buf[:cap(buf)])
		buf = buf[:n]
		if n == 0 {
			if errRead == nil {
				continue
			}
			if errRead == io.EOF {
				break
			}
		} else {
			mg.AddData(buf)
		}
		if errRead != nil && errRead != io.EOF {
			panic("Error reading test file")
		}
	}

	errClose := mg.Close()
	if errClose == nil {
		t.Fatal("Expected an error when a chunk upload permanently fails, got nil")
	}

	// The failed chunk was announced as growing (LHLS), so it must have been
	// removed from the manifest once the upload failed for good.
	manifest := origin.storedManifest()
	if strings.Contains(manifest, "chunk_00001.ts") {
		t.Errorf("Manifest still references the failed chunk, manifest: %s", manifest)
	}
}

func TestPublishErrorCallbackIsCalledOnChunkFailure(t *testing.T) {
	origin := newHTTPOrigin()
	chunkResponses := map[string]int{
		"out/chunk_00000.ts": -1,
	}
	server := httptest.NewServer(origin.chunkServerHandler(t, chunkResponses))
	defer server.Close()

	up := newHTTPUploaderFor(t, server, 2)

	var mu sync.Mutex
	var errs []error

	f, err := os.Open("../fixture/testSmall.ts")
	if err != nil {
		panic("Error opening test file")
	}
	defer f.Close()

	mediaSourceReader := bufio.NewReader(f)
	buf := make([]byte, 0, 4*1024)

	mg := New(nil, mediachunk.ChunkOutputModeHTTPRegular, hls.HlsOutputModeHTTP, "out", "chunk_", "chunklist.m3u8", 4.0, ChunkNoIni, false, 256, 257, hls.LiveEvent, 3, 0, up, nil)
	mg.OnPublishError = func(err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}

	for {
		n, errRead := mediaSourceReader.Read(buf[:cap(buf)])
		buf = buf[:n]
		if n == 0 {
			if errRead == nil {
				continue
			}
			if errRead == io.EOF {
				break
			}
		} else {
			mg.AddData(buf)
		}
		if errRead != nil && errRead != io.EOF {
			panic("Error reading test file")
		}
	}

	errClose := mg.Close()
	if errClose == nil {
		t.Fatal("Expected an error when a chunk upload permanently fails, got nil")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(errs) == 0 {
		t.Fatal("OnPublishError was never called")
	}
	if len(mg.Errors()) == 0 {
		t.Fatal("Errors() is empty after a publish failure")
	}
}
