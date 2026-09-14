# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and this project adheres to
[Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- Kalshi API smoke test (`smoke_test.py`) covering REST reads, RSA-PSS request
  signing, and an authenticated WebSocket subscribe.
- Embedded NATS server with JetStream, run in-process via `DontListen` so there
  is no port to allocate or collide. One memory-backed KV bucket holds the
  latest state per market.
- Kalshi WebSocket ingest: subscribes to the `ticker` channel for a watchlist
  of markets and folds each quote into the KV bucket, reconnecting with
  exponential backoff.
- Series index page at `/` and market detail page at `/markets/{ticker}`, each
  server-rendered and each opening one long-lived SSE stream that pushes
  re-rendered HTML on every change.
- Repaint coalescing bounded at 100ms per stream, safe because every render
  draws current state in full.
- Brotli compression on SSE streams via `datastar.WithCompression()`.
- `Makefile`, `.air.toml` for hot reload, and `.env.example`.

- Implied-probability chart on the index: server-generated SVG plotting price
  against strike, one series per expiration. No client-side charting library.
- Shared render cache. One goroutine renders the index at `FRAME_INTERVAL_MS`
  (default 100) into a cache that every connection writes, making render cost
  independent of client count. Byte-identical frames are skipped entirely.
- Single process-wide KV watcher feeding an in-memory snapshot, replacing one
  watcher per connection.
- Per-connection bandwidth accounting, measured below Datastar's compressor so
  the numbers are real bytes on the wire. Logged on disconnect.

- Order book tracking via the `orderbook_delta` channel, with the NO stack
  reflected through `100 - p` to form the YES ask side.
- "Where the money is" plot: resting liquidity at every price level, bids
  against asks, on a square-root scale.
- "Odds over time" plot, accumulated in process from the quote feed, with an
  auto-zooming y-axis.
- Multi-series tracking. `KALSHI_SERIES` takes a comma-separated list, and a
  `/series/{ticker}` layer sits between the index and individual markets.
- Shape-aware series charts: numeric ladders draw a CDF, named outcomes draw
  sorted bars.
- Series names and categories from the `/series/{ticker}` endpoint.
- pprof behind `PPROF_ADDR`.
- Bus drop counter, logged when nonzero, because a dropped order book delta
  silently corrupts a book.

- Bayesian sidecar. A container that reads a job file, fits a latent settlement
  distribution to a whole strike ladder with PyMC, and posts the posterior back
  to `POST /api/posterior`. No HTTP server, no Kalshi credentials, no knowledge
  of the exchange — the interface is `worker/CONTRACT.md`.
- Credible band on the series chart, and a "model minus market" residual chart,
  which is where the posterior is actually legible.
- `ok` gate on every fit: r̂, divergences and ESS decide whether a curve is
  drawn at all. A non-converged fit is reported on the page, not rendered.
- Kubernetes sidecar in the same pod, sharing an `emptyDir` and posting to
  localhost. A watcher rather than a CronJob, because PyTensor's ~19s compile
  amortises across a process lifetime.

### Fixed

- Re-pick the watchlist on a cadence. It was chosen once at boot, so a pod left
  running served whatever it found on day one: after 27 days every price was
  frozen at the moment those contracts settled and the stream pushed nothing.
  Refreshing reconciles renderer state, the page set and the WebSocket
  subscription together, and retires markets Kalshi no longer lists so a
  long-running process stops leaking a page, an order book and a price history
  for every expired contract.
- Derive the live indicator from quote recency instead of storing a bool set on
  the first quote and never cleared. The old flag could not go back to false,
  so a month-old watchlist of settled contracts displayed "479 markets, 479
  live" and looked healthy — which is why the stale watchlist went unnoticed. (sidecar)

- Write one job file per series, overwritten, instead of one per cycle.
  Timestamped names let jobs queue up whenever the worker was slow, and it would
  then fit stale ladders and post each stamped with the current time.
- Claim a job by renaming it into `working/` before fitting. A server overwrite
  landing during a multi-second fit previously caused the fresh job to be moved
  aside unfitted, silently skipping a cycle.
- Pass `round_to="none"` to `az.summary`. It rounds by default, so a true r̂ of
  1.006 arrived as 1.01 and failed a `< 1.01` gate — the convergence check was
  twice as strict as intended.
- Raise the minimum ladder size to 20 strikes. Three parameters on eight noisy
  points is weakly identified and the fit is rejected anyway.
- Log every convergence gate on intake, so a rejected fit says which one failed.

- Analytics recording. A second bus consumer spools observed quote changes and
  coverage heartbeats as NDJSON; a sink sidecar loads them into DuckLake,
  partitioned by `(day, series)`. Records what only a collector can have —
  quote sizes, inter-change timing, and the gap between the exchange's clock
  and ours — rather than the OHLC candles Kalshi serves to everyone.
- Bounded spool. The server enforces `ANALYTICS_SPOOL_MAX_MB` itself and drops
  observations loudly rather than filling the shared volume, because exceeding
  an `emptyDir` limit evicts the pod and would take the dashboard with it.
- Exactly-once loading via a batch ledger written in the same DuckLake
  transaction as the data.
- Settlements harvest. Polls REST for settled markets and spools `settlements`
  (the labels, including `expiration_value`) and `markets` (the dimension). This
  is the archive's only REST dependency and the reason anything in it is
  trainable: `expiration_value` never appears on the WebSocket.
- Dimension tables upsert with `MERGE INTO` rather than appending, since a
  settled market stays in Kalshi's listing for about two days and would
  otherwise be recorded repeatedly.

- Declare the JSON schema when loading a batch instead of letting DuckDB infer
  it. `read_json_auto` samples the first 20,480 rows and locks in types *and*
  timestamp formats, so once a `markets` harvest grew past ~21k rows a valid
  value beyond the sample failed the whole batch, retrying forever and pinning
  27MB in the spool. The destination table already declares the types, so they
  are now passed to `read_json` directly.
- Create the workdir in the sink rather than assuming the server made it. Both
  containers start at once, so the sink's startup report lost the race and
  failed with `No such file or directory` on every deploy — defeating the point
  of reporting early.
- Write a lake report at sink startup, before the first drain. The workdir is an
  `emptyDir` that starts empty on every deploy, so `/lake` claimed the sink had
  never run until the first report landed — and a large backlog can hold the
  first drain open for minutes, which is exactly when someone looks.
- Keep three lines of a failed load's error rather than one. DuckDB puts the
  summary on the first line and the actionable half underneath.

- Say which of three things is happening on the odds chart, instead of one
  message for two of them. A market can quote continuously while sitting on the
  same bid and ask for hours — KXFED held 78/79 through 18 observations and 75
  minutes, with only resting size and volume moving underneath — and since
  history samples are only appended on a price *change*, the page said "waiting
  for the price to move", which reads exactly like a dead feed. It now draws the
  flat line, names the price, and distinguishes "never quoted" from "quoting but
  unmoved".

- Build the series/event/market explainer from the series being viewed instead
  of hard-coding a Bitcoin ladder. On a baseball page it now reads
  `KXMLBGAME` → `KXMLBGAME-26SEP131920SDSF` → `…-SF` "San Francisco", using the
  busiest live market, and the shape sentence is computed from what is actually
  tracked rather than asserted. One shared template, where the first version had
  accidentally been pasted into two.

- `trades` archive. Subscribes to the `trade` channel and records every
  execution with its aggressor side, book side, block flag and Kalshi trade id.
  This is the one signal that cannot be reconstructed from anything else the
  archive holds: a quote says what the book offered and a candle reduces a
  minute of executions to a volume number, discarding direction. Measured
  before building, per the plan — 3.2 trades/s across the 454-market watchlist
  against 266/s unfiltered, so filtering server-side is what makes recording
  every fill affordable.
- Quote identifiers in the sink's generated SQL. The new `contracts` column was
  nearly named `count`, which would have been parsed as a function call.

- Archive dashboard at `/lake`. Row counts, freshness, file and byte totals,
  spool pressure and coverage gaps, on the same SSE stream as every other page.
  The server holds no lake credentials by design, so the sink writes a report
  into the volume the two containers already share and the server watches the
  file — no endpoint, no token, and no HTTP client in the sink.

### Changed

- Replace the embedded NATS broker and per-connection KV watchers with a plain
  event bus and a page cache. Clients now subscribe only to rendered pages,
  never to market data. Removes two direct and twelve transitive dependencies.
- Cache every page, not just the index. Pages are re-rendered when their market
  data changes rather than when someone is watching them, which removed the
  viewer refcount along with the staleness and unbounded-growth bugs it caused.
  Steady state is 0.7% of one core for 150 markets and 151 pages.
- Raise the default watchlist to 150 markets. The index charts all of them and
  tabulates the busiest 25.

### Fixed

- Never derive the quoted spread from the order book. Books maintained from
  deltas drift — 2 in 20 crossed over 7857 deltas measured against REST, with no
  queue in the path — which surfaced as "69¢ bid / 54¢ ask — -15¢ wide". The
  ticker channel is authoritative for the touch, and book levels resting through
  it are pruned as stale.
- Recycle the WebSocket every 15 minutes so fresh snapshots replace drifted
  books wholesale.
- Drain events on a separate goroutine from rendering. A render pass takes tens
  of milliseconds and events queued behind it.
- Stop caching pages for URLs that do not exist. `Pages.Get` created an entry on
  every lookup, so any request for `/markets/<anything>` allocated a cache entry
  that lived forever — unbounded growth, triggerable by anyone. The page set is
  now fixed at startup from the watchlist and `Get` never creates. Covered by
  `TestUnknownMarketDoesNotGrowTheCache`.
- Serve a fresh first paint. Pages abandoned by their last viewer kept serving
  whatever HTML they had when the last reader left, so a visitor to a
  long-untouched market briefly saw stale prices before the stream corrected
  them.
- Chart the bid/ask midpoint rather than the last traded price. Deep
  in-the-money strikes rarely trade, so last price is 0 for them and they were
  drawn as near-certain outcomes at zero probability.

- Do not draw a line through fewer than three points on the chart. The
  watchlist spans expirations unevenly, and interpolating between two distant
  strikes claims a shape the market never quoted.
- Show each market's close time on the index. A Kalshi series spans several
  expirations, so two rows could share a strike label and render as apparent
  duplicates.

### Added (tests)

- Render benchmarks: a market page at ~18us, the index over 150 markets at
  ~770us. These are what priced the rendering strategy.
- Regression tests for implied price, strike parsing, and unbounded cache
  growth.

### Documentation

- `BENCHMARKS.md`: every measured figure in one place — render costs,
  compression ratios, feed rates, the CPU history across four architectures,
  order book drift, and the pprof breakdown — each with a reproduction command.

### Deployment

- Dockerfile (multi-stage, distroless-ish Debian slim runtime), kustomize
  overlay in `k8s/prod`, and Makefile targets: `deploy`, `k8s-preview`,
  `k8s-status`, `k8s-logs`, `k8s-restart`, `k8s-delete`.
- Traefik ingress for kalshi.brojonat.com with a cert-manager certificate.
- Accept the private key from `KALSHI_PRIVATE_KEY` (PEM or base64) so it can
  come from a Kubernetes secret instead of a file baked into an image.

### Removed

- The "state lives on the server" footer.

- Read lake statistics from catalog metadata rather than by scanning. `count(*)`
  and `max(ts)` over partitioned Parquet on object storage took 13-20 seconds
  every reporting cycle; the same figures come from the metadata tables in 5.2s,
  most of which is round-trip latency to the catalog rather than work.

### Security

- Redact credentials from the sink's startup log. It printed its DuckLake
  catalog verbatim, which for a Postgres catalog is a libpq string containing a
  live password. The exposed role password was rotated.

- Give every transitioned chart element a stable id, derived from what it
  represents rather than its index. Datastar matches un-id'd elements by
  position, so when the order book changed shape each rect inherited a
  neighbour's price and the CSS transition animated the swap — bars appeared to
  collapse to zero and grow back, worst among the tallest. Over 71 production
  frames, bars jumping >120px on a 142px-tall plot went from 12 to 0.
  `outcomeChart` had the same bug through a sorted index, where two outcomes
  swapping rank traded bars.

- Render every timestamp as a full ISO 8601 instant in UTC. A bare `22:10:46`
  cannot say whether it is seconds or days old, which made a quiet market look
  like a broken feed. The two columns were not even in the same zone as each
  other: "updated" rendered in UTC while "closes" went through `Local()`, which
  means the pod's zone in production and the developer's on a laptop. It also
  hid real information — an LA mayoral market closing **2027-06-02** displayed
  as "Wed 14:00", which reads as this Wednesday.
- Lay the chart legend out from actual text width, wrapping to a new line
  instead of colliding. The stride was a flat 150px per entry, which was fine
  for "closes Mon 15:04" and overlapped the moment labels became full
  timestamps.

- Compact every 15 minutes rather than hourly, flush the spool every 120s
  rather than every 30s, and load every pending batch in one statement instead
  of one per batch. The first compaction that ever ran merged ~2,000 files and
  blocked ingest for 895 seconds; the cost is per-file round trips to object
  storage, so it scales with the backlog and the fix is to never build one.
  File count is flushes x partitions, and both factors are now smaller: eight
  queued batches across three series write three files where they previously
  wrote twenty-four. Exactly-once is unchanged — `filename=true` on the
  combined read still yields one ledger row per batch, verified against a
  re-stage of already-loaded batches mixed with a new one.
- Log compaction on the way in, with the file count it is about to merge. It
  logged only on completion, so a 15-minute run and a hang looked identical.
- Log the exception's own message on a failed load. It logged the last line of
  the traceback, which for a DuckDB conversion error is the caret pointing into
  the echoed SQL — `"error": "^"`, carrying no information at all.

- Compact on wall-clock boundaries instead of an interval measured from
  startup. Every deploy restarted the sink and reset the timer, so a pod that
  rarely lived an hour never compacted at all — 532 snapshots into the lake's
  life not one was a compaction, while `quotes` reached 1,956 Parquet files for
  154k rows. Report the last compaction from DuckLake's snapshot log rather
  than from process-local state, which reset to "never" on every deploy.
- Branch catalog introspection on the backend. `information_schema` does not
  exist under a DuckDB-file catalog and `duckdb_tables()` cannot see through a
  Postgres attachment, so listing inlined delete tables worked in production
  and crashed against a local prototype lake.
- Count rows as `record_count - delete_count + inlined - inlined_deletes`.
  `MERGE INTO` writes delete files rather than rewriting data files, so live
  Parquet still contains superseded rows: `markets` was reported at 63,037 rows
  when it held 20,393. Rows DuckLake has inlined into the catalog are now
  counted too — `coverage` writes one heartbeat a minute, had never flushed to
  Parquet, and so was missing from the report entirely while ingesting fine.
- Stop swallowing errors from the statistics query. It referenced a metadata
  table that does not exist (the metadata is in `__ducklake_metadata_lake`, not
  in `lake`), the exception was caught, and every table reported zero files and
  zero bytes while looking healthy.
- Stamp UTC on timestamps the sink reports. DuckDB returns naive datetimes and
  Python emits them without an offset, which is not RFC3339 — so decoding the
  report failed wholesale and the dashboard claimed the sink had never run.
  `TestSinkReportDecodes` pins the format.

- `.gitignore` covers `*.pem` and `.env*`; the API private key is stored mode
  600 outside version control and is not present in the container image.
