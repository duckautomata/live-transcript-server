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
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"live-transcript-server/internal/auth"
	"live-transcript-server/internal/config"
	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/store"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// seedClipStream stores a stream with lines 0..lines-1, each with a raw chunk
// in local storage, so a clip over any of them has media to merge.
func seedClipStream(tb testing.TB, app *App, channel, streamID, mediaType string, lines int) {
	tb.Helper()
	ctx := context.Background()
	if err := app.Store.UpsertStream(ctx, &model.Stream{ChannelID: channel, StreamID: streamID, MediaType: mediaType}); err != nil {
		tb.Fatalf("failed to insert stream: %v", err)
	}
	rawFolder := filepath.Join(app.Channels[channel].BaseMediaFolder, streamID, "raw")
	if err := os.MkdirAll(rawFolder, 0755); err != nil {
		tb.Fatalf("failed to create raw folder: %v", err)
	}
	for i := range lines {
		fileID := fmt.Sprintf("file_%d", i)
		line := model.Line{ID: i, MediaAvailable: true, FileID: fileID, Segments: json.RawMessage(`[{"text": "x"}]`)}
		if err := app.Store.InsertNextLine(ctx, channel, streamID, line); err != nil {
			tb.Fatalf("failed to insert line %d: %v", i, err)
		}
		if err := os.WriteFile(filepath.Join(rawFolder, fileID+".raw"), []byte("raw"), 0644); err != nil {
			tb.Fatalf("failed to write raw chunk: %v", err)
		}
	}
}

// postJSON sends body to path from addr and returns the recorded response.
func postJSON(mux http.Handler, ctx context.Context, path, addr string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequestWithContext(ctx, "POST", path, bytes.NewReader(raw))
	req.RemoteAddr = addr
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func clipBody(stream string, start, end int, typ string) map[string]any {
	return map[string]any{"stream_id": stream, "start": start, "end": end, "type": typ}
}

// scratchEntries lists what is left in the scratch directory.
func scratchEntries(t *testing.T, app *App) []string {
	t.Helper()
	entries, err := os.ReadDir(app.ScratchDir)
	if err != nil {
		t.Fatalf("failed to read scratch dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestClipAndTrimBodiesAreBounded(t *testing.T) {
	key := "test-clip-body-limit"
	app, mux := setupTestApp(t, []string{key})
	app.Media = fakeProcessor{}

	// A stream ID far past the cap: the decoder must stop reading rather
	// than buffer the whole value.
	huge := strings.Repeat("A", 2*maxClipRequestBody)
	for _, path := range []string{"/" + key + "/clip", "/" + key + "/trim"} {
		rr := postJSON(mux, context.Background(), path, "198.51.100.1:1", map[string]any{"stream_id": huge, "clip_id": "c", "file_format": "m4a", "start": 0, "end": 1})
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400 for an oversized body, got %v", path, rr.Code)
		}
		if !strings.Contains(rr.Body.String(), "too large") {
			t.Errorf("%s: expected a body-too-large message, got %q", path, rr.Body.String())
		}
	}
}

// Everything a caller can get wrong is a 4xx and never counts as (or alerts
// as) a server error: the endpoints are public, so anyone can cause these.
func TestClipClientErrorsAreNotServerErrors(t *testing.T) {
	key := "test-clip-client-errors"
	app, mux := setupTestApp(t, []string{key})
	app.Media = fakeProcessor{}
	seedClipStream(t, app, key, "audio1", "audio", 5)
	seedClipStream(t, app, key, "gone", "audio", 3)
	// The DB still lists line 1, but storage has expired its chunk.
	os.Remove(filepath.Join(app.Channels[key].BaseMediaFolder, "gone", "raw", "file_1.raw"))

	// Through the request metrics, which are what count responses.
	h := MetricsMiddleware(mux)
	before5xx := testutil.ToFloat64(metrics.Http500Errors)
	before4xx := testutil.ToFloat64(metrics.Http400Errors)
	beforeAlerts := app.reported500.Load()
	addr := 0
	post := func(path string, body any) *httptest.ResponseRecorder {
		addr++ // a fresh address per request keeps the rate limit out of it
		return postJSON(h, context.Background(), "/"+key+path, fmt.Sprintf("198.51.100.%d:1", addr), body)
	}

	cases := []struct {
		name string
		path string
		body any
		want int
	}{
		{"unknown stream", "/clip", clipBody("nope", 0, 0, "m4a"), http.StatusNotFound},
		{"range past the last line", "/clip", clipBody("audio1", 3, 7, "m4a"), http.StatusNotFound},
		{"mp4 from an audio stream", "/clip", clipBody("audio1", 0, 1, "mp4"), http.StatusBadRequest},
		{"bad range", "/clip", clipBody("audio1", 2, 1, "m4a"), http.StatusBadRequest},
		{"bad type", "/clip", clipBody("audio1", 0, 1, "wav"), http.StatusBadRequest},
		{"expired chunk", "/clip", clipBody("gone", 0, 2, "m4a"), http.StatusNotFound},
		{"unknown source clip", "/trim", map[string]any{"stream_id": "audio1", "clip_id": "nope", "file_format": "m4a", "start": 0, "end": 1}, http.StatusNotFound},
		{"trim past any clip", "/trim", map[string]any{"stream_id": "audio1", "clip_id": "c", "file_format": "m4a", "start": 0, "end": 1e300}, http.StatusBadRequest},
	}
	for _, c := range cases {
		rr := post(c.path, c.body)
		if rr.Code != c.want {
			t.Errorf("%s: expected %v, got %v body %q", c.name, c.want, rr.Code, rr.Body.String())
		}
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 0 {
		t.Errorf("client errors counted %v server errors, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.Http400Errors) - before4xx; got != float64(len(cases)) {
		t.Errorf("client errors counted %v 4xx responses, want %v", got, len(cases))
	}
	if got := app.reported500.Load() - beforeAlerts; got != 0 {
		t.Errorf("client errors raised %v alerts, want 0", got)
	}
	if left := scratchEntries(t, app); len(left) != 0 {
		t.Errorf("scratch files left behind: %v", left)
	}
}

// A real fault still answers 500 and counts as one.
func TestClipServerFaultIsA500(t *testing.T) {
	key := "test-clip-server-fault"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 3)
	app.Media = fakeProcessor{convert: func(in, out string) error {
		os.WriteFile(out, []byte("partial"), 0644)
		return errors.New("ffmpeg exploded")
	}}

	before := testutil.ToFloat64(metrics.Http500Errors)
	beforeAlerts := app.reported500.Load()
	rr := postJSON(MetricsMiddleware(mux), context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 0, 2, "m4a"))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %v body %q", rr.Code, rr.Body.String())
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before; got != 1 {
		t.Errorf("expected the fault to count once, got %v", got)
	}
	if got := app.reported500.Load() - beforeAlerts; got != 1 {
		t.Errorf("expected the fault to be alerted on once, got %v", got)
	}
	if left := scratchEntries(t, app); len(left) != 0 {
		t.Errorf("scratch files left behind: %v", left)
	}
}

// A trim whose ffmpeg run fails must not leave its partial output behind.
func TestTrimFailureLeavesNoScratch(t *testing.T) {
	key := "test-trim-scratch"
	app, mux := setupTestApp(t, []string{key})
	clips := filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "clips")
	os.MkdirAll(clips, 0755)
	os.WriteFile(filepath.Join(clips, "c1.m4a"), []byte("source"), 0644)
	app.Media = fakeProcessor{trim: func(in, out string, start, end float64) error {
		os.WriteFile(out, []byte("partial"), 0644)
		return errors.New("ffmpeg exploded")
	}}

	rr := postJSON(mux, context.Background(), "/"+key+"/trim", "198.51.100.1:1", map[string]any{"stream_id": "s1", "clip_id": "c1", "file_format": "m4a", "start": 0, "end": 1})
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %v body %q", rr.Code, rr.Body.String())
	}
	if left := scratchEntries(t, app); len(left) != 0 {
		t.Errorf("scratch files left behind: %v", left)
	}
}

