package server

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"live-transcript-server/internal/metrics"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// requestCount reads lt_http_requests_total for one route and code.
func requestCount(route, code string) float64 {
	return testutil.ToFloat64(metrics.HTTPRequests.WithLabelValues(route, code))
}

// durationCount reads how many requests lt_http_request_duration_seconds has
// observed for a route.
func durationCount(t *testing.T, route string) uint64 {
	t.Helper()
	count, _ := histogramCountAndSum(t, metrics.HTTPRequestDuration.WithLabelValues(route))
	return count
}

// Every response is counted once, from the status actually written, including
// the ones no handler used to count: the auth middlewares' 403s, the mux's own
// 404s and 405s, and CORS preflights.
func TestMetricsMiddlewareCountsEveryResponse(t *testing.T) {
	key := "test-http-metrics"
	_, mux := setupTestApp(t, []string{key})
	h := MetricsMiddleware(CorsMiddleware(mux))

	cases := []struct {
		name   string
		method string
		path   string
		header map[string]string
		want   int
		route  string
	}{
		{"worker route without the API key", "POST", "/" + key + "/activate?id=s1&title=t&startTime=1", nil, http.StatusForbidden, "POST /{channel}/activate"},
		{"admin route with a wrong key", "GET", "/" + key + "/admin/info", map[string]string{"X-Admin-Key": "wrong"}, http.StatusForbidden, "GET /{channel}/admin/info"},
		{"unknown channel", "GET", "/no-such-channel/transcript/s1", nil, http.StatusNotFound, "GET /{channel}/transcript/{streamID}"},
		{"no such route", "GET", "/" + key + "/no/such/route/at/all", nil, http.StatusNotFound, "unmatched"},
		{"wrong method", "DELETE", "/status", nil, http.StatusMethodNotAllowed, "unmatched"},
		{"signed out", "GET", "/auth/me", nil, http.StatusUnauthorized, "GET /auth/me"},
		{"preflight", "OPTIONS", "/" + key + "/clip", nil, http.StatusOK, "OPTIONS (preflight)"},
		{"public status", "GET", "/status", nil, http.StatusOK, "GET /status"},
	}

	before4xx := testutil.ToFloat64(metrics.Http400Errors)
	before5xx := testutil.ToFloat64(metrics.Http500Errors)
	want4xx := 0
	for _, c := range cases {
		code := fmt.Sprint(c.want)
		before := requestCount(c.route, code)
		req := httptest.NewRequest(c.method, c.path, nil)
		for k, v := range c.header {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != c.want {
			t.Errorf("%s: status=%d, want %d", c.name, rr.Code, c.want)
			continue
		}
		if got := requestCount(c.route, code) - before; got != 1 {
			t.Errorf("%s: lt_http_requests_total{route=%q,code=%q} rose by %v, want 1", c.name, c.route, code, got)
		}
		if c.want >= 400 {
			want4xx++
		}
	}
	if got := testutil.ToFloat64(metrics.Http400Errors) - before4xx; got != float64(want4xx) {
		t.Errorf("lt_400_errors rose by %v, want %d (one per 4xx response)", got, want4xx)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 0 {
		t.Errorf("lt_500_errors rose by %v, want 0", got)
	}
}

// A 500 is counted exactly once, whichever helper wrote it. authenticate used
// to count its 500 twice (writeJSONError counted it, then so did the caller),
// and handlers that called report500 counted theirs there.
func TestMetricsMiddlewareCountsA500Once(t *testing.T) {
	const key = "test-http-metrics-500"
	app, mux, faults := lcFileBackedApp(t, key)
	h := MetricsMiddleware(CorsMiddleware(mux))

	send := func(req *http.Request) int {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}

	// report500 path: the activation's stream insert fails.
	lcExec(t, faults, lcFailStreamInsert)
	before := testutil.ToFloat64(metrics.Http500Errors)
	beforeRoute := requestCount("POST /{channel}/activate", "500")
	beforeAlerts := app.reported500.Load()
	req := httptest.NewRequest("POST", "/"+key+"/activate?id=s1&title=One&startTime=100&mediaType=none", nil)
	req.Header.Set("X-API-Key", "test-api-key")
	if code := send(req); code != http.StatusInternalServerError {
		t.Fatalf("activate during a DB fault: status=%d, want 500", code)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before; got != 1 {
		t.Errorf("report500 path: lt_500_errors rose by %v, want 1", got)
	}
	if got := requestCount("POST /{channel}/activate", "500") - beforeRoute; got != 1 {
		t.Errorf("report500 path: route series rose by %v, want 1", got)
	}
	if got := app.reported500.Load() - beforeAlerts; got != 1 {
		t.Errorf("report500 path: alerted %v times, want 1", got)
	}

	// writeJSONError path: the session lookup fails.
	lcExec(t, faults, `DROP TABLE sessions`)
	before = testutil.ToFloat64(metrics.Http500Errors)
	req = httptest.NewRequest("GET", "/auth/me", nil)
	req.Header.Set("Authorization", "Bearer some-token")
	if code := send(req); code != http.StatusInternalServerError {
		t.Fatalf("session lookup during a DB fault: status=%d, want 500", code)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before; got != 1 {
		t.Errorf("authenticate: lt_500_errors rose by %v, want 1", got)
	}
}

// The recorder reports what the client actually got: 200 for a handler that
// writes nothing, 499 (not a 4xx error) when the client left before any
// answer, and the first status written. It must also keep http.ServeFile
// working, ranges included.
func TestMetricsMiddlewareStatusRecorder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "media.m4a")
	if err := os.WriteFile(file, []byte("0123456789"), 0644); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /test-recorder/silent", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("GET /test-recorder/fail", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /test-recorder/file", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, file)
	})
	h := MetricsMiddleware(mux)

	serve := func(req *http.Request) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	before := requestCount("GET /test-recorder/silent", "200")
	serve(httptest.NewRequest("GET", "/test-recorder/silent", nil))
	if got := requestCount("GET /test-recorder/silent", "200") - before; got != 1 {
		t.Errorf("silent handler: counted %v as 200, want 1", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the client is already gone
	before = requestCount("GET /test-recorder/silent", "499")
	before4xx := testutil.ToFloat64(metrics.Http400Errors)
	serve(httptest.NewRequest("GET", "/test-recorder/silent", nil).WithContext(ctx))
	if got := requestCount("GET /test-recorder/silent", "499") - before; got != 1 {
		t.Errorf("abandoned request: counted %v as 499, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.Http400Errors) - before4xx; got != 0 {
		t.Errorf("abandoned request: lt_400_errors rose by %v, want 0", got)
	}

	before5xx := testutil.ToFloat64(metrics.Http500Errors)
	if rr := serve(httptest.NewRequest("GET", "/test-recorder/fail", nil)); rr.Code != http.StatusInternalServerError {
		t.Fatalf("fail handler: status=%d", rr.Code)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 1 {
		t.Errorf("fail handler: lt_500_errors rose by %v, want 1", got)
	}

	// The same 500 written after the client left (a query canceled with
	// the request) is the client's doing, and it never saw it: a 499.
	before5xx = testutil.ToFloat64(metrics.Http500Errors)
	before = requestCount("GET /test-recorder/fail", "499")
	serve(httptest.NewRequest("GET", "/test-recorder/fail", nil).WithContext(ctx))
	if got := requestCount("GET /test-recorder/fail", "499") - before; got != 1 {
		t.Errorf("error for a departed client: counted %v as 499, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 0 {
		t.Errorf("error for a departed client: lt_500_errors rose by %v, want 0", got)
	}

	req := httptest.NewRequest("GET", "/test-recorder/file", nil)
	req.Header.Set("Range", "bytes=2-5")
	before = requestCount("GET /test-recorder/file", "206")
	rr := serve(req)
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "2345" {
		t.Errorf("ranged file: status=%d body=%q, want 206 %q", rr.Code, rr.Body.String(), "2345")
	}
	if got := requestCount("GET /test-recorder/file", "206") - before; got != 1 {
		t.Errorf("ranged file: counted %v as 206, want 1", got)
	}
	if got := durationCount(t, "GET /test-recorder/file"); got == 0 {
		t.Error("ranged file: no duration observed")
	}
}

// An ordinary request is in flight while its handler runs; a long-lived one
// leaves the gauge as soon as it is routed and is kept out of the latency
// histogram, though it is still counted when it ends.
func TestMetricsMiddlewareInFlight(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	block := func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusNoContent)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /test-inflight/short", block)
	mux.HandleFunc("GET /test-inflight/long", longLived(block))
	h := MetricsMiddleware(mux)

	base := testutil.ToFloat64(metrics.HTTPRequestsInFlight)
	longBefore := requestCount("GET /test-inflight/long", "204")
	longDurations := durationCount(t, "GET /test-inflight/long")

	done := make(chan struct{}, 2)
	for _, path := range []string{"/test-inflight/short", "/test-inflight/long"} {
		go func() {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
			done <- struct{}{}
		}()
	}
	<-started
	<-started
	// Both handlers are running; only the short one counts as in flight.
	if got := testutil.ToFloat64(metrics.HTTPRequestsInFlight) - base; got != 1 {
		t.Errorf("in flight while both run: %v above base, want 1", got)
	}
	close(release)
	<-done
	<-done

	if got := testutil.ToFloat64(metrics.HTTPRequestsInFlight); got != base {
		t.Errorf("in flight after both ended: %v, want %v", got, base)
	}
	if got := requestCount("GET /test-inflight/long", "204") - longBefore; got != 1 {
		t.Errorf("long-lived request counted %v times, want 1", got)
	}
	if got := durationCount(t, "GET /test-inflight/long") - longDurations; got != 0 {
		t.Errorf("long-lived request observed %v durations, want 0", got)
	}
}

// The real WebSocket route goes through the recorder: the upgrade must still
// work (gorilla asserts http.Hijacker), the connection must not count as a
// request in flight, and it is counted as a 101 once it closes.
func TestMetricsMiddlewareWebSocket(t *testing.T) {
	key := "test-http-metrics-ws"
	app, mux := setupTestApp(t, []string{key})
	srv := httptest.NewServer(MetricsMiddleware(CorsMiddleware(mux)))
	defer srv.Close()

	const route = "GET /{channel}/websocket"
	base := testutil.ToFloat64(metrics.HTTPRequestsInFlight)
	before := requestCount(route, "101")
	durations := durationCount(t, route)

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/"+key+"/websocket", nil)
	if err != nil {
		t.Fatalf("dial through the metrics middleware: %v", err)
	}
	waitFor(t, 2*time.Second, "the viewer to register", func() bool { return app.Channels[key].Hub.Connections() == 1 })
	if got := testutil.ToFloat64(metrics.HTTPRequestsInFlight); got != base {
		t.Errorf("in flight with a viewer connected: %v, want %v", got, base)
	}
	conn.Close()

	waitFor(t, 2*time.Second, "the closed connection to be counted", func() bool { return requestCount(route, "101")-before == 1 })
	if got := durationCount(t, route) - durations; got != 0 {
		t.Errorf("websocket observed %v request durations, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.HTTPRequestsInFlight); got != base {
		t.Errorf("in flight after the viewer left: %v, want %v", got, base)
	}
}

// The worker's and the admin page's long polls are registered as long-lived.
func TestMetricsMiddlewareLongPollRoutes(t *testing.T) {
	key := "test-http-metrics-poll"
	_, mux := setupTestApp(t, []string{key})
	h := MetricsMiddleware(CorsMiddleware(mux))

	polls := []struct {
		route string
		path  string
		hdr   string
		val   string
	}{
		// since=-1 answers at once rather than parking.
		{"GET /{channel}/admin/poll", "/" + key + "/admin/poll?since=-1&wait=0", "X-Admin-Key", "admin-" + key},
		{"GET /events", "/events?channels=" + key + "&wait=0", "X-API-Key", "test-api-key"},
	}
	for _, p := range polls {
		durations := durationCount(t, p.route)
		req := httptest.NewRequest("GET", p.path, nil)
		req.Header.Set(p.hdr, p.val)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
			t.Fatalf("%s: status=%d body=%s", p.route, rr.Code, rr.Body.String())
		}
		if got := durationCount(t, p.route) - durations; got != 0 {
			t.Errorf("%s observed %v request durations, want 0 (not registered long-lived?)", p.route, got)
		}
	}
}

// Behind main's outer mux, which keeps /metrics out of the middleware, the
// route is still the route table's match, never the outer mux's catch-all.
func TestMetricsMiddlewareBehindOuterMux(t *testing.T) {
	key := "test-http-metrics-outer"
	_, mux := setupTestApp(t, []string{key})
	root := http.NewServeMux()
	root.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "scrape") })
	root.Handle("/", MetricsMiddleware(CorsMiddleware(mux)))

	serve := func(method, path string) {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
	}

	before := requestCount("OPTIONS (preflight)", "200")
	beforeCatchAll := requestCount("/", "200")
	serve("OPTIONS", "/"+key+"/clip")
	if got := requestCount("OPTIONS (preflight)", "200") - before; got != 1 {
		t.Errorf("preflight counted %v times under its own label, want 1", got)
	}
	if got := requestCount("/", "200") - beforeCatchAll; got != 0 {
		t.Errorf("preflight counted %v times under the outer catch-all", got)
	}

	before = requestCount("GET /{channel}/transcript/{streamID}", "404")
	serve("GET", "/"+key+"/transcript/missing")
	if got := requestCount("GET /{channel}/transcript/{streamID}", "404") - before; got != 1 {
		t.Errorf("transcript 404 counted %v times under its route, want 1", got)
	}

	// A scrape is not a request the middleware sees.
	inFlight := testutil.ToFloat64(metrics.HTTPRequestsInFlight)
	beforeScrape := requestCount("GET /metrics", "200")
	serve("GET", "/metrics")
	if got := requestCount("GET /metrics", "200") - beforeScrape; got != 0 {
		t.Errorf("a scrape was counted %v times", got)
	}
	if got := testutil.ToFloat64(metrics.HTTPRequestsInFlight); got != inFlight {
		t.Errorf("in flight after a scrape: %v, want %v", got, inFlight)
	}
}

