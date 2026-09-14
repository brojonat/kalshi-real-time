package main

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// The analytics recorder is the bus's second consumer.
//
// It deliberately does not sit on the render path: the renderer turns events
// into HTML, this turns the same events into rows, and neither knows about the
// other. That is what the bus was for.
//
// What it records is what only a collector can have. Kalshi serves OHLC
// candlesticks to anyone, so storing those would be a slower copy of a public
// endpoint. Quote sizes, the timing between changes, and the gap between the
// exchange's clock and ours exist only because something was watching.

// quoteRow is one observed change to a market's quote.
type quoteRow struct {
	ExchangeTS   time.Time `json:"exchange_ts"`
	ObservedAt   time.Time `json:"observed_at"`
	Day          string    `json:"day"`
	Series       string    `json:"series"`
	Ticker       string    `json:"ticker"`
	YesBid       float64   `json:"yes_bid"`
	YesAsk       float64   `json:"yes_ask"`
	YesBidSize   float64   `json:"yes_bid_size"`
	YesAskSize   float64   `json:"yes_ask_size"`
	LastPrice    float64   `json:"last_price"`
	Volume       float64   `json:"volume"`
	OpenInterest float64   `json:"open_interest"`
	DollarVolume int64     `json:"dollar_volume"`
}

// tradeRow is one execution, as observed.
//
// Unlike quotes, trades are not deduplicated and not sampled: every message is
// a distinct event with its own id, and dropping one loses information that
// nothing else carries. A quote says what the book offered; only this says
// somebody crossed the spread, in which direction, and how much.
//
// ExchangeTS is Kalshi's millisecond stamp and ObservedAt is ours. Keeping both
// is the point -- the difference between them is a measurement of the feed
// itself, and it exists only because something was watching.
type tradeRow struct {
	ExchangeTS       time.Time `json:"exchange_ts"`
	ObservedAt       time.Time `json:"observed_at"`
	Day              string    `json:"day"`
	Series           string    `json:"series"`
	Ticker           string    `json:"ticker"`
	TradeID          string    `json:"trade_id"`
	YesPrice         float64   `json:"yes_price"`
	NoPrice          float64   `json:"no_price"`
	Contracts        float64   `json:"contracts"`
	TakerSide        string    `json:"taker_side"`
	TakerOutcomeSide string    `json:"taker_outcome_side"`
	TakerBookSide    string    `json:"taker_book_side"`
	IsBlockTrade     bool      `json:"is_block_trade"`
}

// coverageRow is a heartbeat, not a session.
//
// Without coverage, "no quotes for this market" is ambiguous -- a quiet market
// and a disconnected collector look identical, and a model cannot tell them
// apart. The ingest reconnects every 15 minutes by design, so these gaps are
// routine.
//
// Heartbeats rather than start/end pairs because a row written when a session
// *ends* is lost exactly when it matters most: a crash never gets to write it,
// so the archive would look fully covered right up to the outage. A heartbeat
// that simply stops is itself the record of the gap, and needs nothing to go
// right at the worst moment.
type coverageRow struct {
	ObservedAt  time.Time `json:"observed_at"`
	Day         string    `json:"day"`
	Connected   bool      `json:"connected"`
	Tickers     int       `json:"tickers"`
	DroppedRows int64     `json:"dropped_rows"`
}

// quoteKey is the tuple that decides whether a quote is worth a row. A message
// that moves none of these carries no information we store.
type quoteKey struct {
	bid, ask, bidSize, askSize, last, volume, oi float64
	dollarVolume                                 int64
}

// Recorder turns bus events into spooled rows.
type Recorder struct {
	spool    *Spool
	logger   *slog.Logger
	seriesOf func(string) (string, bool)

	mu   sync.Mutex
	last map[string]quoteKey
}

func NewRecorder(spool *Spool, logger *slog.Logger, seriesOf func(string) (string, bool)) *Recorder {
	return &Recorder{
		spool:    spool,
		logger:   logger,
		seriesOf: seriesOf,
		last:     make(map[string]quoteKey),
	}
}

