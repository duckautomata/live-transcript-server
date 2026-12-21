package livedetect

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"live-transcript-server/internal/metrics"
)

// twitchAbsencesBeforeEnd is how many consecutive polls must omit a
// previously-live login before we believe the stream ended.
//
// Helix responses are edge-cached per server, so a successful 200 can simply
// omit a channel that is genuinely still live. That looks identical to
// "offline" and is not caught by the "never treat an error as offline" rule,
// because it is not an error. Requiring three consecutive absences across more
// than a poll interval each is what stops a cache miss from ending a broadcast
// mid-stream and corrupting the ledger.
const twitchAbsencesBeforeEnd = 3

// eventSubReconcileInterval is how often subscriptions are reconciled against
// Twitch's view of them.
const eventSubReconcileInterval = 15 * time.Minute

// twitchPollInterval is the effective Helix cadence, clamped at the floor.
func (d *Detector) twitchPollInterval() time.Duration {
	s := d.cfg.Twitch.PollSeconds
	if s < minTwitchPollSeconds {
		if s > 0 {
			slog.Warn("twitch pollSeconds below the floor; clamping",
				"func", "Detector.twitchPollInterval", "configured", s, "using", minTwitchPollSeconds)
		}
		s = defaultTwitchPollSeconds
	}
	return time.Duration(s) * time.Second
}

// runTwitchPoll is the level-triggered Twitch leg.
//
// It is the SAFETY NET, not the latency path. Helix caches its responses, so
// this detects on the order of a minute however fast it runs - EventSub is the
// only seconds-scale Twitch mechanism. What polling provides is the guarantee:
// it re-derives ground truth every cycle, so it recovers on its own from a
// missed webhook, a revoked subscription, a Cloudflare block, or a restart
// during a live stream, none of which an edge-triggered path can recover from.
func (d *Detector) runTwitchPoll() {
	// A short initial delay lets the process finish booting before the first
	// outbound call, and staggers the legs.
	if !d.sleep(5 * time.Second) {
		return
	}
	for {
		d.twitchPollOnce()
		if !d.sleep(d.twitchPollInterval()) {
			return
		}
	}
}

func (d *Detector) twitchPollOnce() {
	logins := make([]string, 0, len(d.twitchTargets))
	for login := range d.twitchTargets {
		logins = append(logins, login)
	}
	slices.Sort(logins) // deterministic request shape, easier to read in logs
	if len(logins) == 0 {
		return
	}

	ctx, cancel := d.pollCtx(d.twitchPollInterval())
	defer cancel()

	streams, err := d.twitch.GetStreams(ctx, logins)
	if err != nil {
		// An error means "I don't know", never "offline": absence counters are
		// deliberately left untouched so a transient outage cannot accumulate
		// into a false stream end.
		d.recordFailure(MechanismTwitchPoll, err)
		return
	}
	d.recordSuccess(MechanismTwitchPoll)

	present := make(map[string]TwitchStream, len(streams))
	for _, s := range streams {
		login := strings.ToLower(s.UserLogin)
		key, ok := d.twitchTargets[login]
		if !ok {
			continue
		}
		// Anything that is not a first-class live broadcast (a rerun or a
		// playlist) is dropped BEFORE the sink. There is no claim-without-
		// notify path, so filtering has to happen here or not at all.
		if s.Type != "" && s.Type != "live" {
			slog.Debug("skipping non-live twitch stream type", "func", "Detector.twitchPollOnce",
				"key", key, "login", login, "type", s.Type)
			continue
		}
		present[login] = s

		startedAt, _ := time.Parse(time.RFC3339, s.StartedAt)
		d.observe(ctx, Broadcast{
			Platform:   PlatformTwitch,
			ChannelKey: key,
			ID:         s.ID,
			URL:        TwitchChannelURL(login),
			Title:      s.Title,
			Game:       strings.TrimSpace(s.GameName),
			StartedAt:  startedAt,
		}, MechanismTwitchPoll)
	}

	d.reconcileTwitchAbsences(ctx, logins, present)
}