// A panicking handler never returns a status for the middleware to count, and
// net/http only drops the connection (a 502 through Cloudflare). It is counted
// as the 500 it is, the in-flight gauge still comes back down, and the panic
// still reaches net/http, which logs it and closes the connection. The
// deliberate http.ErrAbortHandler is not a fault.
func TestMetricsMiddlewareCountsAPanic(t *testing.T) {
	const route = "GET /test-panic/{kind}"
	mux := http.NewServeMux()
	mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("kind") == "abort" {
			panic(http.ErrAbortHandler)
		}
		var m map[string]int
		m["boom"]++ // a nil map: the kind of bug that panics in production
	})
	srv := httptest.NewUnstartedServer(MetricsMiddleware(mux))
	panics := &notifLogBuffer{}
	srv.Config.ErrorLog = log.New(panics, "", 0)
	srv.Start()
	defer srv.Close()

	base := testutil.ToFloat64(metrics.HTTPRequestsInFlight)
	before5xx := testutil.ToFloat64(metrics.Http500Errors)
	before := requestCount(route, "500")

	if resp, err := srv.Client().Get(srv.URL + "/test-panic/bug"); err == nil {
		resp.Body.Close()
		t.Fatalf("a panicking handler answered %d, want the connection dropped", resp.StatusCode)
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 1 {
		t.Errorf("lt_500_errors rose by %v, want 1", got)
	}
	if got := requestCount(route, "500") - before; got != 1 {
		t.Errorf("route 500 series rose by %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.HTTPRequestsInFlight); got != base {
		t.Errorf("in flight after the panic: %v, want %v", got, base)
	}

	if resp, err := srv.Client().Get(srv.URL + "/test-panic/abort"); err == nil {
		resp.Body.Close()
	}
	if got := testutil.ToFloat64(metrics.Http500Errors) - before5xx; got != 1 {
		t.Errorf("after an ErrAbortHandler, lt_500_errors rose by %v in all, want still 1", got)
	}
	waitFor(t, 2*time.Second, "net/http to log the panic", func() bool {
		return strings.Contains(panics.String(), "panic serving")
	})
}
