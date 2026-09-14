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

## A model that fits badly samples quickly

**What happened.** An early timing run put PyMC at 8.3s for this ladder, and
that number went into an architecture recommendation. The model had a sign
error -- `-(log(K) - mu)` -- so it fitted an increasing curve to a decreasing
one. The corrected model, with the same data and settings, would not converge in
ten minutes.

**Why it was surprising.** Nothing failed. The sampler ran, returned draws, and
reported a plausible elapsed time. A badly-fitting model has a flat, diffuse
posterior that NUTS crosses easily; a well-fitting one concentrates into a
narrow ridge that is genuinely hard to explore. **Fast sampling is weak evidence
that a model is wrong, not that it is right.**

**How to avoid it.** Never quote a sampling time without the diagnostics beside
it. r̂, divergences and ESS are what say whether the number means anything, and
they are free. The worker reports all three and refuses to have its output drawn
without them.

## PyTensor silently runs 200x slower without a C compiler

**What happened.** The worker appeared to hang: a ladder that samples in ~4s
took over ten minutes in the container.

**Why it was surprising.** The cause is one line of output --
`WARNING (pytensor.configdefaults): g++ not detected!` -- among pages of
sampler chatter, and it is a warning rather than an error. `python:3.12-slim`
has no compiler, so PyTensor quietly falls back to a pure-Python backend.
Setting `PYTENSOR_FLAGS=cxx=` to silence the warning makes it permanent, which
is the trap: the fix for the message is the cause of the slowness.

**How to avoid it.** Install `g++` in any image that runs PyMC, and assert it:
`pytensor.config.cxx != ""`. The worker Dockerfile does both.

## Under-tuned NUTS is slower, not faster

**What happened.** Cutting tuning to save time made sampling three times
slower. Measured on one 188-strike ladder: 200 draws / 200 tune took 12.6s and
did not converge (r̂ 1.02); 500/500 took 3.9s and did (r̂ 1.000).

**Why it was surprising.** Every other knob in this project trades work for
time linearly. Tuning does not: it is where NUTS adapts its step size and mass
matrix, and a sampler that never found a workable step size spends the draw
phase taking tiny steps and rejecting.

**How to avoid it.** Treat tuning as setup, not as a budget to trim. If
sampling is slow, look at the diagnostics before reaching for fewer draws.

## A prior on the wrong scale is a geometry problem, not a modelling one

**What happened.** `sigma ~ HalfNormal(0.2)` against a posterior concentrated
near 0.002 -- a hundred times smaller. NUTS spent its whole budget hunting for
the right order of magnitude: 18s and still unconverged.

**How to avoid it.** Fit the cheap thing first. A 22ms least-squares fit gives
the location and scale; sample in units of that (`sigma = sigma_map *
exp(z)`, `z ~ Normal(0, 0.5)`) so the sampler explores a unit-ish geometry.
The MAP fit pays for itself twice, since it is also fast enough to be the
between-samples fallback.

## A credible band can be correct and useless

**What happened.** The 95% band rendered on the implied-probability chart and
was invisible. Nothing was broken: with a hundred quoted strikes the posterior
is about 1.4c wide, which is three pixels on a 0-100c axis, on a curve that is
already near-vertical.

**Why it was surprising.** The band is the headline output of the whole
exercise, and it is real -- it just has no room on that axis.

**How to avoid it.** Plot the quantity on an axis where it is legible. The same
posterior as a residual -- model minus market, in cents, per strike -- fits a
+-3c axis and shows structure the CDF cannot: the market prices tails richer
than a lognormal, visible as green below the median and red above.

## A more specific bind wins, and containers see a different server

**What happened.** The worker got `404 page not found` posting to
`host.docker.internal:8080`, while the identical request from the host got the
correct `400`. The route was registered and the binary was current.

**Why it was surprising.** `GET /healthz` succeeded from the container, which
looked like proof it was talking to the right server. It was not: the body was
`ok`, and this server answers `{"status":"ok"}`. An unrelated local process was
bound to `127.0.0.1:8080` while this one binds the wildcard, and a specific bind
wins for traffic arriving on that address.

