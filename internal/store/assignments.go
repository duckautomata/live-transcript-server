package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"live-transcript-server/internal/model"
)

// Worker assignment: which workers offer to run which channels, which one of
// them each channel is on, and which one captured each stream. The rules are
// in server/assignment.go; this file only stores what they decide. It is all
// persisted, because a server redeploy in the middle of a stream must not hand
// the channel to another worker.

// createAssignmentTables creates the worker assignment tables.
func createAssignmentTables(db *sql.DB) error {
	for _, t := range []struct{ name, ddl string }{
		// workers holds what is true of a worker whatever the channel.
		{"workers", `
		CREATE TABLE IF NOT EXISTS workers (
			worker_id TEXT PRIMARY KEY,
			version TEXT NOT NULL DEFAULT '',
			build_time TEXT NOT NULL DEFAULT '',
			last_seen INTEGER NOT NULL DEFAULT 0,
			paused INTEGER NOT NULL DEFAULT 0,
			problem TEXT NOT NULL DEFAULT '',
			offline_alerted INTEGER NOT NULL DEFAULT 0
		);`},
		// channel_workers is every worker that offers to run each channel.
		// Version and last_seen are repeated per channel because workers that
		// do not name themselves all share one worker_id while serving
		// different channels.
		{"channel_workers", `
		CREATE TABLE IF NOT EXISTS channel_workers (
			channel_key TEXT NOT NULL,
			worker_id TEXT NOT NULL,
			version TEXT NOT NULL DEFAULT '',
			build_time TEXT NOT NULL DEFAULT '',
			last_seen INTEGER NOT NULL,
			PRIMARY KEY (channel_key, worker_id)
		);`},
		// channel_assignments is the one worker each channel is on, and how
		// far along starting the current stream is. preferred is the admin's
		// choice; empty means the config's.
		{"channel_assignments", `
		CREATE TABLE IF NOT EXISTS channel_assignments (
			channel_key TEXT PRIMARY KEY,
			preferred TEXT NOT NULL DEFAULT '',
			worker_id TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '',
			assigned_at INTEGER NOT NULL DEFAULT 0,
			attempt_key TEXT NOT NULL DEFAULT '',
			attempt_started_at INTEGER NOT NULL DEFAULT 0,
			attempt_turn_at INTEGER NOT NULL DEFAULT 0,
			attempt_failed TEXT NOT NULL DEFAULT '[]',
			attempt_waited INTEGER NOT NULL DEFAULT 0,
			attempt_forced INTEGER NOT NULL DEFAULT 0,
			attempt_over INTEGER NOT NULL DEFAULT 0
		);`},
	} {
		if _, err := db.Exec(t.ddl); err != nil {
			return fmt.Errorf("error creating %s table: %w", t.name, err)
		}
	}
	// The worker that produced the stream's first line. Empty until there is
	// one, and for a worker that does not name itself.
	return ensureColumn(db, "streams", "worker_id", "TEXT NOT NULL DEFAULT ''")
}

