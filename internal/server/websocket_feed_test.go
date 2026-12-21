package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"live-transcript-server/internal/model"
	"live-transcript-server/internal/ws"

	"github.com/gorilla/websocket"
)

// feedMessage is a server message with its data left undecoded.
type feedMessage struct {
	Event ws.EventType    `json:"event"`
	Data  json.RawMessage `json:"data"`
}

// feedSync is the part of a sync or partialSync payload the feed tests check.
type feedSync struct {
	StreamID    string `json:"streamId"`
	StreamTitle string `json:"streamTitle"`
	IsLive      bool   `json:"isLive"`
	MediaType   string `json:"mediaType"`
	Transcript  []struct {
		ID             int    `json:"id"`
		MediaAvailable bool   `json:"mediaAvailable"`
		FileID         string `json:"fileId"`
	} `json:"transcript"`
}

// followTranscript reads one viewer's messages the way the web client applies
// them and checks the strict order a viewer needs: any partialSync, then the
// sync, then exactly the lines after the sync's last one, each once and in
// order. It returns once the viewer holds line finalID.
func followTranscript(conn *websocket.Conn, finalID int) error {
	synced := false
	last := -1
	for !synced || last < finalID {
		conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		var msg feedMessage
		if err := conn.ReadJSON(&msg); err != nil {
			return fmt.Errorf("read (synced=%v, last line %d): %w", synced, last, err)
		}
		switch msg.Event {
		case ws.EventPartialSync:
			if synced {
				return fmt.Errorf("partialSync after the sync")
			}
		case ws.EventSync:
			if synced {
				return fmt.Errorf("a second sync")
			}
			var data feedSync
			if err := json.Unmarshal(msg.Data, &data); err != nil {
				return fmt.Errorf("decode sync: %w", err)
			}
			for i, line := range data.Transcript {
				if line.ID != i {
					return fmt.Errorf("sync transcript has line %d at index %d", line.ID, i)
				}
			}
			synced = true
			last = len(data.Transcript) - 1
		case ws.EventNewLine:
			var line ws.EventNewLineData
			if err := json.Unmarshal(msg.Data, &line); err != nil {
				return fmt.Errorf("decode newLine: %w", err)
			}
			if !synced {
				// The sync that follows replaces the transcript, so this line
				// would be lost for good.
				return fmt.Errorf("newLine %d arrived before the sync", line.LineID)
			}
			if line.LineID != last+1 {
				return fmt.Errorf("after line %d the next newLine was %d", last, line.LineID)
			}
			last = line.LineID
		}
	}
	return nil
}

