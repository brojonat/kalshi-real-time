package main

import "sort"

// Book is one market's resting liquidity, expressed entirely in YES-side cents.
//
// Kalshi publishes two independent bid stacks, one per side, because a binary
// market has no natural "ask": an order to sell YES at 60c is indistinguishable
// from an order to buy NO at 40c, and the exchange stores the latter. Rendering
// the raw feed would show two unrelated ladders. Reflecting the NO stack through
// 100 - p turns it into the YES ask side, which is the book a trader pictures.
type Book struct {
	yes map[int]float64 // cents -> contracts resting as YES bids
	no  map[int]float64 // cents -> contracts resting as NO bids
}

func NewBook() *Book {
	return &Book{yes: map[int]float64{}, no: map[int]float64{}}
}

// Level is one price rung, in YES cents.
type Level struct {
	Price float64
	Size  float64
}

func (b *Book) side(s string) map[int]float64 {
	if s == "no" {
		return b.no
	}
	return b.yes
}

// Reset replaces the whole book from a snapshot.
func (b *Book) Reset(snap BookSnapshot) {
	b.yes = levelsToMap(snap.YesLevels)
	b.no = levelsToMap(snap.NoLevels)
}

// Apply folds in a single delta. Sizes are cumulative, so a delta that drives a
// level to zero removes it rather than leaving an empty rung behind.
func (b *Book) Apply(d BookDelta) {
	cents := toCents(d.Price)
	m := b.side(d.Side)

	m[cents] += parseFloat(d.Delta)
	if m[cents] <= 0 {
		delete(m, cents)
	}
}

// Bids returns YES bids, best (highest) price first.
func (b *Book) Bids() []Level {
	out := make([]Level, 0, len(b.yes))
	for cents, size := range b.yes {
		out = append(out, Level{Price: float64(cents), Size: size})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Price > out[j].Price })
	return out
}

// Asks returns YES asks, best (lowest) price first, reflected from the NO book.
func (b *Book) Asks() []Level {
	out := make([]Level, 0, len(b.no))
	for cents, size := range b.no {
		out = append(out, Level{Price: float64(100 - cents), Size: size})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Price < out[j].Price })
	return out
}

// Spread returns the best bid, best ask, and whether both sides exist.
//
// This describes the *book*, which drifts. The number shown to a user comes
// from the ticker channel instead; this exists so the book can be checked
// against that truth.
func (b *Book) Spread() (bid, ask float64, ok bool) {
	bids, asks := b.Bids(), b.Asks()
	if len(bids) == 0 || len(asks) == 0 {
		return 0, 0, false
	}
	return bids[0].Price, asks[0].Price, true
}

// Trim drops levels that cannot exist given the exchange's own best bid and
// offer, and reports whether it had to.
//
// Delta-maintained books drift. Measured against the REST orderbook over 7857
// deltas -- with no queue or drop in the path -- two books in twenty had
// accumulated phantom levels, quoting an 87c bid against a 70c ask when the
// truth was 87/88. Removals go missing; the errors are cumulative and never
// heal on their own.
//
// The ticker channel carries the authoritative touch, so anything resting
// through it is known stale. Dropping those levels is not cosmetic smoothing:
// a bid above the best offer would already have traded, so it is not there.
func (b *Book) Trim(bestBid, bestAsk float64) (trimmed bool) {
	for cents := range b.yes {
		if bestAsk > 0 && float64(cents) > bestBid {
			delete(b.yes, cents)
			trimmed = true
		}
	}
	for cents := range b.no {
		if ask := float64(100 - cents); bestBid > 0 && ask < bestAsk {
			delete(b.no, cents)
			trimmed = true
		}
	}
	return trimmed
}

// Depth totals the contracts resting on each side.
func (b *Book) Depth() (bidSize, askSize float64) {
	for _, s := range b.yes {
		bidSize += s
	}
	for _, s := range b.no {
		askSize += s
	}
	return bidSize, askSize
}

func levelsToMap(levels [][2]string) map[int]float64 {
	m := make(map[int]float64, len(levels))
	for _, l := range levels {
		if size := parseFloat(l[1]); size > 0 {
			m[toCents(l[0])] += size
		}
	}
	return m
}

// toCents converts Kalshi's decimal-dollar strings to whole cents. Rounding
// rather than truncating matters: 0.9900 parses to 98.99999... in float64, and
// truncation would file it under 98c.
func toCents(dollars string) int {
	return int(parseFloat(dollars)*100 + 0.5)
}
