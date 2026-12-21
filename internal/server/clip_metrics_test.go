package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"live-transcript-server/internal/auth"
	"live-transcript-server/internal/metrics"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// rejections reads lt_clip_rejections_total for kind and reason.
func rejections(kind clipKind, reason clipRejection) float64 {
	return testutil.ToFloat64(clipMetrics[kind].rejected[reason])
}

// clipJobGauges reads lt_clip_jobs for kind: jobs waiting for a slot, and
// jobs running in one.
func clipJobGauges(kind clipKind) (waiting, running float64) {
	return testutil.ToFloat64(clipMetrics[kind].waiting), testutil.ToFloat64(clipMetrics[kind].running)
}

// waitClipJobsIdle waits for kind's lt_clip_jobs gauges to be back at zero. A
// job whose callers all left finishes on its own goroutine, after them.
func waitClipJobsIdle(t *testing.T, kind clipKind) {
	t.Helper()
	waitFor(t, 2*time.Second, "lt_clip_jobs back at zero", func() bool {
		waiting, running := clipJobGauges(kind)
		return waiting == 0 && running == 0
	})
}

// Every lt_clip_* series exists from startup, under the label values the
// dashboards and alerts use, and no others.
func TestClipMetricSeriesExistAtStartup(t *testing.T) {
	kinds := map[clipKind]string{kindClip: "clip", kindTrim: "trim"}
	reasons := map[clipRejection]string{rejectRateLimited: "rate_limited", rejectInFlightCap: "in_flight_cap", rejectBusy: "busy"}
	for kind, k := range kinds {
		m := clipMetrics[kind]
		if metrics.ClipJobs.WithLabelValues(k, "waiting") != m.waiting || metrics.ClipJobs.WithLabelValues(k, "running") != m.running {
			t.Errorf("%s jobs are not counted under state waiting/running", k)
		}
		if metrics.ClipJobsShared.WithLabelValues(k) != m.shared {
			t.Errorf("%s shared jobs are not counted under kind %q", k, k)
		}
		if metrics.ClipTimeouts.WithLabelValues(k) != m.timeouts {
			t.Errorf("%s timeouts are not counted under kind %q", k, k)
		}
		for r, reason := range reasons {
			if metrics.ClipRejections.WithLabelValues(k, reason) != m.rejected[r] {
				t.Errorf("%s rejections for %q are not counted under that reason", k, reason)
			}
		}
	}
	// A label value that did not match above would have made a series of
	// its own.
	for _, c := range []struct {
		name string
		got  int
		want int
	}{
		{"lt_clip_jobs", testutil.CollectAndCount(metrics.ClipJobs), len(kinds) * 2},
		{"lt_clip_jobs_shared_total", testutil.CollectAndCount(metrics.ClipJobsShared), len(kinds)},
		{"lt_clip_timeouts_total", testutil.CollectAndCount(metrics.ClipTimeouts), len(kinds)},
		{"lt_clip_rejections_total", testutil.CollectAndCount(metrics.ClipRejections), len(kinds) * len(reasons)},
	} {
		if c.got != c.want {
			t.Errorf("%s has %d series, want %d", c.name, c.got, c.want)
		}
	}
}

// lt_clip_jobs follows a job from waiting for a slot to running in one, and
// back to zero however it ends: finished, or given up while still waiting.
func TestClipJobGauges(t *testing.T) {
	key := "test-clip-gauges"
	app, mux := setupTestApp(t, []string{key})
	seedClipStream(t, app, key, "s1", "audio", 4)
	app.clipLimits.slots = auth.NewGuard(1, 5*time.Second)
	waitClipJobsIdle(t, kindClip)

	var calls atomic.Int32
	release := make(chan struct{})
	app.Media = fakeProcessor{convert: blockingConvert(&calls, release)}

	running := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		running <- postJSON(mux, context.Background(), "/"+key+"/clip", "198.51.100.1:1", clipBody("s1", 0, 1, "m4a"))
	}()
	waitFor(t, 2*time.Second, "the first clip to hold the slot", func() bool { return calls.Load() == 1 })

	// A second job, from another address, waits for the only slot.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		waiting <- postJSON(mux, ctx, "/"+key+"/clip", "198.51.100.2:1", clipBody("s1", 2, 3, "m4a"))
	}()
	waitFor(t, 2*time.Second, "one clip job running and one waiting", func() bool {
		w, r := clipJobGauges(kindClip)
		return w == 1 && r == 1
	})
	if w, r := clipJobGauges(kindTrim); w != 0 || r != 0 {
		t.Errorf("trim jobs read waiting %v running %v during clip jobs, want 0 and 0", w, r)
	}

	// Its only caller gives up: the job stops waiting.
	cancel()
	<-waiting
	waitFor(t, 2*time.Second, "the abandoned job to leave the waiting state", func() bool {
		w, r := clipJobGauges(kindClip)
		return w == 0 && r == 1
	})

	close(release)
	if rr := <-running; rr.Code != http.StatusOK {
		t.Fatalf("the running clip: status %v body %q", rr.Code, rr.Body.String())
	}
	// The job leaves the gauge before its result is delivered.
	if w, r := clipJobGauges(kindClip); w != 0 || r != 0 {
		t.Errorf("after the clip finished: waiting %v running %v, want 0 and 0", w, r)
	}
}
