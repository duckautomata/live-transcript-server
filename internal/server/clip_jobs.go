package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"live-transcript-server/internal/auth"
	"live-transcript-server/internal/config"
	"live-transcript-server/internal/metrics"

	"github.com/prometheus/client_golang/prometheus"
)

// POST /{channel}/clip and /trim are public - the channel name is all a caller
// needs - and each one downloads media and runs ffmpeg on this server, which
// is a small box shared with the worker's per-line media ingest. These are the
// bounds that keep them from starving it:
//   - a per-address request limit (429 with Retry-After),
//   - a per-address cap on jobs running or queued at once (429 too),
//   - a process-wide cap on jobs running at once (503 with Retry-After once a
//     request has waited clipSlotWait for a slot),
//   - identical concurrent requests sharing one job, and
//   - every job stopping, ffmpeg included, once nobody is waiting for it, or
//     once clipJobTimeout passes (a 500 marked X-Clip-Error: timeout for
//     whoever is still waiting; see clipTimeoutMessage).
//
// The worker's /media path goes through none of this.
const (
	// clipsPerMinute and trimsPerMinute are per client address. Someone
	// clipping by hand makes a few a minute; trims are cheaper (a stream
	// copy of one clip) and follow every adjustment of the trim handles.
	clipsPerMinute = 10
	trimsPerMinute = 30
	// defaultClipConcurrency is the job cap when clips.maxConcurrent is
	// unset: enough that one long clip does not hold up everyone else, few
	// enough that a burst cannot take every core from ingest.
	defaultClipConcurrency = 2
	// clipSlotWait is how long a job waits for a free slot before its
	// callers are turned away. Most jobs finish within it, so a short burst
	// queues instead of failing. It counts against clipJobTimeout.
	clipSlotWait = 15 * time.Second
	// clipBusyRetryAfter is the Retry-After sent with that 503, and with the
	// 429 for an address at clipsInFlightPerAddress.
	clipBusyRetryAfter = 10 * time.Second
	// clipsInFlightPerAddress caps the jobs one address may have running or
	// waiting for a slot at once. The request limit caps only the rate: a
	// burst of distinct ranges from one address could otherwise hold every
	// slot and the queue behind them, and everyone else got 503s for as long
	// as it lasted. Two rather than one, so people sharing an address (CGNAT,
	// an office) do not hold each other up; the site sends a clip and its
	// trims one after another, never side by side.
	clipsInFlightPerAddress = 2
	// clipJobTimeout bounds one job from its start - the wait for a slot
	// included - to the end of its upload. A full-size clip takes seconds.
	// Without a bound, a hung ffmpeg or upload would hold its slot - and with
	// one or two slots, every clip after it - for good.
	//
	// It also has to stay under Cloudflare's proxy read timeout, so that a
	// job that runs long is stopped, frees its slot and is answered by this
	// server (see clipTimeoutMessage) before Cloudflare gives up with its
	// 524 page. That timeout is 125 s on both Cloudflare's 524 error page and
	// its connection-limits page, and only Enterprise zones can raise it.
	// 100 s leaves room for the request's own work around the job.
	clipJobTimeout = 100 * time.Second
	// clipTimeoutMessage is the body of the answer to a job that ran past
	// clipJobTimeout, clip or trim alike: a 500 with clipErrorHeader set to
	// clipErrorTimeout.
	//
	// Not a 504, though that is what a timeout would naturally be. Cloudflare
	// documents that it serves its own branded page in place of an origin's
	// 502 or 504 (passing the origin's page through is an Enterprise-only
	// setting), and that page lacks this server's CORS headers: the site,
	// on another origin, would see only a network error and could not say
	// what happened. Cloudflare passes a 500 through as sent, CORS headers
	// included, and the marker header - exposed to the site by
	// CorsMiddleware - tells a timeout apart from any other fault, so the
	// site can suggest a shorter range.
	clipTimeoutMessage = "Making the clip took too long. Try a shorter range, or try again later."
	// clipErrorHeader says what kind of failure a clip or trim error
	// response is, for the site to read; clipErrorTimeout is its value on a
	// job that ran out of time, the only one so far.
	clipErrorHeader  = "X-Clip-Error"
	clipErrorTimeout = "timeout"
	// maxClipRequestBody bounds the JSON body of /clip and /trim, which are a
	// few dozen bytes. Unbounded, the decoder buffers whatever it is sent: one
	// 100 MB string field costs several hundred MB of heap.
	maxClipRequestBody = 4 << 10
)

