package livedetect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/metrics"
)

const (
	reconcileSecret      = "current-eventsub-secret"
	reconcileBroadcaster = "1234" // dokibird, as the fake resolves it
)

// fakeEventSub stands in for Helix's users and EventSub subscription
// endpoints, keeping the subscription list the way Twitch would.
type fakeEventSub struct {
	mu      sync.Mutex
	subs    []EventSubSubscription
	nextID  int
	deleted []string
	// stripQuery stores a created subscription's callback without its query,
	// standing in for a Twitch that does not keep it.
	stripQuery bool
	// createdStatus is the status a created subscription is listed with from
	// the next pass on; the create response itself always says pending.
	createdStatus string
}

func newFakeEventSub(t *testing.T, d *Detector) *fakeEventSub {
	t.Helper()
	f := &fakeEventSub{createdStatus: EventSubStatusEnabled}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	d.twitch.HelixURL = srv.URL
	d.twitch.IDURL = srv.URL
	return f
}

func (f *fakeEventSub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case r.URL.Path == "/oauth2/token":
		tokenHandler(w)
	case r.URL.Path == "/users":
		json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": reconcileBroadcaster, "login": "dokibird"}},
		})
	case r.URL.Path == "/eventsub/subscriptions" && r.Method == http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{"data": f.subs})
	case r.URL.Path == "/eventsub/subscriptions" && r.Method == http.MethodPost:
		var body struct {
			Type      string            `json:"type"`
			Condition map[string]string `json:"condition"`
			Transport EventSubTransport `json:"transport"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		// Twitch allows one subscription per type and condition per client
		// id, whatever its callback.
		for _, s := range f.subs {
			if s.Type == body.Type && s.Condition["broadcaster_user_id"] == body.Condition["broadcaster_user_id"] {
				w.WriteHeader(http.StatusConflict)
				return
			}
		}
		f.nextID++
		callback := body.Transport.Callback
		if f.stripQuery {
			u, _ := url.Parse(callback)
			u.RawQuery = ""
			callback = u.String()
		}
		sub := EventSubSubscription{
			ID: fmt.Sprintf("new-%d", f.nextID), Status: EventSubStatusVerificationPending,
			Type: body.Type, Condition: body.Condition,
			Transport: EventSubTransport{Method: "webhook", Callback: callback},
			CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]any{"data": []EventSubSubscription{sub}})
		// Twitch verifies the callback after answering; by the next pass the
		// subscription has whatever status that handshake left it in.
		sub.Status = f.createdStatus
		f.subs = append(f.subs, sub)
	case r.URL.Path == "/eventsub/subscriptions" && r.Method == http.MethodDelete:
		id := r.URL.Query().Get("id")
		f.deleted = append(f.deleted, id)
		f.subs = slices.DeleteFunc(f.subs, func(s EventSubSubscription) bool { return s.ID == id })
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// add lists a subscription as if it already existed, created an hour ago.
func (f *fakeEventSub) add(id, typ, status, callback string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs = append(f.subs, EventSubSubscription{
		ID: id, Status: status, Type: typ,
		Condition: map[string]string{"broadcaster_user_id": reconcileBroadcaster},
		Transport: EventSubTransport{Method: "webhook", Callback: callback},
		CreatedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano),
	})
}

func (f *fakeEventSub) snapshot() (subs []EventSubSubscription, deleted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.subs), slices.Clone(f.deleted)
}

// reconcileDetector builds a Twitch-only detector with EventSub on, under a
// path-prefixed base like production's.
func reconcileDetector(t *testing.T) *Detector {
	t.Helper()
	d, err := New(config.LiveDetectConfig{
		Enabled:       true,
		PublicBaseURL: "https://api.example.test/live",
		Twitch: config.LiveDetectTwitchConfig{
			Enabled: true, ClientId: "c", ClientSecret: "s",
			EventSub: true, EventSubSecret: reconcileSecret,
		},
	}, testChannels(), &recordingSink{}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// ourCallback is our callback carrying the fingerprint of secret.
func ourCallback(secret string) string {
	return "https://api.example.test/live" + TwitchEventSubPath + "?" + eventSubCallbackKeyParam + "=" + eventSubKeyFingerprint(secret)
}

func eventSubGauge(state string) float64 {
	return testutil.ToFloat64(metrics.LiveDetectEventSubSubs.WithLabelValues(state))
}

func eventSubGapHealth(d *Detector) legHealth {
	d.mu.Lock()
	defer d.mu.Unlock()
	return *d.legHealthLocked(MechanismTwitchEventSub)
}

func TestEventSubKeyFingerprint(t *testing.T) {
	a, b := eventSubKeyFingerprint("first-secret-value"), eventSubKeyFingerprint("second-secret-value")
	if len(a) != 8 {
		t.Errorf("fingerprint %q is %d characters, want 8", a, len(a))
	}
	if a == b {
		t.Error("two secrets must not share a fingerprint")
	}
	if a != eventSubKeyFingerprint("first-secret-value") {
		t.Error("the fingerprint must be stable, or every restart would recreate every subscription")
	}
}

// Twitch never returns a subscription's secret, so after eventSubSecret is
// changed a subscription made with the old one used to look current: kept,
// while every notification it carried failed its signature check here. Its
// callback's fingerprint now gives it away, and one with no fingerprint at all
// predates it. Both are recreated; a current one is left alone.
func TestReconcileRecreatesSubscriptionsMadeWithAnotherSecret(t *testing.T) {
	d := reconcileDetector(t)
	f := newFakeEventSub(t, d)
	f.add("old-secret", EventSubTypeStreamOnline, EventSubStatusEnabled, ourCallback("previous-eventsub-secret"))
	f.add("current", EventSubTypeStreamOffline, EventSubStatusEnabled, ourCallback(reconcileSecret))

	d.reconcileEventSub()

	subs, deleted := f.snapshot()
	if !slices.Equal(deleted, []string{"old-secret"}) {
		t.Fatalf("deleted = %v, want only the subscription made with the old secret", deleted)
	}
	byType := map[string]EventSubSubscription{}
	for _, s := range subs {
		byType[s.Type] = s
	}
	if s := byType[EventSubTypeStreamOnline]; s.ID == "old-secret" || s.Transport.Callback != ourCallback(reconcileSecret) {
		t.Errorf("stream.online = %+v, want it recreated with the current callback", s)
	}
	if s := byType[EventSubTypeStreamOffline]; s.ID != "current" {
		t.Errorf("stream.offline = %+v, want the current subscription kept", s)
	}
	// The recreated one is still mid-handshake, so it is pending, not enabled.
	if got := eventSubGauge("enabled"); got != 1 {
		t.Errorf("enabled gauge = %v, want 1", got)
	}
	if got := eventSubGauge("pending"); got != 1 {
		t.Errorf("pending gauge = %v, want 1", got)
	}

	// The legacy shape: a callback with no fingerprint at all.
	d2 := reconcileDetector(t)
	f2 := newFakeEventSub(t, d2)
	legacy := "https://api.example.test/live" + TwitchEventSubPath
	f2.add("legacy-on", EventSubTypeStreamOnline, EventSubStatusEnabled, legacy)
	f2.add("legacy-off", EventSubTypeStreamOffline, EventSubStatusEnabled, legacy)
	d2.reconcileEventSub()
	if _, deleted := f2.snapshot(); len(deleted) != 2 {
		t.Errorf("deleted = %v, want both fingerprint-less subscriptions recreated", deleted)
	}

	// Once recreated, the next pass leaves everything alone.
	d2.reconcileEventSub()
	if _, deleted := f2.snapshot(); len(deleted) != 2 {
		t.Errorf("deleted = %v after a second pass, want nothing more", deleted)
	}
}

// A subscription is ours only when its callback has our host AND our path. A
// second deployment under another path on the same host - prod at /live and
// dev at /dev-live, say - or on another host entirely, made with another
// secret, must never be touched, or the two would tear down each other's
// subscriptions on every pass. Twitch allows one subscription per type and
// broadcaster per app, so our creates are refused (409); that is reported as
// "elsewhere", with an alert that says so, not as a failed create or a
// callback Twitch cannot reach.
func TestReconcileLeavesOtherDeploymentsAlone(t *testing.T) {
	d := reconcileDetector(t)
	f := newFakeEventSub(t, d)
	f.add("dev-path", EventSubTypeStreamOnline, EventSubStatusEnabled,
		"https://api.example.test/dev-live"+TwitchEventSubPath+"?v=ffffffff")
	f.add("other-host", EventSubTypeStreamOffline, EventSubStatusEnabled,
		"https://elsewhere.example.test/live"+TwitchEventSubPath)
	alerts := captureAuditAlerts(t, d)

	d.reconcileEventSub()
	d.reconcileEventSub() // the gap alert takes two passes

	subs, deleted := f.snapshot()
	if len(deleted) != 0 {
		t.Fatalf("deleted %v; another deployment's subscriptions must never be touched", deleted)
	}
	if len(subs) != 2 {
		t.Errorf("subs = %+v, want only the other deployments' two", subs)
	}
	if got := eventSubGauge("elsewhere"); got != 2 {
		t.Errorf("elsewhere gauge = %v, want 2", got)
	}
	d.mu.Lock()
	reconcileFailures := d.legHealthLocked(MechanismTwitchEventSubReconcile).failures
	d.mu.Unlock()
	if reconcileFailures != 0 {
		t.Errorf("a subscription held elsewhere counted as a failed create (%d failures)", reconcileFailures)
	}
	select {
	case p := <-alerts:
		if desc := alertDescription(t, p); !strings.Contains(desc, "held by another callback") {
			t.Errorf("alert = %q, want it to say the subscriptions are held elsewhere", desc)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no gap alert after two passes")
	}
}

// A subscription made with our secret at an address we no longer use - the
// publicBaseUrl changed - blocks our create just the same (409). It is ours,
// so it is replaced at once rather than left until Twitch gives up on it.
func TestReconcileTakesOverItsOldAddress(t *testing.T) {
	d := reconcileDetector(t)
	f := newFakeEventSub(t, d)
	old := "https://old.example.test/live" + TwitchEventSubPath + "?" + eventSubCallbackKeyParam + "=" + eventSubKeyFingerprint(reconcileSecret)
	f.add("old-online", EventSubTypeStreamOnline, EventSubStatusEnabled, old)
	f.add("old-offline", EventSubTypeStreamOffline, EventSubStatusEnabled, old)

	d.reconcileEventSub()

	subs, deleted := f.snapshot()
	slices.Sort(deleted)
	if want := []string{"old-offline", "old-online"}; !slices.Equal(deleted, want) {
		t.Errorf("deleted = %v, want %v", deleted, want)
	}
	for _, s := range subs {
		if s.Transport.Callback != ourCallback(reconcileSecret) {
			t.Errorf("subscription %s still points at %s", s.ID, s.Transport.Callback)
		}
	}
	if len(subs) != 2 {
		t.Errorf("subs = %+v, want ours for both types", subs)
	}
	if got := eventSubGauge("elsewhere"); got != 0 {
		t.Errorf("elsewhere gauge = %v, want 0", got)
	}
}

// Were Twitch to store a callback without its query, every subscription would
// read as made with another secret on every pass. One this process created is
// never judged that way, so the churn stops after the first recreation.
func TestReconcileKeepsWhatItCreatedWhateverTheListedCallback(t *testing.T) {
	d := reconcileDetector(t)
	f := newFakeEventSub(t, d)
	f.stripQuery = true

	d.reconcileEventSub()
	subs, _ := f.snapshot()
	if len(subs) != 2 {
		t.Fatalf("subs = %+v, want both created", subs)
	}

	for range 3 {
		d.reconcileEventSub()
	}
	if _, deleted := f.snapshot(); len(deleted) != 0 {
		t.Fatalf("deleted %v; subscriptions this process created must not be churned", deleted)
	}
	if got := eventSubGauge("enabled"); got != 2 {
		t.Errorf("enabled gauge = %v, want 2", got)
	}
}

// When Twitch cannot reach the callback, every pass deletes the subscription
// that failed its handshake and creates a fresh, pending one. Counting those as
// enabled made the gauge read enabled == wanted and kept the gap alert, which
// exists for exactly this, from ever firing.
func TestEventSubGapAlertsWhenVerificationKeepsFailing(t *testing.T) {
	d := reconcileDetector(t)
	f := newFakeEventSub(t, d)
	f.createdStatus = EventSubStatusVerificationFailed

	d.reconcileEventSub()
	if got := eventSubGauge("enabled"); got != 0 {
		t.Errorf("pass 1: enabled gauge = %v, want 0 while the handshakes are pending", got)
	}
	if got := eventSubGauge("pending"); got != 2 {
		t.Errorf("pass 1: pending gauge = %v, want 2", got)
	}
	if got := eventSubGauge("wanted"); got != 2 {
		t.Errorf("pass 1: wanted gauge = %v, want 2", got)
	}
	if h := eventSubGapHealth(d); h.alerted {
		t.Fatal("pass 1 alerted; one pass can be a handshake still in flight")
	}

	d.reconcileEventSub()
	if _, deleted := f.snapshot(); len(deleted) != 2 {
		t.Errorf("deleted = %v, want both failed subscriptions recreated", deleted)
	}
	if got := eventSubGauge("enabled"); got != 0 {
		t.Errorf("pass 2: enabled gauge = %v, want 0", got)
	}
	if h := eventSubGapHealth(d); !h.alerted {
		t.Error("two passes without an enabled subscription must alert")
	}
}

// The healthy path: a pass right after creating reads as short, and the next
// one, with the handshakes done, clears it before it can alert.
func TestEventSubGapClearsOnceTheHandshakesComplete(t *testing.T) {
	d := reconcileDetector(t)
	newFakeEventSub(t, d)

	d.reconcileEventSub()
	if h := eventSubGapHealth(d); h.failures != 1 {
		t.Errorf("after creating: failures = %d, want 1 (nothing is enabled yet)", h.failures)
	}

	d.reconcileEventSub()
	if got := eventSubGauge("enabled"); got != 2 {
		t.Errorf("enabled gauge = %v, want 2", got)
	}
	if got := eventSubGauge("pending"); got != 0 {
		t.Errorf("pending gauge = %v, want 0", got)
	}
	if h := eventSubGapHealth(d); h.failures != 0 || h.alerted {
		t.Errorf("health = %+v, want the gap cleared without an alert", h)
	}
}
