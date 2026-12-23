package server

import (
	"context"
	"log/slog"
	"time"

	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/storage"
)

// workerActiveWindow is how recently a worker must have been seen to be
// considered active - shared by the public /status endpoint, the admin info
// endpoint, and the offline-alert sweep.
const workerActiveWindow = 5 * time.Minute

// StartMaintenanceLoop starts the periodic background sweeps: orphaned
// transcript cleanup, R2 DB/storage reconciliation, worker liveness alerts,
// channel-to-worker assignment, and incoming-queue TTL cleanup. All loops stop when the app context is
// canceled.
func (app *App) StartMaintenanceLoop() {
	slog.Info("starting maintenance loop", "func", "StartMaintenanceLoop", "storage_is_local", app.Storage.IsLocal())

	app.runPeriodic(12*time.Hour, true, app.databaseCleanup)
	if !app.Storage.IsLocal() {
		app.runPeriodic(4*time.Hour, true, app.pruneExpiredStreams)
	}
	app.runPeriodic(2*time.Hour, false, app.checkWorkerStatus)
	app.runPeriodic(assignmentInterval, true, app.updateAssignments)
	app.runPeriodic(15*time.Minute, true, app.cleanupIncomingStreams)
	app.runPeriodic(12*time.Hour, false, app.cleanupDetections)
	app.runPeriodic(6*time.Hour, false, app.cleanupSessions)
}

// runPeriodic runs fn every interval until the app context is canceled. When
// immediately is true, fn also runs once right away.
func (app *App) runPeriodic(interval time.Duration, immediately bool, fn func()) {
	app.wg.Add(1)
	go func() {
		defer app.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		if immediately {
			fn()
		}
		for {
			select {
			case <-ticker.C:
				fn()
			case <-app.ctx.Done():
				return
			}
		}
	}()
}

// cleanupIncomingStreams removes Pingcord-queued URLs that have aged past the
// configured TTL. This is the safety net for the case where a stream URL was
// announced but no worker ever consumed it.
func (app *App) cleanupIncomingStreams() {
	cutoff := time.Now().Add(-app.IncomingStreamTTL).Unix()
	removed, err := app.Store.CleanupExpiredIncomingStreams(context.Background(), cutoff)
	if err != nil {
		slog.Error("failed to cleanup expired incoming streams", "func", "cleanupIncomingStreams", "err", err)
		return
	}
	if removed > 0 {
		slog.Info("removed expired incoming streams", "func", "cleanupIncomingStreams", "count", removed, "ttl", app.IncomingStreamTTL.String())
	}
}

// checkWorkerStatus logs an error and pings Discord if any workers have been
// inactive for more than workerActiveWindow.
func (app *App) checkWorkerStatus() {
	ctx := context.Background()

	workers, err := app.Store.GetAllWorkerStatus(ctx)
	if err != nil {
		slog.Error("failed to get worker status for monitoring", "err", err)
		return
	}

	now := time.Now().Unix()
	for _, w := range workers {
		if w.ChannelKey != "test" && w.ChannelKey != "dev" && now-w.LastSeen >= int64(workerActiveWindow.Seconds()) {
			lastSeenTime := time.Unix(w.LastSeen, 0).Format(time.RFC3339)
			timeAgo := (time.Duration(now-w.LastSeen) * time.Second).String()
			slog.Error("worker is not active", "key", w.ChannelKey, "last_seen", lastSeenTime, "time_ago", timeAgo)
			app.Discord.NotifyWorkerOffline(w.ChannelKey, w.LastSeen)
		}
	}
}

// databaseCleanup removes transcript lines for streams that no longer exist in
// the database.
func (app *App) databaseCleanup() {
	slog.Debug("starting database cleanup", "func", "databaseCleanup")
	if err := app.Store.CleanupOrphanedTranscripts(context.Background()); err != nil {
		slog.Error("failed to cleanup orphaned transcripts", "func", "databaseCleanup", "err", err)
	}
}

const (
	// remotePruneMinAge is how old a stream must be before an empty raw/
	// prefix is taken to mean the bucket's lifecycle rule aged it out. A
	// younger stream may simply not have uploaded anything yet, or its marker
	// write may have failed.
	remotePruneMinAge = 24 * time.Hour

	// remotePruneNoneMinAge is the floor for mediaType "none" streams, which
	// store no media. Streams started since the retention marker was added
	// have a marker under raw/ and follow the lifecycle rule like any other
	// stream; this floor keeps the ones started before it (which have no
	// marker, so always look aged out) for the R2 lifecycle window.
	remotePruneNoneMinAge = 7 * 24 * time.Hour
)

