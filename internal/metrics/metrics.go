// Package metrics declares every Prometheus metric for the server. It must be
// the ONLY package in the module that registers metrics on the default
// registry - promauto panics on duplicate registration, so keeping all
// registration here makes that constraint structural. Metric names are part of
// the operational interface (dashboards, alerts) and must not change casually.
package metrics

import (
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// Server Based

	// BuildInfo has one series, valued 1, labeled with the running build's
	// version; main sets it once at startup (SetBuildInfo). A change of
	// version marks a deploy, and joining on it (* on() group_left(version))
	// puts the version next to any other series.
	BuildInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_build_info",
		Help: "Always 1, labeled with the version of the running build.",
	},
		[]string{"version"},
	)

	ActiveConnections = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "lt_active_connections",
		Help: "The current number of active connections.",
	})
	TotalConnections = promauto.NewCounter(prometheus.CounterOpts{
		Name: "lt_total_connections",
		Help: "The total number of connections.",
	})
	ConnectionDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name: "lt_connection_duration_seconds",
		Help: "The duration of connections in seconds.",
		Buckets: []float64{
			1, 5, 10, 30, // seconds
			60, 300, 600, 1800, // minutes
			3600, 5400, 7200, 14400, // hours
		},
	})
	MessagesTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "lt_messages_total",
		Help: "The total number of messages.",
	})
	MessageProcessingDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name: "lt_message_processing_duration_seconds",
		Help: "The duration of message processing.",
	})
	MediaProcessingDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "lt_media_processing_duration_seconds",
		Help: "The duration of media processing steps in seconds.",
		Buckets: []float64{
			0.01, 0.05, 0.1, 0.5, 1, 2.5, 5, 10,
		},
	},
		[]string{"step", "key"},
	)
	RequestProcessingDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "lt_request_processing_duration_seconds",
		Help: "The duration of request processing steps in seconds.",
		Buckets: []float64{
			0.0001, 0.0005, 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
		},
	},
		[]string{"handler", "step", "key"},
	)
	ServerOOS = promauto.NewCounter(prometheus.CounterOpts{
		Name: "lt_server_oos",
		Help: "The total number of times the server was out-of-sync with the client.",
	})
	WebsocketError = promauto.NewCounter(prometheus.CounterOpts{
		Name: "lt_websocket_errors",
		Help: "The total number of errors for the Websocket.",
	})
	// WebsocketDisconnects counts every viewer whose connection was upgraded
	// exactly once, when it ends, under the first cause found for it (see
	// ws.DisconnectReason, which owns the values and resolves each series
	// once, creating them all at zero at startup):
	//   - client_closed: the viewer sent a close frame (closed the tab,
	//     navigated away, its client reconnecting). A reverse-proxy reload or
	//     restart lands here for every viewer too: Caddy sends the backend a
	//     1001 Going Away close frame for each proxied WebSocket.
	//   - client_gone: the connection ended without one (network dropped,
	//     device asleep, a proxy cut it) or was reset.
	//   - too_many_frames, malformed_frame, frame_too_large: the viewer broke
	//     the protocol and was dropped (frame budget, a frame that is not a
	//     message or a ping without its data, a frame over 64 KiB).
	//   - read_error: reading failed any other way (a WebSocket protocol
	//     violation, an unexpected network error).
	//   - send_queue_full, pong_queue_full: the viewer stopped reading and
	//     its queue filled.
	//   - write_timeout, write_error: a write to the viewer timed out, or
	//     failed some other way.
	//   - sync_failed: its sync could not be built, so it was closed and told
	//     to reconnect before it joined (it is not in lt_total_connections).
	//   - shutdown: the server shut down (a viewer whose sync the shutdown
	//     interrupted never joined either). Counted in app.Close, after
	//     main's httpServer.Shutdown has closed the listener that also serves
	//     /metrics, so it is never scraped: a deploy shows up only as the
	//     restart and the reconnect burst that follows.
	WebsocketDisconnects = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_websocket_disconnects_total",
		Help: "WebSocket viewers whose connection ended, each counted once, by reason: client_closed (includes a reverse-proxy reload or restart), client_gone, too_many_frames, malformed_frame, frame_too_large, read_error, send_queue_full, pong_queue_full, write_timeout, write_error, sync_failed (never joined; not in lt_total_connections), shutdown (counted after /metrics has closed, so never scraped).",
	},
		[]string{"reason"},
	)
	// WSSyncs and WSSyncBuildDuration cover the initial sync each joining
	// viewer is sent (server.channelFeed). The sync is built once and shared
	// until the channel's next write, or until its last viewer leaves
	// (releaseIdleSync), so built counts the connects that paid for a build
	// and cached the ones a current shared sync served. A failed build closes
	// the viewer's connection (sync_failed in lt_websocket_disconnects_total;
	// one failed by shutdown counts as shutdown, which is never scraped).
	// Resolve a channel's series once with WSSyncFor; InitKey creates them
	// at zero.
	WSSyncs = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_ws_sync_total",
		Help: "WebSocket viewers by how their initial sync was served: cached (the channel's shared sync was current), built (this viewer's connect built it) or failed (building it failed and the viewer was disconnected).",
	},
		[]string{"key", "result"},
	)
	// WSSyncBuildDuration is observed for successful builds only, so its
	// count matches lt_ws_sync_total{result="built"}. Viewers joining the
	// channel, and writes to it, wait for a build in progress.
	WSSyncBuildDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "lt_ws_sync_build_duration_seconds",
		Help: "Time to build a channel's shared WebSocket sync (reading the stream, transcript and past streams, and encoding them), for each build that succeeded.",
		Buckets: []float64{
			0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, // sub-second
			1, 2.5, 5, 10, // a slow database
		},
	},
		[]string{"key"},
	)
	// Http400Errors and Http500Errors are counted only by the request
	// middleware (server.MetricsMiddleware), once per response, from the
	// status it wrote. Handlers never touch them: hand-placed increments
	// missed whole classes of responses (the auth middlewares' 403s, the
	// mux's own 404s and 405s) and counted others twice. They carry no
	// labels, so they exist from startup and an increase() alert sees the
	// very first error; lt_http_requests_total has the per-route breakdown.
	Http400Errors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "lt_400_errors",
		Help: "HTTP responses with a 4xx status, all routes. Requests the client abandoned before the response was sent (code 499 in lt_http_requests_total) are not counted.",
	})
	Http500Errors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "lt_500_errors",
		Help: "HTTP responses with a 5xx status, all routes, deliberate busy 503s and timed-out clip and trim jobs (500 with X-Clip-Error: timeout) included. A fault shared by several requests counts once per response; an error answered to a client that had already left is a 499, not counted here, unless it was alerted on as a fault.",
	})

	// HTTP request metrics, recorded by server.MetricsMiddleware around the
	// whole route table. route is the ServeMux pattern the request matched
	// ("GET /{channel}/transcript/{streamID}", never the raw path), or
	// "OPTIONS (preflight)" for CORS preflights, or "unmatched" for the mux's
	// own 404s and 405s, so it stays low-cardinality. /metrics is served
	// outside the middleware: a scrape would otherwise always see itself in
	// flight and dominate the request rate of a quiet server.
	HTTPRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_http_requests_total",
		Help: "HTTP requests handled, by route and status code, counted when the handler returns. 499: the client went away before the response was sent (an error status answered to a departed client counts here too). 101: an accepted WebSocket upgrade, counted when the connection closes.",
	},
		[]string{"route", "code"},
	)
	// HTTPRequestDuration leaves out the long-lived routes (WebSocket
	// connections, the worker's /events and the admin page's long polls):
	// they last as long as the viewer stays or the poll waits, which would
	// swamp every percentile. lt_connection_duration_seconds covers the
	// WebSocket ones.
	HTTPRequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "lt_http_request_duration_seconds",
		Help: "Time spent handling HTTP requests, by route. WebSocket connections and long polls are excluded.",
		Buckets: []float64{
			0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, // sub-second
			1, 2.5, 5, 10, 30, 60, 120, // seconds: /media commits run up to 2 minutes, clip and trim jobs up to 100 s
		},
	},
		[]string{"route"},
	)
	HTTPRequestsInFlight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "lt_http_requests_in_flight",
		Help: "HTTP requests currently being handled. WebSocket connections, long polls and /metrics scrapes are excluded.",
	})

	// Public clip and trim jobs (server/clip_jobs.go, which owns the label
	// values and creates every series at zero at startup). kind is clip or
	// trim. A job is one run of the work: identical concurrent requests
	// share one, so there can be fewer jobs than requests in progress.
	ClipJobs = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_clip_jobs",
		Help: "Clip and trim jobs in progress, by kind (clip/trim) and state: waiting for one of the process-wide job slots, or running in one.",
	},
		[]string{"kind", "state"},
	)
	// ClipRejections counts requests, not jobs: a job whose slot wait runs
	// out (15 s, server.clipSlotWait) turns away every request sharing it.
	// Requests the limits did not refuse - a bad request (4xx), a caller that
	// left, a job stopped by shutdown, a job that ran out of time (a fault,
	// answered with a 500 marked X-Clip-Error: timeout and counted by job in
	// lt_clip_timeouts_total) - are not counted.
	ClipRejections = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_clip_rejections_total",
		Help: "Clip and trim requests the limits turned away before any work ran, by kind and reason: rate_limited (the address's per-minute limit, 429), in_flight_cap (the address already has its maximum of requests in progress, 429), busy (no job slot came free within 15 s, 503).",
	},
		[]string{"kind", "reason"},
	)
	ClipJobsShared = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_clip_jobs_shared_total",
		Help: "Clip and trim requests that joined an identical job already in progress instead of starting their own, by kind.",
	},
		[]string{"kind"},
	)
	// ClipTimeouts counts jobs, not requests: a job that runs past its
	// timeout (100 s from its start, the wait for a slot included,
	// server.clipJobTimeout) counts once however many requests share it.
	// Every request still waiting on it gets a 500 marked X-Clip-Error:
	// timeout, which lt_http_requests_total counts under code 500 with the
	// other faults, once per response; this tells the timeouts apart.
	ClipTimeouts = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_clip_timeouts_total",
		Help: "Clip and trim jobs stopped because they ran past their 100 s timeout (the wait for a slot included), by kind. Counted once per job, however many requests shared it; each request still waiting got a 500 with X-Clip-Error: timeout.",
	},
		[]string{"kind"},
	)
	MemoryUsage = promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "lt_memory_usage_bytes",
		Help: "The current memory usage.",
	},
		func() float64 {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return float64(m.Alloc)
		},
	)

	// Key Based
	//
	// The lt_stream_*_per_key gauges are DEPRECATED and kept only until the
	// dashboards have moved off them. They are counters in disguise: an
	// in-memory count reset when the channel's next stream starts, so every
	// restart wipes the count for the stream that is running (and the series
	// stays absent until its next event). Use the matching lt_total_*_per_key
	// counter instead, with increase() over the range of interest, which also
	// survives restarts as an ordinary counter reset. InitKey creates the
	// counters at zero for every channel at startup so that increase() counts
	// the first event after a restart too.
	ClientsPerKey = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_clients_per_key",
		Help: "The number of clients per key.",
	},
		[]string{"key"},
	)

	TotalAudioPlayed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_total_audio_played_per_key",
		Help: "The total number of successful calls to the /audio endpoint.",
	},
		[]string{"key"},
	)
	StreamAudioPlayed = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_stream_audio_played_per_key",
		Help: "DEPRECATED: use increase(lt_total_audio_played_per_key). Successful /audio calls since the channel's latest stream started; lost on restart.",
	},
		[]string{"key"},
	)
	TotalVideoPlayed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_total_video_played_per_key",
		Help: "The total number of successful calls to the /video endpoint.",
	},
		[]string{"key"},
	)
	StreamVideoPlayed = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_stream_video_played_per_key",
		Help: "DEPRECATED: use increase(lt_total_video_played_per_key). Successful /video calls since the channel's latest stream started; lost on restart.",
	},
		[]string{"key"},
	)
	TotalFramesDownloads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_total_frame_downloads_per_key",
		Help: "The total number of successful calls to the /frame endpoint.",
	},
		[]string{"key"},
	)
	StreamFramesDownloads = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_stream_frame_downloads_per_key",
		Help: "DEPRECATED: use increase(lt_total_frame_downloads_per_key). Successful /frame calls since the channel's latest stream started; lost on restart.",
	},
		[]string{"key"},
	)

	TotalTranscriptFetches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_total_transcript_fetches_per_key",
		Help: "The total number of successful calls to the /transcript endpoint (past stream transcripts).",
	},
		[]string{"key"},
	)
	StreamTranscriptFetches = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_stream_transcript_fetches_per_key",
		Help: "DEPRECATED: use increase(lt_total_transcript_fetches_per_key). Successful /transcript calls since the channel's latest stream started; lost on restart.",
	},
		[]string{"key"},
	)
	TranscriptFetchLines = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "lt_transcript_fetch_lines",
		Help: "The number of transcript lines returned by the /transcript endpoint.",
		Buckets: []float64{
			0, 10, 50, 100, 250, 500, 1000, 2500, 5000, 10000,
		},
	},
		[]string{"key"},
	)
	// PastStreamFetchAge is observed on every successful /transcript fetch of
	// a stream that is no longer live and has a known activation time. The
	// web client loads the live stream over the WebSocket and calls
	// /transcript only when a viewer opens a past stream, so in practice that
	// is every fetch, and the count matches lt_total_transcript_fetches_per_key.
	// The age runs from when the stream was activated, which is also roughly
	// when its first media was stored and so when object-storage retention
	// starts counting.
	//
	// The buckets resolve the R2 retention window (about 7 days, plus the
	// length of the stream and a sweep before its row is dropped) to a day or
	// better, finer still in the first day, where back-to-back streams and
	// stream restarts put most fetches. The long tail is for local storage,
	// which keeps a number of streams rather than a number of days. Fetches
	// are rare, so read this as a distribution over a long range
	// (increase(..._bucket[$__range])) rather than as a rate.
	PastStreamFetchAge = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "lt_past_stream_fetch_age_seconds",
		Help: "Age of a past stream (now minus its activation time), in seconds, each time its transcript is fetched.",
		Buckets: []float64{
			1800, 3600, 7200, 14400, 21600, 32400, 43200, 64800, // 30m, 1h, 2h, 4h, 6h, 9h, 12h, 18h
			86400, 129600, 172800, 259200, 345600, 432000, 518400, 604800, // 1d, 1.5d, 2d, 3d, 4d, 5d, 6d, 7d
			691200, 864000, 1209600, 2592000, // 8d, 10d, 14d, 30d
		},
	},
		[]string{"key"},
	)

	TotalAudioClipped = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_total_audio_clipped_per_key",
		Help: "The total number of successful audio clips created.",
	},
		[]string{"key"},
	)
	StreamAudioClipped = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_stream_audio_clipped_per_key",
		Help: "DEPRECATED: use increase(lt_total_audio_clipped_per_key). Audio clips created since the channel's latest stream started; lost on restart.",
	},
		[]string{"key"},
	)
	TotalVideoClipped = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_total_video_clipped_per_key",
		Help: "The total number of successful video clips created.",
	},
		[]string{"key"},
	)
	StreamVideoClipped = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_stream_video_clipped_per_key",
		Help: "DEPRECATED: use increase(lt_total_video_clipped_per_key). Video clips created since the channel's latest stream started; lost on restart.",
	},
		[]string{"key"},
	)

	TotalAudioTrimmed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_total_audio_trim_per_key",
		Help: "The total number of successful audio clips trimmed.",
	},
		[]string{"key"},
	)
	StreamAudioTrimmed = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_stream_audio_trim_per_key",
		Help: "DEPRECATED: use increase(lt_total_audio_trim_per_key). Audio trims since the channel's latest stream started; lost on restart.",
	},
		[]string{"key"},
	)
	TotalVideoTrimmed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_total_video_trim_per_key",
		Help: "The total number of successful video clips trimmed.",
	},
		[]string{"key"},
	)
	StreamVideoTrimmed = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_stream_video_trim_per_key",
		Help: "DEPRECATED: use increase(lt_total_video_trim_per_key). Video trims since the channel's latest stream started; lost on restart.",
	},
		[]string{"key"},
	)

	// ActivatedStreams mirrors the database, not events: set it only through
	// SetActiveStream and ClearActiveStream, which keep it to at most one
	// series per channel whatever the title did in between. The server
	// rebuilds it from the streams table at startup, so a stream that is live
	// across a redeploy stays on the dashboard.
	ActivatedStreams = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_activated_streams_per_key",
		Help: "The channel's live stream, labeled with its ID and title, valued at its start time in unix seconds. At most one series per key; absent while nothing is live.",
	},
		[]string{"key", "stream_id", "stream_title"},
	)

	// Workers. A worker label is the name in the worker's config, or
	// "default" for one that does not send a name; the server only takes
	// names from holders of the worker API key.

	// ChannelWorker is set through SetChannelWorker, which keeps it to one
	// series per channel.
	ChannelWorker = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_channel_worker",
		Help: "The worker each channel is on, one series per key: 1 when it is the preferred worker or none is set, 2 when it is standing in for the preferred one.",
	},
		[]string{"key", "worker"},
	)
	WorkerOnline = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_worker_online",
		Help: "Whether the worker's heartbeats are arriving (1) or it is offline (0).",
	},
		[]string{"worker"},
	)
	WorkerPaused = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_worker_paused",
		Help: "Whether the worker is paused (1), so it only gets channels no other worker can take.",
	},
		[]string{"worker"},
	)
	// WorkerFailovers counts live streams given to another worker before
	// their first line. After it a stream never changes worker.
	WorkerFailovers = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_worker_failovers_total",
		Help: "Live streams moved to another worker because this one had produced no line, by reason: offline, no_lines (ran out of time), gave_up (said it cannot start it), problem (reported one) or paused.",
	},
		[]string{"key", "worker", "reason"},
	)
	WorkerStartsFailed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_worker_starts_failed_total",
		Help: "Live streams marked as offline because no worker could start them.",
	},
		[]string{"key"},
	)
	WorkerStartSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "lt_worker_start_seconds",
		Help:    "Time from the server seeing a stream live to its first line, by the worker that produced it. Includes the turns of any workers that failed first.",
		Buckets: []float64{15, 30, 45, 60, 90, 120, 180, 240, 300, 450, 600, 1200},
	},
		[]string{"worker"},
	)
	WorkerRejected = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_worker_rejected_total",
		Help: "Worker requests refused because the channel or stream is another worker's, by request: activate, line, sync, media, incoming or restart.",
	},
		[]string{"key", "worker", "request"},
	)

	// Live detection (shadow mode). LiveDetectDetections incrementing more
	// than once for a single broadcast is the alarm bell for a dedupe failure:
	// the ledger claim is supposed to make it exactly one per broadcast.
	LiveDetectPolls = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_livedetect_polls_total",
		Help: "Live-detection poll cycles by mechanism and outcome (ok/error/skipped).",
	},
		[]string{"mechanism", "result"},
	)
	LiveDetectDetections = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_livedetect_detections_total",
		Help: "Broadcasts first detected, by channel, platform and the mechanism that won the claim.",
	},
		[]string{"key", "platform", "mechanism"},
	)
	LiveDetectDelaySeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "lt_livedetect_delay_seconds",
		Help: "Seconds between the platform-reported stream start and our detection of it.",
		Buckets: []float64{
			1, 2, 5, 10, 15, 30, 45,
			60, 120, 300, 600,
		},
	},
		[]string{"platform", "mechanism", "scheduled"},
	)
	// LiveDetectWebhooks results by source:
	//   - twitch: accepted, duplicate, verification, revocation,
	//     bad-signature, stale (outside the freshness window), missing-headers,
	//     malformed, unknown-type.
	//   - websub: accepted, verification, bad-signature, bad-mode,
	//     bad-challenge, unknown-topic, malformed, bad-token (a verification
	//     GET without our callback token, refused), stale-callback (a push to
	//     a callback carrying an old token, acknowledged and dropped; expected
	//     for up to 5 days after an eventSubSecret change).
	//   - twitch-eventsub, youtube-websub (the callback probe): probe-ok,
	//     probe-intercepted.
	LiveDetectWebhooks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_livedetect_webhooks_total",
		Help: "Inbound detection webhook requests and callback probes, by source and outcome (accepted, duplicate, verification, bad-signature, stale, bad-token, stale-callback, malformed, probe-ok, probe-intercepted, and others).",
	},
		[]string{"source", "result"},
	)
	LiveDetectLastSuccess = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_livedetect_last_success_timestamp_seconds",
		Help: "Unix time of the last successful poll per mechanism; a stale value means that leg is down.",
	},
		[]string{"mechanism"},
	)
	LiveDetectQuotaUnits = promauto.NewCounter(prometheus.CounterOpts{
		Name: "lt_livedetect_youtube_quota_units_total",
		Help: "YouTube Data API quota units spent by live detection.",
	})
	// LiveDetectQuotaSpentToday tracks spend against the CURRENT quota day.
	// The counter above is process-lifetime and cannot answer "am I about to
	// run out today", because the API's day resets at midnight Pacific and a
	// counter never resets at all.
	LiveDetectQuotaSpentToday = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_livedetect_youtube_quota_spent_today",
		Help: "YouTube quota consumed so far in the current quota day, by bucket (units/search).",
	},
		[]string{"bucket"},
	)
	LiveDetectQuotaBudget = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_livedetect_youtube_quota_budget",
		Help: "Self-imposed daily ceiling per YouTube quota bucket.",
	},
		[]string{"bucket"},
	)
	// LiveDetectQuotaBlocked is 1 while a bucket's circuit breaker is tripped.
	// The two buckets are independent, so search exhaustion must be visibly
	// distinct from unit exhaustion.
	LiveDetectQuotaBlocked = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_livedetect_youtube_quota_blocked",
		Help: "1 when a YouTube quota bucket is exhausted and polling is paused until the daily reset.",
	},
		[]string{"bucket"},
	)
	// LiveDetectWatchlistSize is the single best indicator of the churn bug
	// class: it should collapse to a handful within minutes of startup, and a
	// value that stays high means ordinary uploads are being recycled.
	LiveDetectWatchlistSize = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "lt_livedetect_watchlist_size",
		Help: "YouTube video ids currently being polled for live state.",
	})
	LiveDetectLiveBroadcasts = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "lt_livedetect_live_broadcasts",
		Help: "Broadcasts the ledger currently believes are live.",
	})
	// LiveDetectEventSubSubs distinguishes enabled subscriptions from wanted
	// ones. Delivery failing silently is EventSub's characteristic fault, and a
	// wanted-but-not-enabled subscription is the only advance warning.
	// "enabled" counts only subscriptions Twitch reports as delivering;
	// "pending" ones are still waiting for the callback verification
	// handshake, so a recreate shows as pending, never as enabled, until the
	// callback actually answers. "elsewhere" counts wanted subscriptions that
	// another callback under the same Twitch app already holds (Twitch allows
	// one per type and broadcaster), so this deployment gets no deliveries for
	// them. enabled < wanted for longer than a reconcile pass or two, with
	// nothing elsewhere, means Twitch cannot reach the callback.
	LiveDetectEventSubSubs = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "lt_livedetect_eventsub_subscriptions",
		Help: "Twitch EventSub subscriptions by state: wanted, enabled (delivering), pending (awaiting the callback verification handshake), elsewhere (held by another callback under the same Twitch app).",
	},
		[]string{"state"},
	)
	// LiveDetectQueued counts detections that were handed to the worker
	// queue. Compared against LiveDetectDetections it shows whether
	// liveDetect.queueIncoming is doing its job.
	LiveDetectQueued = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_livedetect_queued_total",
		Help: "Detected live broadcasts queued for the worker, by channel and platform.",
	},
		[]string{"key", "platform"},
	)
	// LiveDetectVideoEvents counts the non-live observations (scheduled,
	// upload, short) that won their ledger claim.
	LiveDetectVideoEvents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_livedetect_video_events_total",
		Help: "Non-live video observations first detected, by channel and kind (scheduled/upload/short).",
	},
		[]string{"key", "kind"},
	)

	// Announcements. A rising "failed" or "partial" count is a dead or
	// rate-limited audience webhook; "suppressed" is the cooldown doing its
	// job on a stream restart.
	Announcements = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "lt_announcements_total",
		Help: "Notification-event dispatches by channel, trigger and outcome (sent/partial/failed/suppressed).",
	},
		[]string{"key", "trigger", "status"},
	)
)

