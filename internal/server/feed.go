package server

import (
	"context"
	"fmt"
	"sync"
	"time"

	"live-transcript-server/internal/model"
	"live-transcript-server/internal/ws"

	"github.com/gorilla/websocket"
)

// partialSyncLines is how many of the newest lines the partialSync carries.
// A transcript no longer than this gets the full sync alone.
const partialSyncLines = 100

// channelFeed is what a channel's WebSocket viewers are fed: the order between
// the writes they are told about and the syncs of viewers joining, and the
// sync those viewers share.
//
// Every write path that commits something a sync contains - a line, a /sync,
// media, stream activation and deactivation, an admin edit or delete, a
// reconcile - holds mu (lockFeed) across the commit and the broadcasts that
// announce it. A joining viewer holds mu across reading its snapshot and
// registering with the hub (subscribe). So each change is either in the
// viewer's snapshot or broadcast to it after its sync, never both and never
// neither. Before this, a line committed while a viewer's snapshot was being
// read could be broadcast ahead of the sync, which then replaced the
// viewer's transcript without it: a permanent hole.
//
// Every viewer is sent the same sync, so it is built once and shared until
// the next write, or until the last viewer leaves (releaseIdleSync): one
// database read, one marshal, and one compression per version however many
// viewers join - which matters most in the reconnect storm after a deploy. The build happens under mu, so viewers that arrive
// while it runs wait for it rather than start their own, and a writer waits
// for at most that one build. mu is never held across network I/O: the
// broadcasts and the sync only queue messages, and each client's write pump
// does the sending.
type channelFeed struct {
	mu sync.Mutex
	// version counts the writes made under mu. snapshot is the shared sync,
	// built at snapshot.version; nil when a write has made it stale. Both are
	// guarded by mu.
	version  uint64
	snapshot *syncSnapshot
}

// syncSnapshot is the shared sync of one feed version: the messages every
// new viewer is sent, in order.
type syncSnapshot struct {
	version  uint64
	messages []*websocket.PreparedMessage
}

// lockFeed takes the channel's feed lock for a write viewers will see. Hold it
// across the commit and the broadcasts that announce it, and release it with
// unlockFeed before writing the HTTP response. It discards the shared sync,
// so the next viewer to join gets one that includes the write; a write that
// then fails or changes nothing costs that viewer a rebuild, nothing more.
func (cs *ChannelState) lockFeed() {
	cs.feed.mu.Lock()
	cs.feed.version++
	cs.feed.snapshot = nil
}

// unlockFeed releases the lock taken by lockFeed.
func (cs *ChannelState) unlockFeed() {
	cs.feed.mu.Unlock()
}

// releaseIdleSync drops the shared sync once the channel's last viewer has
// left. Only a write discards it otherwise, and after a stream ends nothing
// writes until the next one starts, often days: a long transcript's sync -
// megabytes of prepared frames - would stay on the heap with nobody to send
// it to. The next viewer rebuilds it. The version is left alone: nothing was
// written. Under the feed lock, because subscribe holds it across reading the
// snapshot and registering the viewer, so a viewer joining cannot be missed
// by the count.
func (cs *ChannelState) releaseIdleSync() {
	cs.feed.mu.Lock()
	defer cs.feed.mu.Unlock()
	if cs.Hub.ClientCount() == 0 {
		cs.feed.snapshot = nil
	}
}

// subscribe registers conn as a viewer of the channel with its sync queued
// ahead of any broadcast, in feed order (see channelFeed). It counts the
// viewer in lt_ws_sync_total: cached when the shared sync was current,
// built when this call built it, failed when building it failed.
func (app *App) subscribe(cs *ChannelState, conn *websocket.Conn) (*ws.Client, error) {
	cs.feed.mu.Lock()
	defer cs.feed.mu.Unlock()

	snapshot := cs.feed.snapshot
	if snapshot == nil || snapshot.version != cs.feed.version {
		// The build runs under the app context, not the request's: the
		// viewers queued behind this one want the same sync, so this viewer
		// hanging up is no reason to throw the work away.
		start := time.Now()
		messages, err := app.buildSync(app.ctx, cs)
		if err != nil {
			cs.syncMetrics.Failed.Inc()
			return nil, err
		}
		cs.syncMetrics.BuildDuration.Observe(time.Since(start).Seconds())
		cs.syncMetrics.Built.Inc()
		snapshot = &syncSnapshot{version: cs.feed.version, messages: messages}
		cs.feed.snapshot = snapshot
	} else {
		cs.syncMetrics.Cached.Inc()
	}
	return cs.Hub.Add(app.ctx, conn, snapshot.messages...), nil
}

// buildSync reads the channel's current stream, its transcript and the past
// streams, and prepares what a joining viewer is sent: a partialSync of the
// newest lines when the transcript is long (so the tail renders while the
// rest transfers), the full sync, and the past-stream list when there is one.
// The caller holds the feed lock.
//
// The payloads are byte for byte what each viewer was sent when every
// connection built its own; that includes an empty transcript encoding as
// null, which the client reads as empty.
func (app *App) buildSync(ctx context.Context, cs *ChannelState) ([]*websocket.PreparedMessage, error) {
	stream, err := app.Store.GetRecentStream(ctx, cs.Key)
	if err != nil {
		return nil, fmt.Errorf("get stream: %w", err)
	}
	if stream == nil {
		stream = &model.Stream{StartTime: "0", MediaType: "none"}
	}

	transcript, err := app.Store.GetTranscript(ctx, cs.Key, stream.StreamID)
	if err != nil {
		return nil, fmt.Errorf("get transcript: %w", err)
	}
	pastStreams, err := app.Store.GetPastStreams(ctx, cs.Key, stream.StreamID)
	if err != nil {
		return nil, fmt.Errorf("get past streams: %w", err)
	}

	syncData := ws.EventSyncData{
		StreamID:     stream.StreamID,
		StreamTitle:  stream.StreamTitle,
		StartTime:    stream.StartTime,
		MediaType:    stream.MediaType,
		MediaBaseURL: app.Storage.GetURL(""),
		IsLive:       stream.IsLive,
		Transcript:   transcript,
	}

	var messages []ws.Message
	if len(transcript) > partialSyncLines {
		partial := syncData
		partial.Transcript = transcript[len(transcript)-partialSyncLines:]
		messages = append(messages, ws.Message{Event: ws.EventPartialSync, Data: partial})
	}
	messages = append(messages, ws.Message{Event: ws.EventSync, Data: syncData})
	if len(pastStreams) > 0 {
		messages = append(messages, ws.Message{Event: ws.EventPastStreams, Data: ws.EventPastStreamsData{Streams: pastStreams}})
	}

	prepared := make([]*websocket.PreparedMessage, len(messages))
	for i, msg := range messages {
		if prepared[i], err = ws.Prepare(msg); err != nil {
			return nil, fmt.Errorf("encode %s: %w", msg.Event, err)
		}
	}
	return prepared, nil
}
