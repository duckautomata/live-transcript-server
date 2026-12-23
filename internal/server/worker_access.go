package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/store"
)

// A worker names itself in the X-Worker-ID header of every request. Every
// worker shares one API key, so the name is not a credential: it is there so
// that two honest workers with the same channel do not both write to it.

// workerIDHeader carries the worker's name.
const workerIDHeader = "X-Worker-ID"

// workerID returns the name of the worker that sent r. One that sends none -
// a version from before names, or a hand-made request - is
// model.DefaultWorkerID, and is held to the same rules.
func workerID(r *http.Request) string {
	if id := r.Header.Get(workerIDHeader); id != "" {
		return id
	}
	return model.DefaultWorkerID
}

// notAssignedError refuses a worker's request because the channel, or the
// stream, is another worker's.
type notAssignedError struct {
	key, worker, holder string
}

func (e *notAssignedError) Error() string {
	if e.holder == "" {
		return fmt.Sprintf("no worker could start channel %s's live stream", e.key)
	}
	return fmt.Sprintf("channel %s is on worker %s, not %s", e.key, e.holder, e.worker)
}

// checkWorkerLocked decides whether a worker may write to a stream: it must
// have produced the stream's first line, or, while nobody has, have the
// channel. holder is the worker that has the channel, whatever the stream. The
// caller holds assignMu. The error is a *notAssignedError or a database error.
func (app *App) checkWorkerLocked(ctx context.Context, cs *ChannelState, worker, streamID string) (capture store.StreamCapture, holder string, err error) {
	if capture, err = app.Store.GetStreamCapture(ctx, cs.Key, streamID); err != nil {
		return capture, "", fmt.Errorf("get stream capture: %w", err)
	}
	a, err := app.Store.GetAssignment(ctx, cs.Key)
	if err != nil {
		return capture, "", fmt.Errorf("get assignment: %w", err)
	}
	if a.WorkerID != worker {
		// The stored answer can be a few seconds old: look again before
		// turning a worker away.
		prev := a
		if a, _, err = app.updateAssignmentLocked(ctx, cs, noAction, nil); err != nil {
			return capture, "", err
		}
		if a.WorkerID == "" && !a.AttemptOver {
			// No worker has reported this channel, so the first to write to
			// it has it.
			a.WorkerID, a.Reason, a.AssignedAt = worker, assignAvailable, app.unixNow()
			if err := app.saveAssignment(ctx, cs, prev, a, nil); err != nil {
				return capture, "", err
			}
		}
	}
	owner := capture.WorkerID
	if owner == "" {
		owner = a.WorkerID
		if a.AttemptOver && a.AttemptKey == streamID {
			owner = "" // it failed, and stays so until it is started over
		}
	}
	if owner != worker {
		return capture, a.WorkerID, &notAssignedError{key: cs.Key, worker: worker, holder: owner}
	}
	return capture, a.WorkerID, nil
}

// checkWorker is checkWorkerLocked for a caller that does not hold assignMu.
func (app *App) checkWorker(ctx context.Context, cs *ChannelState, worker, streamID string) (capture store.StreamCapture, holder string, err error) {
	cs.assignMu.Lock()
	defer cs.assignMu.Unlock()
	return app.checkWorkerLocked(ctx, cs, worker, streamID)
}

// channelHolder returns the worker that has the channel, for the reads that
// say what there is to do. A channel no worker has yet is the asker's; one
// whose live stream no worker could start is nobody's.
func (app *App) channelHolder(ctx context.Context, cs *ChannelState, worker string) (string, error) {
	a, err := app.Store.GetAssignment(ctx, cs.Key)
	if err != nil {
		return "", err
	}
	if a.WorkerID == "" && !a.AttemptOver {
		return worker, nil
	}
	return a.WorkerID, nil
}

