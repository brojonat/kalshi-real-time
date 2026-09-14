# TODO

## Archive — the priority

Nothing here can be backfilled, so every day it is not running is lost.

- [x] **`trades` channel.** Subscribed, measured (3.2/s filtered vs 266/s
      unfiltered), and archived with aggressor side, block flag and trade_id.
- [ ] Recent-trades feed on the market page, now that the channel is in
- [ ] Reconcile `trades` against `quotes`: a fill outside the quoted spread at
      that instant means one of the two feeds is misordered, and the archive is
      now able to answer that
- [ ] **`books` snapshots.** Needs a cadence decision first; 60s is a guess.
      The right number depends on whether depth matters at the second or the
      minute scale
- [ ] **`posteriors` into the lake**, so the model can be scored against what
      actually settled. Trivially small, already produced, and the most
      interesting of the three now that labels exist
- [ ] Decide which markets to record. The watchlist is chosen for what is
      interesting to *look at*, which is not the same as what is useful to
      learn from. Longest half-life decision here — a wrong archive cannot be
      fixed retroactively
- [ ] Retention on `quotes`: keep everything, or thin once derived features
      exist?
- [ ] Backpressure policy when the sink is down for hours. Currently the spool
      caps and drops with an ERROR; that is safe but lossy

## Dashboard

- [x] **A page showing the state of the lake** — `/lake`, fed by a report the
  sink writes into the shared workdir. Row counts, freshness, files, spool
  pressure and coverage gaps.
- [x] **Compact on the hour, not an hour after startup.** The old timer reset
  on every deploy and so never fired; compaction had never once run.
- [x] **Cut compaction cost.** 15-minute cadence, 120s spool flush, and one
  load per drain rather than per batch. The first hourly run merged ~2,000
  files and blocked ingest for 895s.
- [ ] **Stop compaction blocking ingest.** `drain()` and `compact()` share a
  loop, so the archive stalls for the duration of every compaction.
- [ ] **Cut the lake report below a second.** It is 5.2s, down from 13-20s, and
  what remains is ~5 round trips to a managed Postgres catalog rather than any
  real work.
- [ ] Decide the posterior UI. The residual chart is the useful view; the CDF
      band is real but invisible at 1.4¢ on a 0–100¢ axis. Candidates: largest
      edges in the market table, or on the market page
- [ ] Sparkline of recent price history on the series table
- [ ] Recent trades feed, once the `trade` channel is in
- [ ] Graceful handling of markets that close while a page is open
      (`market_lifecycle_v2`)

## Model

- [ ] **It does not reliably converge on live ladders.** r̂ 1.012–1.026 with 0
      divergences and ESS ~300 — chains disagreeing, not bad geometry. Prime
      suspect is `tau`, the extra-noise term: when a ladder is internally
      consistent it collapses toward zero and `HalfNormal(0.02)` is hard to
      sample near the boundary. Try a non-centred tau or a lower bound before
      adding draws. A full ~190-strike ladder converges cleanly (r̂ 1.000), so
      this bites hardest when liquidity is thin
- [ ] Run the MAP fit (22ms) in-process for a per-tick curve, with MCMC only
      refreshing the band. That fast/slow split is what makes "real-time
      Bayesian" possible at all
- [ ] Fit every expiration, not just the busiest. Term structure across three
      ladders is the more interesting object
- [ ] The lognormal is a placeholder — it underprices tails relative to the
      market, visible as sign structure in the residual chart

## Operations

- [ ] Zero-downtime deploys. `Recreate` means every deploy is a ~15-20s outage
      ("no available server" from Traefik). Fixing it needs archive dedupe
      first — two overlapping pods would double-record quotes and trades —
      so: dedupe on `trade_id` and `(ticker, exchange_ts)`, then RollingUpdate
      with `maxUnavailable: 0`

- [ ] Rotate the R2 access key. It never passed through a terminal, unlike the
      Postgres password (logged once, rotated) and several Kalshi keys
- [ ] `/metrics` endpoint (Prometheus), per the production-defaults checklist
- [ ] A liveness probe that fails when the newest tracked expiration is in the
      past. That would have surfaced the stale-watchlist bug instead of leaving
      it hidden behind green "live" dots for 27 days
- [ ] Serve over HTTP/2. SSE streams never complete, so on HTTP/1.1 each one
      permanently occupies one of the browser's six connections per origin
- [ ] More tests. The renderer, bus and page-broadcast paths have none;
      `Bus.Publish` under a slow subscriber and `Page.Set` concurrency are the
      valuable ones

## Later

- [ ] Reseed a drifted book from the REST orderbook on detection, rather than
      waiting up to 15 minutes for the connection to cycle
- [ ] Profile the ingest decode path before growing the watchlist much further —
      it is the CPU floor (~14% for 511 markets, mostly TLS and JSON)
- [ ] Dynamic subscribe/unsubscribe so any ticker works, not just the watchlist
- [ ] Scope the watchlist to one event rather than a series, so every
      expiration on the chart has full strike coverage
- [ ] Multi-replica: reintroduce a broker behind the `Bus` seam so several
      servers can share one ingest

## Known limitations

- Only markets in `KALSHI_SERIES` are tracked; other tickers 404
- Dashboard state is in memory and rebuilt on restart, by design
- Single replica — the bus and page cache are in-process
