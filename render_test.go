package main

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func fixture(n int) []State {
	states := make([]State, 0, n)
	for i := range n {
		strike := 60000 + float64(i)*50
		states = append(states, State{
			Series: "KXBTCD",
			Market: Market{
				Ticker:      fmt.Sprintf("KXBTCD-26AUG1117-T%.2f", strike-0.01),
				Title:       "Bitcoin price on Aug 11, 2026?",
				YesSubTitle: fmt.Sprintf("$%.0f or above", strike),
				Volume24h:   "12345.00",
				CloseTime:   "2026-08-11T21:00:00Z",
			},
			Ticker: Ticker{
				MarketTicker: fmt.Sprintf("KXBTCD-26AUG1117-T%.2f", strike-0.01),
				Price:        "0.4300",
				YesBid:       "0.4200",
				YesAsk:       "0.4400",
				YesBidSize:   "500.00",
				YesAskSize:   "1200.00",
				Volume:       "219677.00",
				OpenInterest: "64336.00",
			},
			UpdatedAt: time.Now(),
		})
	}
	return states
}

func benchRenderer(n int) *Renderer {
	r := NewRenderer(newLogger("error"), NewBus(), NewPages(), []string{"KXBTCD"})
	for _, st := range fixture(n) {
		r.states[st.Market.Ticker] = st
		r.history[st.Market.Ticker] = []Sample{{At: time.Now(), Price: 43}, {At: time.Now(), Price: 44}}

		book := NewBook()
		book.Reset(BookSnapshot{
			MarketTicker: st.Market.Ticker,
			YesLevels:    [][2]string{{"0.4200", "500.00"}, {"0.4100", "1200.00"}},
			NoLevels:     [][2]string{{"0.5600", "800.00"}, {"0.5500", "60000.00"}},
		})
		r.books[st.Market.Ticker] = book
	}
	return r
}

// The market page carries two plots now, so it is worth pricing on its own.
func BenchmarkRenderMarket(b *testing.B) {
	r := benchRenderer(1)
	ticker := fixture(1)[0].Market.Ticker
	b.ReportAllocs()
	for b.Loop() {
		view, ok := r.marketView(ticker)
		if !ok {
			b.Fatal("no such market")
		}
		if _, err := render("market", view); err != nil {
			b.Fatal(err)
		}
	}
}

// The series page is the expensive one: it charts every market and tabulates
// the busiest. Benchmarked at the real per-series watchlist size.
func BenchmarkRenderSeries150(b *testing.B) {
	r := benchRenderer(150)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := render("series", r.seriesView("KXBTCD")); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRenderIndex(b *testing.B) {
	r := benchRenderer(150)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := render("index", r.indexView()); err != nil {
			b.Fatal(err)
		}
	}
}

func TestImpliedPriceUsesMidNotLastTrade(t *testing.T) {
	// Deep in the money: quoted 99/100, never traded. Last price says 0, which
	// would chart a near-certain outcome as impossible.
	got, ok := impliedPrice(Ticker{YesBid: "0.9900", YesAsk: "1.0000", Price: "0.0000"})
	if !ok || got < 99 {
		t.Fatalf("deep ITM: got %v (ok=%v), want >=99", got, ok)
	}

	// No quote on either side and no trade carries no information at all.
	if _, ok := impliedPrice(Ticker{}); ok {
		t.Fatal("unquoted market should be omitted, not plotted at zero")
	}
}

func TestStrikeOf(t *testing.T) {
	for _, tc := range []struct {
		ticker string
		want   float64
		ok     bool
	}{
		{"KXBTCD-26AUG1117-T63499.99", 63499.99, true},
		{"KXBTCD-26AUG1117-B74250", 74250, true},
		{"KXBTCD-26AUG1117-", 0, false},
		{"nonsense", 0, false},
	} {
		got, ok := strikeOf(tc.ticker)
		if ok != tc.ok || got != tc.want {
			t.Errorf("strikeOf(%q) = %v, %v; want %v, %v", tc.ticker, got, ok, tc.want, tc.ok)
		}
	}
}

