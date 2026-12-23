package ws

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// mustPrepare is Prepare for a message that cannot fail to encode.
func mustPrepare(t *testing.T, msg Message) *websocket.PreparedMessage {
	t.Helper()
	pm, err := Prepare(msg)
	if err != nil {
		t.Fatalf("prepare %s: %v", msg.Event, err)
	}
	return pm
}

// newCompressedTestConn is newTestConn with permessage-deflate negotiated on
// both ends, as between the server and a browser.
func newCompressedTestConn(t *testing.T) (serverConn, clientConn *websocket.Conn) {
	t.Helper()

	upgrader := websocket.Upgrader{EnableCompression: true}
	connCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		connCh <- conn
	}))
	t.Cleanup(srv.Close)

	dialer := websocket.Dialer{EnableCompression: true}
	clientConn, _, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("failed to dial websocket: %v", err)
	}
	t.Cleanup(func() { clientConn.Close() })

	select {
	case serverConn = <-connCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server side of test connection never arrived")
	}
	return serverConn, clientConn
}

// lockedBuffer is a bytes.Buffer safe for a log handler and a test to share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureInfoLogs routes slog's default logger, at Info and above, into a
// buffer for the rest of the test: what production would write.
func captureInfoLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	prev := slog.Default()
	buf := &lockedBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// readLoopClient adds a client over a real connection and runs ReadLoop for
// it, then removes it, as wsHandler does. The returned channel yields
// ReadLoop's result.
func readLoopClient(t *testing.T, h *Hub) (*Client, *websocket.Conn, <-chan error) {
	t.Helper()
	serverConn, clientConn := newTestConn(t)
	if !h.Reserve() {
		t.Fatal("Reserve failed while under capacity")
	}
	c := h.Add(context.Background(), serverConn)
	done := make(chan error, 1)
	go func() {
		err := h.ReadLoop(c)
		h.Remove(c, DisconnectReadError) // as wsHandler does; ReadLoop has removed it already
		done <- err
	}()
	return c, clientConn, done
}

// noCloseFrame is readUntilClose's code for a connection that ended without
// a close frame.
const noCloseFrame = -1

// readUntilClose reads from the client side until the connection ends,
// returning the close code (or noCloseFrame) and how many pongs arrived
// first.
func readUntilClose(t *testing.T, conn *websocket.Conn) (int, int) {
	t.Helper()
	pongs := 0
	for {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg Message
		err := conn.ReadJSON(&msg)
		if err == nil {
			if msg.Event == EventPong {
				pongs++
			}
			continue
		}
		var closeErr *websocket.CloseError
		// gorilla reports a connection that ends without a close frame as
		// CloseAbnormalClosure, unless it was reset.
		if errors.As(err, &closeErr) && closeErr.Code != websocket.CloseAbnormalClosure {
			return closeErr.Code, pongs
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatal("the server never closed the connection")
		}
		return noCloseFrame, pongs
	}
}

// closeNormally hangs up the way a browser closing the tab does: a close frame
// first, so the server sees a clean disconnect on every platform.
func closeNormally(conn *websocket.Conn) {
	conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	conn.Close()
}

// waitReadLoop waits for ReadLoop to return and checks it returned nil.
func waitReadLoop(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("ReadLoop returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLoop did not return")
	}
}

