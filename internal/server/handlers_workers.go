package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/discord"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/store"
)

// The admin side of worker assignment: what the channel page and the site page
// show, and the two levers. A channel's preferred worker is set on either
// page; pausing a worker touches every channel, so it is the site admin's.

// WorkerView is one worker as the admin pages show it.
type WorkerView struct {
	ID        string `json:"id"`
	Version   string `json:"version"`
	BuildTime string `json:"buildTime"`
	LastSeen  int64  `json:"lastSeen"`
	Online    bool   `json:"online"`
	Paused    bool   `json:"paused"`
	// Problem is what is wrong with it although it is up, empty for nothing.
	Problem string `json:"problem"`
}

// ChannelWorkersView is a channel's workers and which one has it.
type ChannelWorkersView struct {
	Channel string       `json:"channel"`
	Workers []WorkerView `json:"workers"`
	// Current is the worker that has the channel, and Reason why (an assign*
	// constant). Empty until a worker has reported the channel.
	Current string `json:"current"`
	Reason  string `json:"reason"`
	Since   int64  `json:"since"`
	// Preferred is the preferred worker in effect, and ConfigPreferred the
	// one the config names; PreferredByAdmin says an admin overrode it.
	Preferred        string `json:"preferred"`
	PreferredByAdmin bool   `json:"preferredByAdmin"`
	ConfigPreferred  string `json:"configPreferred"`
	// Phase is "idle", "starting" (live, no line yet), "captured" (live, and
	// Current's until it ends), "held" (Current stopped capturing, but live
	// detection has not seen its stream end) or "failed" (live, and no worker
	// could start it).
	Phase string `json:"phase"`
	// While starting or failed: the stream, when Current's time for its first
	// line runs out, and the workers that could not start it.
	Stream   string `json:"stream"`
	Deadline int64  `json:"deadline"`
	// Waiting: everyone failed, and Current is given time in case its
	// transcription service comes back.
	Waiting bool                 `json:"waiting"`
	Failed  []model.StartFailure `json:"failed"`
}

func workerView(w *model.Worker, online bool) WorkerView {
	return WorkerView{ID: w.ID, Version: w.Version, BuildTime: w.BuildTime, LastSeen: w.LastSeen, Online: online, Paused: w.Paused, Problem: w.Problem}
}

// channelWorkersView describes a channel's workers as they are now.
func (app *App) channelWorkersView(ctx context.Context, cs *ChannelState) (ChannelWorkersView, error) {
	cs.assignMu.Lock()
	defer cs.assignMu.Unlock()
	a, phase, err := app.updateAssignmentLocked(ctx, cs, noAction, nil)
	if err != nil {
		return ChannelWorkersView{}, err
	}
	in, err := app.loadAssignInput(ctx, cs, a)
	if err != nil {
		return ChannelWorkersView{}, err
	}
	v := ChannelWorkersView{
		Channel: cs.Key, Workers: []WorkerView{},
		Current: a.WorkerID, Reason: a.Reason, Since: a.AssignedAt,
		ConfigPreferred: cs.ConfigPreferredWorker, Phase: string(phase),
		Failed: []model.StartFailure{},
	}
	v.Preferred, v.PreferredByAdmin = cs.preferredWorker(a)
	for i := range in.workers {
		v.Workers = append(v.Workers, workerView(&in.workers[i], in.online(&in.workers[i])))
	}
	if phase == phaseStarting || phase == phaseFailed {
		v.Stream = a.AttemptKey
		v.Failed = append(v.Failed, a.AttemptFailed...)
	}
	if phase == phaseStarting {
		v.Deadline = max(a.AttemptTurnAt, app.serverStart) + app.startTimeoutSeconds
		v.Waiting = failureOf(a.AttemptFailed, a.WorkerID) != nil
	}
	return v, nil
}

// errUnknownWorker refuses preferring a worker that does not list the channel:
// it would never be given it, which is what a mistyped name looks like.
var errUnknownWorker = errors.New("that worker does not list this channel in its config")

