package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"live-transcript-server/internal/media"
	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/storage"
	"live-transcript-server/internal/store"
	"live-transcript-server/internal/ws"

	"github.com/lithammer/shortuuid/v4"
)

// syncHandler handles a sync request from the worker. Sets current stream
// state and replaces the transcript.
func (app *App) syncHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	uploadStartTime := time.Now()

	var data model.WorkerData
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		http.Error(w, "Error decoding JSON data", http.StatusBadRequest)
		slog.Error("unable to decode JSON data", "key", cs.Key, "func", "syncHandler", "err", err)
		return
	}
	if !isValidID(data.StreamID) {
		http.Error(w, "Invalid stream ID", http.StatusBadRequest)
		slog.Warn("invalid stream id", "key", cs.Key, "func", "syncHandler", "streamID", data.StreamID)
		return
	}
	uploadTime := time.Since(uploadStartTime).Milliseconds()
	processStartTime := time.Now()

	if err := app.applyWorkerSync(r.Context(), cs, &data, uploadTime); err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to apply worker sync", "key", cs.Key, "func", "syncHandler")
		return
	}

	if uploadTime > 5*1000 {
		slog.Warn("slow upload time", "key", cs.Key, "func", "syncHandler", "uploadTimeMs", uploadTime, "processingTimeMs", time.Since(processStartTime).Milliseconds())
	}
	if time.Since(processStartTime).Seconds() > 1 {
		slog.Warn("slow processing time", "key", cs.Key, "func", "syncHandler", "uploadTimeMs", uploadTime, "processingTimeMs", time.Since(processStartTime).Milliseconds())
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("JSON Sync data received and processed successfully"))
}

// applyWorkerSync stores the worker's full state - the stream and its whole
// transcript - and tells viewers, in feed order (see channelFeed).
func (app *App) applyWorkerSync(ctx context.Context, cs *ChannelState, data *model.WorkerData, uploadTime int64) error {
	cs.lockFeed()
	defer cs.unlockFeed()

	stream := &model.Stream{
		ChannelID:   cs.Key,
		StreamID:    data.StreamID,
		StreamTitle: data.StreamTitle,
		StartTime:   data.StartTime,
		IsLive:      data.IsLive,
		MediaType:   data.MediaType,
	}
	existing, err := app.Store.GetStreamByID(ctx, cs.Key, data.StreamID)
	if err != nil {
		return fmt.Errorf("look up stream: %w", err)
	}
	if existing == nil {
		// The stream's activation never arrived - a line for it got a 409,
		// which is what sent the worker here - so this sync starts it, exactly
		// as the activation would have: the previous stream ends, and viewers
		// switch to this one.
		current, err := app.Store.GetRecentStream(ctx, cs.Key)
		if err != nil {
			return fmt.Errorf("get recent stream: %w", err)
		}
		if err := app.startNewStreamLocked(ctx, cs, current, stream); err != nil {
			return err
		}
		slog.Info("sync created a stream whose activation never arrived", "key", cs.Key, "func", "applyWorkerSync", "streamID", data.StreamID, "isLive", stream.IsLive)
	} else {
		// UpsertStream keeps the row's activated_time and any detail an
		// admin edited, and hands back the row as stored.
		if err := app.Store.UpsertStream(ctx, stream); err != nil {
			return fmt.Errorf("upsert stream: %w", err)
		}
		// The upsert wrote the worker's title and live flag over the row's,
		// so the activation gauge follows: a retitle moves the channel's one
		// series rather than leaving the old title's behind, and a sync that
		// ends the stream removes it.
		if stream.IsLive {
			publishActiveStream(cs.Key, stream)
		} else {
			metrics.ClearActiveStream(cs.Key, stream.StreamID)
		}
	}

	// The worker's copy of a line doesn't know whether we already hold its
	// media, so carry the availability flags over from the database.
	availableFiles, err := app.Store.GetLastAvailableMediaFiles(ctx, cs.Key, data.StreamID, -1)
	if err != nil {
		slog.Error("failed to get available media files", "key", cs.Key, "func", "applyWorkerSync", "err", err)
	}
	for i := range data.Transcript {
		line := &data.Transcript[i]
		if fileID, ok := availableFiles[line.ID]; ok {
			line.MediaAvailable = true
			line.FileID = fileID
		}
	}

	if err := app.Store.ReplaceTranscript(ctx, cs.Key, data.StreamID, data.Transcript); err != nil {
		return fmt.Errorf("replace transcript: %w", err)
	}
	app.bumpAdminChange(cs.Key)

	if existing == nil {
		// Viewers were just switched to this stream with an empty
		// transcript, and a newLine would give them only its last line: the
		// client appends whatever it is sent. The sync event replaces their
		// transcript with the whole of it, as on connect.
		cs.Hub.Broadcast(ws.Message{
			Event: ws.EventSync,
			Data: ws.EventSyncData{
				StreamID:     stream.StreamID,
				StreamTitle:  stream.StreamTitle,
				StartTime:    stream.StartTime,
				IsLive:       stream.IsLive,
				MediaType:    stream.MediaType,
				MediaBaseURL: app.Storage.GetURL(""),
				Transcript:   data.Transcript,
			},
		})
		return nil
	}
	app.broadcastNewLine(ctx, cs, data.StreamID, uploadTime, nil)
	return nil
}

