package server

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/storage"
	"live-transcript-server/internal/ws"
)

// activateStream activates a stream and notifies all clients.
// Returns true if the stream was activated and a message was sent, false if
// there was nothing to do (the stream is already the live one). A database
// error is returned rather than folded into false: the worker treats "nothing
// to do" as success and starts capturing, so a failed activation reported that
// way would leave it streaming lines into a stream that does not exist. The
// writes are ordered so that a failure part-way leaves a state that a retry of
// the same activation completes. It runs in feed order (see channelFeed), which
// also keeps two activations of the channel from interleaving.
func (app *App) activateStream(ctx context.Context, cs *ChannelState, streamID string, streamTitle string, startTime string, mediaType string) (bool, error) {
	cs.lockFeed()
	defer cs.unlockFeed()

	currentStream, err := app.Store.GetRecentStream(ctx, cs.Key)
	if err != nil {
		return false, fmt.Errorf("get recent stream: %w", err)
	}

	// If no stream exists, or the ID is different, it's a new stream
	if currentStream == nil || currentStream.StreamID != streamID {
		newStream := &model.Stream{
			ChannelID:   cs.Key,
			StreamID:    streamID,
			StreamTitle: streamTitle,
			StartTime:   startTime,
			IsLive:      true,
			MediaType:   mediaType,
		}
		if err := app.startNewStreamLocked(ctx, cs, currentStream, newStream); err != nil {
			return false, err
		}
		slog.Debug("received new stream id, sent newstream event", "key", cs.Key, "func", "activateStream", "streamID", streamID)
		return true, nil
	}

	// Same stream ID
	if currentStream.IsLive {
		// Already active. Typically the worker re-activating after a server
		// restart, or retrying. Nothing to tell viewers, but the gauge is set
		// again from the row, which costs nothing and puts it back should it
		// ever have been lost.
		publishActiveStream(cs.Key, currentStream)
		if err := app.adoptMediaType(ctx, cs, currentStream, mediaType); err != nil {
			return false, err
		}
		slog.Debug("stream is already active, skipping event", "key", cs.Key, "func", "activateStream", "streamID", streamID)
		return false, nil
	}

	// Reactivate: Update the specific stream to be live
	if err := app.Store.SetStreamLive(ctx, cs.Key, currentStream.StreamID, true); err != nil {
		return false, fmt.Errorf("set stream live: %w", err)
	}
	currentStream.IsLive = true
	publishActiveStream(cs.Key, currentStream)
	cs.Hub.Broadcast(ws.Message{
		Event: ws.EventStatus,
		Data: ws.EventStatusData{
			StreamID:    currentStream.StreamID,
			StreamTitle: currentStream.StreamTitle,
			IsLive:      currentStream.IsLive,
		},
	})
	app.bumpAdminChange(cs.Key)
	slog.Debug("reactivated existing stream, sent status event", "key", cs.Key, "func", "activateStream", "streamID", streamID)
	return true, nil
}

// adoptMediaType switches a live stream that has no lines yet to the media type
// of the worker activating it. That is a backup taking over from a worker that
// activated the stream and then produced nothing, and the two may be set up to
// capture different media. Viewers are sent the stream again: they learn its
// media type nowhere else, and with no lines there is nothing for them to lose.
// The caller holds the feed lock.
func (app *App) adoptMediaType(ctx context.Context, cs *ChannelState, stream *model.Stream, mediaType string) error {
	if mediaType == "" || mediaType == stream.MediaType {
		return nil
	}
	capture, err := app.Store.GetStreamCapture(ctx, cs.Key, stream.StreamID)
	if err != nil {
		return fmt.Errorf("get stream capture: %w", err)
	}
	if capture.HasLines {
		return nil
	}
	updated := *stream
	updated.MediaType = mediaType
	if err := app.Store.UpsertStream(ctx, &updated); err != nil {
		return fmt.Errorf("update media type: %w", err)
	}
	if updated.MediaType == stream.MediaType {
		return nil // an admin set it
	}
	cs.Hub.Broadcast(ws.Message{
		Event: ws.EventNewStream,
		Data: ws.EventNewStreamData{
			StreamID:     updated.StreamID,
			StreamTitle:  updated.StreamTitle,
			StartTime:    updated.StartTime,
			MediaType:    updated.MediaType,
			MediaBaseURL: app.Storage.GetURL(""),
			IsLive:       updated.IsLive,
		},
	})
	app.bumpAdminChange(cs.Key)
	return nil
}

