package livedetect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/discord"
	"live-transcript-server/internal/metrics"
)

// Callback paths for the inbound push endpoints. They are registered as public
// routes and authenticate themselves by HMAC, not by an API key: the caller is
// Twitch or Google's hub, neither of which can send one.
const (
	TwitchEventSubPath = "/livedetect/twitch/eventsub"
	YouTubeWebSubPath  = "/livedetect/youtube/websub"
)

// Defaults for the tunables a config may leave unset.
const (
	defaultTwitchPollSeconds  = 60
	defaultYTDiscoverySeconds = 120
	defaultStaleAlertMinutes  = 15
	defaultYouTubeUnitBudget  = 8000
	// defaultSearchAuditCalls leaves most of search.list's own 100-call daily
	// bucket unspent, so a manual query is still possible after a full day of
	// automated audits.
	//
	// That bucket is this package's understanding of search.list billing, and
	// it is UNVERIFIED for this project: the Data API's published cost table
	// charges search.list 100 units of the shared 10,000-unit allocation, which
	// the unit budget does not account for. Check the API's quota page in the
	// Cloud Console after a day of audits before raising this.
	defaultSearchAuditCalls    = 40
	minTwitchPollSeconds       = 60
	minYouTubeDiscoverySeconds = 30
)

// ytChannelIDPattern matches a YouTube channel id: "UC" plus 22 characters of
// base64url alphabet.
var ytChannelIDPattern = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)

// validTwitchLogin reports whether s looks like a Twitch login: 4-25
// characters of letters, digits and underscores.
func validTwitchLogin(s string) bool {
	if len(s) < 4 || len(s) > 25 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '_' {
			return false
		}
	}
	return true
}

// failuresBeforeAlert tolerates blips and far-end redeploys before alerting on
// a leg. Alerts fire once on the healthy->down transition and once on
// recovery, never per cycle: every discord.Client notifier is a bare goroutine
// with no bound, so per-tick alerting during a day-long outage would spawn
// thousands of them and bury the real signal.
const failuresBeforeAlert = 5

// legHealth is one detection leg's health trail.
type legHealth struct {
	lastSuccess time.Time
	lastErr     string
	lastErrAt   time.Time
	failures    int
	alerted     bool
}

// Detector runs the detection legs and reports observations to a Sink.
type Detector struct {
	cfg     config.LiveDetectConfig
	sink    Sink
	alerts  *discord.Client
	twitch  *TwitchClient
	youtube *YouTubeClient
	websub  *WebSubClient
	// shorts classifies a new upload as a short or a video. Nil-safe: without
	// it every upload is announced as a video.
	shorts *ShortsProbe

	// twitchTargets maps a lowercase Twitch login to the server channel key,
	// and twitchUserIDs maps a numeric broadcaster id to the same. Both are
	// resolved once at startup: a runtime resolution failure would be silent
	// and permanent.
	twitchTargets map[string]string
	twitchUserIDs map[string]string
	// ytTargets maps a "UC..." channel id to the server channel key.
	ytTargets map[string]string
	watch     *watchlist
	gov       *quotaGovernor
	seen      *seenCache

	// ytMembersAbsent holds the channels whose members-only playlist could
	// not be read, keyed by channel id. Touched only by the discovery
	// goroutine - which is why the operator's manual controls (manual.go) are
	// handed to that goroutine over ytRequests rather than run where the HTTP
	// request arrived.
	ytMembersAbsent map[string]membersAbsence

	// ytRequests carries operator requests (a manual discovery pass, a video
	// check) to the discovery goroutine, which serves them between passes.
	// Unbuffered: a request is either picked up by a running loop or not at
	// all, so a caller can never strand one in a buffer nobody drains.
	ytRequests chan discoveryRequest
	// ytDiscoveryRunning is true while runYouTubeDiscovery is serving
	// ytRequests. A manual request checks it first, so with the leg disabled
	// or not started the caller is told at once instead of waiting out a
	// timeout for a goroutine that does not exist.
	ytDiscoveryRunning atomic.Bool

	// manualMu guards the limits on the manual controls. They are checked
	// where the request arrives, not on the discovery goroutine, so a refusal
	// is immediate rather than queued behind a pass in progress.
	manualMu sync.Mutex
	// lastManualDiscovery is when the last manual discovery pass was accepted.
	lastManualDiscovery time.Time
	// manualDay is the quota day (quotaDay) the counts below belong to, so
	// the caps reset with the budget. manualChecks and manualPasses count the
	// video checks and manual discovery passes accepted that day, per channel
	// key.
	manualDay    int
	manualChecks map[string]int
	manualPasses map[string]int
	// manualStop is closed by StopManualRequests when the server starts
	// shutting down, releasing every caller waiting on the discovery loop.
	manualStop     chan struct{}
	manualStopOnce sync.Once

	// webSubSeen dedupes hub pushes, which are documented to arrive more than
	// once and to fire on title and description edits.
	webSubSeen *seenCache

	// auditGrace is how long the search audit gives a tracked but unclaimed
	// live broadcast to be claimed before calling it a miss. Always
	// searchAuditGrace in production; a field only so tests need not wait
	// thirty seconds.
	auditGrace time.Duration

	// discoveryStartDelay is how long after Start the first discovery pass
	// runs. Always ytDiscoveryStartDelay in production; a field only so a
	// test can push the scheduled pass out of the way and drive the loop with
	// manual requests alone.
	discoveryStartDelay time.Duration

	// discoveryPassTimeout bounds one discovery pass. Always
	// ytDiscoveryPassTimeout in production; a field only so a test can run a
	// pass out of time without waiting twenty seconds.
	discoveryPassTimeout time.Duration

	// twitchAbsent counts consecutive polls in which a previously-live login
	// was missing from the Helix response. Helix is edge-cached and can omit a
	// genuinely live channel from a successful response, so a single absence
	// is never enough to call a stream ended.
	twitchAbsentMu sync.Mutex
	twitchAbsent   map[string]int
	twitchLiveID   map[string]string
	// twitchLiveSince records when we started tracking the current broadcast
	// for a login, so an out-of-order stream.offline can be recognised and
	// ignored rather than ending the restart that replaced it.
	twitchLiveSince map[string]time.Time

	// eventSubOrder serialises notification handling per broadcaster so an
	// offline and the online that follows it (a restart) cannot be applied out
	// of order and end the wrong broadcast.
	eventSubOrder sync.Map // broadcasterID -> *sync.Mutex

	// eventSubCreated holds the ids of the EventSub subscriptions this process
	// created and Twitch still lists (see eventSubCallbackStale). Touched only
	// by reconcileEventSub, which runs on one goroutine.
	eventSubCreated map[string]bool

	mu     sync.Mutex
	health map[string]*legHealth

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	startOnce sync.Once
	stopOnce  sync.Once
}

