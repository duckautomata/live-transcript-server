package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/storage"
	"live-transcript-server/internal/store"
	"live-transcript-server/internal/ws"

	"github.com/gorilla/websocket"
)

// lcPost sends a worker request (X-API-Key) with an optional JSON body.
func lcPost(t *testing.T, mux *http.ServeMux, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(http.MethodPost, path, reader)
	req.Header.Set("X-API-Key", "test-api-key")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// lcWaitBackground waits for the app's tracked background tasks (the
// activation-time retention work among them) to finish. Only for a test that
// starts no further background work while it waits: a WaitGroup must not be
// added to from zero during a Wait.
func lcWaitBackground(t *testing.T, app *App) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		app.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for background tasks")
	}
}

// lcUseRemoteStorage switches the app to object-storage semantics, backed by
// its temp dir so tests can look at what was stored.
func lcUseRemoteStorage(app *App) *MockRemoteStorage {
	remote := &MockRemoteStorage{LocalStorage: app.Storage.(*storage.LocalStorage)}
	app.Storage = remote
	return remote
}

// lcSeedStream inserts a past (not live) stream activated age ago, with one
// transcript line, as a stream from an earlier deploy would look.
func lcSeedStream(t *testing.T, app *App, key, streamID, mediaType string, age time.Duration) {
	t.Helper()
	ctx := context.Background()
	if err := app.Store.UpsertStream(ctx, &model.Stream{
		ChannelID:     key,
		StreamID:      streamID,
		StreamTitle:   streamID,
		StartTime:     "1",
		MediaType:     mediaType,
		ActivatedTime: time.Now().Add(-age).UnixMicro(),
	}); err != nil {
		t.Fatalf("seed stream %s: %v", streamID, err)
	}
	if err := app.Store.InsertNextLine(ctx, key, streamID, model.Line{ID: 0, Timestamp: 1, Segments: json.RawMessage(`[]`)}); err != nil {
		t.Fatalf("seed line for %s: %v", streamID, err)
	}
}

// lcSave stores a small object, failing the test on error.
func lcSave(t *testing.T, app *App, key string) {
	t.Helper()
	if _, err := app.Storage.Save(context.Background(), key, strings.NewReader("x"), 1); err != nil {
		t.Fatalf("save %s: %v", key, err)
	}
}

// lcLineCount returns how many transcript lines a stream has, or -1 when the
// stream row itself is gone.
func lcLineCount(t *testing.T, app *App, key, streamID string) int {
	t.Helper()
	ctx := context.Background()
	stream, err := app.Store.GetStreamByID(ctx, key, streamID)
	if err != nil {
		t.Fatalf("GetStreamByID(%s): %v", streamID, err)
	}
	if stream == nil {
		return -1
	}
	lines, err := app.Store.GetTranscript(ctx, key, streamID)
	if err != nil {
		t.Fatalf("GetTranscript(%s): %v", streamID, err)
	}
	return len(lines)
}

// On R2 a stream that stores no media has nothing under raw/, and the
// activation-time reconcile used to read that as "aged out by the lifecycle
// rule" and delete it - transcript and all - the moment the channel's next
// stream started. The marker now gives the stream an object there; without one
// (a stream from before the marker, or a failed marker write) the same age
// floors as the periodic sweep must keep it.
func TestActivateRemoteKeepsEarlierNoneStream(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dropMarker bool
	}{
		{name: "with marker"},
		{name: "marker missing", dropMarker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "doki"
			app, mux := setupTestApp(t, []string{key})
			lcUseRemoteStorage(app)

			if rec := lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
				t.Fatalf("activate s1: status=%d body=%s", rec.Code, rec.Body.String())
			}
			line := model.Line{ID: 0, Timestamp: 100, Segments: json.RawMessage(`[{"timestamp":100,"text":"hi"}]`)}
			if rec := lcPost(t, mux, "/doki/line/s1", line); rec.Code != http.StatusOK {
				t.Fatalf("line: status=%d body=%s", rec.Code, rec.Body.String())
			}
			if rec := lcPost(t, mux, "/doki/deactivate?id=s1", nil); rec.Code != http.StatusOK {
				t.Fatalf("deactivate s1: status=%d body=%s", rec.Code, rec.Body.String())
			}
			lcWaitBackground(t, app)

			if tc.dropMarker {
				if err := app.Storage.DeleteFolder(context.Background(), storage.RawPrefix(key, "s1")); err != nil {
					t.Fatalf("drop marker: %v", err)
				}
			}

			if rec := lcPost(t, mux, "/doki/activate?id=s2&title=Two&startTime=200&mediaType=none", nil); rec.Code != http.StatusOK {
				t.Fatalf("activate s2: status=%d body=%s", rec.Code, rec.Body.String())
			}
			lcWaitBackground(t, app)

			if got := lcLineCount(t, app, key, "s1"); got != 1 {
				t.Fatalf("s1 after the next activation: lines=%d, want the stream and its 1 line kept (-1 = stream deleted)", got)
			}
		})
	}
}

