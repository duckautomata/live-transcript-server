package server

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/storage"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A worker whose /media request times out retries the same line while the
// first request is still converting or uploading. The two used to share temp
// files named after the line: the retry truncated the first request's raw
// file and then deleted it, so the first request failed with a 500 (or, where
// an open file can be truncated under its reader, committed a short file).
// Each request must work on its own files, both must succeed, the committed
// media must be complete, and no temp file may be left behind.
func TestMediaUploadOverlappingRetrySameLine(t *testing.T) {
	const key = "test"
	app, mux := setupTestApp(t, []string{key})
	seedExampleData(t, app, key) // stream-1 (audio) with lines 0 and 1

	firstInConvert := make(chan struct{})
	releaseFirst := make(chan struct{})
	var converts atomic.Int32
	app.Media = fakeProcessor{convert: func(in, out string) error {
		if converts.Add(1) == 1 {
			close(firstInConvert)
			<-releaseFirst
		}
		// Copy the input through, so the stored m4a shows whether the raw
		// file this request read was intact.
		data, err := os.ReadFile(in)
		if err != nil {
			return err
		}
		return os.WriteFile(out, data, 0644)
	}}

	payload := []byte(strings.Repeat("chunk bytes ", 4096))
	upload := func() *httptest.ResponseRecorder {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		part, err := writer.CreateFormFile("file", "1.raw")
		if err != nil {
			panic(err)
		}
		part.Write(payload)
		writer.Close()
		req := httptest.NewRequest(http.MethodPost, "/test/media/stream-1/1", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		req.Header.Set("X-API-Key", app.ApiKey)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- upload() }()
	select {
	case <-firstInConvert:
	case <-time.After(5 * time.Second):
		t.Fatal("first upload never reached conversion")
	}

	// The retry runs start to finish while the first request is mid-convert.
	if rec := upload(); rec.Code != http.StatusOK {
		close(releaseFirst)
		t.Fatalf("retry: status=%d body=%s", rec.Code, rec.Body.String())
	}
	close(releaseFirst)
	select {
	case rec := <-first:
		if rec.Code != http.StatusOK {
			t.Fatalf("first upload after the retry finished: status=%d body=%s", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first upload never finished")
	}

	ctx := context.Background()
	lines, err := app.Store.GetTranscript(ctx, key, "stream-1")
	if err != nil {
		t.Fatalf("GetTranscript: %v", err)
	}
	if len(lines) < 2 || !lines[1].MediaAvailable || lines[1].FileID == "" {
		t.Fatalf("line 1 not marked available: %+v", lines)
	}
	fileID := lines[1].FileID
	for _, k := range []string{storage.RawKey(key, "stream-1", fileID), storage.AudioKey(key, "stream-1", fileID)} {
		rc, err := app.Storage.Get(ctx, k)
		if err != nil {
			t.Fatalf("committed object %s missing: %v", k, err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", k, err)
		}
		if !bytes.Equal(got, payload) {
			t.Errorf("committed object %s is %d bytes, want the complete %d-byte upload", k, len(got), len(payload))
		}
	}

	// A request's temp files live in ScratchDir and must all be gone. Storage
	// lives in per-channel folders under TempDir, so a file at TempDir's top
	// level would be a temp file written outside ScratchDir.
	entries, err := os.ReadDir(app.ScratchDir)
	if err != nil {
		t.Fatalf("read scratch dir: %v", err)
	}
	for _, e := range entries {
		t.Errorf("temp file left behind in scratch dir: %s", e.Name())
	}
	entries, err = os.ReadDir(app.TempDir)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			t.Errorf("temp file left behind in temp dir: %s", e.Name())
		}
	}
}

// A /media commit runs detached from the request, bounded by
// mediaCommitTimeout. When a hung bucket runs it past that deadline, the worker
// has long since given up (both read for 60 s), so the error ends in
// DeadlineExceeded with the client gone. That used to be logged at Info as a
// client disconnect and counted as a 499: an R2 stall made every upload fail
// with no alert and no 5xx. It is a server fault, alerted on and counted as the
// 500 it is.
func TestMediaCommitTimeoutIsAServerFault(t *testing.T) {
	const key = "test"
	app, mux := setupTestApp(t, []string{key})
	seedExampleData(t, app, key) // stream-1 (audio) with lines 0 and 1
	app.Storage = &gatedRemoteStorage{
		MockRemoteStorage: &MockRemoteStorage{LocalStorage: app.Storage.(*storage.LocalStorage)},
		gate:              make(chan struct{}), // never opens: the bucket hangs
	}
	app.mediaCommitTimeout = 200 * time.Millisecond
	h := MetricsMiddleware(CorsMiddleware(mux))

	// The worker hangs up once its chunk is converted, before the upload: by
	// the time the commit times out there is nobody left to read the answer.
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	app.Media = fakeProcessor{convert: func(in, out string) error {
		leave()
		return writePlaceholder(out)
	}}

	const route = "POST /{channel}/media/{streamID}/{id}"
	before5xx := testutil.ToFloat64(metrics.Http500Errors)
	beforeRoute := requestCount(route, "500")
	beforeGone := requestCount(route, "499")
	beforeAlerts := app.reported500.Load()

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "1.raw")
	if err != nil {
		t.Fatal(err)
	}
	part.Write([]byte("chunk bytes"))
	writer.Close()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/test/media/stream-1/1", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-API-Key", app.ApiKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s, want 500", rec.Code, rec.Body.String())
	}
	if got := app.reported500.Load() - beforeAlerts; got != 1 {
		t.Errorf("alerted %d times, want 1: a commit timeout is not a client disconnect", got)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 1 {
		t.Errorf("lt_500_errors rose by %v, want 1", got)
	}
	if got := requestCount(route, "500") - beforeRoute; got != 1 {
		t.Errorf("route 500 series rose by %v, want 1", got)
	}
	if got := requestCount(route, "499") - beforeGone; got != 0 {
		t.Errorf("route 499 series rose by %v, want 0: the fault was the server's", got)
	}
	if lines, _ := app.Store.GetTranscript(context.Background(), key, "stream-1"); len(lines) > 1 && lines[1].MediaAvailable {
		t.Error("line 1 marked available although its upload never finished")
	}
}

// A handler error answered to a client that has already left is still a 499
// unless report500 called it a fault: the leaving usually caused it.
func TestMetricsMiddlewareClientGoneWithoutFaultIs499(t *testing.T) {
	const route = "GET /test-gone"
	mux := http.NewServeMux()
	mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Database error", http.StatusInternalServerError)
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before5xx := testutil.ToFloat64(metrics.Http500Errors)
	before := requestCount(route, "499")
	rec := httptest.NewRecorder()
	MetricsMiddleware(mux).ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/test-gone", nil))
	if got := requestCount(route, "499") - before; got != 1 {
		t.Errorf("499 series rose by %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 0 {
		t.Errorf("lt_500_errors rose by %v, want 0", got)
	}
}
