package main

import (
	"bytes"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/starfederation/datastar-go/datastar"
)

var tmpl = template.Must(template.New("layout").Parse(`
{{define "layout"}}<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<link rel="icon" href="data:image/svg+xml,<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 16 16'><circle cx='8' cy='8' r='6' fill='%2322c55e'/></svg>">
<script type="module" src="https://cdn.jsdelivr.net/gh/starfederation/datastar@v1.0.2/bundles/datastar.js"></script>
<style>
  :root { color-scheme: light dark; }
  body { font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
         max-width: 62rem; margin: 1.5rem auto; padding: 0 1rem; line-height: 1.5; }
  a { color: inherit; }
  h1 { font-size: 1.25rem; margin-bottom: 0; }
  h2 { font-size: .8rem; color: #888; text-transform: uppercase; letter-spacing: .04em;
       margin: 1.75rem 0 .25rem; font-weight: 600; }
  .sub { color: #888; font-size: .8rem; margin-top: .25rem; }
  table { border-collapse: collapse; width: 100%; margin-top: .5rem; font-size: .875rem; }
  th, td { text-align: right; padding: .35rem .5rem; border-bottom: 1px solid #8883; }
  th:first-child, td:first-child { text-align: left; }
  th { font-weight: 600; color: #888; font-size: .75rem; text-transform: uppercase; }
  tr:hover td { background: #8881; }
  .dot { display: inline-block; width: .5rem; height: .5rem; border-radius: 50%;
         background: #999; margin-right: .4rem; }
  .dot.live { background: #22c55e; }
  .big { font-size: 2.5rem; font-weight: 600; line-height: 1.1; }
  .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(7.5rem, 1fr));
          gap: .75rem; margin-top: 1rem; }
  .cell { border: 1px solid #8883; border-radius: .5rem; padding: .6rem .75rem; }
  .cell .label { color: #888; font-size: .68rem; text-transform: uppercase; }
  .cell .value { font-size: 1.15rem; }
  svg { display: block; overflow: visible; }
  .pt, .lvl { transition: cx .12s linear, cy .12s linear, width .12s linear,
              height .12s linear, y .12s linear; }
  @media (prefers-reduced-motion: reduce) { .pt, .lvl { transition: none; } }
  .nest { margin: .6rem 0 1rem; border-left: 2px solid #8883; padding-left: .9rem; }
  .nest .rung { display: grid; grid-template-columns: 14rem 5rem 1fr; gap: .6rem;
                align-items: baseline; padding: .3rem 0; font-size: .85rem; }
  .nest code { font-size: .85rem; opacity: .9; overflow-wrap: anywhere; }
  .nest b { font-weight: 600; opacity: .65; text-transform: uppercase;
            letter-spacing: .06em; font-size: .7rem; }
  @media (max-width: 46rem) {
    .nest .rung { grid-template-columns: 1fr; gap: .15rem; }
  }
  .tiles { display: grid; grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr));
           gap: .75rem; margin-top: 1rem; }
  .tile { border: 1px solid #8883; border-radius: .5rem; padding: .7rem .8rem; }
  .tile .label { color: #888; font-size: .68rem; text-transform: uppercase; letter-spacing: .03em; }
  .tile .value { font-size: 1.5rem; font-weight: 600; line-height: 1.2; }
  .tile .note { color: #888; font-size: .72rem; margin-top: .15rem; }
  .tile.warning { border-color: #f59e0b88; }
  .tile.critical { border-color: #ef444488; }
  .tile.critical .value { color: #ef4444; }
  .tile.warning .value { color: #f59e0b; }
  .spark { margin-top: .35rem; width: 100%; height: 36px; }
  .meter { margin-top: .6rem; }
  .meter .row { display: flex; justify-content: space-between; font-size: .8rem; }
  .track { height: .4rem; background: #8882; border-radius: .2rem; margin-top: .2rem; overflow: hidden; }
  .fill { height: 100%; background: #22c55e; }
  .fill.warning { background: #f59e0b; }
  .fill.critical { background: #ef4444; }
  td.stale, .stale { color: #ef4444; }
  nav { font-size: .8rem; color: #888; margin-bottom: 1rem; }
  footer { margin-top: 2rem; color: #888; font-size: .8rem; }
</style>
</head>
<body data-init="@get('{{.Stream}}')">
<nav>{{.Nav}}</nav>
{{.Body}}
</body>
</html>{{end}}

{{define "index"}}<main id="index">
<h1>Kalshi live</h1>
<div class="sub"><a href="/lake">archive &rarr;</a></div>
<div class="sub">{{.TotalMarkets}} markets tracked &middot; {{.TotalLive}} live &middot; {{.Volume}} traded</div>
<table>
<thead><tr>
  <th>Series</th><th>Category</th><th>Markets</th><th>Live</th><th>Volume</th><th>Leader</th><th>At</th>
</tr></thead>
<tbody>
{{range .Series}}<tr>
  <td><span class="dot {{if .Live}}live{{end}}"></span><a href="/series/{{.Ticker}}">{{.Title}}</a></td>
  <td>{{.Category}}</td><td>{{.Markets}}</td><td>{{.LiveCount}}</td><td>{{.Volume}}</td>
  <td>{{.Leader}}</td><td>{{.LeaderPrice}}</td>
</tr>
{{else}}<tr><td colspan="7"><em>waiting for the first quote&hellip;</em></td></tr>
{{end}}</tbody>
</table>

<h2>Series, events, markets</h2>
<div class="sub">Kalshi nests three levels, and the middle one is easy to miss.</div>
<div class="nest">
  <div class="rung"><code>KXBTCD</code><b>series</b>the recurring question &mdash; &ldquo;what will Bitcoin&rsquo;s price be?&rdquo; Has a title and a category, never settles.</div>
  <div class="rung"><code>KXBTCD-26SEP1120</code><b>event</b>one occurrence of it: a single expiration, here closing 2026-09-11 at 20:00.</div>
  <div class="rung"><code>&hellip;-T85999.99</code><b>market</b>one binary contract inside the event &mdash; &ldquo;$86,000 or above&rdquo;. Only markets have a bid, an ask, a book and a settlement.</div>
</div>
<div class="sub">The shape varies by category: a crypto event is one <em>ladder</em> of
~175 strikes, while a baseball series is ~900 events of two markets each, one per team.
This dashboard subscribes per series, so a page can span several expirations at once &mdash;
which is why every row shows its close time.</div>
</main>{{end}}

{{define "lake"}}<main id="lake">
<h1>Archive</h1>
{{if not .Have}}
<div class="sub">The sink has not reported yet. It writes its first report once
it has loaded a batch; if this persists, it is not running or cannot reach the lake.</div>
{{else}}
<div class="sub">
  {{if .Reporting}}reported {{.ReportAge}} ago at {{.ReportedAt}}
  {{else}}<span class="stale">last report {{.ReportAge}} ago — the sink has stopped reporting, so everything below is a photograph of the past</span>{{end}}
  &middot; queried in {{.QueryMs}}ms
</div>

<section class="tiles" aria-label="archive state">
{{range .Tiles}}<article class="tile {{.Level}}">
  <div class="label">{{.Label}}</div>
  <div class="value">{{.ValueText}}<span class="unit">{{.Unit}}</span></div>
  <div class="note">{{.Note}}</div>
  {{.Spark}}
</article>
{{end}}
</section>

<h2>Spool &mdash; what has not reached the lake yet</h2>
{{range .Meters}}<div class="meter">
  <div class="row"><span>{{.Label}}</span><span class="sub">{{.Text}}</span></div>
  <div class="track" role="meter" aria-valuemin="0" aria-valuemax="100" aria-valuenow="{{.Pct}}" aria-label="{{.Label}}"><div class="fill {{.Level}}" style="width:{{.Pct}}%"></div></div>
</div>
{{end}}
<div class="sub">{{.SpoolNote}}</div>

<h2>Tables</h2>
<table>
<thead><tr><th>Table</th><th>Rows</th><th>Newest</th><th>Age</th><th>Files</th><th>Size</th><th>Partitions</th></tr></thead>
<tbody>
{{range .Rows}}<tr>
  <td>{{.Name}}</td><td>{{.Rows}}</td><td>{{.Newest}}</td>
  <td{{if .Stale}} class="stale"{{end}}>{{.Age}}</td>
  <td>{{.Files}}</td><td>{{.Bytes}}</td><td>{{.Partitions}}</td>
</tr>
{{end}}</tbody>
</table>
{{if .InlinedNote}}<div class="sub">Tables marked <em>inlined</em> hold their rows in the
catalog database rather than in Parquet. DuckLake buffers small writes there and flushes
them once enough accumulate, so a low-rate table can carry real data while owning no
files.</div>{{end}}

<h2>Coverage gaps &mdash; when nothing was watching</h2>
{{if .Gaps}}
<table>
<thead><tr><th>From</th><th>For</th></tr></thead>
<tbody>{{range .Gaps}}<tr><td>{{.From}}</td><td>{{.For}}</td></tr>{{end}}</tbody>
</table>
<div class="sub">A gap is not missing data so much as data that was never
observed. Recorded so a model can tell a quiet market from a dead collector.</div>
{{else}}<div class="sub">None recorded. The collector has been watching continuously.</div>{{end}}

<div class="sub" style="margin-top:1.5rem">catalog {{.Catalog}}<br>data {{.DataPath}}</div>
{{end}}
</main>{{end}}

{{define "series"}}<main id="series">
<h1>{{.Title}}</h1>
<div class="sub">{{.Category}} &middot; {{.Series}} &middot; {{.Total}} markets &middot; {{.LiveCount}} live &middot; {{.Volume}} traded</div>
<h2>{{.ChartLabel}}</h2>
{{.Chart}}
{{if .Model}}<div class="sub">{{.Model}}</div>{{end}}
{{if .Edges}}<h2>Model minus market &mdash; where the fit disagrees</h2>
{{.Edges}}{{end}}
<h2>Busiest {{len .Rows}} of {{.Total}}</h2>
<table>
<thead><tr>
  <th>Market</th><th>Closes</th><th>Bid</th><th>Ask</th><th>Last</th><th>Volume</th><th>Updated</th>
</tr></thead>
<tbody>
{{range .Rows}}<tr>
  <td><span class="dot {{if .Live}}live{{end}}"></span><a href="/markets/{{.Ticker}}">{{.Strike}}</a></td>
  <td>{{.Closes}}</td>
  <td>{{.Bid}}</td><td>{{.Ask}}</td><td>{{.Last}}</td><td>{{.Volume}}</td><td>{{.Updated}}</td>
</tr>
{{else}}<tr><td colspan="7"><em>waiting for the first quote&hellip;</em></td></tr>
{{end}}</tbody>
</table>

<h2>Series, events, markets</h2>
<div class="sub">Kalshi nests three levels, and the middle one is easy to miss.</div>
<div class="nest">
  <div class="rung"><code>KXBTCD</code><b>series</b>the recurring question &mdash; &ldquo;what will Bitcoin&rsquo;s price be?&rdquo; Has a title and a category, never settles.</div>
  <div class="rung"><code>KXBTCD-26SEP1120</code><b>event</b>one occurrence of it: a single expiration, here closing 2026-09-11 at 20:00.</div>
  <div class="rung"><code>&hellip;-T85999.99</code><b>market</b>one binary contract inside the event &mdash; &ldquo;$86,000 or above&rdquo;. Only markets have a bid, an ask, a book and a settlement.</div>
</div>
<div class="sub">The shape varies by category: a crypto event is one <em>ladder</em> of
~175 strikes, while a baseball series is ~900 events of two markets each, one per team.
This dashboard subscribes per series, so a page can span several expirations at once &mdash;
which is why every row shows its close time.</div>
</main>{{end}}

{{define "market"}}<main id="market">
<h1>{{.Row.Strike}}</h1>
<div class="sub"><span class="dot {{if .Row.Live}}live{{end}}"></span>{{.Ticker}} &middot; {{.Title}}</div>
<div class="big">{{.Row.Last}}</div>
<div class="sub">{{.Spread}}</div>
<div class="grid">
  <div class="cell"><div class="label">Yes bid</div><div class="value">{{.Row.Bid}}</div><div class="sub">{{.Row.BidSize}} contracts</div></div>
  <div class="cell"><div class="label">Yes ask</div><div class="value">{{.Row.Ask}}</div><div class="sub">{{.Row.AskSize}} contracts</div></div>
  <div class="cell"><div class="label">Volume</div><div class="value">{{.Row.Volume}}</div><div class="sub">contracts traded</div></div>
  <div class="cell"><div class="label">Open interest</div><div class="value">{{.Row.OpenInterest}}</div><div class="sub">contracts held</div></div>
  <div class="cell"><div class="label">Resting bids</div><div class="value">{{.BidDepth}}</div><div class="sub">across the book</div></div>
  <div class="cell"><div class="label">Resting asks</div><div class="value">{{.AskDepth}}</div><div class="sub">across the book</div></div>
</div>
<h2>Odds over time</h2>
{{.History}}
<h2>Where the money is &mdash; resting orders by price</h2>
{{.Book}}
<div class="sub" style="margin-top:1rem">updated {{.Row.Updated}} &middot; closes {{.CloseTime}}</div>
</main>{{end}}
`))

