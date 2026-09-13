#!/usr/bin/env python3
"""Drain NDJSON batches from the spool into DuckLake.

A batch job, like the Bayesian worker: no HTTP server, no Kalshi credentials.
It reads files, loads them, deletes them.

It differs from that worker in one important way. The worker *drops* a result
it cannot deliver, because a quote ladder is stale within seconds and a fresh
one is coming. Observations are the opposite: nothing can reproduce them, so a
batch that fails to load is retried forever and the server's spool is what
bounds the damage.
"""
from __future__ import annotations

import argparse
import json
import re
import os
import sys
import time
import traceback
from datetime import datetime, timezone
from pathlib import Path

import duckdb

WORKDIR = Path(os.environ.get("ANALYTICS_WORKDIR", "/workdir/analytics"))
CATALOG = os.environ.get("LAKE_CATALOG", "ducklake:analytics.ducklake")
DATA_PATH = os.environ.get("LAKE_DATA_PATH", "./lake_data/")
COMPACT_EVERY = int(os.environ.get("LAKE_COMPACT_EVERY_S", "3600"))

# Partition by (day, series), never by ticker. Measured on 288k rows: by ticker
# the same data took 9.3MB across 4800 files against 0.71MB across 96, because
# tiny Parquet files share no dictionary -- and it was not even faster for the
# single-market lookup it was supposed to help. File count is
# flushes x partitions, so a high-cardinality key multiplies with the flush
# cadence.
TABLES = {
    "quotes": """
        CREATE TABLE IF NOT EXISTS lake.quotes (
            exchange_ts TIMESTAMP NOT NULL, observed_at TIMESTAMP NOT NULL,
            day DATE NOT NULL, series VARCHAR NOT NULL, ticker VARCHAR NOT NULL,
            yes_bid DECIMAL(6,4), yes_ask DECIMAL(6,4),
            yes_bid_size DECIMAL(18,2), yes_ask_size DECIMAL(18,2),
            last_price DECIMAL(6,4), volume DECIMAL(18,2),
            open_interest DECIMAL(18,2), dollar_volume BIGINT)""",
    "coverage": """
        CREATE TABLE IF NOT EXISTS lake.coverage (
            observed_at TIMESTAMP NOT NULL, day DATE NOT NULL,
            connected BOOLEAN, tickers BIGINT, dropped_rows BIGINT)""",
    # The labels. expiration_value is the realised value of the underlying and
    # is shared by every market in an event, so one number labels a whole
    # strike ladder.
    "settlements": """
        CREATE TABLE IF NOT EXISTS lake.settlements (
            ticker VARCHAR NOT NULL, event_ticker VARCHAR, series VARCHAR NOT NULL,
            result VARCHAR, settled_yes BOOLEAN, expiration_value DOUBLE,
            close_time TIMESTAMP, expiration_time TIMESTAMP, status VARCHAR,
            captured_at TIMESTAMP NOT NULL)""",
    # The dimension: what a ticker means. A quote is unusable without it.
    "markets": """
        CREATE TABLE IF NOT EXISTS lake.markets (
            ticker VARCHAR NOT NULL, series VARCHAR NOT NULL, event_ticker VARCHAR,
            title VARCHAR, yes_sub_title VARCHAR, strike DOUBLE, strike_type VARCHAR,
            open_time TIMESTAMP, close_time TIMESTAMP, expiration_time TIMESTAMP,
            captured_at TIMESTAMP NOT NULL)""",
}
PARTITIONS = {"quotes": "day, series", "coverage": "day",
              "settlements": "series", "markets": "series"}

# Facts are appended; dimensions are upserted on a key. A market settles once,
# and the harvester re-sees it for about two days, so appending settlements
# would pile up duplicates that every downstream query then has to defend
# against.
MERGE_KEY = {"settlements": "ticker", "markets": "ticker"}


def redact(dsn: str) -> str:
    """Strip credentials from a connection string before it is logged.

    Logging the catalog verbatim put a live Postgres password into container
    logs -- and the terminal of whoever was watching -- which is how a secret
    ends up somewhere it can never be taken back from.
    """
    out = re.sub(r"(password=)\S+", r"\1***", dsn)
    out = re.sub(r"(user=)\S+", r"\1***", out)
    # URL form too, in case the catalog is given as postgres://user:pw@host.
    return re.sub(r"://[^:/@]+:[^@]+@", "://***:***@", out)


def log(msg: str, **kw) -> None:
    rec = {"time": datetime.now(timezone.utc).isoformat(), "level": "INFO", "msg": msg}
    rec.update(kw)
    print(json.dumps(rec), file=sys.stderr, flush=True)


