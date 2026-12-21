package ws

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"live-transcript-server/internal/metrics"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// disconnectCounts reads lt_websocket_disconnects_total for every reason.
func disconnectCounts() [numDisconnectReasons]float64 {
	var out [numDisconnectReasons]float64
	for r := DisconnectClientClosed; r < numDisconnectReasons; r++ {
		out[r] = testutil.ToFloat64(disconnects[r])
	}
	return out
}

// expectDisconnects checks that since before, n viewers were counted under
// want and none under any other reason.
func expectDisconnects(t *testing.T, before [numDisconnectReasons]float64, want DisconnectReason, n float64) {
	t.Helper()
	after := disconnectCounts()
	for r := DisconnectClientClosed; r < numDisconnectReasons; r++ {
		exp := 0.0
		if r == want {
			exp = n
		}
		if got := after[r] - before[r]; got != exp {
			t.Errorf("lt_websocket_disconnects_total{reason=%q} rose by %v, want %v", r, got, exp)
		}
	}
}

// eventually polls cond until it holds, failing the test after 5 seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Every reason has its own label value, and its series exists from startup,
// so increase() counts the first disconnect of each kind after a restart.
func TestDisconnectReasonsExistAtStartup(t *testing.T) {
	seen := map[string]DisconnectReason{}
	for r := DisconnectClientClosed; r < numDisconnectReasons; r++ {
		name := r.String()
		if name == "" || name == "unknown" {
			t.Errorf("reason %d has no label value", r)
		}
		if other, dup := seen[name]; dup {
			t.Errorf("reasons %d and %d share the label value %q", other, r, name)
		}
		seen[name] = r
		if metrics.WebsocketDisconnects.WithLabelValues(name) != disconnects[r] {
			t.Errorf("reason %q is not counted in its own series", name)
		}
	}
	if got, want := testutil.CollectAndCount(metrics.WebsocketDisconnects), int(numDisconnectReasons)-1; got != want {
		t.Errorf("lt_websocket_disconnects_total has %d series, want one per reason (%d)", got, want)
	}
	if got := DisconnectReason(0).String(); got != "unknown" {
		t.Errorf("the zero reason is %q, want unknown", got)
	}
}

func TestReadEnded(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantReason DisconnectReason
		wantErr    bool
	}{
		{"normal closure", &websocket.CloseError{Code: websocket.CloseNormalClosure}, DisconnectClientClosed, false},
		{"going away", &websocket.CloseError{Code: websocket.CloseGoingAway}, DisconnectClientClosed, false},
		{"close frame without a status", &websocket.CloseError{Code: websocket.CloseNoStatusReceived}, DisconnectClientClosed, false},
		// The peer closed, with a code this server does not expect: still
		// its close, but reported as an error, as before.
		{"protocol error close frame", &websocket.CloseError{Code: websocket.CloseProtocolError}, DisconnectClientClosed, true},
		{"no close frame", &websocket.CloseError{Code: websocket.CloseAbnormalClosure}, DisconnectClientGone, false},
		{"connection closed under it", fmt.Errorf("read: %w", net.ErrClosed), DisconnectClientGone, false},
		{"frame over the read limit", websocket.ErrReadLimit, DisconnectFrameTooLarge, true},
		{"anything else", errors.New("websocket: bad MASK"), DisconnectReadError, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, err := readEnded(tt.err)
			if reason != tt.wantReason {
				t.Errorf("reason = %s, want %s", reason, tt.wantReason)
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, want an error: %v", err, tt.wantErr)
			}
		})
	}
}

// A viewer closing the tab is counted once, as client_closed, although both
// ReadLoop and the caller after it remove the client.
func TestClientCloseCountedOnce(t *testing.T) {
	before := disconnectCounts()
	h := NewHub("test-disconnect-closed", 4)
	_, clientConn, done := readLoopClient(t, h)

	closeNormally(clientConn)
	waitReadLoop(t, done)
	h.Wait()
	expectDisconnects(t, before, DisconnectClientClosed, 1)
}

