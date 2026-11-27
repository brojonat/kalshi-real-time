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
from datetime import datetime, timezone
from pathlib import Path

import duckdb

WORKDIR = Path(os.environ.get("ANALYTICS_WORKDIR", "/workdir/analytics"))
CATALOG = os.environ.get("LAKE_CATALOG", "ducklake:analytics.ducklake")
DATA_PATH = os.environ.get("LAKE_DATA_PATH", "./lake_data/")
# Compact often rather than thoroughly. The cost is dominated by per-file
# round trips to object storage, so a backlog is expensive in a way that scales
# with how long you let it build: the first hourly run merged ~2,000 files and
# blocked ingest for 895 seconds. Smaller, more frequent runs do the same total
# work in stalls short enough not to matter.
COMPACT_EVERY = int(os.environ.get("LAKE_COMPACT_EVERY_S", "900"))
# Every report reads catalog metadata over the network, and the catalog is a
# managed Postgres that bills for egress. The page calls a report stale at five
# minutes, so two is plenty.
REPORT_EVERY = int(os.environ.get("LAKE_REPORT_EVERY_S", "120"))
# How long a table that failed to load waits before it is tried again. Retrying
# every poll turned one malformed batch into a week of the sink re-reading the
# catalog as fast as it could, which is what the egress bill was made of.
RETRY_AFTER = int(os.environ.get("LAKE_RETRY_AFTER_S", "300"))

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
    # Executions. Append-only and never deduplicated on content: two fills can
    # agree on price, size and millisecond and still be two trades, which is
    # what trade_id is for. It is carried rather than enforced as a key so a
    # replay after a reconnect can be resolved at query time -- MERGE here would
    # cost a rewrite per batch to defend against something that may never happen.
    "trades": """
        CREATE TABLE IF NOT EXISTS lake.trades (
            exchange_ts TIMESTAMP NOT NULL, observed_at TIMESTAMP NOT NULL,
            day DATE NOT NULL, series VARCHAR NOT NULL, ticker VARCHAR NOT NULL,
            trade_id VARCHAR NOT NULL,
            yes_price DECIMAL(6,4), no_price DECIMAL(6,4), contracts DECIMAL(18,2),
            taker_side VARCHAR, taker_outcome_side VARCHAR,
            taker_book_side VARCHAR, is_block_trade BOOLEAN)""",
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
PARTITIONS = {"quotes": "day, series", "trades": "day, series", "coverage": "day",
              "settlements": "series", "markets": "series"}

# Facts are appended; dimensions are upserted on a key. A market settles once,
# and the harvester re-sees it for about two days, so appending settlements
# would pile up duplicates that every downstream query then has to defend
# against.
MERGE_KEY = {"settlements": "ticker", "markets": "ticker"}

# The timestamp column that says how fresh a table is.
NEWEST_COL = {
    "quotes": "observed_at", "trades": "observed_at", "coverage": "observed_at",
    "settlements": "captured_at", "markets": "captured_at",
}

# Newest timestamp seen per table, noticed while loading rather than queried.
# Asking the lake for max(observed_at) means scanning partitioned Parquet over
# object storage -- measured at 13-20 seconds for four tables, against 500ms for
# everything else combined. The batch is already open on local disk, so reading
# its maximum costs nothing.
NEWEST: dict[str, str] = {}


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


def to_utc_iso(value) -> str | None:
    """Normalise a timestamp to an RFC3339 string, whatever DuckDB handed back.

    The same column arrives as a datetime or as a string depending on how the
    batch was staged, and these columns are UTC but carry no offset either way.
    The server decodes this into a Go time.Time, which requires RFC3339: one
    offset-less timestamp fails the whole document, so the dashboard shows
    nothing rather than one blank column.
    """
    if value is None:
        return None
    if isinstance(value, str):
        try:
            value = datetime.fromisoformat(value)
        except ValueError:
            return None
    if not isinstance(value, datetime):
        return None
    if value.tzinfo is None:
        value = value.replace(tzinfo=timezone.utc)
    return value.isoformat()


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


def already_loaded(db, paths: list[Path], table: str) -> set[str]:
    """Which of these batches the ledger says are in already.

    One query for the whole set, not one per file. Every read of the ledger
    pulls its inlined rows out of the catalog -- measured at 2.9MB -- so asking
    per file cost 2.2GB for each pass over a backlog of 761 stuck batches.
    """
    return {
        r[0] for r in db.execute(
            "SELECT batch_id FROM lake._batches "
            "WHERE table_name = ? AND list_contains(?, batch_id)",
            [table, [p.stem for p in paths]],
        ).fetchall()
    }