// New constructs a detector from config. Returns (nil, nil) when live
// detection is disabled so callers can no-op without special-casing.
//
// Configuration problems DISABLE a leg and return a descriptive error rather
// than being fatal. The caller logs it and carries on: this is an observer,
// and nothing about a misconfigured shadow-mode detector should be able to
// stop the transcript server - the actual product - from starting.
func New(cfg config.LiveDetectConfig, channels []config.ChannelConfig, sink Sink, alerts *discord.Client) (*Detector, error) {
	if !cfg.Enabled {
		return nil, nil
	}

	d := &Detector{
		cfg:                  cfg,
		sink:                 sink,
		alerts:               alerts,
		twitchTargets:        map[string]string{},
		twitchUserIDs:        map[string]string{},
		ytTargets:            map[string]string{},
		ytMembersAbsent:      map[string]membersAbsence{},
		ytRequests:           make(chan discoveryRequest),
		manualStop:           make(chan struct{}),
		watch:                newWatchlist(),
		gov:                  newQuotaGovernor(cfg.YouTube.DailyUnitBudget, 0),
		seen:                 newSeenCache(twitchReplayMaxAge + time.Minute),
		webSubSeen:           newSeenCache(webSubDedupeTTL),
		auditGrace:           searchAuditGrace,
		discoveryStartDelay:  ytDiscoveryStartDelay,
		discoveryPassTimeout: ytDiscoveryPassTimeout,
		twitchAbsent:         map[string]int{},
		twitchLiveID:         map[string]string{},
		twitchLiveSince:      map[string]time.Time{},
		health:               map[string]*legHealth{},
	}
	d.ctx, d.cancel = context.WithCancel(context.Background())

	var problems []string

	// Which platforms a channel is watched on is decided PER CHANNEL by which
	// identifiers it carries: twitchLogin opts it into Twitch, youtubeChannelId
	// into YouTube, both into both, neither into nothing. A YouTube-only
	// channel simply leaves twitchLogin empty.
	//
	// Both identifiers are format-checked here rather than trusted, because
	// every way of getting one wrong fails SILENTLY: Helix answers an unknown
	// login with an empty data array, and the Data API answers an unknown
	// channel id with an empty item list. Neither is an error, so a typo reads
	// as "this channel never goes live" for as long as it stands.
	for _, cc := range channels {
		if login := strings.ToLower(strings.TrimSpace(cc.TwitchLogin)); login != "" {
			if !validTwitchLogin(login) {
				problems = append(problems, fmt.Sprintf(
					"channel %q: twitchLogin %q is not a valid Twitch login; twitch detection disabled for this channel", cc.Name, cc.TwitchLogin))
				continue
			}
			d.twitchTargets[login] = cc.Name
		}
	}
	for _, cc := range channels {
		if id := strings.TrimSpace(cc.YouTubeChannelId); id != "" {
			if !ytChannelIDPattern.MatchString(id) {
				problems = append(problems, fmt.Sprintf(
					"channel %q: youtubeChannelId %q is not a UC-prefixed 24-character channel id; youtube detection disabled for this channel", cc.Name, cc.YouTubeChannelId))
				continue
			}
			d.ytTargets[id] = cc.Name
		}
	}

	if cfg.Twitch.Enabled {
		switch {
		case cfg.Twitch.ClientId == "" || cfg.Twitch.ClientSecret == "":
			problems = append(problems, "twitch: clientId and clientSecret are both required; twitch detection disabled")
			d.cfg.Twitch.Enabled = false
		case len(d.twitchTargets) == 0:
			problems = append(problems, "twitch: no channel has an explicit twitchLogin; twitch detection disabled")
			d.cfg.Twitch.Enabled = false
		default:
			d.twitch = NewTwitchClient(cfg.Twitch.ClientId, cfg.Twitch.ClientSecret)
			d.health[MechanismTwitchPoll] = &legHealth{}
		}
	}

	if d.cfg.Twitch.Enabled && cfg.Twitch.EventSub {
		n := len(cfg.Twitch.EventSubSecret)
		switch {
		case cfg.PublicBaseURL == "":
			problems = append(problems, "twitch eventsub: publicBaseUrl is required; falling back to polling only")
			d.cfg.Twitch.EventSub = false
		case n < EventSubSecretMinLen || n > EventSubSecretMaxLen:
			problems = append(problems, fmt.Sprintf("twitch eventsub: eventSubSecret must be %d-%d characters, got %d; falling back to polling only",
				EventSubSecretMinLen, EventSubSecretMaxLen, n))
			d.cfg.Twitch.EventSub = false
		default:
			d.health[MechanismTwitchEventSub] = &legHealth{}
			d.health[MechanismTwitchEventSubReconcile] = &legHealth{}
		}
	}

	if cfg.YouTube.Enabled {
		switch {
		case cfg.YouTube.ApiKey == "":
			problems = append(problems, "youtube: apiKey is required; youtube detection disabled")
			d.cfg.YouTube.Enabled = false
		case len(d.ytTargets) == 0:
			problems = append(problems, "youtube: no channel has a youtubeChannelId; youtube detection disabled")
			d.cfg.YouTube.Enabled = false
		default:
			d.youtube = NewYouTubeClient(cfg.YouTube.ApiKey)
			d.shorts = NewShortsProbe()
			d.health[MechanismYouTubeState] = &legHealth{}
			d.health[MechanismYouTubeDiscover] = &legHealth{}
			d.health[MechanismYouTubeMembersDiscover] = &legHealth{}
			// Registered up front so the admin page shows the audit as idle
			// from boot. It runs at fixed UTC slots, never at startup, so its
			// first cycle can be three hours away; created lazily on that
			// first cycle, the leg would be missing from the page until then,
			// which reads as "not configured" rather than "waiting".
			if cfg.YouTube.SearchAudit {
				d.health[MechanismYouTubeAudit] = &legHealth{}
			}
		}
	}

	if d.cfg.YouTube.Enabled && cfg.YouTube.WebSub {
		switch {
		case cfg.PublicBaseURL == "":
			problems = append(problems, "youtube websub: publicBaseUrl is required; falling back to polling discovery only")
			d.cfg.YouTube.WebSub = false
		case cfg.YouTube.WebSubSecret == "":
			problems = append(problems, "youtube websub: webSubSecret is required; falling back to polling discovery only")
			d.cfg.YouTube.WebSub = false
		default:
			d.websub = NewWebSubClient(cfg.YouTube.WebSubSecret)
			d.health[MechanismYouTubeWebSub] = &legHealth{}
			d.health[MechanismYouTubeWebSubRenew] = &legHealth{}
		}
	}

	if !d.cfg.Twitch.Enabled && !d.cfg.YouTube.Enabled {
		problems = append(problems, "no detection leg is usable; live detection is inert")
	}

	if len(problems) > 0 {
		return d, fmt.Errorf("live detection config problems: %s", strings.Join(problems, "; "))
	}
	return d, nil
}

