package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/store"

	"github.com/prometheus/client_golang/prometheus"
)

// activationSeries lists a channel's lt_activated_streams_per_key series as
// "streamID|title=value", sorted.
func activationSeries(t *testing.T, key string) []string {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var out []string
	for _, f := range families {
		if f.GetName() != "lt_activated_streams_per_key" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["key"] != key {
				continue
			}
			out = append(out, fmt.Sprintf("%s|%s=%v", labels["stream_id"], labels["stream_title"], m.GetGauge().GetValue()))
		}
	}
	sort.Strings(out)
	return out
}

func wantActivation(t *testing.T, key, step string, want ...string) {
	t.Helper()
	got := activationSeries(t, key)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: activation series %q, want %q", step, got, want)
	}
}

// The gauge tracks the live stream as the database has it, one series per
// channel, through every way a stream's title or live flag changes. Before,
// it was deleted by the title it was set with, so a retitle through /sync or
// an admin edit followed by a sync left a stale series behind for good.
func TestActivationMetricFollowsTheStream(t *testing.T) {
	const key = "test-activation-follows"
	app, mux := setupTestApp(t, []string{key})

	if rec := lcPost(t, mux, "/"+key+"/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate: status=%d", rec.Code)
	}
	wantActivation(t, key, "activate", "s1|One=100")

	sync := model.WorkerData{StreamID: "s1", StreamTitle: "Renamed", StartTime: "100", IsLive: true, MediaType: "none"}
	if rec := lcPost(t, mux, "/"+key+"/sync", sync); rec.Code != http.StatusOK {
		t.Fatalf("sync: status=%d", rec.Code)
	}
	wantActivation(t, key, "sync retitle", "s1|Renamed=100")

	rec := adminReq(t, mux, http.MethodPost, "/"+key+"/admin/stream/s1", "admin-"+key, map[string]any{"streamTitle": "Edited", "startTime": 1700000000})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("admin edit: status=%d body=%s", rec.Code, rec.Body.String())
	}
	wantActivation(t, key, "admin edit", "s1|Edited=1.7e+09")

	// A worker re-activating the stream it is already capturing gets 208, and
	// the series is put back from the row should it have gone missing.
	metrics.ClearActiveStream(key, "s1")
	if rec := lcPost(t, mux, "/"+key+"/activate?id=s1&title=Worker+Title&startTime=100&mediaType=none", nil); rec.Code != http.StatusAlreadyReported {
		t.Fatalf("re-activate: status=%d", rec.Code)
	}
	wantActivation(t, key, "re-activate", "s1|Edited=1.7e+09")

	if rec := lcPost(t, mux, "/"+key+"/deactivate?id=s1", nil); rec.Code != http.StatusOK {
		t.Fatalf("deactivate: status=%d", rec.Code)
	}
	wantActivation(t, key, "deactivate")

	// Reactivating the same stream brings it back.
	if rec := lcPost(t, mux, "/"+key+"/activate?id=s1&title=Edited&startTime=1700000000&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("reactivate: status=%d", rec.Code)
	}
	wantActivation(t, key, "reactivate", "s1|Edited=1.7e+09")

	// A new stream replaces the old one's series.
	if rec := lcPost(t, mux, "/"+key+"/activate?id=s2&title=Two&startTime=200&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate s2: status=%d", rec.Code)
	}
	wantActivation(t, key, "new stream", "s2|Two=200")

	// A sync that says the stream ended removes it.
	sync = model.WorkerData{StreamID: "s2", StreamTitle: "Two", StartTime: "200", IsLive: false, MediaType: "none"}
	if rec := lcPost(t, mux, "/"+key+"/sync", sync); rec.Code != http.StatusOK {
		t.Fatalf("sync not live: status=%d", rec.Code)
	}
	wantActivation(t, key, "sync not live")

	// Deleting a live stream removes its series too.
	if rec := lcPost(t, mux, "/"+key+"/activate?id=s3&title=Three&startTime=300&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate s3: status=%d", rec.Code)
	}
	s3, err := app.Store.GetStreamByID(context.Background(), key, "s3")
	if err != nil || s3 == nil {
		t.Fatalf("read s3: %v", err)
	}
	if err := app.removeStream(context.Background(), app.Channels[key], s3, false); err != nil {
		t.Fatalf("remove s3: %v", err)
	}
	wantActivation(t, key, "remove")
}

// A failed deactivation is answered 500 and retried by the worker; until it
// goes through, the stream is still live here and stays on the dashboard.
func TestActivationMetricSurvivesFailedDeactivate(t *testing.T) {
	const key = "test-activation-failed-deactivate"
	_, mux, faults := lcFileBackedApp(t, key)

	if rec := lcPost(t, mux, "/"+key+"/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate: status=%d", rec.Code)
	}
	lcExec(t, faults, lcFailLiveUpdate)
	if rec := lcPost(t, mux, "/"+key+"/deactivate?id=s1", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("deactivate during a DB fault: status=%d, want 500", rec.Code)
	}
	wantActivation(t, key, "failed deactivate", "s1|One=100")

	lcExec(t, faults, `DROP TRIGGER lc_fail_live`)
	if rec := lcPost(t, mux, "/"+key+"/deactivate?id=s1", nil); rec.Code != http.StatusOK {
		t.Fatalf("retried deactivate: status=%d", rec.Code)
	}
	wantActivation(t, key, "retried deactivate")
}