// TestPrepareMatchesWriteJSON pins the wire format: a prepared message must
// reach the client exactly as Conn.WriteJSON sent it, with and without
// compression, so the web client sees no difference.
func TestPrepareMatchesWriteJSON(t *testing.T) {
	msg := Message{Event: EventNewLine, Data: EventNewLineData{
		LineID: 7, Timestamp: 1234, UploadTime: 56,
		Segments: json.RawMessage(`[{"timestamp": 1234, "text": "<b>fish & chips</b> \u00e9t\u00e9 \u2028"}]`),
	}}
	for _, tc := range []struct {
		name string
		dial func(*testing.T) (*websocket.Conn, *websocket.Conn)
	}{
		{"uncompressed", newTestConn},
		{"compressed", newCompressedTestConn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverConn, clientConn := tc.dial(t)
			serverConn.EnableWriteCompression(true)
			if err := serverConn.WriteJSON(msg); err != nil {
				t.Fatalf("WriteJSON: %v", err)
			}
			if err := serverConn.WritePreparedMessage(mustPrepare(t, msg)); err != nil {
				t.Fatalf("WritePreparedMessage: %v", err)
			}
			typ1, viaJSON, err := clientConn.ReadMessage()
			if err != nil {
				t.Fatalf("read WriteJSON message: %v", err)
			}
			typ2, viaPrepared, err := clientConn.ReadMessage()
			if err != nil {
				t.Fatalf("read prepared message: %v", err)
			}
			if typ1 != typ2 {
				t.Errorf("message type %d, want %d", typ2, typ1)
			}
			if !bytes.Equal(viaJSON, viaPrepared) {
				t.Errorf("prepared message differs from WriteJSON:\n got %q\nwant %q", viaPrepared, viaJSON)
			}
		})
	}
}

// TestAddQueuesInitialAheadOfBroadcasts checks that a client's initial
// messages (its sync) reach it before anything broadcast after Add.
func TestAddQueuesInitialAheadOfBroadcasts(t *testing.T) {
	h := NewHub("test-initial", 4)
	serverConn, clientConn := newTestConn(t)
	if !h.Reserve() {
		t.Fatal("Reserve failed while under capacity")
	}
	first := mustPrepare(t, Message{Event: EventPartialSync, Data: EventSyncData{StreamID: "s"}})
	second := mustPrepare(t, Message{Event: EventSync, Data: EventSyncData{StreamID: "s"}})
	c := h.Add(context.Background(), serverConn, first, second)
	h.Broadcast(Message{Event: EventNewLine, Data: EventNewLineData{LineID: 1}})

	for _, want := range []EventType{EventPartialSync, EventSync, EventNewLine} {
		clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg Message
		if err := clientConn.ReadJSON(&msg); err != nil {
			t.Fatalf("read %s: %v", want, err)
		}
		if msg.Event != want {
			t.Fatalf("got %s, want %s", msg.Event, want)
		}
	}
	h.Remove(c, DisconnectClientClosed)
	h.Wait()
}

func TestReadLoopAnswersPing(t *testing.T) {
	logs := captureInfoLogs(t)
	h := NewHub("test-ping", 4)
	_, clientConn, done := readLoopClient(t, h)

	if err := clientConn.WriteJSON(Message{Event: EventPing, Data: map[string]any{"timestamp": 42}}); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var msg struct {
		Event EventType         `json:"event"`
		Data  EventPingPongData `json:"data"`
	}
	if err := clientConn.ReadJSON(&msg); err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if msg.Event != EventPong || msg.Data.Timestamp != 42 {
		t.Errorf("got %s with timestamp %d, want pong with 42", msg.Event, msg.Data.Timestamp)
	}

	closeNormally(clientConn)
	waitReadLoop(t, done)
	h.Wait()
	if got := logs.String(); got != "" {
		t.Errorf("a normal ping and disconnect logged:\n%s", got)
	}
}