// refuseWorker answers a request from the wrong worker, and reports whether
// err was that. 423 is used for nothing else, so a worker can tell "this is
// not yours, stop" from every other failure.
func (app *App) refuseWorker(w http.ResponseWriter, cs *ChannelState, request string, err error) bool {
	var notAssigned *notAssignedError
	if !errors.As(err, &notAssigned) {
		return false
	}
	metrics.WorkerRejected.WithLabelValues(cs.Key, notAssigned.worker, request).Inc()
	slog.Info("refused a worker's request", "key", cs.Key, "func", "refuseWorker", "request", request, "worker", notAssigned.worker, "holder", notAssigned.holder)
	http.Error(w, "Not assigned: "+notAssigned.Error(), http.StatusLocked)
	return true
}

// validWorkerHeader answers 400 and returns false for a name that cannot be
// one. Names end up in metric labels and URLs.
func validWorkerHeader(w http.ResponseWriter, r *http.Request) bool {
	id := r.Header.Get(workerIDHeader)
	if id == "" || config.ValidWorkerName(id) {
		return true
	}
	http.Error(w, "Invalid "+workerIDHeader+": use only letters, digits, - and _ (at most 64)", http.StatusBadRequest)
	return false
}

// AssignmentResponse says whether the channel is the asking worker's.
type AssignmentResponse struct {
	Assigned bool `json:"assigned"`
}

// startFailedHandler takes a worker's word that it cannot start the channel's
// live stream (its cookies are signed out, its model will not load), so a
// backup gets it at once instead of when the time runs out.
func (app *App) startFailedHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	var body struct {
		Reason string `json:"reason"`
		// Temporary: its transcription service is down, which may pass.
		Temporary bool `json:"temporary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	assigned, err := app.recordStartFailure(r.Context(), cs, workerID(r), startReason(body.Reason), body.Temporary)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to record a start failure", "key", cs.Key, "func", "startFailedHandler")
		return
	}
	writeJSON(w, AssignmentResponse{Assigned: assigned})
}

// dropIncoming handles a worker removing a URL from the queue. While the URL
// is a live stream nobody has captured, that is the worker giving up on it,
// and the URL is kept for the next worker if there is one.
func (app *App) dropIncoming(ctx context.Context, cs *ChannelState, worker, url string) (removed bool, err error) {
	gaveUp, err := app.givesUpLiveStream(ctx, cs, worker, url)
	if err != nil {
		return false, err
	}
	if gaveUp {
		assigned, err := app.recordStartFailure(ctx, cs, worker, "removed the stream from its queue", false)
		if err != nil {
			return false, err
		}
		if !assigned {
			slog.Info("kept a queued stream for the next worker", "key", cs.Key, "func", "dropIncoming", "worker", worker, "url", url)
			return true, nil
		}
	}
	n, err := app.Store.DeleteIncomingStream(ctx, cs.Key, url)
	if err != nil {
		return false, err
	}
	if n > 0 {
		app.bumpAdminChange(cs.Key)
	}
	return n > 0, nil
}

// givesUpLiveStream reports whether removing url would be giving up on a live
// stream that has no line, while another worker has not been tried on it.
// Returns a *notAssignedError when the queue is not the worker's to change:
// it must have the channel, or have captured its most recent stream.
func (app *App) givesUpLiveStream(ctx context.Context, cs *ChannelState, worker, url string) (bool, error) {
	cs.assignMu.Lock()
	defer cs.assignMu.Unlock()
	a, phase, err := app.updateAssignmentLocked(ctx, cs, noAction, nil)
	if err != nil {
		return false, err
	}
	in, err := app.loadAssignInput(ctx, cs, a)
	if err != nil {
		return false, err
	}
	if a.WorkerID != "" && a.WorkerID != worker && in.capture.WorkerID != worker {
		return false, &notAssignedError{key: cs.Key, worker: worker, holder: a.WorkerID}
	}
	if a.WorkerID != worker || phase != phaseStarting {
		return false, nil
	}
	starting := false
	for _, b := range in.live {
		d := &model.DetectedBroadcast{Platform: "youtube", BroadcastID: b.id, URL: b.url}
		starting = starting || (b.id == a.AttemptKey && urlIsBroadcast(url, d))
	}
	if !starting {
		return false, nil
	}
	a.AttemptFailed = append(a.AttemptFailed, model.StartFailure{WorkerID: worker})
	return in.untried(&a) != "", nil
}