// A connection that ends without a close frame - the network dropped, or
// the device went to sleep - is client_gone.
func TestClientGoneCountedOnce(t *testing.T) {
	before := disconnectCounts()
	h := NewHub("test-disconnect-gone", 4)
	_, clientConn, done := readLoopClient(t, h)

	clientConn.UnderlyingConn().Close()
	waitReadLoop(t, done)
	h.Wait()
	expectDisconnects(t, before, DisconnectClientGone, 1)
}

// A frame over readLimit ends the read loop with gorilla's error, and the
// client is counted as frame_too_large.
func TestFrameTooLargeCountedOnce(t *testing.T) {
	before := disconnectCounts()
	h := NewHub("test-disconnect-too-large", 4)
	_, clientConn, done := readLoopClient(t, h)

	// The server stops reading at the frame's header, so the rest of the
	// write may be cut off; only the server's side matters here.
	frame := `{"event":"ping","data":{"timestamp":1},"pad":"` + strings.Repeat("x", readLimit) + `"}`
	clientConn.WriteMessage(websocket.TextMessage, []byte(frame))
	select {
	case err := <-done:
		if !errors.Is(err, websocket.ErrReadLimit) {
			t.Errorf("ReadLoop returned %v, want %v", err, websocket.ErrReadLimit)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLoop did not return")
	}
	h.Wait()
	expectDisconnects(t, before, DisconnectFrameTooLarge, 1)
}

// A viewer turned away after its upgrade - its sync could not be built - is
// counted, and its slot is free once it is.
func TestRejectCountsTheViewer(t *testing.T) {
	before := disconnectCounts()
	h := NewHub("test-disconnect-reject", 1)
	if !h.Reserve() {
		t.Fatal("Reserve failed while under capacity")
	}
	h.Reject(DisconnectSyncFailed)
	if got := h.Connections(); got != 0 {
		t.Errorf("Connections = %d after Reject, want 0", got)
	}
	expectDisconnects(t, before, DisconnectSyncFailed, 1)

	// A failed upgrade is no viewer, and is not counted.
	before = disconnectCounts()
	if !h.Reserve() {
		t.Fatal("Reserve failed after Reject released the slot")
	}
	h.Unreserve()
	expectDisconnects(t, before, DisconnectSyncFailed, 0)
}

// The app context ending (shutdown) stops each write pump, which removes its
// client as shutdown.
func TestWritePumpShutdownCountedOnce(t *testing.T) {
	before := disconnectCounts()
	h := NewHub("test-disconnect-shutdown", 4)
	serverConn, _ := newTestConn(t)
	if !h.Reserve() {
		t.Fatal("Reserve failed while under capacity")
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.Add(ctx, serverConn)

	cancel()
	eventually(t, "the pump to remove its client", func() bool { return h.ClientCount() == 0 })
	h.Wait()
	if got := h.Connections(); got != 0 {
		t.Errorf("Connections = %d after shutdown, want 0", got)
	}
	expectDisconnects(t, before, DisconnectShutdown, 1)
}

// A close frame already sent from the read side - ReadLoop refusing the
// client, or gorilla answering the peer's close - fails the write pump's
// next write with ErrCloseSent. The pump must leave the removal to the read
// side, which knows the cause, rather than count the client as a failed
// write.
func TestWritePumpLeavesCloseSentClientToReadSide(t *testing.T) {
	h := NewHub("test-disconnect-close-sent", 4)
	c := addTestClient(t, h)
	before := disconnectCounts()

	// What the read side does first.
	if err := c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "malformed frame"), time.Now().Add(time.Second)); err != nil {
		t.Fatalf("send close frame: %v", err)
	}
	if !c.TrySend(mustPrepare(t, Message{Event: EventNewLine, Data: EventNewLineData{LineID: 1}})) {
		t.Fatal("TrySend failed on a live client")
	}
	eventually(t, "the pump to take the message", func() bool { return len(c.send) == 0 })
	time.Sleep(50 * time.Millisecond) // and fail to write it
	if got := h.ClientCount(); got != 1 {
		t.Fatalf("ClientCount = %d: the pump removed a client the read side is removing", got)
	}

	// The read side's removal.
	h.Remove(c, DisconnectMalformedFrame)
	waited := make(chan struct{})
	go func() { h.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("write pump still running after the read side removed the client")
	}
	expectDisconnects(t, before, DisconnectMalformedFrame, 1)
}
