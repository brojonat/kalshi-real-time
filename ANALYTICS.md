# Analytics sink — design

Status: **partly built**. `quotes`, `coverage`, `settlements` and `markets` are
implemented end to end — server spool, sink sidecar, DuckLake tables, verified
against the live feed. `trades`, `books` and `posteriors` are still design.

## The premise

Store what we observe, not what anyone can fetch. Kalshi's REST API serves
OHLC candlesticks to everybody, so re-storing them buys nothing — the archive
would be a slower copy of a public endpoint.

What the API does *not* serve, and cannot serve retroactively:

- **quote sizes** — how much is resting at the touch, every time it changes
- **order book depth** — the whole ladder of resting orders, not just the top
- **individual executions** — the `trade` channel, with size and aggressor
  side. Candles give aggregate volume for a minute; they do not give the fills
- **sub-minute timing** — when things happened, not which minute they fell in
- **our own latency** — the gap between the exchange's timestamp and when we
  saw it, from our vantage point

None of that can be backfilled. It exists only if something was watching, which
is exactly what makes it an asset after a few months. This design optimises for
capturing it faithfully.

## The one REST dependency that stays

Labels. Kalshi settles with `expiration_value` — the realised value of the
underlying — and it is per *event*, so one number labels an entire ladder.
Verified against 6,000 settled markets: `strike <= expiration_value` predicted
settlement **6,000 of 6,000**.

That number never appears on the WebSocket. Without it the archive is an
unlabelled pile forever, so a small settlements harvest is not optional —
roughly 2,500 rows per series per day, and it is the thing that turns
observations into training data.

The market dimension (strike, close time, event grouping) also comes from REST,
for the same reason: the stream carries tickers, not their meaning.

## Tables

Prices are `DECIMAL(6,4)` dollars, exactly as the API states them. The base
layer should be lossless; cents belong in a view.

```sql
-- Everything we observed about a quote, when we observed it.
CREATE TABLE quotes (
    exchange_ts    TIMESTAMP NOT NULL,   -- Kalshi's ts_ms
    observed_at    TIMESTAMP NOT NULL,   -- when this process saw it
    day            DATE NOT NULL,
    series         VARCHAR NOT NULL,
    ticker         VARCHAR NOT NULL,
    yes_bid        DECIMAL(6,4), yes_ask       DECIMAL(6,4),
    yes_bid_size   DECIMAL(18,2), yes_ask_size DECIMAL(18,2),
    last_price     DECIMAL(6,4),
    volume         DECIMAL(18,2),
    open_interest  DECIMAL(18,2),
    dollar_volume  BIGINT
);

-- Executions. Not aggregate volume -- the individual fills.
CREATE TABLE trades (
    exchange_ts    TIMESTAMP NOT NULL,
    observed_at    TIMESTAMP NOT NULL,
    day            DATE NOT NULL,
    series         VARCHAR NOT NULL,
    ticker         VARCHAR NOT NULL,
    price          DECIMAL(6,4),
    size           DECIMAL(18,2),
    taker_side     VARCHAR               -- which side lifted
);

-- Periodic full book snapshots, NOT the delta stream. Deltas are
-- replay-dependent and we have measured them drifting: 2 books in 20 crossed
-- over 7,857 deltas with nothing in the path that could drop a message. A
-- snapshot is self-contained and cannot drift.
CREATE TABLE books (
    observed_at    TIMESTAMP NOT NULL,
    day            DATE NOT NULL,
    series         VARCHAR NOT NULL,
    ticker         VARCHAR NOT NULL,
    bids           STRUCT(price DECIMAL(6,4), size DECIMAL(18,2))[],
    asks           STRUCT(price DECIMAL(6,4), size DECIMAL(18,2))[],
    bid_depth      DECIMAL(18,2), ask_depth DECIMAL(18,2),
    best_bid       DECIMAL(6,4),  best_ask  DECIMAL(6,4)
);

-- What we were watching, and when. Heartbeats, not sessions.
CREATE TABLE coverage (
    observed_at    TIMESTAMP NOT NULL,
    day            DATE NOT NULL,
    connected      BOOLEAN,
    tickers        BIGINT,               -- how many were subscribed
    dropped_rows   BIGINT                -- spool drops, cumulative
);

-- Labels, from REST.
CREATE TABLE settlements (
    ticker            VARCHAR NOT NULL,
    event_ticker      VARCHAR,
    series            VARCHAR NOT NULL,
    result            VARCHAR, settled_yes BOOLEAN,
    expiration_value  DOUBLE,            -- realised underlying, per event
    close_time        TIMESTAMP, expiration_time TIMESTAMP,
    status            VARCHAR,
    captured_at       TIMESTAMP NOT NULL
);

-- Dimension, from REST. MERGE INTO on ticker.
CREATE TABLE markets (
    ticker VARCHAR NOT NULL, series VARCHAR NOT NULL, event_ticker VARCHAR,
    title VARCHAR, yes_sub_title VARCHAR, strike DOUBLE, strike_type VARCHAR,
    category VARCHAR, open_time TIMESTAMP, close_time TIMESTAMP,
    expiration_time TIMESTAMP, first_seen TIMESTAMP NOT NULL,
    last_seen TIMESTAMP NOT NULL
);

-- Our own model output, so the model can be scored against what happened.
CREATE TABLE posteriors (
    fitted_at TIMESTAMP NOT NULL, data_at TIMESTAMP,
    series VARCHAR NOT NULL, event_close_time TIMESTAMP,
    model VARCHAR NOT NULL, ok BOOLEAN,
    r_hat_max DOUBLE, divergences INTEGER, ess_bulk_min DOUBLE,
    median DOUBLE, sigma DOUBLE,
    curve STRUCT(strike DOUBLE, mean DOUBLE, lo DOUBLE, hi DOUBLE)[]
);
```