// Clip work happens in the scratch directory, never loose in TempDir next to
// the database.
func TestClipScratchStaysInScratchDir(t *testing.T) {
	key := "test-clip-scratch-dir"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "video", 3)

	var sawScratch atomic.Bool
	app.Media = fakeProcessor{remux: func(in, out string) error {
		sawScratch.Store(filepath.Dir(in) == app.ScratchDir && filepath.Dir(out) == app.ScratchDir)
		return os.WriteFile(out, []byte("remuxed"), 0644)
	}}

	rr := postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 0, 2, "mp4"))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v body %q", rr.Code, rr.Body.String())
	}
	if !sawScratch.Load() {
		t.Error("expected the merged input and the output to live in ScratchDir")
	}
	if left := scratchEntries(t, app); len(left) != 0 {
		t.Errorf("scratch files left behind: %v", left)
	}
	entries, _ := os.ReadDir(app.TempDir)
	for _, e := range entries {
		if !e.IsDir() {
			t.Errorf("stray file in TempDir: %s", e.Name())
		}
	}
}

func TestClipAndTrimAreRateLimitedPerAddress(t *testing.T) {
	key := "test-clip-rate-limit"
	app, mux := setupTestApp(t, []string{key})
	app.Media = fakeProcessor{}

	clipLimited := rejections(kindClip, rejectRateLimited)
	trimLimited := rejections(kindTrim, rejectRateLimited)

	// Cheap rejected requests still count: the limit is on asking.
	bad := map[string]any{"stream_id": "nope", "start": 0, "end": 0}
	for i := range clipsPerMinute {
		if rr := postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.1:1", bad); rr.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d was limited early", i)
		}
	}
	rr := postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.1:1", bad)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 once the limit is spent, got %v", rr.Code)
	}
	if ra := rr.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Errorf("expected a positive Retry-After, got %q", ra)
	}
	if got := rejections(kindClip, rejectRateLimited) - clipLimited; got != 1 {
		t.Errorf("lt_clip_rejections_total{kind=\"clip\",reason=\"rate_limited\"} rose by %v, want 1", got)
	}

	// Another address is unaffected, and so is trimming from the first.
	if rr := postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.2:1", bad); rr.Code == http.StatusTooManyRequests {
		t.Error("a second address was limited by the first one's requests")
	}
	trim := map[string]any{"stream_id": "nope", "clip_id": "nope", "file_format": "m4a", "start": 0, "end": 1}
	if rr := postJSON(mux, context.Background(), "/"+key+"/trim", "198.51.100.1:1", trim); rr.Code == http.StatusTooManyRequests {
		t.Error("trim shares the clip limit; it should have its own")
	}
	if got := rejections(kindTrim, rejectRateLimited) - trimLimited; got != 0 {
		t.Errorf("trims counted %v rate-limited rejections, want 0", got)
	}
}

