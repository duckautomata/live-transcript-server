package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/model"
)

// fleet is a test app with two named workers on one channel, "regular-1" preferred,
// and a clock the test moves.
type fleet struct {
	t   *testing.T
	app *App
	mux *http.ServeMux
	now int64
}

const fleetURL = "https://www.youtube.com/watch?v=vid1"

func newFleet(t *testing.T) *fleet {
	f := &fleet{t: t, now: 5_000_000}
	f.app, f.mux = siteApp(t, "doki")
	f.app.unixNow = func() int64 { return f.now }
	f.app.serverStart = 0
	f.app.Channels["doki"].ConfigPreferredWorker = "regular-1"
	f.beat("regular-1", "", "doki")
	f.beat("cloud-1", "", "doki")
	return f
}

func (f *fleet) do(worker, method, path string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			f.t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, &buf)
	r.Header.Set("X-API-Key", f.app.ApiKey)
	if worker != "" {
		r.Header.Set("X-Worker-ID", worker)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r)
	return rec
}

func (f *fleet) want(rec *httptest.ResponseRecorder, code int, what string) {
	f.t.Helper()
	if rec.Code != code {
		f.t.Fatalf("%s: status = %d, want %d (%s)", what, rec.Code, code, strings.TrimSpace(rec.Body.String()))
	}
}

func (f *fleet) beat(worker, problem string, keys ...string) map[string]model.WorkerChannelStatus {
	f.t.Helper()
	rec := f.do(worker, "POST", "/status", map[string]any{"version": worker + "-1.0", "build_time": "b", "keys": keys, "problem": problem})
	f.want(rec, 200, "heartbeat")
	var resp model.WorkerStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		f.t.Fatal(err)
	}
	return resp.Channels
}

// tick moves the clock with both workers still reporting, then lets the
// server look at things.
func (f *fleet) tick(seconds int64) {
	f.t.Helper()
	f.now += seconds
	f.beat("regular-1", "", "doki")
	f.beat("cloud-1", "", "doki")
	f.app.updateAssignments()
}

func (f *fleet) goLive() {
	f.t.Helper()
	ctx := context.Background()
	if err := f.app.Store.UpsertIncomingStream(ctx, "doki", fleetURL, f.now); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.app.Store.ClaimDetection(ctx, model.DetectedBroadcast{
		Platform: "youtube", BroadcastID: "vid1", ChannelKey: "doki", URL: fleetURL, DetectedAt: f.now, Mechanism: "test"}); err != nil {
		f.t.Fatal(err)
	}
	f.app.updateAssignments()
}

func (f *fleet) holder() string {
	f.t.Helper()
	a, err := f.app.Store.GetAssignment(context.Background(), "doki")
	if err != nil {
		f.t.Fatal(err)
	}
	return a.WorkerID
}

func (f *fleet) activate(worker string) *httptest.ResponseRecorder {
	return f.do(worker, "POST", "/doki/activate?id=vid1&title=T&startTime=100&mediaType="+map[string]string{"regular-1": "audio"}[worker]+map[string]string{"cloud-1": "video"}[worker], nil)
}

func (f *fleet) line(worker string, id int) *httptest.ResponseRecorder {
	return f.do(worker, "POST", "/doki/line/vid1", map[string]any{"id": id, "timestamp": 1, "segments": []any{}})
}

func (f *fleet) incoming(worker string) (urls []string, assigned bool) {
	f.t.Helper()
	rec := f.do(worker, "GET", "/doki/incoming", nil)
	f.want(rec, 200, "incoming")
	var resp IncomingStreamsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		f.t.Fatal(err)
	}
	return resp.URLs, resp.Assigned != nil && *resp.Assigned
}