// RecordWorkerHeartbeat stores a worker's heartbeat: that it is up, what it
// says is wrong with it (empty for nothing), and which channels it offers to
// run. With exclusive set, channels is the whole list, and any other channel
// the worker offered before is withdrawn.
func (s *Store) RecordWorkerHeartbeat(ctx context.Context, w model.Worker, channels []string, exclusive bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
	INSERT INTO workers (worker_id, version, build_time, last_seen, problem)
	VALUES (?, ?, ?, ?, ?)
	ON CONFLICT(worker_id) DO UPDATE SET
		version = excluded.version,
		build_time = excluded.build_time,
		last_seen = excluded.last_seen,
		problem = excluded.problem;
	`, w.ID, w.Version, w.BuildTime, w.LastSeen, w.Problem); err != nil {
		return err
	}
	if exclusive {
		// Everything this heartbeat does not list is older than it.
		if _, err := tx.ExecContext(ctx, "UPDATE channel_workers SET last_seen = -1 WHERE worker_id = ?", w.ID); err != nil {
			return err
		}
	}
	for _, key := range channels {
		if _, err := tx.ExecContext(ctx, `
		INSERT INTO channel_workers (channel_key, worker_id, version, build_time, last_seen)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(channel_key, worker_id) DO UPDATE SET
			version = excluded.version,
			build_time = excluded.build_time,
			last_seen = excluded.last_seen;
		`, key, w.ID, w.Version, w.BuildTime, w.LastSeen); err != nil {
			return err
		}
	}
	if exclusive {
		if _, err := tx.ExecContext(ctx, "DELETE FROM channel_workers WHERE worker_id = ? AND last_seen = -1", w.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteStaleChannelWorkers withdraws every channel no heartbeat has listed
// since before. Workers without a name share one, so a heartbeat of theirs
// cannot say which channels are no longer offered; this is what drops those.
func (s *Store) DeleteStaleChannelWorkers(ctx context.Context, before int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM channel_workers WHERE last_seen < ?", before)
	return err
}

// GetWorkers returns every known worker, by name.
func (s *Store) GetWorkers(ctx context.Context) ([]model.Worker, error) {
	rows, err := s.db.QueryContext(ctx, `
	SELECT worker_id, version, build_time, last_seen, paused, problem, offline_alerted
	FROM workers ORDER BY worker_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Worker
	for rows.Next() {
		var w model.Worker
		if err := rows.Scan(&w.ID, &w.Version, &w.BuildTime, &w.LastSeen, &w.Paused, &w.Problem, &w.OfflineAlerted); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetChannelWorkers returns the workers offering to run a channel, by name.
// Version, build time and last seen are the ones reported for this channel.
// Problem falls back to the worker's YouTube cookies when it has reported them
// signed out as recently as its last heartbeat.
func (s *Store) GetChannelWorkers(ctx context.Context, channelKey string) ([]model.Worker, error) {
	rows, err := s.db.QueryContext(ctx, `
	SELECT cw.worker_id, cw.version, cw.build_time, cw.last_seen,
		COALESCE(w.paused, 0), COALESCE(w.problem, ''),
		COALESCE(c.state, ''), COALESCE(c.updated_at, 0)
	FROM channel_workers cw
	LEFT JOIN workers w ON w.worker_id = cw.worker_id
	LEFT JOIN worker_cookie_status c ON c.worker_id = cw.worker_id
	WHERE cw.channel_key = ? ORDER BY cw.worker_id`, channelKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Worker
	for rows.Next() {
		var w model.Worker
		var cookieState string
		var cookieAt int64
		if err := rows.Scan(&w.ID, &w.Version, &w.BuildTime, &w.LastSeen, &w.Paused, &w.Problem, &cookieState, &cookieAt); err != nil {
			return nil, err
		}
		// A worker that stops reporting its cookies (restarted with a new
		// jar, or with cookies turned off) leaves the old row behind.
		if w.Problem == "" && model.CookieDegraded(cookieState) && cookieAt >= w.LastSeen {
			w.Problem = "YouTube cookies are signed out (" + cookieState + ")"
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// SetWorkerPaused pauses or resumes a worker. Returns an error wrapping
// ErrNotFound for a worker the server does not know.
func (s *Store) SetWorkerPaused(ctx context.Context, workerID string, paused bool) error {
	return s.updateWorker(ctx, workerID, "UPDATE workers SET paused = ? WHERE worker_id = ?", paused, workerID)
}

// SetWorkerOfflineAlerted records whether the operator has been told that a
// worker is offline.
func (s *Store) SetWorkerOfflineAlerted(ctx context.Context, workerID string, alerted bool) error {
	return s.updateWorker(ctx, workerID, "UPDATE workers SET offline_alerted = ? WHERE worker_id = ?", alerted, workerID)
}

func (s *Store) updateWorker(ctx context.Context, workerID, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("worker %s: %w", workerID, ErrNotFound)
	}
	return nil
}

// DeleteWorker forgets a worker: it no longer counts for any channel until it
// reports again. The streams it captured stay its own.
func (s *Store) DeleteWorker(ctx context.Context, workerID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"DELETE FROM channel_workers WHERE worker_id = ?",
		"DELETE FROM worker_cookie_status WHERE worker_id = ?",
		"DELETE FROM workers WHERE worker_id = ?",
	} {
		if _, err := tx.ExecContext(ctx, q, workerID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetAssignment returns a channel's assignment. A channel that never had one
// gets the zero assignment, with only its key set.
func (s *Store) GetAssignment(ctx context.Context, channelKey string) (model.Assignment, error) {
	a := model.Assignment{ChannelKey: channelKey}
	var failed string
	err := s.db.QueryRowContext(ctx, `
	SELECT preferred, worker_id, reason, assigned_at,
		attempt_key, attempt_started_at, attempt_turn_at, attempt_failed, attempt_waited, attempt_forced, attempt_over
	FROM channel_assignments WHERE channel_key = ?`, channelKey).Scan(
		&a.Preferred, &a.WorkerID, &a.Reason, &a.AssignedAt,
		&a.AttemptKey, &a.AttemptStartedAt, &a.AttemptTurnAt, &failed, &a.AttemptWaited, &a.AttemptForced, &a.AttemptOver)
	if err == sql.ErrNoRows {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal([]byte(failed), &a.AttemptFailed); err != nil {
		return a, fmt.Errorf("decode failed workers of %s: %w", channelKey, err)
	}
	return a, nil
}

// SaveAssignment writes a channel's assignment.
func (s *Store) SaveAssignment(ctx context.Context, a model.Assignment) error {
	if a.AttemptFailed == nil {
		a.AttemptFailed = []model.StartFailure{}
	}
	failed, err := json.Marshal(a.AttemptFailed)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
	INSERT INTO channel_assignments (channel_key, preferred, worker_id, reason, assigned_at,
		attempt_key, attempt_started_at, attempt_turn_at, attempt_failed, attempt_waited, attempt_forced, attempt_over)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(channel_key) DO UPDATE SET
		preferred = excluded.preferred,
		worker_id = excluded.worker_id,
		reason = excluded.reason,
		assigned_at = excluded.assigned_at,
		attempt_key = excluded.attempt_key,
		attempt_started_at = excluded.attempt_started_at,
		attempt_turn_at = excluded.attempt_turn_at,
		attempt_failed = excluded.attempt_failed,
		attempt_waited = excluded.attempt_waited,
		attempt_forced = excluded.attempt_forced,
		attempt_over = excluded.attempt_over;
	`, a.ChannelKey, a.Preferred, a.WorkerID, a.Reason, a.AssignedAt,
		a.AttemptKey, a.AttemptStartedAt, a.AttemptTurnAt, string(failed), a.AttemptWaited, a.AttemptForced, a.AttemptOver)
	return err
}

// StreamCapture is what a stream's row and transcript say about who captured
// it.
type StreamCapture struct {
	Exists   bool
	WorkerID string // empty: nobody yet, or a worker without a name
	HasLines bool
}

// GetStreamCapture returns who captured a stream, and whether it has any
// lines. A stream without a row is the zero value.
func (s *Store) GetStreamCapture(ctx context.Context, channelKey, streamID string) (StreamCapture, error) {
	var c StreamCapture
	err := s.db.QueryRowContext(ctx, `
	SELECT worker_id, EXISTS(SELECT 1 FROM transcripts WHERE channel_id = ?1 AND stream_id = ?2)
	FROM streams WHERE channel_id = ?1 AND stream_id = ?2`, channelKey, streamID).Scan(&c.WorkerID, &c.HasLines)
	if err == sql.ErrNoRows {
		return StreamCapture{}, nil
	}
	if err != nil {
		return StreamCapture{}, err
	}
	c.Exists = true
	return c, nil
}

// SetStreamWorker records the worker that captured a stream. The first one
// recorded stays.
func (s *Store) SetStreamWorker(ctx context.Context, channelKey, streamID, workerID string) error {
	_, err := s.db.ExecContext(ctx, `
	UPDATE streams SET worker_id = ? WHERE channel_id = ? AND stream_id = ? AND worker_id = ''`, workerID, channelKey, streamID)
	return err
}

// GetStreamWorkers returns the worker that captured each of a channel's
// streams, by stream ID, leaving out streams with none recorded.
func (s *Store) GetStreamWorkers(ctx context.Context, channelKey string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT stream_id, worker_id FROM streams WHERE channel_id = ? AND worker_id != ''", channelKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var streamID, workerID string
		if err := rows.Scan(&streamID, &workerID); err != nil {
			return nil, err
		}
		out[streamID] = workerID
	}
	return out, rows.Err()
}