// clipKind is what a public media job makes: the kind label of the lt_clip_*
// metrics.
type clipKind int

const (
	kindClip clipKind = iota
	kindTrim
	numClipKinds
)

// clipRejection is why the limits turned a clip or trim request away before
// any work ran: the reason label of lt_clip_rejections_total.
type clipRejection int

const (
	// rejectRateLimited: the address spent its per-minute request limit
	// (clipsPerMinute or trimsPerMinute); 429.
	rejectRateLimited clipRejection = iota
	// rejectInFlightCap: the address already has clipsInFlightPerAddress
	// requests running or waiting for a slot; 429.
	rejectInFlightCap
	// rejectBusy: no job slot came free within clipSlotWait; 503. Every
	// request sharing the job is counted.
	rejectBusy
	numClipRejections
)

// clipKindMetrics are one kind's lt_clip_* series.
type clipKindMetrics struct {
	waiting, running prometheus.Gauge
	shared           prometheus.Counter
	timeouts         prometheus.Counter
	rejected         [numClipRejections]prometheus.Counter
}

// clipMetrics holds every kind's lt_clip_* series, resolved once. Resolving
// them at startup also creates every one at zero, so increase() counts the
// first rejection, shared job or timeout after a restart.
var clipMetrics = func() (m [numClipKinds]clipKindMetrics) {
	kinds := [numClipKinds]string{kindClip: "clip", kindTrim: "trim"}
	reasons := [numClipRejections]string{
		rejectRateLimited: "rate_limited",
		rejectInFlightCap: "in_flight_cap",
		rejectBusy:        "busy",
	}
	for k, kind := range kinds {
		m[k].waiting = metrics.ClipJobs.WithLabelValues(kind, "waiting")
		m[k].running = metrics.ClipJobs.WithLabelValues(kind, "running")
		m[k].shared = metrics.ClipJobsShared.WithLabelValues(kind)
		m[k].timeouts = metrics.ClipTimeouts.WithLabelValues(kind)
		for r, reason := range reasons {
			m[k].rejected[r] = metrics.ClipRejections.WithLabelValues(kind, reason)
		}
	}
	return m
}()

// errClipBusy means no job slot came free within clipSlotWait.
var errClipBusy = errors.New("every clip job slot is busy")

// errClipTimeout means a job ran past its timeout (clipJobTimeout). It is a
// server fault - a client that leaves cancels its job, it never times it out -
// answered with a 500 marked as a timeout (see clipTimeoutMessage), alerted on
// once per job and counted once per job in lt_clip_timeouts_total.
var errClipTimeout = errors.New("clip job timed out")

// clipLimits holds the bounds on the public clip and trim endpoints.
type clipLimits struct {
	clips    *auth.Limiter
	trims    *auth.Limiter
	slots    *auth.Guard
	flights  *flightGroup
	inFlight *addressJobs
	// jobTimeout bounds each job: clipJobTimeout, a field so tests can
	// shorten it.
	jobTimeout time.Duration
}

// newClipLimits builds the clip and trim bounds. Jobs run under base (the
// app's lifetime context), so shutdown stops any still running.
func newClipLimits(base context.Context, cfg config.ClipsConfig) clipLimits {
	n := cfg.MaxConcurrent
	if n <= 0 {
		n = defaultClipConcurrency
	}
	return clipLimits{
		clips:      auth.NewLimiter(clipsPerMinute, time.Minute),
		trims:      auth.NewLimiter(trimsPerMinute, time.Minute),
		slots:      auth.NewGuard(n, clipSlotWait),
		flights:    &flightGroup{base: base},
		inFlight:   &addressJobs{},
		jobTimeout: clipJobTimeout,
	}
}

// addressJobs counts each address's clip and trim requests that are running
// or waiting for a slot.
type addressJobs struct {
	mu sync.Mutex
	n  map[string]int
}

