// kalshi-real-time is a live market dashboard for Kalshi.
//
// The shape follows the Tao of Datastar: each page is a resource, the browser
// holds one long-lived SSE connection subscribing to that resource, and the
// server pushes rendered HTML down it. Nothing renders in response to a
// request except the first paint.
//
// Data flows one way, through three stages that never reach backwards:
//
//	Kalshi WS  ->  Bus  ->  Renderer  ->  Pages  ->  HTTP clients
//
// One goroutine holds the Kalshi WebSocket and publishes quotes to the bus. A
// background renderer is the bus's only consumer: it keeps market state and
// turns it into rendered HTML pages on a fixed cadence. Clients subscribe to
// *pages* -- never to quotes, never to the bus, never to market state. A
// connection's whole job is to write the current version of one page and wait
// for the next.
//
// That is what makes fan-out free. Rendering happens once per page per tick no
// matter how many browsers are attached, and a browser reconnecting mid-session
// gets the current page immediately because it is already sitting in the cache.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type App struct {
	logger      *slog.Logger
	pages       *Pages
	renderer    *Renderer
	workerToken string

	// lake is the sink's report; spool is this side's half of the picture.
	lake  *LakeState
	spool *Spool
}

// defaultSeries is a spread of the exchange's busiest markets, picked by
// ranking dollar volume off the ticker firehose. The mix is deliberate: some
// are numeric ladders (crypto) and some are named outcomes (elections,
// sports), which exercise the two chart shapes.
const defaultSeries = "KXBTCD,KXETHD,KXPRESNOMD,KXATPMATCH,KXMLBGAME,KXSB,KXMAYORLA"

type config struct {
	addr          string
	keyID         string
	keyPath       string
	series        []string
	maxMarkets    int
	logLevel      string
	frameInterval time.Duration

	// The Bayesian sidecar. workdir is shared with it; the token authenticates
	// results coming back. Empty token disables the intake endpoint entirely.
	workdir        string
	workerToken    string
	posteriorEvery time.Duration

	// The analytics spool. Empty workdir disables recording entirely.
	analyticsDir      string
	analyticsMaxBytes int64
	analyticsFlush    time.Duration

	// How often to poll REST for settled markets. The listing holds roughly two
	// days, so this only has to be frequent enough not to miss that window.
	harvestEvery time.Duration

	// How often to re-pick the watchlist. Daily and hourly contracts turn over
	// completely within a day, so this is what keeps the dashboard and the
	// archive pointed at markets that still exist.
	refreshEvery time.Duration
}