def load(db, paths: list[Path], table: str) -> tuple[int, int]:
    """Load a set of spooled batches as a single write.

    One INSERT per batch file meant one Parquet file *per partition* per batch:
    with seven series that is seven files every flush, which is how `quotes`
    reached ~1,400 files an hour and gave compaction 15 minutes of work. Reading
    every pending batch in one statement collapses that to seven files per drain
    however many batches are waiting -- which matters most exactly when it is
    worst, catching up after a stall with dozens of batches queued.

    Exactly-once is unchanged: the ledger still records one row per batch id,
    written in the same transaction as the data, and `filename` is what lets a
    combined read still attribute rows to the batch they came from.
    """
    done = already_loaded(db, paths, table)
    fresh = []
    for path in paths:
        if path.stem in done:
            log("batch already loaded, skipping", batch=path.stem, table=table)
            path.unlink(missing_ok=True)
        else:
            fresh.append(path)
    if not fresh:
        return 0, 0

    info = db.execute(f"PRAGMA table_info('lake.{table}')").fetchall()
    columns = [c[1] for c in info]
    # Quote the identifiers: a column named for a SQL function (`count`) would
    # otherwise be parsed as a call, and the failure is a syntax error a long
    # way from the schema that caused it.
    select = ", ".join(f'"{c}"' for c in columns)
    files = ", ".join(f"'{p}'" for p in fresh)

    # Declare the columns instead of letting DuckDB infer them.
    #
    # read_json_auto samples the first 20,480 rows and fixes the types from
    # that. Once a markets batch grew past ~21k rows -- which happened the day
    # the watchlist went to 22 series -- a value beyond the sample no longer
    # matched the inferred type and the whole batch failed, retrying forever
    # and pinning itself in the spool. The schema is not a mystery: it is the
    # table we are about to insert into, so read it with those types and let
    # inference play no part.
    #
    # Timestamps are the exception: they are read as text and cast here, so an
    # empty string means NULL. Kalshi began sending `"expiration_time": ""`,
    # read_json rejects that as a timestamp, and because a load is every
    # pending batch at once, one such row stopped markets and settlements
    # loading for a week -- until the spool filled and quotes were dropped too.
    def is_ts(typ: str) -> bool:
        return typ.startswith("TIMESTAMP")

    spec = ", ".join(
        f"'{c[1]}': '{'VARCHAR' if is_ts(c[2]) else c[2]}'" for c in info)
    cast = ", ".join(
        f"CAST(NULLIF(\"{c[1]}\", '') AS {c[2]}) AS \"{c[1]}\"" if is_ts(c[2])
        else f'"{c[1]}"' for c in info)
    src = (f"(SELECT {cast}, filename FROM read_json([{files}], "
           f"format='newline_delimited', columns={{{spec}}}, filename=true))")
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
            # One row per key across the whole set, newest wins. MERGE has no
            # defined behaviour when the same key appears twice on the
            # right-hand side, and a market can easily recur across batches --
            # more easily now that several are merged at once.
            deduped = (
                f"(SELECT {select} FROM {src} "
                f"QUALIFY row_number() OVER (PARTITION BY {key} "
                f"ORDER BY captured_at DESC) = 1)"
            )
            sets = ", ".join(f'"{c}" = s."{c}"' for c in columns if c != key)
            values = ", ".join(f's."{c}"' for c in columns)
            # Update only when something other than the capture time moved.
            # The watchlist re-sends every market it streams on each refresh,
            # and updating unconditionally rewrote all of them every time:
            # `markets` reached 20,466 files of ~143 rows for ~20k markets, and
            # every one of those files is metadata the catalog serves on each
            # query. captured_at therefore means "last changed", not "last seen".
            changed = " OR ".join(
                f't."{c}" IS DISTINCT FROM s."{c}"'
                for c in columns if c not in (key, "captured_at"))
            db.execute(f"""
                MERGE INTO lake.{table} AS t USING {deduped} AS s
                ON t.{key} = s.{key}
                WHEN MATCHED AND ({changed}) THEN UPDATE SET {sets}
                WHEN NOT MATCHED THEN INSERT VALUES ({values})""")

        # One ledger row per batch, counted from the file each row came from.
        db.execute(rf"""
            INSERT INTO lake._batches
            SELECT regexp_extract(filename, '([^/]+)\.ndjson$', 1),
                   '{table}', count(*), now()
            FROM {src} GROUP BY 1""")
        db.execute("COMMIT")
    except Exception:
        db.execute("ROLLBACK")
        raise

    # Freshness is bookkeeping, and the data is already committed. Nothing here
    # may fail the load: an earlier version let an AttributeError escape this
    # block, so a batch that had committed fine was reported as failed, the
    # spool file was never unlinked, and the retry found the batch already in
    # the ledger. Catch everything, log it, carry on.
    col = NEWEST_COL.get(table)
    if col:
        try:
            iso = to_utc_iso(
                db.execute(f"SELECT max({col}) FROM {src}").fetchone()[0])
            if iso and (NEWEST.get(table) is None or iso > NEWEST[table]):
                NEWEST[table] = iso
        except Exception as exc:  # noqa: BLE001 - must not fail a loaded batch
            log("could not record freshness", level="ERROR",
                table=table, error=f"{type(exc).__name__}: {exc}")

    for path in fresh:
        path.unlink(missing_ok=True)
    return n, len(fresh)


