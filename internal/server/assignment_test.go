package server

import (
	"cmp"
	"testing"

	"live-transcript-server/internal/model"
	"live-transcript-server/internal/store"
)

const testNow = int64(1_000_000)

func up(id string) model.Worker   { return model.Worker{ID: id, LastSeen: testNow - 20} }
func down(id string) model.Worker { return model.Worker{ID: id, LastSeen: testNow - 600} }

func with(w model.Worker, change func(*model.Worker)) model.Worker {
	change(&w)
	return w
}

// input is a channel preferring regular-1, with nothing live.
func input(workers ...model.Worker) assignInput {
	return assignInput{now: testNow, startTimeout: 180, preferred: "regular-1", workers: workers}
}

// waiting is a detected, queued stream nobody has captured.
func waiting(id string) liveBroadcast {
	return liveBroadcast{id: id, url: "https://x/" + id, queued: true}
}

// starting is a channel on worker whose turn to start stream "s" began ago
// seconds before testNow.
func starting(worker string, ago int64) model.Assignment {
	return model.Assignment{WorkerID: worker, AttemptKey: "s", AttemptStartedAt: testNow - ago, AttemptTurnAt: testNow - ago}
}

func TestDecide_Idle(t *testing.T) {
	paused := func(w *model.Worker) { w.Paused = true }
	broken := func(w *model.Worker) { w.Problem = "no GPU" }
	noPreference := input(up("regular-1"), up("cloud-1"))
	noPreference.preferred = ""
	mistyped := input(up("cloud-1"))

	for _, tc := range []struct {
		name       string
		in         assignInput
		current    string
		want, why  string
		keepsSince bool
	}{
		{name: "preferred when up", in: input(up("regular-1"), up("cloud-1")), want: "regular-1", why: assignPreferred},
		{name: "back to preferred", in: input(up("regular-1"), up("cloud-1")), current: "cloud-1", want: "regular-1", why: assignPreferred},
		{name: "backup when preferred is offline", in: input(down("regular-1"), up("cloud-1")), current: "regular-1", want: "cloud-1", why: assignOffline},
		{name: "backup when preferred is paused", in: input(with(up("regular-1"), paused), up("cloud-1")), current: "regular-1", want: "cloud-1", why: assignPaused},
		{name: "backup when preferred has a problem", in: input(with(up("regular-1"), broken), up("cloud-1")), current: "regular-1", want: "cloud-1", why: assignProblem},
		{name: "preferred not listing the channel", in: mistyped, want: "cloud-1", why: assignMissing},
		{name: "paused beats nobody", in: input(with(up("regular-1"), paused), down("cloud-1")), current: "cloud-1", want: "regular-1", why: assignPreferred},
		{name: "paused beats a problem", in: input(with(up("regular-1"), broken), with(up("cloud-1"), paused)), current: "regular-1", want: "cloud-1", why: assignProblem},
		{name: "stays put when all have a problem", in: input(with(up("regular-1"), broken), with(up("cloud-1"), broken)), current: "cloud-1", want: "cloud-1", why: assignProblem, keepsSince: true},
		{name: "stays put when all are offline", in: input(down("regular-1"), down("cloud-1")), current: "cloud-1", want: "cloud-1", why: assignOffline, keepsSince: true},
		{name: "stays put without a preference", in: noPreference, current: "cloud-1", want: "cloud-1", why: assignAvailable, keepsSince: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, phase, event := decideAssignment(tc.in, model.Assignment{WorkerID: tc.current, AssignedAt: 5}, noAction)
			if got.WorkerID != tc.want || got.Reason != tc.why || phase != phaseIdle {
				t.Errorf("got %s (%s) %s, want %s (%s) idle", got.WorkerID, got.Reason, phase, tc.want, tc.why)
			}
			if event != nil {
				t.Errorf("event = %v, want none while idle", event)
			}
			if kept := got.AssignedAt == 5; kept != tc.keepsSince {
				t.Errorf("AssignedAt = %d, kept = %v, want %v", got.AssignedAt, kept, tc.keepsSince)
			}
		})
	}
}

