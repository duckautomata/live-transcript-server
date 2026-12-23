package server

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/store"
)

const (
	// assignmentInterval is how often every channel's assignment is looked at
	// again. Most changes are acted on as they happen; this is what notices
	// time running out.
	assignmentInterval = 5 * time.Second
	// liveDetectionMaxAge is how old a detection may be and still count as
	// live without anything else saying so. A broadcast whose end was never
	// seen (detection was switched off during it) stays open in the ledger.
	liveDetectionMaxAge = 24 * 60 * 60
	// workerForgetAfter is how long an offline worker stays listed.
	workerForgetAfter = 7 * 24 * time.Hour
	// detectionsConsidered is how much of a channel's detection history is
	// read to find what is live.
	detectionsConsidered = 20
)

// preferredWorker returns the channel's preferred worker and whether an admin
// chose it, as opposed to the config.
func (cs *ChannelState) preferredWorker(a model.Assignment) (name string, byAdmin bool) {
	if a.Preferred != "" {
		return a.Preferred, true
	}
	return cs.ConfigPreferredWorker, false
}

// loadAssignInput reads everything a channel's assignment depends on.
func (app *App) loadAssignInput(ctx context.Context, cs *ChannelState, a model.Assignment) (assignInput, error) {
	in := assignInput{now: app.unixNow(), serverStart: app.serverStart, startTimeout: app.startTimeoutSeconds}
	in.preferred, _ = cs.preferredWorker(a)

	var err error
	if in.workers, err = app.Store.GetChannelWorkers(ctx, cs.Key); err != nil {
		return in, fmt.Errorf("get channel workers: %w", err)
	}
	if in.current, err = app.Store.GetRecentStream(ctx, cs.Key); err != nil {
		return in, fmt.Errorf("get recent stream: %w", err)
	}
	if in.current != nil {
		if in.capture, err = app.Store.GetStreamCapture(ctx, cs.Key, in.current.StreamID); err != nil {
			return in, fmt.Errorf("get stream capture: %w", err)
		}
	}
	detections, err := app.Store.GetRecentDetections(ctx, cs.Key, detectionsConsidered)
	if err != nil {
		return in, fmt.Errorf("get detections: %w", err)
	}
	queue, err := app.Store.GetIncomingStreams(ctx, cs.Key)
	if err != nil {
		return in, fmt.Errorf("get incoming streams: %w", err)
	}
	for i := range detections {
		d := &detections[i]
		if d.EndedAt > 0 {
			if in.current != nil && d.BroadcastID == in.current.StreamID {
				in.currentOver = true
			}
			continue
		}
		if in.now-d.DetectedAt > liveDetectionMaxAge {
			continue
		}
		b := liveBroadcast{id: d.BroadcastID, url: d.URL}
		for _, u := range queue {
			b.queued = b.queued || urlIsBroadcast(u, d)
		}
		if b.capture, err = app.Store.GetStreamCapture(ctx, cs.Key, d.BroadcastID); err != nil {
			return in, fmt.Errorf("get stream capture: %w", err)
		}
		// Oldest first, so a stream being started keeps its place when
		// another one goes live beside it.
		in.live = append([]liveBroadcast{b}, in.live...)
	}
	return in, nil
}

// updateAssignment looks at a channel's assignment again and acts on any
// change. action is what an admin just did, if that is what this is for.
func (app *App) updateAssignment(ctx context.Context, cs *ChannelState, action adminAction) error {
	cs.assignMu.Lock()
	defer cs.assignMu.Unlock()
	_, _, err := app.updateAssignmentLocked(ctx, cs, action, nil)
	return err
}

// updateAssignmentLocked is updateAssignment for a caller holding assignMu.
// edit, when not nil, changes the stored assignment before it is judged.
func (app *App) updateAssignmentLocked(ctx context.Context, cs *ChannelState, action adminAction, edit func(*model.Assignment)) (model.Assignment, assignPhase, error) {
	stored, err := app.Store.GetAssignment(ctx, cs.Key)
	if err != nil {
		return stored, phaseIdle, fmt.Errorf("get assignment: %w", err)
	}
	prev := stored
	if edit != nil {
		prev.AttemptFailed = slices.Clone(stored.AttemptFailed)
		edit(&prev)
	}
	in, err := app.loadAssignInput(ctx, cs, prev)
	if err != nil {
		return stored, phaseIdle, err
	}
	next, phase, event := decideAssignment(in, prev, action)
	if err := app.saveAssignment(ctx, cs, stored, next, in.worker(next.WorkerID)); err != nil {
		return stored, phase, err
	}
	if event != nil {
		app.reportStartEvent(cs, *event, in, next)
	}
	return next, phase, nil
}

