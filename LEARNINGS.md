# Learnings

Hard-won knowledge. What happened, why it was surprising, how to avoid it.

## The Kalshi WebSocket signing path differs from REST

**What happened.** Signed REST calls worked (`/portfolio/balance` → 200) while
the WebSocket handshake returned 401 with the same key.

**Why it was surprising.** The failure is identical to a bad key or wrong
environment, so it points at credentials rather than at the string being
signed. REST paths are `/trade-api/v2/...`, and the natural assumption is that
the WS path is `/trade-api/v2/ws/v2`. It is not — it is `/trade-api/ws/v2`,
with no `v2` after `trade-api`.

**How to avoid it.** Sign the path exactly as it appears in the URL after the
host, minus the query string. When a 401 appears, print the signed string
before blaming the key.

## Demo and production keys look identical and are not interchangeable

**What happened.** A prod key against the demo REST host returned
`{"code":"authentication_error","details":"NOT_FOUND"}`.

**Why it was surprising.** `NOT_FOUND` reads like a missing endpoint, not a
key scoped to the wrong environment. Nothing about the key material says which
environment it belongs to.

**How to avoid it.** Test both hosts when a key's environment is unknown; the
one that returns 200 is the answer. Takes seconds and is unambiguous.

## Kalshi's unfiltered market list is 100% generated combo markets

**What happened.** Paginating `/markets?status=open` for 6000 markets and
sorting by volume produced nothing but `KXMVE*` multivariate combos — no
Bitcoin, no elections, none of the markets a person would want to see.

**Why it was surprising.** It looks like the API is returning the whole
exchange, and sorting by volume looks like it should surface the interesting
ones. It never does, because the combos vastly outnumber real markets and
pagination never reaches past them.

**How to avoid it.** Always pass `series_ticker`. Treat the unfiltered feed as
unusable for display.

## Dots in Kalshi tickers collide with NATS subject syntax

Kept for whenever a broker comes back; there is no NATS in the tree today.

**What happened.** Strike tickers look like `KXBTCD-26AUG1113-T74299.99`. A
dot is the NATS subject separator, so using one raw as a KV key splits it into
two subject tokens and breaks exact-match watches.

**Why it was surprising.** `Put` and `Get` both appear to work, since they
round-trip the same mangled key. Only `Watch` on that key misbehaves, so the
symptom is "the page never updates" rather than an error.

**How to avoid it.** Replace `.` with `_` before using a ticker as a subject or
key. Note that Go map keys and URL paths have no such problem, which is part of
why the broker came out.

## The ticker channel is a firehose unless you name your markets

**What happened.** Subscribing to `ticker` with no market filter delivered
~530 messages/second across ~3947 markets.

**Why it was surprising.** Any *individual* market ticks at most ~1/second, so
the per-market rate suggests the whole channel is cheap. It is three orders of
magnitude more.

**How to avoid it.** Pass `market_tickers` in the subscribe command. Kalshi
filters server-side, so this is one field rather than a client-side filter
layer — and it keeps state at a few hundred markets instead of four thousand.

## A Kalshi series spans multiple expirations, so strikes repeat

**What happened.** The index rendered "$63,500 or above" twice, and the strike
ladder appeared to reset partway down the table.

**Why it was surprising.** It looks like a duplicate-key or sorting bug. It is
neither: `KXBTCD` is a *series*, and the watchlist takes the busiest markets
across it, which spans several daily expirations (10:00 and 14:00 here). Two
contracts genuinely share a strike and differ only in close time, and
`yes_sub_title` — the natural row label — omits that.

**How to avoid it.** Never label a Kalshi market by strike alone. The index
carries a Closes column for exactly this. If you want a single ladder, scope
to one event ticker rather than a series.

## Last-trade price makes deep in-the-money markets look worthless

**What happened.** The implied-probability chart drew a wall of contracts at 0c
across every strike well below spot — exactly the ones nearly certain to settle
yes, which should sit near 100c.

**Why it was surprising.** The data was not wrong. `price_dollars` is the last
*traded* price, and deep in-the-money strikes are quoted 99/100 but rarely
trade, so their last price is legitimately 0. Reading it as a probability
inverts the meaning of the most predictable contracts on the board.

**How to avoid it.** Use the bid/ask midpoint for anything probability-shaped;
last trade is for a "Last" column and nothing else. `impliedPrice()` in
chart.go does this, and omits markets quoting neither side rather than plotting
them at zero.

## A cache that creates entries on read is a memory leak with a URL

**What happened.** `Pages.Get(key)` created a `Page` when the key was missing,
which read naturally at every call site. A request for `/markets/<nonsense>`
therefore allocated a permanent cache entry before returning 404. A thousand
junk requests left a thousand cached pages.

**Why it was surprising.** Every individual call site looked right, and the
handler *did* return 404 — the bug is invisible in the response. It only shows
up as memory that never comes back, and the trigger is any unauthenticated
request to a made-up URL.

