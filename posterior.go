package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// The Bayesian layer runs out of process, because it has to.
//
// Fitting the ladder takes seconds -- 3.4s of sampling once PyTensor has
// compiled the model, against a 100ms render tick and roughly one quote per
// market per second. That is three orders of magnitude slower than anything on
// the render path, so it can never run inline, in any language. It is a batch
// job whose output is a small artifact this process caches and draws.
//
// The seam is a directory and one endpoint: the server writes a job file, the
// worker posts a result back. The worker holds no Kalshi credentials and cannot
// reach the exchange -- everything it needs arrives in the job.

// Posterior is the worker's output. See worker/CONTRACT.md.
type Posterior struct {
	JobID      string          `json:"job_id"`
	Series     string          `json:"series"`
	CloseTime  string          `json:"close_time"`
	Model      string          `json:"model"`
	FittedAt   time.Time       `json:"fitted_at"`
	ElapsedMs  int             `json:"elapsed_ms"`
	OK         bool            `json:"ok"`
	Diagnostic PosteriorDiag   `json:"diagnostics"`
	Params     PosteriorParams `json:"params"`
	MAP        PosteriorParams `json:"map"`
	Curve      []CurvePoint    `json:"curve"`
	Edges      []Edge          `json:"edges"`
}

type PosteriorDiag struct {
	RHatMax      float64 `json:"r_hat_max"`
	Divergences  int     `json:"divergences"`
	ESSBulkMin   float64 `json:"ess_bulk_min"`
	Observations int     `json:"observations"`
}

type PosteriorParams struct {
	Median float64 `json:"median"`
	Sigma  float64 `json:"sigma"`
}

// CurvePoint is the posterior CDF at one strike, with a 95% credible band.
type CurvePoint struct {
	Strike float64 `json:"strike"`
	Mean   float64 `json:"mean"`
	Lo     float64 `json:"lo"`
	Hi     float64 `json:"hi"`
}

// Edge is where the model disagrees with the market, per contract.
type Edge struct {
	Ticker           string  `json:"ticker"`
	Strike           float64 `json:"strike"`
	Market           float64 `json:"market"`
	Model            float64 `json:"model"`
	EdgeCents        float64 `json:"edge_cents"`
	ProbMarketTooLow float64 `json:"prob_market_too_low"`
}

// Age reports how stale a fit is. The dashboard says this out loud: a posterior
// is minutes old against quotes that are seconds old, and a reader who cannot
// see the difference will trust it more than they should.
func (p *Posterior) Age() time.Duration { return time.Since(p.FittedAt) }

// Posteriors holds the latest fit per series.
//
// Only one is kept. An older fit for the same series has been superseded, and
// keeping a history here would be inventing a time series nobody asked for --
// if that is ever wanted it belongs in a store, not in a render cache.
type Posteriors struct {
	mu sync.RWMutex
	m  map[string]*Posterior
}

func NewPosteriors() *Posteriors { return &Posteriors{m: make(map[string]*Posterior)} }

func (ps *Posteriors) Put(p *Posterior) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.m[p.Series] = p
}

func (ps *Posteriors) Get(series string) (*Posterior, bool) {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	p, ok := ps.m[series]
	return p, ok
}

// ---------------------------------------------------------------------------
// Job production
// ---------------------------------------------------------------------------

// JobWriter turns renderer state into job files on a slow cadence.
type JobWriter struct {
	renderer *Renderer
	dir      string
	every    time.Duration
	minObs   int
}

func NewJobWriter(r *Renderer, dir string, every time.Duration) *JobWriter {
	// Fewer strikes than this cannot pin down a distribution, and a series of
	// named outcomes (candidates, teams) has no strikes at all.
	//
	// Twenty rather than eight, from watching it fail: three parameters fitted
	// to eight noisy points is weakly identified -- sigma and the extra noise
	// term trade off along a ridge -- and NUTS reports r_hat around 1.02 rather
	// than converging. The same model on a full ladder of ~190 strikes returns
	// r_hat 1.000 with no divergences. A thin ladder is not a fit worth
	// showing, so it is better not to queue the work at all.
	return &JobWriter{renderer: r, dir: dir, every: every, minObs: envInt("POSTERIOR_MIN_STRIKES", 20)}
}

// Run writes one job per ladder series, forever.
func (w *JobWriter) Run(ctx interface{ Done() <-chan struct{} }) {
	// At boot no market is live yet -- quotes arrive a second or two after the
	// WebSocket opens -- so an immediate pass finds zero usable strikes and the
	// first fit would otherwise be a full interval away. Retry quickly until a
	// job lands, then settle into the slow cadence.
	const warmup = 10 * time.Second

	delay := warmup
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}

		if w.writeAll() > 0 {
			delay = w.every
		} else {
			delay = warmup
		}
	}
}

// writeAll emits one job per eligible series, returning how many it wrote.
func (w *JobWriter) writeAll() int {
	n := 0
	for _, series := range w.renderer.series {
		if err := w.write(series); err != nil {
			w.renderer.logger.Debug("no job written", "series", series, "reason", err)
			continue
		}
		n++
	}
	return n
}

