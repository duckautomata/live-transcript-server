package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"live-transcript-server/internal/metrics"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
)

// DisconnectReason is why a viewer's connection ended: the reason label of
// lt_websocket_disconnects_total. Every viewer is counted once, under the
// first cause recorded for it (see Client.leave).
type DisconnectReason uint32

const (
	// DisconnectClientClosed: the viewer sent a close frame - it closed the
	// tab, navigated away, or its client is reconnecting.
	DisconnectClientClosed DisconnectReason = iota + 1
	// DisconnectClientGone: the connection ended without a close frame (the
	// network dropped, the device slept, a proxy cut it) or was reset.
	DisconnectClientGone
	// DisconnectTooManyFrames: the viewer ran out of its frame budget
	// (frameBurst) and was dropped.
	DisconnectTooManyFrames
	// DisconnectMalformedFrame: the viewer sent a frame that is not a
	// message, or a ping without its data object, and was dropped.
	DisconnectMalformedFrame
	// DisconnectFrameTooLarge: the viewer sent a frame over readLimit.
	DisconnectFrameTooLarge
	// DisconnectReadError: reading failed any other way - a WebSocket
	// protocol violation, or a network error other than a reset.
	DisconnectReadError
	// DisconnectSendQueueFull: a broadcast found the viewer's send queue
	// full - it is sendBuffer messages behind.
	DisconnectSendQueueFull
	// DisconnectPongQueueFull: the viewer pinged with its pong queue full:
	// it is not reading.
	DisconnectPongQueueFull
	// DisconnectWriteTimeout: a write to the viewer did not finish within
	// the write timeout - it stopped reading, or its link is too slow.
	DisconnectWriteTimeout
	// DisconnectWriteError: a write to the viewer failed any other way.
	DisconnectWriteError
	// DisconnectSyncFailed: the viewer's sync could not be built, so it was
	// closed with a request to reconnect before it ever joined (Reject).
	DisconnectSyncFailed
	// DisconnectShutdown: the server is shutting down.
	DisconnectShutdown

	numDisconnectReasons // one past the last reason
)

// disconnectNames are the reasons' label values.
var disconnectNames = [numDisconnectReasons]string{
	DisconnectClientClosed:   "client_closed",
	DisconnectClientGone:     "client_gone",
	DisconnectTooManyFrames:  "too_many_frames",
	DisconnectMalformedFrame: "malformed_frame",
	DisconnectFrameTooLarge:  "frame_too_large",
	DisconnectReadError:      "read_error",
	DisconnectSendQueueFull:  "send_queue_full",
	DisconnectPongQueueFull:  "pong_queue_full",
	DisconnectWriteTimeout:   "write_timeout",
	DisconnectWriteError:     "write_error",
	DisconnectSyncFailed:     "sync_failed",
	DisconnectShutdown:       "shutdown",
}

// String returns the reason's label value.
func (r DisconnectReason) String() string {
	if r == 0 || r >= numDisconnectReasons {
		return "unknown"
	}
	return disconnectNames[r]
}

// disconnects holds each reason's lt_websocket_disconnects_total series,
// resolved once. Resolving them at startup also creates every one at zero,
// so increase() counts the first disconnect of each kind after a restart.
var disconnects = func() (c [numDisconnectReasons]prometheus.Counter) {
	for r := DisconnectClientClosed; r < numDisconnectReasons; r++ {
		c[r] = metrics.WebsocketDisconnects.WithLabelValues(disconnectNames[r])
	}
	return c
}()

const (
	// sendBuffer is how many messages may wait in a client's queue. A client
	// that falls this far behind is dropped by the next Broadcast.
	sendBuffer = 256

	// pongBuffer is how many pongs may wait in a client's own pong queue. The
	// web client pings every 45 s, plus a liveness probe at most every 30 s,
	// so even a pump held up for writeTimeout by the full sync rarely has more
	// than two waiting; one that cannot take a pong is not reading.
	pongBuffer = 4

	// defaultWriteTimeout bounds each write to a client. Without one, a peer
	// that stops reading fills its TCP buffers and pins its write pump - and
	// Hub.Wait at shutdown - for good. It is generous because the first write
	// is the full sync: hundreds of kilobytes compressed, megabytes for a
	// client that does not negotiate compression, and a phone on a poor link
	// must still get it rather than be cut off into a reconnect loop.
	defaultWriteTimeout = 60 * time.Second

	// closeGrace bounds the close frame sent to a client the hub drops.
	closeGrace = time.Second

	// readLimit bounds a single client frame. The client only sends pings.
	readLimit = 64 * 1024

	// frameBurst and frameRefill are each client's frame budget: a token
	// bucket of frameBurst frames that regains one every frameRefill. The web
	// client sends nothing but pings - one every 45 s, plus a liveness probe
	// at most every 30 s - so a peer that empties the bucket is not that
	// client, and is dropped rather than answered.
	frameBurst  = 10
	frameRefill = 2 * time.Second
)

