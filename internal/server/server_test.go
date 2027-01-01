package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/storage"
	"live-transcript-server/internal/store"
	"live-transcript-server/internal/ws"

	_ "github.com/mattn/go-sqlite3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func TestServer_ActivateDeactivate(t *testing.T) {
	key := "test-channel"
	app, mux := setupTestApp(t, []string{key})
	apiKey := app.ApiKey
	ctx := context.Background()

	// Test Activate
	// URL must match the registered pattern /{channel}/activate
	req, _ := http.NewRequest("POST", fmt.Sprintf("/%s/activate?id=stream1&title=TestStream&startTime=%d&mediaType=video", key, time.Now().Unix()), nil)
	req.Header.Set("X-API-Key", apiKey)
	rr := httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v body: %s", rr.Code, rr.Body.String())
	}

	// Verify DB state
	stream, err := app.Store.GetRecentStream(ctx, key)
	if err != nil {
		t.Fatalf("failed to get stream: %v", err)
	}
	if stream == nil {
		t.Fatal("stream not found in db")
	}
	if stream.StreamID != "stream1" {
		t.Errorf("expected streamID stream1, got %s", stream.StreamID)
	}
	if stream.StreamTitle != "TestStream" {
		t.Errorf("expected streamTitle TestStream, got %s", stream.StreamTitle)
	}
	if !stream.IsLive {
		t.Error("expected stream to be live")
	}
	if stream.MediaType != "video" {
		t.Errorf("expected mediaType video, got %s", stream.MediaType)
	}

	// Insert transcripts for tests
	lines := []model.Line{
		{ID: 0, Timestamp: 100, Segments: json.RawMessage(`[{"text": "First"}]`)},
		{ID: 2, Timestamp: 300, Segments: json.RawMessage(`[{"text": "Third"}]`)},
		{ID: 1, Timestamp: 200, Segments: json.RawMessage(`[{"text": "Second"}]`)},
	}
	if err := app.Store.ReplaceTranscript(ctx, key, "stream1", lines); err != nil {
		t.Fatalf("failed to replace transcript: %v", err)
	}
	// Verify transcripts are there
	transcripts, err := app.Store.GetTranscript(ctx, key, "stream1")
	if err != nil {
		t.Fatalf("failed to get transcripts: %v", err)
	}
	if len(transcripts) != 3 {
		t.Errorf("expected 3 transcripts, got %d", len(transcripts))
	}

	// Test activate again with same ID but different title
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/activate?id=stream1&title=TestStream2&startTime=%d&mediaType=none", key, time.Now().Unix()), nil)
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusAlreadyReported {
		t.Errorf("expected status 208, got %v body: %s", rr.Code, rr.Body.String())
	}
	// Verify DB state
	stream, err = app.Store.GetRecentStream(ctx, key)
	if err != nil {
		t.Fatalf("failed to get stream: %v", err)
	}
	if stream == nil {
		t.Fatal("stream not found in db")
	}
	if stream.StreamID != "stream1" {
		t.Errorf("expected streamID stream1, got %s", stream.StreamID)
	}
	if stream.StreamTitle != "TestStream" {
		t.Errorf("expected streamTitle TestStream, got %s", stream.StreamTitle)
	}
	if !stream.IsLive {
		t.Error("expected stream to be live")
	}
	if stream.MediaType != "video" {
		t.Errorf("expected mediaType video, got %s", stream.MediaType)
	}
	// Verify transcripts are still there
	transcripts, err = app.Store.GetTranscript(ctx, key, "stream1")
	if err != nil {
		t.Fatalf("failed to get transcripts: %v", err)
	}
	if len(transcripts) != 3 {
		t.Errorf("expected 3 transcripts, got %d", len(transcripts))
	}

	// Test Deactivate
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/deactivate?id=stream1", key), nil)
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v", rr.Code)
	}
	stream, err = app.Store.GetRecentStream(ctx, key)
	if err != nil {
		t.Fatalf("failed to get stream: %v", err)
	}
	if stream.IsLive {
		t.Error("expected stream to not be live")
	}
	// Verify transcripts are still there
	transcripts, err = app.Store.GetTranscript(ctx, key, "stream1")
	if err != nil {
		t.Fatalf("failed to get transcripts: %v", err)
	}
	if len(transcripts) != 3 {
		t.Errorf("expected 3 transcripts, got %d", len(transcripts))
	}

	// Test Deactivate again
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/deactivate?id=stream1", key), nil)
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusAlreadyReported {
		t.Errorf("expected status 208, got %v", rr.Code)
	}
	// Verify transcripts are still there
	transcripts, err = app.Store.GetTranscript(ctx, key, "stream1")
	if err != nil {
		t.Fatalf("failed to get transcripts: %v", err)
	}
	if len(transcripts) != 3 {
		t.Errorf("expected 3 transcripts, got %d", len(transcripts))
	}

	// Test Reactivate only isLive should change
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/activate?id=stream1&title=TestStream2&startTime=%d&mediaType=none", key, time.Now().Unix()), nil)
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v", rr.Code)
	}
	// Verify DB state
	stream, err = app.Store.GetRecentStream(ctx, key)
	if err != nil {
		t.Fatalf("failed to get stream: %v", err)
	}
	if stream == nil {
		t.Fatal("stream not found in db")
	}
	if stream.StreamID != "stream1" {
		t.Errorf("expected streamID stream1, got %s", stream.StreamID)
	}
	if stream.StreamTitle != "TestStream" {
		t.Errorf("expected streamTitle TestStream, got %s", stream.StreamTitle)
	}
	if !stream.IsLive {
		t.Error("expected stream to be live")
	}
	if stream.MediaType != "video" {
		t.Errorf("expected mediaType video, got %s", stream.MediaType)
	}
	// Verify transcripts are still there
	transcripts, err = app.Store.GetTranscript(ctx, key, "stream1")
	if err != nil {
		t.Fatalf("failed to get transcripts: %v", err)
	}
	if len(transcripts) != 3 {
		t.Errorf("expected 3 transcripts, got %d", len(transcripts))
	}

	// Test deactivate with wrong ID
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/deactivate?id=stream2", key), nil)
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusAlreadyReported {
		t.Errorf("expected status 208, got %v", rr.Code)
	}
	stream, err = app.Store.GetRecentStream(ctx, key)
	if err != nil {
		t.Fatalf("failed to get stream: %v", err)
	}
	if !stream.IsLive {
		t.Error("expected stream to be live")
	}
	// Verify transcripts are still there
	transcripts, err = app.Store.GetTranscript(ctx, key, "stream1")
	if err != nil {
		t.Fatalf("failed to get transcripts: %v", err)
	}
	if len(transcripts) != 3 {
		t.Errorf("expected 3 transcripts, got %d", len(transcripts))
	}

	// Test activate with different ID should update all values in db and transcripts should be reset
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/activate?id=stream2&title=TestStream2&startTime=%d&mediaType=none", key, time.Now().Unix()), nil)
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v", rr.Code)
	}
	// Verify DB state
	stream, err = app.Store.GetRecentStream(ctx, key)
	if err != nil {
		t.Fatalf("failed to get stream: %v", err)
	}
	if stream == nil {
		t.Fatal("stream not found in db")
	}
	if stream.StreamID != "stream2" {
		t.Errorf("expected streamID stream2, got %s", stream.StreamID)
	}
	if stream.StreamTitle != "TestStream2" {
		t.Errorf("expected streamTitle TestStream2, got %s", stream.StreamTitle)
	}
	if !stream.IsLive {
		t.Error("expected stream to be live")
	}
	if stream.MediaType != "none" {
		t.Errorf("expected mediaType none, got %s", stream.MediaType)
	}
	// Verify transcripts are reset (because looking for stream2)
	transcripts, err = app.Store.GetTranscript(ctx, key, "stream2")
	if err != nil {
		t.Fatalf("failed to get transcripts: %v", err)
	}
	if len(transcripts) != 0 {
		t.Errorf("expected 0 transcripts, got %d", len(transcripts))
	}
}

