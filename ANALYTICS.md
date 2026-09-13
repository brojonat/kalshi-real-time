# Analytics sink — design

Status: **proposal**. Nothing here is built. The measurements are real; the
schema is not settled.

## What this is for

Training, not logging. That distinction decides almost everything below: a
logging store optimises for "what happened", a training store optimises for
"what can I learn from, and what is the label".

The label question is the one that matters, and Kalshi answers it well:

```
result:           "yes" | "no"
expiration_value: "77260.28"      <- the realised value of the underlying
```

`expiration_value` is per *event*, not per market, so one number labels an
entire ladder at once. Checked against 6,000 settled markets across KXBTCD and
KXETHD: `strike <= expiration_value` predicted settlement for **6,000 of
6,000**. The labels are exact and derivable, which means a posterior can be
scored against a realised draw (CRPS, log score) rather than only checked
against 188 independent binary outcomes.

## The finding that should shape the build

There are two sources of history, with very different properties.

**Harvested (REST).** Kalshi serves 1-minute candlesticks per market:
`/series/{s}/markets/{t}/candlesticks`, with OHLC for price, yes_bid and
yes_ask, plus volume and open interest. Verified on a settled market: 60
candles over its 1-hour lifetime, every one carrying volume. Combined with
`expiration_value`, **this is a labelled training set available today**, with no
waiting.

Caveat: the settled-market listing reaches back only about two days, so
history has to be harvested on a cadence or it is gone.

**Streamed (WebSocket).** Quote sizes, full order book depth, sub-minute
detail. None of it is in the REST API, so it can only be accumulated forward —
and it is unlabelled until the market settles.

**This inverts the obvious build order.** The tick sink is the exciting piece
and the less useful one: it produces unlabelled data that becomes trainable in
months. The harvester produces a labelled dataset on day one. Build the
harvester first.

## Tables

Two speeds, kept separate because they have different provenance, cadence and
trust. Prices are stored as `DECIMAL(6,4)` dollars — exactly as the API states
them — rather than as cents. The base layer should be lossless; cents belong in
a view.

### Harvested

```sql
-- Dimension. One row per market, MERGE INTO on ticker.
CREATE TABLE markets (
    ticker            VARCHAR NOT NULL,
    series            VARCHAR NOT NULL,
    event_ticker      VARCHAR,          -- the group sharing one expiration_value
    title             VARCHAR,
    yes_sub_title     VARCHAR,
    strike            DOUBLE,           -- parsed; NULL for named outcomes
    strike_type       VARCHAR,
    category          VARCHAR,
    open_time         TIMESTAMP,
    close_time        TIMESTAMP,
    expiration_time   TIMESTAMP,
    first_seen        TIMESTAMP NOT NULL,
    last_seen         TIMESTAMP NOT NULL
);

-- The labels.
CREATE TABLE settlements (
    ticker            VARCHAR NOT NULL,
    event_ticker      VARCHAR,
    series            VARCHAR NOT NULL,
    result            VARCHAR,          -- yes | no
    settled_yes       BOOLEAN,
    expiration_value  DOUBLE,           -- realised underlying, shared per event
    close_time        TIMESTAMP,
    expiration_time   TIMESTAMP,
    status            VARCHAR,          -- settled | finalized
    captured_at       TIMESTAMP NOT NULL
);

-- 1-minute bars, backfillable. The training base table.
CREATE TABLE candles (
    ts                TIMESTAMP NOT NULL,   -- end_period_ts
    ticker            VARCHAR NOT NULL,
    series            VARCHAR NOT NULL,
    price_open        DECIMAL(6,4), price_high DECIMAL(6,4),
    price_low         DECIMAL(6,4), price_close DECIMAL(6,4),
    price_mean        DECIMAL(6,4),
    bid_open          DECIMAL(6,4), bid_high  DECIMAL(6,4),
    bid_low           DECIMAL(6,4), bid_close DECIMAL(6,4),
    ask_open          DECIMAL(6,4), ask_high  DECIMAL(6,4),
    ask_low           DECIMAL(6,4), ask_close DECIMAL(6,4),
    volume            DECIMAL(18,2),
    open_interest     DECIMAL(18,2)
);
-- ALTER TABLE candles SET PARTITIONED BY (year(ts), month(ts));
```

### Streamed