// Prepare encodes msg once for any number of clients. The payload is byte for
// byte what Conn.WriteJSON sends - json.Encoder output, trailing newline
// included - and gorilla builds each wire form (compressed or not) at most
// once, so a broadcast or a shared sync costs one marshal and one deflate
// however many clients receive it.
func Prepare(msg Message) (*websocket.PreparedMessage, error) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(msg); err != nil {
		return nil, err
	}
	return websocket.NewPreparedMessage(websocket.TextMessage, buf.Bytes())
}

// IsClientDisconnectError checks if the error is due to a client disconnecting.
func IsClientDisconnectError(err error) bool {
	// 1. Check for polite WebSocket close codes (User closed tab, etc.)
	if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived, websocket.CloseAbnormalClosure) {
		return true
	}

	// 1.5 Check for net.ErrClosed (use of closed network connection)
	if errors.Is(err, net.ErrClosed) {
		return true
	}

	// 2. Check for underlying network/OS errors (Broken Pipe or Connection Reset)
	// This handles "writev: broken pipe" and "read: connection reset by peer"
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		var syscallErr *os.SyscallError
		if errors.As(opErr.Err, &syscallErr) {
			if syscallErr.Err == syscall.EPIPE || syscallErr.Err == syscall.ECONNRESET {
				return true
			}
		}
	}

	return false
}

// Client is a middleman between the websocket connection and the hub.
type Client struct {
	conn *websocket.Conn
	send chan *websocket.PreparedMessage
	// pongs carries this client's pongs, encoded. A pong goes to one client
	// only, so a PreparedMessage - built for sharing, at the cost of a
	// scratch connection and buffer per wire form - would only add work; the
	// write pump sends these through the connection's own writer instead.
	pongs chan []byte
	done  chan struct{}
	// closeOnce guards close(done). The send channel is deliberately never
	// closed - done is the removal signal and the GC reclaims send - so
	// TrySend can never panic on a closed channel.
	closeOnce sync.Once
	// reason is why the client is leaving, a DisconnectReason: 0 until the
	// first cause is recorded (leave), and never changed after.
	reason atomic.Uint32
}

// leave records r as why c is leaving, unless a cause was recorded first. The
// first cause is the one to count: removing a client closes its connection,
// so every read and write after it fails too, and a policy drop's close frame
// fails the write pump's next write before the client is removed.
func (c *Client) leave(r DisconnectReason) {
	c.reason.CompareAndSwap(0, uint32(r))
}

// TrySend queues pm for delivery without blocking. It returns false if the
// client has been removed from the hub or its send buffer is full.
func (c *Client) TrySend(pm *websocket.PreparedMessage) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.send <- pm:
		return true
	case <-c.done:
		return false
	default:
		return false
	}
}

// trySendPong queues an encoded pong without blocking, like TrySend.
func (c *Client) trySendPong(b []byte) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.pongs <- b:
		return true
	case <-c.done:
		return false
	default:
		return false
	}
}

// Hub tracks the WebSocket clients for a single channel key and fans
// broadcast messages out to them.
type Hub struct {
	key string

	mu      sync.Mutex
	clients []*Client
	// connections counts reserved connection slots, not registered clients:
	// Reserve takes a slot before the HTTP upgrade so the cap is enforced
	// atomically (a plain read-then-upgrade would let concurrent upgrades
	// slip past maxConn - TOCTOU).
	connections int
	maxConn     int

	// writeTimeout is defaultWriteTimeout; a field so tests can shorten it.
	writeTimeout time.Duration

	wg sync.WaitGroup
}

// NewHub returns a hub for the given channel key, capped at maxConn
// simultaneous connections.
func NewHub(key string, maxConn int) *Hub {
	return &Hub{key: key, maxConn: maxConn, writeTimeout: defaultWriteTimeout}
}

// Reserve claims a connection slot ahead of the WebSocket upgrade. It returns
// false when the hub is at capacity. Every successful Reserve must be paired
// with either Add (and a later Remove) or Unreserve.
func (h *Hub) Reserve() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.connections >= h.maxConn {
		return false
	}
	h.connections++
	return true
}

// Unreserve releases a slot claimed by Reserve when the upgrade failed and no
// client will be added.
func (h *Hub) Unreserve() {
	h.mu.Lock()
	h.connections--
	h.mu.Unlock()
}