// lineHandler handles a new line from the worker. Appends the line to the
// transcript, answering 409 when the worker and server are out of sync (a
// line ID mismatch, or no such stream) so the worker re-uploads its full state
// via /sync.
func (app *App) lineHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	uploadStartTime := time.Now()

	decodeStart := time.Now()
	var data model.Line
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		http.Error(w, "Error decoding JSON data", http.StatusBadRequest)
		slog.Error("unable to decode JSON data", "key", cs.Key, "func", "lineHandler", "err", err)
		return
	}
	metrics.RequestProcessingDuration.WithLabelValues("lineHandler", "decode_json", cs.Key).Observe(time.Since(decodeStart).Seconds())

	uploadTime := time.Since(uploadStartTime).Milliseconds()
	processStartTime := time.Now()

	streamID := r.PathValue("streamID")
	if !isValidID(streamID) {
		http.Error(w, "Invalid stream ID", http.StatusBadRequest)
		slog.Warn("invalid stream id", "key", cs.Key, "func", "lineHandler", "streamID", streamID)
		return
	}

	// Force MediaAvailable to false for new lines
	data.MediaAvailable = false

	err := app.appendLine(r.Context(), cs, streamID, uploadTime, &data)
	if errors.Is(err, store.ErrNotFound) {
		// No such stream: its activation never landed, or the stream was
		// deleted. 409 rather than 404 because both workers answer a 409 by
		// posting their full state to /sync, which creates the stream and
		// its transcript; a 404 would make them drop this line and every one
		// after it.
		http.Error(w, "Stream not found. Send current state.", http.StatusConflict)
		metrics.ServerOOS.Inc()
		slog.Warn("line for a stream that does not exist. Requesting worker to send current state.", "key", cs.Key, "func", "lineHandler", "streamID", streamID, "newLineID", data.ID)
		return
	}
	if errors.Is(err, store.ErrOutOfSync) {
		http.Error(w, "Server out of sync. Send current state.", http.StatusConflict)
		metrics.ServerOOS.Inc()
		slog.Warn("line id mismatch. Requesting worker to send current state.", "key", cs.Key, "func", "lineHandler", "newLineID", data.ID, "err", err)
		return
	}
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to insert transcript line")
		return
	}

	if time.Since(processStartTime).Seconds() > 1 {
		slog.Warn("slow processing time", "key", cs.Key, "func", "lineHandler", "uploadTimeMs", time.Since(uploadStartTime).Milliseconds(), "processingTimeMs", time.Since(processStartTime).Milliseconds(), "lineId", data.ID)
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("JSON Line data received and processed successfully"))
}

