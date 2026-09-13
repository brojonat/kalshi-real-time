package main

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// The watchlist is chosen from Kalshi, repeatedly.
//
// It used to be chosen once at boot, which is fine until the contracts expire.
// A pod left running for 27 days was still serving the markets it picked on
// day one: every price frozen at the moment those contracts settled, the stream
// pushing nothing, and the page reporting "479 markets, 479 live" the whole
// time. Daily and hourly series turn over completely within a day.
//
// Refreshing means three things have to change together: which pages exist,
// which markets the renderer knows about, and which tickers the WebSocket is
// subscribed to. Getting them out of step shows up as pages that 404 or
// markets that never update, so they are updated from one place.

// Watchlist holds the current set of markets to follow.
type Watchlist struct {
	mu      sync.RWMutex
	tickers []string
}

func NewWatchlist() *Watchlist { return &Watchlist{} }

// Tickers returns the current set. The Kalshi client calls this on every
// reconnect, which is how a refreshed watchlist reaches the socket.
func (w *Watchlist) Tickers() []string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return append([]string(nil), w.tickers...)
}

func (w *Watchlist) set(tickers []string) {
	sort.Strings(tickers)
	w.mu.Lock()
	w.tickers = tickers
	w.mu.Unlock()
}

// Refresher re-picks the watchlist on a cadence.
type Refresher struct {
	client     *Client
	renderer   *Renderer
	watchlist  *Watchlist
	harvester  *Harvester
	logger     *slog.Logger
	series     []string
	maxMarkets int

	// reconnect asks the ingest to cycle its socket so the new subscription
	// takes effect. Buffered and non-blocking: a refresh must never wait on the
	// network loop.
	reconnect chan struct{}
}

func NewRefresher(client *Client, renderer *Renderer, wl *Watchlist, h *Harvester,
	logger *slog.Logger, series []string, maxMarkets int) *Refresher {
	return &Refresher{
		client: client, renderer: renderer, watchlist: wl, harvester: h,
		logger: logger, series: series, maxMarkets: maxMarkets,
		reconnect: make(chan struct{}, 1),
	}
}

// Reconnect is the signal the ingest waits on to pick up a changed watchlist.
func (r *Refresher) Reconnect() <-chan struct{} { return r.reconnect }

// Refresh re-queries every series and reconciles state. Returns how many
// markets are now being followed.
func (r *Refresher) Refresh(ctx context.Context) (int, error) {
	keep := make(map[string]bool)
	var tickers []string
	var added, failed int

	for _, series := range r.series {
		markets, err := r.client.Markets(ctx, series, r.maxMarkets)
		if err != nil {
			// Keep whatever this series already had rather than retiring it on
			// a transient API error: dropping live markets because one request
			// failed is worse than a slightly stale set.
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			r.logger.Warn("refresh failed for series, keeping current markets",
				"series", series, "error", err)
			failed++
			for _, st := range r.renderer.inSeries(series) {
				keep[st.Market.Ticker] = true
				tickers = append(tickers, st.Market.Ticker)
			}
			continue
		}

		info, err := r.client.Series(ctx, series)
		if err != nil {
			info = SeriesInfo{Ticker: series, Title: series}
		}

		added += r.renderer.Seed(info, markets)
		if r.harvester != nil {
			r.harvester.RecordWatchlist(series, markets)
		}
		for _, m := range markets {
			keep[m.Ticker] = true
			tickers = append(tickers, m.Ticker)
		}
	}

	if len(tickers) == 0 {
		return 0, nil // never blank the watchlist on a bad cycle
	}

	retired := r.renderer.Retire(keep)
	r.watchlist.set(tickers)

	if added > 0 || retired > 0 {
		r.logger.Info("watchlist refreshed",
			"markets", len(tickers), "added", added, "retired", retired,
			"series_failed", failed)

		// Only cycle the socket when the subscription actually changed.
		select {
		case r.reconnect <- struct{}{}:
		default:
		}
	}
	return len(tickers), nil
}

// Run refreshes on a cadence until ctx is done.
func (r *Refresher) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := r.Refresh(ctx); err != nil && ctx.Err() == nil {
				r.logger.Warn("watchlist refresh failed", "error", err)
			}
		}
	}
}