// reconcileTwitchAbsences turns repeated absence from a successful Helix
// response into an end, once the absence is credible.
func (d *Detector) reconcileTwitchAbsences(ctx context.Context, logins []string, present map[string]TwitchStream) {
	for _, e := range d.applyTwitchPresence(logins, present, time.Now()) {
		slog.Info("twitch broadcast ended", "func", "Detector.reconcileTwitchAbsences",
			"login", e.login, "broadcastId", e.id)
		if err := d.sink.ObserveEnded(ctx, PlatformTwitch, e.id); err != nil {
			slog.Error("failed to mark twitch broadcast ended", "func", "Detector.reconcileTwitchAbsences",
				"broadcastId", e.id, "err", err)
		}
	}
}

// twitchEnding is one broadcast the poll leg concluded has finished.
type twitchEnding struct{ login, id string }

// applyTwitchPresence folds one Helix response into the tracked live state and
// returns the broadcasts that ended.
//
// The lock covers only the state update, never the sink calls: reporting an end
// takes a database write, and holding this mutex across it would block the
// EventSub delivery path behind it. The unlock is deferred so no panic in here
// can leave the mutex held - it is shared with the webhook handlers, and
// leaking it once would wedge both legs permanently and hang shutdown.
func (d *Detector) applyTwitchPresence(logins []string, present map[string]TwitchStream, now time.Time) []twitchEnding {
	var ended []twitchEnding

	d.twitchAbsentMu.Lock()
	defer d.twitchAbsentMu.Unlock()

	for _, login := range logins {
		if s, ok := present[login]; ok {
			d.twitchAbsent[login] = 0
			prev := d.twitchLiveID[login]
			// A CHANGED stream id on a present channel is a restart: the
			// broadcaster's ingest dropped past the reconnect grace window and
			// Twitch minted a new id. Overwriting silently would leave the old
			// broadcast live in the ledger forever. This only fires for an id
			// we are currently tracking, so a stale Helix page carrying an id
			// we already ended cannot resurrect it.
			if prev != "" && prev != s.ID {
				ended = append(ended, twitchEnding{login: login, id: prev})
			}
			d.twitchLiveID[login] = s.ID
			d.twitchLiveSince[login] = now
			continue
		}

		liveID := d.twitchLiveID[login]
		if liveID == "" {
			continue // nothing was live; absence is unremarkable
		}
		d.twitchAbsent[login]++
		if d.twitchAbsent[login] >= twitchAbsencesBeforeEnd {
			ended = append(ended, twitchEnding{login: login, id: liveID})
			delete(d.twitchLiveID, login)
			delete(d.twitchLiveSince, login)
			d.twitchAbsent[login] = 0
		}
	}
	return ended
}

// TwitchEnvelope is the JSON body of every EventSub callback.
type TwitchEnvelope struct {
	Challenge    string               `json:"challenge"`
	Subscription EventSubSubscription `json:"subscription"`
	Event        json.RawMessage      `json:"event"`
}

// TwitchStreamOnlineEvent is the stream.online payload.
type TwitchStreamOnlineEvent struct {
	ID                   string `json:"id"`
	BroadcasterUserID    string `json:"broadcaster_user_id"`
	BroadcasterUserLogin string `json:"broadcaster_user_login"`
	BroadcasterUserName  string `json:"broadcaster_user_name"`
	Type                 string `json:"type"`
	StartedAt            string `json:"started_at"`
}

// TwitchStreamOfflineEvent is the stream.offline payload.
type TwitchStreamOfflineEvent struct {
	BroadcasterUserID    string `json:"broadcaster_user_id"`
	BroadcasterUserLogin string `json:"broadcaster_user_login"`
	BroadcasterUserName  string `json:"broadcaster_user_name"`
}

// SeenEventSubMessage reports whether an EventSub message id was already
// handled, recording it if not.
//
// Callers must apply this ONLY to notifications. A redelivered verification
// handshake answered with an empty body puts the subscription into
// webhook_callback_verification_failed, which Twitch does not retry out of.
func (d *Detector) SeenEventSubMessage(msgID string, now time.Time) bool {
	if d == nil {
		return false
	}
	return d.seen.SeenOrRecord(msgID, now)
}