// Reject releases a slot claimed by Reserve for a viewer whose connection was
// upgraded but is turned away before Add - its sync could not be built - and
// counts it in lt_websocket_disconnects_total under reason. The caller closes
// the connection. A failed upgrade is not a viewer: use Unreserve.
func (h *Hub) Reject(reason DisconnectReason) {
	h.mu.Lock()
	h.connections--
	// Under the lock, so the count is in by the time the slot is seen free.
	disconnects[reason].Inc()
	h.mu.Unlock()
}

// Add registers a new client for conn and starts its write pump. initial is
// queued before the client is registered, so it reaches the client ahead of
// anything broadcast to it. The caller must have claimed a slot with Reserve;
// Add does not touch the connection count. The pump exits when the client is
// removed or ctx is done.
func (h *Hub) Add(ctx context.Context, conn *websocket.Conn, initial ...*websocket.PreparedMessage) *Client {
	c := &Client{
		conn: conn,
		// Room for initial on top of the usual buffer, so queueing it can
		// neither block nor fail.
		send:  make(chan *websocket.PreparedMessage, sendBuffer+len(initial)),
		pongs: make(chan []byte, pongBuffer),
		done:  make(chan struct{}),
	}
	for _, pm := range initial {
		c.send <- pm
	}

	h.mu.Lock()
	h.clients = append(h.clients, c)
	h.mu.Unlock()

	metrics.ActiveConnections.Inc()
	metrics.TotalConnections.Inc()
	metrics.ClientsPerKey.WithLabelValues(h.key).Inc()

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		h.writePump(ctx, c)
	}()

	return c
}

// Remove unregisters the client, releases its connection slot, and closes the
// underlying connection. It counts the client in
// lt_websocket_disconnects_total under reason, or under the cause recorded
// for it first (see Client.leave). It is idempotent: a second Remove of the
// same client finds nothing and returns false without touching the slot
// count or counting the client again.
func (h *Hub) Remove(c *Client, reason DisconnectReason) bool {
	c.leave(reason)
	h.mu.Lock()
	found := false
	for i, cl := range h.clients {
		if cl == c {
			h.clients = slices.Delete(h.clients, i, i+1)
			h.connections--
			found = true
			// Under the lock, so once CloseAll returns, every client it found
			// has been counted, whether it removed the client or another
			// goroutine got there first.
			disconnects[c.reason.Load()].Inc()
			break
		}
	}
	h.mu.Unlock()

	if !found {
		return false
	}

	metrics.ActiveConnections.Dec()
	metrics.ClientsPerKey.WithLabelValues(h.key).Dec()

	c.closeOnce.Do(func() { close(c.done) })
	c.conn.Close()
	return true
}

// Broadcast sends msg to every registered client, encoding and compressing it
// once for all of them (see Prepare). Clients that cannot accept the message
// (buffer full or already closed) are removed synchronously after the client
// list is released.
func (h *Hub) Broadcast(msg Message) {
	startTime := time.Now()

	pm, err := Prepare(msg)
	if err != nil {
		slog.Error("failed to encode broadcast", "key", h.key, "func", "Hub.Broadcast", "event", msg.Event, "err", err)
		metrics.WebsocketError.Inc()
		return
	}

	var stale []*Client
	h.mu.Lock()
	for _, c := range h.clients {
		metrics.MessagesTotal.Inc()
		if !c.TrySend(pm) {
			stale = append(stale, c)
		}
	}
	h.mu.Unlock()

	// A registered client's done is still open (Remove unregisters it
	// first), so a refused send means its queue is full.
	for _, c := range stale {
		h.Remove(c, DisconnectSendQueueFull)
	}

	metrics.MessageProcessingDuration.Observe(time.Since(startTime).Seconds())
}

// CloseAll removes every client, closing its connection. Shutdown calls it
// before Wait, so a write pump blocked on a peer that stopped reading returns
// at once instead of at its write deadline.
func (h *Hub) CloseAll() {
	h.mu.Lock()
	clients := slices.Clone(h.clients)
	h.mu.Unlock()

	for _, c := range clients {
		h.Remove(c, DisconnectShutdown)
	}
}

// Connections returns the number of reserved connection slots. This includes
// slots claimed by Reserve whose clients have not yet been added.
func (h *Hub) Connections() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.connections
}

// ClientCount returns the number of registered clients.
func (h *Hub) ClientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

// Wait blocks until every write pump started by Add has exited. Used during
// server shutdown.
func (h *Hub) Wait() {
	h.wg.Wait()
}