// Starting a stream on object storage writes its retention marker under raw/,
// the prefix the reconcile probes. Local storage keeps its count-based
// retention and writes nothing.
func TestActivateWritesRetentionMarkerOnRemoteOnly(t *testing.T) {
	ctx := context.Background()

	t.Run("remote", func(t *testing.T) {
		app, mux := setupTestApp(t, []string{"doki"})
		lcUseRemoteStorage(app)
		if rec := lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
			t.Fatalf("activate: status=%d body=%s", rec.Code, rec.Body.String())
		}
		lcWaitBackground(t, app)

		rc, err := app.Storage.Get(ctx, storage.RetentionMarkerKey("doki", "s1"))
		if err != nil {
			t.Fatalf("retention marker not written: %v", err)
		}
		body, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read marker: %v", err)
		}
		if !strings.Contains(string(body), "doki/s1") {
			t.Errorf("marker body=%q, want it to name the stream", body)
		}
		exists, err := app.Storage.StreamExists(ctx, storage.RawPrefix("doki", "s1"))
		if err != nil || !exists {
			t.Errorf("raw prefix exists=%v err=%v, want the marker to make it exist", exists, err)
		}

		// Re-sending the activation of the live stream is a no-op and must not
		// rewrite the marker, which would push the stream's expiry back.
		path := filepath.Join(app.TempDir, filepath.FromSlash(storage.RetentionMarkerKey("doki", "s1")))
		if err := app.Storage.DeleteFolder(ctx, storage.RawPrefix("doki", "s1")); err != nil {
			t.Fatalf("drop marker: %v", err)
		}
		if rec := lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusAlreadyReported {
			t.Fatalf("re-activate: status=%d body=%s", rec.Code, rec.Body.String())
		}
		lcWaitBackground(t, app)
		if exists, _ := app.Storage.StreamExists(ctx, storage.RawPrefix("doki", "s1")); exists {
			t.Errorf("a no-op activation rewrote the marker at %s", path)
		}
	})

	t.Run("local", func(t *testing.T) {
		app, mux := setupTestApp(t, []string{"doki"})
		if rec := lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
			t.Fatalf("activate: status=%d body=%s", rec.Code, rec.Body.String())
		}
		lcWaitBackground(t, app)
		if exists, _ := app.Storage.StreamExists(ctx, storage.RawPrefix("doki", "s1")); exists {
			t.Error("local storage got a retention marker; its retention is count-based")
		}
	})
}