// Enabled reports whether any leg will actually run.
func (d *Detector) Enabled() bool {
	return d != nil && (d.cfg.Twitch.Enabled || d.cfg.YouTube.Enabled)
}

// Watching lists the platforms a channel is being watched on, in a fixed
// order, for the public detection status. Empty when the channel is not
// watched at all. Nil-receiver-safe.
func (d *Detector) Watching(channelKey string) []string {
	if d == nil {
		return nil
	}
	var out []string
	for _, key := range d.twitchTargets {
		if key == channelKey {
			out = append(out, PlatformTwitch)
			break
		}
	}
	for _, key := range d.ytTargets {
		if key == channelKey {
			out = append(out, PlatformYouTube)
			break
		}
	}
	return out
}

// PollingFloor is the longest a healthy detection on platform can take when
// every push path misses the go-live: one interval of the polling leg that is
// that platform's floor. On YouTube that is discovery, the only thing that
// finds an unscheduled go-live without WebSub; on Twitch, the Helix poll. Both
// are configurable without an upper bound - and the startup quota projection
// tells operators with many channels to raise discovery's - so a fixed
// "this is late" threshold would page on configured, healthy behaviour. Zero
// for a platform that is not being watched. Nil-receiver-safe.
func (d *Detector) PollingFloor(platform string) time.Duration {
	if d == nil {
		return 0
	}
	switch platform {
	case PlatformYouTube:
		if d.cfg.YouTube.Enabled {
			return d.ytDiscoveryInterval()
		}
	case PlatformTwitch:
		if d.cfg.Twitch.Enabled {
			return d.twitchPollInterval()
		}
	}
	return 0
}

