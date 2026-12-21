package server

import (
	"compress/flate"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/ws"

	"github.com/gorilla/websocket"
)

// wsCompressionLevel is the permessage-deflate level for every viewer. Every
// browser negotiates compression, so this is the cost of each sync and
// broadcast. Measured on a 10k-line sync (2.95 MB of JSON, see
// BenchmarkSyncCompression): BestSpeed takes about 7 ms for 700 KB on the
// wire, the default level 14 ms for 614 KB, and BestCompression - which this
// used to be - 96 ms for 589 KB. The server runs on a small, CPU-bound VPS,
// so 14% more bytes than the default level (19% more than the best) is the
// better trade for half (a thirteenth) of the CPU. Every connection shares
// the level, so a prepared message is compressed once for all of them.
const wsCompressionLevel = flate.BestSpeed

// wsHandler upgrades the connection, registers the client with the channel's
// hub with its sync queued, and then runs the read loop until the client
// disconnects.
func (app *App) wsHandler(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
	// Reserve a slot before upgrading so the connection cap is enforced
	// atomically (no TOCTOU between the check and the register).
	if !cs.Hub.Reserve() {
		http.Error(w, "Max number of connection already reached", http.StatusBadRequest)
		// Any anonymous script holding maxConn sockets open makes every
		// further connect land here, so the log line is rate-limited; the
		// metric counts each one.
		if cs.capLogged.allow(time.Now()) {
			slog.Warn("max number of connections already reached; refusing viewers (logged at most once a minute)", "key", cs.Key, "func", "wsHandler", "maxConn", app.MaxConn)
		}
		metrics.WebsocketError.Inc()
		return
	}

	conn, err := app.Upgrader.Upgrade(w, r, nil)
	if err != nil {
		// Release the slot we reserved above.
		cs.Hub.Unreserve()
		if _, ok := err.(websocket.HandshakeError); ok {
			// The request was not a usable WebSocket handshake - any plain GET
			// of this URL. The client's doing, and anyone can send one, so
			// Debug: lt_http_requests_total already records the 400.
			slog.Debug("unable to initiate ws connection", "key", cs.Key, "func", "wsHandler", "err", err)
		} else {
			// Hijacking the connection failed: the server's side.
			slog.Error("unable to establish handshake with client", "key", cs.Key, "func", "wsHandler", "err", err)
		}
		metrics.WebsocketError.Inc()
		return
	}

	startTime := time.Now()

	// Enable compression for writes. A viewer that did not negotiate
	// compression gets level 0 instead: gorilla caches a prepared message's
	// frame per (compressed, level), and builds the uncompressed one eagerly at
	// level 0, so at any other level such a viewer would build and hold a
	// second uncompressed copy of every broadcast and of the shared sync.
	conn.EnableWriteCompression(true)
	if offersDeflate(r) {
		conn.SetCompressionLevel(wsCompressionLevel)
	} else {
		conn.SetCompressionLevel(flate.NoCompression)
	}

	client, err := app.subscribe(cs, conn)
	if err != nil {
		// No sync to send. Close rather than leave the viewer connected and
		// waiting for one that never comes: the client reconnects with
		// backoff and gets a sync once the database answers again.
		if isClientGone(err) {
			cs.Hub.Reject(ws.DisconnectShutdown)
			slog.Info("sync canceled: server shutting down", "key", cs.Key, "func", "wsHandler", "err", err)
		} else {
			cs.Hub.Reject(ws.DisconnectSyncFailed)
			slog.Error("failed to build sync for client", "key", cs.Key, "func", "wsHandler", "err", err)
			metrics.WebsocketError.Inc()
		}
		conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "sync unavailable"), time.Now().Add(time.Second))
		conn.Close()
		return
	}
	metrics.MessagesTotal.Inc()
	metrics.MessageProcessingDuration.Observe(time.Since(startTime).Seconds())
	defer func() {
		metrics.ConnectionDuration.Observe(time.Since(startTime).Seconds())
		// ReadLoop has removed the client, counting why it left, so this
		// finds nothing - unless ReadLoop panicked, leaving the read side
		// dead.
		cs.Hub.Remove(client, ws.DisconnectReadError)
		cs.releaseIdleSync()
	}()

	if err := cs.Hub.ReadLoop(client); err != nil {
		// Always the peer's or the network's doing, and any anonymous client
		// can cause it, so Debug: the metric is the signal worth watching.
		slog.Debug("websocket read failed", "key", cs.Key, "func", "wsHandler", "err", err)
		metrics.WebsocketError.Inc()
	}
}

// offersDeflate reports whether the handshake offered permessage-deflate,
// which is when the upgrader (EnableCompression) negotiates it. gorilla
// matches the extension name exactly, so a plain substring test can only err
// towards "offered", which costs nothing but the shared uncompressed frame.
func offersDeflate(r *http.Request) bool {
	for _, v := range r.Header.Values("Sec-WebSocket-Extensions") {
		if strings.Contains(v, "permessage-deflate") {
			return true
		}
	}
	return false
}

// logLimiter lets a log line through at most once a logLimiterInterval, for
// a condition anyone can cause over and over.
type logLimiter struct {
	last atomic.Int64 // unix nanoseconds of the last line let through; 0 for none
}

const logLimiterInterval = time.Minute

// allow reports whether a line may be logged at now, and if so counts it.
func (l *logLimiter) allow(now time.Time) bool {
	last := l.last.Load()
	if last != 0 && now.UnixNano()-last < int64(logLimiterInterval) {
		return false
	}
	return l.last.CompareAndSwap(last, now.UnixNano())
}