// blockingConvert returns a convert hook that parks until release is closed,
// counting its calls.
func blockingConvert(calls *atomic.Int32, release <-chan struct{}) func(in, out string) error {
	return func(in, out string) error {
		calls.Add(1)
		<-release
		return os.WriteFile(out, []byte("converted"), 0644)
	}
}

// With every slot taken, a request waits briefly and is then turned away with
// a 503 and Retry-After rather than queueing without bound.
func TestClipBusyAnswers503(t *testing.T) {
	key := "test-clip-busy"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 5)
	app.clipLimits.slots = auth.NewGuard(1, 50*time.Millisecond)

	var calls atomic.Int32
	release := make(chan struct{})
	app.Media = fakeProcessor{convert: blockingConvert(&calls, release)}
	busyBefore := rejections(kindClip, rejectBusy)
	beforeAlerts := app.reported500.Load()

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		first <- postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 0, 1, "m4a"))
	}()
	waitFor(t, 2*time.Second, "the first clip to hold the slot", func() bool { return calls.Load() == 1 })

	rr := postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.2:1", clipBody("s1", 2, 3, "m4a"))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 while the only slot is busy, got %v body %q", rr.Code, rr.Body.String())
	}
	// The site waits this long before it offers to try again; the job
	// timeout has no part in it.
	if ra, want := rr.Header().Get("Retry-After"), strconv.Itoa(int(clipBusyRetryAfter/time.Second)); ra != want {
		t.Errorf("Retry-After on the 503 is %q, want %q", ra, want)
	}
	if got := rejections(kindClip, rejectBusy) - busyBefore; got != 1 {
		t.Errorf("lt_clip_rejections_total{kind=\"clip\",reason=\"busy\"} rose by %v, want 1", got)
	}
	if got := app.reported500.Load() - beforeAlerts; got != 0 {
		t.Errorf("a busy slot raised %d alerts, want 0", got)
	}

	close(release)
	if got := <-first; got.Code != http.StatusOK {
		t.Errorf("expected the first clip to finish, got %v body %q", got.Code, got.Body.String())
	}
	if n := app.clipLimits.slots.InFlight(); n != 0 {
		t.Errorf("expected the slot to be released, %d still held", n)
	}
	waitClipJobsIdle(t, kindClip)
}

// The production bounds: a request turned away for a busy slot hears so long
// before its job could time out, and a job that runs out of time is answered
// by this server before Cloudflare's proxy read timeout (125 s, which only
// Enterprise zones can raise) replaces the answer with its 524 page.
func TestClipTimeoutsBeatCloudflare(t *testing.T) {
	const cloudflareReadTimeout = 125 * time.Second
	if clipSlotWait != 15*time.Second || clipJobTimeout != 100*time.Second || clipBusyRetryAfter != 10*time.Second {
		t.Errorf("slot wait %s, job timeout %s, busy Retry-After %s; want 15s, 1m40s and 10s", clipSlotWait, clipJobTimeout, clipBusyRetryAfter)
	}
	if clipSlotWait >= clipJobTimeout {
		t.Errorf("the slot wait (%s) must end well inside the job timeout (%s), or a full house is a timeout", clipSlotWait, clipJobTimeout)
	}
	if clipJobTimeout >= cloudflareReadTimeout {
		t.Errorf("the job timeout (%s) must beat Cloudflare's %s", clipJobTimeout, cloudflareReadTimeout)
	}
	if l := newClipLimits(context.Background(), config.ClipsConfig{}); l.jobTimeout != clipJobTimeout {
		t.Errorf("newClipLimits set a job timeout of %s, want %s", l.jobTimeout, clipJobTimeout)
	}

	// lt_clip_rejections_total's help states the slot wait, and
	// lt_clip_timeouts_total's the job timeout.
	descs := make(chan *prometheus.Desc, 1)
	metrics.ClipRejections.Describe(descs)
	if help, want := (<-descs).String(), fmt.Sprintf("within %d s", int(clipSlotWait/time.Second)); !strings.Contains(help, want) {
		t.Errorf("lt_clip_rejections_total's help does not say %q: %s", want, help)
	}
	metrics.ClipTimeouts.Describe(descs)
	if help, want := (<-descs).String(), fmt.Sprintf("past their %d s timeout", int(clipJobTimeout/time.Second)); !strings.Contains(help, want) {
		t.Errorf("lt_clip_timeouts_total's help does not say %q: %s", want, help)
	}
}

// clipHandler is the handler chain main serves the routes through: request
// metrics outermost, then CORS, then the route table.
func clipHandler(mux http.Handler) http.Handler {
	return MetricsMiddleware(CorsMiddleware(mux))
}

// corsExposes reports whether h's Access-Control-Expose-Headers lets a script
// on another origin read the header called name.
func corsExposes(h http.Header, name string) bool {
	for _, v := range h.Values("Access-Control-Expose-Headers") {
		for _, f := range strings.Split(v, ",") {
			if f = strings.TrimSpace(f); f == "*" || strings.EqualFold(f, name) {
				return true
			}
		}
	}
	return false
}