**How to avoid it.** Lookup and creation are different operations; make the
type say so. `Get` now returns `(*Page, bool)` and never creates, `Add` creates
and is only called at startup from the watchlist. The set of valid URLs is
known before the server accepts a request, which is the real invariant.
`TestUnknownMarketDoesNotGrowTheCache` pins it.

## Render by what changed, not by who is watching

**What happened.** Re-rendering only pages with a live viewer seemed obviously
right — why draw something nobody is looking at? It needed a viewer refcount, it
served stale HTML to the next visitor of an abandoned page, and it was the
reason the page set grew on demand.

**Why it was surprising.** The optimisation was real (it *is* cheaper) but it
was optimising the wrong axis. Keying on the data instead — render a page when
its market moves — is both simpler and cheaper: 0.7% of a core versus 8.6% for
rendering everything on a timer, with no refcount and no staleness.

**How to avoid it.** Before adding bookkeeping to avoid work, price the work.
`render_test.go` took ten minutes to write and showed a market page renders in
18us, which made the whole viewer-tracking scheme obviously not worth its bugs.

## Kalshi order books have no ask side

**What happened.** The book feed sends two arrays, `yes_dollars_fp` and
`no_dollars_fp`. Rendering them as-is draws two unrelated ladders.

**Why it was surprising.** Both arrays are *bid* stacks. A binary market has no
natural ask: an order to sell YES at 60c is the same order as buying NO at 40c,
and the exchange stores the latter. There is no ask side to read.

**How to avoid it.** Reflect the NO stack through `100 - p` to get YES asks
(`book.go`). A useful check on the model: for an uncrossed book,
`max(yes) + max(no) <= 100`.

## Order books built from deltas drift, and the drift never heals

**What happened.** Market pages showed "69c bid / 54c ask -- -15c wide". A
negative spread is not a thing a market can do.

**Why it was surprising.** The first suspect was the event bus dropping
messages, since dropped deltas are cumulative and the code even carried a
comment warning about it. Instrumenting proved that wrong: zero drops. Replaying
7857 deltas in a standalone script with no queue at all *still* left 2 books in
20 crossed against the REST orderbook. Removals simply go missing, and because
deltas accumulate, a phantom level survives forever.

**How to avoid it.** Do not trust a delta-maintained book as the source of any
number a user reads. The ticker channel carries the exchange's own touch: use it
for the quoted spread, and prune book levels that rest through it -- a bid above
the best offer would already have traded. Recycle the connection periodically so
fresh snapshots replace the books wholesale. And when a bug has an obvious
culprit, measure before fixing it; the obvious culprit here was innocent.

## Profile before optimising, twice over

**What happened.** CPU went from 0.7% to 25% after adding markets and plots. The
guess was "too many pages rendering", so rendering was restricted to pages with
viewers. That took it to 14% -- and pprof then showed rendering was **3% of
samples**. The real cost was `syscall.syscall` and scheduler wakeups: TLS reads
and JSON decoding for 511 subscribed markets.

**Why it was surprising.** The render-cost theory was plausible, partially
correct, and supported by real benchmarks (a market page really had gone 18us ->
56us). It was still mostly wrong about where the time went.

**How to avoid it.** `PPROF_ADDR=localhost:6060` then
`go tool pprof -top "http://localhost:6060/debug/pprof/profile?seconds=20"`.
Twenty seconds, and no more theorising. Benchmarks price a function; only a
profile says which function the program actually spends its life in.

## A Makefile timestamp re-runs at every reference

**What happened.** The first deploy pushed `kalshi-real-time:20260811-121751`
and then told Kubernetes to pull `...121913`. ImagePullBackOff, on an image that
had just been pushed successfully.

**Why it was surprising.** The tag is defined once and used in both targets, so
it looks like a constant. `IMG_TAG ?= $(shell date ...)` is *recursively*
expanded, so `date` runs again on every expansion -- once during `docker push`,
again ninety seconds later during `kubectl apply`. Nothing in the manifest or
the push output shows the mismatch; only the two tags side by side do.

**How to avoid it.** Compute it once with `:=`
(`RESOLVED_TAG := $(shell ...)`) and let `IMG_TAG ?= $(RESOLVED_TAG)` inherit
it. Any `$(shell ...)` whose output can change between calls -- timestamps,
random values, anything reading mutable state -- must be immediately assigned.

## Wrapping http.ResponseWriter breaks SSE

**What happened.** Not hit here, because this app's only middleware is a
logger that does not wrap. Recorded because it is the standard way to break
this architecture.

**Why it is surprising.** Datastar upgrades a response with
`http.NewResponseController`, which walks `Unwrap()` looking for a flushable
writer and *panics* when it cannot find one. A wrapper that only embeds
`http.ResponseWriter` hides the underlying `http.Flusher`.

**How to avoid it.** Any middleware wrapping `http.ResponseWriter` must
implement both `Unwrap() http.ResponseWriter` and `Flush()`. Adding metrics or
gzip middleware is what usually triggers this.

## Do not set WriteTimeout on a server with SSE routes

`http.Server.WriteTimeout` severs streams mid-flight — the connection dies
after the timeout regardless of activity. Set `ReadHeaderTimeout` instead.