func TestDecide_NobodyHasReported(t *testing.T) {
	prev := model.Assignment{WorkerID: "default"}
	if got, _, _ := decideAssignment(input(), prev, noAction); got.WorkerID != "default" {
		t.Errorf("worker = %q, want it left alone", got.WorkerID)
	}
}

func TestDecide_StartingGivesTheWorkerItsTime(t *testing.T) {
	in := input(up("regular-1"), up("cloud-1"))
	in.live = []liveBroadcast{waiting("s")}

	got, phase, event := decideAssignment(in, model.Assignment{WorkerID: "regular-1"}, noAction)
	if got.WorkerID != "regular-1" || phase != phaseStarting || got.AttemptKey != "s" || got.AttemptTurnAt != testNow || event != nil {
		t.Fatalf("new stream: got %+v %s %v", got, phase, event)
	}
	if got, _, event := decideAssignment(in, starting("regular-1", 179), noAction); got.WorkerID != "regular-1" || event != nil {
		t.Errorf("one second early: worker = %s events = %v", got.WorkerID, event)
	}
	got, _, event = decideAssignment(in, starting("regular-1", 180), noAction)
	if got.WorkerID != "cloud-1" || got.Reason != assignNoLines || got.AttemptTurnAt != testNow {
		t.Errorf("time up: got %+v", got)
	}
	if event == nil || event.From != "regular-1" || event.To != "cloud-1" {
		t.Errorf("time up: events = %+v", event)
	}
}

func TestDecide_StartingSkipsAWorkerThatIsKnownToBeUnable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		regular model.Worker
		want    string
	}{
		{"offline", down("regular-1"), assignOffline},
		{"paused", with(up("regular-1"), func(w *model.Worker) { w.Paused = true }), assignPaused},
		{"problem", with(up("regular-1"), func(w *model.Worker) { w.Problem = "no GPU" }), assignProblem},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := input(tc.regular, up("cloud-1"))
			in.live = []liveBroadcast{waiting("s")}
			got, _, event := decideAssignment(in, starting("regular-1", 10), noAction)
			if got.WorkerID != "cloud-1" || got.Reason != tc.want || event == nil {
				t.Errorf("got %s (%s) event %v, want cloud-1 (%s)", got.WorkerID, got.Reason, event, tc.want)
			}
		})
	}
}

// A backup that is doing its job is not interrupted by the preferred worker
// coming back, even before the first line.
func TestDecide_StartingDoesNotReturnToPreferred(t *testing.T) {
	in := input(up("regular-1"), up("cloud-1"))
	in.live = []liveBroadcast{waiting("s")}
	if got, _, _ := decideAssignment(in, starting("cloud-1", 30), noAction); got.WorkerID != "cloud-1" {
		t.Errorf("worker = %s, want cloud-1", got.WorkerID)
	}
}

func broken(w *model.Worker) { w.Problem = "transcription is failing" }

func gaveUp(id string) model.StartFailure {
	return model.StartFailure{WorkerID: id, Reason: assignGaveUp}
}

func serviceDown(id string) model.StartFailure {
	return model.StartFailure{WorkerID: id, Reason: assignGaveUp, Temporary: true}
}

// liveInput is input with stream "s" waiting to be started.
func liveInput(workers ...model.Worker) assignInput {
	in := input(workers...)
	in.live = []liveBroadcast{waiting("s")}
	return in
}