// Row is the view model for one market in a table. All formatting happens here
// in Go so the templates stay free of computation.
type Row struct {
	Ticker       string
	Strike       string
	Closes       string
	Bid, Ask     string
	BidSize      string
	AskSize      string
	Last         string
	Volume       string
	OpenInterest string
	Updated      string
	Live         bool
}

func newRow(st State) Row {
	strike := st.Market.YesSubTitle
	if strike == "" {
		strike = st.Market.Ticker
	}

	updated := "never"
	if !st.UpdatedAt.IsZero() {
		updated = stamp(st.UpdatedAt)
	}

	return Row{
		Ticker:       st.Market.Ticker,
		Strike:       strike,
		Closes:       closeTime(st.Market.CloseTime),
		Bid:          cents(st.Ticker.YesBid),
		Ask:          cents(st.Ticker.YesAsk),
		BidSize:      whole(st.Ticker.YesBidSize),
		AskSize:      whole(st.Ticker.YesAskSize),
		Last:         cents(st.Ticker.Price),
		Volume:       whole(st.Ticker.Volume),
		OpenInterest: whole(st.Ticker.OpenInterest),
		Updated:      updated,
		Live:         st.IsLive(),
	}
}

// cents renders Kalshi's decimal-dollar strings the way the exchange quotes
// them: whole cents. "0.4300" becomes "43c".
func cents(dollars string) string {
	if dollars == "" {
		return "--"
	}
	return fmt.Sprintf("%.0f¢", parseFloat(dollars)*100)
}