// expectClipTimeout checks rr, served through clipHandler, is the answer to a
// job that ran out of time: a 500 marked X-Clip-Error: timeout, with the
// plain-text message the site shows and no Retry-After, carrying the CORS
// headers that let the site, on another origin, read all of that. Not a 504:
// Cloudflare would put a page of its own in its place, without them (see
// clipTimeoutMessage). The header's name and value are spelled out rather
// than taken from the constants, since the site matches on them.
func expectClipTimeout(t *testing.T, what string, rr *httptest.ResponseRecorder) {
	t.Helper()
	const want = "Making the clip took too long. Try a shorter range, or try again later.\n"
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("%s: status %v body %q, want 500", what, rr.Code, rr.Body.String())
		return
	}
	if got := rr.Body.String(); got != want {
		t.Errorf("%s: body %q, want %q", what, got, want)
	}
	if got := rr.Header().Get("X-Clip-Error"); got != "timeout" {
		t.Errorf("%s: X-Clip-Error %q, want \"timeout\"", what, got)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("%s: Content-Type %q, want text/plain", what, ct)
	}
	if ra := rr.Header().Get("Retry-After"); ra != "" {
		t.Errorf("%s: Retry-After %q on a timeout, want none", what, ra)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("%s: Access-Control-Allow-Origin %q, want *", what, got)
	}
	if !corsExposes(rr.Header(), "X-Clip-Error") {
		t.Errorf("%s: Access-Control-Expose-Headers %q does not expose X-Clip-Error", what, rr.Header().Values("Access-Control-Expose-Headers"))
	}
}

// clipTimeouts reads lt_clip_timeouts_total for kind.
func clipTimeouts(kind clipKind) float64 {
	return testutil.ToFloat64(clipMetrics[kind].timeouts)
}

// A job that runs past its timeout - a hung ffmpeg, a stalled upload - is
// stopped, ffmpeg included, and every request still waiting on it gets a 500
// marked as a timeout. It is a fault: alerted on once however many requests
// share the job, counted as one 5xx per response under code 500, and once per
// job in lt_clip_timeouts_total. It is not a rejection, and it frees its slot
// and the lt_clip_jobs gauges.
func TestClipJobTimeoutIsAMarked500(t *testing.T) {
	key := "test-clip-timeout"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 3)
	app.clipLimits.jobTimeout = 250 * time.Millisecond

	// The ffmpeg stand-in hangs until its context ends. It holds off until
	// both requests have joined the job, so the timeout cannot shut the
	// second one out; the deadline passes meanwhile and is seen at once.
	started := make(chan struct{}, 1)
	joined := make(chan struct{})
	stopped := make(chan error, 1)
	app.Media = fakeProcessor{ctxHook: func(ctx context.Context) error {
		started <- struct{}{}
		<-joined
		<-ctx.Done()
		stopped <- ctx.Err()
		return ctx.Err()
	}}

	h := clipHandler(mux)
	failed := metrics.HTTPRequests.WithLabelValues("POST /{channel}/clip", "500")
	gatewayTimeout := metrics.HTTPRequests.WithLabelValues("POST /{channel}/clip", "504")
	before5xx := testutil.ToFloat64(metrics.Http500Errors)
	before500 := testutil.ToFloat64(failed)
	before504 := testutil.ToFloat64(gatewayTimeout)
	clipTimeoutsBefore, trimTimeoutsBefore := clipTimeouts(kindClip), clipTimeouts(kindTrim)
	beforeAlerts := app.reported500.Load()
	busyBefore := rejections(kindClip, rejectBusy)

	jobKey := fmt.Sprintf("clip|%s|%s|%d|%d|%s", key, "s1", 0, 2, ".m4a")
	results := make(chan *httptest.ResponseRecorder, 2)
	post := func(addr string) {
		results <- postJSON(h, context.Background(), "/"+key+"/clip", addr, clipBody("s1", 0, 2, "m4a"))
	}
	go post("198.51.100.1:1")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the job never reached ffmpeg")
	}
	go post("198.51.100.2:1")
	waitFor(t, 2*time.Second, "both requests to join one job", func() bool { return flightWaiters(app.clipLimits.flights, jobKey) == 2 })
	close(joined)

	for i := range 2 {
		expectClipTimeout(t, fmt.Sprintf("caller %d", i+1), <-results)
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ffmpeg was stopped by %v, want the job's deadline", err)
		}
	default:
		t.Error("ffmpeg was not stopped")
	}

	if got := app.reported500.Load() - beforeAlerts; got != 1 {
		t.Errorf("a timed-out job shared by two requests was alerted %d times, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 2 {
		t.Errorf("lt_500_errors rose by %v, want 2 (one per response)", got)
	}
	if got := testutil.ToFloat64(failed) - before500; got != 2 {
		t.Errorf("lt_http_requests_total{route=\"POST /{channel}/clip\",code=\"500\"} rose by %v, want 2", got)
	}
	if got := testutil.ToFloat64(gatewayTimeout) - before504; got != 0 {
		t.Errorf("lt_http_requests_total{route=\"POST /{channel}/clip\",code=\"504\"} rose by %v, want 0", got)
	}
	if got := clipTimeouts(kindClip) - clipTimeoutsBefore; got != 1 {
		t.Errorf("lt_clip_timeouts_total{kind=\"clip\"} rose by %v for one job shared by two requests, want 1", got)
	}
	if got := clipTimeouts(kindTrim) - trimTimeoutsBefore; got != 0 {
		t.Errorf("lt_clip_timeouts_total{kind=\"trim\"} rose by %v for a clip, want 0", got)
	}
	if got := rejections(kindClip, rejectBusy) - busyBefore; got != 0 {
		t.Errorf("a timeout counted %v busy rejections, want 0", got)
	}
	if n := app.clipLimits.slots.InFlight(); n != 0 {
		t.Errorf("the timed-out job kept its slot: %d held", n)
	}
	waitClipJobsIdle(t, kindClip)
	if n := app.clipLimits.inFlight.size(); n != 0 {
		t.Errorf("%d addresses still counted after the timeout", n)
	}
	if left := scratchEntries(t, app); len(left) != 0 {
		t.Errorf("scratch files left behind: %v", left)
	}

	// The next clip goes through.
	app.Media = fakeProcessor{}
	if rr := postJSON(h, context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 0, 2, "m4a")); rr.Code != http.StatusOK {
		t.Errorf("the next clip after a timeout: status %v body %q", rr.Code, rr.Body.String())
	}
}