// EventSubSecret exposes the callback signing secret to the HTTP handler.
func (d *Detector) EventSubSecret() string {
	if d == nil {
		return ""
	}
	return d.cfg.Twitch.EventSubSecret
}

// EventSubEnabled reports whether the Twitch callback should be served.
func (d *Detector) EventSubEnabled() bool {
	return d != nil && d.cfg.Twitch.Enabled && d.cfg.Twitch.EventSub
}

// WebSubEnabled reports whether the YouTube callback should be served.
func (d *Detector) WebSubEnabled() bool {
	return d != nil && d.cfg.YouTube.Enabled && d.cfg.YouTube.WebSub
}

// twitchCallbackBase is the EventSub callback without its query: where the
// reachability probe knocks, and - host and path - what makes a subscription
// this deployment's (callbackOwner).
func (d *Detector) twitchCallbackBase() string {
	return strings.TrimRight(d.cfg.PublicBaseURL, "/") + TwitchEventSubPath
}

// twitchCallbackURL is the callback subscriptions are created with: the base
// plus a fingerprint of eventSubSecret (eventSubKeyFingerprint), which is how
// the reconciler tells a subscription made with another secret.
func (d *Detector) twitchCallbackURL() string {
	return d.twitchCallbackBase() + "?" + eventSubCallbackKeyParam + "=" + eventSubKeyFingerprint(d.cfg.Twitch.EventSubSecret)
}

// webSubCallbackBase is the WebSub callback without its token, for the
// reachability probe: the probe is answered before the token is looked at,
// and its failure log names the URL, which must not carry the token.
func (d *Detector) webSubCallbackBase() string {
	return strings.TrimRight(d.cfg.PublicBaseURL, "/") + YouTubeWebSubPath
}

// webSubCallbackURL is the callback hub subscriptions are made for: the base
// plus the token the verification handshake must carry
// (CheckWebSubCallbackToken).
func (d *Detector) webSubCallbackURL() string {
	return d.webSubCallbackBase() + "?" + WebSubCallbackTokenParam + "=" + d.websub.CallbackToken()
}

// Start launches every enabled leg. Safe to call once; later calls are no-ops.
func (d *Detector) Start() error {
	if d == nil || !d.Enabled() {
		return nil
	}
	d.startOnce.Do(func() {
		d.reseedFromLedger()
		if d.cfg.Twitch.Enabled {
			d.spawn(d.runTwitchPoll)
			if d.cfg.Twitch.EventSub {
				d.spawn(d.runEventSubReconcile)
			}
		}
		if d.cfg.YouTube.Enabled {
			d.spawn(d.runYouTubeState)
			d.spawn(d.runYouTubeDiscovery)
			if d.cfg.YouTube.WebSub {
				d.spawn(d.runWebSubRenew)
			}
			if d.cfg.YouTube.SearchAudit {
				d.spawn(d.runSearchAudit)
			}
		}
		d.spawn(d.runHealthWatch)
		if d.EventSubEnabled() || d.WebSubEnabled() {
			d.spawn(d.runCallbackProbe)
		}

		d.logQuotaProjection()
		slog.Info("live detection started",
			"func", "Detector.Start",
			"queue_incoming", d.cfg.QueueIncoming,
			"queue_members_only", d.cfg.QueueMembersOnly,
			"twitch", d.cfg.Twitch.Enabled,
			"twitch_eventsub", d.cfg.Twitch.EventSub,
			"youtube", d.cfg.YouTube.Enabled,
			"youtube_websub", d.cfg.YouTube.WebSub,
			"youtube_search_audit", d.cfg.YouTube.SearchAudit,
			"watching", d.watchSummary(),
		)
	})
	return nil
}

