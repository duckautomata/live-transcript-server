package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"live-transcript-server/internal/metrics"
)

// statusClientClosedRequest is recorded for a request whose client went away
// before the handler wrote anything (nginx's 499). Nothing was sent, so it is
// not a 4xx error: lt_400_errors leaves it out.
const statusClientClosedRequest = 499

// MetricsMiddleware records every request in lt_http_requests_total{route,code},
// lt_http_request_duration_seconds{route} and lt_http_requests_in_flight, and
// is the only place lt_400_errors and lt_500_errors are counted: once per
// response, from the status actually written. Wrap it around everything,
// CORS included, so the mux's own 404s and 405s and the preflights CORS
// answers are counted too. Serve /metrics outside it: a scrape would always
// see itself in flight.
//
// Routes registered through longLived (WebSocket connections and long polls)
// leave the in-flight gauge as soon as they are routed, and are left out of
// the duration histogram: they last as long as the viewer stays or the poll
// waits, and would otherwise pin the gauge above zero and swamp every
// percentile. They are still counted in lt_http_requests_total, when they end.
func MetricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		metrics.HTTPRequestsInFlight.Inc()
		rec := &statusRecorder{ResponseWriter: w, inFlight: true}
		// Deferred, so a panicking handler cannot leave the gauge up. net/http
		// recovers the panic itself, after this has run.
		defer rec.leaveInFlight()

		// The recorder rides in the context so report500 can mark a real
		// fault (markServerFault). The clone also keeps the reset below off
		// the caller's request: an enclosing mux (main's, which keeps
		// /metrics out of here) has already set r.Pattern to its own
		// catch-all. Only the route table's match means anything; a request
		// CORS answers before the route table sees it would otherwise be
		// reported under the catch-all.
		r = r.WithContext(context.WithValue(r.Context(), serverFaultKey{}, rec))
		r.Pattern = ""

		// A panicking handler returns no status to count below: net/http
		// recovers it and drops the connection, which Cloudflare shows as a
		// 502. Count it as the 500 it is, then let it carry on so net/http
		// still logs it and closes the connection. ErrAbortHandler is the
		// deliberate way to abort a response, not a fault.
		defer func() {
			if p := recover(); p != nil {
				if p != http.ErrAbortHandler {
					metrics.Http500Errors.Inc()
					metrics.HTTPRequests.WithLabelValues(routeLabel(r), "500").Inc()
				}
				panic(p)
			}
		}()

		next.ServeHTTP(rec, r)

		code := rec.status
		clientGone := r.Context().Err() != nil
		switch {
		case code == 0 && clientGone:
			code = statusClientClosedRequest
		case code == 0:
			// net/http answers 200 for a handler that returns without
			// writing anything.
			code = http.StatusOK
		case code >= 400 && clientGone && !rec.serverFault.Load():
			// An error answered to a client that had already left. It
			// never reached the client (a small body is buffered until
			// the handler returns), and the leaving usually caused it: a
			// query canceled with the request comes back as "Database
			// error". report500 logs those at Info and does not alert,
			// and they are no more a server fault here. One report500
			// did alert on keeps its status: the fault was the server's
			// whether or not anyone was left to read the answer (a
			// /media commit that timed out long after the worker gave
			// up, say).
			code = statusClientClosedRequest
		}
		switch {
		case code >= 500:
			metrics.Http500Errors.Inc()
		case code >= 400 && code != statusClientClosedRequest:
			metrics.Http400Errors.Inc()
		}

		// ServeMux sets r.Pattern on this same request while routing it.
		route := routeLabel(r)
		metrics.HTTPRequests.WithLabelValues(route, statusLabel(code)).Inc()
		if !rec.longLived {
			metrics.HTTPRequestDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
		}
	})
}

// routeLabel names the route a request matched, without its path values, so
// the label stays low-cardinality: "GET /{channel}/transcript/{streamID}",
// never one per channel or stream.
func routeLabel(r *http.Request) string {
	switch {
	case r.Pattern != "":
		return r.Pattern
	case r.Method == http.MethodOptions:
		// Answered by CorsMiddleware before the mux sees it.
		return "OPTIONS (preflight)"
	default:
		// The mux's own 404 or 405.
		return "unmatched"
	}
}

// statusLabel renders a status code, without an allocation for the common
// ones.
func statusLabel(code int) string {
	switch code {
	case http.StatusOK:
		return "200"
	case http.StatusNoContent:
		return "204"
	case http.StatusNotFound:
		return "404"
	}
	return strconv.Itoa(code)
}

// longLived marks a route whose requests stay open for as long as a viewer is
// connected or a long poll waits; see MetricsMiddleware. Register it outermost
// on the route so the request leaves the in-flight gauge before anything else
// runs.
func longLived(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		markLongLived(w)
		h(w, r)
	}
}

// markLongLived finds the request's statusRecorder, looking through any
// writers wrapped around it, and takes the request out of the in-flight gauge
// and the duration histogram. Without the middleware (in tests) it does
// nothing.
func markLongLived(w http.ResponseWriter) {
	for {
		if rec, ok := w.(*statusRecorder); ok {
			rec.longLived = true
			rec.leaveInFlight()
			return
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// statusRecorder captures the status code a handler writes. It forwards
// everything the handlers here rely on: Hijack (gorilla/websocket asserts
// http.Hijacker directly, so without it every upgrade fails), ReadFrom (keeps
// http.ServeFile on the sendfile path) and Flush, plus Unwrap for
// http.ResponseController.
type statusRecorder struct {
	http.ResponseWriter
	status    int
	inFlight  bool
	longLived bool
	// serverFault is set by markServerFault when report500 alerts on this
	// request. Atomic because nothing stops a handler from reporting on a
	// goroutine of its own.
	serverFault atomic.Bool
}

// serverFaultKey is the context key under which MetricsMiddleware leaves the
// request's statusRecorder.
type serverFaultKey struct{}

// markServerFault records that the request's error response is a real server
// fault, so MetricsMiddleware counts it as the 5xx it wrote even when the
// client has already gone. Without the middleware (in tests) it does nothing.
func markServerFault(r *http.Request) {
	if rec, ok := r.Context().Value(serverFaultKey{}).(*statusRecorder); ok {
		rec.serverFault.Store(true)
	}
}

// leaveInFlight decrements the in-flight gauge once, whichever of the long-
// lived mark or the end of the request comes first. Both run on the request's
// own goroutine, so a plain bool is enough.
func (s *statusRecorder) leaveInFlight() {
	if s.inFlight {
		s.inFlight = false
		metrics.HTTPRequestsInFlight.Dec()
	}
}

func (s *statusRecorder) WriteHeader(code int) {
	// 1xx responses are informational and followed by the real one.
	if s.status == 0 && code >= 200 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	if rf, ok := s.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	// The struct hides any ReadFrom, so io.Copy cannot call back into this.
	return io.Copy(struct{ io.Writer }{s.ResponseWriter}, src)
}

func (s *statusRecorder) Flush() {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack hands the connection over (a WebSocket upgrade). The 101 the
// upgrader then writes goes straight to the connection, so it is recorded
// here.
func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := h.Hijack()
	if err == nil && s.status == 0 {
		s.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}