// acquire counts one more request for addr, unless it is at
// clipsInFlightPerAddress. release undoes it, and forgets an address with
// none left, so the map holds only addresses with a request open.
func (a *addressJobs) acquire(addr string) (release func(), ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.n[addr] >= clipsInFlightPerAddress {
		return nil, false
	}
	if a.n == nil {
		a.n = make(map[string]int)
	}
	a.n[addr]++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.n[addr]--; a.n[addr] <= 0 {
				delete(a.n, addr)
			}
		})
	}, true
}

// size is how many addresses have a request open.
func (a *addressJobs) size() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.n)
}

// clipError is a clip or trim failure the caller caused - an unknown stream,
// media that has expired, a bad range. status is a 4xx and msg is shown to
// the user as is. These are logged, never alerted on: anyone can cause them.
type clipError struct {
	status int
	msg    string
	cause  error // for the log; nil when msg says everything
}

func (e *clipError) Error() string {
	if e.cause != nil {
		return e.msg + ": " + e.cause.Error()
	}
	return e.msg
}

func (e *clipError) Unwrap() error { return e.cause }

// limiter is kind's per-address request limit.
func (l clipLimits) limiter(kind clipKind) *auth.Limiter {
	if kind == kindTrim {
		return l.trims
	}
	return l.clips
}

// allowClipRequest applies kind's per-address request limit, answering 429
// with Retry-After itself when it is spent.
func (app *App) allowClipRequest(w http.ResponseWriter, r *http.Request, kind clipKind) bool {
	ok, wait := app.clipLimits.limiter(kind).Allow(app.rateKey(r))
	if ok {
		return true
	}
	clipMetrics[kind].rejected[rejectRateLimited].Inc()
	secs := int(wait.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	http.Error(w, "Too many requests. Try again in a moment.", http.StatusTooManyRequests)
	return false
}

// admitClipJob counts the request against its address's cap on open jobs
// (clipsInFlightPerAddress), answering 429 with Retry-After itself when the
// address is at it. On success the caller must call release once the job's
// result is in.
func (app *App) admitClipJob(w http.ResponseWriter, r *http.Request, kind clipKind) (release func(), ok bool) {
	release, ok = app.clipLimits.inFlight.acquire(app.rateKey(r))
	if ok {
		return release, true
	}
	clipMetrics[kind].rejected[rejectInFlightCap].Inc()
	w.Header().Set("Retry-After", strconv.Itoa(int(clipBusyRetryAfter/time.Second)))
	http.Error(w, "You already have clips in progress. Try again when one finishes.", http.StatusTooManyRequests)
	return nil, false
}

// decodeClipBody reads a /clip or /trim JSON body into v, answering 400
// itself.
func decodeClipBody(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClipRequestBody)).Decode(v)
	if err == nil {
		return true
	}
	msg := "Invalid JSON body"
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		msg = "Request body too large"
	}
	http.Error(w, msg, http.StatusBadRequest)
	return false
}

// clipClientError answers a clip or trim request with a 4xx: counted as a
// client error, never alerted on.
func clipClientError(w http.ResponseWriter, status int, msg string) {
	http.Error(w, msg, status)
}