func whole(fp string) string {
	if fp == "" {
		return "--"
	}
	return humanCount(parseFloat(fp))
}

// closeTime renders when a contract settles.
//
// It earns a column because a Kalshi series spans many expirations, so two
// rows can share a strike and differ only in when they close. Without it,
// "$63,500 or above" appears twice and reads as a rendering bug.
func closeTime(raw string) string {
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return "--"
	}
	return stamp(t)
}

// stamp renders a timestamp as a full ISO 8601 instant in UTC.
//
// Everything shown is an instant, so everything is shown the same way. A bare
// wall-clock time cannot say whether it is seconds or days old, which made a
// quiet market look like a broken feed. And these were not even in the same
// zone as each other: "updated" was rendered in UTC while "closes" went
// through Local(), so two columns of the same table disagreed silently --
// server-local also means the pod's zone, which is UTC in production and the
// developer's zone on a laptop.
func stamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func render(name string, data any) (template.HTML, error) {
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		return "", fmt.Errorf("rendering %s: %w", name, err)
	}
	return template.HTML(buf.String()), nil
}

// page wraps a rendered fragment in the full document, wiring up the one
// long-lived stream this page subscribes to.
func page(w http.ResponseWriter, title, stream string, nav, body template.HTML) error {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	return tmpl.ExecuteTemplate(w, "layout", struct {
		Title  string
		Stream string
		Nav    template.HTML
		Body   template.HTML
	}{title, stream, nav, body})
}

