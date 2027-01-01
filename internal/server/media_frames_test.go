package server

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"live-transcript-server/internal/media"
	"live-transcript-server/internal/model"
)

// uploadFrameChunk posts a media chunk for line 0 of a new stream and returns
// that line's file id and the folder its frames would be in.
func uploadFrameChunk(t *testing.T, app *App, mux *http.ServeMux, key, mediaType string) (fileID, frameFolder string) {
	t.Helper()
	ctx := context.Background()
	stream := &model.Stream{ChannelID: key, StreamID: "s1", StreamTitle: "Test", StartTime: "12345", IsLive: true, MediaType: mediaType}
	if err := app.Store.UpsertStream(ctx, stream); err != nil {
		t.Fatalf("insert stream: %v", err)
	}
	if err := app.Store.InsertNextLine(ctx, key, "s1", model.Line{ID: 0, Timestamp: 100}); err != nil {
		t.Fatalf("insert line: %v", err)
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "0.raw")
	if err != nil {
		t.Fatal(err)
	}
	part.Write([]byte("chunk"))
	writer.Close()
	req := httptest.NewRequest(http.MethodPost, "/"+key+"/media/s1/0", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-API-Key", app.ApiKey)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("media upload = %d %s, want 200", rr.Code, rr.Body.String())
	}

	lines, err := app.Store.GetTranscript(ctx, key, "s1")
	if err != nil || len(lines) != 1 {
		t.Fatalf("GetTranscript = %d lines, %v, want 1 line", len(lines), err)
	}
	if !lines[0].MediaAvailable || lines[0].FileID == "" {
		t.Fatalf("line is %+v, want its media available", lines[0])
	}
	return lines[0].FileID, filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "frame")
}

// assertScratchEmpty fails if a media request left a temp file behind.
func assertScratchEmpty(t *testing.T, app *App) {
	t.Helper()
	left, err := os.ReadDir(app.ScratchDir)
	if err != nil {
		t.Fatalf("read scratch dir: %v", err)
	}
	for _, f := range left {
		t.Errorf("temp file left behind: %s", f.Name())
	}
}

// Every line of a video stream gets its frame in three sizes, each stored under
// the name the client asks for it by.
func TestMediaUploadStoresFrameSizes(t *testing.T) {
	const key = "test"
	app, mux := setupTestApp(t, []string{key})
	app.Media = fakeProcessor{frames: func(in string, outputs []media.FrameOutput) error {
		for _, out := range outputs {
			if err := os.WriteFile(out.Path, []byte{byte(out.MaxSide / 10)}, 0644); err != nil {
				return err
			}
		}
		return nil
	}}

	fileID, folder := uploadFrameChunk(t, app, mux, key, "video")

	got := map[string]int{}
	files, err := os.ReadDir(folder)
	if err != nil {
		t.Fatalf("read frame folder: %v", err)
	}
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(folder, f.Name()))
		if err != nil || len(data) != 1 {
			t.Fatalf("read %s: %v (%d bytes)", f.Name(), err, len(data))
		}
		got[f.Name()] = int(data[0]) * 10
	}
	want := map[string]int{fileID + "_t.webp": 180, fileID + "_m.webp": 320, fileID + ".webp": 0}
	if !maps.Equal(got, want) {
		t.Errorf("stored frames (name: longest side) = %v, want %v", got, want)
	}
	assertScratchEmpty(t, app)
}

// A chunk whose frame cannot be read still has audio, so the line's media is
// committed without one.
func TestMediaUploadWithoutFrame(t *testing.T) {
	const key = "test"
	app, mux := setupTestApp(t, []string{key})
	app.Media = fakeProcessor{frames: func(in string, outputs []media.FrameOutput) error {
		// ffmpeg can leave a partial file behind when it fails.
		os.WriteFile(outputs[0].Path, []byte("partial"), 0644)
		return errors.New("no video stream")
	}}

	_, folder := uploadFrameChunk(t, app, mux, key, "video")

	if files, _ := os.ReadDir(folder); len(files) != 0 {
		t.Errorf("stored %d frame files after a failed extraction, want none", len(files))
	}
	assertScratchEmpty(t, app)
}

// An audio stream has no frames, and none are looked for.
func TestMediaUploadAudioHasNoFrames(t *testing.T) {
	const key = "test"
	app, mux := setupTestApp(t, []string{key})
	app.Media = fakeProcessor{frames: func(in string, outputs []media.FrameOutput) error {
		t.Error("ExtractFrames was called for an audio stream")
		return nil
	}}

	_, folder := uploadFrameChunk(t, app, mux, key, "audio")

	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("frame folder exists for an audio stream (stat err: %v)", err)
	}
}