// saveAssignment stores next in place of prev and tells everyone who cares.
// holder is the channel's worker as last reported, or nil if it never did.
func (app *App) saveAssignment(ctx context.Context, cs *ChannelState, prev, next model.Assignment, holder *model.Worker) error {
	if len(prev.AttemptFailed) == 0 && len(next.AttemptFailed) == 0 {
		next.AttemptFailed = prev.AttemptFailed // nil and empty are the same
	}
	if reflect.DeepEqual(prev, next) {
		return nil
	}
	if err := app.Store.SaveAssignment(ctx, next); err != nil {
		return fmt.Errorf("save assignment: %w", err)
	}
	preferred, _ := cs.preferredWorker(next)
	metrics.SetChannelWorker(cs.Key, next.WorkerID, preferred != "" && next.WorkerID != preferred)
	if next.WorkerID != prev.WorkerID {
		slog.Info("channel assigned to a worker", "key", cs.Key, "func", "saveAssignment", "worker", next.WorkerID, "previous", prev.WorkerID, "reason", next.Reason)
		// worker_status is the channel's worker as the public status page
		// shows it, so it follows the channel.
		if holder != nil {
			if err := app.Store.UpsertWorkerStatus(ctx, cs.Key, holder.Version, holder.BuildTime, holder.LastSeen); err != nil {
				slog.Error("failed to update worker status", "key", cs.Key, "func", "saveAssignment", "err", err)
			}
		}
	}
	// Wakes the admin page, and the workers' /events polls.
	app.bumpAdminChange(cs.Key)
	return nil
}

// reportStartEvent logs, counts and announces a stream changing worker, or
// having failed because no worker could start it. a is the assignment since.
func (app *App) reportStartEvent(cs *ChannelState, e startEvent, in assignInput, a model.Assignment) {
	link := e.Key
	for _, b := range in.live {
		if b.id == e.Key {
			link = b.url
		}
	}
	slog.Warn("worker did not start a live stream", "key", cs.Key, "func", "reportStartEvent", "worker", e.From, "reason", e.Reason, "next", e.To, "stream", e.Key)
	if e.To != "" {
		metrics.WorkerFailovers.WithLabelValues(cs.Key, e.From, e.Reason).Inc()
	} else {
		metrics.WorkerStartsFailed.WithLabelValues(cs.Key).Inc()
	}
	if quietChannel(cs.Key) {
		return
	}
	if e.To != "" {
		app.Discord.NotifyStreamMoved(cs.Key, link, e.From, e.To, app.describeStartFailure(e.Reason, e.Detail))
		return
	}
	var why []string
	for i := range in.workers {
		w := &in.workers[i]
		reason, detail := assignProblem, w.Problem
		if f := failureOf(a.AttemptFailed, w.ID); f != nil {
			reason, detail = f.Reason, f.Detail
		} else if !in.online(w) {
			reason, detail = assignOffline, ""
		}
		why = append(why, fmt.Sprintf("**%s** %s.", w.ID, app.describeStartFailure(reason, detail)))
	}
	app.Discord.NotifyStreamFailed(cs.Key, link, why)
}

// describeStartFailure completes the sentence "worker X ...". detail is the
// worker's own account, if any.
func (app *App) describeStartFailure(reason, detail string) string {
	why := "did not start the stream"
	switch reason {
	case assignOffline:
		why = "is offline"
	case assignPaused:
		why = "is paused"
	case assignProblem:
		why = "has a problem"
	case assignGaveUp:
		why = "cannot start the stream"
	case assignNoLines:
		why = fmt.Sprintf("produced no line within %s", time.Duration(app.startTimeoutSeconds)*time.Second)
	}
	if detail != "" {
		why += ": " + detail
	}
	return why
}

// quietChannel reports whether a channel's worker alerts are left out of
// Discord: the ones used for trying things out.
func quietChannel(key string) bool { return key == "test" || key == "dev" }

// updateAssignments looks at every channel, then at which workers are up.
func (app *App) updateAssignments() {
	for _, cs := range app.Channels {
		if app.ctx.Err() != nil {
			return
		}
		if err := app.updateAssignment(app.ctx, cs, noAction); err != nil && !isClientGone(err) {
			slog.Error("failed to update a channel's worker", "key", cs.Key, "func", "updateAssignments", "err", err)
		}
		if err := app.endFailedStream(app.ctx, cs); err != nil && !isClientGone(err) {
			slog.Error("failed to mark a stream as offline", "key", cs.Key, "func", "updateAssignments", "err", err)
		}
	}
	if err := app.checkWorkers(app.ctx); err != nil && !isClientGone(err) {
		slog.Error("failed to check the workers", "func", "updateAssignments", "err", err)
	}
}