// TestWebsocketSyncUnderConcurrentLines is the repro for a lost line: viewers
// connect while the worker keeps committing lines. It runs on an on-disk
// database because its pooled connections let a commit land while a viewer's
// snapshot is being read; the in-memory test database is pinned to one
// connection, which serializes the two and hides the race. Every viewer must
// end with a contiguous transcript.
func TestWebsocketSyncUnderConcurrentLines(t *testing.T) {
	const (
		channel  = "feed-order"
		streamID = "feed-order-stream"
		seeded   = 3000 // long enough that reading the snapshot takes a while
		inserted = 150
		viewers  = 30
	)
	app, mux, _ := lcFileBackedApp(t, channel)
	ctx := context.Background()
	if err := app.Store.UpsertStream(ctx, &model.Stream{
		ChannelID: channel, StreamID: streamID, StreamTitle: "Order", StartTime: "1700000000",
		IsLive: true, MediaType: "audio", ActivatedTime: time.Now().UnixMicro(),
	}); err != nil {
		t.Fatalf("upsert stream: %v", err)
	}
	if err := app.Store.ReplaceTranscript(ctx, channel, streamID, benchLines(seeded)); err != nil {
		t.Fatalf("seed transcript: %v", err)
	}

	server := httptest.NewServer(mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/" + channel + "/websocket"
	finalID := seeded + inserted - 1

	// The worker: one line every couple of milliseconds, through the real
	// handler so each commit and broadcast runs on its own request goroutine.
	writerDone := make(chan error, 1)
	go func() {
		client := server.Client()
		for id := seeded; id <= finalID; id++ {
			body := fmt.Sprintf(`{"id":%d,"timestamp":%d,"segments":[{"timestamp":%d,"text":"line %d"}]}`, id, id, id, id)
			req, _ := http.NewRequest(http.MethodPost, server.URL+"/"+channel+"/line/"+streamID, strings.NewReader(body))
			req.Header.Set("X-API-Key", app.ApiKey)
			resp, err := client.Do(req)
			if err != nil {
				writerDone <- fmt.Errorf("post line %d: %w", id, err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				writerDone <- fmt.Errorf("post line %d: %s", id, resp.Status)
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		writerDone <- nil
	}()

	// The viewers connect spread over the writer's run.
	var wg sync.WaitGroup
	errs := make(chan error, viewers)
	for i := range viewers {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * 10 * time.Millisecond)
			conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				errs <- fmt.Errorf("viewer %d: dial: %w", i, err)
				return
			}
			defer conn.Close()
			if err := followTranscript(conn, finalID); err != nil {
				errs <- fmt.Errorf("viewer %d: %w", i, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	failed := 0
	for err := range errs {
		failed++
		t.Error(err)
	}
	if failed > 0 {
		t.Errorf("%d of %d viewers did not end with a contiguous transcript", failed, viewers)
	}
}

// feedSnapshot returns the channel's shared sync, or nil when there is none.
func feedSnapshot(cs *ChannelState) *syncSnapshot {
	cs.feed.mu.Lock()
	defer cs.feed.mu.Unlock()
	return cs.feed.snapshot
}

// connectForSync dials a viewer and returns the raw bytes of its sync message,
// decoded as well.
func connectForSync(t *testing.T, wsURL string) ([]byte, feedSync) {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	for {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read sync: %v", err)
		}
		var msg feedMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("decode message: %v", err)
		}
		if msg.Event != ws.EventSync {
			continue
		}
		var data feedSync
		if err := json.Unmarshal(msg.Data, &data); err != nil {
			t.Fatalf("decode sync: %v", err)
		}
		return raw, data
	}
}

// TestWebsocketSyncIsShared: viewers that join with nothing written in
// between get the same prepared sync rather than each building their own,
// and the wire bytes stay what the per-viewer path sent.
func TestWebsocketSyncIsShared(t *testing.T) {
	key := "feed-shared"
	app, mux := setupTestApp(t, []string{key})
	seedExampleData(t, app, key)
	server := httptest.NewServer(mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/" + key + "/websocket"
	cs := app.Channels[key]

	// A viewer that stays for the whole test: the shared sync is dropped
	// when the last one leaves (TestWebsocketIdleSyncIsReleased).
	holder, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer holder.Close()

	first, _ := connectForSync(t, wsURL)
	snapshot := feedSnapshot(cs)
	if snapshot == nil {
		t.Fatal("no shared sync after a viewer joined")
	}
	second, _ := connectForSync(t, wsURL)
	if got := feedSnapshot(cs); got != snapshot {
		t.Error("a viewer joining with nothing written rebuilt the sync")
	}
	if !bytes.Equal(first, second) {
		t.Errorf("viewers got different syncs:\n%s\n%s", first, second)
	}

	// The exact bytes the old per-viewer WriteJSON produced.
	stream, err := app.Store.GetRecentStream(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	transcript, err := app.Store.GetTranscript(context.Background(), key, stream.StreamID)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	json.NewEncoder(&want).Encode(ws.Message{Event: ws.EventSync, Data: &ws.EventSyncData{
		StreamID: stream.StreamID, StreamTitle: stream.StreamTitle, StartTime: stream.StartTime,
		MediaType: stream.MediaType, MediaBaseURL: app.Storage.GetURL(""), IsLive: stream.IsLive,
		Transcript: transcript,
	}})
	if !bytes.Equal(first, want.Bytes()) {
		t.Errorf("sync bytes changed:\n got %s\nwant %s", first, want.Bytes())
	}
}

// TestWebsocketWritesRefreshSharedSync runs every write path that changes what
// a sync holds, between two viewers joining: the second must see the write.
// A path that forgot to take the feed lock would leave the shared sync stale,
// and every later viewer would join without the change.
func TestWebsocketWritesRefreshSharedSync(t *testing.T) {
	const (
		key = "feed-writes"
		cur = "cur-stream"
		old = "old-stream"
	)
	// mediaBody is a multipart upload of a dummy chunk.
	mediaBody := func(t *testing.T) (*bytes.Buffer, string) {
		body := new(bytes.Buffer)
		w := multipart.NewWriter(body)
		part, err := w.CreateFormFile("file", "chunk.raw")
		if err != nil {
			t.Fatal(err)
		}
		part.Write([]byte("dummy audio"))
		w.Close()
		return body, w.FormDataContentType()
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, app *App, mux *http.ServeMux)
		write func(t *testing.T, app *App, mux *http.ServeMux)
		check func(t *testing.T, sync feedSync)
	}{
		{
			name: "line",
			write: func(t *testing.T, app *App, mux *http.ServeMux) {
				rec := lcPost(t, mux, "/"+key+"/line/"+cur, model.Line{ID: 3, Timestamp: 3, Segments: json.RawMessage(`[]`)})
				if rec.Code != http.StatusOK {
					t.Fatalf("line: %d %s", rec.Code, rec.Body)
				}
			},
			check: func(t *testing.T, sync feedSync) {
				if len(sync.Transcript) != 4 {
					t.Errorf("sync has %d lines, want 4", len(sync.Transcript))
				}
			},
		},
		{
			name: "worker sync",
			write: func(t *testing.T, app *App, mux *http.ServeMux) {
				rec := lcPost(t, mux, "/"+key+"/sync", model.WorkerData{
					StreamID: cur, StreamTitle: "Resynced", StartTime: "1700000000", IsLive: true, MediaType: "audio",
					Transcript: []model.Line{{ID: 0, Segments: json.RawMessage(`[]`)}, {ID: 1, Segments: json.RawMessage(`[]`)}},
				})
				if rec.Code != http.StatusOK {
					t.Fatalf("sync: %d %s", rec.Code, rec.Body)
				}
			},
			check: func(t *testing.T, sync feedSync) {
				if sync.StreamTitle != "Resynced" || len(sync.Transcript) != 2 {
					t.Errorf("sync is %q with %d lines, want \"Resynced\" with 2", sync.StreamTitle, len(sync.Transcript))
				}
			},
		},
		{
			name: "media",
			write: func(t *testing.T, app *App, mux *http.ServeMux) {
				body, contentType := mediaBody(t)
				req := httptest.NewRequest(http.MethodPost, "/"+key+"/media/"+cur+"/1", body)
				req.Header.Set("Content-Type", contentType)
				req.Header.Set("X-API-Key", app.ApiKey)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("media: %d %s", rec.Code, rec.Body)
				}
			},
			check: func(t *testing.T, sync feedSync) {
				if len(sync.Transcript) < 2 || !sync.Transcript[1].MediaAvailable || sync.Transcript[1].FileID == "" {
					t.Errorf("line 1 has no media in the sync: %+v", sync.Transcript)
				}
			},
		},
		{
			name: "activate",
			write: func(t *testing.T, app *App, mux *http.ServeMux) {
				rec := lcPost(t, mux, "/"+key+"/activate?id=next-stream&title=Next&startTime=1700000500&mediaType=audio", nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("activate: %d %s", rec.Code, rec.Body)
				}
			},
			check: func(t *testing.T, sync feedSync) {
				if sync.StreamID != "next-stream" || len(sync.Transcript) != 0 {
					t.Errorf("sync is for %q with %d lines, want the new stream, empty", sync.StreamID, len(sync.Transcript))
				}
			},
		},
		{
			name: "deactivate",
			write: func(t *testing.T, app *App, mux *http.ServeMux) {
				rec := lcPost(t, mux, "/"+key+"/deactivate?id="+cur, nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("deactivate: %d %s", rec.Code, rec.Body)
				}
			},
			check: func(t *testing.T, sync feedSync) {
				if sync.IsLive {
					t.Error("sync still says the stream is live")
				}
			},
		},
		{
			name: "admin edit",
			write: func(t *testing.T, app *App, mux *http.ServeMux) {
				rec := adminReq(t, mux, http.MethodPost, "/"+key+"/admin/stream/"+cur, "admin-"+key, map[string]any{"streamTitle": "Edited"})
				if rec.Code != http.StatusNoContent {
					t.Fatalf("edit: %d %s", rec.Code, rec.Body)
				}
			},
			check: func(t *testing.T, sync feedSync) {
				if sync.StreamTitle != "Edited" {
					t.Errorf("sync title %q, want \"Edited\"", sync.StreamTitle)
				}
			},
		},
		{
			name: "admin delete",
			setup: func(t *testing.T, app *App, mux *http.ServeMux) {
				// Only a stream that is not live can be deleted.
				if err := app.Store.SetStreamLive(context.Background(), key, cur, false); err != nil {
					t.Fatal(err)
				}
			},
			write: func(t *testing.T, app *App, mux *http.ServeMux) {
				rec := adminReq(t, mux, http.MethodDelete, "/"+key+"/admin/stream/"+cur, "admin-"+key, nil)
				if rec.Code != http.StatusNoContent {
					t.Fatalf("delete: %d %s", rec.Code, rec.Body)
				}
			},
			check: func(t *testing.T, sync feedSync) {
				if sync.StreamID != old {
					t.Errorf("sync is for %q, want %q now that the newer stream is gone", sync.StreamID, old)
				}
			},
		},
		{
			name: "remote reconcile",
			setup: func(t *testing.T, app *App, mux *http.ServeMux) {
				// Nothing is stored under either stream's raw/ prefix, so
				// both read as aged out by the bucket's lifecycle rule.
				lcUseRemoteStorage(app)
			},
			write: func(t *testing.T, app *App, mux *http.ServeMux) {
				app.pruneRemoteChannel(context.Background(), app.Channels[key], "")
			},
			check: func(t *testing.T, sync feedSync) {
				if sync.StreamID != "" {
					t.Errorf("sync is for %q, want no stream once both were pruned", sync.StreamID)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, mux := setupTestApp(t, []string{key})
			app.Media = fakeProcessor{}
			ctx := context.Background()
			// Both streams are older than the remote reconcile's age floors.
			lcSeedStream(t, app, key, old, "audio", 10*24*time.Hour)
			if err := app.Store.UpsertStream(ctx, &model.Stream{
				ChannelID: key, StreamID: cur, StreamTitle: "Current", StartTime: "1700000000",
				IsLive: true, MediaType: "audio", ActivatedTime: time.Now().Add(-48 * time.Hour).UnixMicro(),
			}); err != nil {
				t.Fatal(err)
			}
			if err := app.Store.ReplaceTranscript(ctx, key, cur, benchLines(3)); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(t, app, mux)
			}

			server := httptest.NewServer(mux)
			defer server.Close()
			wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/" + key + "/websocket"

			// A viewer that stays throughout, so only the write can discard
			// the shared sync (the last viewer leaving drops it too).
			holder, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer holder.Close()

			before, _ := connectForSync(t, wsURL) // builds the shared sync
			if feedSnapshot(app.Channels[key]) == nil {
				t.Fatal("no shared sync after a viewer joined")
			}
			tc.write(t, app, mux)
			after, sync := connectForSync(t, wsURL)
			if bytes.Equal(before, after) {
				t.Fatal("the viewer joining after the write got the sync from before it")
			}
			tc.check(t, sync)
		})
	}
}

// TestWebsocketSyncFailureClosesConnection: when the sync cannot be built the
// viewer is told to reconnect, rather than left connected waiting for a sync
// that never comes, and its slot is released.
func TestWebsocketSyncFailureClosesConnection(t *testing.T) {
	const key = "feed-fail"
	app, mux, faults := lcFileBackedApp(t, key)
	lcExec(t, faults, "ALTER TABLE transcripts RENAME TO transcripts_gone")
	syncFailedBefore := disconnectCount(ws.DisconnectSyncFailed)
	totalBefore := disconnectTotal(t)
	cached0, built0, failed0 := syncCounts(key)

	server := httptest.NewServer(mux)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/"+key+"/websocket", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err = conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Fatalf("read = %v, want a close with code %d", err, websocket.CloseInternalServerErr)
	}
	waitFor(t, 2*time.Second, "the slot to be released", func() bool {
		return app.Channels[key].Hub.Connections() == 0
	})
	// Counted once each: as a failed sync, and as a viewer that left
	// because of it (before its slot was released).
	if c, b, f := syncCounts(key); c-cached0 != 0 || b-built0 != 0 || f-failed0 != 1 {
		t.Errorf("lt_ws_sync_total rose by cached %v built %v failed %v, want 0, 0, 1", c-cached0, b-built0, f-failed0)
	}
	if got := disconnectCount(ws.DisconnectSyncFailed) - syncFailedBefore; got != 1 {
		t.Errorf("sync_failed counted %v viewers, want 1", got)
	}
	if got := disconnectTotal(t) - totalBefore; got != 1 {
		t.Errorf("the viewer was counted %v times in all, want 1", got)
	}
}

// TestWebsocketIdleSyncIsReleased: the shared sync used to stay on the heap
// until the channel's next write - after a stream ends, often days - with no
// viewer left to send it to: megabytes for a long transcript. It goes when
// the last viewer leaves, the feed version stays (nothing was written), and
// the next viewer rebuilds it.
func TestWebsocketIdleSyncIsReleased(t *testing.T) {
	const key = "feed-idle"
	app, mux := setupTestApp(t, []string{key})
	seedExampleData(t, app, key)
	server := httptest.NewServer(mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/" + key + "/websocket"
	cs := app.Channels[key]

	stay, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	connectForSync(t, wsURL) // joins and leaves
	waitFor(t, 2*time.Second, "the leaving viewer to be removed", func() bool { return cs.Hub.ClientCount() == 1 })
	if feedSnapshot(cs) == nil {
		t.Fatal("the shared sync was dropped while a viewer was still connected")
	}

	cs.feed.mu.Lock()
	version := cs.feed.version
	cs.feed.mu.Unlock()
	stay.Close()
	waitFor(t, 2*time.Second, "the idle sync to be released", func() bool { return feedSnapshot(cs) == nil })
	cs.feed.mu.Lock()
	if cs.feed.version != version {
		t.Errorf("feed version moved from %d to %d with nothing written", version, cs.feed.version)
	}
	cs.feed.mu.Unlock()

	if _, sync := connectForSync(t, wsURL); sync.StreamID != "stream-1" || len(sync.Transcript) != 2 {
		t.Errorf("the next viewer's rebuilt sync = %+v", sync)
	}
}

// A viewer that did not negotiate compression shares the uncompressed frame
// gorilla builds eagerly for every prepared message, instead of building and
// holding a second copy: its connection's compression level is 0.
func TestOffersDeflate(t *testing.T) {
	cases := []struct {
		header []string
		want   bool
	}{
		{nil, false},
		{[]string{"permessage-deflate; client_max_window_bits"}, true},
		{[]string{"x-webkit-deflate-frame", "permessage-deflate"}, true},
		{[]string{"x-webkit-deflate-frame"}, false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, v := range c.header {
			r.Header.Add("Sec-WebSocket-Extensions", v)
		}
		if got := offersDeflate(r); got != c.want {
			t.Errorf("offersDeflate(%q) = %v, want %v", c.header, got, c.want)
		}
	}
}