// appendLine commits the next transcript line and broadcasts it, in feed
// order (see channelFeed). Errors are InsertNextLine's.
func (app *App) appendLine(ctx context.Context, cs *ChannelState, streamID string, uploadTime int64, line *model.Line) error {
	// The wait is how long the line sat behind another write or a viewer's
	// sync build - the cost of keeping the two in order.
	waitStart := time.Now()
	cs.lockFeed()
	defer cs.unlockFeed()
	metrics.RequestProcessingDuration.WithLabelValues("lineHandler", "feed_wait", cs.Key).Observe(time.Since(waitStart).Seconds())

	dbInsertStart := time.Now()
	if err := app.Store.InsertNextLine(ctx, cs.Key, streamID, *line); err != nil {
		return err
	}
	metrics.RequestProcessingDuration.WithLabelValues("lineHandler", "db_insert", cs.Key).Observe(time.Since(dbInsertStart).Seconds())

	broadcastStart := time.Now()
	app.broadcastNewLine(ctx, cs, streamID, uploadTime, line)
	metrics.RequestProcessingDuration.WithLabelValues("lineHandler", "broadcast", cs.Key).Observe(time.Since(broadcastStart).Seconds())
	return nil
}

// defaultMediaCommitTimeout bounds a /media request's uploads, preview-frame
// extraction and DB commit, which run detached from the request (see
// App.mediaCommitTimeout). A chunk is a few megabytes; this is far more than a
// healthy upload needs.
const defaultMediaCommitTimeout = 2 * time.Minute

// errMediaCommitTimeout means a /media request's uploads or commit ran past
// mediaCommitTimeout. It is a server fault - a hung bucket or database - and
// never the worker leaving: the context it ran under is detached from the
// request, so only that deadline can end it.
var errMediaCommitTimeout = errors.New("media commit timed out")

// mediaCommitErr turns a failure under the detached commit context into
// errMediaCommitTimeout once that context's deadline has passed. The cause is
// kept as text only (%v): left in the chain, its DeadlineExceeded would have
// report500 take the timeout for a client that went away, and log it at Info
// with no alert. Both workers give up on /media after 60 s, so by the time the
// deadline passes the worker has always gone, and nobody else would notice.
func (app *App) mediaCommitErr(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w after %s: %v", errMediaCommitTimeout, app.mediaCommitTimeout, err)
	}
	return err
}

// uploadFile streams a local file into storage under key.
func (app *App) uploadFile(ctx context.Context, key, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if _, err := app.Storage.Save(ctx, key, f, info.Size()); err != nil {
		return fmt.Errorf("save %s: %w", key, err)
	}
	return nil
}

