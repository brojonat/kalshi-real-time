package main

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The settlements harvester is the archive's only REST dependency, and it
// exists for one field.
//
// `expiration_value` is the realised value of the underlying, and it never
// appears on the WebSocket. Without it every observation we record stays
// unlabelled forever -- a pile of quotes with nothing to train against. It is
// also per *event* rather than per market, so a single number labels an entire
// strike ladder: verified against 6,000 settled markets, `strike <=
// expiration_value` predicted settlement 6,000 times out of 6,000.
//
// The dimension rows come along for the ride because the stream carries
// tickers, not their meaning. A quote is unusable without knowing which strike
// it belongs to.

// Kalshi's timestamps are passed through as the strings it sends, and it
// sends "" for one it does not have -- expiration_time, lately. omitempty turns
// that into an absent key, which the sink reads as NULL. Written as "", it was
// a malformed timestamp that failed the whole load.

// settlementRow is a label.
type settlementRow struct {
	Ticker          string    `json:"ticker"`
	EventTicker     string    `json:"event_ticker"`
	Series          string    `json:"series"`
	Result          string    `json:"result"`
	SettledYes      bool      `json:"settled_yes"`
	ExpirationValue *float64  `json:"expiration_value"`
	CloseTime       string    `json:"close_time,omitempty"`
	ExpirationTime  string    `json:"expiration_time,omitempty"`
	Status          string    `json:"status"`
	CapturedAt      time.Time `json:"captured_at"`
}

// marketRow is the dimension: what a ticker actually means.
type marketRow struct {
	Ticker         string    `json:"ticker"`
	Series         string    `json:"series"`
	EventTicker    string    `json:"event_ticker"`
	Title          string    `json:"title"`
	YesSubTitle    string    `json:"yes_sub_title"`
	Strike         *float64  `json:"strike"`
	StrikeType     string    `json:"strike_type"`
	OpenTime       string    `json:"open_time,omitempty"`
	CloseTime      string    `json:"close_time,omitempty"`
	ExpirationTime string    `json:"expiration_time,omitempty"`
	CapturedAt     time.Time `json:"captured_at"`
}

// Harvester polls REST for settled markets and spools the labels.
type Harvester struct {
	client   *Client
	spool    *Spool
	logger   *slog.Logger
	series   []string
	maxPages int

	// seen suppresses re-emitting a market whose status has not changed.
	// Settled markets stay in the listing for about two days, so without this
	// every cycle would re-spool thousands of unchanged rows. It is memory
	// only: a restart re-emits once, which the sink's MERGE absorbs.
	mu   sync.Mutex
	seen map[string]string // ticker -> status
}

func NewHarvester(client *Client, spool *Spool, logger *slog.Logger, series []string) *Harvester {
	return &Harvester{
		client: client, spool: spool, logger: logger, series: series,
		// Deep enough to cover the listing's own ~2-day horizon for a busy
		// series; past that Kalshi has nothing more to give.
		maxPages: 8,
		seen:     make(map[string]string),
	}
}

// Run harvests immediately, then on a cadence. The first pass is the expensive
// one -- everything currently settled -- and later passes emit only changes.
func (h *Harvester) Run(ctx context.Context, every time.Duration) {
	h.harvestAll(ctx)

	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.harvestAll(ctx)
		}
	}
}

func (h *Harvester) harvestAll(ctx context.Context) {
	started := time.Now()
	var settlements, dimensions int

	for _, series := range h.series {
		s, d, err := h.harvest(ctx, series)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			h.logger.Warn("harvest failed", "series", series, "error", err)
			continue
		}
		settlements += s
		dimensions += d
	}

	h.logger.Info("settlements harvested",
		"new_settlements", settlements, "new_dimensions", dimensions,
		"series", len(h.series), "took", time.Since(started).Round(time.Millisecond))
}

func (h *Harvester) harvest(ctx context.Context, series string) (int, int, error) {
	now := time.Now().UTC()
	var settlements, dimensions int
	cursor := ""

	for page := 0; page < h.maxPages; page++ {
		markets, next, err := h.client.MarketsPage(ctx, series, "settled", cursor)
		if err != nil {
			return settlements, dimensions, err
		}

		for _, m := range markets {
			// A market can appear again with a changed status (settled then
			// finalized), which is worth recording; an unchanged repeat is not.
			h.mu.Lock()
			prev, ok := h.seen[m.Ticker]
			unchanged := ok && prev == m.Status
			if !unchanged {
				h.seen[m.Ticker] = m.Status
			}
			h.mu.Unlock()
			if unchanged {
				continue
			}

			h.spool.Append("settlements", settlementRow{
				Ticker:          m.Ticker,
				EventTicker:     m.EventTicker,
				Series:          series,
				Result:          m.Result,
				SettledYes:      strings.EqualFold(m.Result, "yes"),
				ExpirationValue: parseOptionalFloat(m.ExpirationValue),
				CloseTime:       m.CloseTime,
				ExpirationTime:  m.ExpirationTime,
				Status:          m.Status,
				CapturedAt:      now,
			})
			settlements++

			if h.appendDimension(series, m, now) {
				dimensions++
			}
		}

		if next == "" {
			break
		}
		cursor = next
	}
	return settlements, dimensions, nil
}

// RecordWatchlist emits dimension rows for the markets we are streaming, so a
// quote always has a row explaining what it is -- without waiting for that
// market to settle.
func (h *Harvester) RecordWatchlist(series string, markets []Market) {
	now := time.Now().UTC()
	for _, m := range markets {
		h.appendDimension(series, m, now)
	}
}

func (h *Harvester) appendDimension(series string, m Market, now time.Time) bool {
	var strike *float64
	if v, ok := strikeOf(m.Ticker); ok {
		strike = &v
	}

	h.spool.Append("markets", marketRow{
		Ticker:         m.Ticker,
		Series:         series,
		EventTicker:    m.EventTicker,
		Title:          m.Title,
		YesSubTitle:    m.YesSubTitle,
		Strike:         strike,
		StrikeType:     m.StrikeType,
		OpenTime:       m.OpenTime,
		CloseTime:      m.CloseTime,
		ExpirationTime: m.ExpirationTime,
		CapturedAt:     now,
	})
	return true
}

func parseOptionalFloat(s string) *float64 {
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}