// HandleEventSubNotification processes one verified stream.online or
// stream.offline. It runs AFTER the HTTP handler has already answered, so
// nothing here affects the response Twitch sees.
//
// Work for a single broadcaster is serialised: an offline and the online that
// follows it (a restart) would otherwise be free to execute in either order,
// and an offline applied after the online would end the NEW broadcast instead
// of the old one - precisely the case restart detection exists to handle.
func (d *Detector) HandleEventSubNotification(ctx context.Context, env TwitchEnvelope, sentAt time.Time) {
	if d == nil {
		return
	}

	broadcasterID := env.Subscription.Condition["broadcaster_user_id"]
	lk, _ := d.eventSubOrder.LoadOrStore(broadcasterID, &sync.Mutex{})
	mu := lk.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	switch env.Subscription.Type {
	case EventSubTypeStreamOnline:
		var ev TwitchStreamOnlineEvent
		if err := json.Unmarshal(env.Event, &ev); err != nil {
			slog.Error("undecodable stream.online event", "func", "Detector.HandleEventSubNotification", "err", err)
			return
		}
		d.handleStreamOnline(ctx, ev)

	case EventSubTypeStreamOffline:
		var ev TwitchStreamOfflineEvent
		if err := json.Unmarshal(env.Event, &ev); err != nil {
			slog.Error("undecodable stream.offline event", "func", "Detector.HandleEventSubNotification", "err", err)
			return
		}
		d.handleStreamOffline(ctx, ev, sentAt)

	default:
		slog.Warn("unexpected eventsub subscription type", "func", "Detector.HandleEventSubNotification",
			"type", env.Subscription.Type)
	}
}

func (d *Detector) handleStreamOnline(ctx context.Context, ev TwitchStreamOnlineEvent) {
	login := strings.ToLower(ev.BroadcasterUserLogin)
	key, ok := d.twitchTargets[login]
	if !ok {
		// A leftover subscription, a config change, or another deployment
		// sharing the client id. Drop it before the sink, which would reject
		// an unknown channel as an error.
		slog.Warn("eventsub notification for an unconfigured channel",
			"func", "Detector.handleStreamOnline", "login", login, "broadcasterId", ev.BroadcasterUserID)
		return
	}
	// Reruns and playlists are not live broadcasts; drop before the sink.
	if ev.Type != "" && ev.Type != "live" {
		slog.Info("ignoring non-live stream.online", "func", "Detector.handleStreamOnline",
			"key", key, "type", ev.Type)
		return
	}

	d.recordSuccess(MechanismTwitchEventSub)

	startedAt, _ := time.Parse(time.RFC3339, ev.StartedAt)
	// The event carries no title and no category. Enriching it here would mean
	// a Helix call on the latency path, which is exactly what EventSub exists to
	// avoid. The sink looks both up AFTER it has claimed and queued the
	// broadcast (LookupTwitchStream), so the audience announcement still
	// carries them.
	d.observe(ctx, Broadcast{
		Platform:   PlatformTwitch,
		ChannelKey: key,
		ID:         ev.ID,
		URL:        TwitchChannelURL(login),
		StartedAt:  startedAt,
	}, MechanismTwitchEventSub)

	d.trackTwitchLive(login, ev.ID, time.Now())
}

// twitchStreamLookupTimeout bounds the after-the-fact stream lookup. It runs
// off the detection path, but it does sit between the claim and the audience
// announcement, so it must not stall that for long either.
const twitchStreamLookupTimeout = 5 * time.Second

// TwitchStreamInfo is what LookupTwitchStream learned about a channel's
// current stream: the two details EventSub's stream.online payload lacks.
// Either may be empty.
type TwitchStreamInfo struct {
	Title string
	// Game is the category being streamed, e.g. "Just Chatting".
	Game string
}