// InitKey creates a channel's per-key counters and histograms at zero. A
// labeled series otherwise first appears with its first event already in it,
// and increase() and rate() take a series' first sample as their baseline, so
// that event is never counted. The server is redeployed often and these
// events are rare (a few past-stream fetches a day), so without this most of
// them were lost: the first fetch after every restart created the series and
// vanished into it. Call it once per configured channel at startup.
func InitKey(key string) {
	for _, c := range []*prometheus.CounterVec{
		TotalAudioPlayed, TotalVideoPlayed, TotalFramesDownloads,
		TotalTranscriptFetches,
		TotalAudioClipped, TotalVideoClipped,
		TotalAudioTrimmed, TotalVideoTrimmed,
		WorkerStartsFailed,
	} {
		c.WithLabelValues(key)
	}
	TranscriptFetchLines.WithLabelValues(key)
	PastStreamFetchAge.WithLabelValues(key)
	// A channel nobody is watching reads 0, not "no data".
	ClientsPerKey.WithLabelValues(key)
	WSSyncFor(key)
}

// SetChannelWorker records the worker key is on, in place of any other, and
// whether it is standing in for the preferred one. The server serializes calls
// per key.
func SetChannelWorker(key, worker string, standIn bool) {
	ChannelWorker.DeletePartialMatch(prometheus.Labels{"key": key})
	if worker == "" {
		return // no worker could start its live stream
	}
	value := 1.0
	if standIn {
		value = 2
	}
	ChannelWorker.WithLabelValues(key, worker).Set(value)
}