// The regular worker's GPU driver is broken: it activates the stream and never
// produces a line.
func TestFailover_WorkerActivatesButProducesNoLine(t *testing.T) {
	f := newFleet(t)
	f.goLive()
	f.want(f.activate("regular-1"), 200, "regular-1 activates")
	f.want(f.activate("cloud-1"), 423, "cloud-1 activates a stream that is regular-1's")

	f.tick(170)
	if got := f.holder(); got != "regular-1" {
		t.Fatalf("holder = %s before the time is up", got)
	}
	f.tick(20)
	if got := f.holder(); got != "cloud-1" {
		t.Fatalf("holder = %s, want cloud-1 once regular-1 ran out of time", got)
	}

	// regular-1 wakes up late: everything it sends is refused, and it cannot end
	// the stream cloud-1 is about to capture.
	f.want(f.line("regular-1", 0), 423, "late line")
	f.want(f.do("regular-1", "POST", "/doki/sync", map[string]any{"streamId": "vid1", "isLive": true, "transcript": []any{}}), 423, "late sync")
	f.want(f.do("regular-1", "POST", "/doki/deactivate?id=vid1", nil), 208, "late deactivate")
	f.want(f.do("regular-1", "DELETE", "/doki/incoming?url="+fleetURL, nil), 423, "late queue removal")

	f.want(f.activate("cloud-1"), 208, "cloud-1 activates")
	stream, _ := f.app.Store.GetStreamByID(context.Background(), "doki", "vid1")
	if !stream.IsLive || stream.MediaType != "video" {
		t.Errorf("stream = %+v, want it live with the backup's media type", stream)
	}
	f.want(f.line("cloud-1", 0), 200, "cloud-1's first line")

	// Now it is cloud-1's whatever happens.
	f.now += 3600
	f.beat("regular-1", "", "doki")
	f.app.updateAssignments()
	if got := f.holder(); got != "cloud-1" {
		t.Errorf("holder = %s an hour after cloud-1 went silent mid-stream, want cloud-1", got)
	}
	f.want(f.line("regular-1", 1), 423, "regular-1's line on cloud-1's stream")
	f.want(f.line("cloud-1", 1), 200, "cloud-1 resumes")

	workers, err := f.app.Store.GetStreamWorkers(context.Background(), "doki")
	if err != nil || workers["vid1"] != "cloud-1" {
		t.Errorf("stream workers = %v (%v)", workers, err)
	}
}

// cloud-1 gets the channel because regular-1 has not reported it yet, and
// captures a stream. Once it stops, live detection may not have seen the end
// yet. The channel is kept for it until then, and the view says so rather than
// repeat why cloud-1 was given the channel in the first place.
func TestChannelIsHeldUntilTheStreamHasEnded(t *testing.T) {
	ctx := context.Background()
	captured := func(t *testing.T) *fleet {
		f := newFleet(t)
		if err := f.app.Store.DeleteWorker(ctx, "regular-1"); err != nil {
			t.Fatal(err)
		}
		if v := f.view(); v.Current != "cloud-1" || v.Reason != assignMissing {
			t.Fatalf("view = %+v, want cloud-1 standing in", v)
		}
		f.goLive()
		f.want(f.activate("cloud-1"), 200, "activate")
		f.want(f.line("cloud-1", 0), 200, "line")
		f.tick(60)
		if v := f.view(); v.Phase != "captured" || v.Reason != assignCaptured {
			t.Fatalf("view = %+v, want it captured, whatever the reason was before", v)
		}
		f.want(f.do("cloud-1", "POST", "/doki/deactivate?id=vid1", nil), 200, "deactivate")
		f.want(f.do("cloud-1", "DELETE", "/doki/incoming?url="+fleetURL, nil), 204, "off the queue")
		f.tick(60)
		if v := f.view(); v.Phase != "held" || v.Current != "cloud-1" || v.Reason != assignCaptured {
			t.Fatalf("view = %+v, want it held for cloud-1", v)
		}
		return f
	}

	t.Run("the stream comes back", func(t *testing.T) {
		f := captured(t)
		f.want(f.activate("cloud-1"), 200, "activate again")
		if v := f.view(); v.Phase != "captured" || v.Current != "cloud-1" {
			t.Errorf("view = %+v, want cloud-1 to go on", v)
		}
	})
	t.Run("detection sees the end", func(t *testing.T) {
		f := captured(t)
		if _, err := f.app.Store.MarkDetectionEnded(ctx, "youtube", "vid1", f.now); err != nil {
			t.Fatal(err)
		}
		if v := f.view(); v.Phase != "idle" || v.Current != "regular-1" || v.Reason != assignPreferred {
			t.Errorf("view = %+v, want it back on regular-1", v)
		}
	})
	t.Run("another stream is detected", func(t *testing.T) {
		f := captured(t)
		url := "https://www.youtube.com/watch?v=vid2"
		if err := f.app.Store.UpsertIncomingStream(ctx, "doki", url, f.now); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.Store.ClaimDetection(ctx, model.DetectedBroadcast{
			Platform: "youtube", BroadcastID: "vid2", ChannelKey: "doki", URL: url, DetectedAt: f.now, Mechanism: "test"}); err != nil {
			t.Fatal(err)
		}
		if v := f.view(); v.Phase != "starting" || v.Current != "regular-1" {
			t.Errorf("view = %+v, want regular-1 to start it", v)
		}
	})
	t.Run("a stream is queued by hand", func(t *testing.T) {
		f := captured(t)
		f.want(adminReq(t, f.mux, "POST", "/doki/admin/incoming", "admin-doki", map[string]any{"url": "https://www.youtube.com/watch?v=vid3"}), 204, "queue")
		if urls, assigned := f.incoming("cloud-1"); !assigned || len(urls) != 1 {
			t.Errorf("cloud-1 sees %v assigned=%v, want the queued stream", urls, assigned)
		}
	})
}