// The activation-time reconcile and the periodic sweep apply one rule: a
// stream is dropped only when nothing is left under raw/ and it is past the
// 24h floor (7 days for mediaType none).
func TestRemoteReconcileRules(t *testing.T) {
	const key = "doki"
	type seed struct {
		id, mediaType string
		age           time.Duration
		raw           bool // has an object under raw/: a chunk, or for "none" a marker
		wantKept      bool
	}
	seeds := []seed{
		{id: "young-audio-empty", mediaType: "audio", age: time.Hour, wantKept: true},
		{id: "old-audio-empty", mediaType: "audio", age: 48 * time.Hour, wantKept: false},
		{id: "old-audio-media", mediaType: "audio", age: 48 * time.Hour, raw: true, wantKept: true},
		{id: "old-none-unmarked", mediaType: "none", age: 48 * time.Hour, wantKept: true},
		{id: "expired-none-unmarked", mediaType: "none", age: 8 * 24 * time.Hour, wantKept: false},
		{id: "expired-none-marked", mediaType: "none", age: 8 * 24 * time.Hour, raw: true, wantKept: true},
	}

	for _, path := range []string{"activation", "sweep"} {
		t.Run(path, func(t *testing.T) {
			app, mux := setupTestApp(t, []string{key})
			lcUseRemoteStorage(app)
			for _, s := range seeds {
				lcSeedStream(t, app, key, s.id, s.mediaType, s.age)
				switch {
				case s.raw && s.mediaType == "none":
					lcSave(t, app, storage.RetentionMarkerKey(key, s.id))
				case s.raw:
					lcSave(t, app, storage.RawKey(key, s.id, "chunk0"))
				}
			}

			switch path {
			case "activation":
				if rec := lcPost(t, mux, "/doki/activate?id=new&title=New&startTime=100&mediaType=audio", nil); rec.Code != http.StatusOK {
					t.Fatalf("activate: status=%d body=%s", rec.Code, rec.Body.String())
				}
				lcWaitBackground(t, app)
			case "sweep":
				app.pruneExpiredStreams()
			}

			for _, s := range seeds {
				kept := lcLineCount(t, app, key, s.id) == 1
				if kept != s.wantKept {
					t.Errorf("%s: kept=%v want %v", s.id, kept, s.wantKept)
				}
			}
		})
	}
}

// An activation must not wait on object storage: the marker write and the
// reconcile's bucket listings run after the worker has its answer.
func TestActivateDoesNotWaitOnRemoteStorage(t *testing.T) {
	const key = "doki"
	app, mux := setupTestApp(t, []string{key})
	gated := &gatedRemoteStorage{
		MockRemoteStorage: &MockRemoteStorage{LocalStorage: app.Storage.(*storage.LocalStorage)},
		gate:              make(chan struct{}),
	}
	app.Storage = gated
	// Something old enough for the reconcile to probe.
	lcSeedStream(t, app, key, "old-audio-empty", "audio", 48*time.Hour)

	answered := make(chan int, 1)
	go func() {
		answered <- lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil).Code
	}()
	select {
	case code := <-answered:
		if code != http.StatusOK {
			t.Fatalf("activate: status=%d", code)
		}
	case <-time.After(5 * time.Second):
		close(gated.gate)
		t.Fatal("activate waited on object storage")
	}

	// The work still happens once storage answers.
	close(gated.gate)
	lcWaitBackground(t, app)
	if got := lcLineCount(t, app, key, "old-audio-empty"); got != -1 {
		t.Errorf("aged-out stream not reconciled after activation (lines=%d)", got)
	}
	if exists, _ := app.Storage.StreamExists(context.Background(), storage.RawPrefix(key, "s1")); !exists {
		t.Error("retention marker not written after storage answered")
	}
}

// gatedRemoteStorage is object storage whose Save and StreamExists wait until
// gate is closed, standing in for a slow bucket.
type gatedRemoteStorage struct {
	*MockRemoteStorage
	gate chan struct{}
}

