# kalshi-real-time

A live Kalshi market dashboard. Server-rendered multi-page app; every page
holds one SSE connection and the server pushes HTML down it.

```bash
cp .env.example .env      # fill in KALSHI_KEY_ID
make run                  # http://localhost:8080
```

## Series, events, markets

Kalshi nests three levels, and the middle one is the one that catches people
out. Everything in this codebase is named for them, so it is worth ten seconds:

```
KXBTCD                        series  — the recurring question
KXBTCD-26SEP1120              event   — one settlement of it
KXBTCD-26SEP1120-T85999.99    market  — one binary contract: "$86,000 or above"
```

- A **series** is the *kind* of question, asked over and over: "what will
  Bitcoin's price be?" It has a title and a category and never settles.
- An **event** is one occurrence — a single expiration. `26SEP1120` closes
  2026-09-11 at 20:00. This is `event_ticker`.
- A **market** is one tradeable yes/no contract inside an event, usually a
  strike. Only markets have a bid, an ask, an order book and a settlement.

The shape varies enormously by category, which is why code that assumes one
shape breaks on another:

| series | events | markets | shape |
| --- | ---: | ---: | --- |
| `KXBTCD` | 52 | 9,024 | ~175 strikes per event — a price **ladder** |
| `KXMLBGAME` | 927 | 1,854 | 2 per event — one per **team**, one event per game |
| `KXMAYORLA` | 1 | 2 | a single event, two candidates |

`KALSHI_SERIES` subscribes at the **series** level, so a watchlist spans several
expirations at once. That is the source of more than one bug here: two markets
can carry the identical strike label and differ only in which event they belong
to, which reads as a duplicate row until a close time is shown beside it.

## Architecture

```
Kalshi WS ──> Bus ──> Renderer ──> Pages ──> HTTP clients
 (1 conn)   (quotes)  (1 goroutine)  (cache)   (read only)
```

Data flows one way and never reaches backwards. One goroutine holds the Kalshi
WebSocket and publishes quotes to the bus. A single background renderer is the
bus's only consumer: it keeps market state and turns it into rendered HTML on a
fixed cadence. Clients subscribe to **pages** — never to quotes, never to the
bus, never to market state.

A connection's entire job is: write the current version of one page, wait for
the next, repeat. It renders nothing and knows nothing about Kalshi.

Three ideas, borrowed from [the Tao of Datastar][tao]:

**Each page is a resource.** `/` is a Kalshi series, `/markets/{ticker}` is one
strike. The page cache is keyed by URL path, so "the resource" and "the cache
entry" are the same thing. Navigation is plain anchor tags — no client router,
no history juggling.

**One long-lived read, no writes.** Each page opens exactly one stream
(`data-init="@get('/stream')"`) that never returns. This is the read half of
CQRS; the write half is absent because the market itself is the writer.

**The backend owns all state.** Pages hold no signals. Every update re-renders
the whole `<main>` and Datastar morphs it in, touching only what differs.

### Why this shape

**Pages are re-rendered when their data changes — not on a schedule, and not
based on who is watching.** The renderer tracks which markets moved since the
last tick and redraws only those pages. Cost is proportional to market activity
rather than to watchlist size or client count, and a page is stale only when
its data has not moved, which is not stale at all.

Rendering *by audience* was an earlier design and a worse one: it needed a
viewer refcount, it left abandoned pages holding stale HTML for the next
visitor, and it grew the page set on demand — which let arbitrary URLs allocate
cache entries. Rendering *by change* needs none of that.

**Two browsers on the same page read the same bytes.** Rendering happens once
per page per tick no matter how many are connected.

**Identical renders are dropped.** Even among changed markets, a quote that
does not move a rendered value produces byte-identical HTML, which is never
published.