// The cloud worker's cookies have expired: it cannot see the stream, decides it
// is offline and removes it from the queue. The backup must still get it.
func TestFailover_WorkerRemovesTheStreamFromTheQueue(t *testing.T) {
	f := newFleet(t)
	f.app.Channels["doki"].ConfigPreferredWorker = "cloud-1"
	f.tick(1)
	f.goLive()

	f.want(f.do("cloud-1", "DELETE", "/doki/incoming?url="+fleetURL, nil), 204, "cloud-1 gives up")
	if got := f.holder(); got != "regular-1" {
		t.Fatalf("holder = %s, want regular-1 at once", got)
	}
	if urls, assigned := f.incoming("regular-1"); !assigned || !slices.Equal(urls, []string{fleetURL}) {
		t.Errorf("regular-1 sees %v assigned=%v, want the stream", urls, assigned)
	}
	if urls, assigned := f.incoming("cloud-1"); assigned || len(urls) != 0 {
		t.Errorf("cloud-1 sees %v assigned=%v, want nothing", urls, assigned)
	}
	// With nobody left to try, giving up means what it says.
	f.want(f.do("regular-1", "DELETE", "/doki/incoming?url="+fleetURL, nil), 204, "regular-1 gives up")
	if queued, err := f.app.Store.GetIncomingStreams(context.Background(), "doki"); err != nil || len(queued) != 0 {
		t.Errorf("queue = %v (%v), want it empty", queued, err)
	}
}

// startFailed has a worker say it cannot start the stream, and returns whether
// the channel is still its own.
func (f *fleet) startFailed(worker string, temporary bool) bool {
	f.t.Helper()
	rec := f.do(worker, "POST", "/doki/start_failed", map[string]any{"reason": "it is\n broken", "temporary": temporary})
	f.want(rec, 200, "start_failed")
	var resp AssignmentResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		f.t.Fatal(err)
	}
	return resp.Assigned
}

func (f *fleet) view() ChannelWorkersView {
	f.t.Helper()
	v, err := f.app.channelWorkersView(context.Background(), f.app.Channels["doki"])
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *fleet) isLive() bool {
	f.t.Helper()
	stream, err := f.app.Store.GetRecentStream(context.Background(), "doki")
	if err != nil || stream == nil {
		f.t.Fatalf("stream = %v (%v)", stream, err)
	}
	return stream.IsLive
}

func TestFailover_WorkerSaysItCannotStart(t *testing.T) {
	f := newFleet(t)
	if !f.startFailed("regular-1", false) {
		t.Error("with nothing live, saying so must not cost the worker its channel")
	}
	f.goLive()
	if f.startFailed("regular-1", false) || f.holder() != "cloud-1" {
		t.Errorf("holder = %s, want cloud-1", f.holder())
	}
	if v := f.view(); len(v.Failed) != 1 || v.Failed[0].Detail != "it is broken" {
		t.Errorf("failed = %+v", v.Failed)
	}
}