// TestReadLoopDropsMalformedFrames: a frame the web client would never send
// closes the connection with a policy violation, logs nothing above Debug,
// and frees the client's slot. It used to log an Error per frame and carry
// on, so any script could flood the log.
func TestReadLoopDropsMalformedFrames(t *testing.T) {
	frames := []struct {
		name  string
		frame string
	}{
		{"not JSON", `{"event":"ping"`},
		{"empty", ``},
		{"wrong shape", `["ping"]`},
		{"ping data not an object", `{"event":"ping","data":1}`},
		{"ping data missing", `{"event":"ping"}`},
	}
	for _, tc := range frames {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureInfoLogs(t)
			before := disconnectCounts()
			h := NewHub("test-malformed", 4)
			_, clientConn, done := readLoopClient(t, h)

			if err := clientConn.WriteMessage(websocket.TextMessage, []byte(tc.frame)); err != nil {
				t.Fatalf("write frame: %v", err)
			}
			code, _ := readUntilClose(t, clientConn)
			if code != websocket.ClosePolicyViolation {
				t.Errorf("close code %d, want %d (policy violation)", code, websocket.ClosePolicyViolation)
			}
			waitReadLoop(t, done)
			if got := h.Connections(); got != 0 {
				t.Errorf("Connections = %d after the drop, want 0", got)
			}
			h.Wait()
			expectDisconnects(t, before, DisconnectMalformedFrame, 1)
			if got := logs.String(); got != "" {
				t.Errorf("a malformed client frame logged above Debug:\n%s", got)
			}
		})
	}
}

// TestReadLoopIgnoresUnknownEvents: an event this server does not answer is
// skipped, not punished, so a newer client stays connected.
func TestReadLoopIgnoresUnknownEvents(t *testing.T) {
	h := NewHub("test-unknown-event", 4)
	_, clientConn, done := readLoopClient(t, h)

	if err := clientConn.WriteJSON(Message{Event: "hello", Data: map[string]any{"v": 2}}); err != nil {
		t.Fatalf("write event: %v", err)
	}
	if err := clientConn.WriteJSON(Message{Event: EventPing, Data: map[string]any{"timestamp": 1}}); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var msg Message
	if err := clientConn.ReadJSON(&msg); err != nil {
		t.Fatalf("read after unknown event: %v", err)
	}
	if msg.Event != EventPong {
		t.Errorf("got %s, want pong", msg.Event)
	}
	closeNormally(clientConn)
	waitReadLoop(t, done)
	h.Wait()
}

// TestReadLoopDropsFrameFlood: a peer sending frames faster than its budget
// is closed after the burst instead of being answered without end.
func TestReadLoopDropsFrameFlood(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event EventType
	}{
		{"pings", EventPing},
		// Never answered, so nothing but the budget can end this one.
		{"unknown events", "hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureInfoLogs(t)
			before := disconnectCounts()
			h := NewHub("test-flood", 4)
			_, clientConn, done := readLoopClient(t, h)

			const sent = 3 * frameBurst
			for i := range sent {
				if err := clientConn.WriteJSON(Message{Event: tc.event, Data: map[string]any{"timestamp": i}}); err != nil {
					break // the server has closed the connection
				}
			}
			code, pongs := readUntilClose(t, clientConn)
			if pongs >= sent {
				t.Errorf("all %d pings were answered; the flood was never cut off", sent)
			}
			waitReadLoop(t, done)
			if got := h.Connections(); got != 0 {
				t.Errorf("Connections = %d after the drop, want 0", got)
			}
			h.Wait()

			// On a busy machine the pings can fill the pong queue before the
			// write pump gets to run, which ends the flood ahead of the budget.
			want := DisconnectTooManyFrames
			if tc.event == EventPing && disconnectCounts()[DisconnectPongQueueFull] > before[DisconnectPongQueueFull] {
				want = DisconnectPongQueueFull
			}
			expectDisconnects(t, before, want, 1)
			// The server closes with the flood's frames still unread, so TCP may
			// reset the connection before its close frame arrives. Either way the
			// peer is cut off, which is what matters.
			if want == DisconnectTooManyFrames && code != websocket.ClosePolicyViolation && code != noCloseFrame {
				t.Errorf("close code %d, want %d (policy violation) or no close frame", code, websocket.ClosePolicyViolation)
			}
			if got := logs.String(); got != "" {
				t.Errorf("a frame flood logged above Debug:\n%s", got)
			}
		})
	}
}

