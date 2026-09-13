package main

import (
	"fmt"
	"html/template"
	"sort"
	"strconv"
	"strings"
)

// The chart is the market's implied CDF: for each strike, the price of "settles
// at or above this strike" is the market's probability of that outcome. Plotted
// against strike it reads as a falling curve, one per expiration.
//
// This is generated as SVG in Go rather than handed to D3. D3's value here
// would be its scales and shape generators, which is what scale() and the path
// building below are -- about sixty lines, against the cost of embedding a
// JavaScript runtime to render on the server.

const (
	chartW, chartH = 740.0, 300.0
	padL, padR     = 44.0, 16.0
	padB           = 34.0

	// The legend sits above the plot, and its height depends on how many lines
	// the entries wrap onto -- full ISO 8601 close times are long enough that
	// three expirations no longer fit on one.
	legendLineH  = 14.0
	legendGap    = 18.0
	legendCharW  = 6.6 // monospace, at font-size 11
	legendMarker = 9.0
)

// seriesColors are assigned per expiration, in the order expirations appear.
var seriesColors = []string{"#22c55e", "#38bdf8", "#f59e0b", "#a78bfa"}

type point struct {
	strike float64
	price  float64 // cents, 0-100
	ticker string
}

type chartSeries struct {
	label  string
	color  string
	points []point
}