// Every worker is broken: the stream is marked as offline and left alone, until
// an admin restarts it.
func TestFailover_EveryWorkerIsBroken(t *testing.T) {
	f := newFleet(t)
	broken := func(seconds int64) {
		f.now += seconds
		f.beat("regular-1", "transcription is failing", "doki")
		f.beat("cloud-1", "no cookies", "doki")
		f.app.updateAssignments()
	}
	f.goLive()
	f.want(f.activate("regular-1"), 200, "regular-1 activates")
	if f.startFailed("regular-1", false) || f.startFailed("cloud-1", false) {
		t.Fatal("a worker kept a stream it cannot start")
	}
	broken(5)
	if v := f.view(); v.Phase != "failed" || v.Current != "" || len(v.Failed) != 2 {
		t.Fatalf("view = %+v, want it failed", v)
	}
	if f.isLive() {
		t.Error("the stream is still live on the site")
	}
	check := func(when string) {
		t.Helper()
		for _, w := range []string{"regular-1", "cloud-1"} {
			if urls, assigned := f.incoming(w); assigned || len(urls) != 0 {
				t.Errorf("%s: %s sees %v assigned=%v, want nothing to do", when, w, urls, assigned)
			}
			f.want(f.activate(w), 423, when+": "+w+" activates")
			f.want(f.line(w, 0), 423, when+": "+w+"'s line")
		}
	}
	check("failed")
	broken(3600)
	check("an hour later")

	// Restart tries both again, whatever their heartbeats say.
	f.want(f.do("", "POST", "/doki/restart", nil), 204, "restart")
	if f.holder() != "regular-1" {
		t.Fatalf("holder = %q after a restart, want regular-1", f.holder())
	}
	if body := f.do("regular-1", "GET", "/doki/restart", nil).Body.String(); !strings.Contains(body, `"pending":true`) {
		t.Errorf("restart = %s, want regular-1 told", body)
	}
	f.want(f.do("regular-1", "DELETE", "/doki/restart", nil), 204, "ack")
	broken(5)
	f.want(f.activate("regular-1"), 200, "regular-1 activates again")
	if !f.isLive() {
		t.Error("the restarted stream is not live")
	}
	f.want(f.line("regular-1", 0), 200, "regular-1's first line")
	broken(60)
	if v := f.view(); v.Phase != "captured" || v.Current != "regular-1" {
		t.Errorf("view = %+v, want it captured by regular-1", v)
	}
	// Mid-stream, a restart leaves it where it is.
	f.want(f.do("", "POST", "/doki/restart", nil), 204, "restart mid-stream")
	if f.holder() != "regular-1" {
		t.Errorf("holder = %q after a restart mid-stream", f.holder())
	}
}

// Restart while nobody is there to act on it: the stream stays failed, and the
// first worker back starts it and gets the restart.
func TestFailover_RestartWithEveryWorkerOffline(t *testing.T) {
	f := newFleet(t)
	f.goLive()
	f.now += 1000
	f.app.updateAssignments()
	if v := f.view(); v.Phase != "failed" {
		t.Fatalf("view = %+v, want it failed", v)
	}
	f.want(f.do("", "POST", "/doki/restart", nil), 204, "restart")
	if v := f.view(); v.Phase != "failed" || v.Current != "" {
		t.Fatalf("view = %+v, want it still failed", v)
	}
	f.now += 60
	f.beat("cloud-1", "", "doki")
	if f.holder() != "cloud-1" {
		t.Fatalf("holder = %q, want the worker that is back", f.holder())
	}
	if body := f.do("cloud-1", "GET", "/doki/restart", nil).Body.String(); !strings.Contains(body, `"pending":true`) {
		t.Errorf("restart = %s, want cloud-1 told", body)
	}
	f.want(f.activate("cloud-1"), 200, "cloud-1 activates")
}