func TestServer_LineUpdate(t *testing.T) {
	key := "test-channel-line"
	app, mux := setupTestApp(t, []string{key})
	apiKey := app.ApiKey

	// Activate first (helper to avoid boilerplate)
	// We need to access the channel state to call activateStream directly OR just hit the API.
	// Hitting API is safer for integration test style.
	reqActivate, _ := http.NewRequest("POST", fmt.Sprintf("/%s/activate?id=stream2&title=TestLine&startTime=%d", key, time.Now().Unix()), nil)
	reqActivate.Header.Set("X-API-Key", apiKey)
	mux.ServeHTTP(httptest.NewRecorder(), reqActivate)

	// Test Line 0
	line0 := model.Line{
		ID:        0,
		Timestamp: 100,
		Segments:  json.RawMessage(`[{"timestamp": 100, "text": "Hello"}]`),
	}
	body, _ := json.Marshal(line0)
	req, _ := http.NewRequest("POST", fmt.Sprintf("/%s/line/stream2", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr := httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v body: %s", rr.Code, rr.Body.String())
	}

	// Verify DB
	lines, err := app.Store.GetTranscript(context.TODO(), key, "stream2")
	if err != nil {
		t.Fatalf("failed to get transcript: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines))
	}
	if lines[0].ID != 0 {
		t.Errorf("expected line ID 0, got %d", lines[0].ID)
	}

	// Test Invalid Line ID (Skip to 2)
	line2 := model.Line{
		ID:        2, // Should be 1
		Timestamp: 200,
		Segments:  json.RawMessage(`[{"timestamp": 200, "text": "World"}]`),
	}
	body, _ = json.Marshal(line2)
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/line/stream2", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Errorf("expected status Conflict (409), got %v", rr.Code)
	}
}

func TestServer_MediaUpload(t *testing.T) {
	key := "test-channel-media"
	app, mux := setupTestApp(t, []string{key})
	apiKey := app.ApiKey
	ctx := context.Background()

	// Insert Stream to satisfy mediaHandler check
	stream := &model.Stream{ChannelID: key, StreamID: "stream_media", StreamTitle: "Test Stream", StartTime: "12345", IsLive: true, MediaType: "audio"}
	if err := app.Store.UpsertStream(ctx, stream); err != nil {
		t.Fatalf("failed to insert stream: %v", err)
	}

	// Create a dummy multipart body
	body := new(bytes.Buffer)
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "test.raw")
	if err != nil {
		t.Fatal(err)
	}
	part.Write([]byte("dummy audio data"))
	writer.Close()

	// Inject a fake media processor instead of shelling out to ffmpeg.
	app.Media = fakeProcessor{}

	// Check if file exists using FileID from DB
	transcript, err := app.Store.GetTranscript(ctx, key, "stream_media")
	if err != nil {
		t.Fatalf("failed to get transcript: %v", err)
	}
	if len(transcript) != 0 {
		t.Fatal("transcript is not empty")
	}

	// Let's modify test flow: Insert Line -> Upload Media -> Check.
	app.Store.InsertNextLine(ctx, key, "stream_media", model.Line{ID: 0, Timestamp: 100})

	req, _ := http.NewRequest("POST", fmt.Sprintf("/%s/media/stream_media/0", key), body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-API-Key", apiKey)
	rr := httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v body: %s", rr.Code, rr.Body.String())
	}

	// Verify MediaAvailable
	lines, err := app.Store.GetTranscript(ctx, key, "stream_media")
	if err != nil {
		t.Fatalf("failed to get transcript: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines))
	}
	if !lines[0].MediaAvailable {
		t.Error("expected media available")
	}
	if lines[0].FileID == "" {
		t.Error("expected fileID to be set")
	}

	// Check file existence
	fileID := lines[0].FileID
	rawPath := filepath.Join(app.Channels[key].BaseMediaFolder, "stream_media", "raw", fileID+".raw")
	if _, err := os.Stat(rawPath); os.IsNotExist(err) {
		t.Errorf("expected raw file to exist at %s", rawPath)
	}
}

func TestServer_Sync(t *testing.T) {
	key := "test-channel-sync"
	app, mux := setupTestApp(t, []string{key})
	apiKey := app.ApiKey

	// Simulate existing data via DB direct insert to simulate state
	app.Store.UpsertStream(context.TODO(), &model.Stream{ChannelID: key, StreamID: "stream3", StreamTitle: "Test Sync", StartTime: fmt.Sprintf("%d", time.Now().Unix()), IsLive: true, MediaType: "none"})
	app.Store.InsertNextLine(context.TODO(), key, "stream3", model.Line{ID: 0, Timestamp: 100})

	// Sync Data
	syncData := ws.EventSyncData{
		StreamID:    "stream3",
		StreamTitle: "Test Sync Updated",
		StartTime:   fmt.Sprintf("%d", time.Now().Unix()),
		IsLive:      true,
		MediaType:   "none",
		Transcript: []model.Line{
			{ID: 0, Timestamp: 100, Segments: json.RawMessage(`[{"timestamp": 100, "text": "Resynced 1"}]`)},
			{ID: 1, Timestamp: 200, Segments: json.RawMessage(`[{"timestamp": 200, "text": "Resynced 2"}]`)},
		},
	}
	body, _ := json.Marshal(syncData)
	req, _ := http.NewRequest("POST", fmt.Sprintf("/%s/sync", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr := httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v", rr.Code)
	}

	// Verify DB state
	stream, err := app.Store.GetRecentStream(context.TODO(), key)
	if err != nil {
		t.Fatalf("failed to get stream: %v", err)
	}
	if stream.StreamTitle != "Test Sync Updated" {
		t.Errorf("expected title updated, got %s", stream.StreamTitle)
	}

	lines, err := app.Store.GetTranscript(context.TODO(), key, "stream3")
	if err != nil {
		t.Fatalf("failed to get transcript: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}
	var segments []segment
	json.Unmarshal(lines[1].Segments, &segments)
	if segments[0].Text != "Resynced 2" {
		t.Errorf("expected segment text 'Resynced 2', got %s", segments[0].Text)
	}

	// Verify Media Resync
	// 1. Create a dummy media file for line 1 (ID 1)
	// We are in "stream3" (activeID from UpsertStream above)
	// So path should be Base/stream3/1.m4a
	mediaPath := filepath.Join(app.Channels[key].BaseMediaFolder, "stream3", "1.m4a")
	// Ensure directory exists
	os.MkdirAll(filepath.Dir(mediaPath), 0755)
	if err := os.WriteFile(mediaPath, []byte("dummy"), 0644); err != nil {
		t.Fatalf("failed to create dummy media file: %v", err)
	}
	// Simulate DB state for media (server now checks DB, not disk)
	if err := app.Store.SetMediaAvailable(context.TODO(), key, "stream3", 1, "1", true); err != nil {
		t.Fatalf("failed to set media available: %v", err)
	}

	// 2. Sync again with MediaAvailable set to false for line 1
	syncData2 := ws.EventSyncData{
		StreamID:    "stream3",
		StreamTitle: "Test Sync Media",
		StartTime:   fmt.Sprintf("%d", time.Now().Unix()),
		IsLive:      true,
		MediaType:   "none",
		Transcript: []model.Line{
			{ID: 1, Timestamp: 200, Segments: json.RawMessage(`[{"timestamp": 200, "text": "Resynced 2 Media Check"}]`), MediaAvailable: false},
		},
	}
	body, _ = json.Marshal(syncData2)
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/sync", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v", rr.Code)
	}

	// 3. Verify that MediaAvailable is true in DB
	lines, err = app.Store.GetTranscript(context.TODO(), key, "stream3")
	if err != nil {
		t.Fatalf("failed to get transcript: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines))
	}
	if !lines[0].MediaAvailable {
		t.Errorf("expected MediaAvailable to be true for line 1 (m4a), got false")
	}

	// 4. Verify Raw File Resync
	// Create a dummy raw file for line 2 (ID 2)
	rawPath := filepath.Join(app.Channels[key].BaseMediaFolder, "stream3", "2.raw")
	if err := os.WriteFile(rawPath, []byte("dummy raw"), 0644); err != nil {
		t.Fatalf("failed to create dummy raw file: %v", err)
	}
	// Simulate DB state for media (server now checks DB, not disk)
	// Must insert line first so we can update it
	if err := app.Store.InsertNextLine(context.TODO(), key, "stream3", model.Line{ID: 2, Timestamp: 300}); err != nil {
		t.Fatalf("failed to insert line 2: %v", err)
	}
	if err := app.Store.SetMediaAvailable(context.TODO(), key, "stream3", 2, "2", true); err != nil {
		t.Fatalf("failed to set media available: %v", err)
	}

	// Sync with line 2 having MediaAvailable false
	syncData3 := ws.EventSyncData{
		StreamID:    "stream3",
		StreamTitle: "Test Sync Media Raw",
		StartTime:   fmt.Sprintf("%d", time.Now().Unix()),
		IsLive:      true,
		MediaType:   "none",
		Transcript: []model.Line{
			{ID: 2, Timestamp: 300, Segments: json.RawMessage(`[{"timestamp": 300, "text": "Resynced 2 Raw Check"}]`), MediaAvailable: false},
		},
	}
	body, _ = json.Marshal(syncData3)
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/sync", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK, got %v", rr.Code)
	}

	// Verify that MediaAvailable is true for line 2
	lines, err = app.Store.GetTranscript(context.TODO(), key, "stream3")
	if err != nil {
		t.Fatalf("failed to get transcript: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines))
	}
	if lines[0].ID != 2 {
		t.Errorf("expected line ID 2, got %d", lines[0].ID)
	}
	if !lines[0].MediaAvailable {
		t.Errorf("expected MediaAvailable to be true for line 2 (raw), got false")
	}
}

func TestServer_Persistence(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "persist.db")
	st, err := store.Open(dbPath, config.DatabaseConfig{SkipWarmup: true})
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}

	key := "persist-channel"
	apiKey := "key"
	// Use manual setup to mimic restart behavior easily (just accessing DB)

	testConfig := config.Config{
		Credentials: config.Credentials{ApiKey: apiKey},
		Channels:    []config.ChannelConfig{{Name: key, NumPastStreams: 1}},
		Storage:     config.StorageConfig{Type: "local"},
	}
	app, err := NewApp(testConfig, st, dir, "test-version", "test-build-time")
	if err != nil {
		t.Fatalf("failed to construct app: %v", err)
	}
	t.Cleanup(func() {
		app.Close()
	})

	mux := http.NewServeMux()
	app.RegisterRoutes(mux)

	req, _ := http.NewRequest("POST", fmt.Sprintf("/%s/activate?id=persist&title=Persist&startTime=12345&mediaType=video", key), nil)
	req.Header.Set("X-API-Key", apiKey)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status OK, got %v: %s", rr.Code, rr.Body.String())
	}

	// We close the app which will close the first DB.
	// But app.Close() is in Cleanup. We want to close it NOW to simulate restart.
	app.Close()

	// Re-open DB
	st2, err := store.Open(dbPath, config.DatabaseConfig{SkipWarmup: true})
	if err != nil {
		t.Fatalf("failed to re-open db: %v", err)
	}
	t.Cleanup(func() {
		st2.Close()
	})

	stream, err := st2.GetRecentStream(context.TODO(), key)
	if err != nil {
		t.Fatalf("failed to get stream: %v", err)
	}
	if stream == nil {
		t.Fatal("stream not found after restart")
	}
	if stream.StreamID != "persist" {
		t.Errorf("expected persist, got %s", stream.StreamID)
	}
}

