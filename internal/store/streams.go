package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"live-transcript-server/internal/model"
)

// GetRecentStream returns the stream with the most recent activated_time.
// Returns nil, nil if no stream is found.
func (s *Store) GetRecentStream(ctx context.Context, channelID string) (*model.Stream, error) {
	row := s.db.QueryRowContext(ctx, "SELECT channel_id, stream_id, stream_title, start_time, is_live, media_type, activated_time FROM streams WHERE channel_id = ? ORDER BY activated_time DESC, rowid DESC LIMIT 1", channelID)
	var st model.Stream
	err := row.Scan(&st.ChannelID, &st.StreamID, &st.StreamTitle, &st.StartTime, &st.IsLive, &st.MediaType, &st.ActivatedTime)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	return &st, nil
}

// GetStreamByID returns a specific stream by channelID and streamID.
// Returns nil, nil if no stream is found.
func (s *Store) GetStreamByID(ctx context.Context, channelID string, streamID string) (*model.Stream, error) {
	row := s.db.QueryRowContext(ctx, "SELECT channel_id, stream_id, stream_title, start_time, is_live, media_type, activated_time FROM streams WHERE channel_id = ? AND stream_id = ?", channelID, streamID)
	var st model.Stream
	err := row.Scan(&st.ChannelID, &st.StreamID, &st.StreamTitle, &st.StartTime, &st.IsLive, &st.MediaType, &st.ActivatedTime)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// GetAllStreams retrieves all streams for a channel, ordered by activated_time descending.
func (s *Store) GetAllStreams(ctx context.Context, channelID string) ([]model.Stream, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT channel_id, stream_id, stream_title, start_time, is_live, media_type, activated_time FROM streams WHERE channel_id = ? ORDER BY activated_time DESC, rowid DESC", channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var streams []model.Stream
	for rows.Next() {
		var st model.Stream
		if err := rows.Scan(&st.ChannelID, &st.StreamID, &st.StreamTitle, &st.StartTime, &st.IsLive, &st.MediaType, &st.ActivatedTime); err != nil {
			return nil, err
		}
		streams = append(streams, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return streams, nil
}

// GetPastStreams retrieves all inactive streams for a channel, ordered by activated_time descending.
func (s *Store) GetPastStreams(ctx context.Context, channelID string, excludeStreamID string) ([]model.Stream, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT channel_id, stream_id, stream_title, start_time, is_live, media_type, activated_time FROM streams WHERE channel_id = ? AND is_live = 0 AND stream_id != ? ORDER BY activated_time DESC, rowid DESC", channelID, excludeStreamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var streams []model.Stream
	for rows.Next() {
		var st model.Stream
		if err := rows.Scan(&st.ChannelID, &st.StreamID, &st.StreamTitle, &st.StartTime, &st.IsLive, &st.MediaType, &st.ActivatedTime); err != nil {
			return nil, err
		}
		streams = append(streams, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return streams, nil
}

// DeleteStream deletes a specific stream from the database.
func (s *Store) DeleteStream(ctx context.Context, channelID string, streamID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM streams WHERE channel_id = ? AND stream_id = ?", channelID, streamID)
	return err
}

// DeleteStreamCascade deletes a stream and all of its transcript lines in a
// single transaction, so a crash between the two deletes cannot orphan lines.
func (s *Store) DeleteStreamCascade(ctx context.Context, channelID string, streamID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "DELETE FROM streams WHERE channel_id = ? AND stream_id = ?", channelID, streamID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM transcripts WHERE channel_id = ? AND stream_id = ?", channelID, streamID); err != nil {
		return err
	}

	return tx.Commit()
}

// The bits of streams.edited_fields: which of a stream's details an admin has
// edited (UpdateStream). The worker's copy of the stream never learns of an
// edit, so UpsertStream - the worker's activate and /sync - leaves an edited
// field as the admin set it rather than revert it to what the worker first
// saw.
const (
	editedTitle     = 1 << 0
	editedStartTime = 1 << 1
	editedMediaType = 1 << 2
)

// UpsertStream inserts or updates the stream data, and fills st in from the
// row as stored: an existing row keeps its activated_time and any details an
// admin edited (see editedTitle), so what was written can differ from what
// was asked.
func (s *Store) UpsertStream(ctx context.Context, st *model.Stream) error {
	// Since PK is (channel_id, stream_id), this upsert works for specific streams
	// We do NOT update activated_time on conflict, to preserve the original activation time.
	row := s.db.QueryRowContext(ctx, `
	INSERT INTO streams (channel_id, stream_id, stream_title, start_time, is_live, media_type, activated_time)
	VALUES (?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(channel_id, stream_id) DO UPDATE SET
		stream_title = CASE WHEN streams.edited_fields & ? THEN streams.stream_title ELSE excluded.stream_title END,
		start_time = CASE WHEN streams.edited_fields & ? THEN streams.start_time ELSE excluded.start_time END,
		is_live = excluded.is_live,
		media_type = CASE WHEN streams.edited_fields & ? THEN streams.media_type ELSE excluded.media_type END
	RETURNING stream_title, start_time, is_live, media_type, activated_time;
	`, st.ChannelID, st.StreamID, st.StreamTitle, st.StartTime, st.IsLive, st.MediaType, st.ActivatedTime,
		editedTitle, editedStartTime, editedMediaType)
	return row.Scan(&st.StreamTitle, &st.StartTime, &st.IsLive, &st.MediaType, &st.ActivatedTime)
}

// StreamUpdate is a partial edit of a stream's details: a nil field is left as
// it was. Deliberately absent are the identity columns (channel_id, stream_id)
// which key the stream's media and transcript, activated_time which orders the
// stream lists and drives retention, and is_live which is the worker's to set.
type StreamUpdate struct {
	StreamTitle *string
	StartTime   *string
	MediaType   *string
}

// IsEmpty reports whether the update would change nothing.
func (u StreamUpdate) IsEmpty() bool {
	return u.StreamTitle == nil && u.StartTime == nil && u.MediaType == nil
}

// UpdateStream applies a partial edit to a stream's details, and marks each
// field it sets as edited so the worker's later upserts keep it (see
// editedTitle). Returns an error wrapping ErrNotFound when the stream does not
// exist, and ErrNoUpdate when the update carries no fields.
func (s *Store) UpdateStream(ctx context.Context, channelID string, streamID string, update StreamUpdate) error {
	if update.IsEmpty() {
		return ErrNoUpdate
	}

	// Column names are literals from this function; only values are bound.
	var sets []string
	var args []any
	edited := 0
	if update.StreamTitle != nil {
		sets = append(sets, "stream_title = ?")
		args = append(args, *update.StreamTitle)
		edited |= editedTitle
	}
	if update.StartTime != nil {
		sets = append(sets, "start_time = ?")
		args = append(args, *update.StartTime)
		edited |= editedStartTime
	}
	if update.MediaType != nil {
		sets = append(sets, "media_type = ?")
		args = append(args, *update.MediaType)
		edited |= editedMediaType
	}
	sets = append(sets, "edited_fields = edited_fields | ?")
	args = append(args, edited, channelID, streamID)

	result, err := s.db.ExecContext(ctx, "UPDATE streams SET "+strings.Join(sets, ", ")+" WHERE channel_id = ? AND stream_id = ?", args...)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return fmt.Errorf("stream %s/%s: %w", channelID, streamID, ErrNotFound)
	}
	return nil
}

// SetStreamLive updates the is_live status of a specific stream.
func (s *Store) SetStreamLive(ctx context.Context, channelID string, streamID string, isLive bool) error {
	_, err := s.db.ExecContext(ctx, "UPDATE streams SET is_live = ? WHERE channel_id = ? AND stream_id = ?", isLive, channelID, streamID)
	return err
}

// StreamExists checks if a stream exists in the database.
func (s *Store) StreamExists(ctx context.Context, channelID string, streamID string) (bool, error) {
	var exists bool
	query := "SELECT EXISTS(SELECT 1 FROM streams WHERE channel_id = ? AND stream_id = ?)"
	err := s.db.QueryRowContext(ctx, query, channelID, streamID).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists, nil
}