// startNewStreamLocked makes ns the channel's current stream, in place of
// current (the most recent stream, or nil): it ends current if it is live,
// writes ns with an activated_time after current's, and does everything a new
// stream brings - the gauges, the operator's go-live alert, the retention
// marker and retention policy, and the newStream and pastStreams events.
// Activation uses it, and so does a /sync for a stream that has no row, which
// is how a stream whose activation never arrived gets created: skipping any of
// this there left the previous stream live and unreachable, viewers appending
// the new stream's lines to the old one's transcript, and the new stream
// without its retention marker. The caller holds the feed lock (see
// channelFeed). On error nothing about ns has been announced.
//
// The writes are ordered so that a failure part-way leaves a state that a
// retry completes.
func (app *App) startNewStreamLocked(ctx context.Context, cs *ChannelState, current *model.Stream, ns *model.Stream) error {
	// activated_time is what orders a channel's streams, so it must be
	// strictly greater than the previous stream's. A coarse clock can hand two
	// back-to-back activations the same microsecond, which would make "the
	// most recent stream" a coin toss.
	ns.ActivatedTime = time.Now().UnixMicro()
	if current != nil && ns.ActivatedTime <= current.ActivatedTime {
		ns.ActivatedTime = current.ActivatedTime + 1
	}

	// End the previous stream if it was live. This comes first and stops the
	// activation on failure: were the new stream written first, a retry would
	// find it already current and answer "nothing to do", leaving the previous
	// stream live for good.
	endedPrevious := current != nil && current.IsLive
	if endedPrevious {
		if err := app.Store.SetStreamLive(ctx, cs.Key, current.StreamID, false); err != nil {
			return fmt.Errorf("deactivate previous stream %s: %w", current.StreamID, err)
		}
	}

	if err := app.Store.UpsertStream(ctx, ns); err != nil {
		return fmt.Errorf("upsert new stream: %w", err)
	}

	// Metrics follow the database, so only now that the new stream is
	// written: a failed activation is retried, and must not have moved the
	// gauges off a stream that is still the live one. A live ns replaces the
	// channel's series; one that is not (a /sync after its capture ended)
	// leaves nothing in its place.
	metrics.ResetStreamPeriod(cs.Key)
	if endedPrevious {
		metrics.ClearActiveStream(cs.Key, current.StreamID)
	}
	publishActiveStream(cs.Key, ns)

	if ns.IsLive {
		app.Discord.NotifyStreamStart(cs.Key, ns.StreamID, ns.StreamTitle, ns.StartTime)
	}

	app.applyRetention(ctx, cs, ns.StreamID)

	// Broadcast pastStreams event if there is any
	pastStreams, err := app.Store.GetPastStreams(ctx, cs.Key, ns.StreamID)
	if err != nil {
		slog.Error("failed to get past streams for broadcast", "key", cs.Key, "func", "startNewStreamLocked", "err", err)
	} else {
		// an empty slice will be a nil pointer (null in the json message)
		// client should be able to interpret a null array as empty.
		cs.Hub.Broadcast(ws.Message{
			Event: ws.EventPastStreams,
			Data:  ws.EventPastStreamsData{Streams: pastStreams},
		})
	}
	cs.Hub.Broadcast(ws.Message{
		Event: ws.EventNewStream,
		Data: ws.EventNewStreamData{
			StreamID:     ns.StreamID,
			StreamTitle:  ns.StreamTitle,
			StartTime:    ns.StartTime,
			MediaType:    ns.MediaType,
			MediaBaseURL: app.Storage.GetURL(""),
			IsLive:       ns.IsLive,
		},
	})
	app.bumpAdminChange(cs.Key)
	return nil
}