func TestServer_GetTranscriptEndpoint(t *testing.T) {
	key := "test-transcript-endpoint"
	app, mux := setupTestApp(t, []string{key})
	ctx := context.Background()

	// Seed data
	stream1ID := "stream1"
	app.Store.UpsertStream(ctx, &model.Stream{ChannelID: key, StreamID: stream1ID, IsLive: false})
	app.Store.ReplaceTranscript(ctx, key, stream1ID, []model.Line{
		{ID: 0, Segments: json.RawMessage(`[{"text": "Stream 1 Line 0"}]`)},
	})

	stream2ID := "stream2"
	app.Store.UpsertStream(ctx, &model.Stream{ChannelID: key, StreamID: stream2ID, IsLive: true})
	app.Store.ReplaceTranscript(ctx, key, stream2ID, []model.Line{
		{ID: 0, Segments: json.RawMessage(`[{"text": "Stream 2 Line 0"}]`)},
	})

	// Test Get Stream 1
	req, _ := http.NewRequest("GET", fmt.Sprintf("/%s/transcript/%s", key, stream1ID), nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK for stream1, got %v", rr.Code)
	}
	var lines []model.Line
	json.Unmarshal(rr.Body.Bytes(), &lines)
	if len(lines) != 1 {
		t.Fatalf("unexpected content for stream1: %v", lines)
	}
	var segments []segment
	json.Unmarshal(lines[0].Segments, &segments)
	if segments[0].Text != "Stream 1 Line 0" {
		t.Errorf("unexpected content for stream1: %v", lines)
	}

	// Test Get Stream 2
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/transcript/%s", key, stream2ID), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK for stream2, got %v", rr.Code)
	}
	json.Unmarshal(rr.Body.Bytes(), &lines)
	if len(lines) != 1 {
		t.Fatalf("unexpected content for stream2: %v", lines)
	}
	json.Unmarshal(lines[0].Segments, &segments)
	if segments[0].Text != "Stream 2 Line 0" {
		t.Errorf("unexpected content for stream2: %v", lines)
	}

	// A stream that does not exist (a stale link to a stream retention has
	// removed) is a 404, not an empty transcript.
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/transcript/invalid", key), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Errorf("expected status 404 for an unknown stream, got %v body %q", rr.Code, rr.Body.String())
	}

	// A stream with no lines yet is an empty JSON array. The raw body is
	// checked on purpose: unmarshalling "null" into a slice also gives a
	// zero-length slice, but the client reads .length on whatever it gets.
	app.Store.UpsertStream(ctx, &model.Stream{ChannelID: key, StreamID: "empty", IsLive: false})
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/transcript/empty", key), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("expected status OK for a stream with no lines, got %v", rr.Code)
	}
	if body := strings.TrimSpace(rr.Body.String()); body != "[]" {
		t.Errorf("expected body [] for a stream with no lines, got %q", body)
	}
}