**How to avoid it.** When two clients disagree about the same URL, check *what
answered*, not just the status code -- a response body that does not match your
own handler is the tell. `lsof -nP -iTCP:8080 -sTCP:LISTEN` names the process.
This cannot happen in the pod, where the sidecar shares a network namespace
with one server.

## arviz rounds r-hat before you compare it

**What happened.** Every fit came back rejected with `r_hat_max` reported as
exactly `1.01`, three times running -- a suspiciously round number from a
statistic printed to four decimals.

**Why it was surprising.** `az.summary()` rounds its output by default, and the
knob that controls it (`round_to`) defaults to `None`, which means "use the
rcParam" rather than "do not round". A true r-hat of 1.006 comes back as 1.01,
so comparing the default output against a `< 1.01` threshold silently demands
r-hat <= 1.005 -- twice as strict as intended, rejecting fits that converged.

**How to avoid it.** Pass `round_to="none"` whenever a summary feeds a
comparison rather than a human. Verify with
`az.summary(d)['r_hat'].values` against
`az.summary(d, round_to='none')['r_hat'].values` -- one prints `[1.]` and the
other `[1.00226731]`.

## A timestamped job name is a queue you did not mean to build

**What happened.** Jobs were written as `<series>-<unix>.json`. Whenever the
worker was slow or restarting they accumulated, and it would later fit every
stale ladder in sequence -- each stamped `fitted_at: now` and posted as
current. The staleness note on the page would cheerfully report a
thirty-minute-old ladder as "fitted 2s ago".

**Why it was surprising.** Unique filenames look like plain hygiene. They
quietly turn a directory into an unbounded work queue, which is the wrong data
structure for anything time-sensitive: only the newest job has any value.

**How to avoid it.** One file per subject, overwritten. A backlog then cannot
form. And claim the file -- rename it into `working/` -- *before* the long
operation, or an overwrite landing mid-fit gets moved aside unfitted at the
end and that cycle is silently skipped.

## Partitioning by a high-cardinality key makes the data bigger, not faster

**What happened.** Partitioning a DuckLake table by `(day, ticker)` instead of
`(day, series)` made the same 288,000 rows take **13x more disk** -- 9.3 MB
against 0.71 MB -- with 4,800 files against 96, and an 8x slower ingest.

**Why it was surprising.** Partitioning by the thing you filter on is the
standard advice, and the single-market lookup it was meant to accelerate was not
even faster (11.3ms against 10.9ms): row-group statistics already prune that
well. The cost is multiplicative and easy to miss --
**files ≈ flushes x partitions with data** -- so a 60-second flush across 464
markets is 668,000 files a day. Tiny Parquet files also have no dictionary to
share, which is where the 13x size came from.

**How to avoid it.** Partition on something low-cardinality and stable, and let
row-group statistics handle the rest. Run `ducklake_merge_adjacent_files` on a
schedule regardless: it took the bad layout from 4,800 files / 9.3 MB to 200
files / 1.2 MB in 1.7s, and a full scan from 184.7ms to 13.9ms. Frequent small
writes need compaction whatever the partition key.

## Record coverage as heartbeats, not as sessions

**What happened.** The coverage table -- the record of when the collector was
actually watching -- came back empty after a successful run.

**Why it was surprising.** The code was correct: it wrote one row per
connection, at the end of the connection. Sessions last fifteen minutes, so a
short run simply never finished one. The deeper problem only becomes obvious
from there: a row written when a session *ends* is lost exactly when it matters
most. A crash, an OOM kill, a node reboot -- none of them get to write it, so
the archive would claim full coverage right up to the outage it failed to
record.

**How to avoid it.** Heartbeat instead. A row every minute saying "connected,
watching N markets" needs nothing to go right at the bad moment, and a
heartbeat that stops is itself the record of the gap. Any "write the summary at
the end" pattern has this shape; ask what happens if the end never comes.

## Rotating a key inside the session that leaked it can leak the new one

**What happened.** After a private key was exposed, the replacement was written
to the same path the old one had used -- `kalshi.pem` in the project root. The
harness had been tracking that file since it was first written earlier in the
session, so the moment it changed it printed the whole new key back into the
transcript. Nothing printed it deliberately; the tooling did, as a courtesy.