// Close stops every leg and waits for in-flight work. Called from main before
// the store is closed, so no poll is mid-write when the database goes away.
func (d *Detector) Close() error {
	if d == nil {
		return nil
	}
	d.stopOnce.Do(func() {
		if d.cancel != nil {
			d.cancel()
		}
	})
	d.wg.Wait()
	return nil
}

// logQuotaProjection reports the fixed daily YouTube quota cost of the
// configured discovery cadence, and warns when it leaves too little headroom.
//
// Discovery is the one cost that scales with channel count and is paid whether
// or not anyone streams: two units per channel per cycle (the uploads and the
// members-only playlist), forever. A channel with no members-only playlist
// costs far less than that, but which channels have one is only known once
// discovery has asked, so the projection assumes the worst. State polling
// is nearly free by comparison, but the fast ladder during an actual broadcast
// costs roughly 700-2,000 units per stream - so a discovery bill that already
// eats most of the budget means detection dies partway through a busy day, at
// which point the fast ladder is exactly what stops working.
//
// Printed at startup because the failure it predicts is otherwise only visible
// hours later, as a staleness alert with no obvious cause.
//
// The restart passes (discoverySchedule) are left out: they scale with how
// many streams end in a day rather than with time, and read only the channel
// whose stream ended - one unit, or two with a members-only playlist, every
// ytRestartDiscovery for ytRestartBoost, about 50 to 100 units a stream end.
// For a channel with no members-only playlist, the unit a pass this assumes
// and never spends (hundreds a day) covers that several times over.
func (d *Detector) logQuotaProjection() {
	if !d.cfg.YouTube.Enabled || len(d.ytTargets) == 0 {
		return
	}
	interval := d.ytDiscoveryInterval()
	cyclesPerDay := int(24 * time.Hour / interval)
	callsPerCycle := ytDiscoveryCallsPerChannel * len(d.ytTargets)
	discoveryUnits := callsPerCycle * cyclesPerDay
	budget := d.gov.Snapshot(time.Now()).UnitBudget

	// Below this, a few concurrent streams still fit inside the budget.
	const headroomFloor = 0.5

	attrs := []any{
		"func", "Detector.logQuotaProjection",
		"channels", len(d.ytTargets),
		"discovery_interval", interval.String(),
		"discovery_units_per_day", discoveryUnits,
		"daily_budget", budget,
	}
	if budget > 0 && float64(discoveryUnits) > float64(budget)*headroomFloor {
		suggested := int((float64(callsPerCycle) * 86400) / (float64(budget) * 0.25))
		slog.Warn("youtube discovery alone consumes most of the daily quota; raise discoverySeconds",
			append(attrs, "suggested_discovery_seconds", suggested)...)
		return
	}
	slog.Info("youtube quota projection", attrs...)
}

// watchSummary renders which platforms each channel is watched on, e.g.
// "doki=twitch+youtube mint=youtube".
//
// Printed at startup because a channel silently watched on the wrong platform
// (or on none) is otherwise indistinguishable from one that simply never went
// live, and this is the only place that mapping is visible.
func (d *Detector) watchSummary() string {
	platforms := map[string][]string{}
	for _, key := range d.twitchTargets {
		platforms[key] = append(platforms[key], "twitch")
	}
	for _, key := range d.ytTargets {
		platforms[key] = append(platforms[key], "youtube")
	}

	keys := make([]string, 0, len(platforms))
	for key := range platforms {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		slices.Sort(platforms[key])
		parts = append(parts, key+"="+strings.Join(platforms[key], "+"))
	}
	if len(parts) == 0 {
		return "(nothing)"
	}
	return strings.Join(parts, " ")
}

// spawn runs fn as a tracked goroutine, recovering panics so one wedged leg
// cannot take the server down with it.
func (d *Detector) spawn(fn func()) {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("recovered from panic in live detection leg", "func", "Detector.spawn", "panic", r)
			}
		}()
		fn()
	}()
}