// remoteRetentionTimeout bounds the background object-storage work started by
// an activation. The S3 client sets no deadline of its own, so without one a
// hung call would hold the goroutine until shutdown.
const remoteRetentionTimeout = 5 * time.Minute

// applyRetention enforces the per-channel stream retention policy after a new
// stream is activated.
//
// Local storage: keep the active stream plus NumPastStreams others (by
// activated_time), delete the rest from the DB and disk.
//
// Object storage (R2): the bucket's lifecycle rules delete old objects. Here
// we write the new stream's retention marker, so the lifecycle rule ages this
// stream out like any other even if it never stores media, and reconcile the
// DB by dropping streams that have aged out, under the same rule as the
// periodic sweep (see remotePruneCandidate). Both run in the background: they
// are a few sequential bucket requests, and the worker's activate request
// should not wait on them.
func (app *App) applyRetention(ctx context.Context, cs *ChannelState, activeStreamID string) {
	if !app.Storage.IsLocal() {
		started := app.goBackground(func() {
			bgCtx, cancel := context.WithTimeout(app.ctx, remoteRetentionTimeout)
			defer cancel()
			app.writeRetentionMarker(bgCtx, cs.Key, activeStreamID)
			app.pruneRemoteChannel(bgCtx, cs, activeStreamID)
		})
		if !started {
			slog.Warn("shutting down, skipping retention marker and reconcile", "key", cs.Key, "func", "applyRetention", "streamID", activeStreamID)
		}
		return
	}

	allStreams, err := app.Store.GetAllStreams(ctx, cs.Key)
	if err != nil {
		slog.Error("failed to get all streams for rotation", "key", cs.Key, "err", err)
		return
	}

	pastStreamsKept := 0
	for _, stream := range allStreams {
		// Always keep the specific active stream we just activated/reactivated
		if stream.StreamID == activeStreamID {
			continue
		}
		if pastStreamsKept < cs.NumPastStreams {
			pastStreamsKept++
			continue
		}

		if err := app.Store.DeleteStreamCascade(ctx, cs.Key, stream.StreamID); err != nil {
			slog.Error("failed to delete stream from db", "key", cs.Key, "streamID", stream.StreamID, "err", err)
			continue
		}
		app.deleteStreamStorageAsync(cs.Key, stream.StreamID)
	}
}

// writeRetentionMarker stores the stream's retention marker (see
// storage.RetentionMarkerKey). Best-effort: without it a stream that stores
// no media is kept for remotePruneNoneMinAge instead of following the
// lifecycle rule, which is no reason to fail the activation.
func (app *App) writeRetentionMarker(ctx context.Context, channelKey, streamID string) {
	key := storage.RetentionMarkerKey(channelKey, streamID)
	body := fmt.Sprintf("stream %s/%s activated at %s\n", channelKey, streamID, time.Now().UTC().Format(time.RFC3339))
	if _, err := app.Storage.Save(ctx, key, strings.NewReader(body), int64(len(body))); err != nil {
		slog.Warn("failed to write stream retention marker", "key", channelKey, "func", "writeRetentionMarker", "streamID", streamID, "storageKey", key, "err", err)
		return
	}
	slog.Debug("wrote stream retention marker", "key", channelKey, "func", "writeRetentionMarker", "streamID", streamID, "storageKey", key)
}

// deleteStreamStorageAsync removes a stream's media folder from storage in the
// background so request handlers don't block on bulk deletes.
func (app *App) deleteStreamStorageAsync(channelKey, streamID string) {
	storageKey := storage.StreamPrefix(channelKey, streamID)
	app.wg.Add(1)
	go func() {
		defer app.wg.Done()
		slog.Info("deleting old stream storage (async)", "key", channelKey, "storageKey", storageKey)
		if err := app.Storage.DeleteFolder(context.Background(), storageKey); err != nil {
			slog.Error("failed to delete stream folder from storage", "key", channelKey, "storageKey", storageKey, "err", err)
		} else {
			slog.Info("successfully deleted old stream storage", "key", channelKey, "storageKey", storageKey)
		}
	}()
}