**Why it was surprising.** Every deliberate precaution held: the key arrived as
a file rather than pasted text, nothing echoed it, permissions were tightened,
gitignore covered it. The leak came through a channel that exists to be
helpful -- "this file you were working with has changed, here is the diff."

**How to avoid it.** Keep credentials at a path the session has never touched,
ideally outside the repository altogether (`~/.kalshi/prod.pem`), and refer to
them only by path. Never read, write, copy or move a key through a path the
tooling is tracking. The general rule is the same one that produced the
`redact()` helper a few hours earlier: assume anything touching a secret will
eventually display it, and arrange for there to be nothing to display.

## A stable secret name makes credential deploys a silent no-op

**What happened.** A new Kalshi key was written into `.env.prod`, `make deploy`
ran, and `kubectl rollout status` reported success -- but no new pod started.
The old one kept serving on the revoked key, and would have failed at its next
reconnect.

**Why it was surprising.** The deploy reported success because it *was*
successful: nothing had changed. `kustomization.yaml` sets
`disableNameSuffixHash: true` so the secret has a stable name, which means
regenerating it leaves the Deployment's pod template byte-identical. Kubernetes
rolls pods when the template changes, not when a secret's contents do. The
image tag is the git hash, so an uncommitted change does not alter it either --
two independent reasons for the same silent no-op.

**How to avoid it.** `make deploy` now always runs `kubectl rollout restart`.
Check the pod name and age after a deploy rather than trusting the rollout
message: identical name plus zero restarts means nothing happened. The comment
warning about this was already in `kustomization.yaml`, written by the same
person who then walked into it -- a comment is not a mechanism.

## Never put a secret on a command line, not even inside a check for secrets

**What happened.** To verify whether a private key had reached the session
transcript, the key's base64 was interpolated into a `python3 -c` string inside
a shell command. The decode raised, and Python's traceback printed the failing
source line -- the entire key -- into the transcript. The command whose only
purpose was to detect exposure caused it.

**Why it was surprising.** Every preceding step was careful: the key was read
with `openssl -noout`, fingerprinted by public half only, written by a script
that printed just the id prefix. The leak came from the error path, which no
amount of care about the success path prevents. Interpolated values appear in
tracebacks, in `set -x` output, in `ps`, in shell history, and in any error that
echoes its input.

**How to avoid it.** Secrets are passed by reference, never by value: an
environment variable the child reads itself, a file path, or stdin. Never an
argument, never string interpolation. To search for a secret without holding
one, write the needle to a file and use `grep -c -f needle.txt` so the value
never appears in a command. And prefer not to run the check at all -- rotating
is cheaper than proving a negative.

## An id and its key are one credential; never install half

**What happened.** A key rotation installed the new PEM but kept the old
`KALSHI_KEY_ID`, because the helper only took `PEM=` and quietly reused whatever
id the env files already had. Kalshi answered 401 with
`"details":"NOT_FOUND"` -- which reads like a bad or revoked key, not a
mismatched pair, so the obvious next move is to re-check the key that is
actually fine.

**Why it was surprising.** The helper existed specifically to make rotation
mechanical, and it did the visible half correctly. Defaulting to the existing
value looks like helpfulness; for a credential it is a silent misconfiguration.

**How to avoid it.** Refuse. `set-key` now requires `ID=<key-id>` and offers
`ID=keep` for the rare case where only the key material changed. A tool that
guesses at one half of a credential will eventually guess wrong, and the error
it produces will point somewhere else.

## Never log a connection string

**What happened.** The sink logged its DuckLake catalog at startup to say what
it had attached to. The catalog is a libpq string, so the first successful
connection printed a live Postgres password into the container logs and into
the terminal of whoever was watching.

**Why it was surprising.** The log line was written to be *helpful* -- knowing
which catalog a sink attached to is genuinely useful when something is
misconfigured. The secret is not an obvious field like `password=`; it is an
ordinary-looking config value that happens to contain one.

**How to avoid it.** Redact before logging, not after noticing:
`re.sub(r"(password=)\S+", r"\1***", dsn)` plus the URL form
`://user:pw@host`. `sink/load.py:redact()` does both. Then rotate, because a
secret in a log is a secret in every copy of that log. Treat any value that
could embed a credential -- DSNs, URLs, `Authorization` headers -- as
unloggable by default.