// No worker is left: the stream fails, once, and nobody goes on trying it.
func TestDecide_NobodyLeftFailsTheStream(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     assignInput
		ago    int64
		failed []model.StartFailure
	}{
		{name: "both gave up", in: liveInput(up("regular-1"), up("cloud-1")), ago: 20, failed: []model.StartFailure{gaveUp("cloud-1"), gaveUp("regular-1")}},
		{name: "the last one ran out of time", in: liveInput(up("regular-1"), up("cloud-1")), ago: 180, failed: []model.StartFailure{gaveUp("cloud-1")}},
		{name: "the only one ran out of time", in: liveInput(up("regular-1")), ago: 180},
		{name: "all have a problem", in: liveInput(with(up("regular-1"), broken), with(up("cloud-1"), broken)), ago: 1},
		{name: "all are offline", in: liveInput(down("regular-1"), down("cloud-1")), ago: 1},
		{name: "one of each", in: liveInput(with(up("regular-1"), broken), down("cloud-1"), up("cloud-2")), ago: 1, failed: []model.StartFailure{gaveUp("cloud-2")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := starting("regular-1", tc.ago)
			a.AttemptFailed = tc.failed
			a, phase, event := decideAssignment(tc.in, a, noAction)
			if phase != phaseFailed || a.WorkerID != "" || !a.AttemptOver {
				t.Fatalf("got %+v %s, want it failed and on nobody", a, phase)
			}
			if event == nil || event.To != "" {
				t.Fatalf("event = %+v, want the operator told", event)
			}
			for range 3 {
				tc.in.now += 600
				for i := range tc.in.workers {
					tc.in.workers[i].LastSeen += 600
				}
				if a, phase, event = decideAssignment(tc.in, a, noAction); phase != phaseFailed || a.WorkerID != "" || event != nil {
					t.Fatalf("later: %q %s %+v, want it left alone", a.WorkerID, phase, event)
				}
			}
			// The next stream is unaffected.
			tc.in.live = []liveBroadcast{waiting("next")}
			tc.in.workers = []model.Worker{{ID: "regular-1", LastSeen: tc.in.now}}
			if a, phase, _ = decideAssignment(tc.in, a, noAction); a.WorkerID != "regular-1" || phase != phaseStarting || a.AttemptKey != "next" {
				t.Errorf("next stream: %+v %s", a, phase)
			}
		})
	}
}

// A second live stream on the channel still gets its chance.
func TestDecide_AnotherStreamBesideAFailedOne(t *testing.T) {
	in := liveInput(up("regular-1"))
	in.live = append(in.live, waiting("other"))
	a, _, event := decideAssignment(in, starting("regular-1", 180), noAction)
	if event == nil || !a.AttemptOver {
		t.Fatalf("got %+v, want the first one failed", a)
	}
	a, phase, _ := decideAssignment(in, a, noAction)
	if a.AttemptKey != "other" || a.WorkerID != "regular-1" || phase != phaseStarting {
		t.Fatalf("got %+v %s, want the other one started", a, phase)
	}
	a.AttemptTurnAt = testNow - 180
	a, _, _ = decideAssignment(in, a, noAction)
	if a, phase, _ = decideAssignment(in, a, noAction); phase != phaseFailed || a.AttemptKey != "other" {
		t.Errorf("got %+v %s, want it over, not back to the first", a, phase)
	}
}