// LookupTwitchStream asks Helix for the title and category of a channel's
// current stream.
//
// It exists because EventSub's stream.online payload has neither, and
// EventSub wins the ledger claim for nearly every Twitch go-live. The sink
// calls this after the claim and after the worker queue write, so the one
// Helix round trip lands between detection and announcement rather than on
// the latency path.
//
// The channel endpoint is asked first: it carries the title whether or not
// Helix considers the stream live yet, and right after stream.online the
// streams endpoint can still say "offline" for a few seconds - which used to
// come back as no title at all. The streams endpoint is the fallback for a
// broadcaster whose id was never resolved (no EventSub configured, in which
// case the poll leg supplies titles itself anyway).
//
// The category rides along on whichever answer supplies the title; it never
// costs a request of its own. A channel that answered with a category but a
// blank title is remembered, so the stream's title can still be paired with
// it when the streams endpoint has no category to offer. Best-effort: whatever
// could not be learned comes back empty and the announcement goes out without
// it. Nil-receiver-safe.
func (d *Detector) LookupTwitchStream(ctx context.Context, channelKey string) TwitchStreamInfo {
	var info TwitchStreamInfo
	if d == nil || d.twitch == nil {
		return info
	}
	login := d.twitchLoginFor(channelKey)
	if login == "" {
		return info
	}
	ctx, cancel := context.WithTimeout(ctx, twitchStreamLookupTimeout)
	defer cancel()

	if id := d.twitchUserIDFor(channelKey); id != "" {
		ch, err := d.twitch.GetChannel(ctx, id)
		if err != nil {
			slog.Warn("could not look up the title of a detected twitch stream from its channel; trying the stream",
				"func", "Detector.LookupTwitchStream", "key", channelKey, "broadcasterId", id, "err", err)
		} else if ch != nil {
			info.Game = strings.TrimSpace(ch.GameName)
			if title := strings.TrimSpace(ch.Title); title != "" {
				info.Title = title
				return info
			}
		}
	}

	streams, err := d.twitch.GetStreams(ctx, []string{login})
	if err != nil {
		slog.Warn("could not look up the title of a detected twitch stream",
			"func", "Detector.LookupTwitchStream", "key", channelKey, "err", err)
		return info
	}
	for _, s := range streams {
		if strings.ToLower(s.UserLogin) == login {
			info.Title = strings.TrimSpace(s.Title)
			if game := strings.TrimSpace(s.GameName); game != "" {
				info.Game = game
			}
			return info
		}
	}
	slog.Warn("helix reports no live stream for a channel that just went live; announcing without a title",
		"func", "Detector.LookupTwitchStream", "key", channelKey, "login", login)
	return info
}

// twitchUserIDFor is the numeric broadcaster id resolved for a channel key,
// or "" when EventSub never resolved one.
func (d *Detector) twitchUserIDFor(channelKey string) string {
	for id, key := range d.twitchUserIDs {
		if key == channelKey {
			return id
		}
	}
	return ""
}

// trackTwitchLive records the broadcast currently believed live for a login.
//
// The unlock is deferred rather than written out: this mutex is taken on the
// EventSub delivery path AND the poll path, so leaking it once - to a panic
// between Lock and Unlock - would wedge the poll leg permanently and hang
// shutdown, since the blocked goroutine holds the app WaitGroup.
func (d *Detector) trackTwitchLive(login, broadcastID string, now time.Time) {
	d.twitchAbsentMu.Lock()
	defer d.twitchAbsentMu.Unlock()
	d.twitchLiveID[login] = broadcastID
	d.twitchLiveSince[login] = now
	d.twitchAbsent[login] = 0
}

// clearTwitchLive forgets the tracked broadcast for a login and returns what it
// was, or "" when the offline should be ignored as out-of-order.
func (d *Detector) clearTwitchLive(login string, sentAt time.Time) (id string, ignored bool) {
	d.twitchAbsentMu.Lock()
	defer d.twitchAbsentMu.Unlock()

	id = d.twitchLiveID[login]
	trackedSince := d.twitchLiveSince[login]
	// The per-broadcaster mutex gives mutual exclusion, not arrival ordering:
	// an offline and the online that followed it can still be handled in
	// either order. Comparing Twitch's own send timestamp against when we
	// started tracking the current broadcast is what stops a late-arriving
	// offline from ending the restart that superseded it.
	if id != "" && !trackedSince.IsZero() && sentAt.Before(trackedSince) {
		return "", true
	}
	delete(d.twitchLiveID, login)
	delete(d.twitchLiveSince, login)
	d.twitchAbsent[login] = 0
	return id, false
}

func (d *Detector) handleStreamOffline(ctx context.Context, ev TwitchStreamOfflineEvent, sentAt time.Time) {
	login := strings.ToLower(ev.BroadcasterUserLogin)
	if _, ok := d.twitchTargets[login]; !ok {
		return
	}

	d.recordSuccess(MechanismTwitchEventSub)

	id, ignored := d.clearTwitchLive(login, sentAt)
	if ignored {
		slog.Info("ignoring a stream.offline that predates the broadcast we are tracking",
			"func", "Detector.handleStreamOffline", "login", login)
		return
	}

	if id == "" {
		// We never saw this broadcast start - a restart during downtime, or a
		// stream that began before the process did. Nothing to end.
		slog.Info("stream.offline for a broadcast we never saw start",
			"func", "Detector.handleStreamOffline", "login", login)
		return
	}
	if err := d.sink.ObserveEnded(ctx, PlatformTwitch, id); err != nil {
		slog.Error("failed to mark twitch broadcast ended", "func", "Detector.handleStreamOffline",
			"broadcastId", id, "err", err)
	}
}

