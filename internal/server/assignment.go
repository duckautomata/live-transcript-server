package server

import (
	"slices"
	"strings"

	"live-transcript-server/internal/livedetect"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/store"
)

// Several workers can offer to run the same channel; this file decides which
// one of them does. The rules:
//
//   - A worker that is offline or reports a problem is skipped.
//   - While nothing is live, the channel is on its preferred worker, and on a
//     backup while that one is skipped.
//   - Once a stream is live, the worker the channel is on has a limited time to
//     produce its first line. If it is skipped by then, says that it cannot
//     start the stream, or lets the time run out, the next worker gets a turn.
//   - When no worker is left, the stream has failed: it is marked as offline,
//     the operator is told, and nobody works on it any more. It starts again
//     when a worker recovers or comes online, or when an admin restarts it.
//   - The one failure that may pass by itself is a worker's transcription
//     service being down. If nobody else can take the stream, that worker gets
//     one more turn to see whether the service comes back.
//   - The first line settles it. That worker has the stream until it ends,
//     whatever happens to it in the meantime: another worker would have to
//     start the transcript again from nothing.
//
// So a stream never changes hands once it has a transcript, and there is never
// one to hand over. Everything else a worker writes is refused unless the
// channel, or the stream, is its own (see checkWorker in worker_access.go), so
// two workers that both believe they have a channel still cannot mix.
//
// decideAssignment holds the rules and touches nothing; assignment_apply.go
// feeds it and acts on what it says.

const (
	// workerOnlineWindow is how recently a worker must have sent a heartbeat
	// to be given a channel. Both workers send one a minute, so this allows
	// one to go missing.
	workerOnlineWindow = 150
	// lockReleaseSeconds is how long the worker that owns a live stream may be
	// offline before the channel stops waiting for it, when nothing else says
	// whether the stream is still going. The stream stays its own; only the
	// channel's next stream is let go.
	lockReleaseSeconds = 30 * 60
	// downtimeGrace bounds how old a heartbeat may be for a worker to be taken
	// as up when this server starts. See assignInput.online.
	downtimeGrace = 24 * 60 * 60
)

// Why a worker has a channel, or why it lost one.
const (
	assignPreferred = "preferred" // it is the preferred worker
	assignAvailable = "available" // no preferred worker is set
	assignMissing   = "missing"   // the preferred worker does not list the channel
	assignOffline   = "offline"   // the other worker is offline
	assignPaused    = "paused"    // the other worker is paused
	assignProblem   = "problem"   // the other worker reported a problem
	assignNoLines   = "no_lines"  // the other worker ran out of time
	assignGaveUp    = "gave_up"   // the other worker said it cannot start the stream
	assignCaptured  = "captured"  // it produced the live stream's first line
	assignNobody    = "nobody"    // no worker could start the live stream
)

// assignPhase is what a channel is doing, as far as assignment goes.
type assignPhase string

const (
	phaseIdle     assignPhase = "idle"     // nothing to start
	phaseStarting assignPhase = "starting" // live, and no line yet
	phaseCaptured assignPhase = "captured" // live, and a worker's own
	phaseHeld     assignPhase = "held"     // nothing captured, but a worker's last stream may come back
	phaseFailed   assignPhase = "failed"   // live, and no worker could start it
)

// adminAction is what an admin just did that a decision has to take up.
type adminAction int

const (
	noAction adminAction = iota
	// choseWorker is a new preferred worker: a stream with no line yet goes to
	// the best worker at once rather than staying with the one trying.
	choseWorker
	// restarted is a restart: a stream with no line yet starts over, and every
	// worker that is up is tried, also those that report a problem. The admin
	// may have just fixed it.
	restarted
)

// liveBroadcast is a broadcast live detection says is live now.
type liveBroadcast struct {
	id  string
	url string
	// queued is whether a worker is being asked to capture it. One that is not
	// (members-only, or stopped by an admin) is nobody's to start.
	queued  bool
	capture store.StreamCapture
}