**Order books are reconciled against the ticker, never trusted alone.** A book
maintained from deltas drifts — measured against the REST orderbook over 7,857
deltas with no queue in the path, 2 books in 20 had accumulated phantom levels.
The quote feed carries the exchange's own best bid and offer, so anything
resting through it is known stale and gets pruned. The connection is also
recycled every 15 minutes, which replaces every book with a fresh snapshot.

**Compression is per-connection, deliberately.** Each socket keeps its own
Brotli context, and that history is exactly what makes the ratio good: frame N
is nearly identical to frame N-1 *on that socket*, so Brotli emits only the
difference with no diffing logic of ours. Measured on live data with 150
markets: the index costs **421 B/frame, 449 B/s** per client and a market page
**49 B/frame, 46 B/s**, against ~7.5 KB/frame uncompressed — roughly 50:1.

The whole process — one WebSocket, 150 markets, 151 live pages — runs at
**0.7% of one core and 15 MB**.

### There is no message broker

An earlier version ran embedded NATS with a JetStream KV bucket between ingest
and rendering. Once clients stopped touching market data, it was serialising
JSON to move values between two goroutines in one process, so it came out: a
`map` and a channel do the same job. That removed 12 transitive dependencies.

NATS earns its place when the bus has to cross a process boundary — multiple
replicas each holding connections, sharing one ingest. The seam is `Bus`: give
it a NATS-backed implementation and nothing downstream changes.

## The Bayesian sidecar

```
server  --writes-->  /workdir/in/<job>.json
worker  --fits---->  PyMC, ~3.4s of sampling
worker  --POST---->  /api/posterior      (X-Worker-Token)
server  --renders->  band + residuals, pushed down the same SSE stream
```

A ladder quotes P(settle ≥ k) at many strikes, priced independently by
different people. Fitting one latent distribution to the whole ladder gives a
coherent curve, a credible band, and a per-contract statement of where the
model disagrees with the market.

**It has to be out of process.** Sampling takes seconds against a 100ms render
tick and roughly one quote per market per second — three orders of magnitude
apart. Nothing about that changes with a different language.

**The worker holds no credentials.** Everything it needs arrives in the job
file; it cannot reach Kalshi and does not know the exchange exists. The
interface is a directory and one authenticated endpoint —
[`worker/CONTRACT.md`](worker/CONTRACT.md).

**A fit that did not converge is not drawn.** The worker reports `ok` from its
own r̂, divergence and ESS checks, and the page says the model did not converge
rather than showing a confident wrong curve.

Run it locally:

```bash
WORKER_TOKEN=devtoken make run      # server writes jobs
make worker-run                     # worker fits and posts back
```

In production it is a sidecar in the same pod, sharing an `emptyDir` and
posting to `localhost`. A watcher rather than a CronJob: PyTensor compiles the
model on first use (~19s) and that amortises across a process lifetime but
would be paid on every run of a Job.

## Routes

| Route                          | Job                                     |
| ------------------------------ | --------------------------------------- |
| `GET /`                        | Every tracked series, ranked            |
| `GET /series/{series}`         | One series: chart + busiest markets     |
| `GET /markets/{ticker}`        | One market: odds history + order book   |
| `GET /lake`                    | Archive state: rows, freshness, gaps    |
| `GET /{...}/stream`            | The one long-lived read for that page   |
| `POST /api/posterior`          | Worker results in (token required)      |
| `GET /healthz`                 | Liveness                                |

Each page has exactly one stream, and the stream key is the page's own URL.

## What the plots show

**Series pages** chart implied probability, and the shape follows the series. A
numeric ladder (crypto strikes) draws a CDF — several expirations at once show
the volatility term structure, near-dated contracts stepping sharply where
far-dated ones slope. Named alternatives (candidates, teams) draw sorted bars
instead, because interpolating between categories would be meaningless.

**Market pages** carry two plots. *Odds over time* is accumulated in-process
from the quote feed, y-axis auto-zoomed to the observed range so a market that
has traded 45–51¢ all session is not a flat line. *Where the money is* plots
resting liquidity at every price level, bids against asks — the order book, not
the trade history. Sizes are square-rooted: real books are wildly uneven, and on
a linear axis one 140k-contract level flattens everything else to nothing.