def drain(db, retry_at: dict[str, float]) -> int:
    """Load whatever is waiting. A table that failed sits out until retry_at."""
    total = 0
    indir = WORKDIR / "in"
    if not indir.is_dir():
        return 0

    for table_dir in sorted(p for p in indir.iterdir() if p.is_dir()):
        table = table_dir.name
        if table not in TABLES:
            log("unknown table, leaving batches in place", table=table)
            continue

        if time.monotonic() < retry_at.get(table, 0):
            continue
        batches = sorted(table_dir.glob("*.ndjson"))
        if not batches:
            continue
        try:
            n, loaded = load(db, batches, table)
            retry_at.pop(table, None)
            total += n
            if n:
                log("loaded", table=table, batches=loaded, rows=n)
        except Exception as exc:  # noqa: BLE001 - any failure must be retried
            # Leave the files. Observations cannot be reproduced, so the only
            # safe failure is to retry; the server's bounded spool is what
            # stops this from filling the volume.
            #
            # Report the exception's own first line, not the last line of the
            # traceback: DuckDB parser and conversion errors end with a caret
            # pointing into the echoed SQL, so this used to log `error: "^"`
            # and say nothing at all about what went wrong.
            # Keep a few lines, not one. DuckDB puts the useful half of a JSON
            # error on the line *after* the summary -- the first version of
            # this logged the caret from the echoed SQL and said nothing, and
            # the second truncated away "Try increasing 'sample_size'", which
            # was the entire diagnosis.
            detail = " | ".join(str(exc).strip().splitlines()[:3])
            retry_at[table] = time.monotonic() + RETRY_AFTER
            log("load failed, will retry", table=table, batches=len(batches),
                retry_in_s=RETRY_AFTER, error=f"{type(exc).__name__}: {detail[:400]}")
    return total