// assignInput is everything a decision depends on.
type assignInput struct {
	now int64
	// serverStart is when this server started. No worker could reach it
	// before then, so no worker's clock runs from earlier.
	serverStart  int64
	startTimeout int64
	preferred    string
	workers      []model.Worker // those listing the channel, by name
	live         []liveBroadcast
	current      *model.Stream // the most recent stream, live or not
	capture      store.StreamCapture
	// currentOver is live detection saying the current stream has ended, which
	// a worker that died during it never could.
	currentOver bool
}

// startEvent is something the operator should hear about: a stream moved to
// another worker, or (To empty) no worker could start it.
type startEvent struct {
	From   string
	To     string
	Reason string
	Detail string // the worker's own account, when it gave one
	Key    string
}

func (in *assignInput) worker(id string) *model.Worker {
	for i := range in.workers {
		if in.workers[i].ID == id {
			return &in.workers[i]
		}
	}
	return nil
}

// online reports whether w is up. Just after a restart every heartbeat is as
// old as the downtime, so a worker heard from in the last day counts from the
// restart: it gets the usual window to report before its channels move.
func (in *assignInput) online(w *model.Worker) bool {
	if w == nil {
		return false
	}
	seen := w.LastSeen
	if in.serverStart > seen && in.serverStart-seen < downtimeGrace {
		seen = in.serverStart
	}
	return in.now-seen < workerOnlineWindow
}

// usable reports whether w can be given a stream. forced is an admin having
// restarted the stream: a problem w reported before then does not count.
func (in *assignInput) usable(w *model.Worker, forced bool) bool {
	return in.online(w) && (w.Problem == "" || forced)
}

// best returns the worker to use, or "" when none is left: the preferred one,
// then current (so a channel does not move for no reason), then by name. One
// with a problem comes after those, and a paused one last: an admin would
// rather it were left alone, but it is still better than no worker.
func (in *assignInput) best(current string, exclude []model.StartFailure, forced bool) string {
	best, bestScore := "", 0
	for i := range in.workers {
		w := &in.workers[i]
		if !in.usable(w, forced) || failureOf(exclude, w.ID) != nil {
			continue
		}
		score := 0
		if w.Paused {
			score += 8
		}
		if w.Problem != "" {
			score += 4
		}
		if w.ID != in.preferred {
			score += 2
		}
		if w.ID != current {
			score++
		}
		if best == "" || score < bestScore {
			best, bestScore = w.ID, score
		}
	}
	return best
}

// untried returns the best worker that has not failed on the stream yet.
func (in *assignInput) untried(a *model.Assignment) string {
	return in.best("", a.AttemptFailed, a.AttemptForced)
}

// waitFor returns the worker to wait for once everyone has failed: one whose
// transcription service is down, which may pass.
func (in *assignInput) waitFor(a *model.Assignment) string {
	lasting := slices.DeleteFunc(slices.Clone(a.AttemptFailed), func(f model.StartFailure) bool { return f.Temporary })
	return in.best(a.WorkerID, lasting, a.AttemptForced)
}

// failureOf returns the worker's entry in list, or nil.
func failureOf(list []model.StartFailure, id string) *model.StartFailure {
	for i := range list {
		if list[i].WorkerID == id {
			return &list[i]
		}
	}
	return nil
}

// recovered drops the failures of workers that were offline or had a problem
// since and are well again, so that they get another turn.
func (in *assignInput) recovered(a *model.Assignment) {
	for i := range a.AttemptFailed {
		f := &a.AttemptFailed[i]
		f.Down = f.Down || !in.usable(in.worker(f.WorkerID), false)
	}
	a.AttemptFailed = slices.DeleteFunc(a.AttemptFailed, func(f model.StartFailure) bool {
		return f.Down && in.usable(in.worker(f.WorkerID), false)
	})
}