// mediaHandler handles a media file upload from the worker: save to a temp
// file, convert to m4a, upload raw + m4a (+ a frame for video streams) to
// storage, then mark the line's media available. The DB commit happens BEFORE
// the response is written so a 200 always means the media is actually
// retrievable.
func (app *App) mediaHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	observe := func(step string, since time.Time) {
		metrics.MediaProcessingDuration.WithLabelValues(step, cs.Key).Observe(time.Since(since).Seconds())
	}

	idStr := r.PathValue("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		http.Error(w, "Invalid ID", http.StatusBadRequest)
		return
	}

	retrieveStart := time.Now()
	if err := r.ParseMultipartForm(100 << 20); err != nil { // 100 MB max
		http.Error(w, "Unable to parse form", http.StatusBadRequest)
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "Unable to get file", http.StatusBadRequest)
		return
	}
	defer file.Close()

	streamID := r.PathValue("streamID")
	if !isValidID(streamID) {
		http.Error(w, "Invalid stream ID", http.StatusBadRequest)
		return
	}

	verifStart := time.Now()
	exists, err := app.Store.StreamExists(r.Context(), cs.Key, streamID)
	verifDuration := time.Since(verifStart)
	observe("verification", verifStart)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to check stream exists", "key", cs.Key, "func", "mediaHandler")
		return
	}
	if !exists {
		http.Error(w, "Stream not found", http.StatusNotFound)
		slog.Warn("stream does not exist", "key", cs.Key, "func", "mediaHandler", "streamID", streamID)
		return
	}

	// Save the upload to a temp file in the scratch dir. The name is unique to
	// this request: a worker whose request timed out retries the same line
	// while this one may still be converting or uploading, and with a shared
	// name the retry would truncate the file under this request and delete it
	// when done. The .m4a and .jpg derived from it below are unique for the
	// same reason.
	dst, err := os.CreateTemp(app.ScratchDir, fmt.Sprintf("%s_%s_%d_*.raw", cs.Key, streamID, id))
	if err != nil {
		http.Error(w, "Unable to create temp file", http.StatusInternalServerError)
		app.report500(r, err, "unable to create temp raw file", "key", cs.Key, "func", "mediaHandler")
		return
	}
	tempRawHost := dst.Name()
	defer os.Remove(tempRawHost)
	_, err = io.Copy(dst, file)
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		http.Error(w, "Unable to save file", http.StatusInternalServerError)
		app.report500(r, err, "unable to save temp raw file", "key", cs.Key, "func", "mediaHandler")
		return
	}

	// Total retrieve time (including parsing and saving) minus the DB
	// verification, which was interleaved.
	metrics.MediaProcessingDuration.WithLabelValues("retrieve_file", cs.Key).Observe((time.Since(retrieveStart) - verifDuration).Seconds())

	// Convert to m4a. The removal is deferred before converting so a failed
	// conversion's partial output is cleaned up too.
	convertStart := time.Now()
	tempM4aHost := media.ChangeExtension(tempRawHost, ".m4a")
	defer os.Remove(tempM4aHost)
	// Under the request context: nothing is uploaded yet, so a worker that
	// hangs up loses nothing by the conversion stopping with it.
	if err := app.Media.Convert(r.Context(), tempRawHost, tempM4aHost); err != nil {
		http.Error(w, "Unable to convert media", http.StatusInternalServerError)
		app.report500(r, err, "unable to convert media", "key", cs.Key, "func", "mediaHandler")
		return
	}
	observe("convert_m4a", convertStart)

	// Use a detached context for uploads and the DB commit so they complete
	// even if the worker disconnects mid-request, but bound it: the storage
	// client sets no deadline of its own, so a hung upload would otherwise
	// hold this goroutine and its temp files for good, and every worker retry
	// of the line would add another.
	uploadCtx, cancelUpload := context.WithTimeout(context.WithoutCancel(r.Context()), app.mediaCommitTimeout)
	defer cancelUpload()
	fileID := shortuuid.New()

	uploadRawStart := time.Now()
	if err := app.uploadFile(uploadCtx, storage.RawKey(cs.Key, streamID, fileID), tempRawHost); err != nil {
		http.Error(w, "Storage Error", http.StatusInternalServerError)
		app.report500(r, app.mediaCommitErr(uploadCtx, err), "failed to upload raw file", "key", cs.Key, "func", "mediaHandler")
		return
	}
	observe("upload_raw", uploadRawStart)

	uploadM4aStart := time.Now()
	if err := app.uploadFile(uploadCtx, storage.AudioKey(cs.Key, streamID, fileID), tempM4aHost); err != nil {
		http.Error(w, "Storage Error", http.StatusInternalServerError)
		app.report500(r, app.mediaCommitErr(uploadCtx, err), "failed to upload m4a file", "key", cs.Key, "func", "mediaHandler")
		return
	}
	observe("upload_m4a", uploadM4aStart)

	// Extract a preview frame for video streams.
	stream, err := app.Store.GetStreamByID(uploadCtx, cs.Key, streamID)
	if err != nil {
		slog.Warn("failed to get stream for frame extraction", "key", cs.Key, "streamID", streamID, "err", err)
	}
	if stream != nil && stream.MediaType == "video" {
		extractFrameStart := time.Now()
		tempJpgHost := media.ChangeExtension(tempRawHost, ".jpg")
		defer os.Remove(tempJpgHost)
		if err := app.Media.ExtractFrame(uploadCtx, tempRawHost, tempJpgHost, 480); err == nil {
			observe("extract_frame", extractFrameStart)

			uploadFrameStart := time.Now()
			if err := app.uploadFile(uploadCtx, storage.FrameKey(cs.Key, streamID, fileID), tempJpgHost); err != nil {
				slog.Error("failed to upload frame", "key", cs.Key, "err", err)
			}
			observe("upload_frame", uploadFrameStart)
		}
	}

	// Mark the line's media available BEFORE responding, so a 200 means the
	// commit happened. The bounded retry covers the worker posting media for
	// a line that is still in flight to /line; it waits outside the feed lock
	// so that line can land.
	updateDbStart := time.Now()
	err = app.commitMedia(uploadCtx, cs, streamID, id, fileID)
	if errors.Is(err, store.ErrNotFound) {
		time.Sleep(500 * time.Millisecond)
		err = app.commitMedia(uploadCtx, cs, streamID, id, fileID)
	}
	observe("update_db", updateDbStart)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, app.mediaCommitErr(uploadCtx, err), "failed to set media available", "key", cs.Key, "func", "mediaHandler", "id", id)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Media received and processed successfully"))
}