// A trim that runs past its timeout is the same marked 500, its ffmpeg
// stopped, counted under kind trim.
func TestTrimJobTimeoutIsAMarked500(t *testing.T) {
	key := "test-trim-timeout"
	app, mux := setupTestApp(t, []string{key})
	clips := filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "clips")
	os.MkdirAll(clips, 0755)
	os.WriteFile(filepath.Join(clips, "c1.m4a"), []byte("source"), 0644)
	app.clipLimits.jobTimeout = 250 * time.Millisecond

	stopped := make(chan error, 1)
	app.Media = fakeProcessor{ctxHook: func(ctx context.Context) error {
		<-ctx.Done()
		stopped <- ctx.Err()
		return ctx.Err()
	}}

	failed := metrics.HTTPRequests.WithLabelValues("POST /{channel}/trim", "500")
	gatewayTimeout := metrics.HTTPRequests.WithLabelValues("POST /{channel}/trim", "504")
	before500 := testutil.ToFloat64(failed)
	before504 := testutil.ToFloat64(gatewayTimeout)
	clipTimeoutsBefore, trimTimeoutsBefore := clipTimeouts(kindClip), clipTimeouts(kindTrim)
	beforeAlerts := app.reported500.Load()
	rr := postJSON(clipHandler(mux), context.Background(), "/"+key+"/trim", "198.51.100.1:1",
		map[string]any{"stream_id": "s1", "clip_id": "c1", "file_format": "m4a", "start": 0, "end": 1})
	expectClipTimeout(t, "trim", rr)
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ffmpeg was stopped by %v, want the job's deadline", err)
		}
	default:
		t.Error("ffmpeg was not stopped")
	}
	if got := app.reported500.Load() - beforeAlerts; got != 1 {
		t.Errorf("a timed-out trim was alerted %d times, want 1", got)
	}
	if got := testutil.ToFloat64(failed) - before500; got != 1 {
		t.Errorf("lt_http_requests_total{route=\"POST /{channel}/trim\",code=\"500\"} rose by %v, want 1", got)
	}
	if got := testutil.ToFloat64(gatewayTimeout) - before504; got != 0 {
		t.Errorf("lt_http_requests_total{route=\"POST /{channel}/trim\",code=\"504\"} rose by %v, want 0", got)
	}
	if got := clipTimeouts(kindTrim) - trimTimeoutsBefore; got != 1 {
		t.Errorf("lt_clip_timeouts_total{kind=\"trim\"} rose by %v, want 1", got)
	}
	if got := clipTimeouts(kindClip) - clipTimeoutsBefore; got != 0 {
		t.Errorf("lt_clip_timeouts_total{kind=\"clip\"} rose by %v for a trim, want 0", got)
	}
	if n := app.clipLimits.slots.InFlight(); n != 0 {
		t.Errorf("the timed-out trim kept its slot: %d held", n)
	}
	waitClipJobsIdle(t, kindTrim)
	if left := scratchEntries(t, app); len(left) != 0 {
		t.Errorf("scratch files left behind: %v", left)
	}
}

// The timeout counts from the job's start, so a job still waiting for a slot
// when it runs out is a timeout too (the marked 500), not a busy 503.
func TestClipJobTimeoutCoversSlotWait(t *testing.T) {
	key := "test-clip-timeout-queued"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 3)
	app.Media = fakeProcessor{}
	app.clipLimits.slots = auth.NewGuard(1, 5*time.Second)
	app.clipLimits.jobTimeout = 100 * time.Millisecond

	// Something else holds the only slot for longer than the job may take.
	held := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	go app.clipLimits.slots.Do(context.Background(), func() {
		close(held)
		<-release
	})
	<-held

	busyBefore := rejections(kindClip, rejectBusy)
	timeoutsBefore := clipTimeouts(kindClip)
	beforeAlerts := app.reported500.Load()
	rr := postJSON(clipHandler(mux), context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 0, 2, "m4a"))
	expectClipTimeout(t, "a clip queued past its timeout", rr)
	if got := rejections(kindClip, rejectBusy) - busyBefore; got != 0 {
		t.Errorf("a timeout in the queue counted %v busy rejections, want 0", got)
	}
	if got := clipTimeouts(kindClip) - timeoutsBefore; got != 1 {
		t.Errorf("lt_clip_timeouts_total{kind=\"clip\"} rose by %v for a timeout in the queue, want 1", got)
	}
	if got := app.reported500.Load() - beforeAlerts; got != 1 {
		t.Errorf("a timeout in the queue was alerted %d times, want 1", got)
	}
	waitClipJobsIdle(t, kindClip)
	if n := app.clipLimits.slots.InFlight(); n != 1 {
		t.Errorf("%d slots held, want only the 1 held by the test", n)
	}
}

