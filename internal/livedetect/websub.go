package livedetect

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The public WebSub hub YouTube publishes through, and the topic URL form for
// a channel's upload feed.
const (
	youtubeHubURL      = "https://pubsubhubbub.appspot.com/subscribe"
	youtubeTopicPrefix = "https://www.youtube.com/xml/feeds/videos.xml?channel_id="
)

// WebSub lease handling. The hub caps leases well below what we request, and
// the granted value comes back on the verification GET rather than the
// subscribe response, so renewal is driven off a conservative fixed cadence
// rather than off a value we might never have seen.
const (
	webSubRequestedLease = 432000 * time.Second // 5 days; the hub will cap it
	webSubRenewInterval  = 12 * time.Hour       // renew far more often than needed
	// webSubRequestTimeout is generous on purpose. Google's hub is a legacy
	// App Engine service that is routinely slow to answer a subscribe, and
	// this runs twice a day per channel - so waiting is free, while timing out
	// costs the entire push path until the next renewal cycle.
	webSubRequestTimeout = 45 * time.Second
)

// WebSubMode values on the verification GET.
const (
	WebSubModeSubscribe   = "subscribe"
	WebSubModeUnsubscribe = "unsubscribe"
)

// WebSubClient manages hub subscriptions for YouTube channel feeds.
//
// WebSub here is a DISCOVERY hint, not a detection mechanism. The Atom payload
// carries no live-state field at all - no liveBroadcastContent, no
// liveStreamingDetails, no duration - so a push can only ever mean "a video
// record for this channel was created or changed". What it buys is the video
// id, seconds after a frame appears, which is what lets the state poller catch
// the upcoming->live transition within seconds instead of waiting for a
// discovery pass.
type WebSubClient struct {
	httpClient *http.Client
	// HubURL is injectable for tests.
	HubURL string
	// secret is the base secret; per-topic secrets are derived from it so a
	// leak of one subscription's secret does not compromise the others.
	secret string
}

// NewWebSubClient constructs a hub client.
func NewWebSubClient(secret string) *WebSubClient {
	return &WebSubClient{
		httpClient: &http.Client{Timeout: webSubRequestTimeout},
		HubURL:     youtubeHubURL,
		secret:     secret,
	}
}

// YouTubeTopicURL is the feed topic for a channel id.
func YouTubeTopicURL(channelID string) string {
	return youtubeTopicPrefix + url.QueryEscape(channelID)
}

// TopicSecret derives the per-topic HMAC secret.
//
// Deriving rather than sharing one secret means the hub only ever learns a
// value scoped to one topic, and rotating the base secret rotates all of them
// at once. It is deterministic, so a restart recomputes the same value and
// existing subscriptions keep verifying.
func (c *WebSubClient) TopicSecret(topic string) string {
	if c == nil || c.secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(c.secret))
	mac.Write([]byte(topic))
	return hex.EncodeToString(mac.Sum(nil))
}

// WebSubCallbackTokenParam is the query parameter of the WebSub callback URL
// that carries its token (WebSubClient.CallbackToken). ServeMux routes on the
// path alone, so the token changes nothing about which handler answers.
const WebSubCallbackTokenParam = "token"

// webSubCallbackTokenLen is the token's length in hex digits: 128 bits.
const webSubCallbackTokenLen = 32

// CallbackToken derives the token this server puts in its WebSub callback
// URL, or "" without a secret.
//
// It is what ties a verification handshake to a subscription this server
// asked for. The hub keys a subscription on its exact (topic, callback) pair,
// and a verified subscribe for a pair overrides that subscription's secret and
// lease (W3C WebSub 5.1). Topics are public channel feeds and the callback
// path is fixed, so without something unguessable in the callback anyone could
// subscribe our callback with a secret of their own, have us confirm it, and
// leave every real push failing its signature check until our next renewal -
// and then do it again. A forger without the token can neither get a
// handshake confirmed nor name our subscription's pair to override it.
//
// Derived from the secret rather than stored, so a restart recomputes it and
// the subscription keeps verifying; the label keeps it apart from every
// per-topic secret (TopicSecret), whose inputs are feed URLs. Changing the
// secret therefore moves the callback: the next renewal - at startup - makes a
// new subscription, and the old one lapses with its lease.
func (c *WebSubClient) CallbackToken() string {
	if c == nil || c.secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(c.secret))
	mac.Write([]byte("lt-websub-callback"))
	return hex.EncodeToString(mac.Sum(nil))[:webSubCallbackTokenLen]
}

