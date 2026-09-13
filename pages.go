package main

import (
	"bytes"
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// State is the description and latest quote for one market.
//
// The order book and price history live in the Renderer rather than here,
// because they are mutable structures owned by a single goroutine. Handing a
// handler a State that pointed at a live book would share mutable state across
// goroutines for no reason -- handlers only ever read rendered HTML.
type State struct {
	Market    Market
	Series    string
	Ticker    Ticker
	UpdatedAt time.Time
}

// liveWindow is how recently a market must have quoted to count as live.
//
// Generous, because a thin market can legitimately sit still for minutes. The
// point is not precision, it is that the answer can become false again.
const liveWindow = 10 * time.Minute

// IsLive reports whether this market has quoted recently.
//
// Derived rather than stored. It used to be a bool set on the first quote and
// never cleared, which meant a market that stopped updating still showed a
// green dot -- so a deployment serving a month-old watchlist of settled
// contracts displayed "479 markets, 479 live" and looked perfectly healthy. A
// health indicator that cannot go back to false is not one.
func (s State) IsLive() bool {
	return !s.UpdatedAt.IsZero() && time.Since(s.UpdatedAt) < liveWindow
}

// Sample is one point of price history, in YES cents.
type Sample struct {
	At    time.Time
	Price float64
}

// historyLimit caps how many samples a market keeps. Samples are appended only
// when the price actually moves, so a quiet market stores almost nothing and a
// busy one keeps roughly its last few minutes.
const historyLimit = 240

// A Page is a rendered resource: the current HTML for one URL, plus a channel
// that closes when a newer version exists.
//
// This is the only thing an HTTP client ever subscribes to. Quotes arrive on
// the bus, a background goroutine turns them into pages, and connections read
// pages. No connection renders anything, watches market data, or knows that
// Kalshi exists.
//
// The closed-channel swap lets a connection wait for "the next version,
// whenever it comes" without the renderer tracking who is waiting. The renderer
// never blocks, a slow client cannot apply backpressure to it, and a connection
// that falls behind simply picks up the newest version when it comes back
// around -- intermediate versions coalesce for free, because the channel
// carries a signal and the payload lives on the Page.
//
// Closing a channel nobody is waiting on is free, so a page with no readers
// costs exactly one render and nothing else.
type Page struct {
	mu   sync.Mutex
	html []byte
	next chan struct{}

	// viewers is how many streams are attached. It decides what the renderer
	// keeps warm -- not what is correct to serve, which is handled by rendering
	// cold pages on demand.
	viewers atomic.Int64
}

func newPage() *Page {
	return &Page{next: make(chan struct{})}
}

// Set publishes a new version, reporting whether anything actually changed.
func (p *Page) Set(html []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	if bytes.Equal(html, p.html) {
		return false
	}
	p.html = html
	close(p.next)
	p.next = make(chan struct{})
	return true
}

// Current returns the latest HTML and a channel closing when a newer version
// is published. They must be taken together, or a version published between
// two calls would be missed.
func (p *Page) Current() ([]byte, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.html, p.next
}

func (p *Page) Open()          { p.viewers.Add(1) }
func (p *Page) Close()         { p.viewers.Add(-1) }
func (p *Page) Viewers() int64 { return p.viewers.Load() }

// Pages is the cache of rendered resources, keyed by URL path.
//
// The key set is fixed at startup from the watchlist. Get never creates: a
// request for a URL that is not a real page must not allocate anything that
// outlives it, or anyone could grow this map without bound by requesting
// nonsense.
type Pages struct {
	mu sync.RWMutex
	m  map[string]*Page
}

func NewPages() *Pages {
	return &Pages{m: make(map[string]*Page)}
}

// Get looks up a page. It never creates one.
func (ps *Pages) Get(key string) (*Page, bool) {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	p, ok := ps.m[key]
	return p, ok
}

// Add registers a page. Called once per known resource at startup.
func (ps *Pages) Add(key string) *Page {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if p, ok := ps.m[key]; ok {
		return p
	}
	p := newPage()
	ps.m[key] = p
	return p
}

// Remove drops a page. Only ever called for a market Kalshi no longer lists,
// so the "pages are never created by a request" invariant is unaffected.
func (ps *Pages) Remove(key string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	delete(ps.m, key)
}

func (ps *Pages) Len() int {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return len(ps.m)
}

const indexKey = "/"
const lakeKey = "/lake"

func marketKey(ticker string) string { return "/markets/" + ticker }
func seriesKey(series string) string { return "/series/" + series }

// Renderer owns market state and turns it into pages.
//
// Everything under mu, including the books and history, because pages are
// rendered from two places: the renderer goroutine on a tick, and an HTTP
// goroutine serving a first paint for a page nobody is streaming. Renders copy
// what they need out under the read lock and format outside it, so a slow
// template never blocks ingest.
type Renderer struct {
	logger *slog.Logger
	bus    *Bus
	pages  *Pages
	series []string

	mu     sync.RWMutex
	states map[string]State
	dirty  map[string]bool
	info   map[string]SeriesInfo

	books   map[string]*Book
	history map[string][]Sample

	// posteriors are produced out of process on a slow cadence; dirtySeries is
	// how a fit arriving between quotes still repaints its page.
	posteriors  *Posteriors
	dirtySeries map[string]bool
	dirtyPages  map[string]bool

	// lake is the sink's latest report, rendered on /lake. Nil until the sink
	// posts one; the page says so rather than showing zeros. spool is the half
	// of that page only this process can see -- the sink cannot report on a
	// spool it is failing to drain.
	lake  *LakeState
	spool *Spool

	// trimmed counts how often a book had to be pruned against the ticker.
	// Nonzero is expected; growing fast means the feed is unhealthy.
	trimmed atomic.Int64
}

// marketSnapshot is an immutable copy of everything a market page renders,
// taken under the read lock so the formatting that follows needs no lock.
type marketSnapshot struct {
	state   State
	bids    []Level
	asks    []Level
	history []Sample
	hasBook bool
}

func NewRenderer(logger *slog.Logger, bus *Bus, pages *Pages, series []string) *Renderer {
	return &Renderer{
		logger:      logger,
		bus:         bus,
		pages:       pages,
		series:      series,
		states:      make(map[string]State),
		dirty:       make(map[string]bool),
		info:        make(map[string]SeriesInfo),
		books:       make(map[string]*Book),
		history:     make(map[string][]Sample),
		posteriors:  NewPosteriors(),
		dirtySeries: make(map[string]bool),
		dirtyPages:  make(map[string]bool),
		lake:        NewLakeState(),
	}
}

// Seed installs market descriptions and registers a page per resource,
// returning how many markets were new.
//
// The page set is still driven entirely by what Kalshi reports, never by a
// request -- that is the invariant that keeps arbitrary URLs from allocating
// cache entries. It is simply no longer fixed at startup, because a watchlist
// that never changes goes stale within a day.
func (r *Renderer) Seed(info SeriesInfo, markets []Market) int {
	series := info.Ticker
	added := 0

	r.mu.Lock()
	r.info[series] = info
	for _, m := range markets {
		if existing, ok := r.states[m.Ticker]; ok {
			// Keep the quote we already have; only the description is refreshed.
			existing.Market = m
			r.states[m.Ticker] = existing
			continue
		}
		r.states[m.Ticker] = State{Market: m, Series: series}
		r.dirty[m.Ticker] = true
		added++
	}
	r.mu.Unlock()

	r.pages.Add(indexKey)
	r.pages.Add(lakeKey)
	r.pages.Add(seriesKey(series))
	for _, m := range markets {
		r.pages.Add(marketKey(m.Ticker))
	}
	return added
}

// Retire drops every market absent from keep, along with its page, book and
// history. Returns how many went.
//
// Without this the process leaks: a daily series turns over completely every
// day, so a long-running pod would accumulate pages, order books and price
// history for every contract that ever expired.
func (r *Renderer) Retire(keep map[string]bool) int {
	r.mu.Lock()
	var gone []string
	for ticker := range r.states {
		if !keep[ticker] {
			gone = append(gone, ticker)
		}
	}
	for _, ticker := range gone {
		delete(r.states, ticker)
		delete(r.dirty, ticker)
		delete(r.books, ticker)
		delete(r.history, ticker)
	}
	r.mu.Unlock()

	for _, ticker := range gone {
		r.pages.Remove(marketKey(ticker))
	}
	return len(gone)
}

// Run drains events and renders pages on two separate goroutines.
//
// They were one goroutine selecting over both, which is simpler and wrong: a
// render pass takes tens of milliseconds, and events queue behind it. Overflow
// drops order book deltas, and because deltas are cumulative a single lost
// removal leaves a phantom price level in the book forever -- which showed up
// as a market quoting a 69c bid against a 54c ask. Quotes tolerate being
// dropped; books do not, so draining must not wait on drawing.
func (r *Renderer) Run(ctx context.Context, every time.Duration) {
	events, unsubscribe := r.bus.Subscribe(4096)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer unsubscribe()
		for {
			select {
			case <-ctx.Done():
				return
			case e := <-events:
				r.apply(e)
			}
		}
	}()

	go func() {
		defer wg.Done()
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.tick()
			}
		}
	}()

	wg.Wait()
}