// A job runs on a goroutine of its own, where a panic would take the whole
// server down. It is a 500 for the request instead, alerted once; the slot it
// held is released and the next clip goes through.
func TestClipJobPanicIsA500(t *testing.T) {
	key := "test-clip-panic"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 5)
	var panicked atomic.Bool
	app.Media = fakeProcessor{convert: func(in, out string) error {
		if panicked.CompareAndSwap(false, true) {
			var m map[string]int
			m["boom"]++ // a nil map write: the panic a bug would raise
		}
		return os.WriteFile(out, []byte("converted"), 0644)
	}}

	beforeAlerts := app.reported500.Load()
	rr := postJSON(MetricsMiddleware(mux), context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 0, 1, "m4a"))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("a panicking job: status %v body %q, want 500", rr.Code, rr.Body.String())
	}
	if got := app.reported500.Load() - beforeAlerts; got != 1 {
		t.Errorf("a panicking job was alerted %d times, want 1", got)
	}
	if n := app.clipLimits.slots.InFlight(); n != 0 {
		t.Errorf("the panicking job kept its slot: %d held", n)
	}
	waitClipJobsIdle(t, kindClip)
	if rr := postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 2, 3, "m4a")); rr.Code != http.StatusOK {
		t.Errorf("the next clip after a panic: status %v body %q", rr.Code, rr.Body.String())
	}
}

// One address may have only clipsInFlightPerAddress requests running or
// waiting at once, so it cannot hold every slot and the queue behind them;
// other addresses are not affected, and the count is forgotten once done.
func TestClipInFlightCapPerAddress(t *testing.T) {
	key := "test-clip-inflight"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 10)
	app.clipLimits.slots = auth.NewGuard(4, 5*time.Second)

	var calls atomic.Int32
	release := make(chan struct{})
	app.Media = fakeProcessor{convert: blockingConvert(&calls, release)}

	// Two distinct clips from one address hold its share.
	results := make(chan *httptest.ResponseRecorder, 4)
	for i := range clipsInFlightPerAddress {
		go func() {
			results <- postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 2*i, 2*i+1, "m4a"))
		}()
	}
	waitFor(t, 2*time.Second, "the address's clips to start", func() bool { return int(calls.Load()) == clipsInFlightPerAddress })

	// A third from the same address - a trim too - is turned away at once.
	clipCapped := rejections(kindClip, rejectInFlightCap)
	trimCapped := rejections(kindTrim, rejectInFlightCap)
	rr := postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.1:2", clipBody("s1", 6, 7, "m4a"))
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Errorf("a third clip from one address: status %v Retry-After %q, want 429 with Retry-After", rr.Code, rr.Header().Get("Retry-After"))
	}
	trim := map[string]any{"stream_id": "s1", "clip_id": "nope", "file_format": "m4a", "start": 0, "end": 1}
	if rr := postJSON(mux, context.Background(), "/"+key+"/trim", "198.51.100.1:3", trim); rr.Code != http.StatusTooManyRequests {
		t.Errorf("a trim from an address at its cap: status %v, want 429", rr.Code)
	}
	if got := rejections(kindClip, rejectInFlightCap) - clipCapped; got != 1 {
		t.Errorf("lt_clip_rejections_total{kind=\"clip\",reason=\"in_flight_cap\"} rose by %v, want 1", got)
	}
	if got := rejections(kindTrim, rejectInFlightCap) - trimCapped; got != 1 {
		t.Errorf("lt_clip_rejections_total{kind=\"trim\",reason=\"in_flight_cap\"} rose by %v, want 1", got)
	}

	// Other addresses still get in.
	for i := range 2 {
		go func() {
			results <- postJSON(mux, context.Background(), "/"+key+"/clip", fmt.Sprintf("198.51.100.%d:1", 10+i), clipBody("s1", 8, 9, "m4a"))
		}()
	}
	waitFor(t, 2*time.Second, "other addresses' clip to start", func() bool {
		return flightWaiters(app.clipLimits.flights, fmt.Sprintf("clip|%s|s1|8|9|.m4a", key)) == 2
	})

	close(release)
	for range 4 {
		if rr := <-results; rr.Code != http.StatusOK {
			t.Errorf("a clip under the cap: status %v body %q", rr.Code, rr.Body.String())
		}
	}
	if n := app.clipLimits.inFlight.size(); n != 0 {
		t.Errorf("%d addresses still counted after every request finished", n)
	}
}

// flightWaiters reports how many callers are waiting on the job for key.
func flightWaiters(g *flightGroup, key string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.calls[key]; ok {
		return c.waiters
	}
	return 0
}