```sql
-- Every execution, as observed. The one thing a candle cannot give you.
CREATE TABLE trades (
    exchange_ts        TIMESTAMP NOT NULL,   -- Kalshi's ts_ms
    observed_at        TIMESTAMP NOT NULL,
    day                DATE NOT NULL,
    series             VARCHAR NOT NULL,
    ticker             VARCHAR NOT NULL,
    trade_id           VARCHAR NOT NULL,     -- Kalshi's uuid, for replay resolution
    yes_price          DECIMAL(6,4),
    no_price           DECIMAL(6,4),
    contracts          DECIMAL(18,2),
    taker_side         VARCHAR,              -- yes | no: who crossed
    taker_outcome_side VARCHAR,
    taker_book_side    VARCHAR,              -- bid | ask: which side was consumed
    is_block_trade     BOOLEAN               -- negotiated, not off the open book
);
```

### Why `trades` is the most valuable table here

A quote says what the book *offered*. A settlement says how it *ended*. Only a
trade says somebody crossed the spread, in which direction, and how big — and
Kalshi's candles reduce a minute of that to a single volume number, discarding
the direction entirely. That is the difference between "500 contracts traded"
and "500 contracts were *lifted*", and no amount of OHLC gets you back to it.

Measured in the first minutes of recording: `KXBTCD` ran 49.1% yes-aggressor
across 84 fills, which is what a liquid two-sided market looks like, while a
baseball market ran **99.8% yes-aggressor across 12,121 contracts**. Both are
invisible in a candle.

`contracts`, not `count`: the column would otherwise be parsed as a function
call wherever the name is not quoted.

Append-only, never deduplicated on content. Two fills can agree on price, size
and millisecond and still be two separate trades — `trade_id` is what tells
them apart. It is stored rather than enforced as a merge key so that a replay
after a reconnect can be resolved at query time, instead of paying a file
rewrite on every batch to defend against something that may never happen.

### Why `coverage` earns its place, and why heartbeats