// runClipJob runs work as the job for key: joined with an identical job that
// is already running, under one of the process-wide slots, and within the
// job timeout (clipJobTimeout), which counts from the job's start, so the wait
// for a slot is part of it. The job stops once every caller waiting on it has
// gone; one caller leaving does not stop it for the rest. A job that runs out
// of time stops too, ffmpeg included, and fails with errClipTimeout.
//
// first is true for exactly one caller that receives the job's result, so a
// failure shared by several requests is alerted on once.
//
// A caller that joins a job already in flight counts in
// lt_clip_jobs_shared_total; the job itself is in lt_clip_jobs while it
// waits for a slot and while it runs, and in lt_clip_timeouts_total, once,
// if it runs out of time.
func (app *App) runClipJob(ctx context.Context, kind clipKind, key string, work func(ctx context.Context) (string, error)) (id string, err error, first bool) {
	l := app.clipLimits
	m := &clipMetrics[kind]
	timeout := l.jobTimeout
	if timeout <= 0 {
		timeout = clipJobTimeout
	}
	return l.flights.do(ctx, key, m.shared.Inc, func(jobCtx context.Context) (string, error) {
		jobCtx, cancel := context.WithTimeout(jobCtx, timeout)
		defer cancel()

		// The job's state in lt_clip_jobs: waiting for a slot, then running
		// in it. The deferred Dec leaves whichever state the job is in, on
		// every way out - a slot never coming free, every caller leaving, the
		// timeout, a panic in work unwinding to runRecovered - so the gauges
		// cannot drift.
		state := m.waiting
		state.Inc()
		defer func() { state.Dec() }()

		var id string
		var err error
		if !l.slots.Do(jobCtx, func() {
			state.Dec()
			state = m.running
			state.Inc()
			id, err = work(jobCtx)
		}) {
			if jobCtx.Err() != nil {
				err = jobCtx.Err()
			} else {
				return "", errClipBusy
			}
		}
		// Only this deadline can expire under a job (a caller leaving cancels
		// it instead), so an expiry is the server being too slow - not a
		// caller that went away, which is what isClientGone would take it for.
		// The %v keeps context.DeadlineExceeded out of the chain for that
		// reason. A step that failed once the deadline had passed without
		// wrapping it (an upload's own error, say) timed out all the same.
		// Counted here, in the job, so a timeout counts once however many
		// callers share it, and even if none is left to be answered.
		var ce *clipError
		if err != nil && !errors.As(err, &ce) &&
			(errors.Is(err, context.DeadlineExceeded) || errors.Is(jobCtx.Err(), context.DeadlineExceeded)) {
			m.timeouts.Inc()
			err = fmt.Errorf("%w after %s: %v", errClipTimeout, timeout, err)
		}
		return id, err
	})
}

// writeClipFailure answers a failed clip or trim job of the given kind.
// Client errors are 4xx and logged; a full house is 503 with Retry-After,
// counted as a rejection; a job that ran out of time is a 500 marked
// X-Clip-Error: timeout (see clipTimeoutMessage for why not a 504) and any
// other fault a plain 500, both alerted on once per job (by the caller marked
// first).
//
// Both 500s are counted in lt_500_errors and under code 500 in
// lt_http_requests_total, once per response; lt_clip_timeouts_total, counted
// in runClipJob, tells the timeouts apart, once per job. report500 marks the
// first caller's response as a fault, so it keeps its status there even if
// that client has already gone; any other caller's answer to a client that
// has left counts as a 499, like every error a departed client never reads.
func (app *App) writeClipFailure(w http.ResponseWriter, r *http.Request, kind clipKind, err error, first bool, msg string, attrs ...any) {
	var ce *clipError
	switch {
	case errors.As(err, &ce):
		clipClientError(w, ce.status, ce.msg)
		slog.Warn(msg, append(attrs, "status", ce.status, "err", err)...)
	case errors.Is(err, errClipBusy):
		clipMetrics[kind].rejected[rejectBusy].Inc()
		w.Header().Set("Retry-After", strconv.Itoa(int(clipBusyRetryAfter/time.Second)))
		http.Error(w, "The server is busy with other clips. Try again in a few seconds.", http.StatusServiceUnavailable)
		slog.Warn("clip job slots are all busy", attrs...)
	case errors.Is(err, errClipTimeout):
		// A hung ffmpeg or a slow upload: a fault, so a 500, but marked as
		// a timeout so the site can say so and suggest a shorter range. A
		// 504 would not reach it (see clipTimeoutMessage). No Retry-After:
		// unlike a full house, there is no wait after which the same
		// request is known to go through.
		w.Header().Set(clipErrorHeader, clipErrorTimeout)
		http.Error(w, clipTimeoutMessage, http.StatusInternalServerError)
		app.reportClipFault(r, err, first, msg, attrs...)
	case isClientGone(err) && r.Context().Err() != nil:
		// This caller left; nobody reads the answer.
		slog.Info("client canceled request", append(attrs, "path", r.URL.Path, "err", err)...)
	case isClientGone(err):
		// The caller is still here but the job was stopped under it: the
		// server is shutting down.
		w.Header().Set("Retry-After", strconv.Itoa(int(clipBusyRetryAfter/time.Second)))
		http.Error(w, "The server is restarting. Try again in a few seconds.", http.StatusServiceUnavailable)
		slog.Info(msg, append(attrs, "err", err)...)
	default:
		http.Error(w, "Server error", http.StatusInternalServerError)
		app.reportClipFault(r, err, first, msg, attrs...)
	}
}