// Identical concurrent requests share one job and get the same clip.
func TestIdenticalClipsShareOneJob(t *testing.T) {
	key := "test-clip-shared"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 3)

	var calls atomic.Int32
	release := make(chan struct{})
	app.Media = fakeProcessor{convert: blockingConvert(&calls, release)}

	jobKey := fmt.Sprintf("clip|%s|%s|%d|%d|%s", key, "s1", 0, 2, ".m4a")
	sharedBefore := testutil.ToFloat64(clipMetrics[kindClip].shared)
	results := make(chan *httptest.ResponseRecorder, 2)
	for i := range 2 {
		go func() {
			results <- postJSON(mux, context.Background(), "/"+key+"/clip", fmt.Sprintf("198.51.100.%d:1", i+1), clipBody("s1", 0, 2, "m4a"))
		}()
	}
	waitFor(t, 2*time.Second, "both requests to join one job", func() bool { return flightWaiters(app.clipLimits.flights, jobKey) == 2 })
	close(release)

	var ids []string
	for range 2 {
		rr := <-results
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %v body %q", rr.Code, rr.Body.String())
		}
		var resp map[string]string
		json.Unmarshal(rr.Body.Bytes(), &resp)
		ids = append(ids, resp["clip_id"])
	}
	if ids[0] == "" || ids[0] != ids[1] {
		t.Errorf("expected both requests to get the same clip, got %v", ids)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("expected one conversion for two identical requests, got %d", n)
	}
	if got := testutil.ToFloat64(clipMetrics[kindClip].shared) - sharedBefore; got != 1 {
		t.Errorf("lt_clip_jobs_shared_total{kind=\"clip\"} rose by %v, want 1 (the second request)", got)
	}
}

// A fault in a job several requests share is a 500 for each of them but is
// alerted on once.
func TestSharedClipFaultIsReportedOnce(t *testing.T) {
	key := "test-clip-shared-fault"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 3)

	release := make(chan struct{})
	app.Media = fakeProcessor{convert: func(in, out string) error {
		<-release
		return errors.New("ffmpeg exploded")
	}}

	h := MetricsMiddleware(mux)
	before := testutil.ToFloat64(metrics.Http500Errors)
	beforeAlerts := app.reported500.Load()
	jobKey := fmt.Sprintf("clip|%s|%s|%d|%d|%s", key, "s1", 0, 2, ".m4a")
	results := make(chan int, 2)
	for i := range 2 {
		go func() {
			results <- postJSON(h, context.Background(), "/"+key+"/clip", fmt.Sprintf("198.51.100.%d:1", i+1), clipBody("s1", 0, 2, "m4a")).Code
		}()
	}
	waitFor(t, 2*time.Second, "both requests to join one job", func() bool { return flightWaiters(app.clipLimits.flights, jobKey) == 2 })
	close(release)

	for range 2 {
		if code := <-results; code != http.StatusInternalServerError {
			t.Errorf("expected 500 for each caller, got %v", code)
		}
	}
	if got := app.reported500.Load() - beforeAlerts; got != 1 {
		t.Errorf("expected the shared fault to be alerted on once, got %v", got)
	}
	// lt_500_errors counts responses, and two callers got one each.
	if got := testutil.ToFloat64(metrics.Http500Errors) - before; got != 2 {
		t.Errorf("expected one 5xx response counted per caller, got %v", got)
	}
}

// A caller hanging up stops its job - ffmpeg included - and frees the slot,
// but only once nobody else is waiting on the same job.
func TestClipJobStopsWhenEveryCallerLeaves(t *testing.T) {
	key := "test-clip-cancel"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 3)

	started := make(chan struct{}, 2)
	stopped := make(chan error, 1)
	app.Media = fakeProcessor{ctxHook: func(ctx context.Context) error {
		started <- struct{}{}
		<-ctx.Done()
		stopped <- ctx.Err()
		return ctx.Err()
	}}

	jobKey := fmt.Sprintf("clip|%s|%s|%d|%d|%s", key, "s1", 0, 2, ".m4a")
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	done := make(chan struct{}, 2)
	for _, ctx := range []context.Context{ctxA, ctxB} {
		go func() {
			postJSON(mux, ctx, "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 0, 2, "m4a"))
			done <- struct{}{}
		}()
	}
	<-started
	waitFor(t, 2*time.Second, "both requests to join one job", func() bool { return flightWaiters(app.clipLimits.flights, jobKey) == 2 })

	// The request that started the job leaves; the other still wants it.
	cancelA()
	<-done
	select {
	case err := <-stopped:
		t.Fatalf("job stopped (%v) while a caller was still waiting", err)
	case <-time.After(100 * time.Millisecond):
	}

	cancelB()
	<-done
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("expected the job's context to be canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("job kept running after every caller left")
	}
	waitFor(t, 2*time.Second, "the slot to be released", func() bool { return app.clipLimits.slots.InFlight() == 0 })
	waitFor(t, 2*time.Second, "the scratch files to be removed", func() bool { return len(scratchEntries(t, app)) == 0 })
	waitClipJobsIdle(t, kindClip)
}

// The worker's media path is not subject to the clip limits.
func TestWorkerMediaIgnoresClipLimits(t *testing.T) {
	key := "test-media-not-throttled"
	app, mux := setupTestApp(t, []string{key})
	seedExampleData(t, app, key)
	app.Media = fakeProcessor{}
	// Every clip slot is taken while the worker uploads.
	app.clipLimits.slots = auth.NewGuard(1, time.Millisecond)
	app.clipLimits.slots.Do(context.Background(), func() {
		body := new(bytes.Buffer)
		writer := multipart.NewWriter(body)
		part, _ := writer.CreateFormFile("file", "1.raw")
		part.Write([]byte("raw media"))
		writer.Close()
		req := httptest.NewRequest("POST", "/"+key+"/media/stream-1/1", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		req.Header.Set("X-API-Key", app.ApiKey)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("expected worker media to go through, got %v body %q", rr.Code, rr.Body.String())
		}
	})
	if left := scratchEntries(t, app); len(left) != 0 {
		t.Errorf("worker media left scratch files behind: %v", left)
	}
}

