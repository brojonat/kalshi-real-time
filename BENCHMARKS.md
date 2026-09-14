# Benchmarks

Every number here was measured, not estimated. Each section says how to
reproduce it. Where a figure drove a design decision, the decision is named —
several of them reversed what seemed obvious beforehand.

**Reference machine:** Intel Core i5-8257U @ 1.40 GHz (8 threads), Go 1.25.1,
darwin/amd64. This is a slow laptop CPU; a server will do better. Production
figures are from a k3s node (`firekeeper`, amd64).

---

## 1. Render cost

```bash
make test                                   # correctness
go test -bench=. -benchtime=3s -count=3 -run=XXX ./...
```

| Benchmark | ns/op | B/op | allocs/op | What it renders |
| --- | ---: | ---: | ---: | --- |
| `RenderMarket` | **54,800** | 22,600 | 203 | One market page: history plot + order book plot |
| `RenderSeries150` | **849,000** | 385,000 | 3,248 | One series page: CDF chart over 150 markets + 25-row table |
| `RenderIndex` | **78,100** | 63,300 | 94 | Index, single series |
| `IndexLiveShape` | **391,000** | 270,800 | 476 | Index at the live shape: 7 series, 511 markets |

Median of three runs. The series page dominates because `chartSVG` formats a
point and a circle element per market.

**A market page cost 18 µs before the two plots were added and 54 µs after.**
That 3× is what made rendering every page on every tick untenable at 511
markets — see §4.

---

## 2. Bandwidth and compression

Measured **on the wire, below Datastar's compressor** (`countingWriter` in
`web.go` wraps the `ResponseWriter` before the SSE upgrade), so these are real
socket bytes rather than pre-compression payload sizes.

### Controlled A/B — same page, same 60s window

Two connections opened together against `https://kalshi.brojonat.com/series/KXBTCD/stream`,
so both saw the identical 39 frames:

| Encoding | Total | Per frame | Per second |
| --- | ---: | ---: | ---: |
| Brotli | 18,750 B | **480 B** | **313 B/s** |
| Identity | 1,225,029 B | 31,411 B | 20,438 B/s |

**65:1.** A full 31 KB page redraw costs under half a kilobyte.

```bash
S=/series/KXBTCD
curl -s -N --compressed "https://kalshi.brojonat.com$S/stream" --max-time 60 -o /dev/null -w '%{size_download}\n' &
curl -s -N -H 'Accept-Encoding: identity' "https://kalshi.brojonat.com$S/stream" --max-time 60 -o /dev/null -w '%{size_download}\n' &
wait
kubectl logs deployment/kalshi-real-time --since=2m | grep 'stream closed'
```

### Why the ratio is that high

The compressor keeps **one context per connection**, so frame N is compressed
against everything already sent on that socket. Frames differ only in the digits
that moved. That is diffing, without a differ.

Compressing frames independently — no shared context — was measured at **5:1**
(391 B/frame on a synthetic 1,972 B frame). The shared context is doing an order
of magnitude more work than the compression algorithm alone.

Two consequences:

- **Ratio improves with connection age.** Short connections measured 408–518
  B/frame against 151 B/frame for a long-lived one on the same page. The
  compressor's history *is* the dictionary, so reconnect churn costs real bytes.
- **Idle pages cost nothing.** Byte-identical renders are dropped before they
  reach a connection, so a quiet market sends zero frames rather than a
  compressed no-op.

### Synthetic bound

A 12-bar SVG, 1,972 B raw, 300 frames at 10 fps:

| Scenario | Steady state | Ratio |
| --- | ---: | ---: |
| Every bar moves every frame | 114 B/frame | 17:1 |
| ~1 bar per frame moves (realistic) | 31 B/frame | 63:1 |
| No shared context | 391 B/frame | 5:1 |

The realistic case matches what production shows.

---

## 3. Kalshi feed rates

Measured by subscribing directly and counting, outside this program.

| Subscription | Rate | Notes |
| --- | ---: | --- |
| `ticker`, unfiltered | **531 msg/s** | 3,947 markets, 10,649 messages in 20.1 s |
| `ticker`, per market | ~1 msg/s | Busiest single market: 19 messages in 20 s |
| `orderbook_delta`, 60 markets | **6 msg/s** | 2.3 KiB/s |
| `trade`, unfiltered | **266 msg/s** | 11,983 trades in 45.1 s, 93 KiB/s |
| `trade`, 454-market watchlist | **3.2 msg/s** | 190 trades in 60.2 s, 1.1 KiB/s |

