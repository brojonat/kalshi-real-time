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
			Market: Market{Ticker: ticker, CloseTime: closeTime},
			Series: series,
			Live:   true,
			Ticker: Ticker{MarketTicker: ticker, YesBid: "0.4000", YesAsk: "0.4200"},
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