// HandleEventSubRevocation reacts to Twitch dropping a subscription. The
// reconciler recreates it on its next pass; this exists so the operator hears
// about it rather than discovering it through silence.
func (d *Detector) HandleEventSubRevocation(sub EventSubSubscription) {
	if d == nil {
		return
	}
	slog.Error("twitch revoked an eventsub subscription", "func", "Detector.HandleEventSubRevocation",
		"id", sub.ID, "type", sub.Type, "status", sub.Status,
		"broadcasterId", sub.Condition["broadcaster_user_id"])
	d.alerts.NotifyLiveDetectRevoked(sub.Type, sub.Status, sub.Condition["broadcaster_user_id"])
}

// runEventSubReconcile keeps Twitch's subscriptions matching what we want.
func (d *Detector) runEventSubReconcile() {
	if !d.sleep(10 * time.Second) {
		return
	}
	for {
		d.reconcileEventSub()
		if !d.sleep(eventSubReconcileInterval) {
			return
		}
	}
}

// eventSubCallbackKeyParam is the query parameter of the EventSub callback
// URL that carries eventSubKeyFingerprint. ServeMux routes on the path alone,
// so it changes nothing about which handler answers.
const eventSubCallbackKeyParam = "v"

// eventSubKeyFingerprint identifies the secret a subscription was created
// with: eight hex digits of an HMAC under it, far too few to help anyone guess
// the secret, and enough that two secrets share one by chance once in four
// billion.
//
// It exists because Twitch never returns a subscription's secret. Without it,
// a subscription made with an earlier eventSubSecret looked exactly like a
// current one, so after the secret was changed the reconciler kept it while
// every notification it carried failed its signature check here and was
// answered 403 - revocation included - until Twitch eventually gave up on it.
// With it in the callback URL, such a subscription is recognised and replaced
// on the reconciler's first pass, ten seconds after startup.
func eventSubKeyFingerprint(secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("lt-eventsub-callback"))
	return hex.EncodeToString(mac.Sum(nil))[:8]
}

// Why reconcileEventSub deleted a subscription, for its log line.
const (
	eventSubDropUnwanted = "unwanted"
	// eventSubDropUndelivered is a status that is not delivering and is not
	// a young handshake either.
	eventSubDropUndelivered = "not delivering"
	// eventSubDropStale is a subscription made with a different secret, or
	// before the callback carried a fingerprint (eventSubKeyFingerprint).
	eventSubDropStale = "made with another secret"
)

