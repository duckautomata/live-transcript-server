package server

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"regexp"

	"live-transcript-server/internal/livedetect"
)

// validIDPattern matches the identifier format used for channel keys, stream
// IDs, clip IDs, and file IDs (YouTube and Twitch IDs and shortuuid values all
// fit). It excludes '/', '.', and every other character that could enable path
// traversal when the value is interpolated into a storage key or filesystem
// path.
var validIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// isValidID reports whether s is safe to interpolate into storage keys and file
// paths. Empty and over-long values are rejected.
func isValidID(s string) bool {
	return len(s) > 0 && len(s) <= 128 && validIDPattern.MatchString(s)
}

// RegisterRoutes registers every endpoint on mux. Routes are grouped by
// audience - worker (X-API-Key), admin (X-Admin-Key), public - and each
// audience maps to one handlers_*.go file. A new endpoint is one handler in
// the matching file plus one line here. A route whose requests stay open
// (a WebSocket, a long poll) is wrapped in longLived, outermost, so the
// request metrics leave it out of the in-flight gauge and the latency
// histogram (see MetricsMiddleware).
func (app *App) RegisterRoutes(mux *http.ServeMux) {
	slog.Info("registering endpoints", "func", "RegisterRoutes")

	// Worker routes (X-API-Key, and X-Worker-ID for the worker's name). What
	// a worker may do depends on which channels are its own: see
	// worker_access.go, and assignment.go for how that is decided.
	mux.HandleFunc("POST /{channel}/activate", app.apiKeyMiddleware(app.withChannel(app.activateHandler)))
	mux.HandleFunc("POST /{channel}/deactivate", app.apiKeyMiddleware(app.withChannel(app.deactivateHandler)))
	mux.HandleFunc("POST /{channel}/sync", app.apiKeyMiddleware(app.withChannel(app.syncHandler)))
	mux.HandleFunc("POST /{channel}/line/{streamID}", app.apiKeyMiddleware(app.withChannel(app.lineHandler)))
	mux.HandleFunc("POST /{channel}/media/{streamID}/{id}", app.apiKeyMiddleware(app.withChannel(app.mediaHandler)))
	mux.HandleFunc("GET /{channel}/statuscheck", app.apiKeyMiddleware(app.withChannel(app.statuscheckHandler)))
	mux.HandleFunc("POST /status", app.apiKeyMiddleware(app.workerStatusHandler))
	mux.HandleFunc("GET /events", longLived(app.apiKeyMiddleware(app.getEventsHandler)))
	mux.HandleFunc("POST /{channel}/start_failed", app.apiKeyMiddleware(app.withChannel(app.startFailedHandler)))
	mux.HandleFunc("GET /{channel}/incoming", app.apiKeyMiddleware(app.withChannel(app.getIncomingHandler)))
	mux.HandleFunc("DELETE /{channel}/incoming", app.apiKeyMiddleware(app.withChannel(app.deleteIncomingHandler)))
	mux.HandleFunc("POST /{channel}/restart", app.apiKeyMiddleware(app.withChannel(app.postRestartHandler)))
	mux.HandleFunc("GET /{channel}/restart", app.apiKeyMiddleware(app.withChannel(app.getRestartHandler)))
	mux.HandleFunc("DELETE /{channel}/restart", app.apiKeyMiddleware(app.withChannel(app.deleteRestartHandler)))

	// Admin UI + admin-key protected routes (X-Admin-Key, per channel)
	mux.HandleFunc("GET /{channel}/ui", app.withChannel(app.adminUIHandler))
	mux.HandleFunc("GET /{channel}/admin/info", app.withAdminChannel(app.getAdminInfoHandler))
	mux.HandleFunc("GET /{channel}/admin/poll", longLived(app.withAdminChannel(app.adminPollHandler)))
	mux.HandleFunc("POST /{channel}/admin/incoming", app.withAdminChannel(app.postAdminIncomingHandler))
	mux.HandleFunc("DELETE /{channel}/admin/incoming", app.withAdminChannel(app.deleteAdminIncomingHandler))
	mux.HandleFunc("POST /{channel}/admin/restart", app.withAdminChannel(app.postAdminRestartHandler))
	mux.HandleFunc("DELETE /{channel}/admin/restart", app.withAdminChannel(app.deleteAdminRestartHandler))
	mux.HandleFunc("DELETE /{channel}/admin/stream/{streamID}", app.withAdminChannel(app.deleteAdminStreamHandler))
	mux.HandleFunc("POST /{channel}/admin/stream/{streamID}", app.withAdminChannel(app.postAdminStreamHandler))
	mux.HandleFunc("POST /{channel}/admin/stop", app.withAdminChannel(app.postAdminStopHandler))
	mux.HandleFunc("PUT /{channel}/admin/worker", app.withAdminChannel(app.putAdminWorkerHandler))
	mux.HandleFunc("GET /{channel}/admin/membership", app.withAdminChannel(app.getAdminMembershipHandler))
	mux.HandleFunc("POST /{channel}/admin/membership", app.withAdminChannel(app.postAdminMembershipHandler))
	mux.HandleFunc("DELETE /{channel}/admin/membership", app.withAdminChannel(app.deleteAdminMembershipHandler))
	// The operator's read-only view of notification events (every account's,
	// webhooks masked), the delivery log and detection history, plus the
	// moderation delete. Editing happens on the live-transcript site, under
	// each account's own login - see the account routes below.
	mux.HandleFunc("GET /{channel}/admin/notifications", app.withAdminChannel(app.getAdminNotificationsHandler))
	mux.HandleFunc("DELETE /{channel}/admin/notifications/log", app.withAdminChannel(app.deleteAdminNotificationLogHandler))
	mux.HandleFunc("DELETE /{channel}/admin/notifications/detections", app.withAdminChannel(app.deleteAdminDetectionsHandler))
	mux.HandleFunc("DELETE /{channel}/admin/notifications/{id}", app.withAdminChannel(app.deleteAdminNotificationHandler))
	// Recovering a missed YouTube go-live without a restart: check one video
	// (and seed it for detection), or run a discovery pass now. Both run on
	// the detector's discovery goroutine; see handlers_livedetect.go.
	mux.HandleFunc("POST /{channel}/admin/livedetect/check", app.withAdminChannel(app.postAdminLiveDetectCheckHandler))
	mux.HandleFunc("POST /{channel}/admin/livedetect/discover", app.withAdminChannel(app.postAdminLiveDetectDiscoverHandler))

	// Site admin (credentials.adminKey; see handlers_site_admin.go): the
	// operator's view of every account and rule, and the levers to stop
	// abuse. Channel names cannot be "admin" (config.Validate), so these
	// never collide with the per-channel routes.
	mux.HandleFunc("GET /admin/ui", app.siteAdminUIHandler)
	mux.HandleFunc("GET /admin/overview", app.withSiteAdmin(app.getSiteOverviewHandler))
	mux.HandleFunc("GET /admin/accounts", app.withSiteAdmin(app.getSiteAccountsHandler))
	mux.HandleFunc("GET /admin/accounts/{id}/events", app.withSiteAdmin(app.getSiteAccountEventsHandler))
	mux.HandleFunc("POST /admin/accounts/{id}/disable", app.withSiteAdmin(app.postSiteAccountDisableHandler))
	mux.HandleFunc("POST /admin/accounts/{id}/enable", app.withSiteAdmin(app.postSiteAccountEnableHandler))
	mux.HandleFunc("DELETE /admin/accounts/{id}/sessions", app.withSiteAdmin(app.deleteSiteAccountSessionsHandler))
	mux.HandleFunc("DELETE /admin/accounts/{id}/events", app.withSiteAdmin(app.deleteSiteAccountEventsHandler))
	mux.HandleFunc("DELETE /admin/accounts/{id}/lockouts", app.withSiteAdmin(app.deleteSiteAccountLockoutsHandler))
	mux.HandleFunc("DELETE /admin/accounts/{id}", app.withSiteAdmin(app.deleteSiteAccountHandler))
	mux.HandleFunc("DELETE /admin/events/{id}", app.withSiteAdmin(app.deleteSiteEventHandler))
	mux.HandleFunc("GET /admin/workers", app.withSiteAdmin(app.getSiteWorkersHandler))
	mux.HandleFunc("POST /admin/workers/{id}/pause", app.withSiteAdmin(app.postSiteWorkerPauseHandler))
	mux.HandleFunc("POST /admin/workers/{id}/resume", app.withSiteAdmin(app.postSiteWorkerResumeHandler))
	mux.HandleFunc("DELETE /admin/workers/{id}", app.withSiteAdmin(app.deleteSiteWorkerHandler))
	mux.HandleFunc("PUT /admin/channels/{channel}/worker", app.withSiteAdmin(app.putSiteChannelWorkerHandler))
	mux.HandleFunc("POST /admin/registration", app.withSiteAdmin(app.postSiteRegistrationHandler))

	// Accounts (bearer token; see handlers_auth.go). Registration and sign-in
	// are the only unauthenticated ones and are rate limited per address.
	mux.HandleFunc("GET /auth/info", app.getAuthInfoHandler)
	mux.HandleFunc("POST /auth/register", app.postRegisterHandler)
	mux.HandleFunc("POST /auth/login", app.postLoginHandler)
	mux.HandleFunc("GET /auth/me", app.withUser(app.getMeHandler))
	mux.HandleFunc("POST /auth/logout", app.withUser(app.postLogoutHandler))
	mux.HandleFunc("POST /auth/logout-all", app.withUser(app.postLogoutAllHandler))
	mux.HandleFunc("GET /auth/sessions", app.withUser(app.getSessionsHandler))
	mux.HandleFunc("DELETE /auth/sessions/{id}", app.withUser(app.deleteSessionHandler))
	mux.HandleFunc("POST /auth/password", app.withUser(app.postPasswordHandler))
	mux.HandleFunc("DELETE /auth/account", app.withUser(app.deleteAccountHandler))

	// Notification events, per account and per channel: the "Pingcord-like"
	// public Discord announcements driven by live detection. Every read and
	// write is scoped to the signed-in account, so one account can never see
	// another's webhooks. preview and test render a draft from the editor
	// without saving it; test posts with every mention suppressed.
	mux.HandleFunc("GET /{channel}/notifications", app.withUserChannel(app.getNotificationsHandler))
	mux.HandleFunc("POST /{channel}/notifications", app.withUserChannel(app.postNotificationHandler))
	mux.HandleFunc("POST /{channel}/notifications/preview", app.withUserChannel(app.postNotificationPreviewHandler))
	mux.HandleFunc("POST /{channel}/notifications/test", app.withUserChannel(app.postNotificationTestHandler))
	mux.HandleFunc("PUT /{channel}/notifications/{id}", app.withUserChannel(app.putNotificationHandler))
	mux.HandleFunc("DELETE /{channel}/notifications/{id}", app.withUserChannel(app.deleteNotificationHandler))

	// Live-detection push callbacks. Public and unauthenticated by necessity:
	// the callers are Twitch and Google's WebSub hub, neither of which can send
	// an API key. Both handlers authenticate every request by HMAC over the raw
	// body instead, and both 404 when their leg is disabled.
	mux.HandleFunc("POST "+livedetect.TwitchEventSubPath, app.twitchEventSubHandler)
	mux.HandleFunc("GET "+livedetect.YouTubeWebSubPath, app.youtubeWebSubHandler)
	mux.HandleFunc("POST "+livedetect.YouTubeWebSubPath, app.youtubeWebSubHandler)

	// Public routes
	mux.HandleFunc("GET /status", app.getStatusHandler)
	// Live detection as the site shows it: whether the channel is watched
	// and healthy, and what was recently detected. Stream titles and links
	// are public already; leg error text is not included.
	mux.HandleFunc("GET /{channel}/livedetect", app.withChannel(app.getLiveDetectHandler))
	mux.HandleFunc("GET /{channel}/websocket", longLived(app.withChannel(app.wsHandler)))
	mux.HandleFunc("GET /{channel}/stream/{streamID}/{type}/{filename}", app.withChannel(app.streamHandler))
	mux.HandleFunc("GET /{channel}/download/{streamID}/{type}/{filename}", app.withChannel(app.downloadHandler))
	mux.HandleFunc("GET /{channel}/frame/{streamID}/{filename}", app.withChannel(app.getFrameHandler))
	mux.HandleFunc("GET /{channel}/transcript/{streamID}", app.withChannel(app.getTranscriptHandler))
	mux.HandleFunc("POST /{channel}/clip", app.withChannel(app.postClipHandler))
	mux.HandleFunc("POST /{channel}/trim", app.withChannel(app.postTrimHandler))
}