// commitMedia marks a line's media available and tells viewers, in feed order
// (see channelFeed): the newMedia event carries the stream's latest available
// files, so a viewer whose sync predates the commit catches up. Errors are
// SetMediaAvailable's.
func (app *App) commitMedia(ctx context.Context, cs *ChannelState, streamID string, lineID int, fileID string) error {
	cs.lockFeed()
	defer cs.unlockFeed()

	if err := app.Store.SetMediaAvailable(ctx, cs.Key, streamID, lineID, fileID, true); err != nil {
		return err
	}
	files, err := app.Store.GetLastAvailableMediaFiles(ctx, cs.Key, streamID, 100)
	if err != nil {
		slog.Error("failed to get last available media files", "key", cs.Key, "func", "commitMedia", "err", err)
		files = map[int]string{lineID: fileID}
	}
	app.broadcastNewMedia(cs, streamID, files)
	return nil
}

// activateHandler handles an activate request from the worker.
func (app *App) activateHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	processStartTime := time.Now()

	query := r.URL.Query()
	streamID := query.Get("id")
	title := query.Get("title")
	startTime := query.Get("startTime")
	mediaType := query.Get("mediaType")

	if streamID == "" || title == "" || startTime == "" {
		http.Error(w, "Missing required parameters", http.StatusBadRequest)
		slog.Warn("invalid parameters", "key", cs.Key, "func", "activateHandler", "streamID", streamID, "title", title, "startTime", startTime)
		return
	}
	if !isValidID(streamID) {
		http.Error(w, "Invalid stream ID", http.StatusBadRequest)
		slog.Warn("invalid stream id", "key", cs.Key, "func", "activateHandler", "streamID", streamID)
		return
	}

	// Try to parse the provided startTime; if it fails, use the current time.
	startTimeUnix, err := strconv.ParseInt(startTime, 10, 64)
	if err != nil {
		slog.Warn("invalid or empty startTime received, using current system time", "key", cs.Key, "func", "activateHandler", "receivedTime", startTime)
		startTimeUnix = time.Now().Unix()
	}
	finalStartTimeStr := strconv.FormatInt(startTimeUnix, 10)

	activated, err := app.activateStream(r.Context(), cs, streamID, title, finalStartTimeStr, mediaType)
	if err != nil {
		// 5xx, never 208: both workers take 208 as "activated" and start
		// capturing. The cloud worker retries a 5xx; the reference worker
		// captures anyway, and its first line's 409 makes it /sync, which
		// creates the stream.
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to activate stream", "key", cs.Key, "func", "activateHandler", "streamID", streamID)
		return
	}

	// activateStream keeps lt_activated_streams_per_key in step with the
	// row it wrote, on every path including "already active".
	if activated {
		w.WriteHeader(http.StatusOK)
		w.Write(fmt.Appendf(nil, "%s stream successfully activated", cs.Key))
		slog.Debug("new stream activated", "key", cs.Key, "func", "activateHandler", "processingTimeMs", time.Since(processStartTime).Milliseconds(), "streamID", streamID, "title", title, "mediaType", mediaType)
	} else {
		w.WriteHeader(http.StatusAlreadyReported)
		w.Write(fmt.Appendf(nil, "%s stream is already activated", cs.Key))
		slog.Debug("id already activated", "key", cs.Key, "func", "activateHandler", "processingTimeMs", time.Since(processStartTime).Milliseconds(), "streamID", streamID)
	}
}