// endFailedStream marks a stream that no worker could start as offline. Only a
// worker that opened it made it live here, and none will end it. It is not part
// of the decision because the feed lock is never taken inside assignMu.
func (app *App) endFailedStream(ctx context.Context, cs *ChannelState) error {
	a, err := app.Store.GetAssignment(ctx, cs.Key)
	if err != nil || !a.AttemptOver {
		return err
	}
	cs.lockFeed()
	defer cs.unlockFeed()
	cs.assignMu.Lock()
	defer cs.assignMu.Unlock()
	if a, err = app.Store.GetAssignment(ctx, cs.Key); err != nil || !a.AttemptOver {
		return err // started again in the meantime
	}
	ended, err := app.deactivateStreamLocked(ctx, cs, a.AttemptKey)
	if ended {
		slog.Warn("marked a stream that no worker could start as offline", "key", cs.Key, "func", "endFailedStream", "stream", a.AttemptKey)
	}
	return err
}

// noteQueued has something new in a channel's queue looked at. While its live
// stream has failed nobody has the channel, so nobody would: that stream starts
// over too, unless live detection already has the new one down as the next.
func (app *App) noteQueued(ctx context.Context, cs *ChannelState) {
	cs.assignMu.Lock()
	defer cs.assignMu.Unlock()
	a, _, err := app.updateAssignmentLocked(ctx, cs, noAction, nil)
	if err == nil && a.AttemptOver {
		_, _, err = app.updateAssignmentLocked(ctx, cs, restarted, nil)
	}
	if err != nil {
		slog.Error("failed to update the channel's worker", "key", cs.Key, "func", "noteQueued", "err", err)
	}
}

// requestRestart has the channel's worker drop what it is doing and look at its
// queue again. A stream with no line yet starts over with every worker, so it
// is also how to retry one that failed. One that has a line stays its worker's.
func (app *App) requestRestart(ctx context.Context, cs *ChannelState, at int64) error {
	// First, so that the flag is for the worker that has the channel by then.
	if err := app.updateAssignment(ctx, cs, restarted); err != nil {
		return err
	}
	if err := app.Store.UpsertRestartRequest(ctx, cs.Key, at); err != nil {
		return err
	}
	app.bumpAdminChange(cs.Key)
	return nil
}

