package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/model"
	"live-transcript-server/internal/ws"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

// syncCounts reads a channel's lt_ws_sync_total by result.
func syncCounts(key string) (cached, built, failed float64) {
	m := metrics.WSSyncFor(key)
	return testutil.ToFloat64(m.Cached), testutil.ToFloat64(m.Built), testutil.ToFloat64(m.Failed)
}

// disconnectCount reads lt_websocket_disconnects_total for reason.
func disconnectCount(reason ws.DisconnectReason) float64 {
	return testutil.ToFloat64(metrics.WebsocketDisconnects.WithLabelValues(reason.String()))
}

// disconnectTotal sums lt_websocket_disconnects_total over every reason.
func disconnectTotal(t *testing.T) float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	metrics.WebsocketDisconnects.Collect(ch)
	close(ch)
	var sum float64
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatalf("read lt_websocket_disconnects_total: %v", err)
		}
		sum += pb.GetCounter().GetValue()
	}
	return sum
}

// readFirst reads conn's first message, its sync for a short transcript.
func readFirst(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read sync: %v", err)
	}
	conn.SetReadDeadline(time.Time{})
}

// A viewer that finds the shared sync current counts as cached; the one whose
// connect builds it counts as built, and the build is timed.
func TestWebsocketSyncMetrics(t *testing.T) {
	const key = "feed-metrics"
	app, mux := setupTestApp(t, []string{key})
	seedExampleData(t, app, key)
	server := httptest.NewServer(mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/" + key + "/websocket"
	build := metrics.WSSyncFor(key).BuildDuration
	// Deltas: the series are process-wide, so a repeated run (-count) finds
	// them where the last run left them.
	cached0, built0, failed0 := syncCounts(key)
	builds0, _ := histogramCountAndSum(t, build)
	expect := func(what string, cached, built, builds float64) {
		t.Helper()
		c, b, f := syncCounts(key)
		if c-cached0 != cached || b-built0 != built || f-failed0 != 0 {
			t.Errorf("%s: lt_ws_sync_total rose by cached %v built %v failed %v, want %v, %v, 0", what, c-cached0, b-built0, f-failed0, cached, built)
		}
		// Only the count: a build this small can take less than one tick of
		// a coarse clock.
		if n, _ := histogramCountAndSum(t, build); float64(n-builds0) != builds {
			t.Errorf("%s: lt_ws_sync_build_duration_seconds gained %d samples, want %v", what, n-builds0, builds)
		}
	}

	// The first viewer builds the sync, and stays so it is not released.
	holder, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer holder.Close()
	readFirst(t, holder)
	connectForSync(t, wsURL)
	connectForSync(t, wsURL)
	expect("three viewers, nothing written", 2, 1, 1)

	// A write makes the shared sync stale, so the next viewer builds it.
	if rec := lcPost(t, mux, "/"+key+"/line/stream-1", model.Line{ID: 2, Timestamp: 2, Segments: json.RawMessage(`[]`)}); rec.Code != http.StatusOK {
		t.Fatalf("line: %d %s", rec.Code, rec.Body)
	}
	connectForSync(t, wsURL)
	expect("a viewer after a write", 2, 2, 2)
}

// Every viewer is counted once when it leaves: one that closes the tab as
// client_closed, one still connected when the server shuts down as shutdown.
func TestWebsocketDisconnectsCountedOnce(t *testing.T) {
	const key = "test-ws-disconnects"
	app, mux := setupTestApp(t, []string{key})
	seedExampleData(t, app, key)
	server := httptest.NewServer(mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/" + key + "/websocket"
	cs := app.Channels[key]

	totalBefore := disconnectTotal(t)
	closedBefore := disconnectCount(ws.DisconnectClientClosed)
	shutdownBefore := disconnectCount(ws.DisconnectShutdown)

	leaver, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	readFirst(t, leaver)
	stayer, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer stayer.Close()
	readFirst(t, stayer)

	// Closing the tab: a close frame, then the connection goes.
	leaver.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(time.Second))
	leaver.Close()
	waitFor(t, 2*time.Second, "the leaving viewer to be counted", func() bool {
		return disconnectCount(ws.DisconnectClientClosed)-closedBefore == 1 && cs.Hub.ClientCount() == 1
	})

	// Counted by the time Close returns.
	app.Close()
	if got := disconnectCount(ws.DisconnectShutdown) - shutdownBefore; got != 1 {
		t.Errorf("shutdown counted %v viewers, want 1", got)
	}
	if got := disconnectCount(ws.DisconnectClientClosed) - closedBefore; got != 1 {
		t.Errorf("client_closed counted %v viewers, want 1", got)
	}
	if got := disconnectTotal(t) - totalBefore; got != 2 {
		t.Errorf("two viewers were counted %v times in all", got)
	}
}