// reportClipFault alerts on a job's fault through report500 from the caller
// marked first, so a fault several requests share is alerted on once; the
// other callers only log it.
func (app *App) reportClipFault(r *http.Request, err error, first bool, msg string, attrs ...any) {
	if first {
		app.report500(r, err, msg, attrs...)
		return
	}
	slog.Warn(msg+" (shared job, alerted once)", append(attrs, "err", err)...)
}

// flightGroup collapses identical concurrent requests into one run of their
// work. Unlike a plain singleflight, the work runs under its own context,
// which ends only when every caller waiting on it has gone (or base ends):
// the request that started a job can disconnect without failing the others
// that joined it, and a job nobody is waiting for stops instead of finishing
// for no one.
type flightGroup struct {
	base  context.Context // nil means context.Background()
	mu    sync.Mutex
	calls map[string]*flightCall
}

type flightCall struct {
	done   chan struct{}
	val    string
	err    error
	cancel context.CancelFunc

	// Guarded by flightGroup.mu.
	waiters   int  // callers still waiting on done
	delivered bool // a caller has received the result
}

// do runs fn for key, or joins the run already in flight for it, and returns
// its result. A caller whose ctx ends first gets ctx's error and stops
// waiting. first is true for exactly one caller that received the result.
// onJoin, if not nil, is called when this caller joins a run rather than
// starting one.
func (g *flightGroup) do(ctx context.Context, key string, onJoin func(), fn func(context.Context) (string, error)) (val string, err error, first bool) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*flightCall)
	}
	c, joined := g.calls[key]
	if !joined {
		base := g.base
		if base == nil {
			base = context.Background()
		}
		runCtx, cancel := context.WithCancel(base)
		c = &flightCall{done: make(chan struct{}), cancel: cancel}
		g.calls[key] = c
		go func() {
			defer cancel()
			v, e := runRecovered(runCtx, fn)
			g.mu.Lock()
			if g.calls[key] == c {
				delete(g.calls, key)
			}
			c.val, c.err = v, e
			g.mu.Unlock()
			close(c.done)
		}()
	}
	c.waiters++
	g.mu.Unlock()
	if joined && onJoin != nil {
		onJoin()
	}

	select {
	case <-c.done:
		g.mu.Lock()
		first = !c.delivered
		c.delivered = true
		c.waiters--
		g.mu.Unlock()
		return c.val, c.err, first
	case <-ctx.Done():
		g.mu.Lock()
		c.waiters--
		if c.waiters == 0 {
			// Nobody wants the result any more. Unlisting the call as well
			// lets the next identical request start afresh instead of
			// joining a run that is being torn down.
			if g.calls[key] == c {
				delete(g.calls, key)
			}
			c.cancel()
		}
		g.mu.Unlock()
		return "", ctx.Err(), false
	}
}

// errClipPanic means a job's work panicked. The job runs on a goroutine of
// its own, where nothing recovers: a panic there would take the whole server
// down - every channel's ingest and every viewer - instead of failing one
// request, as it did when the work ran on the request's goroutine.
var errClipPanic = errors.New("clip job panicked")

// runRecovered runs fn, turning a panic into errClipPanic with its stack, so
// the job's callers get a 500 (alerted once) and the process lives on. A
// slot the job held is released while the panic unwinds (Guard.Do defers it).
func runRecovered(ctx context.Context, fn func(context.Context) (string, error)) (val string, err error) {
	defer func() {
		if p := recover(); p != nil {
			val, err = "", fmt.Errorf("%w: %v\n%s", errClipPanic, p, debug.Stack())
		}
	}()
	return fn(ctx)
}