// InitChannelWorker creates the per-key, per-worker counters at zero, for the
// reason InitKey does. Call it when a worker lists a channel.
func InitChannelWorker(key, worker string) {
	for _, reason := range []string{"offline", "no_lines", "gave_up", "problem", "paused"} {
		WorkerFailovers.WithLabelValues(key, worker, reason)
	}
	for _, request := range []string{"activate", "line", "sync", "media", "incoming", "restart"} {
		WorkerRejected.WithLabelValues(key, worker, request)
	}
}

// SetWorkerState records whether a worker is up and whether it is paused.
func SetWorkerState(worker string, online, paused bool) {
	set := func(g *prometheus.GaugeVec, on bool) {
		v := 0.0
		if on {
			v = 1
		}
		g.WithLabelValues(worker).Set(v)
	}
	set(WorkerOnline, online)
	set(WorkerPaused, paused)
	WorkerStartSeconds.WithLabelValues(worker)
}

// ClearWorker removes a forgotten worker's gauges.
func ClearWorker(worker string) {
	WorkerOnline.DeleteLabelValues(worker)
	WorkerPaused.DeleteLabelValues(worker)
}

// WSSync is one channel's lt_ws_sync_* series, resolved once so that a
// viewer joining does not look its labels up.
type WSSync struct {
	Cached, Built, Failed prometheus.Counter
	BuildDuration         prometheus.Observer
}