// broadcastPastStreams sends the channel's current past-stream list to every
// connected client. The list carries each stream's metadata, so this is also
// how an edit to a past stream's details reaches viewers. Best-effort: a read
// failure is logged and skipped rather than failing the caller's operation.
// The caller holds the feed lock (see channelFeed).
func (app *App) broadcastPastStreams(ctx context.Context, cs *ChannelState) {
	// One stream is held out of the list as the channel's current one. Normally
	// that is the most recently activated stream, which is what clients are
	// sent on connect - but an admin can mark an older stream live, and then
	// holding out the newest one would leave the live stream filtered out by
	// is_live and the list empty. So the live stream wins when they differ.
	streams, err := app.Store.GetAllStreams(ctx, cs.Key) // ordered by activated_time, newest first
	if err != nil {
		slog.Error("failed to get streams for past-stream broadcast", "key", cs.Key, "err", err)
		return
	}
	excludeID := ""
	if len(streams) > 0 {
		excludeID = streams[0].StreamID
	}
	for _, stream := range streams {
		if stream.IsLive {
			excludeID = stream.StreamID
			break
		}
	}

	pastStreams, err := app.Store.GetPastStreams(ctx, cs.Key, excludeID)
	if err != nil {
		slog.Error("failed to get past streams for broadcast", "key", cs.Key, "err", err)
		return
	}
	cs.Hub.Broadcast(ws.Message{
		Event: ws.EventPastStreams,
		Data:  ws.EventPastStreamsData{Streams: pastStreams},
	})
}

// deactivateStream deactivates a stream and notifies all clients.
// Returns true if the stream was deactivated and a message was sent, false if
// there was nothing to do (not the current stream, or not live). A database
// error is returned rather than folded into false, so the worker retries
// instead of believing the stream ended while it stays live here. It runs in
// feed order (see channelFeed).
func (app *App) deactivateStream(ctx context.Context, cs *ChannelState, streamID string) (bool, error) {
	cs.lockFeed()
	defer cs.unlockFeed()
	return app.deactivateStreamLocked(ctx, cs, streamID)
}

// deactivateStreamLocked is deactivateStream for a caller holding the feed lock.
func (app *App) deactivateStreamLocked(ctx context.Context, cs *ChannelState, streamID string) (bool, error) {
	currentStream, err := app.Store.GetRecentStream(ctx, cs.Key)
	if err != nil {
		return false, fmt.Errorf("get recent stream: %w", err)
	}

	if currentStream == nil || currentStream.StreamID != streamID || !currentStream.IsLive {
		return false, nil
	}

	if err := app.Store.SetStreamLive(ctx, cs.Key, streamID, false); err != nil {
		return false, fmt.Errorf("set stream not live: %w", err)
	}
	// After the write, so a failed (and retried) deactivation leaves the
	// stream on the dashboard while it is still live here.
	metrics.ClearActiveStream(cs.Key, streamID)

	slog.Debug("deactivating stream", "key", cs.Key, "func", "deactivateStream", "activeID", streamID)
	cs.Hub.Broadcast(ws.Message{
		Event: ws.EventStatus,
		Data: ws.EventStatusData{
			StreamID:    currentStream.StreamID,
			StreamTitle: currentStream.StreamTitle,
			IsLive:      false,
		},
	})
	app.bumpAdminChange(cs.Key)
	return true, nil
}