func TestDecide_FailedStreamStartsAgain(t *testing.T) {
	failed := func() model.Assignment {
		a := model.Assignment{AttemptKey: "s", AttemptTurnAt: testNow - 900, AttemptOver: true, Reason: assignNobody}
		a.AttemptFailed = []model.StartFailure{gaveUp("regular-1"), gaveUp("cloud-1")}
		return a
	}
	bothBroken := liveInput(with(up("regular-1"), broken), with(up("cloud-1"), broken))

	t.Run("a worker recovers", func(t *testing.T) {
		a, phase, _ := decideAssignment(bothBroken, failed(), noAction)
		if phase != phaseFailed {
			t.Fatalf("phase = %s", phase)
		}
		a, phase, event := decideAssignment(liveInput(with(up("regular-1"), broken), up("cloud-1")), a, noAction)
		if a.WorkerID != "cloud-1" || phase != phaseStarting || a.AttemptTurnAt != testNow || event != nil {
			t.Errorf("got %+v %s %v, want cloud-1 with a full turn", a, phase, event)
		}
	})
	t.Run("a worker comes back online", func(t *testing.T) {
		a, _, _ := decideAssignment(liveInput(down("regular-1"), with(up("cloud-1"), broken)), failed(), noAction)
		if a, _, _ = decideAssignment(liveInput(up("regular-1"), with(up("cloud-1"), broken)), a, noAction); a.WorkerID != "regular-1" {
			t.Errorf("worker = %q, want regular-1", a.WorkerID)
		}
	})
	t.Run("nothing changed", func(t *testing.T) {
		if a, phase, _ := decideAssignment(liveInput(up("regular-1"), up("cloud-1")), failed(), noAction); phase != phaseFailed {
			t.Errorf("got %+v %s, want it left alone", a, phase)
		}
	})
	// The admin has fixed something, and no heartbeat says so yet.
	t.Run("an admin restarts it", func(t *testing.T) {
		a, phase, _ := decideAssignment(bothBroken, failed(), restarted)
		if a.WorkerID != "regular-1" || phase != phaseStarting || len(a.AttemptFailed) != 0 {
			t.Fatalf("got %+v %s, want regular-1 tried whatever it reports", a, phase)
		}
		if a, _, event := decideAssignment(bothBroken, a, noAction); a.WorkerID != "regular-1" || event != nil {
			t.Fatalf("got %+v %v, want it left to try", a, event)
		}
		a.AttemptFailed = []model.StartFailure{gaveUp("regular-1")}
		if a, _, _ = decideAssignment(bothBroken, a, noAction); a.WorkerID != "cloud-1" {
			t.Fatalf("worker = %q, want the other one tried too", a.WorkerID)
		}
		a.AttemptFailed = append(a.AttemptFailed, gaveUp("cloud-1"))
		if _, phase, event := decideAssignment(bothBroken, a, noAction); phase != phaseFailed || event == nil {
			t.Errorf("phase = %s event = %v, want it failed again, and said so", phase, event)
		}
	})
}

// The one failure that may pass by itself: a cloud worker's transcription
// service is down.
func TestDecide_TranscriptionServiceDown(t *testing.T) {
	onCloud := func(workers ...model.Worker) (assignInput, model.Assignment) {
		in := liveInput(workers...)
		in.preferred = "cloud-1"
		a := starting("cloud-1", 20)
		a.AttemptFailed = []model.StartFailure{serviceDown("cloud-1")}
		return in, a
	}

	t.Run("another worker takes it", func(t *testing.T) {
		in, a := onCloud(up("regular-1"), up("cloud-1"))
		if a, _, event := decideAssignment(in, a, noAction); a.WorkerID != "regular-1" || event == nil {
			t.Errorf("got %+v %v, want regular-1", a, event)
		}
	})
	t.Run("nobody else can", func(t *testing.T) {
		in, a := onCloud(with(up("regular-1"), broken), up("cloud-1"))
		a, phase, event := decideAssignment(in, a, noAction)
		if a.WorkerID != "cloud-1" || phase != phaseStarting || a.AttemptTurnAt != testNow || event != nil {
			t.Fatalf("got %+v %s %v, want it to have a full turn to come back", a, phase, event)
		}
		a.AttemptTurnAt = testNow - 179
		if a, _, _ = decideAssignment(in, a, noAction); a.WorkerID != "cloud-1" {
			t.Fatalf("worker = %q before the time is up", a.WorkerID)
		}
		a.AttemptTurnAt = testNow - 180
		if a, phase, event = decideAssignment(in, a, noAction); phase != phaseFailed || a.WorkerID != "" || event == nil {
			t.Errorf("got %+v %s %v, want it failed once the time is up", a, phase, event)
		}
	})
	t.Run("another worker recovers in the meantime", func(t *testing.T) {
		in, a := onCloud(with(up("regular-1"), broken), up("cloud-1"))
		a, _, _ = decideAssignment(in, a, noAction)
		in.workers = []model.Worker{up("cloud-1"), up("regular-1")}
		if a, _, _ = decideAssignment(in, a, noAction); a.WorkerID != "regular-1" {
			t.Errorf("worker = %q, want regular-1", a.WorkerID)
		}
	})
	t.Run("the other worker turns out to be broken", func(t *testing.T) {
		in, a := onCloud(up("regular-1"), up("cloud-1"))
		a, _, _ = decideAssignment(in, a, noAction)
		a.AttemptFailed = append(a.AttemptFailed, gaveUp("regular-1"))
		a, phase, _ := decideAssignment(in, a, noAction)
		if a.WorkerID != "cloud-1" || phase != phaseStarting {
			t.Fatalf("got %+v %s, want cloud-1 to see if it is back", a, phase)
		}
		a.AttemptTurnAt = testNow - 180
		if _, phase, _ = decideAssignment(in, a, noAction); phase != phaseFailed {
			t.Errorf("phase = %s, want one wait only", phase)
		}
	})
}