The ingest reconnects every 15 minutes by design and on every error. During a
reconnect we see nothing. A model trained on this archive cannot tell a quiet
market from a disconnected collector unless we write down which it was, and
that distinction is the difference between a dataset and a pile of rows.

It records heartbeats rather than session start/end pairs. A row written when a
session *ends* is lost exactly when it matters most — a crash never gets to
write it, so the archive would look fully covered right up to the outage. A
heartbeat that simply stops is itself the record of the gap, and it needs
nothing to go right at the worst possible moment. The first implementation
wrote sessions; the coverage table came back empty, which is how this was
found.

### Why two timestamps

`exchange_ts` is Kalshi's stamp; `observed_at` is ours. The difference is feed
latency from our vantage point, which nobody else can measure for us. It also
makes gaps and reordering visible instead of silently smoothed away.

It is not *pure* latency, and the trades feed makes that obvious: the median
`observed_at - exchange_ts` is **-48ms**, so our clock reads behind Kalshi's by
about that much and some rows appear to arrive before they were stamped. The
range measured was -51ms to +159ms. Storing both stamps is what lets the offset
be estimated and removed later; storing only the difference would have baked a
clock-skew constant into the archive forever.

## Partitioning: `(day, series)`, not `(day, ticker)`

Measured, because the instinct to partition by market is strong and wrong.
288,000 rows, 200 markets, 4 series, 24 hourly flushes:

| Partitioning | Files | On disk | Ingest | 1 market | 1 series | Full scan |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `day, series` | **96** | **0.71 MB** | 0.6 s | 10.9 ms | 8.9 ms | 12.6 ms |
| `day, ticker` | 4,800 | 9.3 MB | 5.0 s | 11.3 ms | 65.4 ms | 184.7 ms |

The same data takes **13x more space** partitioned by ticker, because tiny
Parquet files have no dictionary to share and per-file overhead dominates. It is
not even faster for the single-market lookup it was supposed to help — row-group
statistics already prune that well.

The cause is multiplicative: **files ≈ flushes × partitions with data.** At 464
markets and a 60-second flush that is 1,440 × 464 files a day. By series it is
1,440 × 7.

Two follow-ups worth knowing:

- **Compaction fixes it after the fact**, and is required either way.
  `ducklake_merge_adjacent_files` took the ticker-partitioned lake from 4,800
  files / 9.3 MB to 200 files / 1.2 MB in 1.7 s, and the full scan from 184.7 ms
  to 13.9 ms. Even compacted it is still worse than `(day, series)` at 0.71 MB.
- **Sorting by ticker inside the file is marginal** — 10.5 ms against 11.6 ms.
  Not worth designing around at this scale.

So: partition `(day, series)`, run compaction on a schedule, and let row-group
statistics handle per-market pruning.

## The interface

Same shape as the Bayesian sidecar, deliberately — one pattern to learn:

```
server  --writes-->  /workdir/analytics/in/<table>/<batch_id>.ndjson
sink    --claims-->  /workdir/analytics/working/...
sink    --INSERT-->  DuckLake  (data + ledger row, one transaction)
sink    --deletes->  the claim
```

**NDJSON, not Parquet.** Emitting Parquet from Go means a new dependency;
`encoding/json` is stdlib and DuckDB reads NDJSON natively via
`read_json_auto`. The file is local and deleted after ingest, so its size on
disk is irrelevant. Keep the format conversion on the side that already has
DuckDB.

**Exactly-once via a ledger.** DuckLake has no primary keys, so a retry after a
crash would duplicate rows. Verified: a transaction touching two tables produces
exactly one snapshot, and rollback leaves nothing behind. The sink writes data
and a `_batches` row in one transaction and skips batches already present.

```sql
CREATE TABLE _batches (
    batch_id VARCHAR NOT NULL, table_name VARCHAR NOT NULL,
    rows BIGINT, ingested_at TIMESTAMP NOT NULL
);
```

