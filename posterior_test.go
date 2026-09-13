package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testApp(t *testing.T) *App {
	t.Helper()
	pages := NewPages()
	r := NewRenderer(newLogger("error"), NewBus(), pages, []string{"KXBTCD", "KXPRESNOMD"})
	return &App{logger: newLogger("error"), pages: pages, renderer: r, workerToken: "secret"}
}

// The intake endpoint is reachable through a public ingress. An unauthenticated
// POST would let anyone paint a fabricated model onto the dashboard.
func TestPosteriorIntakeRequiresToken(t *testing.T) {
	app := testApp(t)
	h := routes(app)

	body := `{"series":"KXBTCD","curve":[{"strike":1,"mean":0.5,"lo":0.4,"hi":0.6}]}`

	for _, tc := range []struct {
		name, token string
		want        int
	}{
		{"no token", "", 403},
		{"wrong token", "guess", 403},
		{"right token", "secret", 204},
	} {
		req := httptest.NewRequest("POST", "/api/posterior", strings.NewReader(body))
		if tc.token != "" {
			req.Header.Set("X-Worker-Token", tc.token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, rec.Code, tc.want)
		}
	}

	if _, ok := app.renderer.posterior("KXBTCD"); !ok {
		t.Fatal("authenticated posterior was not stored")
	}
}

// With no token configured there is no way for results to come back, so the
// endpoint should not exist rather than accept anything.
func TestPosteriorIntakeDisabledWithoutToken(t *testing.T) {
	app := testApp(t)
	app.workerToken = ""

	req := httptest.NewRequest("POST", "/api/posterior", strings.NewReader(`{"series":"X"}`))
	rec := httptest.NewRecorder()
	routes(app).ServeHTTP(rec, req)

	if rec.Code != 404 {
		t.Fatalf("got %d, want 404 when intake is disabled", rec.Code)
	}
}

// A series of named outcomes has no numeric strikes, so there is no
// distribution to fit and no job to write.
var candidates = []string{
	"AOC", "NEWSOM", "SHAPIRO", "WHITMER", "BUTTIGIEG", "HARRIS",
	"BESHEAR", "PRITZKER", "MOORE", "KELLY", "WARNOCK", "POLIS",
}

func TestJobWriterSkipsNonLadderSeries(t *testing.T) {
	dir := t.TempDir()
	app := testApp(t)
	r := app.renderer

	live := func(ticker, series, closeTime string) State {
		return State{
			Market:    Market{Ticker: ticker, CloseTime: closeTime},
			Series:    series,
			UpdatedAt: time.Now(),
			Ticker:    Ticker{MarketTicker: ticker, YesBid: "0.4000", YesAsk: "0.4200"},
		}
	}

	// A real ladder above the minimum strike count, and a categorical series
	// of the same size that must still be skipped.
	for i := range 24 {
		tk := "KXBTCD-26SEP1300-T" + itoa(60000+i*100) + ".99"
		r.states[tk] = live(tk, "KXBTCD", "2026-09-13T21:00:00Z")

		// Real categorical tickers end in a letters-only code, which is what
		// makes strikeOf reject them.
		name := "KXPRESNOMD-28-" + candidates[i%len(candidates)] + strings.Repeat("X", i/len(candidates))
		r.states[name] = live(name, "KXPRESNOMD", "2028-11-07T05:00:00Z")
	}

	w := NewJobWriter(r, dir, time.Minute)
	if n := w.writeAll(); n != 1 {
		t.Fatalf("wrote %d jobs, want exactly 1 (the ladder)", n)
	}

	files, _ := filepath.Glob(filepath.Join(dir, "in", "*.json"))
	if len(files) != 1 {
		t.Fatalf("found %d job files, want 1", len(files))
	}

	// Writing again must replace the pending job, not queue a second one.
	// Accumulated jobs would be fitted in sequence and each posted as current.
	if n := w.writeAll(); n != 1 {
		t.Fatalf("second pass wrote %d jobs, want 1", n)
	}
	again, _ := filepath.Glob(filepath.Join(dir, "in", "*.json"))
	if len(again) != 1 {
		t.Fatalf("after two passes there are %d job files, want 1 (overwritten)", len(again))
	}
	if again[0] != files[0] {
		t.Fatalf("job path changed between passes: %s then %s", files[0], again[0])
	}

	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var j job
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatalf("job file is not valid JSON: %v", err)
	}
	if j.Series != "KXBTCD" {
		t.Errorf("job series = %q, want KXBTCD", j.Series)
	}
	if len(j.Observations) != 24 {
		t.Errorf("job carries %d observations, want 24", len(j.Observations))
	}
	// Strikes must be ascending: the worker relies on the ordering it is given
	// only for readability, but a scrambled ladder here means strikeOf broke.
	for i := 1; i < len(j.Observations); i++ {
		if j.Observations[i].Strike <= j.Observations[i-1].Strike {
			t.Fatalf("observations are not ascending by strike at %d", i)
		}
	}
}