func TestServer_GetTranscriptEndpointMetrics(t *testing.T) {
	// The key is unique to this test so the per-key metrics are not shared
	// with any other test in the package.
	key := "test-transcript-metrics"
	app, mux := setupTestApp(t, []string{key})
	ctx := context.Background()

	streamID := "stream1"
	app.Store.UpsertStream(ctx, &model.Stream{ChannelID: key, StreamID: streamID, IsLive: false})
	app.Store.ReplaceTranscript(ctx, key, streamID, []model.Line{
		{ID: 0, Segments: json.RawMessage(`[{"text": "Line 0"}]`)},
		{ID: 1, Segments: json.RawMessage(`[{"text": "Line 1"}]`)},
	})

	get := func(path string) int {
		req, _ := http.NewRequest("GET", path, nil)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr.Code
	}

	// A rejected stream ID must not count as a fetch, and neither must a
	// stream that does not exist.
	if code := get(fmt.Sprintf("/%s/transcript/../etc", key)); code == http.StatusOK {
		t.Fatalf("expected invalid stream ID to be rejected, got %v", code)
	}
	if code := get(fmt.Sprintf("/%s/transcript/no-such-stream", key)); code != http.StatusNotFound {
		t.Fatalf("expected an unknown stream to be a 404, got %v", code)
	}
	if got := testutil.ToFloat64(metrics.TotalTranscriptFetches.WithLabelValues(key)); got != 0 {
		t.Errorf("expected 0 total fetches after rejected requests, got %v", got)
	}

	if code := get(fmt.Sprintf("/%s/transcript/%s", key, streamID)); code != http.StatusOK {
		t.Fatalf("expected status OK, got %v", code)
	}
	if got := testutil.ToFloat64(metrics.TotalTranscriptFetches.WithLabelValues(key)); got != 1 {
		t.Errorf("expected 1 total fetch, got %v", got)
	}
	if got := testutil.ToFloat64(metrics.StreamTranscriptFetches.WithLabelValues(key)); got != 1 {
		t.Errorf("expected 1 stream fetch, got %v", got)
	}
	// The series exists from startup (metrics.InitKey), so look at what it
	// holds rather than whether it is there.
	if count, sum := histogramCountAndSum(t, metrics.TranscriptFetchLines.WithLabelValues(key)); count != 1 || sum != 2 {
		t.Errorf("expected one lt_transcript_fetch_lines observation of 2 lines, got count=%v sum=%v", count, sum)
	}

	// A new stream resets the per-stream gauge but not the total counter.
	app.activateStream(ctx, app.Channels[key], "stream2", "title", "0", "audio")
	if got := testutil.ToFloat64(metrics.StreamTranscriptFetches.WithLabelValues(key)); got != 0 {
		t.Errorf("expected stream fetches to reset on a new stream, got %v", got)
	}
	if got := testutil.ToFloat64(metrics.TotalTranscriptFetches.WithLabelValues(key)); got != 1 {
		t.Errorf("expected total fetches to survive a new stream, got %v", got)
	}
}

func TestServer_PastStreamFetchAgeMetric(t *testing.T) {
	key := "test-past-stream-age"
	app, mux := setupTestApp(t, []string{key})
	ctx := context.Background()

	// 47h, clear of the 2-day bucket boundary however long the test takes.
	activated := time.Now().Add(-47 * time.Hour).UnixMicro()
	app.Store.UpsertStream(ctx, &model.Stream{ChannelID: key, StreamID: "past", IsLive: false, ActivatedTime: activated})
	app.Store.UpsertStream(ctx, &model.Stream{ChannelID: key, StreamID: "live", IsLive: true, ActivatedTime: time.Now().UnixMicro()})
	// A row written before activated_time existed defaults to 0; an age
	// measured from the epoch would be meaningless.
	app.Store.UpsertStream(ctx, &model.Stream{ChannelID: key, StreamID: "legacy", IsLive: false, ActivatedTime: 0})

	get := func(streamID string, want int) {
		t.Helper()
		req, _ := http.NewRequest("GET", fmt.Sprintf("/%s/transcript/%s", key, streamID), nil)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Fatalf("expected status %v for %s, got %v", want, streamID, rr.Code)
		}
	}

	// Only the past stream is a meaningful observation; the live stream, the
	// legacy row, and a stream that does not exist are all skipped.
	get("live", http.StatusOK)
	get("legacy", http.StatusOK)
	get("missing", http.StatusNotFound)
	// The series is created at startup (metrics.InitKey), so it is there,
	// empty, before any fetch: what matters is that nothing was observed.
	if count, _ := histogramCountAndSum(t, metrics.PastStreamFetchAge.WithLabelValues(key)); count != 0 {
		t.Fatalf("expected no age observations for live/legacy/missing streams, got %v", count)
	}

	get("past", http.StatusOK)
	count, sum := histogramCountAndSum(t, metrics.PastStreamFetchAge.WithLabelValues(key))
	if count != 1 {
		t.Fatalf("expected 1 age observation, got %v", count)
	}
	// 47h, with enough slack to cover the test's own runtime.
	if sum < 46*3600 || sum > 48*3600 {
		t.Errorf("expected an age near 47h, got %v seconds", sum)
	}
	// The buckets resolve the retention window to a day or better: 47h
	// lands in (1.5d, 2d], and there are daily buckets on to 7 days, where
	// the old ones jumped straight from 2 days to 7.
	buckets := histogramBuckets(t, metrics.PastStreamFetchAge.WithLabelValues(key))
	if got := buckets[1.5*86400]; got != 0 {
		t.Errorf("expected nothing at or under 1.5 days, got %v", got)
	}
	if got := buckets[2*86400]; got != 1 {
		t.Errorf("expected the fetch in the 2-day bucket, got %v", got)
	}
	if _, ok := buckets[3*86400]; !ok {
		t.Error("expected a 3-day bucket inside the 7-day retention window")
	}
}

