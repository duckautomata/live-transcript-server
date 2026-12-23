// Package config defines the server's YAML configuration schema and loader.
// It is a leaf package shared by every binary in cmd/ so the schema is defined
// exactly once.
package config

import (
	"fmt"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

type ChannelConfig struct {
	Name           string `yaml:"name"`
	NumPastStreams int    `yaml:"numPastStreams"`
	AdminKey       string `yaml:"adminKey"`
	// MembersName is the archive server's channel name for this channel's
	// membership keys. Empty means the membership-key admin section is
	// disabled for this channel.
	MembersName string `yaml:"membersName"`
	// DisplayName is the human-readable channel name used in Discord
	// notifications (e.g. "Dokibird" for channel "doki"). Defaults to Name.
	DisplayName string `yaml:"displayName"`
	// TwitchLogin is the channel's Twitch login used to build stream links
	// for Twitch streams. Defaults to lowercase DisplayName.
	//
	// It doubles as the Twitch live-detection target, and detection requires
	// it to be set EXPLICITLY: Helix answers an unknown login with an empty
	// data array rather than an error, so a wrong lowercase-displayName guess
	// reads as "permanently offline" and never surfaces as a failure.
	TwitchLogin string `yaml:"twitchLogin"`
	// YouTubeChannelId is the channel's "UC..." YouTube channel ID, used only
	// by live detection. Empty disables YouTube detection for this channel.
	// It cannot be derived from any other field, so it is resolved by hand at
	// config time and validated at boot rather than at runtime, where a
	// failure would be silent and permanent.
	YouTubeChannelId string `yaml:"youtubeChannelId"`
	// PreferredWorker is the name of the worker that runs this channel
	// whenever it can; the others that list the channel are its backups. The
	// admin page can override it without a restart. Empty means no preference.
	PreferredWorker string `yaml:"preferredWorker"`
}

type R2Config struct {
	AccountId       string `yaml:"accountId"`
	AccessKeyId     string `yaml:"accessKeyId"`
	SecretAccessKey string `yaml:"secretAccessKey"`
	Bucket          string `yaml:"bucket"`
	PublicUrl       string `yaml:"publicUrl"`
}

type StorageConfig struct {
	Type string   `yaml:"type"` // "local" or "r2"; empty defaults to "local"
	R2   R2Config `yaml:"r2"`
}

// ClipsConfig bounds the public clip and trim endpoints. Both need no key and
// run ffmpeg on this server, so on a small box they compete directly with the
// worker's per-line media ingest for CPU and disk.
type ClipsConfig struct {
	// MaxConcurrent is how many clip or trim jobs may run at once, across
	// every channel. A request that finds them all busy waits up to 15
	// seconds for one to free up and is then turned away with a 503 and
	// Retry-After.
	// 0 or unset uses the default of 2.
	MaxConcurrent int `yaml:"maxConcurrent"`
}

type DiscordBotConfig struct {
	Token            string            `yaml:"token"`
	ChannelIDs       []string          `yaml:"channelIds"`
	ChannelMap       map[string]string `yaml:"channelMap"`
	StreamTTLMinutes int               `yaml:"streamTtlMinutes"`
}

type DiscordConfig struct {
	WebhookURL string `yaml:"webhookUrl"`
	// AdminWebhookURL receives the audit record of every admin operation. Set
	// it to route the (chatty, low-urgency) admin log to its own channel;
	// empty falls back to WebhookURL, and admin audit posts are disabled only
	// when both are empty.
	AdminWebhookURL string `yaml:"adminWebhookUrl"`
	// DetectWebhookURL receives live-detection observations. A shadow-mode
	// soak posts one of these per broadcast per channel, so routing them to
	// their own channel keeps the operator alert feed readable. Empty falls
	// back to AdminWebhookURL (which itself falls back to WebhookURL).
	DetectWebhookURL string `yaml:"detectWebhookUrl"`
	NotifyUserID     string `yaml:"notifyUserId"`
	NotifyRoleID     string `yaml:"notifyRoleId"`
	// TranscriptBaseURL is the base URL for transcript links in stream-start
	// notifications, e.g. "https://www.duck-automata.com/live-transcript".
	// If empty, a default is derived from the server version (dev vs prod).
	TranscriptBaseURL string           `yaml:"transcriptBaseUrl"`
	Bot               DiscordBotConfig `yaml:"bot"`
}

// LiveDetectTwitchConfig configures Twitch live detection.
//
// EventSub is the seconds-latency path and polling is the safety net beneath
// it, not an alternative to it: Helix responses are edge-cached, so polling
// detects on the order of a minute no matter how fast it runs. Both legs feed
// the same ledger, so running them together costs one extra notification's
// worth of nothing and tells you which one won.
type LiveDetectTwitchConfig struct {
	Enabled      bool   `yaml:"enabled"`
	ClientId     string `yaml:"clientId"`
	ClientSecret string `yaml:"clientSecret"`
	// EventSub enables the inbound webhook. Requires publicBaseUrl and
	// eventSubSecret. Disabling it leaves polling as the only Twitch leg,
	// which downgrades latency from seconds to about a minute.
	EventSub bool `yaml:"eventSub"`
	// EventSubSecret signs EventSub callbacks. Twitch requires 10-100 ASCII
	// characters and never returns it on a read, so changing it invalidates
	// every existing subscription. The callback URL carries a short
	// fingerprint of it, which is how the reconciler recognises those and
	// recreates them on its first pass, about ten seconds after startup.
	// Generate with: openssl rand -hex 32
	EventSubSecret string `yaml:"eventSubSecret"`
	// PollSeconds is the Helix polling cadence. Values below 60 are clamped:
	// Twitch caches API responses per edge server, so polling faster returns
	// inconsistent results (including a phantom stream-id change that reads as
	// a restart) without detecting anything sooner.
	PollSeconds int `yaml:"pollSeconds"`
}

// LiveDetectYouTubeConfig configures YouTube live detection.
//
// Only API-key-authenticated endpoints are used. Unauthenticated youtube.com
// surfaces (InnerTube, the RSS feed, HTML scraping) are deliberately absent:
// from a datacenter IP their failure mode is reputational drift over days,
// which no health check catches in useful time, and at this channel count they
// would save a few hundred quota units out of ten thousand.
type LiveDetectYouTubeConfig struct {
	Enabled bool   `yaml:"enabled"`
	ApiKey  string `yaml:"apiKey"`
	// WebSub enables push discovery through Google's PubSubHubbub hub.
	// Requires publicBaseUrl. The push carries no live state - it only hands
	// us a video id early, which is what lets the state poller catch the
	// go-live within seconds instead of waiting for a discovery pass.
	WebSub bool `yaml:"webSub"`
	// WebSubSecret is the base secret for per-topic HMAC keys, and for the
	// token in the callback URL that ties the hub's verification handshake to
	// a subscription this server asked for. Changing it moves the callback:
	// the renewal at startup subscribes the new one, and the old subscription
	// lapses with its lease.
	// Generate with: openssl rand -hex 32
	WebSubSecret string `yaml:"webSubSecret"`
	// DiscoverySeconds is how often the uploads and members-only playlists are
	// scanned for video ids we have not seen. This is the latency floor for an
	// UNSCHEDULED surprise go-live; scheduled streams and premieres are already
	// on the watchlist and are caught by the state poller in seconds.
	DiscoverySeconds int `yaml:"discoverySeconds"`
	// DailyUnitBudget caps quota spend, leaving headroom under the API's
	// 10,000/day project allocation for retries and restarts.
	DailyUnitBudget int `yaml:"dailyUnitBudget"`
	// SearchAudit runs a low-rate search.list cross-check that alarms when
	// YouTube says a channel is live and the ledger disagrees. It draws on
	// search.list's own 100-calls-per-day bucket, separate from the units.
	SearchAudit bool `yaml:"searchAudit"`
}

// LiveDetectConfig configures server-side live detection.
//
// Detection observes YouTube and Twitch for configured channels going live,
// announces what it sees through the admin-configured notification events,
// and - only when QueueIncoming is set - queues the stream for the worker.
// Without QueueIncoming it is an observer: it never queues work and never
// touches the streams table, which is how a new deployment proves detection
// trustworthy before the worker is allowed to depend on it.
type LiveDetectConfig struct {
	Enabled bool `yaml:"enabled"`
	// QueueIncoming makes a detected live broadcast queue its URL for the
	// worker, exactly as a Pingcord announcement would. Off by default so an
	// existing shadow-mode deployment keeps observing until the operator has
	// read the soak results and opts in. A members-only YouTube broadcast is
	// queued only with QueueMembersOnly, or once it is opened to everyone
	// while live.
	QueueIncoming bool `yaml:"queueIncoming"`
	// QueueMembersOnly also queues members-only YouTube broadcasts when
	// QueueIncoming is set. Off by default: the worker refuses members-only
	// content, so a queue entry would buy nothing but an hour of futile probes.
	// Turn it on together with a worker that can capture members-only streams.
	QueueMembersOnly bool `yaml:"queueMembersOnly"`
	// PublicBaseURL is this server's externally reachable base URL, e.g.
	// "https://api.example.com". Required for EventSub and WebSub, which
	// register an absolute callback with a third party and therefore cannot
	// derive it from an inbound request. No trailing slash.
	PublicBaseURL string `yaml:"publicBaseUrl"`
	// StaleAlertMinutes is how long a detection leg may go without a
	// successful poll before an alert fires.
	StaleAlertMinutes int                     `yaml:"staleAlertMinutes"`
	Twitch            LiveDetectTwitchConfig  `yaml:"twitch"`
	YouTube           LiveDetectYouTubeConfig `yaml:"youtube"`
}

// DefaultStartTimeoutSeconds is workers.startTimeoutSeconds when unset.
const DefaultStartTimeoutSeconds = 180

// WorkersConfig governs how channels are shared between workers.
type WorkersConfig struct {
	// StartTimeoutSeconds is how long a worker has to produce its first line
	// of a live stream before a backup is given the stream instead. Only the
	// start is timed: the worker that produces a stream's first line keeps
	// the stream. A healthy start takes about a minute, more behind a Twitch
	// pre-roll ad. 0 or unset uses the default of 180; values below 30 are
	// refused.
	StartTimeoutSeconds int `yaml:"startTimeoutSeconds"`
}

type DatabaseConfig struct {
	JournalMode   string `yaml:"journal_mode"`
	BusyTimeoutMS int    `yaml:"busy_timeout_ms"`
	Synchronous   string `yaml:"synchronous"`
	CacheSizeKB   int    `yaml:"cache_size_kb"`
	TempStore     string `yaml:"temp_store"`
	MmapSizeBytes int64  `yaml:"mmap_size_bytes"`
	SkipWarmup    bool   `yaml:"skip_warmup"`
}

type Credentials struct {
	ApiKey string `yaml:"apiKey"`
	// AdminKey gates the site-wide admin page (/admin/ui) and its API: every
	// account, every rule, and the levers to stop abuse. It belongs to the
	// operator alone and is separate from the per-channel admin keys. Empty
	// disables the page.
	AdminKey string `yaml:"adminKey"`
}

// reservedChannelNames are path prefixes the server uses for itself; a
// channel with one of these names would shadow those routes.
var reservedChannelNames = map[string]bool{
	"admin": true, "auth": true, "status": true, "events": true, "livedetect": true, "metrics": true, "health": true, "version": true,
}

// AccountsConfig governs the self-service accounts on the live-transcript
// site, which exist so anyone can run their own notification events.
type AccountsConfig struct {
	// DisableRegistration refuses new sign-ups while leaving existing
	// accounts working. Off by default: the site is meant to be open.
	DisableRegistration bool `yaml:"disableRegistration"`
	// TrustedProxies lists the addresses or CIDR ranges of the reverse
	// proxies in front of this server (Cloudflare's published ranges, a local
	// nginx). The per-address sign-in limits key on the client address the
	// proxy reports (CF-Connecting-IP, then X-Forwarded-For), and that header
	// is only believed when the connection comes from one of these. Empty
	// means the forwarded address is believed from any peer - fine when the
	// server is only reachable through its proxy, which is the usual
	// deployment, and never a concern when there is no proxy at all.
	TrustedProxies []string `yaml:"trustedProxies"`
}

type Config struct {
	Credentials Credentials    `yaml:"credentials"`
	Accounts    AccountsConfig `yaml:"accounts"`
	// ArchiveURL and ArchiveKey connect the admin page to the archive server
	// for membership-key management. Leave blank to disable the feature.
	ArchiveURL string           `yaml:"archiveUrl"`
	ArchiveKey string           `yaml:"archiveKey"`
	Database   DatabaseConfig   `yaml:"database"`
	Storage    StorageConfig    `yaml:"storage"`
	Clips      ClipsConfig      `yaml:"clips"`
	Channels   []ChannelConfig  `yaml:"channels"`
	Workers    WorkersConfig    `yaml:"workers"`
	LiveDetect LiveDetectConfig `yaml:"liveDetect"`
	Discord    DiscordConfig    `yaml:"discord"`
}

var workerNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidWorkerName reports whether name can be a worker's name. It ends up in
// headers, URLs and metric labels.
func ValidWorkerName(name string) bool {
	return workerNamePattern.MatchString(name)
}

// Load reads and validates the configuration at path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("unable to read config file %s: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("unable to unmarshal %s: %w", path, err)
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

// Validate rejects configurations that would previously fail silently at
// runtime (e.g. a typoed storage type falling back to local storage).
func (c Config) Validate() error {
	switch c.Storage.Type {
	case "", "local", "r2":
	default:
		return fmt.Errorf("storage.type must be \"local\" or \"r2\", got %q", c.Storage.Type)
	}
	seen := make(map[string]bool, len(c.Channels))
	for _, ch := range c.Channels {
		if ch.Name == "" {
			return fmt.Errorf("channels[].name must not be empty")
		}
		if seen[ch.Name] {
			return fmt.Errorf("duplicate channel name %q", ch.Name)
		}
		if reservedChannelNames[ch.Name] {
			return fmt.Errorf("channel name %q is reserved for the server's own routes", ch.Name)
		}
		if ch.PreferredWorker != "" && !ValidWorkerName(ch.PreferredWorker) {
			return fmt.Errorf("channel %q: preferredWorker %q: use only letters, digits, - and _ (at most 64)", ch.Name, ch.PreferredWorker)
		}
		seen[ch.Name] = true
	}
	if t := c.Workers.StartTimeoutSeconds; t != 0 && t < 30 {
		return fmt.Errorf("workers.startTimeoutSeconds must be at least 30, got %d", t)
	}
	return nil
}