// ---------------------------------------------------------------------------
// Views. Each is a pure function of renderer state.
// ---------------------------------------------------------------------------

// tableRows caps how many markets a series page tabulates. The chart still
// plots every one; a 300-row table is a scroll, not information.
const tableRows = 25

type seriesRow struct {
	Ticker      string
	Title       string
	Category    string
	Markets     int
	LiveCount   int
	Volume      string
	Leader      string
	LeaderPrice string
	Live        bool
}

type indexData struct {
	Series       []seriesRow
	TotalMarkets int
	TotalLive    int
	Volume       string
}

func (r *Renderer) indexView() indexData {
	data := indexData{Series: make([]seriesRow, 0, len(r.series))}
	var dollars float64

	for _, name := range r.series {
		states := r.inSeries(name)
		if len(states) == 0 {
			continue
		}

		info := r.seriesInfo(name)
		row := seriesRow{Ticker: name, Title: info.Title, Category: info.Category, Markets: len(states)}
		var best, seriesDollars float64
		var bestLabel string

		for _, st := range states {
			if st.IsLive() {
				row.LiveCount++
			}
			seriesDollars += float64(st.Ticker.DollarVolume)

			// The leader is the outcome the market thinks most likely -- the
			// single most informative thing to show for a whole series.
			if price, ok := impliedPrice(st.Ticker); ok && price > best {
				best, bestLabel = price, st.Market.YesSubTitle
			}
		}

		row.Volume = money(seriesDollars)
		row.Live = row.LiveCount > 0
		row.Leader = truncate(bestLabel, 34)
		row.LeaderPrice = "--"
		if best > 0 {
			row.LeaderPrice = fmt.Sprintf("%.0f¢", best)
		}

		dollars += seriesDollars
		data.TotalMarkets += len(states)
		data.TotalLive += row.LiveCount
		data.Series = append(data.Series, row)
	}

	sort.Slice(data.Series, func(i, j int) bool {
		return data.Series[i].Markets > data.Series[j].Markets
	})
	data.Volume = money(dollars)
	return data
}