// histogramBuckets reads a histogram series' cumulative bucket counts, keyed
// by upper bound.
func histogramBuckets(t *testing.T, o prometheus.Observer) map[float64]uint64 {
	t.Helper()
	m, ok := o.(prometheus.Metric)
	if !ok {
		t.Fatalf("observer %T is not a prometheus.Metric", o)
	}
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatalf("failed to read histogram: %v", err)
	}
	out := make(map[float64]uint64)
	for _, b := range pb.GetHistogram().GetBucket() {
		out[b.GetUpperBound()] = b.GetCumulativeCount()
	}
	return out
}

// histogramCountAndSum reads the observation count and total from a single
// histogram series.
func histogramCountAndSum(t *testing.T, o prometheus.Observer) (uint64, float64) {
	t.Helper()
	m, ok := o.(prometheus.Metric)
	if !ok {
		t.Fatalf("observer %T is not a prometheus.Metric", o)
	}
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatalf("failed to read histogram: %v", err)
	}
	return pb.GetHistogram().GetSampleCount(), pb.GetHistogram().GetSampleSum()
}

// TestServer_StreamMetricsResetOnNewStream guards the whole per-stream gauge
// reset block in activateStream: every lt_stream_*_per_key gauge must go back
// to 0 when a new stream starts, or it silently accumulates across streams.
func TestServer_StreamMetricsResetOnNewStream(t *testing.T) {
	key := "test-stream-metric-reset"
	app, _ := setupTestApp(t, []string{key})
	ctx := context.Background()

	gauges := map[string]*prometheus.GaugeVec{
		"audio_played":     metrics.StreamAudioPlayed,
		"video_played":     metrics.StreamVideoPlayed,
		"frame_downloads":  metrics.StreamFramesDownloads,
		"audio_clipped":    metrics.StreamAudioClipped,
		"video_clipped":    metrics.StreamVideoClipped,
		"audio_trimmed":    metrics.StreamAudioTrimmed,
		"video_trimmed":    metrics.StreamVideoTrimmed,
		"transcript_fetch": metrics.StreamTranscriptFetches,
	}
	for _, g := range gauges {
		g.WithLabelValues(key).Set(7)
	}

	app.activateStream(ctx, app.Channels[key], "stream1", "title", "0", "audio")

	for name, g := range gauges {
		if got := testutil.ToFloat64(g.WithLabelValues(key)); got != 0 {
			t.Errorf("expected %s to reset to 0 on a new stream, got %v", name, got)
		}
	}
}