func (app *App) deactivateHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	processStartTime := time.Now()

	streamID := r.URL.Query().Get("id")
	if !isValidID(streamID) {
		http.Error(w, "Invalid stream ID", http.StatusBadRequest)
		slog.Warn("invalid parameters, streamID is empty or malformed", "key", cs.Key, "func", "deactivateHandler", "streamID", streamID)
		return
	}

	deactivated, err := app.deactivateStream(r.Context(), cs, streamID)
	if err != nil {
		// 5xx, never 208, so the cloud worker keeps the deactivate pending
		// and retries it rather than leaving the stream live here.
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to deactivate stream", "key", cs.Key, "func", "deactivateHandler", "streamID", streamID)
		return
	}

	if deactivated {
		w.WriteHeader(http.StatusOK)
		w.Write(fmt.Appendf(nil, "%s stream successfully deactivated", cs.Key))
		slog.Debug("deactivated stream", "key", cs.Key, "func", "deactivateHandler", "processingTimeMs", time.Since(processStartTime).Milliseconds(), "streamID", streamID)
	} else {
		w.WriteHeader(http.StatusAlreadyReported)
		w.Write(fmt.Appendf(nil, "%s stream was not deactivated", cs.Key))
		slog.Debug("id already deactivated", "key", cs.Key, "func", "deactivateHandler", "processingTimeMs", time.Since(processStartTime).Milliseconds(), "streamID", streamID)
	}
}

// workerStatusHandler records the worker's heartbeat for each channel it runs.
func (app *App) workerStatusHandler(w http.ResponseWriter, r *http.Request) {
	var req model.WorkerStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	lastSeen := time.Now().Unix()
	for _, key := range req.Keys {
		if err := app.Store.UpsertWorkerStatus(r.Context(), key, req.Version, req.BuildTime, lastSeen); err != nil {
			slog.Error("failed to upsert worker status", "key", key, "err", err)
		}
	}
	app.recordCookieStatus(r.Context(), req.CookieState, req.CookieReason, lastSeen)
	w.WriteHeader(http.StatusOK)
}

// recordCookieStatus stores the worker's YouTube cookie health and alerts the
// operator once on each healthy<->degraded transition.
//
// The alerted flag lives in the database rather than in memory so that a
// server redeploy in the middle of a cookie outage does not re-ping about an
// outage the operator already knows about - this server is redeployed often.
//
// A worker that does not report cookie health at all (an older build, or one
// with cookies disabled) leaves the stored state untouched: absence of a
// report is not evidence of a problem, and the worker-offline sweep already
// covers a worker that has gone silent.
func (app *App) recordCookieStatus(ctx context.Context, state, reason string, now int64) {
	if state == "" || state == model.CookieStateNA {
		return
	}

	previous, err := app.Store.GetCookieStatus(ctx, store.DefaultWorkerID)
	if err != nil {
		slog.Error("failed to read cookie status", "func", "recordCookieStatus", "err", err)
		return
	}

	degraded := model.CookieDegraded(state)
	next := model.CookieStatus{
		WorkerID:  store.DefaultWorkerID,
		State:     state,
		Reason:    reason,
		Since:     now,
		UpdatedAt: now,
	}
	if previous != nil {
		next.Alerted = previous.Alerted
		if previous.State == state {
			// Same state as last time: keep the original start so "degraded
			// for" is measured from the server's own first observation.
			next.Since = previous.Since
		}
	}

	switch {
	case degraded && !next.Alerted:
		slog.Error("worker youtube cookies are not authenticating",
			"func", "recordCookieStatus", "state", state, "reason", reason)
		app.Discord.NotifyCookiesInvalid(state, reason, next.Since)
		next.Alerted = true
	case !degraded && next.Alerted:
		slog.Info("worker youtube cookies are authenticating again",
			"func", "recordCookieStatus", "state", state)
		app.Discord.NotifyCookiesRecovered(time.Duration(now-next.Since) * time.Second)
		next.Alerted = false
	}

	if err := app.Store.UpsertCookieStatus(ctx, next); err != nil {
		slog.Error("failed to upsert cookie status", "func", "recordCookieStatus", "err", err)
	}
}