// TestReadLoopDropsProtocolPingFlood: WebSocket-level ping frames are answered
// inside the read call, so they are charged to the same budget; a browser
// never sends them.
func TestReadLoopDropsProtocolPingFlood(t *testing.T) {
	logs := captureInfoLogs(t)
	before := disconnectCounts()
	h := NewHub("test-control-flood", 4)
	_, clientConn, done := readLoopClient(t, h)

	for range 3 * frameBurst {
		if err := clientConn.WriteControl(websocket.PingMessage, []byte("x"), time.Now().Add(time.Second)); err != nil {
			break // the server has closed the connection
		}
	}
	code, _ := readUntilClose(t, clientConn)
	if code != websocket.ClosePolicyViolation && code != noCloseFrame {
		t.Errorf("close code %d, want %d (policy violation) or a reset", code, websocket.ClosePolicyViolation)
	}
	waitReadLoop(t, done)
	if got := h.Connections(); got != 0 {
		t.Errorf("Connections = %d after the drop, want 0", got)
	}
	h.Wait()
	expectDisconnects(t, before, DisconnectTooManyFrames, 1)
	if got := logs.String(); got != "" {
		t.Errorf("a ping flood logged above Debug:\n%s", got)
	}
}

// TestReadLoopDropsClientWhenPongCannotBeQueued: a full pong queue means the
// client is not reading, so a ping from it removes it rather than logging.
func TestReadLoopDropsClientWhenPongCannotBeQueued(t *testing.T) {
	logs := captureInfoLogs(t)
	h := NewHub("test-pong-full", 4)

	// No write pump, and a one-slot pong queue that is already full.
	serverConn, clientConn := newTestConn(t)
	c := &Client{conn: serverConn, send: make(chan *websocket.PreparedMessage, 1), pongs: make(chan []byte, 1), done: make(chan struct{})}
	if !h.Reserve() {
		t.Fatal("Reserve failed while under capacity")
	}
	h.mu.Lock()
	h.clients = append(h.clients, c)
	h.mu.Unlock()
	if !c.trySendPong([]byte("{}")) {
		t.Fatal("trySendPong failed to fill the queue")
	}

	before := disconnectCounts()
	done := make(chan error, 1)
	go func() { done <- h.ReadLoop(c) }()
	if err := clientConn.WriteJSON(Message{Event: EventPing, Data: map[string]any{"timestamp": 1}}); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	waitReadLoop(t, done)
	expectDisconnects(t, before, DisconnectPongQueueFull, 1)
	if got := h.ClientCount(); got != 0 {
		t.Errorf("ClientCount = %d, want the client removed", got)
	}
	if got := h.Connections(); got != 0 {
		t.Errorf("Connections = %d, want the slot released", got)
	}
	if got := logs.String(); got != "" {
		t.Errorf("an unqueueable pong logged above Debug:\n%s", got)
	}
}

// TestWritePumpDropsClientThatStopsReading: with its TCP buffers full, a peer
// that never reads used to block its write pump - and Hub.Wait - for good.
// The write deadline frees both.
func TestWritePumpDropsClientThatStopsReading(t *testing.T) {
	h := NewHub("test-write-deadline", 4)
	h.writeTimeout = 200 * time.Millisecond

	serverConn, _ := newTestConn(t) // the client side never reads
	if !h.Reserve() {
		t.Fatal("Reserve failed while under capacity")
	}
	before := disconnectCounts()
	c := h.Add(context.Background(), serverConn)

	// Random bytes do not compress, and far more than any socket buffers.
	payload := make([]byte, 1<<20)
	rand.Read(payload)
	big, err := websocket.NewPreparedMessage(websocket.BinaryMessage, payload)
	if err != nil {
		t.Fatal(err)
	}
	for range 128 {
		if !c.TrySend(big) {
			break // already dropped
		}
	}

	deadline := time.Now().Add(15 * time.Second)
	for h.ClientCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("client that stopped reading was never dropped")
		}
		time.Sleep(10 * time.Millisecond)
	}
	waited := make(chan struct{})
	go func() { h.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("write pump still running after the client was dropped")
	}
	expectDisconnects(t, before, DisconnectWriteTimeout, 1)
}