func TestInitEmptiesScratchDir(t *testing.T) {
	key := "test-scratch-wipe"
	app, _ := setupTestApp(t, []string{key})

	// Leftovers from an interrupted job, next to things that must survive.
	os.MkdirAll(filepath.Join(app.ScratchDir, "merge_x_1"), 0755)
	os.WriteFile(filepath.Join(app.ScratchDir, "merge_x_1", "0_a.raw"), []byte("chunk"), 0644)
	os.WriteFile(filepath.Join(app.ScratchDir, "abc.raw"), []byte("merged"), 0644)
	keep := []string{
		filepath.Join(app.TempDir, "server.db"),
		filepath.Join(app.TempDir, "_logs", "server.log"),
		filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "raw", "f.raw"),
	}
	for _, p := range keep {
		os.MkdirAll(filepath.Dir(p), 0755)
		os.WriteFile(p, []byte("keep"), 0644)
	}

	if err := app.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	if left := scratchEntries(t, app); len(left) != 0 {
		t.Errorf("expected an empty scratch dir after Init, found %v", left)
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("Init removed %s: %v", p, err)
		}
	}
}

// Before ScratchDir, every scratch file went straight into TempDir, and an
// interrupted job - a Full VOD build cut off by a deploy left a whole stream's
// raw media - stayed there for good: nothing looks there any more. Init sweeps
// those leftovers once, and touches nothing else: not the database, the logs,
// a channel's media, or a channel whose name happens to look like one.
func TestInitSweepsLegacyScratch(t *testing.T) {
	const key = "test-legacy-sweep"
	app, _ := setupTestApp(t, []string{key, "merge_chan"})

	legacy := []string{
		filepath.Join(app.TempDir, "vod_s_1.raw"),
		filepath.Join(app.TempDir, "abc.m4a"),
		filepath.Join(app.TempDir, "Clip.MP4"),
		filepath.Join(app.TempDir, "merge_x_123", "0_a.raw"),
	}
	keep := []string{
		filepath.Join(app.TempDir, "server.db"),
		filepath.Join(app.TempDir, "server.db-wal"),
		filepath.Join(app.TempDir, "notes.txt"),
		filepath.Join(app.TempDir, "_logs", "server.log"),
		filepath.Join(app.Channels[key].BaseMediaFolder, "s1", "raw", "f.raw"),
		filepath.Join(app.Channels["merge_chan"].BaseMediaFolder, "s1", "raw", "f.raw"),
	}
	for _, p := range append(slices.Clone(legacy), keep...) {
		os.MkdirAll(filepath.Dir(p), 0755)
		os.WriteFile(p, []byte("data"), 0644)
	}

	if err := app.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	for _, p := range legacy {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("legacy scratch %s survived Init (err %v)", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(app.TempDir, "merge_x_123")); !os.IsNotExist(err) {
		t.Errorf("legacy merge directory survived Init (err %v)", err)
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("Init removed %s: %v", p, err)
		}
	}
}

// A channel whose media folder is the scratch directory would have its media
// wiped on every start, so Init refuses it.
func TestInitRefusesChannelNamedLikeScratch(t *testing.T) {
	st, err := store.Open(":memory:", config.DatabaseConfig{SkipWarmup: true})
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	cfg := config.Config{
		Credentials: config.Credentials{ApiKey: "k"},
		Channels:    []config.ChannelConfig{{Name: scratchDirName}},
		Storage:     config.StorageConfig{Type: "local"},
	}
	app, err := NewApp(cfg, st, t.TempDir(), "test-version", "test-build-time")
	if err != nil {
		t.Fatalf("failed to construct app: %v", err)
	}
	t.Cleanup(func() { app.Close() })

	media := filepath.Join(app.Channels[scratchDirName].BaseMediaFolder, "s1", "raw", "f.raw")
	os.MkdirAll(filepath.Dir(media), 0755)
	os.WriteFile(media, []byte("keep"), 0644)

	if err := app.Init(context.Background()); err == nil {
		t.Fatal("expected Init to refuse a channel named like the scratch directory")
	}
	if _, err := os.Stat(media); err != nil {
		t.Errorf("Init deleted the channel's media: %v", err)
	}
}

// The site is on another origin, so it can read only the response headers
// CORS exposes: the wait on a 429 or 503, and the marker on a timed-out job's
// 500.
func TestCorsExposesClipHeaders(t *testing.T) {
	rr := httptest.NewRecorder()
	CorsMiddleware(http.NotFoundHandler()).ServeHTTP(rr, httptest.NewRequest("GET", "/x/clip", nil))
	for _, name := range []string{"Retry-After", "X-Clip-Error"} {
		if !corsExposes(rr.Header(), name) {
			t.Errorf("expected %s to be exposed to cross-origin clients, got %q", name, rr.Header().Values("Access-Control-Expose-Headers"))
		}
	}
}