// setPreferredWorker sets a channel's preferred worker, or with an empty name
// goes back to the config's, and applies it: at once, unless a live stream is
// already being captured.
func (app *App) setPreferredWorker(ctx context.Context, cs *ChannelState, name string) error {
	if name != "" {
		workers, err := app.Store.GetChannelWorkers(ctx, cs.Key)
		if err != nil {
			return err
		}
		known := false
		for i := range workers {
			known = known || workers[i].ID == name
		}
		if !known {
			return errUnknownWorker
		}
	}
	cs.assignMu.Lock()
	defer cs.assignMu.Unlock()
	_, _, err := app.updateAssignmentLocked(ctx, cs, choseWorker, func(a *model.Assignment) { a.Preferred = name })
	return err
}

// putPreferredWorker is the shared body of the two preferred-worker endpoints:
// {"preferred": "regular-1"}, or "" for the config's. It writes the response, and
// returns the change for the audit log, or ok false if there was none.
func (app *App) putPreferredWorker(w http.ResponseWriter, r *http.Request, cs *ChannelState, fail func(http.ResponseWriter, int, string)) (fields []discord.AdminField, ok bool) {
	var body struct {
		Preferred *string `json:"preferred"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Preferred == nil {
		fail(w, http.StatusBadRequest, "The body must be JSON with a preferred field.")
		return nil, false
	}
	if *body.Preferred != "" && !config.ValidWorkerName(*body.Preferred) {
		fail(w, http.StatusBadRequest, "That is not a worker name.")
		return nil, false
	}
	err := app.setPreferredWorker(r.Context(), cs, *body.Preferred)
	if errors.Is(err, errUnknownWorker) {
		fail(w, http.StatusBadRequest, "That worker does not list this channel in its config.")
		return nil, false
	}
	var view ChannelWorkersView
	if err == nil {
		view, err = app.channelWorkersView(r.Context(), cs)
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Database error")
		slog.Error("failed to set the preferred worker", "key", cs.Key, "func", "putPreferredWorker", "err", err)
		return nil, false
	}
	slog.Info("admin set the preferred worker", "key", cs.Key, "func", "putPreferredWorker", "preferred", *body.Preferred, "current", view.Current)
	writeJSON(w, view)
	preferred := view.Preferred
	switch {
	case preferred == "":
		preferred = "none"
	case !view.PreferredByAdmin:
		preferred += " (from the config)"
	}
	return []discord.AdminField{
		{Name: "Preferred Worker", Value: preferred, Inline: true},
		{Name: "On Worker", Value: view.Current, Inline: true},
	}, true
}

func plainError(w http.ResponseWriter, status int, msg string) { http.Error(w, msg, status) }

// putAdminWorkerHandler sets the channel's preferred worker from its own page.
func (app *App) putAdminWorkerHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	if fields, ok := app.putPreferredWorker(w, r, cs, plainError); ok {
		app.notifyAdminAction(r, cs, "Set preferred worker", fields...)
	}
}

// SiteWorkersResponse is every worker and every channel's workers.
type SiteWorkersResponse struct {
	Workers             []WorkerView         `json:"workers"`
	Channels            []ChannelWorkersView `json:"channels"`
	StartTimeoutSeconds int64                `json:"startTimeoutSeconds"`
}

func (app *App) getSiteWorkersHandler(w http.ResponseWriter, r *http.Request) {
	resp := SiteWorkersResponse{Workers: []WorkerView{}, Channels: []ChannelWorkersView{}, StartTimeoutSeconds: app.startTimeoutSeconds}
	workers, err := app.Store.GetWorkers(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Database error")
		slog.Error("failed to list workers", "func", "getSiteWorkersHandler", "err", err)
		return
	}
	problems := map[string]string{}
	for _, key := range app.channelKeys() {
		view, err := app.channelWorkersView(r.Context(), app.Channels[key])
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "Database error")
			slog.Error("failed to describe a channel's workers", "key", key, "func", "getSiteWorkersHandler", "err", err)
			return
		}
		for _, cw := range view.Workers {
			if cw.Problem != "" {
				problems[cw.ID] = cw.Problem
			}
		}
		resp.Channels = append(resp.Channels, view)
	}
	in := assignInput{now: app.unixNow(), serverStart: app.serverStart}
	for i := range workers {
		v := workerView(&workers[i], in.online(&workers[i]))
		if v.Problem == "" {
			v.Problem = problems[v.ID] // signed-out cookies are found per channel
		}
		resp.Workers = append(resp.Workers, v)
	}
	writeJSON(w, resp)
}

// putSiteChannelWorkerHandler sets a channel's preferred worker from the site
// page, which has every channel side by side.
func (app *App) putSiteChannelWorkerHandler(w http.ResponseWriter, r *http.Request) {
	cs, ok := app.Channels[r.PathValue("channel")]
	if !ok {
		writeJSONError(w, http.StatusNotFound, "No such channel.")
		return
	}
	if fields, ok := app.putPreferredWorker(w, r, cs, writeJSONError); ok {
		fields = append([]discord.AdminField{{Name: "Channel", Value: cs.Key, Inline: true}}, fields...)
		app.notifySiteAdminAction(r, "Set preferred worker", fields...)
	}
}

// siteWorker reads the {id} of a site worker route, answering 404 for a name
// that cannot be one.
func siteWorker(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !config.ValidWorkerName(id) {
		writeJSONError(w, http.StatusNotFound, "No such worker.")
		return "", false
	}
	return id, true
}

func (app *App) postSiteWorkerPauseHandler(w http.ResponseWriter, r *http.Request) {
	app.setWorkerPaused(w, r, true)
}

func (app *App) postSiteWorkerResumeHandler(w http.ResponseWriter, r *http.Request) {
	app.setWorkerPaused(w, r, false)
}

// setWorkerPaused takes a worker out of rotation, or puts it back, and moves
// every channel that can move straight away. Streams it is capturing stay.
func (app *App) setWorkerPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	id, ok := siteWorker(w, r)
	if !ok {
		return
	}
	err := app.Store.SetWorkerPaused(r.Context(), id, paused)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "No such worker.")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Database error")
		slog.Error("failed to pause or resume a worker", "func", "setWorkerPaused", "worker", id, "paused", paused, "err", err)
		return
	}
	app.updateAssignments()
	action := "Resumed worker"
	if paused {
		action = "Paused worker"
	}
	slog.Info("site admin changed a worker", "func", "setWorkerPaused", "worker", id, "paused", paused)
	app.notifySiteAdminAction(r, action, discord.AdminField{Name: "Worker", Value: id, Inline: true})
	w.WriteHeader(http.StatusNoContent)
}

// deleteSiteWorkerHandler forgets a worker that is offline: a renamed or
// retired one, which would otherwise be listed for another week. One that is
// up would be back with its next heartbeat, so it is refused.
func (app *App) deleteSiteWorkerHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := siteWorker(w, r)
	if !ok {
		return
	}
	workers, err := app.Store.GetWorkers(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Database error")
		slog.Error("failed to list workers", "func", "deleteSiteWorkerHandler", "err", err)
		return
	}
	var found *model.Worker
	for i := range workers {
		if workers[i].ID == id {
			found = &workers[i]
		}
	}
	if found == nil {
		writeJSONError(w, http.StatusNotFound, "No such worker.")
		return
	}
	if app.unixNow()-found.LastSeen < workerOnlineWindow {
		writeJSONError(w, http.StatusConflict, "That worker is online. Stop it first.")
		return
	}
	if err := app.forgetWorker(r.Context(), id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Database error")
		slog.Error("failed to forget a worker", "func", "deleteSiteWorkerHandler", "worker", id, "err", err)
		return
	}
	app.updateAssignments()
	slog.Info("site admin forgot a worker", "func", "deleteSiteWorkerHandler", "worker", id)
	app.notifySiteAdminAction(r, "Forgot worker", discord.AdminField{Name: "Worker", Value: id, Inline: true})
	w.WriteHeader(http.StatusNoContent)
}