```sql
-- One row per observed change. Quotes that move nothing are not rows.
CREATE TABLE quotes (
    ts                TIMESTAMP NOT NULL,
    ticker            VARCHAR NOT NULL,
    yes_bid           DECIMAL(6,4), yes_ask DECIMAL(6,4),
    yes_bid_size      DECIMAL(18,2), yes_ask_size DECIMAL(18,2),
    last_price        DECIMAL(6,4),
    volume            DECIMAL(18,2),
    open_interest     DECIMAL(18,2),
    dollar_volume     BIGINT
);
-- ALTER TABLE quotes SET PARTITIONED BY (year(ts), month(ts), day(ts));

-- Periodic full book snapshots. NOT the delta stream: deltas are replay-
-- dependent and we have measured them drifting (2 books in 20 crossed over
-- 7857 deltas). A snapshot is self-contained and cannot drift.
CREATE TABLE books (
    ts                TIMESTAMP NOT NULL,
    ticker            VARCHAR NOT NULL,
    bids              STRUCT(price DECIMAL(6,4), size DECIMAL(18,2))[],
    asks              STRUCT(price DECIMAL(6,4), size DECIMAL(18,2))[],
    bid_depth         DECIMAL(18,2),    -- precomputed, the common case
    ask_depth         DECIMAL(18,2),
    best_bid          DECIMAL(6,4),
    best_ask          DECIMAL(6,4)
);

-- Our own model output, so the model can be scored against what happened.
CREATE TABLE posteriors (
    fitted_at         TIMESTAMP NOT NULL,
    data_at           TIMESTAMP,
    series            VARCHAR NOT NULL,
    event_close_time  TIMESTAMP,
    model             VARCHAR NOT NULL,
    ok                BOOLEAN,
    r_hat_max         DOUBLE, divergences INTEGER, ess_bulk_min DOUBLE,
    median            DOUBLE, sigma DOUBLE,
    curve             STRUCT(strike DOUBLE, mean DOUBLE, lo DOUBLE, hi DOUBLE)[]
);
```

## The interface

The same shape as the Bayesian sidecar, deliberately — one pattern to learn:

```
server  --writes-->  /workdir/analytics/in/<table>/<batch_id>.ndjson
sink    --claims-->  /workdir/analytics/working/...
sink    --INSERT-->  DuckLake  (data + ledger row, one transaction)
sink    --deletes->  the claim
```

**NDJSON, not Parquet.** The server would need a Parquet writer dependency to
emit Parquet; `encoding/json` is stdlib and DuckDB reads NDJSON natively with
`read_json_auto`. The file is local and deleted after ingest, so its size on
disk does not matter. Keep the format conversion on the side that already has
DuckDB.

**Exactly-once via a ledger.** DuckLake has no primary keys, so a retry after a
crash would duplicate rows. Verified: a transaction touching two tables produces
exactly one snapshot, and rollback leaves nothing. So the sink writes the data
and a `_batches` row in one transaction, and skips any batch already in the
ledger. That is genuinely exactly-once, not approximately.

```sql
CREATE TABLE _batches (
    batch_id     VARCHAR NOT NULL,
    table_name   VARCHAR NOT NULL,
    rows         BIGINT,
    ingested_at  TIMESTAMP NOT NULL
);
```

## Configuration

Local prototype and production differ only in the ATTACH string:

```bash
# Local: DuckDB catalog, files on disk
LAKE_CATALOG=ducklake:analytics.ducklake
LAKE_DATA_PATH=./lake_data/

# Production: Postgres catalog, files on object storage
LAKE_CATALOG="ducklake:postgres:host=... dbname=kalshi_lake user=... password=..."
LAKE_DATA_PATH=s3://kalshi-lake/data/
LAKE_S3_ENDPOINT=...
LAKE_S3_ACCESS_KEY=...
LAKE_S3_SECRET_KEY=...
```

## Volume

Measured or derived from measurements, per day:

| Table | Rows/day | Basis |
| --- | ---: | --- |
| `candles` | ~150k per series, unfiltered | ~2,500 settled KXBTCD markets/day x 60 candles |
| `candles` filtered to volume > 0 | ~15–30k per series | most strikes never trade |
| `settlements` | ~2,500 per series | one per settled market |
| `quotes` | ~2.6M | 62 ticker events/s for 464 markets, deduped on change |
| `books` | ~670k | 464 markets x 1 snapshot/min |

`quotes` is the only table large enough to need thought. Day partitions and
zstd should keep it to a few hundred MB/day; if that is unwelcome, sampling
only the markets a model actually uses is the cheaper lever than compression.

## Open questions

1. **Which markets?** Everything in `KALSHI_SERIES`, or a curated training
   watchlist? The current watchlist is chosen for what is interesting to *look*
   at, which is not the same as what is useful to learn from.
2. **Retention on `quotes`.** Keep forever, or expire raw ticks after the
   candles for that period are harvested? `ducklake_expire_snapshots` makes this
   cheap either way.
3. **Book snapshot cadence.** Every 60s is a guess. The right number depends on
   whether depth is a feature at the minute scale or the second scale.
4. **The `trade` channel.** Actual executions are more informative than quotes
   for some models and we do not subscribe to it. Cheap to add, and it is the
   one data source that cannot be reconstructed from anything else.
5. **Backfill depth on day one.** The settled listing reaches back ~2 days. Is
   there a deeper source, or does the archive start the day the harvester does?

## Build order

1. **Harvester + `markets`/`settlements`/`candles`.** Labelled training data
   immediately; no dependency on the live path.
2. **`posteriors`.** Already produced, trivially small, makes the existing model
   scoreable.
3. **`quotes`, then `books`.** The parts that only pay off later.