## PlanetScale Postgres roles cannot create schemas by default

**What happened.** DuckLake failed to initialise against a fresh PlanetScale
Postgres database: `permission denied for schema public` while creating
`ducklake_metadata`.

**Why it was surprising.** The connection worked, auth worked, TLS worked --
everything that usually fails had succeeded. Postgres 15 stopped granting
CREATE on `public` to non-owners, and PlanetScale's default branch role is not
the owner: `has_database_privilege(..., 'CREATE')` and
`has_schema_privilege(..., 'public', 'CREATE')` both come back false.

**How to avoid it.** DuckLake creates and alters its own metadata tables
continuously, so it needs DDL rights, not just DML -- `pg_write_all_data` is
not enough. Mint a role with
`pscale role create <db> <branch> <name> --inherited-roles postgres`. Note the
password is only shown at creation; recovering it later means
`pscale role reset ... --force`, and role IDs are longer than they look when
printed truncated.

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

## Counting rows in DuckLake from metadata takes four terms, not one

**What happened.** The lake dashboard asked `count(*)` per table and took
13-20 seconds, because that scans partitioned Parquet across object storage.
The metadata has the answer, so the query moved to
`sum(record_count)` over `ducklake_data_file` — which reported `markets` at
63,037 rows when the table held 20,393.

**Why it is surprising.** `MERGE INTO` does not rewrite data files. It writes
*delete files* alongside them, so the live Parquet still physically contains
superseded rows and `record_count` counts them. Separately, DuckLake *inlines*
small writes into the catalog database and only flushes to Parquet once enough
accumulate — so `coverage`, at one heartbeat a minute, had **zero** data files
despite ingesting correctly, and vanished from the dashboard entirely.

**How to avoid it.** A row count is four terms:

```
sum(ducklake_data_file.record_count)      where end_snapshot is null
  - sum(ducklake_delete_file.delete_count) where end_snapshot is null
  + rows in ducklake_inlined_data_<table>_<schema_version>
  - rows in ducklake_inlined_delete_<table>
```

Verified against `count(*)` inside one transaction: all four tables match
exactly. The `end_snapshot IS NULL` filter is what selects the live version;
without it you count history. Note the metadata lives in a *separate* attached
catalog named for the alias — `__ducklake_metadata_lake`, not `lake` — and
`ducklake_file_column_stats` will give you `max(timestamp)` per table without a
scan, which is how freshness is reported without paying for one.

## An `except duckdb.Error` around a wrong table name reports zeros forever

The files/bytes query referenced `lake.ducklake_data_file`, which does not
exist. It raised, the handler caught it, and the dashboard reported every table
as having zero files and zero bytes — for days — while looking entirely
healthy. A swallowed exception around a *query* hides typos in the query, not
just transient failures. Catch and **log**, or do not catch.

## On a remote catalog, the round trip is the query cost

Counting nine tiny inlined tables took **5,008ms** — about 500ms each, all of
it network latency to a managed Postgres. Folded into one `UNION ALL`, the same
counts took **1,092ms**. When the catalog is remote, optimise the *number* of
statements, not the work inside them.

Related, and backwards from the usual advice: narrowing the coverage query made
it slower. Reading the column outright took 1,024ms, while
`WHERE observed_at > now() - INTERVAL 2 DAY` took 3,601ms and
`ORDER BY observed_at DESC LIMIT 2880` took 3,641ms. The rows are inlined in
the catalog and the planner does no better than differencing them in Python.
Measure before adding a filter "for performance".

## A naive Python timestamp fails an entire Go document

**What happened.** The sink writes `lake-stats.json`; the server decodes it
into a struct with `time.Time` fields. DuckDB returns naive datetimes, and
`datetime.isoformat()` on a naive value emits no UTC offset.

**Why it is surprising.** Go's `time.Time` requires RFC3339. One offset-less
timestamp fails `json.Unmarshal` for the *whole document*, so the dashboard
showed "the sink has not reported yet" rather than one blank column — a
formatting detail presenting as a total outage.

**How to avoid it.** Stamp `tzinfo=timezone.utc` before `isoformat()` on
anything crossing a language boundary. `TestSinkReportDecodes` pins the
contract, since nothing type-checks a file passed between two containers.