// reconcileEventSub resolves broadcaster ids, then creates missing
// subscriptions and removes stale ones.
//
// Deletion is scoped by CALLBACK HOST AND PATH, not merely by "we did not want
// this". The subscription list is per client id, so a dev box or a twitch-cli
// session sharing the credentials appears here too - and so does a second
// deployment under another path on the same host. Deleting those would have
// the two deployments tear down each other's subscriptions every reconcile
// pass, and the resulting silence is exactly the failure this design exists to
// prevent.
//
// But Twitch allows ONE subscription per type and broadcaster per client id,
// whatever its callback, so where another callback holds one our create is
// refused with a 409 (errEventSubExists). Then the holder's fingerprint
// decides (takeOverEventSub): made with our eventSubSecret, it is this
// deployment under an address it no longer uses (publicBaseUrl changed), so it
// is replaced at once; otherwise it belongs to someone else, is left alone,
// and is reported as "elsewhere" - this deployment gets no notifications for
// that broadcaster until it is gone. Two deployments watching the same channel
// therefore need separate Twitch apps; sharing one, they need different
// eventSubSecrets, or each would take the other's subscriptions over every
// pass.
//
// Within our own, the callback's fingerprint decides whether a subscription was
// made with the current eventSubSecret (eventSubCallbackStale).
func (d *Detector) reconcileEventSub() {
	ctx, cancel := d.pollCtx(30 * time.Second)
	defer cancel()

	if len(d.twitchUserIDs) == 0 {
		if err := d.resolveTwitchUserIDs(ctx); err != nil {
			d.recordFailure(MechanismTwitchEventSub, err)
			return
		}
	}

	subs, err := d.twitch.ListEventSubSubscriptions(ctx)
	if err != nil {
		d.recordFailure(MechanismTwitchEventSub, err)
		return
	}

	callback := d.twitchCallbackURL()
	owner := callbackOwner(callback)
	fingerprint := eventSubKeyFingerprint(d.cfg.Twitch.EventSubSecret)
	now := time.Now()

	// What we want: online+offline for every resolved broadcaster.
	want := map[string]bool{}
	for id := range d.twitchUserIDs {
		want[EventSubTypeStreamOnline+"|"+id] = true
		want[EventSubTypeStreamOffline+"|"+id] = true
	}

	// have is every wanted key a subscription covers, delivering or not yet;
	// enabled and pending split it by whether Twitch is delivering on it yet.
	// Only enabled is a subscription that works.
	have, enabled, pending := map[string]bool{}, map[string]bool{}, map[string]bool{}
	// ownCreated carries eventSubCreated forward, keeping only what is still
	// listed so it cannot grow without bound.
	ownCreated := map[string]bool{}
	// foreign is, by wanted key, a subscription another callback holds: what
	// a create for that key will collide with.
	foreign := map[string]EventSubSubscription{}
	stale := 0
	for _, s := range subs {
		if owner == "" || callbackOwner(s.Transport.Callback) != owner {
			// Another callback's subscription: never touched here.
			if key := s.Type + "|" + s.Condition["broadcaster_user_id"]; want[key] {
				foreign[key] = s
			}
			continue
		}
		key := s.Type + "|" + s.Condition["broadcaster_user_id"]
		var drop string
		switch {
		case !want[key]:
			drop = eventSubDropUnwanted
		// ALLOWLIST, not a denylist. Twitch has many non-delivering statuses
		// (verification failed, notification_failures_exceeded, user removed,
		// authorization revoked, version removed), and treating anything not
		// explicitly known-bad as healthy meant a webhook Cloudflare was
		// blocking would be adopted as working and never repaired - the exact
		// silent failure this whole design is supposed to make impossible.
		case s.Status != EventSubStatusEnabled && !pendingAndYoung(s, now):
			drop = eventSubDropUndelivered
		case d.eventSubCallbackStale(s, fingerprint):
			drop = eventSubDropStale
			stale++
		}
		if drop != "" {
			// Unwanted, unusable or unverifiable, and pointed at our callback:
			// safe to remove.
			if err := d.twitch.DeleteEventSubSubscription(ctx, s.ID); err != nil {
				slog.Warn("failed to delete stale eventsub subscription",
					"func", "Detector.reconcileEventSub", "id", s.ID, "reason", drop, "err", err)
				continue
			}
			slog.Info("deleted stale eventsub subscription", "func", "Detector.reconcileEventSub",
				"id", s.ID, "type", s.Type, "status", s.Status, "reason", drop)
			continue
		}
		have[key] = true
		if s.Status == EventSubStatusEnabled {
			enabled[key] = true
		} else {
			pending[key] = true
		}
		if d.eventSubCreated[s.ID] {
			ownCreated[s.ID] = true
		}
	}
	if stale > 0 {
		slog.Warn("eventsub subscriptions were made with a different eventSubSecret; recreating them",
			"func", "Detector.reconcileEventSub", "count", stale)
	}

	created, failed, elsewhere := 0, 0, 0
	for key := range want {
		if have[key] {
			continue
		}
		typ, broadcasterID, _ := strings.Cut(key, "|")
		sub, err := d.twitch.CreateEventSubSubscription(ctx, typ, broadcasterID, callback, d.cfg.Twitch.EventSubSecret)
		if errors.Is(err, errEventSubExists) {
			holder, listed := foreign[key]
			switch {
			case !listed:
				// Not in the list we just read: one made since, perhaps by
				// another deployment. The next pass will see it.
			case eventSubFingerprint(holder) == fingerprint:
				sub, err = d.takeOverEventSub(ctx, holder, typ, broadcasterID, callback)
			default:
				elsewhere++
				slog.Warn("another callback holds this eventsub subscription; Twitch allows one per type and broadcaster per app, so this deployment gets none",
					"func", "Detector.reconcileEventSub", "type", typ, "broadcasterId", broadcasterID,
					"id", holder.ID, "status", holder.Status, "heldBy", callbackOwner(holder.Transport.Callback))
				continue
			}
		}
		if err != nil {
			failed++
			slog.Error("failed to create eventsub subscription", "func", "Detector.reconcileEventSub",
				"type", typ, "broadcasterId", broadcasterID, "err", err)
			continue
		}
		created++
		ownCreated[sub.ID] = true
		// A webhook subscription starts out waiting for its verification
		// handshake; it is only enabled once Twitch has heard back.
		if sub.Status == EventSubStatusEnabled {
			enabled[key] = true
		} else {
			pending[key] = true
		}
		slog.Info("created eventsub subscription", "func", "Detector.reconcileEventSub",
			"id", sub.ID, "type", sub.Type, "status", sub.Status, "broadcasterId", broadcasterID)
	}
	d.eventSubCreated = ownCreated
	for key := range enabled {
		delete(pending, key) // a duplicate still pending does not make an enabled key pending
	}

	// Health for the RECONCILER, not for delivery. Recording success against
	// MechanismTwitchEventSub here would make the leg report healthy purely
	// because Twitch answered an API call - while zero notifications were
	// arriving. Delivery health is driven only by real deliveries.
	if failed > 0 {
		d.recordFailure(MechanismTwitchEventSubReconcile,
			fmt.Errorf("%d of %d wanted subscriptions could not be created", failed, len(want)))
	} else {
		d.recordSuccess(MechanismTwitchEventSubReconcile)
	}

	// A subscription that stays un-enabled across consecutive passes means
	// Twitch cannot deliver to the callback - most often something in front of
	// the server challenging its Go-http-client user agent. Latched so it
	// alerts once per outage rather than every reconcile.
	//
	// Judged on what is ENABLED, never on what was merely recreated. When the
	// callback is blocked, every pass deletes the subscription that failed
	// its handshake and creates a fresh, pending one; counting those as
	// present made every such pass look complete, so the gauge read enabled
	// == wanted and the alert this exists for could never fire. A pass right
	// after a recreation reads as short too, which is why it takes two.
	notEnabled := len(want) - len(enabled)
	metrics.LiveDetectEventSubSubs.WithLabelValues("wanted").Set(float64(len(want)))
	metrics.LiveDetectEventSubSubs.WithLabelValues("enabled").Set(float64(len(enabled)))
	metrics.LiveDetectEventSubSubs.WithLabelValues("pending").Set(float64(len(pending)))
	// elsewhere: wanted, but held by another callback under the same app.
	metrics.LiveDetectEventSubSubs.WithLabelValues("elsewhere").Set(float64(elsewhere))
	d.noteEventSubGap(notEnabled > 0 || failed > 0, notEnabled, failed, elsewhere)

	if created > 0 {
		slog.Info("eventsub reconciliation complete", "func", "Detector.reconcileEventSub",
			"created", created, "failed", failed, "elsewhere", elsewhere, "wanted", len(want))
	}
}