// WSSyncFor resolves key's lt_ws_sync_* series, creating them at zero if
// they do not exist yet.
func WSSyncFor(key string) WSSync {
	return WSSync{
		Cached:        WSSyncs.WithLabelValues(key, "cached"),
		Built:         WSSyncs.WithLabelValues(key, "built"),
		Failed:        WSSyncs.WithLabelValues(key, "failed"),
		BuildDuration: WSSyncBuildDuration.WithLabelValues(key),
	}
}

// SetBuildInfo records version as the running build's, replacing any
// version recorded before, so lt_build_info always has exactly one series.
// main calls it once, after the version is final.
func SetBuildInfo(version string) {
	BuildInfo.Reset()
	// From the environment, so possibly anything: WithLabelValues panics on
	// invalid UTF-8.
	BuildInfo.WithLabelValues(strings.ToValidUTF8(version, "\uFFFD")).Set(1)
}

// ResetStreamPeriod zeroes key's deprecated lt_stream_*_per_key gauges. The
// server calls it when the channel's new stream starts.
func ResetStreamPeriod(key string) {
	for _, g := range []*prometheus.GaugeVec{
		StreamAudioPlayed, StreamVideoPlayed, StreamFramesDownloads,
		StreamAudioClipped, StreamVideoClipped,
		StreamAudioTrimmed, StreamVideoTrimmed,
		StreamTranscriptFetches,
	} {
		g.WithLabelValues(key).Set(0)
	}
}