// idleReason explains why id has an idle channel.
func (in *assignInput) idleReason(id string) string {
	if in.preferred == "" {
		return assignAvailable
	}
	if id == in.preferred {
		return assignPreferred
	}
	p := in.worker(in.preferred)
	switch {
	case p == nil:
		return assignMissing
	case !in.online(p):
		return assignOffline
	case p.Paused:
		return assignPaused
	default:
		return assignProblem
	}
}

// startable lists what is live, wanted and has no line yet.
func (in *assignInput) startable() (keys []string) {
	for _, b := range in.live {
		if b.queued && b.capture.WorkerID == "" && !b.capture.HasLines {
			keys = append(keys, b.id)
		}
	}
	if in.current != nil && in.current.IsLive && !in.currentOver &&
		in.capture.WorkerID == "" && !in.capture.HasLines && !slices.Contains(keys, in.current.StreamID) {
		keys = append(keys, in.current.StreamID)
	}
	return keys
}

// capturedBy returns the worker whose stream is live, or "" when the channel
// is free. The phase is phaseHeld when that worker has stopped capturing it.
// waiting is whether another live stream is waiting to be started.
func (in *assignInput) capturedBy(prev string, waiting bool) (string, assignPhase) {
	if in.current != nil && in.current.IsLive {
		owner := in.capture.WorkerID
		if owner == "" && in.capture.HasLines && !in.currentOver && in.online(in.worker(prev)) {
			// Captured by a worker without a name, so it is whoever has had
			// the channel all along.
			return prev, phaseCaptured
		}
		if owner != "" {
			w := in.worker(owner)
			if in.online(w) {
				return owner, phaseCaptured
			}
			// Its worker is down. The stream is still its own to come back
			// to, unless it is over or there is something else to capture.
			if w == nil || in.currentOver || waiting {
				return "", phaseIdle
			}
			detectedLive := slices.ContainsFunc(in.live, func(b liveBroadcast) bool { return b.id == in.current.StreamID })
			if detectedLive || in.now-w.LastSeen < lockReleaseSeconds {
				return owner, phaseCaptured
			}
			return "", phaseIdle
		}
	}
	// The worker has deactivated its stream but live detection has not seen the
	// broadcast end: it may be a dropped connection that it will pick up again.
	if !waiting {
		for _, b := range in.live {
			if b.capture.WorkerID != "" && in.worker(b.capture.WorkerID) != nil {
				return b.capture.WorkerID, phaseHeld
			}
		}
	}
	return "", phaseIdle
}