func TestServer_MediaEndpoints(t *testing.T) {
	key := "test-media-endpoints"
	app, mux := setupTestApp(t, []string{key})
	apiKey := app.ApiKey
	ctx := context.Background()

	// 1. Setup Data
	// Activate stream
	app.Store.UpsertStream(ctx, &model.Stream{ChannelID: key, StreamID: "s1", StreamTitle: "Stream 1", StartTime: "12345", IsLive: true, MediaType: "video"})

	// Prepare pointers
	// app.Storage is LocalStorage rooted at app.TempDir.
	// Keys are relative to app.TempDir.
	// Structure: channel/s1/raw/fileID.raw
	// Ensure folders exist via storage save or manual mkdir?
	// Manual mkdir is easier for test.
	rawFolder := filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "raw")
	os.MkdirAll(rawFolder, 0755)
	audioFolder := filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "audio")
	os.MkdirAll(audioFolder, 0755)

	// Create dummy media files
	// s1 folder logic expects subfolders now (audio, frame)
	// Write dummy audio file
	os.WriteFile(filepath.Join(audioFolder, "1.m4a"), []byte("audio"), 0644)

	// Create frame folder and write dummy frame
	frameFolder := filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "frame")
	os.MkdirAll(frameFolder, 0755)
	for _, name := range []string{"1.webp", "1_m.webp", "1_t.webp", "old.jpg"} {
		os.WriteFile(filepath.Join(frameFolder, name), []byte("image"), 0644)
	}

	// Create dummy raw files for clip testing (ids 0-10)
	// And insert Lines into DB with FileID
	for i := 0; i <= 10; i++ {
		fileID := fmt.Sprintf("file_%d", i)
		line := model.Line{
			ID:             i,
			Timestamp:      i * 1000,
			MediaAvailable: true,
			FileID:         fileID,
			Segments:       json.RawMessage(`[{"text": "test"}]`),
		}
		app.Store.InsertNextLine(ctx, key, "s1", line)

		// Write raw file to storage (raw folder)
		os.WriteFile(filepath.Join(rawFolder, fileID+".raw"), []byte("raw_audio"), 0644)

		// Also ensure file for Trim test (Line 1) exists in clips
		if i == 1 {
			// Trim source for file ID 1 (must be in clips folder)
			clipsFolder := filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "clips")
			os.MkdirAll(clipsFolder, 0755)
			os.WriteFile(filepath.Join(clipsFolder, fileID+".m4a"), []byte("audio_source"), 0644)
		}
	}

	// Fake media processor for clip/trim (no real ffmpeg).
	app.Media = fakeProcessor{
		convert: func(in, out string) error { return os.WriteFile(out, []byte("converted"), 0644) },
		trim:    func(in, out string, start, end float64) error { return os.WriteFile(out, []byte("trimmed"), 0644) },
		remux:   func(in, out string) error { return os.WriteFile(out, []byte("remuxed"), 0644) },
	}

	// 2. Test streamHandler
	// Valid request
	req, _ := http.NewRequest("GET", fmt.Sprintf("/%s/stream/s1/audio/1.m4a", key), nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("streamHandler: expected OK, got %v", rr.Code)
	}
	if rr.Header().Get("Content-Type") != "audio/mp4" {
		t.Errorf("streamHandler: expected audio/mp4, got %s", rr.Header().Get("Content-Type"))
	}
	if rr.Header().Get("Content-Disposition") != "" {
		t.Errorf("streamHandler: expected no content-disposition, got %s", rr.Header().Get("Content-Disposition"))
	}

	// Invalid Stream ID
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/stream/s2/audio/1.m4a", key), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Errorf("streamHandler: expected NotFound for wrong streamID, got %v", rr.Code)
	}

	// 3. Test downloadHandler
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/download/s1/audio/1.m4a", key), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("downloadHandler: expected OK, got %v", rr.Code)
	}
	if rr.Header().Get("Content-Disposition") != "attachment; filename=\"s1_1.m4a\"" {
		t.Errorf("downloadHandler: expected attachment; filename=\"s1_1.m4a\", got %s", rr.Header().Get("Content-Disposition"))
	}

	// 3b. Test downloadHandler with custom name
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/download/s1/audio/1.m4a?name=MyCustomFile", key), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("downloadHandler with name: expected OK, got %v", rr.Code)
	}
	if rr.Header().Get("Content-Disposition") != "attachment; filename=\"MyCustomFile.m4a\"" {
		t.Errorf("downloadHandler with name: expected attachment; filename=\"MyCustomFile.m4a\", got %s", rr.Header().Get("Content-Disposition"))
	}

	// 4. Test getFrameHandler: every size, plus the .jpg of an older stream
	for _, frame := range []struct {
		name        string
		code        int
		contentType string
	}{
		{"1.webp", http.StatusOK, "image/webp"},
		{"1_m.webp", http.StatusOK, "image/webp"},
		{"1_t.webp", http.StatusOK, "image/webp"},
		{"old.jpg", http.StatusOK, "image/jpeg"},
		{"old_t.webp", http.StatusNotFound, ""},
		{"1.png", http.StatusBadRequest, ""},
	} {
		req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/frame/s1/%s", key, frame.name), nil)
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != frame.code {
			t.Errorf("getFrameHandler %s: expected %v, got %v", frame.name, frame.code, rr.Code)
		}
		if got := rr.Header().Get("Content-Type"); frame.contentType != "" && got != frame.contentType {
			t.Errorf("getFrameHandler %s: expected %s, got %s", frame.name, frame.contentType, got)
		}
	}

	// Frames are not served as streams.
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/stream/s1/audio/1.webp", key), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("streamHandler: expected BadRequest for a frame, got %v", rr.Code)
	}

	// 5. Test clipHandler (POST)
	clipReq := map[string]any{
		"stream_id": "s1",
		"start":     0,
		"end":       10,
		"type":      "m4a",
	}
	body, _ := json.Marshal(clipReq)
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/clip", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("clipHandler: expected OK, got %v body: %s", rr.Code, rr.Body.String())
	}
	var clipResp map[string]string
	json.NewDecoder(rr.Body).Decode(&clipResp)
	if clipResp["clip_id"] == "" {
		t.Error("clipHandler: expected clip_id in response")
	}

	// 6. Test trimHandler (POST)
	trimReq := map[string]any{
		"stream_id":   "s1",
		"clip_id":     "file_1", // Trimming file ID file_1
		"file_format": "m4a",
		"start":       0.0,
		"end":         5.0,
		"filename":    "trimmed_output",
	}
	body, _ = json.Marshal(trimReq)
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/trim", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("trimHandler: expected OK, got %v body: %s", rr.Code, rr.Body.String())
	}
	var trimResp map[string]string
	json.NewDecoder(rr.Body).Decode(&trimResp)
	if trimResp["status"] != "success" {
		t.Errorf("trimHandler: expected success, got %s", trimResp["status"])
	}
	if trimResp["clip_id"] == "" {
		t.Errorf("trimHandler: expected valid clip_id, got empty")
	}
	if trimResp["clip_id"] == "1" {
		t.Errorf("trimHandler: expected new clip_id, got same as input '1'")
	}

	// 7. Test clipHandler Missing Media: the caller asked for lines that
	// have none, which is theirs to fix, not a server fault.
	clipReqMissing := map[string]any{
		"stream_id": "s1",
		"start":     0,
		"end":       20, // Range 0-20, but we only have 0-10
		"type":      "m4a",
	}
	body, _ = json.Marshal(clipReqMissing)
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/clip", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Errorf("clipHandler missing media: expected 404, got %v body: %s", rr.Code, rr.Body.String())
	}

	// 8. Test clipHandler MP4 Sidecar
	// Ensure we have media for range 0-10
	clipReqMp4 := map[string]any{
		"stream_id": "s1",
		"start":     0,
		"end":       10,
		"type":      "mp4",
	}
	body, _ = json.Marshal(clipReqMp4)
	req, _ = http.NewRequest("POST", fmt.Sprintf("/%s/clip", key), bytes.NewBuffer(body))
	req.Header.Set("X-API-Key", apiKey)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("clipHandler mp4: expected OK, got %v body: %s", rr.Code, rr.Body.String())
	}
	var mp4Resp map[string]string
	json.NewDecoder(rr.Body).Decode(&mp4Resp)
	clipID := mp4Resp["clip_id"]
	if clipID == "" {
		t.Fatal("clipHandler mp4: expected clip_id")
	}

	// Check Sidecar existence
	// Storage is local, check standard path clips/id.m4a
	clipsFolder := filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "clips")
	sidecarPath := filepath.Join(clipsFolder, clipID+".m4a")
	if _, err := os.Stat(sidecarPath); os.IsNotExist(err) {
		t.Errorf("expected sidecar m4a to exist at %s", sidecarPath)
	}
	// Check Main MP4
	mainPath := filepath.Join(clipsFolder, clipID+".mp4")
	if _, err := os.Stat(mainPath); os.IsNotExist(err) {
		t.Errorf("expected main mp4 to exist at %s", mainPath)
	}
}