// checkWorkers publishes which workers are up, tells the operator once when a
// named one goes offline and once when it is back, and forgets those gone for
// good. A worker without a name is left to checkWorkerStatus: there may be
// several, and nothing tells them apart.
func (app *App) checkWorkers(ctx context.Context) error {
	workers, err := app.Store.GetWorkers(ctx)
	if err != nil {
		return err
	}
	now := app.unixNow()
	if err := app.Store.DeleteStaleChannelWorkers(ctx, now-int64(workerForgetAfter.Seconds())); err != nil {
		return err
	}
	for i := range workers {
		w := &workers[i]
		offlineFor := time.Duration(now-max(w.LastSeen, app.serverStart)) * time.Second
		metrics.SetWorkerState(w.ID, offlineFor < workerOnlineWindow*time.Second, w.Paused)
		if time.Duration(now-w.LastSeen)*time.Second > workerForgetAfter {
			slog.Info("forgetting a worker that has not reported for a long time", "func", "checkWorkers", "worker", w.ID)
			if err := app.forgetWorker(ctx, w.ID); err != nil {
				return err
			}
			continue
		}
		if w.ID == model.DefaultWorkerID {
			continue
		}
		switch {
		case offlineFor >= workerActiveWindow && !w.OfflineAlerted:
			slog.Error("worker is offline", "func", "checkWorkers", "worker", w.ID, "last_seen", time.Unix(w.LastSeen, 0).Format(time.RFC3339))
			moved, waiting, err := app.channelsWithout(ctx, w.ID)
			if err != nil {
				return err
			}
			app.Discord.NotifyWorkerDown(w.ID, w.LastSeen, moved, waiting)
			if err := app.Store.SetWorkerOfflineAlerted(ctx, w.ID, true); err != nil {
				return err
			}
		case offlineFor < workerOnlineWindow*time.Second && w.OfflineAlerted && w.LastSeen >= app.serverStart:
			slog.Info("worker is back online", "func", "checkWorkers", "worker", w.ID)
			app.Discord.NotifyWorkerBack(w.ID)
			if err := app.Store.SetWorkerOfflineAlerted(ctx, w.ID, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// channelsWithout says what an offline worker means for its channels: which
// another worker has now, and which are still waiting for it.
func (app *App) channelsWithout(ctx context.Context, workerID string) (moved, waiting []string, err error) {
	for _, key := range app.channelKeys() {
		if quietChannel(key) {
			continue
		}
		workers, err := app.Store.GetChannelWorkers(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		listed := false
		for i := range workers {
			listed = listed || workers[i].ID == workerID
		}
		if !listed {
			continue
		}
		a, err := app.Store.GetAssignment(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		if a.WorkerID == workerID || a.WorkerID == "" {
			waiting = append(waiting, key)
		} else {
			moved = append(moved, key+" → "+a.WorkerID)
		}
	}
	return moved, waiting, nil
}

// forgetWorker removes a worker and everything that is only about it.
func (app *App) forgetWorker(ctx context.Context, workerID string) error {
	if err := app.Store.DeleteWorker(ctx, workerID); err != nil {
		return err
	}
	metrics.ClearWorker(workerID)
	return nil
}

// recordStartFailure is a worker saying it cannot start the channel's live
// stream: the stream goes to the next worker now, without waiting for the time
// to run out. It reports whether the channel is still the worker's. It is when
// no stream is waiting to be started, and when the trouble is temporary and
// nobody else can take the stream.
func (app *App) recordStartFailure(ctx context.Context, cs *ChannelState, workerID, detail string, temporary bool) (assigned bool, err error) {
	cs.assignMu.Lock()
	defer cs.assignMu.Unlock()
	a, phase, err := app.updateAssignmentLocked(ctx, cs, noAction, nil)
	if err != nil {
		return false, err
	}
	if phase != phaseStarting || a.WorkerID != workerID {
		return a.WorkerID == workerID, nil
	}
	a, _, err = app.updateAssignmentLocked(ctx, cs, noAction, func(a *model.Assignment) {
		failure := model.StartFailure{WorkerID: workerID, Reason: assignGaveUp, Detail: detail, At: app.unixNow(), Temporary: temporary}
		if f := failureOf(a.AttemptFailed, workerID); f != nil {
			*f = failure
		} else {
			a.AttemptFailed = append(a.AttemptFailed, failure)
		}
	})
	return a.WorkerID == workerID, err
}

// noteFirstLine makes a stream its worker's own once it has a line. capture is
// what the stream was before the write that just landed. A failure is only
// logged: the line is stored, and the next one tries again.
func (app *App) noteFirstLine(ctx context.Context, cs *ChannelState, workerID, streamID string, capture store.StreamCapture) {
	if capture.WorkerID != "" {
		return
	}
	if workerID != model.DefaultWorkerID {
		if err := app.Store.SetStreamWorker(ctx, cs.Key, streamID, workerID); err != nil {
			slog.Error("failed to record a stream's worker", "key", cs.Key, "func", "noteFirstLine", "streamID", streamID, "worker", workerID, "err", err)
			return
		}
	}
	if capture.HasLines {
		return
	}
	a, err := app.Store.GetAssignment(ctx, cs.Key)
	if err != nil {
		slog.Error("failed to get the assignment", "key", cs.Key, "func", "noteFirstLine", "err", err)
		return
	}
	if a.AttemptKey != "" {
		took := app.unixNow() - a.AttemptStartedAt
		metrics.WorkerStartSeconds.WithLabelValues(workerID).Observe(float64(max(took, 0)))
	}
	slog.Info("worker produced a stream's first line", "key", cs.Key, "func", "noteFirstLine", "streamID", streamID, "worker", workerID)
	if _, _, err := app.updateAssignmentLocked(ctx, cs, noAction, nil); err != nil {
		slog.Error("failed to update the channel's worker", "key", cs.Key, "func", "noteFirstLine", "err", err)
	}
}

// startTimeout returns the configured start timeout in seconds.
func startTimeout(cfg config.WorkersConfig) int64 {
	if cfg.StartTimeoutSeconds <= 0 {
		return config.DefaultStartTimeoutSeconds
	}
	return int64(cfg.StartTimeoutSeconds)
}

// startReason tidies a worker's own account of why it cannot start a stream.
// It ends up in a Discord message and on the admin page.
func startReason(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}