// remotePruneCandidate reports whether a stream is old enough for the R2
// reconcile to probe its raw/ prefix and, finding it empty, delete it. It is
// the single rule shared by the periodic sweep and the reconcile that runs
// when a new stream starts, so the two can never disagree about which streams
// are safe to drop.
func remotePruneCandidate(stream model.Stream, now time.Time) bool {
	age := now.Sub(time.UnixMicro(stream.ActivatedTime))
	if age < remotePruneMinAge {
		return false
	}
	if stream.MediaType == "none" && age < remotePruneNoneMinAge {
		return false
	}
	return true
}

// pruneExpiredStreams checks R2 storage for missing streams and removes them
// from the database.
func (app *App) pruneExpiredStreams() {
	slog.Debug("starting prune expired streams sweep", "func", "pruneExpiredStreams")
	ctx := context.Background()

	for _, cs := range app.Channels {
		app.pruneRemoteChannel(ctx, cs, "")
	}
}

// pruneRemoteChannel deletes from the database every stream of the channel
// that remotePruneCandidate allows and whose raw/ prefix is empty in object
// storage, then rebroadcasts the past-stream list if anything went. keepID
// names a stream to leave alone regardless (the one just activated), or is
// empty.
func (app *App) pruneRemoteChannel(ctx context.Context, cs *ChannelState, keepID string) {
	streams, err := app.Store.GetAllStreams(ctx, cs.Key)
	if err != nil {
		slog.Error("failed to get streams for pruning", "key", cs.Key, "func", "pruneRemoteChannel", "err", err)
		return
	}

	now := time.Now()
	updatesMade := false
	// The first (most recent) stream is included because it's possible the
	// active stream itself was deleted in R2: this happens when no new
	// streams have started and all media has aged out.
	for _, stream := range streams {
		if stream.StreamID == keepID || !remotePruneCandidate(stream, now) {
			continue
		}

		// Probe raw/ because it is written from the moment the stream starts
		// (the retention marker, then every chunk). A clip created days later
		// would keep the clips/ folder alive and delay pruning if we probed
		// the stream root instead.
		exists, err := app.Storage.StreamExists(ctx, storage.RawPrefix(cs.Key, stream.StreamID))
		if err != nil {
			slog.Error("Pruning: check failed", "key", cs.Key, "func", "pruneRemoteChannel", "streamID", stream.StreamID, "err", err)
			continue
		}
		if !exists {
			slog.Info("Pruning: stream missing in R2, deleting from db", "key", cs.Key, "func", "pruneRemoteChannel", "streamID", stream.StreamID)
			if err := app.deletePrunedStream(ctx, cs, stream.StreamID); err != nil {
				slog.Error("Pruning: failed to delete stream", "key", cs.Key, "func", "pruneRemoteChannel", "streamID", stream.StreamID, "err", err)
				continue
			}
			updatesMade = true
		}
	}

	if updatesMade {
		app.announcePrunedStreams(ctx, cs)
	}
}

// deletePrunedStream deletes a stream the reconcile found aged out, in feed
// order (see channelFeed): it may be the stream new viewers are synced to.
// Only the delete holds the lock - never the bucket probe before it.
func (app *App) deletePrunedStream(ctx context.Context, cs *ChannelState, streamID string) error {
	cs.lockFeed()
	defer cs.unlockFeed()
	if err := app.Store.DeleteStreamCascade(ctx, cs.Key, streamID); err != nil {
		return err
	}
	// The reconcile does not skip a live stream (one left live by a worker
	// that never deactivated it ages out like any other), so its gauge has
	// to go with its row.
	metrics.ClearActiveStream(cs.Key, streamID)
	return nil
}

// announcePrunedStreams broadcasts the past-stream list the reconcile left, in
// feed order.
func (app *App) announcePrunedStreams(ctx context.Context, cs *ChannelState) {
	cs.lockFeed()
	defer cs.unlockFeed()
	app.broadcastPastStreams(ctx, cs)
}