// ReadLoop reads client messages until the connection drops, answering pings
// with pongs, then removes the client, counting why it left. It returns nil
// when the client disconnects or the hub drops it, and the read error
// otherwise - always one the peer or the network caused.
//
// Everything a client sends is anonymous input, so none of it is logged above
// Debug: an Error line per frame let any script fill the log volume. A peer
// that sends a frame the web client never would, or more frames than its
// budget allows, is dropped rather than answered, and so is one that has
// stopped reading.
func (h *Hub) ReadLoop(c *Client) error {
	reason, err := h.readFrames(c)
	h.Remove(c, reason)
	return err
}

// readFrames is ReadLoop's loop. It returns why the client is leaving, and
// the error ReadLoop reports.
func (h *Hub) readFrames(c *Client) (DisconnectReason, error) {
	// Bound hostile frames. No read deadline: the client ping cadence is not
	// known to the server.
	c.conn.SetReadLimit(readLimit)
	budget := frameBudget{tokens: frameBurst, last: time.Now()}

	// Protocol-level ping and pong frames are handled inside NextReader, so
	// they are charged to the budget here. A browser cannot send them at all;
	// without this a script could have every ping answered without limit.
	// The handlers run on this goroutine, so they share budget safely.
	c.conn.SetPingHandler(func(appData string) error {
		if !budget.take(time.Now()) {
			return errFrameBudget
		}
		// gorilla's default reply: a pong, ignoring a connection that is
		// already closing or timing out.
		err := c.conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(closeGrace))
		var netErr net.Error
		if err == nil || errors.Is(err, websocket.ErrCloseSent) || errors.As(err, &netErr) {
			return nil
		}
		return err
	})
	c.conn.SetPongHandler(func(string) error {
		if !budget.take(time.Now()) {
			return errFrameBudget
		}
		return nil
	})

	for {
		_, r, err := c.conn.NextReader()
		if errors.Is(err, errFrameBudget) {
			return h.refuse(c, DisconnectTooManyFrames, "too many frames"), nil
		}
		if err != nil {
			return readEnded(err)
		}
		if !budget.take(time.Now()) {
			return h.refuse(c, DisconnectTooManyFrames, "too many frames"), nil
		}

		var msg Message
		if err := json.NewDecoder(r).Decode(&msg); err != nil {
			if isDecodeError(err) {
				return h.refuse(c, DisconnectMalformedFrame, "malformed frame", "err", err), nil
			}
			return readEnded(err)
		}

		if msg.Event != EventPing {
			// Not something this server answers. A newer client may send
			// events it does not know yet, so this is no reason to drop it;
			// the budget still counts the frame.
			continue
		}
		dataMap, ok := msg.Data.(map[string]any)
		if !ok {
			return h.refuse(c, DisconnectMalformedFrame, "malformed ping"), nil
		}

		// extract timestamp safely
		var timestamp int
		if ts, ok := dataMap["timestamp"].(float64); ok {
			timestamp = int(ts)
		}
		// Encoded as Prepare and WriteJSON do, trailing newline included.
		var pong bytes.Buffer
		if err := json.NewEncoder(&pong).Encode(Message{Event: EventPong, Data: EventPingPongData{Timestamp: timestamp}}); err != nil {
			return DisconnectReadError, err
		}
		if !c.trySendPong(pong.Bytes()) {
			// A full queue means the client is not reading what it is sent
			// (or it was already removed); keeping it would only hold the
			// slot until the next broadcast found it full.
			slog.Debug("dropping client whose send queue is full", "key", h.key, "func", "Hub.ReadLoop")
			return DisconnectPongQueueFull, nil
		}
	}
}

// readEnded sorts a read error that ended ReadLoop: why the client is
// leaving, and the error ReadLoop reports - nil when the client simply
// disconnected.
func readEnded(err error) (DisconnectReason, error) {
	var closeErr *websocket.CloseError
	reason := DisconnectReadError
	switch {
	case errors.As(err, &closeErr) && closeErr.Code != websocket.CloseAbnormalClosure:
		// The peer's close frame, whatever its code. gorilla reports a
		// connection that ends without one as CloseAbnormalClosure.
		reason = DisconnectClientClosed
	case errors.Is(err, websocket.ErrReadLimit):
		reason = DisconnectFrameTooLarge
	case IsClientDisconnectError(err):
		reason = DisconnectClientGone
	}
	if IsClientDisconnectError(err) {
		return reason, nil
	}
	return reason, err
}