func TestServer_ActivateStream_Retention_UnderThreshold(t *testing.T) {
	key := "test-retention-under"
	app, _ := setupTestApp(t, []string{key})
	ctx := context.Background()

	// Update NumPastStreams to 2
	cs := app.Channels[key]
	cs.NumPastStreams = 2

	// Initialize with 1 Past Stream (p1)
	p1 := &model.Stream{ChannelID: key, StreamID: "p1", StartTime: "2000", IsLive: false}
	app.Store.UpsertStream(ctx, p1)
	app.Store.InsertNextLine(ctx, key, "p1", model.Line{ID: 0, Segments: json.RawMessage(`[{"text": "P1 Content"}]`)})
	folder := filepath.Join(cs.BaseMediaFolder, "p1")
	os.MkdirAll(folder, 0755)

	// Activate S1 (New Active)
	app.activateStream(ctx, cs, "s1", "Stream 1", "3000", "audio")

	// Verify S1 is active
	s, err := app.Store.GetRecentStream(ctx, key)
	if err != nil {
		t.Fatalf("GetStream failed: %v", err)
	}
	if s.StreamID != "s1" {
		t.Errorf("expected active stream s1, got %s", s.StreamID)
	}

	// Verify P1 still exists (1 past stream <= 2)
	past, err := app.Store.GetPastStreams(ctx, key, "s1")
	if err != nil {
		t.Fatalf("GetPastStreams failed: %v", err)
	}
	if len(past) != 1 || past[0].StreamID != "p1" {
		t.Errorf("expected 1 past stream (p1), got %v", past)
	}
	// Verify transcript for P1 exists
	lines, _ := app.Store.GetTranscript(ctx, key, "p1")
	if len(lines) == 0 {
		t.Error("expected p1 transcript to exist")
	}
}

func TestServer_ActivateStream_Retention_EqualThreshold(t *testing.T) {
	key := "test-retention-equal"
	app, _ := setupTestApp(t, []string{key})
	ctx := context.Background()

	// Update NumPastStreams to 2
	cs := app.Channels[key]
	cs.NumPastStreams = 2

	// Initialize S1 (Live) and P1 (Past)
	// Initialize S1 (Live) and P1 (Past)
	p1 := &model.Stream{ChannelID: key, StreamID: "p1", StartTime: "2000", IsLive: false, ActivatedTime: 2000}
	s1 := &model.Stream{ChannelID: key, StreamID: "s1", StartTime: "3000", IsLive: true, ActivatedTime: 3000}
	app.Store.UpsertStream(ctx, p1)
	app.Store.UpsertStream(ctx, s1)
	app.Store.InsertNextLine(ctx, key, "p1", model.Line{ID: 0, Segments: json.RawMessage(`[{"text": "P1 Content"}]`)})

	// Create folders
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "p1"), 0755)
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "s1"), 0755)

	// We have S1 (Active), P1 (Past). Total 2.
	// Activate S2. S1 becomes Past. P1 remains.
	// New State: S2 (Active), S1 (Past), P1 (Past).
	// Total Past = 2. Equal to NumPastStreams (2).
	// Expect all to be kept.
	app.activateStream(ctx, cs, "s2", "Stream 2", "4000", "audio")

	past, err := app.Store.GetPastStreams(ctx, key, "s2")
	if err != nil {
		t.Fatalf("GetPastStreams failed: %v", err)
	}
	if len(past) != 2 {
		t.Errorf("expected 2 past streams, got %d", len(past))
	}
	// Verify order (newest first): S1, P1
	if len(past) == 2 {
		if past[0].StreamID != "s1" {
			t.Errorf("expected past[0] to be s1, got %s", past[0].StreamID)
		}
		if past[1].StreamID != "p1" {
			t.Errorf("expected past[1] to be p1, got %s", past[1].StreamID)
		}
	}
	// Verify transcripts
	lines, _ := app.Store.GetTranscript(ctx, key, "p1")
	if len(lines) == 0 {
		t.Error("expected p1 transcript to exist")
	}
}

func TestServer_ActivateStream_Retention_OverThreshold(t *testing.T) {
	key := "test-retention-over"
	app, _ := setupTestApp(t, []string{key})
	ctx := context.Background()

	// Update NumPastStreams to 2
	cs := app.Channels[key]
	cs.NumPastStreams = 2

	// Setup: S2 (Active), S1, P1
	// Setup: S2 (Active), S1, P1
	p1 := &model.Stream{ChannelID: key, StreamID: "p1", StartTime: "2000", IsLive: false, ActivatedTime: 2000}
	s1 := &model.Stream{ChannelID: key, StreamID: "s1", StartTime: "3000", IsLive: false, ActivatedTime: 3000}
	s2 := &model.Stream{ChannelID: key, StreamID: "s2", StartTime: "4000", IsLive: true, ActivatedTime: 4000}
	app.Store.UpsertStream(ctx, p1)
	app.Store.UpsertStream(ctx, s1)
	app.Store.UpsertStream(ctx, s2)

	app.Store.InsertNextLine(ctx, key, "p1", model.Line{ID: 0, Segments: json.RawMessage(`[{"text": "P1 Content"}]`)})

	// Create folders
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "p1"), 0755)
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "s1"), 0755)
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "s2"), 0755)

	// Activate S3. State becomes: S3 (Active). Past: S2, S1, P1.
	// 3 Past streams. Limit is 2.
	// Should delete P1. Keep S2, S1.
	app.activateStream(ctx, cs, "s3", "Stream 3", "5000", "audio")

	past, err := app.Store.GetPastStreams(ctx, key, "s3")
	if err != nil {
		t.Fatalf("GetPastStreams failed: %v", err)
	}
	if len(past) != 2 {
		t.Errorf("expected 2 past streams after pruning, got %d", len(past))
	}
	if len(past) == 2 {
		if past[0].StreamID != "s2" {
			t.Errorf("expected past[0] to be s2, got %s", past[0].StreamID)
		}
		if past[1].StreamID != "s1" {
			t.Errorf("expected past[1] to be s1, got %s", past[1].StreamID)
		}
	}

	// Verify P1 transcript deleted
	lines, _ := app.Store.GetTranscript(ctx, key, "p1")
	if len(lines) != 0 {
		t.Error("expected p1 transcript to be deleted")
	}

	// Verify P1 folder deleted from filesystem (async wait)
	p1Path := filepath.Join(cs.BaseMediaFolder, "p1")
	deleted := false
	for range 20 { // Wait up to 2 seconds (20 * 100ms)
		if _, err := os.Stat(p1Path); os.IsNotExist(err) {
			deleted = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if !deleted {
		t.Error("expected p1 folder to be deleted (timed out waiting)")
	}
}

func TestServer_ActivateStream_Retention_MassiveOverflow(t *testing.T) {
	key := "test-retention-overflow"
	app, _ := setupTestApp(t, []string{key})
	ctx := context.Background()

	// Update NumPastStreams to 2
	cs := app.Channels[key]
	cs.NumPastStreams = 2

	// Setup: S3 (Active), S2, S1, P4, P5
	// Setup: S3 (Active), S2, S1, P4, P5
	p5 := &model.Stream{ChannelID: key, StreamID: "p5", StartTime: "0100", IsLive: false, ActivatedTime: 100} // Very old
	p4 := &model.Stream{ChannelID: key, StreamID: "p4", StartTime: "0500", IsLive: false, ActivatedTime: 500} // Old
	s1 := &model.Stream{ChannelID: key, StreamID: "s1", StartTime: "3000", IsLive: false, ActivatedTime: 3000}
	s2 := &model.Stream{ChannelID: key, StreamID: "s2", StartTime: "4000", IsLive: false, ActivatedTime: 4000}
	s3 := &model.Stream{ChannelID: key, StreamID: "s3", StartTime: "5000", IsLive: true, ActivatedTime: 5000}

	app.Store.UpsertStream(ctx, p5)
	app.Store.UpsertStream(ctx, p4)
	app.Store.UpsertStream(ctx, s1)
	app.Store.UpsertStream(ctx, s2)
	app.Store.UpsertStream(ctx, s3)

	app.Store.InsertNextLine(ctx, key, "s1", model.Line{ID: 0, Segments: json.RawMessage(`[{"text": "S1 Content"}]`)})

	// Create folders
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "p5"), 0755)
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "p4"), 0755)
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "s1"), 0755)
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "s2"), 0755)
	os.MkdirAll(filepath.Join(cs.BaseMediaFolder, "s3"), 0755)

	// Calling activateStream for S4.
	// New State: S4 (Active). Past candidates: S3, S2, S1, P4, P5.
	// Ordered by time DESC: S3, S2, S1, P4, P5.
	// Keep 2 past: S3, S2.
	// Delete S1, P4, P5.
	app.activateStream(ctx, cs, "s4", "Stream 4", "6000", "audio")

	past, err := app.Store.GetPastStreams(ctx, key, "s4")
	if err != nil {
		t.Fatalf("GetPastStreams failed: %v", err)
	}
	if len(past) != 2 {
		t.Errorf("expected 2 past streams, got %d", len(past))
	}
	if len(past) == 2 {
		if past[0].StreamID != "s3" {
			t.Errorf("expected past[0] to be s3, got %s", past[0].StreamID)
		}
		if past[1].StreamID != "s2" {
			t.Errorf("expected past[1] to be s2, got %s", past[1].StreamID)
		}
	}
	// Verify S1 deleted
	lines, _ := app.Store.GetTranscript(ctx, key, "s1")
	if len(lines) != 0 {
		t.Error("expected s1 transcript to be deleted")
	}
}