// sleep waits for d, returning false if the detector is shutting down.
func (d *Detector) sleep(dur time.Duration) bool {
	if dur <= 0 {
		dur = time.Second
	}
	t := time.NewTimer(dur)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-d.ctx.Done():
		return false
	}
}

// sleepOrWake waits for dur, but returns early when something is seeded that
// wants polling sooner. Returns false if the detector is shutting down.
func (d *Detector) sleepOrWake(dur time.Duration, wake <-chan struct{}) bool {
	if dur <= 0 {
		dur = time.Second
	}
	t := time.NewTimer(dur)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-wake:
		return true
	case <-d.ctx.Done():
		return false
	}
}

// pollCtx bounds one cycle so a hung upstream can neither stall the leg
// forever nor delay shutdown. Docker SIGKILLs ten seconds after SIGTERM, so
// nothing here may block longer than that.
func (d *Detector) pollCtx(timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 20*time.Second {
		timeout = 20 * time.Second
	}
	return context.WithTimeout(d.ctx, timeout)
}

// recordSuccess marks a leg healthy and announces recovery once.
func (d *Detector) recordSuccess(mechanism string) {
	metrics.LiveDetectPolls.WithLabelValues(mechanism, "ok").Inc()
	metrics.LiveDetectLastSuccess.WithLabelValues(mechanism).SetToCurrentTime()

	d.mu.Lock()
	h := d.legHealthLocked(mechanism)
	h.lastSuccess = time.Now()
	h.failures = 0
	recovered := h.alerted
	h.alerted = false
	d.mu.Unlock()

	if recovered {
		slog.Info("live detection leg recovered", "func", "Detector.recordSuccess", "mechanism", mechanism)
		d.alerts.NotifyLiveDetectRecovered(mechanism)
	}
}

// shuttingDown reports whether Close has been called.
//
// Every leg's context derives from d.ctx, so shutdown surfaces as a
// cancellation error on whatever call was in flight. That is an expected
// consequence of stopping, not a fault, and treating it as one produces a
// burst of ERROR lines and can fire a Discord alert about a server that is
// merely exiting.
func (d *Detector) shuttingDown() bool {
	return d.ctx.Err() != nil
}

// recordFailure marks a leg failed and alerts once per outage.
func (d *Detector) recordFailure(mechanism string, err error) {
	if d.shuttingDown() {
		slog.Debug("ignoring a leg failure during shutdown",
			"func", "Detector.recordFailure", "mechanism", mechanism, "err", err)
		return
	}
	metrics.LiveDetectPolls.WithLabelValues(mechanism, "error").Inc()

	d.mu.Lock()
	h := d.legHealthLocked(mechanism)
	h.failures++
	h.lastErr = err.Error()
	h.lastErrAt = time.Now()
	firstAlert := h.failures >= failuresBeforeAlert && !h.alerted
	if firstAlert {
		h.alerted = true
	}
	failures := h.failures
	d.mu.Unlock()

	slog.Error("live detection leg failed", "func", "Detector.recordFailure",
		"mechanism", mechanism, "failures", failures, "err", err)
	if firstAlert {
		d.alerts.NotifyLiveDetectDown(mechanism, err, failures)
	}
}

// legHealthLocked returns (creating if needed) a leg's health record. Callers
// must hold d.mu.
func (d *Detector) legHealthLocked(mechanism string) *legHealth {
	h, ok := d.health[mechanism]
	if !ok {
		h = &legHealth{}
		d.health[mechanism] = h
	}
	return h
}

// LegStatus is one detection leg's health, for the admin page.
type LegStatus struct {
	Mechanism   string `json:"mechanism"`
	State       string `json:"state"` // ok | degraded | down | idle
	Detail      string `json:"detail,omitempty"`
	LastSuccess int64  `json:"lastSuccess,omitempty"`
	Failures    int    `json:"failures,omitempty"`
}

// Status is a point-in-time snapshot of live detection for the admin page.
type Status struct {
	Enabled bool `json:"enabled"`
	// ShadowMode is true when detection only observes and announces. False
	// means a detected live broadcast is also queued for the worker.
	ShadowMode    bool          `json:"shadowMode"`
	Legs          []LegStatus   `json:"legs"`
	WatchlistSize int           `json:"watchlistSize"`
	Quota         QuotaSnapshot `json:"quota"`
}