## Configuration

All via environment; see `.env.example`. `KALSHI_SERIES` is a comma-separated
list and is the knob that changes what you see — the default tracks a spread of
the exchange's busiest markets across crypto, elections and sports.

Set `PPROF_ADDR=localhost:6060` to expose pprof. Guessing where the CPU went in
this program was wrong twice; the profile answered it in one run.

## Deploying

Live at <https://kalshi.brojonat.com>.

```bash
make k8s-preview   # render the manifests without applying
make deploy        # build, push, apply, wait for rollout
make k8s-status    # deployment, pods, ingress
make k8s-logs      # tail
```

Kustomize overlay in `k8s/prod`, images on Docker Hub tagged with the git hash,
traefik ingress with a cert-manager certificate.

**The Kalshi private key is never in the image.** It arrives through
`KALSHI_PRIVATE_KEY` from a secret generated out of `.env.prod`, which is
gitignored. Because a PEM is multi-line and env files are not, the value is
base64; the app accepts either form. Rotating it means editing `.env.prod` and
running `make deploy` (or `make k8s-restart`, since the secret name is stable).

**One replica, deliberately.** All state is in memory and each replica would
open its own Kalshi WebSocket for the same markets. Scaling out means putting
the bus on a broker first.

## Kalshi API notes

- **REST market reads work unauthenticated; the WebSocket does not.** The WS
  handshake 401s without signed headers on both prod and demo.
- **The WS signing path is `/trade-api/ws/v2`** — no `/v2` after `trade-api`,
  unlike every REST path. Getting this wrong yields a 401 indistinguishable
  from a bad key.
- **Demo and production keys are not interchangeable.** A prod key against
  demo returns `authentication_error / NOT_FOUND`.
- **Unfiltered `/markets` is useless for a dashboard.** The first 6000 open
  markets are all generated multivariate combos (`KXMVE*`). Filter by
  `series_ticker`.

`./smoke_test.py` checks the whole chain — REST, signing, and a live WS
subscribe. Run it first when something looks broken.

## Files

The observation archive — what it records and why it records that rather than
Kalshi's candles — is [`ANALYTICS.md`](ANALYTICS.md). Its live state is at
`/lake`.

Measured figures — render costs, compression ratios, CPU, order book drift,
sampling times — live in [`BENCHMARKS.md`](BENCHMARKS.md), with the command to
reproduce each.

`main.go` wiring and config · `kalshi.go` signing, REST, WS client ·
`bus.go` event fan-out · `pages.go` page cache and renderer ·
`book.go` order book · `chart.go` series charts ·
`charts_detail.go` book and history plots · `web.go` templates and handlers ·
`analytics.go` observation recorder · `spool.go` bounded NDJSON spool ·
`harvest.go` settlements harvest · `lakestats.go` the sink's report ·
`lakeview.go` the archive page · `render_test.go` benchmarks and regression
tests.

The sink reports on the lake by writing `lake-stats.json` into the workdir the
two containers share; the server watches the file. The server holds the Kalshi
key and no lake credentials, the sink holds lake credentials and no Kalshi key,
and neither needs an HTTP client to reach the other.

The chart is the implied CDF: each strike's mid price is the market's
probability that Bitcoin settles at or above it, so the curve is the market's
distribution — and plotting several expirations at once shows the volatility
term structure, near-dated contracts stepping sharply where far-dated ones
slope.
It is generated as SVG in Go — D3's contribution would have been scales and
shape generators, which is what `scale()` and the path building are, at less
cost than embedding a JavaScript runtime server-side.

No codegen, no build step, no frontend toolchain. `datastar.js` comes from a
CDN in one script tag.

[tao]: https://data-star.dev/guide/the_tao_of_datastar