// strikeOf pulls the numeric strike out of a Kalshi ticker.
//
// "KXBTCD-26AUG1117-T63499.99" -> 63499.99. The trailing segment carries a
// type prefix (T for threshold, B for between), so the leading letters are
// stripped before parsing. Anything that does not parse is left off the chart
// rather than plotted at zero.
func strikeOf(ticker string) (float64, bool) {
	idx := strings.LastIndex(ticker, "-")
	if idx < 0 || idx == len(ticker)-1 {
		return 0, false
	}
	seg := strings.TrimLeft(ticker[idx+1:], "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	v, err := strconv.ParseFloat(seg, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func buildSeries(states []State) []chartSeries {
	byExpiry := map[string][]point{}
	for _, st := range states {
		if !st.IsLive() {
			continue
		}
		strike, ok := strikeOf(st.Market.Ticker)
		if !ok {
			continue
		}
		price, ok := impliedPrice(st.Ticker)
		if !ok {
			continue
		}
		label := closeTime(st.Market.CloseTime)
		byExpiry[label] = append(byExpiry[label], point{strike, price, st.Market.Ticker})
	}

	labels := make([]string, 0, len(byExpiry))
	for l := range byExpiry {
		labels = append(labels, l)
	}
	sort.Strings(labels)

	series := make([]chartSeries, 0, len(labels))
	for i, l := range labels {
		pts := byExpiry[l]
		sort.Slice(pts, func(a, b int) bool { return pts[a].strike < pts[b].strike })
		series = append(series, chartSeries{
			label:  l,
			color:  seriesColors[i%len(seriesColors)],
			points: pts,
		})
	}
	return series
}

// impliedPrice is the market's probability estimate for one strike, in cents.
//
// It is the bid/ask midpoint, not the last trade. Deep in-the-money strikes are
// quoted at 99/100 but often have no recent trade, so last_price is 0 for them
// -- charting that draws a wall of certain-to-settle contracts at zero
// probability, which is exactly backwards.
//
// A market quoting neither side and never having traded carries no information,
// so it is left off the chart rather than plotted at zero.
func impliedPrice(t Ticker) (float64, bool) {
	bid, ask := parseFloat(t.YesBid)*100, parseFloat(t.YesAsk)*100
	switch {
	case bid > 0 && ask > 0:
		return (bid + ask) / 2, true
	case ask > 0: // no bid: nobody will buy, so the ask alone bounds it
		return ask / 2, true
	case bid > 0: // no ask: bounded above by 100
		return (bid + 100) / 2, true
	}

	if last := parseFloat(t.Price) * 100; last > 0 {
		return last, true
	}
	return 0, false
}

// scale maps a value from a data range onto a pixel range.
func scale(v, dmin, dmax, rmin, rmax float64) float64 {
	if dmax == dmin {
		return (rmin + rmax) / 2
	}
	return rmin + (v-dmin)/(dmax-dmin)*(rmax-rmin)
}

// seriesChart picks a shape that matches the series, and says what it drew.
//
// A Kalshi series is either a numeric ladder (many strikes on one quantity,
// where the prices form a cumulative distribution) or a set of named
// alternatives (candidates, teams). Drawing a CDF curve through named outcomes
// would interpolate between categories that have no order, so the two get
// different charts rather than one compromise.
func seriesChart(states []State, post *Posterior) (template.HTML, string) {
	strikes := 0
	for _, st := range states {
		if _, ok := strikeOf(st.Market.Ticker); ok {
			strikes++
		}
	}
	if strikes >= 5 {
		return chartSVG(states, post), "Implied probability by strike"
	}
	return outcomeChart(states), "Implied probability by outcome"
}

func chartSVG(states []State, post *Posterior) template.HTML {
	series := buildSeries(states)

	minStrike, maxStrike := 0.0, 0.0
	n := 0
	for _, s := range series {
		for _, p := range s.points {
			if n == 0 || p.strike < minStrike {
				minStrike = p.strike
			}
			if n == 0 || p.strike > maxStrike {
				maxStrike = p.strike
			}
			n++
		}
	}
	if n < 2 {
		return template.HTML(`<svg id="chart" viewBox="0 0 740 300" width="100%"></svg>`)
	}

	// Lay the legend out before anything else, because how many lines it takes
	// decides where the plot can start.
	labels := make([]string, len(series))
	for i, s := range series {
		labels[i] = "closes " + s.label
		if len(s.points) < 3 {
			labels[i] += fmt.Sprintf(" (%d)", len(s.points))
		}
	}
	legendX, legendY, legendLines := layOutLegend(labels)
	padT := 6.0 + float64(legendLines)*legendLineH

	x := func(v float64) float64 { return scale(v, minStrike, maxStrike, padL, chartW-padR) }
	y := func(v float64) float64 { return scale(v, 0, 100, chartH-padB, padT) }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg id="chart" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %g %g" width="100%%" role="img" aria-label="Implied probability by strike">`, chartW, chartH)

	// Horizontal gridlines every 25 cents.
	for _, c := range []float64{0, 25, 50, 75, 100} {
		fmt.Fprintf(&b, `<line x1="%g" y1="%.1f" x2="%g" y2="%.1f" stroke="#8883" stroke-width="1"/>`,
			padL, y(c), chartW-padR, y(c))
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" font-size="10" fill="#888">%g¢</text>`,
			padL-6, y(c)+3, c)
	}

	// The posterior band goes down first, so the market's own dots draw on top
	// of it. A fit that did not converge is not drawn at all -- see the note
	// under the chart, which says so rather than leaving a silent gap.
	if post != nil && post.OK && len(post.Curve) >= 2 {
		writeBand(&b, post, x, y)
	}

	// Strike labels at both ends and the middle.
	for _, s := range []float64{minStrike, (minStrike + maxStrike) / 2, maxStrike} {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" font-size="10" fill="#888">%s</text>`,
			x(s), chartH-padB+16, humanStrike(s))
	}

	for i, s := range series {
		// A stable id per series lets morph preserve the element across
		// frames, which is what makes the CSS transition on the points run
		// instead of restarting every repaint.
		// Only connect the dots when there are enough of them to describe a
		// curve. The watchlist takes the busiest markets across a series, so
		// coverage of any one expiration can be as thin as a single strike --
		// and a line through two distant points claims a shape the market
		// never quoted.
		if len(s.points) >= 3 {
			coords := make([]string, 0, len(s.points))
			for _, p := range s.points {
				coords = append(coords, fmt.Sprintf("%.1f,%.1f", x(p.strike), y(p.price)))
			}
			fmt.Fprintf(&b, `<polyline id="line-%d" points="%s" fill="none" stroke="%s" stroke-width="2" stroke-linejoin="round"/>`,
				i, strings.Join(coords, " "), s.color)
		}

		for _, p := range s.points {
			fmt.Fprintf(&b, `<circle id="%s" class="pt" cx="%.1f" cy="%.1f" r="3.5" fill="%s"><title>%s: %.0f¢</title></circle>`,
				elemID("pt", p.ticker), x(p.strike), y(p.price), s.color, p.ticker, p.price)
		}

		// Legend, at the position worked out before the plot was scaled.
		fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="3.5" fill="%s"/>`, legendX[i], legendY[i]-4, s.color)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="11" fill="#888">%s</text>`,
			legendX[i]+legendMarker, legendY[i], labels[i])
	}

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// elemID builds a DOM id that identifies what an element represents.
//
// Every transitioned element needs one. Datastar morphs each frame into the
// live DOM, and without an id it matches children by position -- so when the
// set changes shape, an element inherits a neighbour's data and the CSS
// transition animates the swap as if it were real movement. Keying on the
// ticker means a bar that vanished is removed rather than handed to someone
// else, and a bar that merely changed size transitions only its size.
//
// Tickers carry dots (KXBTCD-26SEP1319-T76599.99); anything outside the safe
// set becomes an underscore so the id needs no escaping wherever it is read.
func elemID(prefix, key string) string {
	var b strings.Builder
	b.Grow(len(prefix) + 1 + len(key))
	b.WriteString(prefix)
	b.WriteByte('-')
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// layOutLegend places each entry left to right, wrapping to a new line rather
// than letting entries overlap.
//
// The stride used to be a flat 150px per entry, which was fine while a label
// read "closes Mon 15:04" and collided the moment close times became full ISO
// 8601 instants. Monospace makes the width of a label arithmetic rather than a
// guess.
func layOutLegend(labels []string) (xs, ys []float64, lines int) {
	xs = make([]float64, len(labels))
	ys = make([]float64, len(labels))

	right := chartW - padR
	cx, line := padL+8, 0
	for i, label := range labels {
		w := legendMarker + float64(len(label))*legendCharW
		if i > 0 && cx+w > right {
			cx, line = padL+8, line+1
		}
		xs[i], ys[i] = cx, float64(line)*legendLineH+12
		cx += w + legendGap
	}
	return xs, ys, line + 1
}

// writeBand draws the 95% credible region and the posterior mean.
//
// The band is the point of the whole exercise: the market quotes a step
// function of independently-priced contracts, and this is the range of smooth
// distributions consistent with all of them at once. Where the band is narrow
// the ladder agrees with itself; where it is wide, it does not.
func writeBand(b *strings.Builder, post *Posterior, x, y func(float64) float64) {
	curve := post.Curve

	// Upper edge left-to-right, then lower edge right-to-left: one closed
	// polygon rather than two lines and a fill rule.
	pts := make([]string, 0, len(curve)*2)
	for _, c := range curve {
		pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(c.Strike), y(c.Hi*100)))
	}
	for i := len(curve) - 1; i >= 0; i-- {
		pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(curve[i].Strike), y(curve[i].Lo*100)))
	}
	fmt.Fprintf(b, `<polygon id="band" points="%s" fill="#a78bfa33" stroke="none"/>`,
		strings.Join(pts, " "))

	mean := make([]string, 0, len(curve))
	for _, c := range curve {
		mean = append(mean, fmt.Sprintf("%.1f,%.1f", x(c.Strike), y(c.Mean*100)))
	}
	fmt.Fprintf(b, `<polyline id="band-mean" points="%s" fill="none" stroke="#a78bfa" stroke-width="1.5" stroke-dasharray="4 3"/>`,
		strings.Join(mean, " "))
}

func humanStrike(v float64) string {
	s := strconv.FormatFloat(v, 'f', 0, 64)
	// Thousands separators, inserted from the right.
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return "$" + string(out)
}