func (g *gatedRemoteStorage) wait(ctx context.Context) error {
	select {
	case <-g.gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gatedRemoteStorage) Save(ctx context.Context, key string, data io.Reader, n int64) (string, error) {
	if err := g.wait(ctx); err != nil {
		return "", err
	}
	return g.MockRemoteStorage.Save(ctx, key, data, n)
}

func (g *gatedRemoteStorage) StreamExists(ctx context.Context, key string) (bool, error) {
	if err := g.wait(ctx); err != nil {
		return false, err
	}
	return g.MockRemoteStorage.StreamExists(ctx, key)
}

// lcFileBackedApp is setupTestApp over an on-disk database, plus a second
// handle to it through which a test injects database faults with triggers.
func lcFileBackedApp(t *testing.T, channel string) (*App, *http.ServeMux, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "lifecycle.db")
	st, err := store.Open(dbPath, config.DatabaseConfig{SkipWarmup: true})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg := config.Config{
		Credentials: config.Credentials{ApiKey: "test-api-key"},
		Channels:    []config.ChannelConfig{{Name: channel, NumPastStreams: 1}},
		Storage:     config.StorageConfig{Type: "local"},
	}
	app, err := NewApp(cfg, st, filepath.Join(dir, "tmp"), "test-version", "test-build-time")
	if err != nil {
		t.Fatalf("construct app: %v", err)
	}
	if err := app.Init(context.Background()); err != nil {
		t.Fatalf("init app: %v", err)
	}
	t.Cleanup(func() { app.Close() })

	faults, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open fault handle: %v", err)
	}
	t.Cleanup(func() { faults.Close() })

	mux := http.NewServeMux()
	app.RegisterRoutes(mux)
	return app, mux, faults
}

// lcExec runs a statement on the fault-injection handle.
func lcExec(t *testing.T, db *sql.DB, stmt string) {
	t.Helper()
	if _, err := db.Exec(stmt); err != nil {
		t.Fatalf("exec %q: %v", stmt, err)
	}
}

const (
	lcFailStreamInsert = `CREATE TRIGGER lc_fail_insert BEFORE INSERT ON streams BEGIN SELECT RAISE(ABORT, 'injected fault'); END`
	lcFailLiveUpdate   = `CREATE TRIGGER lc_fail_live BEFORE UPDATE OF is_live ON streams BEGIN SELECT RAISE(ABORT, 'injected fault'); END`
)