// The heart of it: once a worker has a stream's first line, nothing moves it.
func TestDecide_CapturedNeverMoves(t *testing.T) {
	captured := func(workers ...model.Worker) assignInput {
		in := input(workers...)
		in.current = &model.Stream{StreamID: "s", IsLive: true}
		in.capture = store.StreamCapture{Exists: true, WorkerID: "cloud-1", HasLines: true}
		return in
	}
	detected := captured(up("regular-1"), down("cloud-1"))
	detected.live = []liveBroadcast{{id: "s", queued: true, capture: detected.capture}}
	longGone := detected
	longGone.workers = []model.Worker{up("regular-1"), with(down("cloud-1"), func(w *model.Worker) { w.LastSeen = testNow - 5*3600 })}
	dropped := detected // its worker lost the connection and deactivated it
	dropped.current = &model.Stream{StreamID: "s", IsLive: false}

	for _, tc := range []struct {
		name   string
		in     assignInput
		action adminAction
		phase  assignPhase // phaseCaptured if empty
	}{
		{name: "preferred is up", in: captured(up("regular-1"), up("cloud-1"))},
		{name: "paused", in: captured(up("regular-1"), with(up("cloud-1"), func(w *model.Worker) { w.Paused = true }))},
		{name: "admin picks another", in: captured(up("regular-1"), up("cloud-1")), action: choseWorker},
		{name: "offline", in: captured(up("regular-1"), down("cloud-1"))},
		{name: "offline and still live", in: detected},
		{name: "offline for hours and still live", in: longGone},
		{name: "deactivated but still live", in: dropped, phase: phaseHeld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, phase, event := decideAssignment(tc.in, model.Assignment{WorkerID: "cloud-1"}, tc.action)
			want := cmp.Or(tc.phase, phaseCaptured)
			if got.WorkerID != "cloud-1" || got.Reason != assignCaptured || phase != want || event != nil {
				t.Errorf("got %s (%s) %s %v, want cloud-1 %s", got.WorkerID, got.Reason, phase, event, want)
			}
		})
	}
}

// A dead worker's last stream must not hold the channel's next one hostage.
func TestDecide_CapturedLetsGo(t *testing.T) {
	base := input(up("regular-1"), down("cloud-1"))
	base.current = &model.Stream{StreamID: "s", IsLive: true}
	base.capture = store.StreamCapture{Exists: true, WorkerID: "cloud-1", HasLines: true}

	over := base
	over.currentOver = true
	another := base
	another.live = []liveBroadcast{waiting("next")}
	unknown := base
	unknown.workers = []model.Worker{up("regular-1"), with(up("cloud-1"), func(w *model.Worker) { w.LastSeen = testNow - lockReleaseSeconds })}
	forgotten := base
	forgotten.workers = []model.Worker{up("regular-1")}

	for name, in := range map[string]assignInput{"stream is over": over, "another stream is live": another, "offline too long to tell": unknown, "worker was forgotten": forgotten} {
		t.Run(name, func(t *testing.T) {
			if got, _, _ := decideAssignment(in, model.Assignment{WorkerID: "cloud-1"}, noAction); got.WorkerID != "regular-1" {
				t.Errorf("worker = %s, want regular-1", got.WorkerID)
			}
		})
	}
}

func TestDecide_AdminChoiceAppliesBeforeTheFirstLine(t *testing.T) {
	in := input(up("regular-1"), up("cloud-1"))
	in.live = []liveBroadcast{waiting("s")}
	in.preferred = "cloud-1"
	prev := starting("regular-1", 100)
	prev.AttemptFailed = []model.StartFailure{{WorkerID: "cloud-1"}}
	got, _, _ := decideAssignment(in, prev, choseWorker)
	if got.WorkerID != "cloud-1" || got.AttemptTurnAt != testNow || len(got.AttemptFailed) != 0 {
		t.Errorf("got %+v, want cloud-1 with a full turn", got)
	}
}