type seriesData struct {
	Series     string
	Title      string
	Category   string
	Model      string
	Rows       []Row
	Total      int
	LiveCount  int
	Volume     string
	Chart      template.HTML
	ChartLabel string
	Edges      template.HTML
}

func (r *Renderer) seriesView(name string) seriesData {
	states := r.inSeries(name)

	info := r.seriesInfo(name)
	data := seriesData{Series: name, Title: info.Title, Category: info.Category, Total: len(states)}

	var dollars float64
	for _, st := range states {
		if st.IsLive() {
			data.LiveCount++
		}
		dollars += float64(st.Ticker.DollarVolume)
	}
	data.Volume = money(dollars)

	post, _ := r.posterior(name)
	data.Chart, data.ChartLabel = seriesChart(states, post)
	data.Model = modelNote(post)
	data.Edges = edgeChart(post)

	// Busiest first for the table, then back to ticker order so an unchanged
	// market renders byte-identically.
	byVolume := make([]State, len(states))
	copy(byVolume, states)
	sort.SliceStable(byVolume, func(i, j int) bool {
		return parseFloat(byVolume[i].Ticker.Volume) > parseFloat(byVolume[j].Ticker.Volume)
	})
	if len(byVolume) > tableRows {
		byVolume = byVolume[:tableRows]
	}
	sort.Slice(byVolume, func(i, j int) bool {
		return byVolume[i].Market.Ticker < byVolume[j].Market.Ticker
	})

	data.Rows = make([]Row, 0, len(byVolume))
	for _, st := range byVolume {
		data.Rows = append(data.Rows, newRow(st))
	}
	return data
}