// A database error during activation used to answer 208, which both workers
// read as "activated": they started capturing, and every line went into a
// stream that did not exist. It must be a 5xx the worker retries, and a line
// for the missing stream must not be stored.
func TestActivateDBErrorIsNotAlreadyReported(t *testing.T) {
	app, mux, faults := lcFileBackedApp(t, "doki")
	ctx := context.Background()

	lcExec(t, faults, lcFailStreamInsert)
	rec := lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("activate during a DB fault: status=%d body=%s, want 500", rec.Code, rec.Body.String())
	}
	if s, _ := app.Store.GetStreamByID(ctx, "doki", "s1"); s != nil {
		t.Fatal("stream row exists after the failed activation")
	}

	line := model.Line{ID: 0, Timestamp: 100, Segments: json.RawMessage(`[]`)}
	if rec := lcPost(t, mux, "/doki/line/s1", line); rec.Code != http.StatusConflict {
		t.Fatalf("line for the missing stream: status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
	if lines, _ := app.Store.GetTranscript(ctx, "doki", "s1"); len(lines) != 0 {
		t.Fatalf("stored %d orphan line(s) for a stream that does not exist", len(lines))
	}

	// The worker's retry succeeds once the fault clears.
	lcExec(t, faults, `DROP TRIGGER lc_fail_insert`)
	if rec := lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("retried activate: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := lcPost(t, mux, "/doki/line/s1", line); rec.Code != http.StatusOK {
		t.Fatalf("line after activation: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// When the previous stream cannot be ended, the new one must not be created:
// a retry would then find the new stream live and answer 208, leaving the
// previous one live for good.
func TestActivateStopsWhenPreviousStreamCannotEnd(t *testing.T) {
	app, mux, faults := lcFileBackedApp(t, "doki")
	ctx := context.Background()

	if rec := lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate s1: status=%d", rec.Code)
	}
	lcExec(t, faults, lcFailLiveUpdate)
	if rec := lcPost(t, mux, "/doki/activate?id=s2&title=Two&startTime=200&mediaType=none", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("activate s2 during a DB fault: status=%d body=%s, want 500", rec.Code, rec.Body.String())
	}
	if s, _ := app.Store.GetStreamByID(ctx, "doki", "s2"); s != nil {
		t.Fatal("s2 was created although s1 could not be ended")
	}

	lcExec(t, faults, `DROP TRIGGER lc_fail_live`)
	if rec := lcPost(t, mux, "/doki/activate?id=s2&title=Two&startTime=200&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("retried activate s2: status=%d body=%s", rec.Code, rec.Body.String())
	}
	s1, _ := app.Store.GetStreamByID(ctx, "doki", "s1")
	s2, _ := app.Store.GetStreamByID(ctx, "doki", "s2")
	if s1 == nil || s1.IsLive {
		t.Errorf("s1=%+v, want it kept and not live", s1)
	}
	if s2 == nil || !s2.IsLive {
		t.Errorf("s2=%+v, want it live", s2)
	}
}

// A database error during deactivation used to answer 208, so the cloud
// worker dropped its pending deactivate while the stream stayed live here.
func TestDeactivateDBErrorIsNotAlreadyReported(t *testing.T) {
	app, mux, faults := lcFileBackedApp(t, "doki")
	ctx := context.Background()

	if rec := lcPost(t, mux, "/doki/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate: status=%d", rec.Code)
	}
	lcExec(t, faults, lcFailLiveUpdate)
	if rec := lcPost(t, mux, "/doki/deactivate?id=s1", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("deactivate during a DB fault: status=%d body=%s, want 500", rec.Code, rec.Body.String())
	}
	if s, _ := app.Store.GetStreamByID(ctx, "doki", "s1"); s == nil || !s.IsLive {
		t.Fatalf("s1=%+v, want it still live after the failed deactivation", s)
	}

	lcExec(t, faults, `DROP TRIGGER lc_fail_live`)
	if rec := lcPost(t, mux, "/doki/deactivate?id=s1", nil); rec.Code != http.StatusOK {
		t.Fatalf("retried deactivate: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Nothing left to do is still 208.
	if rec := lcPost(t, mux, "/doki/deactivate?id=s1", nil); rec.Code != http.StatusAlreadyReported {
		t.Fatalf("repeat deactivate: status=%d, want 208", rec.Code)
	}
}

// A line for a stream the server does not have is answered 409, and the
// worker's resulting /sync creates the stream as the channel's current one.
func TestLineForUnknownStreamRecoversThroughSync(t *testing.T) {
	const key = "doki"
	app, mux := setupTestApp(t, []string{key})
	ctx := context.Background()

	// An earlier stream, so "current" has something to lose to.
	if rec := lcPost(t, mux, "/doki/activate?id=old&title=Old&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate old: status=%d", rec.Code)
	}
	if rec := lcPost(t, mux, "/doki/deactivate?id=old", nil); rec.Code != http.StatusOK {
		t.Fatalf("deactivate old: status=%d", rec.Code)
	}

	line0 := model.Line{ID: 0, Timestamp: 100, Segments: json.RawMessage(`[{"timestamp":100,"text":"a"}]`)}
	if rec := lcPost(t, mux, "/doki/line/ghost", line0); rec.Code != http.StatusConflict {
		t.Fatalf("line for unknown stream: status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}

	sync := model.WorkerData{
		StreamID:    "ghost",
		StreamTitle: "Ghost",
		StartTime:   "200",
		IsLive:      true,
		MediaType:   "none",
		Transcript:  []model.Line{line0},
	}
	if rec := lcPost(t, mux, "/doki/sync", sync); rec.Code != http.StatusOK {
		t.Fatalf("sync: status=%d body=%s", rec.Code, rec.Body.String())
	}

	recent, err := app.Store.GetRecentStream(ctx, key)
	if err != nil {
		t.Fatalf("GetRecentStream: %v", err)
	}
	if recent == nil || recent.StreamID != "ghost" {
		t.Fatalf("recent stream=%+v, want the stream the sync created", recent)
	}
	if recent.ActivatedTime == 0 {
		t.Error("sync created the stream with activated_time 0")
	}
	if got := lcLineCount(t, app, key, "ghost"); got != 1 {
		t.Errorf("ghost lines=%d want 1", got)
	}
	line1 := model.Line{ID: 1, Timestamp: 110, Segments: json.RawMessage(`[]`)}
	if rec := lcPost(t, mux, "/doki/line/ghost", line1); rec.Code != http.StatusOK {
		t.Fatalf("next line after sync: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// lcViewer connects a WebSocket viewer to the channel and reads past its
// initial sync, so what it reads next is what was broadcast.
func lcViewer(t *testing.T, mux *http.ServeMux, key string) *websocket.Conn {
	t.Helper()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/"+key+"/websocket", nil)
	if err != nil {
		t.Fatalf("dial viewer: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	lcNextEvent(t, conn, ws.EventSync)
	return conn
}

// lcNextEvent reads the viewer's messages until one with the given event,
// returning its data, and fails the test if none arrives.
func lcNextEvent(t *testing.T, conn *websocket.Conn, event ws.EventType) json.RawMessage {
	t.Helper()
	for {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg feedMessage
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("waiting for %s: %v", event, err)
		}
		if msg.Event == event {
			return msg.Data
		}
	}
}

// A stream whose activation was lost (the server was restarting as one stream
// ended and the next began) is created by the worker's /sync, after its first
// line got a 409. That sync used to only write the row: it became the
// channel's current stream while the previous one stayed live for good -
// hidden from the past streams, refusing deletion, never ended by a later
// activation - viewers kept appending its lines to the previous stream's
// transcript, and on R2 it had no retention marker. It must start the stream
// the way the activation would have.
func TestSyncCreatedStreamStartsLikeAnActivation(t *testing.T) {
	const key = "doki"
	app, mux := setupTestApp(t, []string{key})
	lcUseRemoteStorage(app)
	ctx := context.Background()

	if rec := lcPost(t, mux, "/doki/activate?id=A&title=First&startTime=100&mediaType=audio", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate A: status=%d", rec.Code)
	}
	lcWaitBackground(t, app)
	viewer := lcViewer(t, mux, key)

	// A ends and B starts while the server is away: neither the deactivate
	// nor the activate arrives, and B's first line is refused.
	line0 := model.Line{ID: 0, Timestamp: 200, Segments: json.RawMessage(`[{"timestamp":200,"text":"b0"}]`)}
	if rec := lcPost(t, mux, "/doki/line/B", line0); rec.Code != http.StatusConflict {
		t.Fatalf("line for B: status=%d, want 409", rec.Code)
	}
	line1 := model.Line{ID: 1, Timestamp: 210, Segments: json.RawMessage(`[{"timestamp":210,"text":"b1"}]`)}
	sync := model.WorkerData{
		StreamID: "B", StreamTitle: "Second", StartTime: "200", IsLive: true, MediaType: "audio",
		Transcript: []model.Line{line0, line1},
	}
	if rec := lcPost(t, mux, "/doki/sync", sync); rec.Code != http.StatusOK {
		t.Fatalf("sync B: status=%d body=%s", rec.Code, rec.Body.String())
	}
	lcWaitBackground(t, app)

	recent, _ := app.Store.GetRecentStream(ctx, key)
	if recent == nil || recent.StreamID != "B" || !recent.IsLive {
		t.Fatalf("current stream = %+v, want B, live", recent)
	}
	a, _ := app.Store.GetStreamByID(ctx, key, "A")
	if a == nil || a.IsLive {
		t.Fatalf("A = %+v, want it ended", a)
	}
	past, err := app.Store.GetPastStreams(ctx, key, "B")
	if err != nil || len(past) != 1 || past[0].StreamID != "A" {
		t.Errorf("past streams = %+v (err %v), want A listed", past, err)
	}
	if exists, _ := app.Storage.StreamExists(ctx, storage.RawPrefix(key, "B")); !exists {
		t.Error("B has no retention marker on object storage")
	}

	// Viewers switch to B and get its whole transcript, not just its last line.
	var started ws.EventNewStreamData
	if err := json.Unmarshal(lcNextEvent(t, viewer, ws.EventNewStream), &started); err != nil || started.StreamID != "B" || !started.IsLive {
		t.Fatalf("newStream = %+v (err %v), want B, live", started, err)
	}
	var synced feedSync
	if err := json.Unmarshal(lcNextEvent(t, viewer, ws.EventSync), &synced); err != nil {
		t.Fatalf("decode sync: %v", err)
	}
	if synced.StreamID != "B" || len(synced.Transcript) != 2 {
		t.Errorf("sync = %+v, want B with both lines", synced)
	}

	// A later deactivation of A finds nothing to do, and B carries on.
	if rec := lcPost(t, mux, "/doki/deactivate?id=A", nil); rec.Code != http.StatusAlreadyReported {
		t.Errorf("deactivate A: status=%d, want 208", rec.Code)
	}
	line2 := model.Line{ID: 2, Timestamp: 220, Segments: json.RawMessage(`[]`)}
	if rec := lcPost(t, mux, "/doki/line/B", line2); rec.Code != http.StatusOK {
		t.Errorf("next line for B: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// A /sync for a stream that has a row - the worker resyncing after a line id
// mismatch, or its end-of-capture resync - is no new stream: it must not end
// another stream or switch viewers over.
func TestSyncOfExistingStreamEndsNothingElse(t *testing.T) {
	const key = "doki"
	app, mux := setupTestApp(t, []string{key})
	ctx := context.Background()

	for _, id := range []string{"A", "B"} {
		if rec := lcPost(t, mux, "/doki/activate?id="+id+"&title="+id+"&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
			t.Fatalf("activate %s: status=%d", id, rec.Code)
		}
	}
	// A late resync of the ended A.
	sync := model.WorkerData{StreamID: "A", StreamTitle: "A", StartTime: "100", IsLive: false, MediaType: "none",
		Transcript: []model.Line{{ID: 0, Timestamp: 1, Segments: json.RawMessage(`[]`)}}}
	if rec := lcPost(t, mux, "/doki/sync", sync); rec.Code != http.StatusOK {
		t.Fatalf("sync A: status=%d body=%s", rec.Code, rec.Body.String())
	}
	recent, _ := app.Store.GetRecentStream(ctx, key)
	if recent == nil || recent.StreamID != "B" || !recent.IsLive {
		t.Errorf("current stream = %+v, want B, still live", recent)
	}
	if got := lcLineCount(t, app, key, "A"); got != 1 {
		t.Errorf("A lines = %d, want the synced 1", got)
	}
}

// The worker never learns of an admin's correction to a stream, so its /sync
// (and its end-of-capture resync) carries the details it first saw. Those
// used to overwrite the row and silently revert the edit; an edited field now
// keeps the admin's value, and the fields not edited still follow the worker.
func TestSyncKeepsAdminEdits(t *testing.T) {
	const key = "doki"
	app, mux := setupTestApp(t, []string{key})
	ctx := context.Background()

	if rec := lcPost(t, mux, "/doki/activate?id=s1&title=Original&startTime=100&mediaType=audio", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate: status=%d", rec.Code)
	}
	start := "150"
	if err := app.Store.UpdateStream(ctx, key, "s1", store.StreamUpdate{StartTime: &start}); err != nil {
		t.Fatalf("admin edit: %v", err)
	}

	sync := model.WorkerData{StreamID: "s1", StreamTitle: "Retitled", StartTime: "100", IsLive: false, MediaType: "audio",
		Transcript: []model.Line{{ID: 0, Timestamp: 1, Segments: json.RawMessage(`[]`)}}}
	if rec := lcPost(t, mux, "/doki/sync", sync); rec.Code != http.StatusOK {
		t.Fatalf("sync: status=%d body=%s", rec.Code, rec.Body.String())
	}

	got, _ := app.Store.GetStreamByID(ctx, key, "s1")
	if got == nil || got.StartTime != "150" {
		t.Fatalf("stream = %+v, want the admin's start time 150 kept", got)
	}
	if got.StreamTitle != "Retitled" || got.IsLive {
		t.Errorf("stream = %+v, want the unedited title and the live flag to follow the worker", got)
	}
	past, _ := app.Store.GetPastStreams(ctx, key, "")
	if len(past) != 1 || past[0].StartTime != "150" {
		t.Errorf("past streams = %+v, want the edit there too", past)
	}
}
