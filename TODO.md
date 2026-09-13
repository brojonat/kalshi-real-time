# TODO

- [x] Smoke test Kalshi REST + WS connectivity (`smoke_test.py`)
- [x] Embedded NATS JetStream KV store
- [x] Kalshi WS ingest with reconnect/backoff
- [x] Series index page + live stream
- [x] Market detail page + live stream
- [x] Verify end-to-end against live production data

- [x] Implied-probability chart (server-generated SVG)
- [x] Shared render cache with frame dedup
- [x] Real bandwidth measurement (~50:1; index 439 B/s, market page 27 B/s)
- [x] Central event bus; clients subscribe to pages only, never to quotes
- [x] Page cache for every route, rendered only while viewed
- [x] Drop NATS — it was moving JSON between two goroutines in one process
- [x] Render benchmarks + first regression tests
- [x] Fix unbounded page-cache growth from arbitrary URLs
- [x] Render on data change rather than on viewer presence (8.6% -> 0.7% CPU)

- [x] Deploy to kalshi.brojonat.com (k8s, traefik, cert-manager)
- [x] Consolidate measurements into BENCHMARKS.md

- [x] Bayesian sidecar: job file in, posterior out, rendered as band + residuals

## Next

- [ ] **Kalshi key needs rotating again** — the replacement was exposed by a
      harness file-change notice when it was written to a tracked path. Next
      time: put the PEM at `~/.kalshi/prod.pem`, a path nothing in the session
      has touched, and set `KALSHI_PRIVATE_KEY_PATH` to it
- [ ] **Kalshi key needs rotating again.** Leaked by a traceback from a command
      that interpolated it, run to check whether it had leaked. Before that it
      was clean — the .env approach was not the problem
- [ ] Rotate the R2 access key at some point. It never passed through a
      terminal, unlike the Postgres password (logged once, rotated immediately)
      and the Kalshi private key (pasted into a chat, still unrotated)

- [x] Dynamic watchlist refresh + a live indicator that can go false
- [ ] ~~The deployed site is a zombie~~ — fixed in code, needs deploying. Confirmed 2026-09-13: the pod is 27
      days old, serving the watchlist it picked at boot. Every "Updated"
      timestamp is frozen at 21:00:01 — the moment those contracts settled,
      weeks ago — and a 15s stream push delivered 1 frame, the initial paint.
      It looks healthy at a glance, which is the dangerous part: 479 markets,
      all "live", $541.5M traded. Two bugs behind it:
      (a) the watchlist is chosen once at boot and never refreshed;
      (b) `State.Live` is sticky — it is set on the first quote and never
      cleared, so a market that stopped updating weeks ago still shows a green
      dot. (b) is why (a) was invisible. Fix both; (b) is also the monitoring
      that would have caught it

- [x] Analytics sink: `quotes` + `coverage` end to end, bounded spool, DuckLake
- [x] `settlements` + `markets` harvest — the labels, and the only REST
      dependency
- [ ] `trades` channel: subscribe, measure volume, then add the table
- [ ] `books` snapshots — needs a cadence decision first (60s is a guess)
- [ ] `posteriors` into the lake so the model can be scored against outcomes
- [ ] **Analytics sink (remaining)** — design in `ANALYTICS.md`. Stores what
      we observe (quote sizes, book depth, executions, our own latency), none of
      which REST serves or can backfill. Partition `(day, series)` — measured
      13x worse by ticker. Five open questions there want answers before code;
      the one with the longest half-life is which markets to record, since a
      wrong archive cannot be fixed retroactively
- [ ] Subscribe to the `trade` channel and measure its volume. Individual fills
      are the one signal that cannot be reconstructed from anything else, and we
      do not currently collect them

- [ ] Decide the posterior UI properly. The residual chart is the useful view;
      the CDF band is real but invisible at 1.4¢ on a 0–100¢ axis. Candidates:
      surface the largest edges in the market table, or on the market page
- [ ] Run the MAP fit (22ms) in-process for a per-tick curve, with MCMC only
      refreshing the band. The fast/slow split is why "real-time Bayesian" is
      possible at all
- [ ] Fit every expiration, not just the busiest. Term structure across three
      ladders is the more interesting object
- [ ] The lognormal is a placeholder. It underprices tails relative to the
      market — visible as sign structure in the residual chart
- [ ] **The model does not reliably converge on live ladders.** r̂ lands around
      1.012–1.026 with 0 divergences and ESS ~300, so it is chains disagreeing
      rather than bad geometry. Prime suspect is `tau`, the extra-noise term:
      when a ladder is internally consistent it collapses toward zero and
      HalfNormal(0.02) near the boundary is hard to sample. Try a non-centred
      tau, or a lower bound, before adding draws. A full ~190-strike ladder does
      converge cleanly (r̂ 1.000), so this bites hardest when liquidity is thin

- [ ] ~~Refresh the watchlist on a cadence~~ — done. Historical note: a
      liveness probe that fails when the newest tracked expiration is in the past
      would also surface this instead of hiding it behind green "live" dots.

- [ ] More tests. The renderer, bus, and page-broadcast paths have none;
      `Bus.Publish` under a slow subscriber and `Page.Set` concurrency are the
      valuable ones. Run the race detector while you are there.

- [ ] Serve over HTTP/2. SSE streams never complete, so on HTTP/1.1 each one
      permanently occupies one of the browser's 6 connections per origin
- [ ] Dynamic subscribe/unsubscribe so any ticker works, not just the boot
      watchlist: refcount watchers per market, send Kalshi subscribe on 0→1 and
      unsubscribe on 1→0
- [x] Order book depth (`orderbook_delta`), reconciled against the ticker
- [x] Odds-over-time plot, accumulated in process
- [x] Multi-series tracking with a `/series/{ticker}` layer
- [x] Shape-aware series charts (ladder CDF vs outcome bars)
- [x] pprof behind `PPROF_ADDR`
- [ ] Reseed a drifted book from the REST orderbook on detection, rather than
      waiting up to 15 minutes for the connection to cycle
- [ ] Ingest is now the CPU floor (~14% for 511 markets, mostly TLS + JSON).
      Worth profiling the decode path before growing the watchlist much further
- [ ] Recent trades feed (`trade` channel) — needs a rolling window in the
      State struct rather than a single value
- [ ] Sparkline of recent price history
- [ ] Scope the watchlist to one event rather than a series, so every
      expiration on the chart has full strike coverage
- [ ] Multi-replica: reintroduce a broker behind the Bus seam so several
      servers can share one ingest
- [ ] `/metrics` endpoint (Prometheus), per the production-defaults checklist
- [ ] Graceful handling of markets that close while the page is open
      (`market_lifecycle_v2` channel)

## Known limitations

- Only markets in `KALSHI_SERIES` are live; other tickers 404
- State is in memory and disappears on restart, by design
- Single replica only — the KV bucket is in-process
