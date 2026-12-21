package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"live-transcript-server/internal/config"
	"live-transcript-server/internal/logging"
	"live-transcript-server/internal/metrics"
	"live-transcript-server/internal/server"
	"live-transcript-server/internal/store"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Set via environment variables VERSION and BUILD_TIME. A binary run without
// them is a local build, which the server treats slightly differently (see
// server.LocalVersion).
var (
	Version   = server.LocalVersion
	BuildTime = "unknown"
)

func healthcheckHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"alive": true}`))
}

func versionHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"version":"` + Version + `","buildTime":"` + BuildTime + `"}`))
}

func main() {
	if v := os.Getenv("VERSION"); v != "" {
		Version = v
	}
	if bt := os.Getenv("BUILD_TIME"); bt != "" {
		BuildTime = bt
	}
	// Version is final from here on.
	metrics.SetBuildInfo(Version)

	// --- Logging Setup ---
	// lumberjack creates the log directory and file lazily, then rotates the
	// file once it reaches 1MB.
	logPath := filepath.Join("tmp", "_logs", "server.log")
	logCloser := logging.Setup(logPath)
	defer logCloser.Close()

	slog.Info("========== SERVER START ==========")
	slog.Info("server starting up", "version", Version, "build_time", BuildTime)

	// --- App Setup ---
	cfg, err := config.Load("config.yaml")
	if err != nil {
		slog.Error("unable to read in config", "func", "main", "err", err)
		os.Exit(1)
	}

	// Fail closed: an empty API key would disable authentication on every
	// worker endpoint (activate/sync/line/media/...). Refuse to start rather
	// than silently expose them.
	if cfg.Credentials.ApiKey == "" {
		slog.Error("refusing to start: credentials.apiKey is empty; worker endpoints would be unauthenticated", "func", "main")
		os.Exit(1)
	}

	// --- Database Setup ---
	dbPath := filepath.Join("tmp", "server.db")
	st, err := store.Open(dbPath, cfg.Database)
	if err != nil {
		slog.Error("unable to initialize database", "func", "main", "path", dbPath, "err", err)
		os.Exit(1)
	}

	app, err := server.NewApp(cfg, st, "tmp", Version, BuildTime)
	if err != nil {
		slog.Error("unable to construct app", "func", "main", "err", err)
		os.Exit(1)
	}
	if err := app.Init(context.Background()); err != nil {
		slog.Error("unable to initialize app environment", "func", "main", "err", err)
		os.Exit(1)
	}

	mux := http.NewServeMux()
	app.RegisterRoutes(mux)

	// --- Global Endpoints ---
	mux.HandleFunc("GET /healthcheck", healthcheckHandler)
	mux.HandleFunc("GET /version", versionHandler)

	// /metrics sits on an outer mux, outside the request metrics: counted, a
	// scrape would always find itself in flight, and on a quiet server it
	// would be most of the request rate. Everything else goes through the
	// metrics middleware first, so the mux's own 404s and 405s and the
	// preflights CORS answers are counted too.
	root := http.NewServeMux()
	root.Handle("GET /metrics", promhttp.Handler())
	root.Handle("/", server.MetricsMiddleware(server.CorsMiddleware(mux)))

	httpServer := &http.Server{
		Addr:              ":8080",
		Handler:           root,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// net/http logs "http: panic serving", "Accept error ...; retrying in"
		// and every other transport-level error to the stdlib default logger,
		// which writes to stderr -- where neither the log file nor promtail
		// sees it. Route it into slog so those are actually greppable.
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
	}

	// --- Signal Handling ---
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	// Bind the listener BEFORE the slow startup work below.
	//
	// Everything that follows -- the maintenance loop, a synchronous Discord
	// gateway handshake (DNS + TLS + WSS + IDENTIFY, then waiting for READY)
	// and the live-detect reseed -- costs anywhere from hundreds of
	// milliseconds to several seconds, and is network-bound on third parties.
	// Binding after it meant every restart of this process, for any reason,
	// handed clients a multi-second window of connection-refused: that window
	// is what a routine redeploy looked like from the worker's side. Listening
	// first shrinks it to the time it takes to open a socket.
	//
	// Serving during this window is safe: the mux is fully registered above
	// and the database is open. Discord and live detection are best-effort
	// observers that already tolerate not being connected yet.
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("unable to start WebSocket server", "func", "main", "err", err)
			os.Exit(1)
		}
	}()

	slog.Info("WebSocket server listening on port 8080", "func", "main")

	// Start background tasks
	app.StartMaintenanceLoop()

	// Start Discord bot (no-op if not configured)
	if app.DiscordBot != nil {
		if err := app.DiscordBot.Start(); err != nil {
			slog.Error("failed to start discord bot", "func", "main", "err", err)
		}
	}

	// Start live detection (no-op if not configured). It only observes and
	// reports; it never queues work for the worker.
	if err := app.LiveDetect.Start(); err != nil {
		slog.Error("failed to start live detection", "func", "main", "err", err)
	}

	// Wait for signal
	<-stop

	slog.Info("========== SERVER STOP ==========")
	slog.Info("shutting down server...", "func", "main")

	// --- Shutdown Sequence ---
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	// Release parked long-polls so Shutdown doesn't wait for them
	app.Notifier.Release()
	// Likewise admin requests waiting on live detection's discovery loop: the
	// detector is only closed after Shutdown returns, so nothing else would
	// release them in time.
	app.LiveDetect.StopManualRequests()

	// Shutdown HTTP Server first
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		slog.Error("failed to shutdown HTTP server", "func", "main", "err", err)
	}

	// Close Discord bot connection
	if app.DiscordBot != nil {
		if err := app.DiscordBot.Close(); err != nil {
			slog.Error("failed to close discord bot", "func", "main", "err", err)
		}
	}

	// Stop live detection before the app closes the database: a poll must not
	// be mid-write when the store goes away.
	if err := app.LiveDetect.Close(); err != nil {
		slog.Error("failed to close live detection", "func", "main", "err", err)
	}

	// Close App and DB
	if err := app.Close(); err != nil {
		slog.Error("failed to close app", "func", "main", "err", err)
	}

	slog.Info("server exited cleanly", "func", "main")
}