type marketData struct {
	Ticker    string
	Title     string
	Series    string
	CloseTime string
	Spread    string
	BidDepth  string
	AskDepth  string
	Row       Row
	History   template.HTML
	Book      template.HTML
}

// marketView is safe from any goroutine: it copies state under the read lock
// and formats outside it.
func (r *Renderer) marketView(ticker string) (marketData, bool) {
	snap, ok := r.snapshot(ticker)
	if !ok {
		return marketData{}, false
	}
	st := snap.state

	data := marketData{
		Ticker:    st.Market.Ticker,
		Title:     st.Market.Title,
		Series:    st.Series,
		CloseTime: closeTime(st.Market.CloseTime),
		Row:       newRow(st),
		History:   historyChart(snap.history),
		Book:      bookChart(snap.bids, snap.asks),
		Spread:    "no two-sided market",
		BidDepth:  "--",
		AskDepth:  "--",
	}
	if !snap.hasBook {
		return data, true
	}

	var bidSize, askSize float64
	for _, l := range snap.bids {
		bidSize += l.Size
	}
	for _, l := range snap.asks {
		askSize += l.Size
	}
	data.BidDepth = humanCount(bidSize)
	data.AskDepth = humanCount(askSize)

	// The spread comes from the ticker channel, never from the book. The book
	// is delta-maintained and drifts; the ticker is the exchange stating its
	// own touch. Deriving it from the book once printed "69c bid / 54c ask --
	// -15c wide", which is not a thing a market can do.
	bid, ask := parseFloat(st.Ticker.YesBid)*100, parseFloat(st.Ticker.YesAsk)*100
	if bid > 0 || ask > 0 {
		data.Spread = fmt.Sprintf("%.0f¢ bid / %.0f¢ ask — %.0f¢ wide", bid, ask, ask-bid)
	}
	return data, true
}

// modelNote says what the overlay is and how old it is.
//
// A posterior is minutes old against quotes that are seconds old. Saying so is
// the difference between a reader calibrating on it and over-trusting it.
func modelNote(p *Posterior) string {
	if p == nil {
		return ""
	}
	if !p.OK {
		return fmt.Sprintf("model %s did not converge (r̂ %.3f, %d divergences) — not drawn",
			p.Model, p.Diagnostic.RHatMax, p.Diagnostic.Divergences)
	}
	return fmt.Sprintf("shaded band: %s posterior, 95%% credible — median $%s, fitted %s ago in %.1fs",
		p.Model, humanStrike(p.Params.Median)[1:], humanDuration(p.Age()), float64(p.ElapsedMs)/1000)
}

func money(v float64) string {
	switch {
	case v >= 1_000_000:
		return fmt.Sprintf("$%.1fM", v/1_000_000)
	case v >= 1_000:
		return fmt.Sprintf("$%.0fk", v/1_000)
	}
	return fmt.Sprintf("$%.0f", v)
}

// ---------------------------------------------------------------------------
// Handlers.
//
// Every handler here is the same idea: look up a cached page, or wait for the
// next version of it. No handler renders, reads market data, or knows the event
// bus exists.
// ---------------------------------------------------------------------------

func (a *App) servePage(w http.ResponseWriter, r *http.Request, key, title, nav string) {
	body, ok := a.renderer.HTML(key)
	if !ok {
		http.NotFound(w, r)
		return
	}

	stream := key + "/stream"
	if key == indexKey {
		stream = "/stream"
	}
	if err := page(w, title, stream, template.HTML(nav), template.HTML(body)); err != nil {
		a.logger.Error("serving page", "key", key, "error", err)
	}
}

func (a *App) handleIndex() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.servePage(w, r, indexKey, "Kalshi live", "live from the Kalshi WebSocket")
	})
}

func (a *App) handleLake() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.servePage(w, r, lakeKey, "Archive", `<a href="/">&larr; all series</a>`)
	})
}

func (a *App) handleSeries() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("series")
		a.servePage(w, r, seriesKey(name), name, `<a href="/">&larr; all series</a>`)
	})
}