func TestCloseAllRemovesEveryClient(t *testing.T) {
	h := NewHub("test-close-all", 4)
	addTestClient(t, h)
	addTestClient(t, h)
	before := disconnectCounts()

	h.CloseAll()
	// Counted by the time CloseAll returns.
	expectDisconnects(t, before, DisconnectShutdown, 2)
	if got := h.ClientCount(); got != 0 {
		t.Errorf("ClientCount = %d after CloseAll, want 0", got)
	}
	if got := h.Connections(); got != 0 {
		t.Errorf("Connections = %d after CloseAll, want 0", got)
	}
	waited := make(chan struct{})
	go func() { h.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("write pumps still running after CloseAll")
	}
}

func TestFrameBudget(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	b := frameBudget{tokens: frameBurst, last: start}

	for i := range frameBurst {
		if !b.take(start) {
			t.Fatalf("frame %d of the burst refused", i+1)
		}
	}
	if b.take(start) {
		t.Fatal("frame past the burst allowed")
	}

	// Part of a refill period earns nothing, and the part carries over.
	now := start.Add(frameRefill / 2)
	if b.take(now) {
		t.Fatal("frame allowed before a token was regained")
	}
	now = start.Add(frameRefill)
	if !b.take(now) {
		t.Fatal("frame refused after a full refill period")
	}
	if b.take(now) {
		t.Fatal("one refill period paid for two frames")
	}

	// A long quiet spell refills the bucket, but only up to the burst.
	now = now.Add(time.Hour)
	for i := range frameBurst {
		if !b.take(now) {
			t.Fatalf("frame %d after a quiet hour refused", i+1)
		}
	}
	if b.take(now) {
		t.Fatal("a quiet hour banked more than the burst")
	}

	// The web client's own rhythm - a ping every 45 s plus a probe at most
	// every 30 s - never runs the bucket dry.
	b = frameBudget{tokens: frameBurst, last: start}
	for i := range 200 {
		at := start.Add(time.Duration(i) * 15 * time.Second)
		if !b.take(at) {
			t.Fatalf("a frame every 15 s was refused at %s", at.Sub(start))
		}
	}
}

// TestReadLoopPongBytes: pongs no longer go through a PreparedMessage, which
// for a message only one client receives costs a scratch connection and
// buffer per wire form. Over compression or not, the client still gets exactly
// the bytes WriteJSON would have sent.
func TestReadLoopPongBytes(t *testing.T) {
	for _, tc := range []struct {
		name string
		dial func(t *testing.T) (*websocket.Conn, *websocket.Conn)
	}{
		{"plain", newTestConn},
		{"compressed", newCompressedTestConn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHub("test-pong-bytes", 4)
			serverConn, clientConn := tc.dial(t)
			if !h.Reserve() {
				t.Fatal("Reserve failed while under capacity")
			}
			c := h.Add(context.Background(), serverConn)
			done := make(chan error, 1)
			go func() {
				err := h.ReadLoop(c)
				h.Remove(c, DisconnectReadError)
				done <- err
			}()

			if err := clientConn.WriteJSON(Message{Event: EventPing, Data: map[string]any{"timestamp": 42}}); err != nil {
				t.Fatalf("write ping: %v", err)
			}
			clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, got, err := clientConn.ReadMessage()
			if err != nil {
				t.Fatalf("read pong: %v", err)
			}
			var want bytes.Buffer
			json.NewEncoder(&want).Encode(Message{Event: EventPong, Data: EventPingPongData{Timestamp: 42}})
			if !bytes.Equal(got, want.Bytes()) {
				t.Errorf("pong = %q, want %q", got, want.Bytes())
			}

			closeNormally(clientConn)
			waitReadLoop(t, done)
			h.Wait()
		})
	}
}