type jobObservation struct {
	Ticker string  `json:"ticker"`
	Strike float64 `json:"strike"`
	Mid    float64 `json:"mid"`
	Bid    float64 `json:"bid"`
	Ask    float64 `json:"ask"`
}

type job struct {
	JobID        string           `json:"job_id"`
	Series       string           `json:"series"`
	CloseTime    string           `json:"close_time"`
	CreatedAt    time.Time        `json:"created_at"`
	Observations []jobObservation `json:"observations"`
}

// write emits one job for a series' busiest expiration.
//
// One expiration, not all of them: strikes from different close times describe
// different distributions, and pooling them would fit a curve through two
// unrelated ladders. The busiest is the one worth modelling.
func (w *JobWriter) write(series string) error {
	states := w.renderer.inSeries(series)

	byClose := map[string][]State{}
	for _, st := range states {
		if !st.IsLive() {
			continue
		}
		if _, ok := strikeOf(st.Market.Ticker); !ok {
			continue // a named outcome, not a numeric ladder
		}
		byClose[st.Market.CloseTime] = append(byClose[st.Market.CloseTime], st)
	}

	best, bestN := "", 0
	for close, group := range byClose {
		if len(group) > bestN {
			best, bestN = close, len(group)
		}
	}
	if bestN < w.minObs {
		return fmt.Errorf("only %d usable strikes", bestN)
	}

	obs := make([]jobObservation, 0, bestN)
	for _, st := range byClose[best] {
		strike, _ := strikeOf(st.Market.Ticker)
		mid, ok := impliedPrice(st.Ticker)
		if !ok {
			continue
		}
		obs = append(obs, jobObservation{
			Ticker: st.Market.Ticker,
			Strike: strike,
			Mid:    mid / 100,
			Bid:    parseFloat(st.Ticker.YesBid),
			Ask:    parseFloat(st.Ticker.YesAsk),
		})
	}
	if len(obs) < w.minObs {
		return fmt.Errorf("only %d quoted strikes", len(obs))
	}
	sort.Slice(obs, func(i, j int) bool { return obs[i].Strike < obs[j].Strike })

	j := job{
		JobID:        fmt.Sprintf("%s-%d", series, time.Now().Unix()),
		Series:       series,
		CloseTime:    best,
		CreatedAt:    time.Now().UTC(),
		Observations: obs,
	}
	body, err := json.Marshal(j)
	if err != nil {
		return fmt.Errorf("encoding job: %w", err)
	}

	// Ensure the directory here rather than relying on Run having been called
	// first: the two are independent entry points, and a job silently failing
	// to write because of call order is not a failure mode worth having.
	inDir := filepath.Join(w.dir, "in")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		return fmt.Errorf("creating job dir: %w", err)
	}

	// Write then rename: the worker polls this directory, and a partially
	// written file would be picked up and fail to parse.
	// One file per series, overwritten -- not one per tick. Timestamped names
	// let jobs accumulate whenever the worker is slow or restarting, and the
	// worker would then fit a queue of stale ladders in sequence and post each
	// as if it were current. With a stable name a backlog cannot form: the
	// directory holds at most one pending job per series, always the freshest.
	tmp := filepath.Join(inDir, "."+series+".tmp")
	final := filepath.Join(inDir, series+".json")
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return fmt.Errorf("writing job: %w", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		return fmt.Errorf("publishing job: %w", err)
	}

	w.renderer.logger.Info("job written", "series", series, "close_time", best,
		"observations", len(obs), "job_id", j.JobID)
	return nil
}

// ---------------------------------------------------------------------------
// Result intake
// ---------------------------------------------------------------------------

// handlePosterior accepts a fit from the worker.
//
// It is authenticated even though the worker is a sidecar on localhost, because
// this process is also behind a public ingress: without a token, anyone could
// POST a fabricated model overlay onto the dashboard.
func (a *App) handlePosterior(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" {
			http.Error(w, "posterior intake disabled", http.StatusNotFound)
			return
		}
		got := r.Header.Get("X-Worker-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		var p Posterior
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&p); err != nil {
			http.Error(w, "bad posterior", http.StatusBadRequest)
			return
		}
		if p.Series == "" || len(p.Curve) == 0 {
			http.Error(w, "posterior missing series or curve", http.StatusBadRequest)
			return
		}
		if p.FittedAt.IsZero() {
			p.FittedAt = time.Now()
		}

		a.renderer.PutPosterior(&p)
		// Every gate the worker applied, so a rejected fit says which one failed
		// rather than just that it did.
		a.logger.Info("posterior accepted",
			"series", p.Series, "ok", p.OK, "model", p.Model,
			"elapsed_ms", p.ElapsedMs, "r_hat_max", p.Diagnostic.RHatMax,
			"divergences", p.Diagnostic.Divergences,
			"ess_bulk_min", p.Diagnostic.ESSBulkMin,
			"observations", p.Diagnostic.Observations, "points", len(p.Curve))

		w.WriteHeader(http.StatusNoContent)
	})
}

// fmtInt is a tiny helper used by tests to build ticker fixtures.
func fmtInt(v int) string { return fmt.Sprintf("%d", v) }