The `trade` channel is **84x** cheaper filtered than unfiltered, the same
shape as `ticker` and for the same reason. At 3.2/s it costs about as much as
the order book, which is what made it affordable to archive every execution
rather than sample them.

**The whole channel is three orders of magnitude busier than any one market.**
Passing `market_tickers` in the subscribe command moves the filter server-side —
one field, not a client-side filter layer. This is why the watchlist is explicit
rather than "subscribe to everything and ignore most of it".

The order book turned out to be **cheap**, which is what made the depth plot
affordable. Deltas carry one price level, not a book.

---

## 4. CPU, and three wrong guesses

The interesting numbers. Each row is a measured state, not a projection.

| Configuration | CPU (1 core) | What changed |
| --- | ---: | --- |
| 150 markets, index only, render-everything | 8.6% | Baseline |
| 150 markets, render on data change | **0.7%** | Dedupe + dirty tracking |
| 511 markets, 7 series, 2 plots/page, render every dirty page | 25.3% | Scale + plots |
| 511 markets, render only *watched* pages | 13.9% | Guessed: render cost |
| 511 markets, current | **9.5%** | Split ingest from render loop |

```bash
PID=$(pgrep -f 'bin/kalshi-real-time')
cpu_ms() { ps -o time= -p $1 | awk -F: '{printf "%d", ($1*60+$2)*1000}'; }
A=$(cpu_ms $PID); sleep 20; B=$(cpu_ms $PID)
python3 -c "print(f'{($B-$A)/20000*100:.1f}% of one core')"
```

`ps %cpu` on macOS is a lifetime average and will read low on a long-running
process — take the delta as above.

### The profile that ended the guessing

```bash
PPROF_ADDR=localhost:6060 ./bin/kalshi-real-time
go tool pprof -top -nodecount=16 "http://localhost:6060/debug/pprof/profile?seconds=20"
```

At the 13.9% state, 20 s of samples:

```
  33.03%  syscall.syscall              <- TLS reads from the WebSocket
  23.85%  runtime.pthread_cond_signal
  19.72%  runtime.kevent
  10.55%  runtime.pthread_cond_wait
   2.75%  main.(*Renderer).inSeries    <- rendering
   0.92%  main.render
```

**Rendering was ~3% of samples.** The cost was ingesting 511 markets: TLS reads,
JSON decoding, and the scheduler wakeups they cause. The render optimisation was
still worth doing, but the theory behind it was mostly wrong — the benchmarks in
§1 priced a *function* correctly while saying nothing about where the program
spends its life.

Ingest is now the floor. Growing the watchlist much past 500 markets means
profiling the decode path first.

### Production

```bash
kubectl top pod -l app=kalshi-real-time
```

**39m CPU, 30Mi RSS** after 23 hours, one replica, 509 markets, 517 pages.
Limits are 500m / 256Mi. Local readings run higher because the reference laptop
is slower than the node.

---

## 5. Order book drift

The measurement that changed how books are handled.

Replaying **7,857 deltas** across 20 markets straight off the socket — no queue,
no bus, nothing that could drop a message — and comparing each derived book
against the REST orderbook:

```
  ours 87/70   REST 87/88   CROSSED
  ours 64/63   REST 64/65   CROSSED

  2/20 books crossed
```

**Delta-maintained books drift and the drift never heals**, because removals go
missing and the errors accumulate. Two books in twenty had a bid resting above
their own offer, which no market can do.

The first suspect was the event bus dropping messages — plausible, and the code
even carried a comment warning about exactly that. Instrumenting it showed
**zero drops**, in this test and over 24 hours in production. The bus was
innocent.

What the code does now:

- The **quoted spread comes from the `ticker` channel**, never from the book.
- Book levels resting through the exchange's own touch are pruned (`Book.Trim`),
  since a bid above the best offer would already have traded.
- The WebSocket is **recycled every 15 minutes**, replacing every book wholesale
  with a fresh snapshot.

Production over 24 hours: **90 planned cycles** (~15 min apart, as configured),
**1 unplanned reconnect**, **0 bus drops**.

---

## 6. Bayesian worker

One 188-strike KXBTCD ladder, linux/amd64 container, `--cpus=2`.

| Method | Time | r̂ max | div | ESS min | Converged |
| --- | ---: | ---: | ---: | ---: | :--: |
| MAP (scipy least squares) | **22 ms** | — | — | — | n/a |
| NUTS, naive prior, 200/200×2 | 18.0 s | 1.080 | 0 | 33 | ✗ |
| NUTS, scaled, 200/200×2 | 12.6 s | 1.020 | 0 | 97 | ✗ |
| **NUTS, scaled, 500/500×2** | **3.9 s** | 1.000 | 0 | 283 | ✓ |
| NUTS, scaled, 1000/1000×4 | 6.4 s | 1.010 | 2 | 958 | ✓ |

