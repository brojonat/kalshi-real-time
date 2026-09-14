package main

import (
	"fmt"
	"html/template"
	"math"
	"sort"
	"strings"
	"time"
)

// This file holds the per-market plots. chart.go holds the series-wide ladder.

// bookChart draws resting liquidity at every price level -- where the money
// actually is, as opposed to where it has already traded.
//
// Sizes are square-rooted rather than plotted linearly. Real books are wildly
// uneven: a single level can hold sixty thousand contracts while its neighbours
// hold one, and on a linear axis every level except the largest collapses to an
// invisible sliver. The square root keeps the big level obviously biggest while
// leaving the shape of the rest readable. The axis is therefore not
// proportional, which is why the largest level is labelled with its real size.
func bookChart(bids, asks []Level) template.HTML {
	const w, h = 740.0, 190.0
	const padL, padR, padT, padB = 34.0, 12.0, 22.0, 26.0

	if len(bids) == 0 && len(asks) == 0 {
		return template.HTML(`<svg id="book" viewBox="0 0 740 190" width="100%"><text x="34" y="100" font-size="12" fill="#888">no resting orders</text></svg>`)
	}

	maxSize := 0.0
	for _, l := range append(append([]Level{}, bids...), asks...) {
		maxSize = math.Max(maxSize, l.Size)
	}

	x := func(cents float64) float64 { return scale(cents, 0, 100, padL, w-padR) }
	y := func(size float64) float64 {
		return scale(math.Sqrt(size), 0, math.Sqrt(maxSize), h-padB, padT)
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg id="book" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %g %g" width="100%%" role="img" aria-label="Resting liquidity by price">`, w, h)
	fmt.Fprintf(&b, `<line x1="%g" y1="%.1f" x2="%g" y2="%.1f" stroke="#8883"/>`, padL, h-padB, w-padR, h-padB)

	// One rung per cent, so bar width is fixed by the price axis.
	barW := (w - padL - padR) / 100 * 0.8

	// The id is what the bar *is* -- a side and a price -- never where it
	// happens to sit in the list. Book depth changes shape constantly, and with
	// no id the morph matches rects by position: when one level fills, every
	// rect after it shifts a slot and inherits a different price. The CSS
	// transition then animates that reassignment, so a tall bar appears to
	// collapse and regrow somewhere else. Worst at the extremes, where the
	// largest levels sit and the reassignment travels furthest.
	bar := func(l Level, color string, side string) {
		top := y(l.Size)
		fmt.Fprintf(&b, `<rect class="lvl" id="lvl-%s-%.0f" x="%.1f" y="%.1f" width="%.2f" height="%.1f" fill="%s" rx="1"><title>%s %.0f contracts at %.0f¢</title></rect>`,
			side, l.Price, x(l.Price)-barW/2, top, barW, h-padB-top, color, side, l.Size, l.Price)
	}
	for _, l := range bids {
		bar(l, "#22c55e", "bid")
	}
	for _, l := range asks {
		bar(l, "#ef4444", "ask")
	}

	for _, c := range []float64{0, 25, 50, 75, 100} {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" font-size="10" fill="#888">%g¢</text>`, x(c), h-padB+15, c)
	}
	fmt.Fprintf(&b, `<circle cx="%.1f" cy="10" r="3.5" fill="#22c55e"/><text x="%.1f" y="14" font-size="11" fill="#888">bids</text>`, padL+4, padL+13)
	fmt.Fprintf(&b, `<circle cx="%.1f" cy="10" r="3.5" fill="#ef4444"/><text x="%.1f" y="14" font-size="11" fill="#888">asks</text>`, padL+64, padL+73)
	fmt.Fprintf(&b, `<text x="%.1f" y="14" text-anchor="end" font-size="10" fill="#888">tallest bar = %s contracts &middot; area is &radic;size</text>`, w-padR, humanCount(maxSize))

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// flatHistory covers the case where the price has not moved yet.
//
// A market can be quoting perfectly while sitting on the same bid and ask for
// hours -- KXFED held 78/79 through 18 observations and 75 minutes, with only
// the resting size changing underneath. Samples are only appended when the
// price *changes*, so that market had nothing to plot, and the page said
// "waiting for the price to move" which reads exactly like a dead feed.
//
// Three states, three different things to say: never quoted, quoting but
// unmoved, and moving. Only the first is a problem, and it is the one that
// previously looked identical to the second.
func flatHistory(samples []Sample, st State) template.HTML {
	price, ok := impliedPrice(st.Ticker)
	if !ok || st.UpdatedAt.IsZero() {
		return template.HTML(`<svg id="history" viewBox="0 0 740 150" width="100%"><text x="34" y="78" font-size="12" fill="#888">waiting for the first quote&hellip;</text></svg>`)
	}

	since := st.UpdatedAt
	if len(samples) > 0 {
		since = samples[0].At
	}
	held := humanDuration(time.Since(since))

	// A line, not a message: an unmoved price is still a price, and drawing it
	// flat is the honest picture of what happened.
	var b strings.Builder
	fmt.Fprintf(&b, `<svg id="history" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 740 150" width="100%%" role="img" aria-label="Price unchanged at %.0f cents">`, price)
	fmt.Fprintf(&b, `<line x1="34" y1="75" x2="728" y2="75" stroke="#22c55e" stroke-width="2"/>`)
	fmt.Fprintf(&b, `<circle class="pt" cx="728" cy="75" r="3.5" fill="#22c55e"/>`)
	// "for %s" is time since *we* connected, not how long the price has really
	// held -- this history is in memory and resets on restart, so say which.
	fmt.Fprintf(&b, `<text x="34" y="26" font-size="12" fill="#888">unchanged at %.0f¢ through %s of watching</text>`,
		price, held)
	fmt.Fprintf(&b, `<text x="34" y="44" font-size="10" fill="#888">the quote is live &mdash; size and volume move underneath a still price</text>`)
	fmt.Fprintf(&b, `<text x="20" y="79" text-anchor="end" font-size="10" fill="#888">%.0f¢</text>`, price)
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// historyChart plots how the odds have moved.
//
// The y-axis auto-zooms to the observed range rather than always showing
// 0-100, because a market that has traded between 41c and 44c all session is a
// flat line at full scale. A minimum band keeps a still market from having its
// noise magnified into drama.
func historyChart(samples []Sample, st State) template.HTML {
	const w, h = 740.0, 150.0
	const padL, padR, padT, padB = 34.0, 12.0, 12.0, 22.0
	const minBand = 4.0

	if len(samples) < 2 {
		return flatHistory(samples, st)
	}

	lo, hi := samples[0].Price, samples[0].Price
	for _, s := range samples {
		lo, hi = math.Min(lo, s.Price), math.Max(hi, s.Price)
	}
	if hi-lo < minBand {
		mid := (hi + lo) / 2
		lo, hi = mid-minBand/2, mid+minBand/2
	}
	lo, hi = math.Max(0, lo-1), math.Min(100, hi+1)

	t0 := samples[0].At
	span := samples[len(samples)-1].At.Sub(t0).Seconds()
	if span <= 0 {
		span = 1
	}

	x := func(at time.Time) float64 { return scale(at.Sub(t0).Seconds(), 0, span, padL, w-padR) }
	y := func(p float64) float64 { return scale(p, lo, hi, h-padB, padT) }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg id="history" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %g %g" width="100%%" role="img" aria-label="Price history">`, w, h)

	for _, p := range []float64{lo, (lo + hi) / 2, hi} {
		fmt.Fprintf(&b, `<line x1="%g" y1="%.1f" x2="%g" y2="%.1f" stroke="#8883"/>`, padL, y(p), w-padR, y(p))
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" font-size="10" fill="#888">%.0f¢</text>`, padL-5, y(p)+3, p)
	}

	coords := make([]string, 0, len(samples))
	for _, s := range samples {
		coords = append(coords, fmt.Sprintf("%.1f,%.1f", x(s.At), y(s.Price)))
	}
	last := samples[len(samples)-1]

	// Fill under the line, then the line, then a dot on the live end.
	fmt.Fprintf(&b, `<polygon points="%.1f,%.1f %s %.1f,%.1f" fill="#22c55e22"/>`,
		padL, h-padB, strings.Join(coords, " "), x(last.At), h-padB)
	fmt.Fprintf(&b, `<polyline id="hist-line" points="%s" fill="none" stroke="#22c55e" stroke-width="1.5" stroke-linejoin="round"/>`, strings.Join(coords, " "))
	fmt.Fprintf(&b, `<circle class="pt" cx="%.1f" cy="%.1f" r="3" fill="#22c55e"/>`, x(last.At), y(last.Price))
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" font-size="10" fill="#888">%s of history &middot; %d points</text>`,
		(padL+w-padR)/2, h-6, humanDuration(last.At.Sub(t0)), len(samples))

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// outcomeChart draws one bar per outcome, for series whose markets are named
// alternatives rather than numeric strikes.
//
// A CDF curve is meaningless here: "Trump" and "Newsom" have no ordering to
// interpolate between, so the ladder chart would draw a line through
// categories. Sorting by probability and drawing bars is the honest shape.
func outcomeChart(states []State) template.HTML {
	type outcome struct {
		ticker string
		label  string
		price  float64
		vol    float64
	}

	rows := make([]outcome, 0, len(states))
	for _, st := range states {
		price, ok := impliedPrice(st.Ticker)
		if !ok {
			continue
		}
		label := st.Market.YesSubTitle
		if label == "" {
			label = st.Market.Ticker
		}
		rows = append(rows, outcome{st.Market.Ticker, label, price, parseFloat(st.Ticker.Volume)})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].price > rows[j].price })
	if len(rows) > 14 {
		rows = rows[:14]
	}
	if len(rows) == 0 {
		return template.HTML(`<svg id="chart" viewBox="0 0 740 60" width="100%"><text x="10" y="34" font-size="12" fill="#888">waiting for quotes&hellip;</text></svg>`)
	}

	const w = 740.0
	const rowH, labelW, padR = 26.0, 210.0, 54.0
	h := float64(len(rows))*rowH + 12

	var b strings.Builder
	fmt.Fprintf(&b, `<svg id="chart" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %g %g" width="100%%" role="img" aria-label="Implied probability by outcome">`, w, h)

	for i, o := range rows {
		yTop := float64(i)*rowH + 6
		barW := (w - labelW - padR) * o.price / 100

		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" font-size="12" fill="currentColor">%s</text>`,
			labelW-10, yTop+15, template.HTMLEscapeString(truncate(o.label, 30)))
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="#8881" rx="3"/>`,
			labelW, yTop+2, w-labelW-padR, rowH-10)
		// Rows are sorted by price, so the index is a rank, not an identity:
		// two outcomes swapping places would otherwise hand each other's bars
		// over and animate the widths across.
		fmt.Fprintf(&b, `<rect class="lvl" id="%s" x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s" rx="3"><title>%.0f contracts traded</title></rect>`,
			elemID("bar", o.ticker), labelW, yTop+2, barW, rowH-10, heatColor(o.price), o.vol)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="12" fill="currentColor">%.0f¢</text>`, w-padR+8, yTop+15, o.price)
	}

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// heatColor shades a bar by how likely the outcome is, so a leader reads at a
// glance without needing the axis.
func heatColor(price float64) string {
	switch {
	case price >= 60:
		return "#22c55e"
	case price >= 30:
		return "#38bdf8"
	case price >= 10:
		return "#a78bfa"
	}
	return "#64748b"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func humanCount(v float64) string {
	switch {
	case v >= 1_000_000:
		return fmt.Sprintf("%.1fM", v/1_000_000)
	case v >= 1_000:
		return fmt.Sprintf("%.1fk", v/1_000)
	}
	return fmt.Sprintf("%.0f", v)
}

func humanDuration(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%.1fh", d.Hours())
	case d >= time.Minute:
		return fmt.Sprintf("%.0fm", d.Minutes())
	}
	return fmt.Sprintf("%.0fs", d.Seconds())
}

// edgeChart plots model minus market, in cents, at every strike.
//
// The credible band on the CDF is the wrong place to look for this. A ladder
// with a hundred quoted strikes pins the distribution down hard -- the 95% band
// comes out around 1.4c wide, which on a 0-100c axis is three pixels, on a curve
// that is already near-vertical. The information is real but invisible.
//
// The residual is the same posterior expressed on an axis where it is legible,
// and it is the quantity a person actually wants: where does the model think
// the market has mispriced a contract, and by how much. Zero is the market
// agreeing with the fit.
func edgeChart(post *Posterior) template.HTML {
	const w, h = 740.0, 150.0
	const padL, padR, padT, padB = 40.0, 12.0, 14.0, 26.0

	if post == nil || !post.OK || len(post.Edges) < 2 {
		return ""
	}

	lo, hi := 0.0, 0.0
	minK, maxK := post.Edges[0].Strike, post.Edges[0].Strike
	for _, e := range post.Edges {
		lo = math.Min(lo, e.EdgeCents)
		hi = math.Max(hi, e.EdgeCents)
		minK = math.Min(minK, e.Strike)
		maxK = math.Max(maxK, e.Strike)
	}
	// Keep zero centred and never let a flat day inflate noise into drama.
	span := math.Max(math.Max(math.Abs(lo), math.Abs(hi)), 1.0) * 1.15

	x := func(v float64) float64 { return scale(v, minK, maxK, padL, w-padR) }
	y := func(v float64) float64 { return scale(v, -span, span, h-padB, padT) }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg id="edges" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %g %g" width="100%%" role="img" aria-label="Model minus market, in cents, by strike">`, w, h)

	for _, c := range []float64{-span, 0, span} {
		stroke := "#8883"
		if c == 0 {
			stroke = "#8886"
		}
		fmt.Fprintf(&b, `<line x1="%g" y1="%.1f" x2="%g" y2="%.1f" stroke="%s"/>`, padL, y(c), w-padR, y(c), stroke)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" font-size="10" fill="#888">%+.1f¢</text>`, padL-5, y(c)+3, c)
	}

	barW := math.Max((w-padL-padR)/float64(len(post.Edges))*0.7, 1.2)
	for _, e := range post.Edges {
		top, bottom := y(e.EdgeCents), y(0)
		if top > bottom {
			top, bottom = bottom, top
		}
		// Colour by direction, opacity by confidence: a 2c edge the posterior is
		// unsure about should not shout louder than a 1c edge it is sure of.
		fill := "#ef4444"
		conf := 1 - e.ProbMarketTooLow
		if e.EdgeCents > 0 {
			fill, conf = "#22c55e", e.ProbMarketTooLow
		}
		fmt.Fprintf(&b, `<rect class="lvl" id="%s" x="%.1f" y="%.1f" width="%.2f" height="%.1f" fill="%s" fill-opacity="%.2f" rx="1"><title>%s: market %.1f¢, model %.1f¢, edge %+.2f¢ (P=%.2f)</title></rect>`,
			elemID("edge", e.Ticker), x(e.Strike)-barW/2, top, barW, math.Max(bottom-top, 0.6), fill, 0.35+0.65*conf,
			e.Ticker, e.Market*100, e.Model*100, e.EdgeCents, conf)
	}

	for _, s := range []float64{minK, (minK + maxK) / 2, maxK} {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" font-size="10" fill="#888">%s</text>`,
			x(s), h-padB+16, humanStrike(s))
	}
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" font-size="10" fill="#888">green: model above market &middot; opacity = posterior confidence</text>`, w-padR, 10.0)

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}