// Run consumes the bus until ctx is done.
//
// Its own subscription, with its own buffer: a slow recorder must never stall
// the renderer, and the bus drops rather than blocks. A dropped quote here is
// an observation we did not record, which is why the drop counter feeds
// coverage.
func (r *Recorder) Run(ctx context.Context, bus *Bus) {
	events, unsubscribe := bus.Subscribe(8192)
	defer unsubscribe()

	for {
		select {
		case <-ctx.Done():
			return
		case e := <-events:
			switch v := e.(type) {
			case Ticker:
				r.record(v)
			case Trade:
				r.recordTrade(v)
			}
		}
	}
}

func (r *Recorder) record(q Ticker) {
	series, known := r.seriesOf(q.MarketTicker)
	if !known {
		return
	}

	key := quoteKey{
		bid:          parseFloat(q.YesBid),
		ask:          parseFloat(q.YesAsk),
		bidSize:      parseFloat(q.YesBidSize),
		askSize:      parseFloat(q.YesAskSize),
		last:         parseFloat(q.Price),
		volume:       parseFloat(q.Volume),
		oi:           parseFloat(q.OpenInterest),
		dollarVolume: q.DollarVolume,
	}

	r.mu.Lock()
	prev, seen := r.last[q.MarketTicker]
	if seen && prev == key {
		r.mu.Unlock()
		return // nothing we store has changed
	}
	r.last[q.MarketTicker] = key
	r.mu.Unlock()

	now := time.Now().UTC()
	exchange := now
	if q.TsMs > 0 {
		exchange = time.UnixMilli(q.TsMs).UTC()
	}

	r.spool.Append("quotes", quoteRow{
		ExchangeTS:   exchange,
		ObservedAt:   now,
		Day:          now.Format("2006-01-02"),
		Series:       series,
		Ticker:       q.MarketTicker,
		YesBid:       key.bid,
		YesAsk:       key.ask,
		YesBidSize:   key.bidSize,
		YesAskSize:   key.askSize,
		LastPrice:    key.last,
		Volume:       key.volume,
		OpenInterest: key.oi,
		DollarVolume: key.dollarVolume,
	})
}

// recordTrade spools an execution.
//
// No dedupe key and no change detection, deliberately: two trades can be
// identical in every field a quote would compare on -- same price, same size,
// same millisecond -- and still be two separate fills. `trade_id` is what
// distinguishes them, and it is carried so a replay after a reconnect can be
// resolved at query time rather than guessed at here.
func (r *Recorder) recordTrade(t Trade) {
	series, known := r.seriesOf(t.MarketTicker)
	if !known {
		return
	}

	now := time.Now().UTC()
	exchange := now
	if t.TsMs > 0 {
		exchange = time.UnixMilli(t.TsMs).UTC()
	}

	r.spool.Append("trades", tradeRow{
		ExchangeTS:       exchange,
		ObservedAt:       now,
		Day:              now.Format("2006-01-02"),
		Series:           series,
		Ticker:           t.MarketTicker,
		TradeID:          t.TradeID,
		YesPrice:         parseFloat(t.YesPrice),
		NoPrice:          parseFloat(t.NoPrice),
		Contracts:        parseFloat(t.Count),
		TakerSide:        t.TakerSide,
		TakerOutcomeSide: t.TakerOutcomeSide,
		TakerBookSide:    t.TakerBookSide,
		IsBlockTrade:     t.IsBlockTrade,
	})
}

// Heartbeat records that we were watching, right now.
func (r *Recorder) Heartbeat(connected bool, tickers int) {
	_, _, dropped := r.spool.Stats()
	now := time.Now().UTC()
	r.spool.Append("coverage", coverageRow{
		ObservedAt:  now,
		Day:         now.Format("2006-01-02"),
		Connected:   connected,
		Tickers:     tickers,
		DroppedRows: dropped,
	})
}

// RunCoverage heartbeats on a cadence for as long as the process lives.
func (r *Recorder) RunCoverage(ctx context.Context, every time.Duration, state func() (bool, int)) {
	t := time.NewTicker(every)
	defer t.Stop()

	r.Heartbeat(state())
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Heartbeat(state())
		}
	}
}