// channelHandler is an http.HandlerFunc that additionally receives the
// resolved channel.
type channelHandler func(w http.ResponseWriter, r *http.Request, cs *ChannelState)

// withChannel resolves the {channel} path value once - 404 and log
// on failure - and passes the channel state to the handler. Every handler on
// a /{channel}/... route uses this instead of repeating the lookup.
func (app *App) withChannel(h channelHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("channel")
		cs, ok := app.Channels[key]
		if !ok {
			http.Error(w, "Channel not found", http.StatusNotFound)
			slog.Warn("invalid channel name", "key", key, "path", r.URL.Path)
			return
		}
		h(w, r, cs)
	}
}

// apiKeyMiddleware enforces the shared worker API key from the X-API-Key
// header.
func (app *App) apiKeyMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if app.ApiKey == "" {
			// Fail closed: never serve a protected route when no key is set.
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			slog.Error("rejecting protected request: no API key configured", "func", "apiKeyMiddleware", "path", r.URL.Path)
			return
		}
		key := r.Header.Get("X-API-Key")
		if subtle.ConstantTimeCompare([]byte(key), []byte(app.ApiKey)) != 1 {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if !validWorkerHeader(w, r) {
			return
		}
		next(w, r)
	}
}

// withAdminChannel resolves the channel, then enforces its per-channel admin
// key (configured in channels[].adminKey) from the X-Admin-Key header. A
// channel without an admin key configured rejects all admin operations.
func (app *App) withAdminChannel(h channelHandler) http.HandlerFunc {
	return app.withChannel(func(w http.ResponseWriter, r *http.Request, cs *ChannelState) {
		if cs.AdminKey == "" {
			http.Error(w, "Admin operations are disabled for this channel", http.StatusForbidden)
			return
		}
		provided := r.Header.Get("X-Admin-Key")
		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(cs.AdminKey)) != 1 {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		h(w, r, cs)
	})
}

// CorsMiddleware adds permissive CORS headers to all responses and answers
// preflight OPTIONS requests.
func CorsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, PUT, DELETE")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, X-Admin-Key, Authorization")
		// Expose headers so clients can read them: the filename from
		// Content-Disposition, the wait on a 429 or 503 from Retry-After,
		// and from X-Clip-Error (clipErrorHeader) that a clip or trim 500
		// was the job running out of time.
		w.Header().Set("Access-Control-Expose-Headers", "Content-Disposition, Retry-After, X-Clip-Error")
		// Cache the preflight response for 24 hours to reduce OPTIONS requests
		w.Header().Set("Access-Control-Max-Age", "86400")

		// Preflight OPTIONS requests are answered here so the browser can
		// check permissions before sending the actual request.
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}