## Bookkeeping after the commit must not be able to fail the commit

**What happened.** Freshness tracking ran after the load transaction committed:
read `max(observed_at)` from the staged batch, stash it in a dict. It was
wrapped in `except duckdb.Error`, which does not catch an `AttributeError` —
and `max()` returns a *string* rather than a datetime depending on how the
batch was staged. So `newest.tzinfo` raised, the exception escaped past
`path.unlink()`, and `load()` reported failure for a batch that had already
committed. The retry found it in the ledger and skipped it, correctly, but the
spool file was never removed on the first pass.

**Why it is surprising.** The data was fine and the ledger was fine. Only the
*reporting* was broken, and it presented as `load failed, will retry` on every
batch — a log that reads like data loss and is not.

**How to avoid it.** After the commit, catch `Exception` and log, never a
specific error class. And note this is the mirror image of the swallowed-error
entry above: too narrow a catch turns a cosmetic bug into an apparent failure,
too broad a catch around a *query* hides a typo forever. The distinction is
whether the work is load-bearing, not how confident you are in the code.

## A timer measured from process start never fires if you deploy often enough

**What happened.** Compaction was scheduled as "an hour after the sink starts",
and the sink restarts on every deploy. Deploying a few times an hour meant the
timer reset before it ever expired: **532 snapshots into the lake's life, not
one was a compaction**, while `quotes` accumulated 1,956 Parquet files for
154k rows.

**Why it is surprising.** Nothing failed. The code was correct, the interval
was configured, the logs were clean, and the work simply never happened. It was
only visible because the dashboard put "1.9k parquet files" next to "last
compaction never" — neither number is alarming alone.

**How to avoid it.** Schedule periodic maintenance on wall-clock buckets
(`int(time.time() // interval)`) rather than on elapsed time since startup.
Whichever process is alive at the boundary does the work, and restarts cannot
push it back. Initialise the bucket to the *current* one so a deploy does not
trigger the work on its way up.

Corollary: report "when did this last happen" from durable state, not from a
variable in the process. `last_compact` was process-local, so every deploy
reset the dashboard to "never" regardless of the truth. DuckLake records
compactions in its snapshot log as `merge_adjacent`, which outlives any pod.

## Catalog introspection is not portable across DuckLake backends

`information_schema` does not exist under a DuckDB-file catalog, and
`duckdb_tables()` cannot see through a Postgres attachment — it returns zero
rows rather than an error, which is the more dangerous half. So neither works
for both, and code that lists catalog tables has to branch on the backend.

This only surfaced because a local prototype lake was used to test something
unrelated. Production had been fine throughout; the local path, which the
README promises works, was broken on arrival.

## A CSS transition on a morphed element needs a stable id, or it animates lies

**What happened.** The order book depth chart drew one `<rect class="lvl">` per
price level with no `id`, and `.lvl` carries a `.12s` transition on `height`
and `y`. Bars appeared to collapse to zero and grow back on every redraw,
worst among the tallest bars at the edges of the price axis.

**Why it is surprising.** Nothing was wrong with the data, the render, or the
transition. Datastar morphs each frame into the live DOM, and elements without
an id are matched **by position**. The book changes shape constantly: when one
level fills, every rect after it shifts a slot and inherits a different price.
The transition then animates that reassignment as though the bar had moved --
so the smoother the animation, the more convincing the lie.

Measured over 71 consecutive production frames (~90 bars each). Bars jumping
more than 20px between frames: **0** keyed by id, **60** matched positionally.
More than 120px, on a plot only 142px tall: **0** against **12**. That last
number is the "drops to zero and grows back" the bug looked like.

**How to avoid it.** Give every transitioned element an id derived from what it
represents -- side and price here, the ticker elsewhere -- never from its index
in a list. Beware sorted lists especially: `outcomeChart` sorted rows by price
and keyed bars on the row index, so two outcomes swapping rank handed each
other's bars over and animated the widths across. An index is a rank, not an
identity.

The corollary is that this class of bug is invisible to tests that check
rendered output, and invisible to a screenshot, because every individual frame
is correct. What is wrong is the relationship between consecutive frames.

## Compaction cost scales with the backlog, so compact often, not thoroughly