// Subscribe asks the hub to start (or renew) delivery for a channel's feed.
//
// The hub answers 202 and then verifies asynchronously by GETting the callback
// with a challenge, so a successful return here means "the hub accepted the
// request", not "the subscription is active".
func (c *WebSubClient) Subscribe(ctx context.Context, channelID, callbackURL string) error {
	return c.request(ctx, WebSubModeSubscribe, channelID, callbackURL)
}

// Unsubscribe asks the hub to stop delivery.
func (c *WebSubClient) Unsubscribe(ctx context.Context, channelID, callbackURL string) error {
	return c.request(ctx, WebSubModeUnsubscribe, channelID, callbackURL)
}

func (c *WebSubClient) request(ctx context.Context, mode, channelID, callbackURL string) error {
	topic := YouTubeTopicURL(channelID)

	form := url.Values{}
	form.Set("hub.mode", mode)
	form.Set("hub.topic", topic)
	form.Set("hub.callback", callbackURL)
	form.Set("hub.verify", "async")
	form.Set("hub.secret", c.TopicSecret(topic))
	form.Set("hub.lease_seconds", fmt.Sprint(int(webSubRequestedLease.Seconds())))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.HubURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("build websub %s request: %w", mode, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("websub %s: %w", mode, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	// 202 is the documented async answer; 204 appears for sync verification.
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return &WebSubHTTPError{
			Mode:       mode,
			Status:     resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	return nil
}

// WebSubHTTPError is a non-2xx answer from the hub, carrying the hub's own
// Retry-After when it supplied one.
//
// Google's hub answers an overload with 503 plus Retry-After rather than
// failing the request outright, so honouring that value recovers as fast as the
// hub permits instead of waiting out a backoff we invented.
type WebSubHTTPError struct {
	Mode       string
	Status     int
	RetryAfter time.Duration
}

func (e *WebSubHTTPError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("websub %s returned status %d (hub asked for a retry in %s)",
			e.Mode, e.Status, e.RetryAfter)
	}
	return fmt.Sprintf("websub %s returned status %d", e.Mode, e.Status)
}

// parseRetryAfter reads a Retry-After header in either documented form: delay
// seconds, or an HTTP date. Returns 0 when absent or unparseable.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// WebSubFeed is the Atom document the hub POSTs.
//
// The complete element set is reproduced here to make the point concrete:
// there is NO live-state field anywhere in it. That is the structural reason
// WebSub cannot be the detection mechanism and is only a discovery hint.
type WebSubFeed struct {
	XMLName xml.Name        `xml:"feed"`
	Entries []WebSubEntry   `xml:"entry"`
	Deleted *WebSubDeletion `xml:"deleted-entry"`
}

// WebSubEntry is one video record in the feed.
type WebSubEntry struct {
	ID        string `xml:"id"`
	VideoID   string `xml:"videoId"`
	ChannelID string `xml:"channelId"`
	Title     string `xml:"title"`
	Published string `xml:"published"`
	Updated   string `xml:"updated"`
}

// WebSubDeletion marks a removed video; we ignore these but parse the element
// so a deletion push is recognised rather than logged as malformed.
type WebSubDeletion struct {
	Ref string `xml:"ref,attr"`
}

// ParseWebSubFeed decodes an Atom push.
//
// Namespace prefixes are ignored by encoding/xml's default matching on local
// names, which is what makes `yt:videoId` bind to the VideoID field.
func ParseWebSubFeed(body []byte) (*WebSubFeed, error) {
	var f WebSubFeed
	if err := xml.Unmarshal(body, &f); err != nil {
		return nil, fmt.Errorf("parse websub feed: %w", err)
	}
	return &f, nil
}

// webSubDedupeTTL bounds how long a (videoId, updated) pair is remembered.
// Google's hub is documented to send duplicates and to fire on title and
// description edits, so without this every edit would trigger another burst of
// state polling.
const webSubDedupeTTL = 30 * time.Minute