More tuning is *faster*: an under-tuned sampler never adapts a workable step
size. "Scaled" means sampling in units of the 22ms MAP fit rather than against a
prior a hundred times wider than the posterior.

**PyTensor compile dominates the first fit.** Three jobs in one process:

```
job 1:  23132 ms      <- includes ~19s model compile
job 2:   3394 ms
job 3:   3620 ms
```

That is why the worker is a long-running watcher and not a CronJob.

**Without `g++` in the image** PyTensor falls back to a pure-Python backend and
the same ladder takes over ten minutes, announced by a single WARNING line.

## 7. Go vs Python ingest

Same 464 markets, same feed, same moment, `ticker` + `orderbook_delta` with book
maintenance in both. Go run with rendering suppressed
(`FRAME_INTERVAL_MS=3600000`) to isolate ingest.

| | CPU (1 core) | RSS |
| --- | ---: | ---: |
| Go | **3.4%** | 16 MB |
| Python, asyncio + stdlib json | 4.0% | 43 MB |
| Python, asyncio + orjson | 4.3% | 39 MB |

~1.2× CPU and ~2.4× memory, both negligible at this scale. orjson made no
difference, so JSON decoding is not the constraint — the asyncio/TLS path is.
Recorded because it answers "could this be Python instead of Go" with a number
rather than a preference.

## 8. Lake statistics

What the `/lake` dashboard costs the sink, per reporting cycle. The catalog is
PlanetScale Postgres in `us-east-5`; the data is R2.

| Approach | Time | Correct? |
| --- | ---: | :--: |
| `count(*)` + `max(ts)` per table, scanning Parquet | 13,483–20,092 ms | yes |
| Metadata, `sum(record_count)` only | 2,133 ms | **no** |
| Metadata, all four terms, one query per inlined table | 8,370 ms | yes |
| **Metadata, inlined counts folded into one statement** | **5,209 ms** | yes |

The middle row is the cautionary one: it was four times faster and silently
wrong, reporting `markets` at 63,037 rows against an actual 20,393, because
`MERGE INTO` writes delete files rather than rewriting data files. It also
reported `coverage` as not existing — one heartbeat a minute never accumulates
enough to flush out of the catalog's inlined storage.

Breakdown of the remaining 5.2s:

| Step | Time |
| --- | ---: |
| Inlined row counts (9 tables, one `UNION ALL`) | 1,092 ms |
| Read `coverage`, difference it in Python | 1,024 ms |
| `max` per column from `ducklake_file_column_stats` | 881 ms |
| Files, bytes, partitions, delete counts | 590 ms |
| Snapshot count | 218 ms |

Almost none of this is work — it is five round trips to a managed Postgres.
Counting those same nine inlined tables one statement at a time took **5,008 ms**
against 1,092 ms folded together.

Two filters that made things *slower*, against 1,024 ms for reading the column
outright:

| Query on `lake.coverage` (88 rows) | Time |
| --- | ---: |
| `SELECT observed_at` | 1,024 ms |
| `... WHERE observed_at > now() - INTERVAL 2 DAY` | 3,601 ms |
| `... ORDER BY observed_at DESC LIMIT 2880` | 3,641 ms |

```bash
docker logs kalshi-sink 2>&1 | grep 'lake stats written'   # query_ms per cycle
```

---

## 9. Connectivity

```bash
make smoke
```

| Check | Prod | Demo |
| --- | ---: | ---: |
| `/exchange/status` | 243 ms | 143 ms |
| `/markets` | 115 ms | 36 ms |
| `/markets/{t}/orderbook` | 79 ms | 35 ms |
| Signed `/portfolio/balance` | 78 ms | 401 |
| WebSocket subscribe | 326 ms | 401 |

Demo returns 401 for a production key — the two environments do not share
credentials. REST market reads work unauthenticated; the WebSocket does not.

---

## Reproducing everything

```bash
make test                    # correctness
go test -bench=. -benchtime=3s -count=3 -run=XXX ./...   # §1
make smoke                   # §9
make run                     # then §2 and §4 against localhost:8080
PPROF_ADDR=localhost:6060 make run                       # §4 profile
```

Sections 3 and 5 were measured with throwaway scripts against the live API
rather than committed tooling; the method is described inline above and is a few
dozen lines of `websockets` + `httpx` each.