// Restart while a worker is trying: everyone gets a new turn, the preferred
// worker first.
func TestFailover_RestartWhileStarting(t *testing.T) {
	f := newFleet(t)
	f.goLive()
	f.startFailed("regular-1", false)
	f.want(f.activate("cloud-1"), 200, "cloud-1 activates")
	f.want(f.do("", "POST", "/doki/restart", nil), 204, "restart")
	if v := f.view(); v.Current != "regular-1" || v.Phase != "starting" || len(v.Failed) != 0 {
		t.Errorf("view = %+v, want it started over on regular-1", v)
	}
	f.want(f.line("cloud-1", 0), 423, "cloud-1's late line")
}

// With live detection off the queue is all there is, and the stream that failed
// is still in it. The worker that has the channel must not start it again.
func TestFailover_FailedStreamWithoutDetection(t *testing.T) {
	f := newFleet(t)
	if err := f.app.QueueIncomingStream(context.Background(), "doki", fleetURL); err != nil {
		t.Fatal(err)
	}
	f.want(f.activate("regular-1"), 200, "regular-1 activates")
	f.startFailed("regular-1", false)
	f.want(f.activate("cloud-1"), 208, "cloud-1 activates")
	f.startFailed("cloud-1", false)
	f.tick(5)
	f.tick(5)
	if f.isLive() {
		t.Fatal("the stream is still live on the site")
	}
	if v := f.view(); v.Phase != "idle" || v.Current != "regular-1" {
		t.Fatalf("view = %+v, want the channel ready for the next stream", v)
	}
	f.want(f.activate("regular-1"), 423, "the failed stream")
	f.want(f.do("regular-1", "POST", "/doki/activate?id=vid2&title=T&startTime=100&mediaType=audio", nil), 200, "the next stream")
}

// Something new in the queue is looked at even though nobody has the channel.
func TestFailover_QueueingWakesAFailedChannel(t *testing.T) {
	f := newFleet(t)
	f.goLive()
	f.startFailed("regular-1", false)
	f.startFailed("cloud-1", false)
	if f.holder() != "" {
		t.Fatalf("holder = %q, want nobody", f.holder())
	}
	rec := adminReq(t, f.mux, "POST", "/doki/admin/incoming", "admin-doki", map[string]any{"url": "https://www.twitch.tv/someone"})
	f.want(rec, 204, "queue another stream")
	if urls, assigned := f.incoming("regular-1"); !assigned || len(urls) != 2 {
		t.Errorf("regular-1 sees %v assigned=%v, want both streams", urls, assigned)
	}
}

// The cloud worker's transcription service is down and there is no backup. It
// has one more turn for the service to come back.
func TestFailover_TranscriptionServiceDown(t *testing.T) {
	for _, comesBack := range []bool{true, false} {
		t.Run(fmt.Sprintf("comes back: %v", comesBack), func(t *testing.T) {
			f := newFleet(t)
			wait := func(seconds int64) {
				f.now += seconds
				f.beat("regular-1", "CUDA driver is broken", "doki")
				f.beat("cloud-1", "", "doki")
				f.app.updateAssignments()
			}
			wait(1)
			f.goLive()
			f.want(f.activate("cloud-1"), 200, "cloud-1 activates")
			for range 3 {
				wait(50)
				if !f.startFailed("cloud-1", true) || !f.view().Waiting || !f.isLive() {
					t.Fatalf("holder = %q, want cloud-1 to go on", f.holder())
				}
			}
			if comesBack {
				f.want(f.line("cloud-1", 0), 200, "first line")
				if v := f.view(); v.Phase != "captured" {
					t.Errorf("view = %+v, want it captured", v)
				}
				return
			}
			wait(80) // 180 s after it first said so
			if f.startFailed("cloud-1", true) || f.view().Phase != "failed" || f.isLive() {
				t.Errorf("view = %+v live = %v, want it given up", f.view(), f.isLive())
			}
		})
	}
}

// A preferred worker that is known to be unable is not given the stream at all.
func TestFailover_ProblemReportedWhileIdle(t *testing.T) {
	f := newFleet(t)
	if got := f.beat("regular-1", "CUDA driver is broken", "doki"); got["doki"].Assigned {
		t.Error("regular-1 is still assigned after reporting a problem")
	}
	if got := f.beat("cloud-1", "", "doki"); !got["doki"].Assigned {
		t.Error("cloud-1 was not told it has the channel")
	}
	if got := f.beat("regular-1", "", "doki"); !got["doki"].Assigned {
		t.Error("regular-1 did not get the channel back once well")
	}
}