**What happened.** The first compaction that ever ran in production merged
~2,000 small Parquet files and took **895 seconds**, during which ingest was
entirely stalled -- `drain()` and `compact()` share one loop. It worked
(`quotes` went from ~2,000 files to 7, holding 255,936 rows in 5.2MB) but a
15-minute hourly stall is not a working system.

**Why it is surprising.** The instinct is that compaction is expensive and
should therefore run rarely. The opposite is true: the cost is dominated by
per-file round trips to object storage, so it scales with how many files have
accumulated -- which is a function of how long you waited. Waiting longer makes
each run superlinearly more disruptive without reducing total work.

**How to avoid it.** Run it often enough that each run is trivial (15 minutes
here), and cut file *creation* at the source rather than only cleaning up
after it.

File count is `flushes x partitions`. Two levers, applied together:

- The spool flush interval was 30s, and each flush becomes one Parquet file per
  partition. With seven series that is ~840 files an hour for `quotes` alone.
  At 120s it is a quarter of that. The spool flushes on SIGTERM, so a deploy
  loses nothing and only an ungraceful kill can lose a buffer -- which bounds
  the risk at one interval.
- The sink loaded one batch file per `INSERT`, so pending batches multiplied
  files even when they could have been written together. Reading every pending
  batch in a single statement makes a drain cost one file per partition however
  many batches are queued -- which matters most when it is worst, catching up
  after a stall. `filename=true` on the read is what lets a combined load still
  write one ledger row per batch, so exactly-once is unchanged.

## Log the start of anything slow, not just the end

`compact()` logged only on completion, so a 15-minute run and a hung process
were indistinguishable from outside. A monitor watching for the completion line
sat silent for an hour and timed out with nothing to report, because the thing
it was watching for genuinely had not happened yet. Anything that can take
minutes should say so on the way in, and say what it is about to work on.

## `traceback.format_exc().splitlines()[-1]` is the caret, not the error

DuckDB parser and conversion errors end with the offending SQL and a caret line
pointing into it. Taking the last line of the traceback logged
`"error": "                    ^"` -- a failure report containing no
information whatsoever, which cost a debugging cycle to see past. Log
`f"{type(exc).__name__}: {str(exc).splitlines()[0]}"` instead.

## read_json_auto infers types from the first 20,480 rows, and then insists

**What happened.** The `markets` batch started failing with `JSON transform
error ... in line 21104` and retried forever, pinning 27MB in the spool and
blocking the dimension table. It began the day the watchlist went from 13 to 22
series, which pushed a harvest batch past ~21k rows for the first time.

**Why it is surprising.** The data was fine and every value was individually
valid — `try_cast(open_time AS TIMESTAMP)` returned non-null for all 71,843
rows. The problem is that `read_json_auto` samples the first 20,480 rows,
infers not just a *type* but a timestamp *format*, and then fails on anything
past the sample that does not match. Inferring over the whole file
(`sample_size=-1`) types `open_time` as VARCHAR; inferring over the default
sample types it TIMESTAMP. Same file, different answer, depending only on how
much of it was looked at.

So the bug is latent in any dataset where a rare shape sits beyond row 20,480 —
it appears when a batch grows, not when the data changes, which is what made it
show up on a deploy that only touched a config list.

**How to avoid it.** Do not infer a schema you already have. The sink now
passes `columns={...}` built from `PRAGMA table_info` of the destination table,
so `read_json` casts to the types being inserted into and inference plays no
part. Verified against the real 71,843-row batch that had been failing.

Worth noting what did *not* reproduce it: synthetic fixtures with an integer
strike widening to a float past the sample, and with second-precision
timestamps followed by a microsecond one, both load fine under the old path.
The minimal trigger was never isolated — the fix is justified by the real batch
loading, not by a reduction.

## Truncating an error message can throw away the diagnosis

This log line has now been wrong twice. First it used
`traceback.format_exc().splitlines()[-1]`, which for a DuckDB parser error is
the caret under the echoed SQL: `"error": "^"`. Fixing that to the exception's
*first* line then discarded `Try increasing 'sample_size'`, which was the entire
diagnosis of the bug above — DuckDB puts the summary on line one and the
actionable half underneath. It now keeps the first three lines.