// maxTitleLabelBytes bounds the stream_title label. Titles come from the
// worker's activate request and from /sync, neither of which caps them, and a
// label value is stored with every sample.
const maxTitleLabelBytes = 300

// SetActiveStream records streamID as key's live stream, started at
// startTime (unix seconds). It first removes every series the key had, so a
// retitle, or a delete that missed because the title it was given was stale,
// can never leave a second series behind. The delete and the set are two
// steps: callers serialize them per key (the server holds the channel's feed
// lock).
func SetActiveStream(key, streamID, title string, startTime float64) {
	ActivatedStreams.DeletePartialMatch(prometheus.Labels{"key": key})
	ActivatedStreams.WithLabelValues(key, streamID, titleLabel(title)).Set(startTime)
}

// ClearActiveStream removes streamID's series for key, whatever title it was
// recorded with. Another stream's series is left alone.
func ClearActiveStream(key, streamID string) {
	ActivatedStreams.DeletePartialMatch(prometheus.Labels{"key": key, "stream_id": streamID})
}

// titleLabel makes a stream title safe to use as a label value: valid UTF-8
// (WithLabelValues panics on anything else, and a percent-encoded activate
// query can decode to invalid bytes) and at most maxTitleLabelBytes, cut on a
// rune boundary.
func titleLabel(title string) string {
	title = strings.ToValidUTF8(title, "\uFFFD")
	if len(title) <= maxTitleLabelBytes {
		return title
	}
	cut := maxTitleLabelBytes
	for cut > 0 && !utf8.RuneStart(title[cut]) {
		cut--
	}
	return title[:cut]
}