// apply folds one event into state, marking its market dirty, which is what
// schedules the affected pages for the next render.
func (r *Renderer) apply(e Event) {
	ticker := e.Market()

	r.mu.RLock()
	_, known := r.states[ticker]
	r.mu.RUnlock()
	if !known {
		return // outside the watchlist; nothing renders it
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	switch v := e.(type) {
	case Ticker:
		r.applyQuote(v)
		r.reconcile(v)
	case BookSnapshot:
		book := NewBook()
		book.Reset(v)
		r.books[ticker] = book
	case BookDelta:
		// A delta with no book to apply to means the snapshot was dropped.
		// Skipping is right: the next snapshot resyncs, and a delta applied to
		// an empty book would invent liquidity that is not there.
		if book, ok := r.books[ticker]; ok {
			book.Apply(v)
		}
	}

	r.dirty[ticker] = true
}

// applyQuote must be called with mu held.
func (r *Renderer) applyQuote(q Ticker) {
	st := r.states[q.MarketTicker]
	st.Ticker = q
	st.UpdatedAt = time.Now()
	r.states[q.MarketTicker] = st

	// Record history only when the price moves. A market quoted constantly but
	// sitting still stores one point, not thousands.
	price, ok := impliedPrice(q)
	if !ok {
		return
	}
	h := r.history[q.MarketTicker]
	if n := len(h); n > 0 && h[n-1].Price == price {
		return
	}
	h = append(h, Sample{At: time.Now(), Price: price})
	if len(h) > historyLimit {
		h = h[len(h)-historyLimit:]
	}
	r.history[q.MarketTicker] = h
}

// reconcile prunes a drifted book against the touch the ticker channel just
// reported. Quotes arrive about once a second per market, so a phantom level
// survives at most that long.
func (r *Renderer) reconcile(q Ticker) {
	book, ok := r.books[q.MarketTicker]
	if !ok {
		return
	}
	bid, ask := parseFloat(q.YesBid)*100, parseFloat(q.YesAsk)*100
	if bid <= 0 && ask <= 0 {
		return
	}
	if book.Trim(bid, ask) {
		r.trimmed.Add(1)
	}
}

// snapshot copies everything one market page needs, under the read lock.
func (r *Renderer) snapshot(ticker string) (marketSnapshot, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	st, ok := r.states[ticker]
	if !ok {
		return marketSnapshot{}, false
	}

	snap := marketSnapshot{state: st}
	if h := r.history[ticker]; len(h) > 0 {
		snap.history = append([]Sample(nil), h...)
	}
	if book, ok := r.books[ticker]; ok {
		// Bids and Asks already build fresh slices, so these are copies.
		snap.bids, snap.asks, snap.hasBook = book.Bids(), book.Asks(), true
	}
	return snap, true
}

// MarkDirty schedules one page for the next render. Used by things that change
// a page without a market moving -- a lake report, for instance.
func (r *Renderer) MarkDirty(key string) {
	r.mu.Lock()
	r.dirtyPages[key] = true
	r.mu.Unlock()
}

// PutPosterior stores a fit and schedules its series page for a repaint.
func (r *Renderer) PutPosterior(p *Posterior) {
	r.posteriors.Put(p)
	r.mu.Lock()
	r.dirtySeries[p.Series] = true
	r.mu.Unlock()
}

func (r *Renderer) posterior(series string) (*Posterior, bool) {
	return r.posteriors.Get(series)
}

// tick re-renders the pages whose data actually changed.
//
// Who is *reading* a page is deliberately not part of this decision. Rendering
// by change instead of by audience means a page is stale only when its data has
// not moved, which is not stale at all -- and it needs no viewer refcount, no
// eviction policy, and no on-demand page creation.
func (r *Renderer) tick() {
	r.mu.Lock()
	dirty := r.dirty
	r.dirty = make(map[string]bool, len(dirty))
	dirtySeries := r.dirtySeries
	r.dirtySeries = make(map[string]bool, len(dirtySeries))
	dirtyPages := r.dirtyPages
	r.dirtyPages = make(map[string]bool, len(dirtyPages))
	r.mu.Unlock()

	for key := range dirtyPages {
		r.render(key)
	}

	if len(dirty) == 0 && len(dirtySeries) == 0 {
		return // nothing moved; every page is already correct
	}

	// A market dirties its own page and its series page; the index aggregates
	// everything, so any change at all redraws it.
	//
	// Only pages someone is streaming are re-rendered here. That is a change
	// from rendering everything that moved, forced by measurement: at 511
	// markets a market page costs ~56us (two SVGs) and a series page ~790us, so
	// redrawing every dirty page burned 25% of a core to keep 500 pages nobody
	// had open up to date. Serving a *stale* page is still not allowed -- a
	// cold page is rendered on demand in HTML() instead, which is where the
	// earlier viewer-tracking design went wrong.
	//
	// The index is always rendered: it is the entry point, it aggregates every
	// series, and at ~72us it is the cheapest page on the site.
	series := dirtySeries
	for ticker := range dirty {
		if page, ok := r.pages.Get(marketKey(ticker)); ok && page.Viewers() > 0 {
			r.render(marketKey(ticker))
		}
		if st, ok := r.state(ticker); ok {
			series[st.Series] = true
		}
	}
	for s := range series {
		if page, ok := r.pages.Get(seriesKey(s)); ok && page.Viewers() > 0 {
			r.render(seriesKey(s))
		}
	}
	r.render(indexKey)
}

func (r *Renderer) render(key string) {
	page, ok := r.pages.Get(key)
	if !ok {
		return
	}
	html, err := r.renderKey(key)
	if err != nil {
		r.logger.Error("render page", "key", key, "error", err)
		return
	}
	if html != nil {
		page.Set(html)
	}
}

func (r *Renderer) renderKey(key string) ([]byte, error) {
	switch {
	case key == indexKey:
		html, err := render("index", r.indexView())
		return []byte(html), err

	case key == lakeKey:
		html, err := render("lake", r.lakeView())
		return []byte(html), err

	case strings.HasPrefix(key, "/series/"):
		html, err := render("series", r.seriesView(strings.TrimPrefix(key, "/series/")))
		return []byte(html), err

	default:
		view, ok := r.marketView(strings.TrimPrefix(key, "/markets/"))
		if !ok {
			return nil, nil
		}
		html, err := render("market", view)
		return []byte(html), err
	}
}

// HTML returns a page for a first paint.
//
// A page with viewers is kept current by the renderer, so the cache is fresh
// and this is a plain read. A page with none may hold whatever it looked like
// when its last reader left, so it is rendered now rather than served stale.
// That render costs tens of microseconds and happens once per arrival.
func (r *Renderer) HTML(key string) ([]byte, bool) {
	page, ok := r.pages.Get(key)
	if !ok {
		return nil, false
	}

	if page.Viewers() > 0 {
		if html, _ := page.Current(); html != nil {
			return html, true
		}
	}

	html, err := r.renderKey(key)
	if err != nil {
		r.logger.Error("render page", "key", key, "error", err)
		return nil, false
	}
	if html == nil {
		return nil, false
	}
	page.Set(html)
	return html, true
}

func (r *Renderer) state(ticker string) (State, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	st, ok := r.states[ticker]
	return st, ok
}

func (r *Renderer) seriesInfo(series string) SeriesInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if info, ok := r.info[series]; ok {
		return info
	}
	return SeriesInfo{Ticker: series, Title: series}
}

// inSeries returns one series' markets in ticker order, so an unchanged market
// renders byte-identically and the page can be skipped.
func (r *Renderer) inSeries(series string) []State {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]State, 0, 64)
	for _, st := range r.states {
		if st.Series == series {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Market.Ticker < out[j].Market.Ticker
	})
	return out
}