def connect() -> duckdb.DuckDBPyConnection:
    db = duckdb.connect()
    db.execute("INSTALL ducklake; LOAD ducklake;")

    if DATA_PATH.startswith("s3://"):
        db.execute("INSTALL httpfs; LOAD httpfs;")
        if os.environ.get("LAKE_S3_ACCESS_KEY"):
            parts = [
                "TYPE S3",
                f"KEY_ID '{os.environ['LAKE_S3_ACCESS_KEY']}'",
                f"SECRET '{os.environ['LAKE_S3_SECRET_KEY']}'",
                # R2 needs both of these and fails unhelpfully without them.
                # It serves no virtual-host-style bucket URLs, so path style is
                # required; and it ignores the region while the S3 client still
                # insists on one, for which 'auto' is R2's documented answer.
                "REGION 'auto'",
                "URL_STYLE 'path'",
            ]
            if os.environ.get("LAKE_S3_ENDPOINT"):
                parts.append(f"ENDPOINT '{os.environ['LAKE_S3_ENDPOINT']}'")
            db.execute(f"CREATE OR REPLACE SECRET lake_s3 ({', '.join(parts)})")

    if CATALOG.startswith("ducklake:postgres:"):
        db.execute("INSTALL postgres; LOAD postgres;")

    db.execute(f"ATTACH '{CATALOG}' AS lake (DATA_PATH '{DATA_PATH}')")
    db.execute("CALL lake.set_option('parquet_compression', 'zstd')")

    # The ledger is what makes loading exactly-once. DuckLake has no primary
    # keys, so a crash between INSERT and delete would otherwise duplicate rows
    # on the next pass.
    db.execute("""CREATE TABLE IF NOT EXISTS lake._batches (
        batch_id VARCHAR NOT NULL, table_name VARCHAR NOT NULL,
        rows BIGINT, ingested_at TIMESTAMP NOT NULL)""")

    for name, ddl in TABLES.items():
        db.execute(ddl)
        try:
            db.execute(f"ALTER TABLE lake.{name} SET PARTITIONED BY ({PARTITIONS[name]})")
        except duckdb.Error:
            pass  # already partitioned

    return db


def already_loaded(db, batch_id: str, table: str) -> bool:
    row = db.execute(
        "SELECT count(*) FROM lake._batches WHERE batch_id = ? AND table_name = ?",
        [batch_id, table],
    ).fetchone()
    return bool(row and row[0])


def load(db, path: Path, table: str) -> int:
    batch_id = path.stem

    if already_loaded(db, batch_id, table):
        log("batch already loaded, skipping", batch=batch_id, table=table)
        path.unlink(missing_ok=True)
        return 0

    columns = [c[1] for c in db.execute(f"PRAGMA table_info('lake.{table}')").fetchall()]
    select = ", ".join(columns)
    src = f"read_json_auto('{path}', format='newline_delimited')"
    key = MERGE_KEY.get(table)

    # Data and ledger in one transaction: verified that a DuckLake transaction
    # spanning two tables produces exactly one snapshot and rolls back cleanly,
    # so a crash can never leave rows loaded but unrecorded.
    db.execute("BEGIN")
    try:
        n = db.execute(f"SELECT count(*) FROM {src}").fetchone()[0]

        if key is None:
            db.execute(f"INSERT INTO lake.{table} SELECT {select} FROM {src}")
        else:
            # One row per key in the source, newest wins. MERGE has no defined
            # behaviour when the same key appears twice on the right-hand side,
            # and a single batch can easily carry a market twice.
            deduped = (
                f"(SELECT {select} FROM {src} "
                f"QUALIFY row_number() OVER (PARTITION BY {key} "
                f"ORDER BY captured_at DESC) = 1)"
            )
            sets = ", ".join(f"{c} = s.{c}" for c in columns if c != key)
            values = ", ".join(f"s.{c}" for c in columns)
            db.execute(f"""
                MERGE INTO lake.{table} AS t USING {deduped} AS s
                ON t.{key} = s.{key}
                WHEN MATCHED THEN UPDATE SET {sets}
                WHEN NOT MATCHED THEN INSERT VALUES ({values})""")

        db.execute(
            "INSERT INTO lake._batches VALUES (?, ?, ?, now())", [batch_id, table, n]
        )
        db.execute("COMMIT")
    except Exception:
        db.execute("ROLLBACK")
        raise

    path.unlink(missing_ok=True)
    return n


def drain(db) -> int:
    total = 0
    indir = WORKDIR / "in"
    if not indir.is_dir():
        return 0

    for table_dir in sorted(p for p in indir.iterdir() if p.is_dir()):
        table = table_dir.name
        if table not in TABLES:
            log("unknown table, leaving batches in place", table=table)
            continue

        for path in sorted(table_dir.glob("*.ndjson")):
            try:
                n = load(db, path, table)
                total += n
                if n:
                    log("loaded", table=table, batch=path.stem, rows=n)
            except Exception:
                # Leave the file. Observations cannot be reproduced, so the
                # only safe failure is to retry; the server's bounded spool is
                # what stops this from filling the volume.
                log("load failed, will retry", table=table, batch=path.stem,
                    error=traceback.format_exc().strip().splitlines()[-1])
    return total


def compact(db) -> None:
    """Merge small files. Required, not optional.

    File count is flushes x partitions, so a 30-second flush makes thousands of
    small Parquet files a day whatever the partition key. Measured: compaction
    took one test lake from 4800 files / 9.3MB to 200 files / 1.2MB in 1.7s,
    and a full scan from 184.7ms to 13.9ms.
    """
    t0 = time.perf_counter()
    db.execute("CALL ducklake_merge_adjacent_files('lake')")
    db.execute("CALL ducklake_expire_snapshots('lake', older_than => now() - INTERVAL '7 days')")
    db.execute("CALL ducklake_cleanup_old_files('lake', older_than => now() - INTERVAL '7 days')")
    log("compacted", seconds=round(time.perf_counter() - t0, 2))


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--once", action="store_true", help="drain what is present, then exit")
    ap.add_argument("--watch", action="store_true", help="poll forever (default)")
    ap.add_argument("--interval", type=float, default=10.0, help="seconds between polls")
    args = ap.parse_args()

    db = connect()
    log("sink started", workdir=str(WORKDIR), catalog=redact(CATALOG), data_path=DATA_PATH)

    if args.once:
        drain(db)
        compact(db)
        return 0

    last_compact = time.monotonic()
    while True:
        drain(db)
        if time.monotonic() - last_compact > COMPACT_EVERY:
            compact(db)
            last_compact = time.monotonic()
        time.sleep(args.interval)


if __name__ == "__main__":
    sys.exit(main())