// decideAssignment works out which worker should have the channel. The event is
// nil unless the operator should hear of it.
func decideAssignment(in assignInput, prev model.Assignment, action adminAction) (model.Assignment, assignPhase, *startEvent) {
	next := prev
	next.AttemptFailed = slices.Clone(prev.AttemptFailed)
	if len(in.workers) == 0 {
		return next, phaseIdle, nil
	}
	assign := func(id, reason string) {
		if next.WorkerID != id {
			next.WorkerID = id
			next.AssignedAt = in.now
		}
		next.Reason = reason
	}

	keys := in.startable()
	if owner, phase := in.capturedBy(prev.WorkerID, len(keys) > 0); owner != "" {
		clearAttempt(&next)
		// Also when it had the channel already: why it was given it (the
		// preferred worker was offline, say) may no longer be true.
		assign(owner, assignCaptured)
		return next, phase, nil
	}

	in.recovered(&next)
	startOver := action != noAction && next.AttemptKey != ""
	if startOver {
		next.AttemptFailed = nil
		next.AttemptWaited = false
		next.AttemptForced = action == restarted
	}
	if next.AttemptOver && (startOver || in.untried(&next) != "") {
		next.AttemptOver = false
		startOver = true
	}
	if startOver {
		next.AttemptTurnAt = in.now
	}

	if len(keys) == 0 {
		// A capture that dies at once is deactivated and activated again a
		// minute later. Remember it for a while, so that each retry carries on
		// with the same clock instead of getting a new one. A stream that
		// failed is remembered until the next one.
		if !next.AttemptOver && in.now-next.AttemptTurnAt >= 2*in.startTimeout {
			clearAttempt(&next)
		}
		id := in.best(next.WorkerID, nil, false)
		if id == "" {
			// Nobody can take it. Keep the channel where it is rather than
			// move it to another worker that cannot take it either.
			id = next.WorkerID
			if in.worker(id) == nil {
				id = in.workers[0].ID
				if in.worker(in.preferred) != nil {
					id = in.preferred
				}
			}
		}
		assign(id, in.idleReason(id))
		return next, phaseIdle, nil
	}

	at := slices.Index(keys, next.AttemptKey)
	if at >= 0 && next.AttemptOver {
		// This one failed. Another may be live beside it.
		keys = keys[at+1:]
		if len(keys) == 0 {
			assign("", assignNobody)
			return next, phaseFailed, nil
		}
		at = -1
	}
	if at < 0 {
		clearAttempt(&next)
		next.AttemptKey = keys[0]
		next.AttemptStartedAt = in.now
		next.AttemptTurnAt = in.now
		next.AttemptForced = action == restarted
		startOver = true
	}
	if startOver {
		if id := in.untried(&next); id != "" {
			assign(id, in.idleReason(id))
			return next, phaseStarting, nil
		}
	}

	reason, detail := in.turnOver(&next)
	if reason == "" {
		return next, phaseStarting, nil
	}
	if reason == assignNoLines {
		if f := failureOf(next.AttemptFailed, next.WorkerID); f != nil {
			f.Temporary = false
		} else {
			next.AttemptFailed = append(next.AttemptFailed, model.StartFailure{WorkerID: next.WorkerID, Reason: reason, At: in.now})
		}
	}
	event := &startEvent{From: next.WorkerID, Reason: reason, Detail: detail, Key: next.AttemptKey}
	id := in.untried(&next)
	if id == "" && !next.AttemptWaited {
		id = in.waitFor(&next)
		next.AttemptWaited = id != ""
	}
	next.AttemptTurnAt = in.now
	if id == "" {
		next.AttemptOver = true
		assign("", assignNobody)
		return next, phaseFailed, event
	}
	if id == next.WorkerID {
		return next, phaseStarting, nil
	}
	assign(id, reason)
	event.To = id
	return next, phaseStarting, event
}

// turnOver says why the worker trying to start the stream should make way for
// another, or "" to leave it be. detail is the worker's own account, if any.
func (in *assignInput) turnOver(a *model.Assignment) (reason, detail string) {
	w := in.worker(a.WorkerID)
	if !in.online(w) {
		return assignOffline, ""
	}
	if !in.usable(w, a.AttemptForced) {
		return assignProblem, w.Problem
	}
	other := in.worker(in.untried(a))
	f := failureOf(a.AttemptFailed, w.ID)
	if f != nil && (!f.Temporary || !a.AttemptWaited || other != nil) {
		return f.Reason, f.Detail
	}
	if in.now-max(a.AttemptTurnAt, in.serverStart) >= in.startTimeout {
		if f != nil {
			detail = f.Detail
		}
		return assignNoLines, detail
	}
	if w.Paused && other != nil && !other.Paused {
		return assignPaused, ""
	}
	return "", ""
}

func clearAttempt(a *model.Assignment) {
	a.AttemptKey = ""
	a.AttemptStartedAt = 0
	a.AttemptTurnAt = 0
	a.AttemptFailed = nil
	a.AttemptWaited = false
	a.AttemptForced = false
	a.AttemptOver = false
}

// urlIsBroadcast reports whether a queued URL is the detected broadcast. The
// detector queues its own URL, but an announcement or an admin may have queued
// the same YouTube video written another way.
func urlIsBroadcast(url string, d *model.DetectedBroadcast) bool {
	return url == d.URL || (d.Platform == livedetect.PlatformYouTube && d.BroadcastID != "" && strings.Contains(url, d.BroadcastID))
}