// eventSubFingerprint is the eventSubKeyFingerprint a subscription's callback
// carries, or "" when it carries none.
func eventSubFingerprint(s EventSubSubscription) string {
	u, err := url.Parse(s.Transport.Callback)
	if err != nil {
		return ""
	}
	return u.Query().Get(eventSubCallbackKeyParam)
}

// takeOverEventSub replaces holder - a subscription made with our secret at an
// address we no longer use - with one at callback, once: deleted, then the
// create retried.
func (d *Detector) takeOverEventSub(ctx context.Context, holder EventSubSubscription, typ, broadcasterID, callback string) (*EventSubSubscription, error) {
	if err := d.twitch.DeleteEventSubSubscription(ctx, holder.ID); err != nil {
		return nil, fmt.Errorf("delete the subscription at our old address %s: %w", callbackOwner(holder.Transport.Callback), err)
	}
	slog.Info("replacing an eventsub subscription made with our secret at another address",
		"func", "Detector.reconcileEventSub", "id", holder.ID, "type", typ, "broadcasterId", broadcasterID,
		"oldCallback", callbackOwner(holder.Transport.Callback))
	return d.twitch.CreateEventSubSubscription(ctx, typ, broadcasterID, callback, d.cfg.Twitch.EventSubSecret)
}