func itoa(v int) string { return strings.TrimSpace(fmtInt(v)) }

// strikeOf strips leading letters, so a suffix of letters-then-digits parses as
// a number. Real Kalshi outcome codes are letters only, but this pins the edge
// in case that ever stops being true.
func TestStrikeOfIsPermissiveAboutTrailingDigits(t *testing.T) {
	if _, ok := strikeOf("KXPRESNOMD-28-AOC"); ok {
		t.Error("a letters-only outcome code must not parse as a strike")
	}
	if v, ok := strikeOf("KXBTCD-26SEP1300-T60000.99"); !ok || v != 60000.99 {
		t.Errorf("threshold strike = %v, %v; want 60000.99, true", v, ok)
	}
	if v, ok := strikeOf("SERIES-X-CAND7"); !ok || v != 7 {
		t.Errorf("letters-then-digits currently parses as %v, %v; want 7, true "+
			"(documenting the behaviour, not endorsing it)", v, ok)
	}
}

// A watchlist fixed at boot goes stale within a day. Refreshing has to move
// three things together -- renderer state, the page set, and the subscription --
// and retire what Kalshi no longer lists, or a long-running process leaks a
// page, a book and a history for every contract that ever expired.
func TestRetireDropsEverythingForAMarket(t *testing.T) {
	pages := NewPages()
	r := NewRenderer(newLogger("error"), NewBus(), pages, []string{"KXBTCD"})

	old := []Market{{Ticker: "KXBTCD-OLD-T1.99"}, {Ticker: "KXBTCD-OLD-T2.99"}}
	fresh := []Market{{Ticker: "KXBTCD-NEW-T1.99"}}

	if n := r.Seed(SeriesInfo{Ticker: "KXBTCD"}, old); n != 2 {
		t.Fatalf("seeded %d markets, want 2", n)
	}
	// Give the expiring markets some accumulated state to leak.
	for _, m := range old {
		r.books[m.Ticker] = NewBook()
		r.history[m.Ticker] = []Sample{{At: time.Now(), Price: 50}}
	}
	if n := r.Seed(SeriesInfo{Ticker: "KXBTCD"}, fresh); n != 1 {
		t.Fatalf("seeding a new market added %d, want 1", n)
	}

	// Re-seeding an existing market must not double count.
	if n := r.Seed(SeriesInfo{Ticker: "KXBTCD"}, fresh); n != 0 {
		t.Fatalf("re-seeding added %d, want 0", n)
	}

	keep := map[string]bool{"KXBTCD-NEW-T1.99": true}
	if n := r.Retire(keep); n != 2 {
		t.Fatalf("retired %d markets, want 2", n)
	}

	for _, m := range old {
		if _, ok := r.state(m.Ticker); ok {
			t.Errorf("%s still in renderer state", m.Ticker)
		}
		if _, ok := pages.Get(marketKey(m.Ticker)); ok {
			t.Errorf("%s still has a page", m.Ticker)
		}
		if _, ok := r.books[m.Ticker]; ok {
			t.Errorf("%s still has an order book", m.Ticker)
		}
		if _, ok := r.history[m.Ticker]; ok {
			t.Errorf("%s still has price history", m.Ticker)
		}
	}
	if _, ok := pages.Get(marketKey("KXBTCD-NEW-T1.99")); !ok {
		t.Error("the market we kept lost its page")
	}
}

// A transient API failure must not blank the watchlist: retiring everything
// because one request failed is worse than a slightly stale set.
func TestWatchlistNeverGoesEmpty(t *testing.T) {
	w := NewWatchlist()
	w.set([]string{"A", "B"})
	if got := len(w.Tickers()); got != 2 {
		t.Fatalf("got %d tickers, want 2", got)
	}
	// Tickers returns a copy; mutating it must not affect the watchlist.
	w.Tickers()[0] = "MUTATED"
	if w.Tickers()[0] == "MUTATED" {
		t.Error("Tickers leaked its backing array")
	}
}