func TestFailover_SignedOutCookies(t *testing.T) {
	f := newFleet(t)
	send := func(state string) {
		f.want(f.do("regular-1", "POST", "/status", map[string]any{"version": "1", "keys": []string{"doki"}, "cookie_state": state}), 200, "heartbeat")
	}
	send(model.CookieStateRotated)
	if f.holder() != "cloud-1" {
		t.Errorf("holder = %s with regular-1's cookies signed out", f.holder())
	}
	// Restarted with a fresh jar: nothing is known until the next probe.
	f.now += 60
	send(model.CookieStateNA)
	if f.holder() != "regular-1" {
		t.Errorf("holder = %s, want regular-1 once it stops reporting a problem", f.holder())
	}
}

func TestEvents_AssignmentAndHandover(t *testing.T) {
	f := newFleet(t)
	f.goLive()
	poll := func(worker string, since int64) (int, WorkerEventsResponse) {
		rec := f.do(worker, "GET", fmt.Sprintf("/events?channels=doki&since=%d&wait=0", since), nil)
		var resp WorkerEventsResponse
		if rec.Code == 200 {
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, resp
	}
	f.now++ // the second all this happened in is over
	_, regular := poll("regular-1", 0)
	if !slices.Contains(regular.Events["doki"], "incoming") {
		t.Errorf("regular-1 events = %v, want incoming", regular.Events)
	}
	_, cloud := poll("cloud-1", 0)
	if slices.Contains(cloud.Events["doki"], "incoming") {
		t.Errorf("cloud-1 events = %v, want no incoming for regular-1's channel", cloud.Events)
	}
	// Edge-triggered: the same cursor reports nothing twice.
	for worker, cursor := range map[string]int64{"regular-1": regular.Cursor, "cloud-1": cloud.Cursor} {
		if code, resp := poll(worker, cursor); code != http.StatusNoContent {
			t.Errorf("%s: second poll = %d %v, want nothing new", worker, code, resp.Events)
		}
	}
	f.tick(100)
	f.tick(100) // regular-1 runs out of time
	if _, resp := poll("cloud-1", cloud.Cursor); !slices.Equal(resp.Events["doki"], []string{"assignment", "incoming"}) {
		t.Errorf("cloud-1 events after the handover = %v", resp.Events)
	}
	if _, resp := poll("regular-1", regular.Cursor); !slices.Equal(resp.Events["doki"], []string{"assignment"}) {
		t.Errorf("regular-1 events after the handover = %v", resp.Events)
	}
}

// Signals are timed in whole seconds, and all channels share one cursor. One
// posted right after another was reported must not be lost: the worker would
// only find the stream minutes later, on its own refresh of the queue.
func TestEvents_SignalsInTheSameSecondAreNotLost(t *testing.T) {
	f := newFleet(t)
	poll := func(since int64) WorkerEventsResponse {
		rec := f.do("regular-1", "GET", fmt.Sprintf("/events?channels=doki&since=%d&wait=0", since), nil)
		if rec.Code == http.StatusNoContent {
			return WorkerEventsResponse{Cursor: since}
		}
		f.want(rec, 200, "events")
		var resp WorkerEventsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	queue := func(url string) {
		if err := f.app.Store.UpsertIncomingStream(context.Background(), "doki", url, f.now); err != nil {
			t.Fatal(err)
		}
	}
	first := poll(0) // being given the channel, in this very second
	if !slices.Contains(first.Events["doki"], "assignment") {
		t.Fatalf("events = %v, want the assignment", first.Events)
	}
	queue("https://example.com/a")
	f.now++ // workers wait a second between polls
	second := poll(first.Cursor)
	if !slices.Contains(second.Events["doki"], "incoming") {
		t.Fatalf("events = %v, want the stream queued in the same second", second.Events)
	}
	if third := poll(second.Cursor); len(third.Events) != 0 {
		t.Errorf("events = %v, want none: everything was reported", third.Events)
	}
}

func TestRestartIsForTheAssignedWorker(t *testing.T) {
	f := newFleet(t)
	f.want(f.do("", "POST", "/doki/restart", nil), 204, "request restart")
	pending := func(worker string) bool {
		return strings.Contains(f.do(worker, "GET", "/doki/restart", nil).Body.String(), `"pending":true`)
	}
	if pending("cloud-1") || !pending("regular-1") {
		t.Errorf("pending: cloud-1=%v regular-1=%v, want only regular-1", pending("cloud-1"), pending("regular-1"))
	}
	f.want(f.do("cloud-1", "DELETE", "/doki/restart", nil), 423, "ack by the wrong worker")
	f.want(f.do("regular-1", "DELETE", "/doki/restart", nil), 204, "ack")
}

// Workers from before names: each keeps its own channels, with no overlap to
// sort out, exactly as before.
func TestUnnamedWorkersKeepTheirChannels(t *testing.T) {
	app, mux := setupTestApp(t, []string{"doki", "beri"})
	f := &fleet{t: t, app: app, mux: mux}
	f.beat("", "", "doki")
	f.beat("", "", "beri")
	for _, key := range []string{"doki", "beri"} {
		f.want(f.do("", "POST", "/"+key+"/activate?id=s1&title=T&startTime=1&mediaType=audio", nil), 200, key)
		f.want(f.do("", "POST", "/"+key+"/line/s1", map[string]any{"id": 0, "timestamp": 1, "segments": []any{}}), 200, key)
	}
}

// Unnamed workers share a name, so a heartbeat cannot withdraw a channel. One
// that none of them lists any more is dropped after a week.
func TestUnnamedWorkersStaleChannelIsDropped(t *testing.T) {
	f := newFleet(t)
	listed := func() bool {
		workers, err := f.app.Store.GetChannelWorkers(context.Background(), "doki")
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(workers, func(w model.Worker) bool { return w.ID == model.DefaultWorkerID })
	}
	f.beat("", "", "doki")
	f.now += 6 * 24 * 60 * 60
	f.beat("", "")
	f.tick(1)
	if err := f.app.checkWorkers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !listed() {
		t.Fatal("dropped after six days")
	}
	f.now += 2 * 24 * 60 * 60
	f.beat("", "")
	if err := f.app.checkWorkers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if listed() {
		t.Error("still listed after eight days without a mention")
	}
}

func TestWorkerNameIsChecked(t *testing.T) {
	f := newFleet(t)
	f.want(f.do("not a name", "GET", "/doki/incoming", nil), 400, "bad name")
	bad := config.Config{Channels: []config.ChannelConfig{{Name: "doki", PreferredWorker: "not a name"}}}
	if bad.Validate() == nil {
		t.Error("config with an impossible preferredWorker was accepted")
	}
}

// A worker that drops a channel from its config stops being a backup for it.
func TestHeartbeatWithdrawsChannels(t *testing.T) {
	f := newFleet(t)
	f.beat("regular-1", "")
	workers, err := f.app.Store.GetChannelWorkers(context.Background(), "doki")
	if err != nil || len(workers) != 1 || workers[0].ID != "cloud-1" {
		t.Errorf("workers = %+v (%v), want only cloud-1", workers, err)
	}
	f.app.updateAssignments()
	if f.holder() != "cloud-1" {
		t.Errorf("holder = %s", f.holder())
	}
}

func TestAdmin_PreferredWorker(t *testing.T) {
	f := newFleet(t)
	set := func(name any) (*httptest.ResponseRecorder, ChannelWorkersView) {
		rec := adminReq(t, f.mux, "PUT", "/doki/admin/worker", "admin-doki", map[string]any{"preferred": name})
		var v ChannelWorkersView
		if rec.Code == 200 {
			authDecode(t, rec, &v)
		}
		return rec, v
	}
	_, v := set("cloud-1")
	if v.Current != "cloud-1" || v.Preferred != "cloud-1" || !v.PreferredByAdmin || v.ConfigPreferred != "regular-1" || len(v.Workers) != 2 {
		t.Errorf("after choosing cloud-1: %+v", v)
	}
	if rec, _ := set("nobody"); rec.Code != 400 {
		t.Errorf("unknown worker: status = %d, want 400", rec.Code)
	}
	if _, v := set(""); v.Current != "regular-1" || v.PreferredByAdmin {
		t.Errorf("back to the config: %+v", v)
	}

	// While a stream is captured the choice waits for the next one.
	f.goLive()
	f.want(f.activate("regular-1"), 200, "activate")
	f.want(f.line("regular-1", 0), 200, "line")
	if _, v := set("cloud-1"); v.Current != "regular-1" || v.Phase != "captured" || v.Preferred != "cloud-1" {
		t.Errorf("mid-stream: %+v", v)
	}
	f.want(f.do("regular-1", "POST", "/doki/deactivate?id=vid1", nil), 200, "deactivate")
	if _, err := f.app.Store.MarkDetectionEnded(context.Background(), "youtube", "vid1", f.now); err != nil {
		t.Fatal(err)
	}
	f.app.updateAssignments()
	if f.holder() != "cloud-1" {
		t.Errorf("holder = %s after the stream, want cloud-1", f.holder())
	}
	// regular-1 finishing up afterwards is still allowed on its own stream.
	f.want(f.do("regular-1", "POST", "/doki/sync", map[string]any{"streamId": "vid1", "streamTitle": "T", "startTime": "1", "isLive": true, "mediaType": "audio",
		"transcript": []any{map[string]any{"id": 0, "timestamp": 1, "segments": []any{}}}}), 200, "final sync")
	if s, _ := f.app.Store.GetStreamByID(context.Background(), "doki", "vid1"); s.IsLive {
		t.Error("a late sync brought the finished stream back to life")
	}
	f.want(f.do("regular-1", "DELETE", "/doki/incoming?url="+fleetURL, nil), 204, "regular-1 clears its finished stream")
}

func TestSiteAdmin_Workers(t *testing.T) {
	f := newFleet(t)
	get := func() SiteWorkersResponse {
		rec := siteReq(t, f.mux, "GET", "/admin/workers", nil)
		f.want(rec, 200, "list")
		var resp SiteWorkersResponse
		authDecode(t, rec, &resp)
		return resp
	}
	if got := get(); len(got.Workers) != 2 || len(got.Channels) != 1 || got.Channels[0].Current != "regular-1" || got.StartTimeoutSeconds != 180 {
		t.Fatalf("list = %+v", got)
	}
	f.want(siteReq(t, f.mux, "POST", "/admin/workers/regular-1/pause", nil), 204, "pause")
	if got := get(); got.Workers[1].ID != "regular-1" || !got.Workers[1].Paused || got.Channels[0].Current != "cloud-1" {
		t.Errorf("after pausing regular-1: %+v", got)
	}
	f.want(siteReq(t, f.mux, "POST", "/admin/workers/regular-1/resume", nil), 204, "resume")
	if f.holder() != "regular-1" {
		t.Errorf("holder = %s after resuming", f.holder())
	}
	f.want(siteReq(t, f.mux, "PUT", "/admin/channels/doki/worker", map[string]string{"preferred": "cloud-1"}), 200, "prefer")
	if f.holder() != "cloud-1" {
		t.Errorf("holder = %s after preferring cloud-1", f.holder())
	}
	f.want(siteReq(t, f.mux, "POST", "/admin/workers/nobody/pause", nil), 404, "pause unknown")
	f.want(siteReq(t, f.mux, "PUT", "/admin/channels/nope/worker", map[string]string{"preferred": ""}), 404, "unknown channel")
	f.want(siteReq(t, f.mux, "DELETE", "/admin/workers/regular-1", nil), 409, "forget an online worker")
	f.now += 1000
	f.want(siteReq(t, f.mux, "DELETE", "/admin/workers/regular-1", nil), 204, "forget")
	if got := get(); len(got.Workers) != 1 || len(got.Channels[0].Workers) != 1 {
		t.Errorf("after forgetting regular-1: %+v", got)
	}
	f.want(adminReq(t, f.mux, "GET", "/admin/workers", "wrong", nil), 403, "wrong key")
}