func (a *App) handleMarket() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ticker := r.PathValue("ticker")

		title, nav := ticker, `<a href="/">&larr; all series</a>`
		if st, ok := a.renderer.state(ticker); ok {
			title = st.Market.YesSubTitle
			series := template.HTMLEscapeString(st.Series)
			nav = fmt.Sprintf(`<a href="/">all series</a> / <a href="/series/%s">%s</a>`, series, series)
		}
		a.servePage(w, r, marketKey(ticker), title, nav)
	})
}

// handleStream is the whole read path, for every page on the site.
//
// It writes the page's current HTML, waits for a newer version, writes that,
// forever.
func (a *App) handleStream(keyOf func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		key := keyOf(r)
		p, ok := a.pages.Get(key)
		if !ok {
			http.NotFound(w, r)
			return
		}

		// Registering as a viewer is what tells the renderer to keep this page
		// warm; a page with no viewers is rendered on demand instead.
		p.Open()
		defer p.Close()

		// Counts post-compression bytes, so it must wrap w before Datastar
		// layers its compressor on top.
		cw := &countingWriter{ResponseWriter: w}
		sse := datastar.NewSSE(cw, r, datastar.WithCompression())

		started := time.Now()
		frames := 0
		defer func() { logBandwidth(a.logger, cw, frames, started, key) }()

		var sent []byte
		for {
			html, next := p.Current()

			if html != nil && !bytes.Equal(html, sent) {
				if err := sse.PatchElements(string(html)); err != nil {
					a.logger.Debug("stream closed", "key", key, "error", err)
					return
				}
				sent = html
				frames++
			}

			select {
			case <-ctx.Done():
				return
			case <-next:
			}
		}
	})
}

// countingWriter records how many bytes actually reach the socket.
//
// It sits *under* Datastar's compressor, so the count is post-compression --
// real bytes on the wire, which is the only number worth quoting.
//
// Unwrap and Flush are mandatory, not decorative: Datastar upgrades the
// response with http.NewResponseController, which walks Unwrap() looking for a
// flushable writer and panics when it cannot find one.
type countingWriter struct {
	http.ResponseWriter
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// logBandwidth reports what a connection actually cost, on disconnect.
func logBandwidth(logger *slog.Logger, cw *countingWriter, frames int, started time.Time, key string) {
	elapsed := time.Since(started)
	total := cw.n.Load()
	if frames == 0 || elapsed <= 0 {
		return
	}
	logger.Info("stream closed",
		"page", key,
		"frames", frames,
		"bytes_on_wire", total,
		"bytes_per_frame", total/int64(frames),
		"bytes_per_sec", float64(total)/elapsed.Seconds(),
		"duration", elapsed.Round(time.Millisecond),
	)
}

func routes(a *App) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", a.handleIndex())
	mux.Handle("GET /stream", a.handleStream(func(*http.Request) string { return indexKey }))

	mux.Handle("GET /lake", a.handleLake())
	mux.Handle("GET /lake/stream", a.handleStream(func(*http.Request) string { return lakeKey }))

	mux.Handle("GET /series/{series}", a.handleSeries())
	mux.Handle("GET /series/{series}/stream",
		a.handleStream(func(r *http.Request) string { return seriesKey(r.PathValue("series")) }))

	mux.Handle("GET /markets/{ticker}", a.handleMarket())
	mux.Handle("GET /markets/{ticker}/stream",
		a.handleStream(func(r *http.Request) string { return marketKey(r.PathValue("ticker")) }))

	// The worker's only way in. Authenticated because this process is also
	// behind a public ingress.
	mux.Handle("POST /api/posterior", a.handlePosterior(a.workerToken))

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"status":"ok"}`)
	})
	return logRequests(a.logger, mux)
}

func logRequests(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		// Streams only log once they disconnect, so their duration is
		// connection lifetime rather than time-to-first-byte.
		if !strings.HasSuffix(r.URL.Path, "/stream") {
			logger.Debug("request", "method", r.Method, "path", r.URL.Path, "took", time.Since(start))
		}
	})
}