// Status reports detection health. Safe on a nil receiver.
func (d *Detector) Status() Status {
	if d == nil || !d.Enabled() {
		return Status{Enabled: false, ShadowMode: true}
	}

	now := time.Now()

	d.mu.Lock()
	legs := make([]LegStatus, 0, len(d.health))
	for mech, h := range d.health {
		ls := LegStatus{Mechanism: mech, Failures: h.failures}
		if !h.lastSuccess.IsZero() {
			ls.LastSuccess = h.lastSuccess.Unix()
		}
		stale := d.staleAfter(mech)
		switch {
		case h.failures >= failuresBeforeAlert:
			ls.State = "down"
			ls.Detail = h.lastErr
		case h.lastSuccess.IsZero():
			// A push leg has no polls to succeed, so "no success yet" is its
			// normal resting state rather than a fault.
			ls.State = "idle"
			ls.Detail = "no successful cycle yet"
		case stale > 0 && now.Sub(h.lastSuccess) > stale:
			ls.State = "degraded"
			ls.Detail = fmt.Sprintf("no successful cycle for %s", now.Sub(h.lastSuccess).Round(time.Second))
		default:
			ls.State = "ok"
		}
		legs = append(legs, ls)
	}
	d.mu.Unlock()

	return Status{
		Enabled:       true,
		ShadowMode:    !d.cfg.QueueIncoming,
		Legs:          legs,
		WatchlistSize: d.watch.Size(),
		Quota:         d.gov.Snapshot(now),
	}
}

// expectedCadence is how often a leg is supposed to produce a successful
// cycle. A single global staleness threshold is wrong: the search audit runs
// every 3 hours and WebSub renewal every 12, so a 15-minute rule would report
// both as permanently degraded and alert on every cycle. Push legs return zero
// - they are legitimately silent when nobody is streaming, and silence there is
// not evidence of a fault.
func (d *Detector) expectedCadence(mechanism string) time.Duration {
	switch mechanism {
	case MechanismTwitchPoll:
		return d.twitchPollInterval()
	case MechanismYouTubeState:
		return ytIntervalCold
	case MechanismYouTubeDiscover:
		return d.ytDiscoveryInterval()
	case MechanismYouTubeMembersDiscover:
		// Never stale on its own. It reaches a verdict on every pass in which
		// an uploads read succeeds, so it can only go quiet when the uploads
		// half has, and that leg already alerts; a second alert would only
		// repeat it. Its own failures still alert through the failure count.
		return 0
	case MechanismYouTubeAudit:
		// Its slots are fixed UTC times exactly this far apart, so the usual
		// three missed cycles still applies. Its first slot can be up to a
		// full interval after startup, but a leg with no success yet reads as
		// idle and is never judged stale, so that wait cannot alert.
		return searchAuditInterval
	case MechanismTwitchEventSubReconcile:
		return eventSubReconcileInterval
	case MechanismYouTubeWebSubRenew:
		return webSubRenewInterval
	case MechanismCallbackProbe:
		return callbackProbeInterval
	default:
		// Push legs (delivery, not polling): never stale.
		return 0
	}
}

// staleAfter is how long a leg may go quiet before it counts as degraded.
// Zero means "never stale".
func (d *Detector) staleAfter(mechanism string) time.Duration {
	cadence := d.expectedCadence(mechanism)
	if cadence == 0 {
		return 0
	}
	floor := time.Duration(d.staleAlertMinutes()) * time.Minute
	// Three missed cycles, or the configured floor, whichever is longer.
	return max(3*cadence, floor)
}

func (d *Detector) staleAlertMinutes() int {
	if d.cfg.StaleAlertMinutes > 0 {
		return d.cfg.StaleAlertMinutes
	}
	return defaultStaleAlertMinutes
}

// runHealthWatch alerts when a polling leg goes quiet without erroring ,
// the failure mode where a loop is alive but producing nothing.
func (d *Detector) runHealthWatch() {
	for {
		// Published before the first sleep so a dashboard is populated at
		// startup rather than five minutes into it.
		d.publishGauges()

		if !d.sleep(5 * time.Minute) {
			return
		}
		now := time.Now()

		type quietLeg struct {
			mechanism string
			after     time.Duration
		}
		d.mu.Lock()
		var quiet []quietLeg
		for mech, h := range d.health {
			stale := d.staleAfter(mech)
			// Zero means a push leg, which is legitimately silent whenever
			// nobody is streaming.
			if stale == 0 {
				continue
			}
			if !h.lastSuccess.IsZero() && now.Sub(h.lastSuccess) > stale && !h.alerted {
				h.alerted = true
				quiet = append(quiet, quietLeg{mechanism: mech, after: stale})
			}
		}
		d.mu.Unlock()

		for _, q := range quiet {
			slog.Error("live detection leg has gone quiet", "func", "Detector.runHealthWatch",
				"mechanism", q.mechanism, "stale_for", q.after.String())
			d.alerts.NotifyLiveDetectDown(q.mechanism, fmt.Errorf("no successful cycle for %s", q.after), 0)
		}
	}
}