// isDecodeError reports whether err came from a frame that does not hold a
// message - invalid or truncated JSON, a value of the wrong shape, or an empty
// frame - rather than from reading the connection.
func isDecodeError(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	// gorilla reports a connection that ends mid-frame as a CloseError, so an
	// EOF from the decoder means the frame itself ended early.
	return errors.As(err, &syntaxErr) || errors.As(err, &typeErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// refuse records reason as why a client that broke the protocol is leaving
// and sends it a policy-violation close frame carrying text, which tells a
// well-behaved client's log why; ReadLoop then removes it. It returns reason.
// Debug only: the peer is anonymous, so even one line per connection would
// let it fill the log by reconnecting. The error metric still counts it.
func (h *Hub) refuse(c *Client, reason DisconnectReason, text string, attrs ...any) DisconnectReason {
	// Before the close frame, which fails the write pump's next write.
	c.leave(reason)
	slog.Debug("dropping websocket client", append([]any{"key", h.key, "func", "Hub.ReadLoop", "reason", text}, attrs...)...)
	metrics.WebsocketError.Inc()
	// WriteControl may run alongside the write pump. The grace bounds the
	// wait when the pump is stuck writing to a peer that is not reading.
	c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, text), time.Now().Add(closeGrace))
	return reason
}

// errFrameBudget is how the ping and pong handlers stop ReadLoop's NextReader
// when a client's frame budget runs out.
var errFrameBudget = errors.New("client frame budget exhausted")

// frameBudget is a client's token bucket for the frames it sends (see
// frameBurst).
type frameBudget struct {
	tokens int
	// last is when the bucket last gained a token, so the fraction of a
	// refill period that has passed since carries over.
	last time.Time
}

// take spends a token on a frame that arrived at now, reporting false when
// the bucket is empty.
func (b *frameBudget) take(now time.Time) bool {
	if gained := int(now.Sub(b.last) / frameRefill); gained > 0 {
		b.tokens = min(frameBurst, b.tokens+gained)
		b.last = b.last.Add(time.Duration(gained) * frameRefill)
	}
	if b.tokens == 0 {
		return false
	}
	b.tokens--
	return true
}

// writePump pumps messages from the hub to the websocket connection.
//
// A goroutine running writePump is started by Add for each connection. The
// hub ensures that there is at most one writer to a connection by executing
// all writes from this goroutine.
//
// Every way out leaves the client removed: by the pump itself, under the
// cause it found, or - for a client already leaving - by whoever is removing
// it.
func (h *Hub) writePump(ctx context.Context, c *Client) {
	for {
		select {
		case pm := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(h.writeTimeout))
			if err := c.conn.WritePreparedMessage(pm); err != nil {
				h.writeFailed(ctx, c, err)
				return
			}
		case pong := <-c.pongs:
			c.conn.SetWriteDeadline(time.Now().Add(h.writeTimeout))
			if err := c.conn.WriteMessage(websocket.TextMessage, pong); err != nil {
				h.writeFailed(ctx, c, err)
				return
			}
		case <-c.done:
			// The client was removed; best-effort close frame.
			c.conn.SetWriteDeadline(time.Now().Add(closeGrace))
			c.conn.WriteMessage(websocket.CloseMessage, []byte{})
			return
		case <-ctx.Done():
			h.Remove(c, DisconnectShutdown)
			return
		}
	}
}

// writeFailed logs why a write to c failed, at the level its cause deserves,
// and removes c under that cause.
func (h *Hub) writeFailed(ctx context.Context, c *Client, err error) {
	var netErr net.Error
	switch {
	case IsClientDisconnectError(err):
		slog.Debug("client disconnected before message was sent", "key", h.key, "func", "Hub.writePump", "err", err)
		h.Remove(c, DisconnectClientGone)
	case errors.Is(err, websocket.ErrCloseSent):
		// A close frame went out from the read side while this message was
		// queued: ReadLoop refusing the client, or gorilla answering the
		// peer's own close frame or refusing a bad frame. ReadLoop returns
		// next and removes the client under the cause it knows; removing it
		// here first would count it as this write failing.
		slog.Debug("client dropped before message was sent", "key", h.key, "func", "Hub.writePump")
		select {
		case <-c.done:
		case <-ctx.Done():
			h.Remove(c, DisconnectShutdown)
		}
	case errors.As(err, &netErr) && netErr.Timeout():
		// The peer stopped reading, or is too slow to take a message within
		// writeTimeout. Its doing, not ours.
		slog.Debug("dropping client that stopped reading", "key", h.key, "func", "Hub.writePump", "err", err)
		metrics.WebsocketError.Inc()
		h.Remove(c, DisconnectWriteTimeout)
	default:
		slog.Error("failed to write message to client", "key", h.key, "func", "Hub.writePump", "err", err)
		metrics.WebsocketError.Inc()
		h.Remove(c, DisconnectWriteError)
	}
}