// removeStream deletes a stream's metadata and transcript from the DB and
// clears the Prometheus activation metric. If deleteMedia is true, it also
// asynchronously removes the stream's media folder from storage; otherwise
// the media files are left intact (useful for local testing against shared
// storage). On success, broadcasts a deletedStream event to all WebSocket
// clients for the channel so they can drop the stream from local state. It runs
// in feed order (see channelFeed).
func (app *App) removeStream(ctx context.Context, cs *ChannelState, stream *model.Stream, deleteMedia bool) error {
	cs.lockFeed()
	defer cs.unlockFeed()

	if err := app.Store.DeleteStreamCascade(ctx, cs.Key, stream.StreamID); err != nil {
		return fmt.Errorf("delete stream: %w", err)
	}
	metrics.ClearActiveStream(cs.Key, stream.StreamID)

	// Notify connected clients. Done after the DB delete succeeds so we never
	// announce a deletion that didn't actually happen.
	cs.Hub.Broadcast(ws.Message{
		Event: ws.EventDeletedStream,
		Data: ws.EventDeletedStreamData{
			StreamID:    stream.StreamID,
			StreamTitle: stream.StreamTitle,
			WasLive:     stream.IsLive,
		},
	})

	if deleteMedia {
		app.deleteStreamStorageAsync(cs.Key, stream.StreamID)
	}
	return nil
}

// broadcastNewLine sends a new line to all clients. If newLine is nil, the
// last line from the database is used. The caller holds the feed lock (see
// channelFeed).
func (app *App) broadcastNewLine(ctx context.Context, cs *ChannelState, activeID string, uploadTime int64, newLine *model.Line) {
	if newLine == nil {
		lastLine, err := app.Store.GetLastLine(ctx, cs.Key, activeID)
		if err != nil {
			slog.Error("failed to get last line for refresh", "key", cs.Key, "err", err)
			return
		}
		newLine = lastLine
	}
	if newLine == nil {
		return
	}

	cs.Hub.Broadcast(ws.Message{
		Event: ws.EventNewLine,
		Data: ws.EventNewLineData{
			LineID:      newLine.ID,
			Timestamp:   newLine.Timestamp,
			UploadTime:  uploadTime,
			Segments:    newLine.Segments,
			VodAccurate: newLine.VodAccurate,
		},
	})
}

// broadcastNewMedia sends a newMedia event to all clients with the map of
// latest available media files. The caller holds the feed lock (see
// channelFeed).
func (app *App) broadcastNewMedia(cs *ChannelState, streamID string, files map[int]string) {
	cs.Hub.Broadcast(ws.Message{
		Event: ws.EventNewMedia,
		Data: ws.EventNewMediaData{
			StreamID: streamID,
			Files:    files,
		},
	})
}

// publishActiveStream points the channel's lt_activated_streams_per_key series
// at stream, if it is live, replacing whatever series the channel had. The
// values come from the stream row, so call it with the row as just written.
// The caller holds the channel's feed lock, which is what keeps two updates of
// the same channel's series from interleaving (or Init, before anything else
// runs).
func publishActiveStream(key string, stream *model.Stream) {
	if stream == nil || !stream.IsLive {
		return
	}
	metrics.SetActiveStream(key, stream.StreamID, stream.StreamTitle, streamStartSeconds(stream))
}

// streamStartSeconds is the stream's start time in unix seconds, as the
// activation gauge reports it. The worker sends start_time as unix seconds,
// and activate falls back to the clock for anything else, but /sync stores it
// as given: an unusable one falls back to the activation time, which is when
// this server first saw the stream.
func streamStartSeconds(stream *model.Stream) float64 {
	if start, err := strconv.ParseInt(stream.StartTime, 10, 64); err == nil && start > 0 {
		return float64(start)
	}
	if stream.ActivatedTime > 0 {
		return float64(time.UnixMicro(stream.ActivatedTime).Unix())
	}
	return float64(time.Now().Unix())
}

// restoreActiveStreams rebuilds lt_activated_streams_per_key from the
// database at startup. The gauge lives in memory and the worker does not
// re-activate a stream it is already capturing (or gets "already active" if
// it does), so without this a stream live across a redeploy vanished from the
// dashboard for the rest of its run. Best-effort: a read failure costs only
// the gauge.
func (app *App) restoreActiveStreams(ctx context.Context) {
	for _, cs := range app.Channels {
		stream, err := app.Store.GetRecentStream(ctx, cs.Key)
		if err != nil {
			slog.Warn("failed to read the current stream to restore its activation metric", "key", cs.Key, "func", "restoreActiveStreams", "err", err)
			continue
		}
		publishActiveStream(cs.Key, stream)
	}
}