func loadConfig() config {
	return config{
		addr:       env("SERVER_ADDR", ":8080"),
		keyID:      env("KALSHI_KEY_ID", ""),
		keyPath:    env("KALSHI_PRIVATE_KEY_PATH", "./kalshi.pem"),
		series:     splitList(env("KALSHI_SERIES", defaultSeries)),
		maxMarkets: envInt("KALSHI_MAX_MARKETS", 150),
		logLevel:   env("LOG_LEVEL", "info"),
		// How often the shared renderer publishes a frame. Ticks where
		// nothing changed cost nothing, so this is a ceiling, not a rate.
		frameInterval: time.Duration(envInt("FRAME_INTERVAL_MS", 100)) * time.Millisecond,

		workdir:     env("WORKDIR", "./workdir"),
		workerToken: env("WORKER_TOKEN", ""),
		// Deliberately slow. A fit costs ~3.4s of sampling and describes a
		// distribution that moves on the scale of minutes, not quotes.
		posteriorEvery: time.Duration(envInt("POSTERIOR_INTERVAL_S", 120)) * time.Second,

		analyticsDir: env("ANALYTICS_WORKDIR", ""),
		// Well under whatever the shared volume allows. At ~500MB of NDJSON a
		// day this buffers roughly twelve hours of outage; past that we drop
		// observations rather than risk filling the volume and getting the pod
		// evicted, which would take the dashboard down too.
		analyticsMaxBytes: int64(envInt("ANALYTICS_SPOOL_MAX_MB", 256)) << 20,
		// Each flush becomes one Parquet file per partition downstream, so the
		// flush interval sets the archive's file count: at 30s and seven
		// series that was ~840 files an hour for quotes alone, and compaction
		// then needed 15 minutes to clean up after an hour of it. The spool is
		// flushed on SIGTERM, so a deploy loses nothing; only an ungraceful
		// kill can lose the buffer, which bounds the risk at one interval.
		analyticsFlush:    time.Duration(envInt("ANALYTICS_FLUSH_S", 120)) * time.Second,
		harvestEvery:      time.Duration(envInt("HARVEST_INTERVAL_S", 3600)) * time.Second,
		refreshEvery:      time.Duration(envInt("WATCHLIST_REFRESH_S", 900)) * time.Second,
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := loadConfig()
	logger := newLogger(cfg.logLevel)

	if cfg.keyID == "" {
		return errors.New("KALSHI_KEY_ID is not set")
	}

	// Cancelling this context tears down request contexts too (see BaseContext
	// below), which is what lets the long-lived stream handlers return on
	// shutdown instead of hanging until their clients give up.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pemBytes, err := loadPrivateKey(cfg)
	if err != nil {
		return err
	}

	client, err := NewClient(cfg.keyID, pemBytes, logger)
	if err != nil {
		return err
	}

	bus := NewBus()
	pages := NewPages()
	renderer := NewRenderer(logger, bus, pages, cfg.series)
	app := &App{logger: logger, pages: pages, renderer: renderer,
		workerToken: cfg.workerToken, lake: renderer.lake}

	watchlist := NewWatchlist()

	// Load each series independently. One bad or retired series ticker should
	// cost its own section, not the whole dashboard.
	var tickers []string
	watchlists := map[string][]Market{}
	for _, series := range cfg.series {
		markets, err := client.Markets(ctx, series, cfg.maxMarkets)
		if err != nil {
			logger.Warn("skipping series", "series", series, "error", err)
			continue
		}
		if len(markets) == 0 {
			logger.Warn("skipping series with no open markets", "series", series)
			continue
		}
		// The series name comes from its own object, not from a market's
		// question; failing that, the ticker is at least not misleading.
		info, err := client.Series(ctx, series)
		if err != nil {
			logger.Warn("no series metadata, using ticker", "series", series, "error", err)
			info = SeriesInfo{Ticker: series, Title: series}
		}
		renderer.Seed(info, markets)
		watchlists[series] = markets
		for _, m := range markets {
			tickers = append(tickers, m.Ticker)
		}
		logger.Info("series loaded", "series", series, "markets", len(markets))
	}
	if len(tickers) == 0 {
		return errors.New("no series produced any open markets")
	}
	watchlist.set(tickers)
	renderer.tick() // draw every page once so the first request is complete

	go renderer.Run(ctx, cfg.frameInterval)

	// Job production for the Bayesian sidecar. Without a token there is no way
	// for results to come back, so there is no point producing work.
	if cfg.workerToken == "" {
		logger.Info("bayesian sidecar disabled (WORKER_TOKEN unset)")
	} else {
		jobs := NewJobWriter(renderer, cfg.workdir, cfg.posteriorEvery)
		go jobs.Run(ctx)
		logger.Info("bayesian sidecar enabled", "workdir", cfg.workdir, "every", cfg.posteriorEvery)
	}

	// The watchlist is re-picked on a cadence. Without this the process serves
	// whatever it chose at boot until someone restarts it, which for daily
	// contracts means stale within a day and frozen within two.
	var harvesterForRefresh *Harvester

	// Analytics recording. A second bus consumer, off the render path.
	if cfg.analyticsDir == "" {
		logger.Info("analytics recording disabled (ANALYTICS_WORKDIR unset)")
	} else {
		spool := NewSpool(cfg.analyticsDir, cfg.analyticsMaxBytes, logger)
		app.spool, renderer.spool = spool, spool
		recorder := NewRecorder(spool, logger, func(ticker string) (string, bool) {
			st, ok := renderer.state(ticker)
			return st.Series, ok
		})
		harvester := NewHarvester(client, spool, logger, cfg.series)
		harvesterForRefresh = harvester
		for series, markets := range watchlists {
			harvester.RecordWatchlist(series, markets)
		}

		// The sink leaves its report in the shared workdir; pick it up when it
		// changes. No endpoint, no token, no network between the containers.
		go renderer.lake.WatchFile(ctx,
			filepath.Join(cfg.analyticsDir, "lake-stats.json"), 5*time.Second,
			func() { renderer.MarkDirty(lakeKey) })

		go spool.Run(ctx, cfg.analyticsFlush)
		go recorder.Run(ctx, bus)
		go recorder.RunCoverage(ctx, time.Minute, client.State)
		go harvester.Run(ctx, cfg.harvestEvery)
		go reportSpool(ctx, spool, logger)

		logger.Info("analytics recording enabled",
			"workdir", cfg.analyticsDir,
			"spool_max_mb", cfg.analyticsMaxBytes>>20,
			"flush", cfg.analyticsFlush)
	}

	refresher := NewRefresher(client, renderer, watchlist, harvesterForRefresh,
		logger, cfg.series, cfg.maxMarkets)
	go refresher.Run(ctx, cfg.refreshEvery)
	logger.Info("watchlist refresh enabled", "every", cfg.refreshEvery)

	// The ingest goroutine owns the Kalshi connection for the life of the
	// process and reconnects on its own; it only returns when ctx is done. Its
	// entire output is bus.Publish.
	ingestDone := make(chan struct{})
	go func() {
		defer close(ingestDone)
		if err := client.Stream(ctx, watchlist.Tickers, refresher.Reconnect(), bus.Publish); err != nil {
			logger.Error("kalshi ingest stopped", "error", err)
		}
	}()

	logger.Info("watchlist loaded", "series", len(cfg.series), "markets", len(tickers), "pages", pages.Len())

	server := &http.Server{
		Addr:        cfg.addr,
		Handler:     routes(app),
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    slog.NewLogLogger(logger.Handler(), slog.LevelError),
		// No WriteTimeout: it would sever SSE streams mid-flight.
		ReadHeaderTimeout: 10 * time.Second,
	}

	// pprof on its own port, off unless asked for. Guessing at where CPU goes
	// in this program has been wrong twice; this is how to stop guessing.
	if addr := env("PPROF_ADDR", ""); addr != "" {
		go func() {
			logger.Info("pprof listening", "addr", addr)
			if err := http.ListenAndServe(addr, nil); err != nil {
				logger.Warn("pprof server stopped", "error", err)
			}
		}()
	}
	// A nonzero drop count means order books may be corrupt, so it is worth
	// saying out loud rather than burying in a metrics endpoint.
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		var last int64
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if n := bus.Dropped(); n > last {
					logger.Warn("bus dropped events; order books may be stale",
						"dropped_total", n, "since_last", n-last)
					last = n
				}
			}
		}
	}()

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("server started", "addr", cfg.addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- fmt.Errorf("http server: %w", err)
			return
		}
		serverErr <- nil
	}()

	select {
	case err := <-serverErr:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutting down: %w", err)
	}
	<-ingestDone
	return nil
}