// A request for a market that does not exist must not allocate anything that
// outlives it. Anyone can hit arbitrary URLs.
func TestUnknownMarketDoesNotGrowTheCache(t *testing.T) {
	app := &App{
		logger:   newLogger("error"),
		pages:    NewPages(),
		renderer: NewRenderer(newLogger("error"), NewBus(), NewPages(), []string{"KXBTCD"}),
	}
	app.renderer.pages = app.pages

	h := routes(app)
	for i := range 1000 {
		req := httptest.NewRequest("GET", fmt.Sprintf("/markets/JUNK-%d", i), nil)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}

	if n := app.pages.Len(); n != 0 {
		t.Fatalf("1000 requests for nonexistent markets left %d pages cached; want 0", n)
	}
}

// The live shape: several series, hundreds of markets. The index is rendered
// every tick regardless of viewers, so its true cost sets the idle floor.
func benchMultiSeries() *Renderer {
	names := []string{"KXBTCD", "KXETHD", "KXPRESNOMD", "KXATPMATCH", "KXMLBGAME", "KXSB", "KXMAYORLA"}
	counts := []int{150, 150, 47, 50, 80, 32, 2}

	r := NewRenderer(newLogger("error"), NewBus(), NewPages(), names)
	for i, name := range names {
		r.info[name] = SeriesInfo{Ticker: name, Title: name, Category: "Test"}
		for j, st := range fixture(counts[i]) {
			st.Market.Ticker = fmt.Sprintf("%s-X-T%d.99", name, 60000+j*50)
			st.Ticker.MarketTicker = st.Market.Ticker
			st.Series = name
			r.states[st.Market.Ticker] = st
		}
	}
	return r
}

func BenchmarkIndexLiveShape(b *testing.B) {
	r := benchMultiSeries()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := render("index", r.indexView()); err != nil {
			b.Fatal(err)
		}
	}
}

// A delta-maintained book drifts; the ticker is authoritative. Trim must
// resolve the two without inventing liquidity.
func TestBookTrimsLevelsThatCannotExist(t *testing.T) {
	b := NewBook()
	b.Reset(BookSnapshot{
		// A phantom 87c yes bid alongside a real 64c one, and a phantom no bid
		// at 30c (= a 70c ask) alongside a real 12c one (= an 88c ask).
		YesLevels: [][2]string{{"0.6400", "100.00"}, {"0.8700", "50.00"}},
		NoLevels:  [][2]string{{"0.1200", "100.00"}, {"0.3000", "50.00"}},
	})

	if bid, ask, _ := b.Spread(); bid < ask {
		t.Fatalf("fixture should be crossed, got %v/%v", bid, ask)
	}

	if !b.Trim(64, 88) { // the exchange's own touch
		t.Fatal("Trim reported no change on a crossed book")
	}

	bid, ask, ok := b.Spread()
	if !ok || bid != 64 || ask != 88 {
		t.Fatalf("after trim got %v/%v (ok=%v), want 64/88", bid, ask, ok)
	}
	if b.Trim(64, 88) {
		t.Fatal("Trim is not idempotent")
	}
}

// A health indicator that cannot go back to false is not one. A deployment
// serving a month-old watchlist of settled contracts reported "479 markets, 479
// live" for weeks because Live was set on the first quote and never cleared.
func TestLiveGoesFalseWhenQuotesStop(t *testing.T) {
	fresh := State{UpdatedAt: time.Now()}
	if !fresh.IsLive() {
		t.Error("a market quoting right now should be live")
	}

	stale := State{UpdatedAt: time.Now().Add(-liveWindow - time.Minute)}
	if stale.IsLive() {
		t.Error("a market that stopped quoting must not still read as live")
	}

	if (State{}).IsLive() {
		t.Error("a market that has never quoted is not live")
	}
}