def compact_bucket() -> int:
    """Which wall-clock window we are in. Changes on the boundary, for everyone.

    With the default hour this lands on the hour, because the epoch is
    UTC-aligned; a shorter setting divides the hour evenly.
    """
    return int(time.time() // COMPACT_EVERY)


def last_compaction(db) -> str | None:
    """When compaction last ran, according to the catalog rather than to us.

    Process-local state resets on every deploy, so the dashboard reported
    "never" no matter how long the archive had been running. DuckLake records
    the operation in the snapshot log, which outlives any one pod.
    """
    try:
        row = db.execute(f"""
            SELECT max(s.snapshot_time)::VARCHAR
            FROM {META}.ducklake_snapshot_changes c
            JOIN {META}.ducklake_snapshot s USING (snapshot_id)
            WHERE c.changes_made LIKE '%merge_adjacent%'""").fetchone()
    except duckdb.Error as e:
        log("could not read compaction history", level="ERROR", error=str(e))
        return None
    return to_utc_iso(row[0]) if row else None


def compact(db) -> None:
    """Merge small files. Required, not optional.

    File count is flushes x partitions, so a 30-second flush makes thousands of
    small Parquet files a day whatever the partition key. Measured: compaction
    took one test lake from 4800 files / 9.3MB to 200 files / 1.2MB in 1.7s,
    and a full scan from 184.7ms to 13.9ms.
    """
    # Say so on the way in. compact() used to log only on completion, so a
    # 15-minute run and a hung process looked identical from outside -- which
    # is exactly what happened the first time this ran for real.
    files = 0
    try:
        files = db.execute(
            f"SELECT count(*) FROM {META}.ducklake_data_file "
            "WHERE end_snapshot IS NULL").fetchone()[0]
    except duckdb.Error:
        pass
    log("compacting", files=files)

    t0 = time.perf_counter()
    # Move inlined rows out of the catalog and into Parquet. Rows left inlined
    # live in Postgres, so every read of them -- the batch ledger on each load,
    # coverage on each report -- is billed as catalog egress; the same bytes
    # from R2 are free.
    db.execute("CALL ducklake_flush_inlined_data('lake')")
    # Rewrite files that carry deletes. MERGE retires rows with delete files
    # rather than rewriting, and merge_adjacent will not touch a file that has
    # deletes, so without this an upserted table only grows.
    #
    # The threshold is low on purpose. At the default (0.95) only files that
    # were almost entirely superseded got rewritten, which left `markets` at
    # 3,846 files and 3,850 delete files -- and every MERGE scans all of them,
    # so upserting one 771-row batch took 11 minutes and stalled ingest behind
    # it. Upserts only rewrite rows that changed, so there is little to redo
    # here once the table is clean.
    db.execute("CALL ducklake_rewrite_data_files('lake', delete_threshold => 0.1)")
    db.execute("CALL ducklake_merge_adjacent_files('lake')")
    db.execute("CALL ducklake_expire_snapshots('lake', older_than => now() - INTERVAL '7 days')")
    db.execute("CALL ducklake_cleanup_old_files('lake', older_than => now() - INTERVAL '7 days')")
    after = files
    try:
        after = db.execute(
            f"SELECT count(*) FROM {META}.ducklake_data_file "
            "WHERE end_snapshot IS NULL").fetchone()[0]
    except duckdb.Error:
        pass
    log("compacted", seconds=round(time.perf_counter() - t0, 2),
        files_before=files, files_after=after)


# DuckLake keeps its own bookkeeping in a catalog named for the attach alias.
META = "__ducklake_metadata_lake"

# A stretch longer than this between heartbeats counts as a gap, and only the
# most recent handful are worth showing.
GAP_SECONDS = 180
GAP_LIMIT = 20


def _inlined_delete_tables(db) -> list[str]:
    """Names of the tables holding deletes against inlined rows.

    There is no registry for these the way there is for inlined data, so they
    have to be listed -- and how you list them depends on what is backing the
    catalog. `information_schema` does not exist on a DuckDB-file catalog, and
    `duckdb_tables()` cannot see through a Postgres attachment, so neither
    works for both and the backend has to be named explicitly.
    """
    if CATALOG.startswith("ducklake:postgres:"):
        sql = (f"SELECT table_name FROM {META}.information_schema.tables "
               "WHERE table_name LIKE 'ducklake_inlined_delete_%'")
    else:
        sql = ("SELECT table_name FROM duckdb_tables() "
               f"WHERE database_name = '{META}' "
               "AND table_name LIKE 'ducklake_inlined_delete_%'")
    try:
        return [r[0] for r in db.execute(sql).fetchall()]
    except duckdb.Error as e:
        log("could not list inlined delete tables", level="ERROR", error=str(e))
        return []


def _inlined_counts(db) -> tuple[dict[int, int], dict[int, int]]:
    """Rows DuckLake is holding in the catalog rather than in Parquet.

    Small writes are inlined into the catalog database and only flushed to
    object storage once enough accumulate. `coverage` is one row a minute, so it
    had never flushed: it owned zero Parquet files and reporting only on files
    left it missing from the dashboard entirely while it was ingesting fine.

    There is one inlined table per (table, schema version), plus a parallel set
    holding deletes against inlined rows. Counting them one query at a time cost
    5 seconds for ten tiny tables -- the catalog is a managed Postgres across a
    network, so the round trip dominates and the only thing worth optimising is
    how many of them there are. Hence one UNION ALL.
    """
    data: dict[int, int] = {}
    deletes: dict[int, int] = {}

    parts = [
        (tid, "data", name)
        for tid, name, _ in db.execute(
            f"SELECT * FROM {META}.ducklake_inlined_data_tables").fetchall()
    ]
    parts += [
        (int(name.rsplit("_", 1)[1]), "delete", name)
        for name in _inlined_delete_tables(db)
    ]
    if not parts:
        return data, deletes

    union = " UNION ALL ".join(
        f"SELECT {tid} AS table_id, '{kind}' AS kind, count(*) AS n FROM {META}.{name}"
        for tid, kind, name in parts)
    for tid, kind, n in db.execute(
            f"SELECT table_id, kind, sum(n) FROM ({union}) GROUP BY 1, 2").fetchall():
        target = data if kind == "data" else deletes
        target[tid] = target.get(tid, 0) + int(n)

    return data, deletes


def _newest_from_stats(db) -> dict[str, str]:
    """Newest timestamp per table, from DuckLake's table-level column statistics.

    NEWEST only knows about batches this process loaded, so after a restart the
    dimension tables -- which the harvester touches rarely -- report no
    freshness at all. Column stats survive restarts and cost no scan. They do
    not cover inlined rows, which is why both sources are used.

    Table-level, not per-file. The answer is the same -- checked against the
    live catalog -- but the per-file table has a row per file per column, and
    with a remote catalog the postgres scanner pulls all of it to join here:
    12MB a report, once a minute, for five timestamps. This one is 4KB.
    """
    out: dict[str, str] = {}
    try:
        rows = db.execute(f"""
            SELECT tb.table_name, max(s.max_value)
            FROM {META}.ducklake_table_column_stats s
            JOIN {META}.ducklake_table tb USING (table_id)
            JOIN {META}.ducklake_column c
              ON c.table_id = s.table_id AND c.column_id = s.column_id
            WHERE c.end_snapshot IS NULL
              AND c.column_name IN ('observed_at', 'captured_at')
            GROUP BY 1""").fetchall()
    except duckdb.Error as e:
        log("column stats unavailable", level="ERROR", error=str(e))
        return out

    for name, value in rows:
        iso = to_utc_iso(value)
        if iso:
            out[name] = iso
    return out


def lake_stats(db) -> dict:
    """Describe the archive well enough to tell working from stopped.

    The server cannot do this -- it holds no lake credentials by design -- so
    the side that can query reports, and the server renders.

    Everything here comes from catalog metadata rather than from the data.
    Counting rows and finding the newest timestamp by scanning cost 13-20
    seconds against object storage, which on a 60-second cadence is a large
    fraction of the sink's life spent describing itself instead of ingesting.
    The same numbers come out of metadata in well under a second.
    """
    started = time.perf_counter()
    inlined, inlined_deletes = _inlined_counts(db)
    from_stats = _newest_from_stats(db)

    # A row count has four parts, and three of them are easy to forget:
    # live Parquet rows, minus rows a delete file has retired, plus rows still
    # inlined in the catalog, minus deletes against those. MERGE does not
    # rewrite files -- it writes delete files -- so record_count alone reported
    # `markets` at 63037 rows when the table held 20393.
    rows = db.execute(f"""
        SELECT t.table_id, t.table_name,
               coalesce(d.files, 0), coalesce(d.records, 0),
               coalesce(d.bytes, 0), coalesce(d.partitions, 0),
               coalesce(x.deleted, 0)
        FROM {META}.ducklake_table t
        LEFT JOIN (SELECT table_id,
                          count(*)                     AS files,
                          sum(record_count)            AS records,
                          sum(file_size_bytes)         AS bytes,
                          count(DISTINCT partition_id) AS partitions
                   FROM {META}.ducklake_data_file
                   WHERE end_snapshot IS NULL GROUP BY 1) d USING (table_id)
        LEFT JOIN (SELECT table_id, sum(delete_count) AS deleted
                   FROM {META}.ducklake_delete_file
                   WHERE end_snapshot IS NULL GROUP BY 1) x USING (table_id)
        WHERE t.end_snapshot IS NULL""").fetchall()

    snapshots = db.execute(
        f"SELECT count(*) FROM {META}.ducklake_snapshot").fetchone()[0]

    tables = [
        {
            "name": name,
            "rows": int(records) - int(deleted)
                    + inlined.get(tid, 0) - inlined_deletes.get(tid, 0),
            "files": int(files),
            "bytes": int(n_bytes),
            "partitions": int(parts),
            "inlined": inlined.get(tid, 0),
            "newest": max(filter(None, (NEWEST.get(name), from_stats.get(name))),
                          default=None),
        }
        for tid, name, files, records, n_bytes, parts, deleted in rows
        if not name.startswith("_")
    ]
    tables.sort(key=lambda t: -t["rows"])

    # The one read worth paying for. coverage is a heartbeat a minute, so a
    # hole in it is the difference between a quiet market and a collector that
    # was not running -- which nothing else here can distinguish.
    #
    # Differenced here rather than with a SQL window function, because on this
    # table every way of narrowing the query made it slower: a `WHERE
    # observed_at > now() - INTERVAL 2 DAY` filter and an `ORDER BY ... LIMIT`
    # both took 3.6s against 1.0s for reading the column outright. The rows are
    # inlined in the catalog and the planner does no better than we do.
    gaps = []
    try:
        beats = sorted(
            r[0] for r in db.execute(
                "SELECT observed_at FROM lake.coverage").fetchall() if r[0])
        gaps = [
            {"from": a.isoformat(), "to": b.isoformat(),
             "seconds": (b - a).total_seconds()}
            for a, b in zip(beats, beats[1:])
            if (b - a).total_seconds() > GAP_SECONDS
        ][-GAP_LIMIT:][::-1]
    except duckdb.Error as e:
        log("coverage gap query failed", level="ERROR", error=str(e))

    return {
        "reported_at": datetime.now(timezone.utc).isoformat(),
        "catalog": redact(CATALOG),
        "data_path": DATA_PATH,
        "snapshots": snapshots,
        "last_compact": last_compaction(db),
        "query_ms": int((time.perf_counter() - started) * 1000),
        "tables": tables,
        "coverage_gaps": gaps,
    }


def report(stats: dict) -> None:
    """Leave the report in the shared workdir for the server to read.

    A file rather than a POST. The workdir is already the entire interface
    between these two containers, and the alternative meant giving a component
    whose contract is "read files, write to the lake" an HTTP client, a shared
    token and an authenticated endpoint -- to move a handful of numbers between
    two processes in the same pod.

    Write then rename, because the reader polls and a half-written file would
    parse as corrupt.

    The directory is created here rather than assumed. Both containers start at
    once and it is the server that creates the workdir, so the sink's first
    report -- the one that exists precisely so the dashboard is not blank right
    after a deploy -- lost that race and failed on every startup.
    """
    path = WORKDIR / "lake-stats.json"
    tmp = path.with_suffix(".tmp")
    WORKDIR.mkdir(parents=True, exist_ok=True)
    try:
        tmp.write_text(json.dumps(stats))
        tmp.replace(path)
        log("lake stats written", tables=len(stats.get("tables", [])),
            query_ms=stats.get("query_ms"), gaps=len(stats.get("coverage_gaps", [])))
    except OSError as exc:
        log("could not write lake stats", error=str(exc))


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--once", action="store_true", help="drain what is present, then exit")
    ap.add_argument("--watch", action="store_true", help="poll forever (default)")
    ap.add_argument("--interval", type=float, default=10.0, help="seconds between polls")
    args = ap.parse_args()

    db = connect()
    log("sink started", workdir=str(WORKDIR), catalog=redact(CATALOG), data_path=DATA_PATH)

    if args.once:
        drain(db, {})
        compact(db)
        report(lake_stats(db))
        return 0

    # Compact on wall-clock boundaries rather than on an interval measured from
    # startup. Every deploy restarts this process, so an "an hour after we
    # started" timer meant a pod that rarely lived a full hour never compacted
    # at all: 532 snapshots into the lake's life not one was a compaction,
    # while quotes accumulated 1.4k Parquet files. Bucketing wall-clock time
    # means whichever pod is alive at the boundary does the work, and restarts
    # cannot push it back. Starting from the current bucket rather than from
    # zero keeps a deploy from compacting on the way up.
    # Report before draining anything. The workdir is an emptyDir that starts
    # empty on every deploy, so until the first report lands the dashboard says
    # the sink has never run -- and a large backlog can hold the first drain
    # open for minutes, which is exactly when someone goes looking at it.
    try:
        report(lake_stats(db))
    except Exception as exc:  # noqa: BLE001 - never block startup on this
        log("initial lake stats failed", level="ERROR", error=str(exc)[:200])

    last_bucket = compact_bucket()
    last_report = time.monotonic()
    retry_at: dict[str, float] = {}
    while True:
        drain(db, retry_at)
        if compact_bucket() != last_bucket:
            compact(db)
            last_bucket = compact_bucket()
        if time.monotonic() - last_report > REPORT_EVERY:
            report(lake_stats(db))
            last_report = time.monotonic()
        time.sleep(args.interval)


if __name__ == "__main__":
    sys.exit(main())