// publishGauges refreshes the point-in-time metrics that cannot be derived
// from counters: current quota standing, watchlist size, and how many
// broadcasts are believed live.
func (d *Detector) publishGauges() {
	if d.cfg.YouTube.Enabled {
		snap := d.gov.Snapshot(time.Now())
		metrics.LiveDetectQuotaSpentToday.WithLabelValues("units").Set(float64(snap.UnitsSpent))
		metrics.LiveDetectQuotaSpentToday.WithLabelValues("search").Set(float64(snap.SearchSpent))
		metrics.LiveDetectQuotaBudget.WithLabelValues("units").Set(float64(snap.UnitBudget))
		metrics.LiveDetectQuotaBudget.WithLabelValues("search").Set(float64(snap.SearchBudget))
		metrics.LiveDetectQuotaBlocked.WithLabelValues("units").Set(boolGauge(snap.UnitsBlocked))
		metrics.LiveDetectQuotaBlocked.WithLabelValues("search").Set(boolGauge(snap.SearchBlocked))
		metrics.LiveDetectWatchlistSize.Set(float64(d.watch.Size()))
	}

	ctx, cancel := d.pollCtx(10 * time.Second)
	defer cancel()
	if active, err := d.sink.ActiveBroadcasts(ctx); err == nil {
		metrics.LiveDetectLiveBroadcasts.Set(float64(len(active)))
	}
}

// boolGauge renders a boolean as the 0/1 a Prometheus gauge expects.
func boolGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// observe hands a confirmed live broadcast to the sink, which dedupes it.
func (d *Detector) observe(ctx context.Context, b Broadcast, mechanism string) {
	if err := d.sink.ObserveLive(ctx, b, mechanism); err != nil {
		slog.Error("failed to record live detection", "func", "Detector.observe",
			"key", b.ChannelKey, "platform", b.Platform, "broadcastId", b.ID,
			"mechanism", mechanism, "err", err)
	}
}

// errNoResolvableLogins reports that none of the configured Twitch logins
// exist, so EventSub can never have a subscription to deliver through.
var errNoResolvableLogins = errors.New("no configured twitch login could be resolved to a broadcaster id")

// reseedFromLedger puts broadcasts the ledger still believes live back on the
// watchlist.
//
// Without this a restart mid-broadcast loses track of a stream it already
// detected: the watchlist is in-memory, so the id would only come back on the
// next discovery pass, and until then nothing would notice the broadcast
// ending - which in turn suppresses the accelerated re-poll that catches a
// restart. Re-seeding cannot cause a duplicate notification, because the
// ledger claim for those broadcasts is already taken.
func (d *Detector) reseedFromLedger() {
	ctx, cancel := d.pollCtx(10 * time.Second)
	defer cancel()

	active, err := d.sink.ActiveBroadcasts(ctx)
	if err != nil {
		slog.Error("failed to re-seed live detection from the ledger", "func", "Detector.reseedFromLedger", "err", err)
		return
	}
	now := time.Now()
	yt, tw := 0, 0
	for _, b := range active {
		if b.ID == "" {
			continue
		}
		switch b.Platform {
		case PlatformYouTube:
			// SeedClaimed, not Seed: these were live by definition, so if one
			// ended while the process was down the first poll must still
			// report the end.
			d.watch.SeedClaimed(b.ID, b.ChannelKey, now)
			yt++
		case PlatformTwitch:
			// Twitch has no watchlist - the poll leg re-derives state from
			// Helix every cycle - but it DOES need to know which broadcast it
			// was tracking. Without this the absence path bails on an empty
			// twitchLiveID, so a broadcast that ended while the process was
			// down keeps ended_at = 0 forever: it is handed back by
			// GetLiveDetections on every subsequent restart and can never be
			// pruned, since pruning only deletes ended rows.
			login := d.twitchLoginFor(b.ChannelKey)
			if login == "" {
				continue
			}
			d.trackTwitchLive(login, b.ID, now)
			tw++
		}
	}
	if yt+tw > 0 {
		slog.Info("re-seeded live detection from the ledger",
			"func", "Detector.reseedFromLedger", "youtube", yt, "twitch", tw)
	}
}

// twitchLoginFor reverses the login -> channel-key map. The map is small and
// this runs once at startup, so a scan beats keeping a second index in sync.
func (d *Detector) twitchLoginFor(channelKey string) string {
	for login, key := range d.twitchTargets {
		if key == channelKey {
			return login
		}
	}
	return ""
}