// pendingAndYoung reports whether a subscription is legitimately mid-handshake
// rather than stuck. A sub created seconds ago in this same pass has not had
// time to verify; one still pending a full reconcile interval later never will.
func pendingAndYoung(s EventSubSubscription, now time.Time) bool {
	if s.Status != EventSubStatusVerificationPending {
		return false
	}
	created, err := time.Parse(time.RFC3339Nano, s.CreatedAt)
	if err != nil {
		// An unreadable timestamp is treated as NOT young, so the
		// subscription is recreated rather than trusted indefinitely.
		return false
	}
	return now.Sub(created) < 10*time.Minute
}

// noteEventSubGap latches an alert for subscriptions that will not come up.
// notEnabled counts the wanted subscriptions not enabled, those that could not
// be created included; failed counts the creates that failed, and elsewhere
// the ones refused because another callback holds the subscription.
func (d *Detector) noteEventSubGap(bad bool, notEnabled, failed, elsewhere int) {
	d.mu.Lock()
	h := d.legHealthLocked(MechanismTwitchEventSub)
	var alert bool
	if bad {
		h.failures++
		// Two consecutive bad passes: one can be a handshake still in flight.
		alert = h.failures >= 2 && !h.alerted
		if alert {
			h.alerted = true
		}
	} else {
		h.failures = 0
	}
	d.mu.Unlock()

	if alert {
		slog.Error("twitch eventsub subscriptions are not reaching the enabled state",
			"func", "Detector.noteEventSubGap", "notEnabled", notEnabled, "failed", failed, "elsewhere", elsewhere)
		err := fmt.Errorf("%d subscription(s) are not enabled; Twitch cannot deliver to the callback (check for a bot challenge on Go-http-client)", notEnabled)
		if elsewhere > 0 && elsewhere == notEnabled {
			// Nothing is wrong with the callback: the subscriptions exist,
			// pointed somewhere else.
			err = fmt.Errorf("%d subscription(s) are held by another callback under the same Twitch app (see the log for where); Twitch allows one per type and broadcaster, so give each deployment its own app or eventSubSecret", elsewhere)
		} else if elsewhere > 0 {
			err = fmt.Errorf("%d subscription(s) are not enabled, %d of them held by another callback under the same Twitch app; for the rest, Twitch cannot deliver to the callback (check for a bot challenge on Go-http-client)", notEnabled, elsewhere)
		}
		d.alerts.NotifyLiveDetectDown(MechanismTwitchEventSub, err, 0)
	}
}

// resolveTwitchUserIDs maps configured logins to numeric broadcaster ids.
// Logins Twitch does not know are simply absent from the response, so each
// missing one is reported rather than silently skipped.
func (d *Detector) resolveTwitchUserIDs(ctx context.Context) error {
	logins := make([]string, 0, len(d.twitchTargets))
	for login := range d.twitchTargets {
		logins = append(logins, login)
	}
	slices.Sort(logins)

	users, err := d.twitch.GetUsers(ctx, logins)
	if err != nil {
		return err
	}
	for _, login := range logins {
		u, ok := users[login]
		if !ok {
			slog.Error("twitch does not know this login; no eventsub subscription will exist for it",
				"func", "Detector.resolveTwitchUserIDs", "login", login, "key", d.twitchTargets[login])
			continue
		}
		d.twitchUserIDs[u.ID] = d.twitchTargets[login]
	}
	if len(d.twitchUserIDs) == 0 {
		return errNoResolvableLogins
	}
	return nil
}

// callbackOwner reduces a callback URL to what decides whose subscription it
// is: its host, case-folded, and its path. "" when it cannot be parsed. The
// query is left out on purpose: it carries the key fingerprint, which says
// how current one of our subscriptions is, not whose it is.
func callbackOwner(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Host) + u.Path
}

// eventSubCallbackStale reports whether one of our subscriptions was made with
// a different eventSubSecret than this process signs with: its callback's
// fingerprint is not the current one. One with no fingerprint predates it and
// is recreated once for the same reason - nothing says which secret it has.
//
// A subscription this process created itself is never stale, whatever its
// listed callback says: it was made with this process's secret. That is
// insurance. Were Twitch ever to store a callback without its query, every
// subscription would read as stale and be torn down and recreated on every
// pass; this way that happens at most once per start.
func (d *Detector) eventSubCallbackStale(s EventSubSubscription, fingerprint string) bool {
	if d.eventSubCreated[s.ID] {
		return false
	}
	return eventSubFingerprint(s) != fingerprint
}