func (app *App) statuscheckHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	w.WriteHeader(http.StatusOK)
	w.Write(fmt.Appendf(nil, "Current number of clients: %d", cs.Hub.Connections()))
}

// IncomingStreamsResponse is returned by GET /{channel}/incoming.
type IncomingStreamsResponse struct {
	URLs []string `json:"urls"`
}

// getIncomingHandler returns the queued Pingcord URLs for a channel without
// removing them. The worker calls DELETE /{channel}/incoming once it's done
// with a URL.
func (app *App) getIncomingHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	urls, err := app.Store.GetIncomingStreams(r.Context(), cs.Key)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to get incoming streams", "key", cs.Key, "func", "getIncomingHandler")
		return
	}
	if urls == nil {
		urls = []string{}
	}
	writeJSON(w, IncomingStreamsResponse{URLs: urls})
}

// deleteIncomingHandler removes a single URL from the incoming queue. The URL
// is read from the `url` query parameter so the client doesn't need a JSON
// body. Returns 204 on success, 404 if the URL was not queued.
func (app *App) deleteIncomingHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	url := r.URL.Query().Get("url")
	if url == "" {
		http.Error(w, "Missing required parameter: url", http.StatusBadRequest)
		return
	}

	rowsAffected, err := app.Store.DeleteIncomingStream(r.Context(), cs.Key, url)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to delete incoming stream", "key", cs.Key, "func", "deleteIncomingHandler", "url", url)
		return
	}
	if rowsAffected == 0 {
		http.Error(w, "URL not queued", http.StatusNotFound)
		return
	}
	app.bumpAdminChange(cs.Key)

	slog.Info("incoming stream removed", "key", cs.Key, "func", "deleteIncomingHandler", "url", url)
	w.WriteHeader(http.StatusNoContent)
}

// RestartStatusResponse is returned by GET /{channel}/restart.
type RestartStatusResponse struct {
	Pending     bool  `json:"pending"`
	RequestedAt int64 `json:"requestedAt"`
}

// postRestartHandler marks the channel as needing a worker restart. The worker
// reads this signal on its poll loop, abandons the current stream, and calls
// DELETE /{channel}/restart to acknowledge.
func (app *App) postRestartHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	now := time.Now().Unix()
	if err := app.Store.UpsertRestartRequest(r.Context(), cs.Key, now); err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to upsert restart request", "key", cs.Key, "func", "postRestartHandler")
		return
	}
	app.bumpAdminChange(cs.Key)

	slog.Info("worker restart requested", "key", cs.Key, "func", "postRestartHandler", "requestedAt", now)
	w.WriteHeader(http.StatusNoContent)
}

// getRestartHandler returns whether a restart is pending for the channel.
// Idempotent and side-effect free.
func (app *App) getRestartHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	requestedAt, err := app.Store.GetRestartRequest(r.Context(), cs.Key)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to get restart request", "key", cs.Key, "func", "getRestartHandler")
		return
	}
	writeJSON(w, RestartStatusResponse{
		Pending:     requestedAt > 0,
		RequestedAt: requestedAt,
	})
}

// deleteRestartHandler clears the pending restart flag. The worker calls this
// once it has acted on the restart. Returns 204 if cleared, 404 if no restart
// was pending.
func (app *App) deleteRestartHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	rowsAffected, err := app.Store.DeleteRestartRequest(r.Context(), cs.Key)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		app.report500(r, err, "failed to delete restart request", "key", cs.Key, "func", "deleteRestartHandler")
		return
	}
	if rowsAffected == 0 {
		http.Error(w, "No restart pending", http.StatusNotFound)
		return
	}
	app.bumpAdminChange(cs.Key)

	slog.Info("restart request cleared", "key", cs.Key, "func", "deleteRestartHandler")
	w.WriteHeader(http.StatusNoContent)
}