Note the difference from the Bayesian worker, which *drops* a result it cannot
deliver because a quote ladder goes stale in seconds. Observations are the
opposite: nothing can reproduce them, so the sink retries a failed batch
forever and the server's bounded spool is what limits the damage.

**The spool is capped by the server, not by the volume.** `emptyDir` enforces
its limit by evicting the pod — which would take the dashboard down to protect
the analytics, exactly backwards. So the server tracks spool bytes, refuses to
write past `ANALYTICS_SPOOL_MAX_MB`, counts what it dropped, and logs it at
ERROR. The volume's own `sizeLimit` sits well above as a backstop. Verified: with
a 2 MB cap and a pre-filled spool the server dropped 354 rows and the directory
did not grow.

## Configuration

Local and production differ only in the ATTACH string:

```bash
# Local prototype
LAKE_CATALOG=ducklake:analytics.ducklake
LAKE_DATA_PATH=./lake_data/

# Production
LAKE_CATALOG="ducklake:postgres:host=... dbname=kalshi_lake user=... password=..."
LAKE_DATA_PATH=s3://kalshi-lake/data/
LAKE_S3_ENDPOINT= / LAKE_S3_ACCESS_KEY= / LAKE_S3_SECRET_KEY=
```

## Volume

Derived from measurements on the live feed:

| Table | Rows/day | Basis |
| --- | ---: | --- |
| `quotes` | ~2.6M | 62 ticker events/s for 464 markets, deduped on change |
| `books` | ~670k | 464 markets x 1 snapshot/min |
| `trades` | ~273k | 3.16 trades/s measured across the 454-market watchlist |
| `settlements` | ~2.5k per series | one per settled market |
| `coverage` | ~100 | one row per connection, ~96/day at 15-minute resync |

At the compression seen in the partitioning test, `quotes` should land in the
low hundreds of MB per day. A year is then tens of GB — fine on object storage,
and the only table large enough to need a retention conversation.

## Open questions

1. **Which markets?** The current watchlist is chosen for what is interesting to
   *look at*, which is not the same as what is useful to learn from. This is the
   decision with the longest half-life: an archive of the wrong markets cannot
   be fixed retroactively.
2. **Book snapshot cadence.** Every 60s is a guess. If depth matters at the
   second scale, 60s throws away the signal; if it matters at the minute scale,
   faster is waste.
3. **`trade` channel volume.** Unmeasured. Worth a 60-second subscribe before
   committing to a schema.
4. **Retention on `quotes`.** Keep everything, or thin older data once its
   information is captured in derived features?
5. **Backpressure policy.** What should the server do when the sink is down for
   an hour — block, spill to disk with a cap, or drop with a loud counter?

## Loading: append vs upsert

Facts are appended; dimensions are upserted with `MERGE INTO` on `ticker`.

The harvester re-sees a settled market for as long as it stays in Kalshi's
listing — about two days — so appending would pile up duplicates that every
downstream query then has to defend against. An in-memory seen-set suppresses
unchanged repeats, but it is memory only: a restart re-emits, which the MERGE
absorbs. Two mechanisms for the same guarantee, because the cheap one is not
durable and the durable one is not free.

`MERGE` has no defined behaviour when the same key appears twice on the
right-hand side, and one batch can easily carry a market twice, so the source is
deduplicated with `QUALIFY row_number() ... ORDER BY captured_at DESC` first.

## Build order

1. ~~`coverage` + `quotes`~~ — done.
2. ~~`settlements` + `markets`~~ — done. The archive is now labelled.
3. **`books`, then `trades`.** Both need a cadence/volume decision first.
4. **`posteriors`.** Trivially small, already produced, makes the model
   scoreable.

Note the lag before this pays off: labels only exist for markets that have
settled, so a quote recorded today becomes trainable when its market closes.
For the hourly crypto ladders that is within the hour; for a Super Bowl market
it is months. That is the shape of the asset.