func TestServer_MediaEndpoints_RemoteDisabled(t *testing.T) {
	key := "test-remote-disabled"
	app, mux := setupTestApp(t, []string{key})

	// Replace storage with a mock remote storage
	mockStore := &MockRemoteStorage{
		LocalStorage: app.Storage.(*storage.LocalStorage),
	}
	app.Storage = mockStore

	// 1. Test streamHandler Disabled
	req, _ := http.NewRequest("GET", fmt.Sprintf("/%s/stream/s1/audio/1.m4a", key), nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("streamHandler: expected BadRequest (400), got %v", rr.Code)
	}
	if rr.Body.String() != "Endpoint disabled for remote storage\n" {
		t.Errorf("unexpected body: %s", rr.Body.String())
	}

	// 2. Test downloadHandler Disabled
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/download/s1/audio/1.m4a", key), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("downloadHandler: expected BadRequest (400), got %v", rr.Code)
	}

	// 3. Test getFrameHandler Disabled
	req, _ = http.NewRequest("GET", fmt.Sprintf("/%s/frame/s1/1.webp", key), nil)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("getFrameHandler: expected BadRequest (400), got %v", rr.Code)
	}
}

type MockRemoteStorage struct {
	*storage.LocalStorage
}

func (m *MockRemoteStorage) IsLocal() bool {
	return false
}

func (m *MockRemoteStorage) GetURL(key string) string {
	return "https://r2.example.com/" + key
}

func TestNewApp_WorkerStatusInitialization(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "startup.db")
	st, err := store.Open(dbPath, config.DatabaseConfig{})
	if err != nil {
		t.Fatalf("Failed to init db: %v", err)
	}

	key := "test-startup-channel"
	buildTime := "2024-01-01T12:00:00Z"
	version := "1.0.0"
	ctx := context.Background()

	// Insert a stale record to verify Init resets the table
	staleKey := "stale-key"
	if err := st.UpsertWorkerStatus(ctx, staleKey, "old", "old", 0); err != nil {
		t.Fatalf("Failed to insert stale record: %v", err)
	}

	// Initialize App
	testConfig := config.Config{
		Credentials: config.Credentials{ApiKey: "test-api-key"},
		Channels:    []config.ChannelConfig{{Name: key, NumPastStreams: 1}},
		Storage:     config.StorageConfig{Type: "local"},
	}
	app, err := NewApp(testConfig, st, dir, version, buildTime)
	if err != nil {
		t.Fatalf("Failed to construct app: %v", err)
	}
	t.Cleanup(func() { app.Close() })
	if err := app.Init(ctx); err != nil {
		t.Fatalf("Failed to init app: %v", err)
	}

	// Check worker_status
	statuses, err := app.Store.GetAllWorkerStatus(ctx)
	if err != nil {
		t.Fatalf("Failed to get worker statuses: %v", err)
	}

	if len(statuses) != 1 {
		t.Errorf("Expected 1 worker status (stale removed), got %d", len(statuses))
		return
	}

	status := statuses[0]
	if status.ChannelKey != key {
		t.Errorf("Expected channel key %s, got %s", key, status.ChannelKey)
	}
	if status.ChannelKey == staleKey {
		t.Error("Stale key should have been removed")
	}

	if status.WorkerVersion != "N/A" {
		t.Errorf("Expected worker version 'N/A', got %s", status.WorkerVersion)
	}
	if status.WorkerBuildTime != buildTime {
		t.Errorf("Expected worker build time %s, got %s", buildTime, status.WorkerBuildTime)
	}

	// Check last seen is recent (within 5 seconds)
	now := time.Now().Unix()
	if now-status.LastSeen > 5 {
		t.Errorf("Expected last seen to be recent, got %d (now=%d)", status.LastSeen, now)
	}
}

func TestPostClipHandler_StreamID(t *testing.T) {
	key := "test-clip-handler"
	app, mux := setupTestApp(t, []string{key})
	ctx := context.Background()

	// 1. Insert Stream 1 (Video)
	stream1 := &model.Stream{
		ChannelID: key,
		StreamID:  "s1",
		IsLive:    false,
		MediaType: "video",
	}
	app.Store.UpsertStream(ctx, stream1)

	// 2. Insert Stream 2 (Audio) - make it recent
	stream2 := &model.Stream{
		ChannelID: key,
		StreamID:  "s2",
		IsLive:    true,
		MediaType: "audio",
	}
	app.Store.UpsertStream(ctx, stream2)

	// 3. Request for Clip on Stream 1 (Video)
	body := map[string]any{
		"stream_id": "s1",
		"start":     10,
		"end":       20,
		"type":      "mp4",
	}
	jsonBody, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "/"+key+"/clip", bytes.NewBuffer(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	if strings.Contains(rr.Body.String(), "Video clipping is disabled") {
		t.Errorf("Handler used wrong stream media type. Expected video (s1), got audio (s2 behavior).")
	}
}