// Not asked to capture it (members-only, stopped by an admin): nobody fails.
func TestDecide_LiveButNotQueuedIsIdle(t *testing.T) {
	in := input(up("regular-1"), up("cloud-1"))
	b := waiting("s")
	b.queued = false
	in.live = []liveBroadcast{b}
	if _, phase, _ := decideAssignment(in, starting("regular-1", 999), noAction); phase != phaseIdle {
		t.Errorf("phase = %s, want idle", phase)
	}
}

// Without live detection only a worker's activate says a stream is live, and
// one that died since cannot take it back. Marking it as offline does.
func TestDecide_ActivatedStreamFails(t *testing.T) {
	in := input(up("regular-1"))
	in.current = &model.Stream{StreamID: "s", IsLive: true}
	in.capture = store.StreamCapture{Exists: true}
	a, phase, event := decideAssignment(in, starting("regular-1", 180), noAction)
	if phase != phaseFailed || event == nil {
		t.Fatalf("got %+v %s, want it failed", a, phase)
	}
	in.current = &model.Stream{StreamID: "s"}
	in.now += 100_000
	in.workers[0].LastSeen = in.now
	a, phase, _ = decideAssignment(in, a, noAction)
	if phase != phaseIdle || a.WorkerID != "regular-1" || !a.AttemptOver || a.AttemptKey != "s" {
		t.Errorf("got %+v %s, want the channel ready for the next stream, and this one remembered", a, phase)
	}
}

// A capture that dies within seconds is deactivated and retried every minute.
// Without live detection the stream is not live in between, which must not
// start the worker's time over with every retry.
func TestDecide_RetriesShareOneClock(t *testing.T) {
	live := input(up("regular-1"), up("cloud-1"))
	live.current = &model.Stream{StreamID: "s", IsLive: true}
	live.capture = store.StreamCapture{Exists: true}
	died := input(up("regular-1"), up("cloud-1"))
	died.current = &model.Stream{StreamID: "s"}
	died.capture = store.StreamCapture{Exists: true}

	a := starting("regular-1", 0)
	for _, ago := range []int64{60, 120} {
		a.AttemptTurnAt = testNow - ago
		var phase assignPhase
		if a, phase, _ = decideAssignment(died, a, noAction); phase != phaseIdle || a.WorkerID != "regular-1" {
			t.Fatalf("between retries: %s on %s, want idle on regular-1", phase, a.WorkerID)
		}
		if a, _, _ = decideAssignment(live, a, noAction); a.WorkerID != "regular-1" || a.AttemptTurnAt != testNow-ago {
			t.Fatalf("retry after %d s: on %s since %d, want regular-1 on its old clock", ago, a.WorkerID, a.AttemptTurnAt)
		}
	}
	a.AttemptTurnAt = testNow - 180
	a, _, _ = decideAssignment(died, a, noAction)
	if a, _, _ = decideAssignment(live, a, noAction); a.WorkerID != "cloud-1" {
		t.Errorf("worker = %s, want a failover once the time is up", a.WorkerID)
	}

	a.AttemptTurnAt = testNow - 360
	if a, _, _ = decideAssignment(died, a, noAction); a.AttemptKey != "" || len(a.AttemptFailed) != 0 {
		t.Errorf("attempt = %+v, want it forgotten once nothing came of it", a)
	}
}

func TestDecide_ServerRestartResetsClocks(t *testing.T) {
	in := input(down("regular-1"), up("cloud-1"))
	in.serverStart = testNow - 10
	in.live = []liveBroadcast{waiting("s")}
	got, _, event := decideAssignment(in, starting("regular-1", 400), noAction)
	if got.WorkerID != "regular-1" || event != nil {
		t.Errorf("worker = %s events = %v: nobody could report or post while the server was down", got.WorkerID, event)
	}
}