// A failed activation must not move the gauge off the stream that is still
// live: the worker retries it.
func TestActivationMetricSurvivesFailedActivate(t *testing.T) {
	const key = "test-activation-failed-activate"
	_, mux, faults := lcFileBackedApp(t, key)

	if rec := lcPost(t, mux, "/"+key+"/activate?id=s1&title=One&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate s1: status=%d", rec.Code)
	}
	lcExec(t, faults, lcFailLiveUpdate)
	if rec := lcPost(t, mux, "/"+key+"/activate?id=s2&title=Two&startTime=200&mediaType=none", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("activate s2 during a DB fault: status=%d, want 500", rec.Code)
	}
	wantActivation(t, key, "failed activate", "s1|One=100")
}

// The gauge is in memory, so a restart used to lose it for the rest of the
// stream: the worker does not re-activate a stream it is already capturing.
// It is rebuilt from the database at startup.
func TestActivationMetricRestoredAfterRestart(t *testing.T) {
	const key = "test-activation-restart"
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "restart.db")
	start := func() (*App, *http.ServeMux) {
		t.Helper()
		st, err := store.Open(dbPath, config.DatabaseConfig{SkipWarmup: true})
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		cfg := config.Config{
			Credentials: config.Credentials{ApiKey: "test-api-key"},
			Channels:    []config.ChannelConfig{{Name: key, NumPastStreams: 1}},
			Storage:     config.StorageConfig{Type: "local"},
		}
		app, err := NewApp(cfg, st, filepath.Join(dir, "tmp"), "test-version", "test-build-time")
		if err != nil {
			t.Fatalf("construct app: %v", err)
		}
		if err := app.Init(context.Background()); err != nil {
			t.Fatalf("init app: %v", err)
		}
		mux := http.NewServeMux()
		app.RegisterRoutes(mux)
		return app, mux
	}

	first, mux := start()
	if rec := lcPost(t, mux, "/"+key+"/activate?id=s1&title=Live+Across+A+Deploy&startTime=100&mediaType=none", nil); rec.Code != http.StatusOK {
		t.Fatalf("activate: status=%d", rec.Code)
	}
	first.Close()
	// The process exits: its metrics go with it.
	metrics.ActivatedStreams.DeletePartialMatch(prometheus.Labels{"key": key})
	wantActivation(t, key, "after the process exits")

	second, _ := start()
	t.Cleanup(func() { second.Close() })
	wantActivation(t, key, "after restart", "s1|Live Across A Deploy=100")
}

// Titles are label values: one that is not valid UTF-8 (a percent-encoded
// activate query can decode to anything) used to panic the handler, and a
// long one is cut to a bounded length.
func TestActivationMetricTitleIsASafeLabel(t *testing.T) {
	const key = "test-activation-title"
	_, mux := setupTestApp(t, []string{key})

	long := strings.Repeat("%C3%A9", 400) // "é" x 400: 800 bytes once decoded
	path := "/" + key + "/activate?id=s1&title=%FF%FE" + long + "&startTime=100&mediaType=none"
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set("X-API-Key", "test-api-key")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("activate: status=%d body=%s", rec.Code, rec.Body.String())
	}

	series := activationSeries(t, key)
	if len(series) != 1 {
		t.Fatalf("activation series %q, want one", series)
	}
	title := strings.TrimSuffix(strings.TrimPrefix(series[0], "s1|"), "=100")
	if !utf8.ValidString(title) {
		t.Errorf("title label is not valid UTF-8: %q", title)
	}
	if len(title) > 300 {
		t.Errorf("title label is %d bytes, want at most 300", len(title))
	}
	if !strings.HasPrefix(title, "\uFFFD") {
		t.Errorf("title label %q does not start with the replaced bytes", title[:10])
	}
}

// Every channel's per-key counters and histograms exist, at zero, from
// startup, so increase() over a range that spans a restart counts the first
// event after it. Rare events (past-stream fetches) used to be lost this way
// on every deploy.
func TestChannelMetricsExistFromStartup(t *testing.T) {
	const key = "test-channel-metrics-startup"
	setupTestApp(t, []string{key})

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	want := map[string]bool{
		"lt_total_transcript_fetches_per_key": false,
		"lt_total_audio_played_per_key":       false,
		"lt_total_video_played_per_key":       false,
		"lt_total_frame_downloads_per_key":    false,
		"lt_total_audio_clipped_per_key":      false,
		"lt_total_video_clipped_per_key":      false,
		"lt_total_audio_trim_per_key":         false,
		"lt_total_video_trim_per_key":         false,
		"lt_transcript_fetch_lines":           false,
		"lt_past_stream_fetch_age_seconds":    false,
		"lt_clients_per_key":                  false,
	}
	for _, f := range families {
		if _, ok := want[f.GetName()]; !ok {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "key" && l.GetValue() == key {
					want[f.GetName()] = true
				}
			}
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("%s{key=%q} does not exist after startup", name, key)
		}
	}
}
