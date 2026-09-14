package main

import (
	"fmt"
	"sort"
	"strings"
)

// nestExample explains series/event/market using the series actually on screen.
//
// The three levels are the thing newcomers to Kalshi get wrong, and a worked
// example is the fastest way through it -- but only if the example is the
// thing they are already looking at. A hard-coded Bitcoin ladder on a baseball
// page asks the reader to do the mapping themselves, which is the work the
// explainer was supposed to save them.
type nestExample struct {
	Series     string
	SeriesNote string
	Event      string
	EventNote  string
	Market     string
	MarketNote string
	Shape      string
}

// nestFor builds the example from live state for one series.
//
// It picks the busiest market rather than the first, so the example is a
// contract with real quotes behind it rather than a dormant strike.
func nestFor(info SeriesInfo, states []State) (nestExample, bool) {
	if len(states) == 0 {
		return nestExample{}, false
	}

	busiest := states[0]
	events := make(map[string]bool, len(states))
	for _, st := range states {
		events[st.Market.EventTicker] = true
		if parseFloat(st.Ticker.Volume) > parseFloat(busiest.Ticker.Volume) {
			busiest = st
		}
	}

	title := info.Title
	if title == "" {
		title = info.Ticker
	}

	ex := nestExample{
		Series:     info.Ticker,
		SeriesNote: fmt.Sprintf("the recurring question — %q. Has a title and a category, never settles.", title),
		Event:      busiest.Market.EventTicker,
		Market:     busiest.Market.Ticker,
	}

	// Show the market ticker as the suffix the event does not already carry,
	// so the nesting is visible rather than repeated three times.
	if ex.Event != "" && strings.HasPrefix(ex.Market, ex.Event) {
		ex.Market = "…" + strings.TrimPrefix(ex.Market, ex.Event)
	}

	if c := closeTime(busiest.Market.CloseTime); c != "--" {
		ex.EventNote = "one occurrence of it: a single expiration, this one closing " + c + "."
	} else {
		ex.EventNote = "one occurrence of it: a single expiration."
	}

	outcome := busiest.Market.YesSubTitle
	if outcome == "" {
		outcome = busiest.Market.Ticker
	}
	ex.MarketNote = fmt.Sprintf(
		"one binary contract inside that event — %q. Only markets have a bid, an ask, a book and a settlement.",
		outcome)

	ex.Shape = shapeNote(info.Ticker, len(events), len(states))
	return ex, true
}

// shapeNote describes how this series is actually shaped, from what is tracked.
//
// The shape is the part that varies and the part that breaks assumptions: a
// crypto event is one long strike ladder, while a baseball series is hundreds
// of events of two markets each.
func shapeNote(series string, events, markets int) string {
	if events == 0 {
		return ""
	}
	per := float64(markets) / float64(events)
	switch {
	case events == 1:
		return fmt.Sprintf("%s is tracking a single event of %d markets — one outcome per market.",
			series, markets)
	case per >= 8:
		return fmt.Sprintf("%s is tracking %d events averaging %.0f markets each: a strike ladder per expiration.",
			series, events, per)
	default:
		return fmt.Sprintf("%s is tracking %d events of about %.0f markets each — many occurrences, few outcomes apiece.",
			series, events, per)
	}
}

// nestForIndex explains the hierarchy using whichever tracked series is
// busiest, so the front page leads with something that is actually moving.
func nestForIndex(r *Renderer) (nestExample, bool) {
	names := append([]string(nil), r.series...)
	sort.Strings(names)

	var best nestExample
	var bestVol float64
	var found bool
	for _, name := range names {
		states := r.inSeries(name)
		if len(states) == 0 {
			continue
		}
		var dollars float64
		for _, st := range states {
			dollars += float64(st.Ticker.DollarVolume)
		}
		if ex, ok := nestFor(r.seriesInfo(name), states); ok && (!found || dollars > bestVol) {
			best, bestVol, found = ex, dollars, true
		}
	}
	return best, found
}