// loadPrivateKey prefers the key held directly in the environment, falling back
// to a file on disk.
//
// The environment form is what a Kubernetes secret supplies; the file form is
// what a laptop has. Neither ever belongs in the image.
func loadPrivateKey(cfg config) ([]byte, error) {
	if key := os.Getenv("KALSHI_PRIVATE_KEY"); key != "" {
		// A PEM is multi-line and env files are not, so accept base64 as well
		// and tell them apart by looking for the PEM header.
		if strings.Contains(key, "-----BEGIN") {
			return []byte(key), nil
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
		if err != nil {
			return nil, fmt.Errorf("KALSHI_PRIVATE_KEY is neither PEM nor base64: %w", err)
		}
		return decoded, nil
	}

	raw, err := os.ReadFile(cfg.keyPath)
	if err != nil {
		return nil, fmt.Errorf("no KALSHI_PRIVATE_KEY set and reading %s failed: %w", cfg.keyPath, err)
	}
	return raw, nil
}

// reportSpool says how full the staging area is, and shouts once it starts
// losing data. A silent spool that is quietly dropping rows is the failure this
// whole design is trying to make impossible.
func reportSpool(ctx context.Context, spool *Spool, logger *slog.Logger) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()

	var lastDropped int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			used, max := spool.Usage()
			flushed, rows, dropped := spool.Stats()

			level := slog.LevelDebug
			if pct := float64(used) / float64(max); pct > 0.5 {
				level = slog.LevelWarn
			}
			logger.Log(ctx, level, "analytics spool",
				"used_mb", used>>20, "max_mb", max>>20,
				"pct", int(100*float64(used)/float64(max)),
				"batches", flushed, "rows", rows, "dropped", dropped)

			if dropped > lastDropped {
				logger.Error("analytics dropped observations since last report",
					"dropped", dropped-lastDropped, "total", dropped)
				lastDropped = dropped
			}
		}
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToUpper(level) {
	case "DEBUG":
		lvl = slog.LevelDebug
	case "WARN":
		lvl = slog.LevelWarn
	case "ERROR":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

// splitList parses a comma-separated env var, tolerating spaces and blanks.
func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return fallback
}
