# Worker contract

The worker is a batch job in a container. It has no HTTP server, no Kalshi
credentials, and no knowledge of the exchange. It reads a job file, fits a
model, posts the result back, and forgets everything.

```
server  --writes-->  /workdir/in/<series>.json      (overwritten each cycle)
worker  --claims-->  /workdir/working/<series>.json (renamed before fitting)
worker  --POST---->  $SERVER_URL/api/posterior      (X-Worker-Token)
worker  --deletes->  the claim
```

**One file per series, overwritten.** Not one per cycle. Timestamped names let
jobs accumulate whenever the worker is slow or restarting, and the worker would
then fit a queue of stale ladders and post each as if it were current. A stable
name makes a backlog impossible: the inbox holds at most one pending job per
series, always the freshest.

**Claimed before fitting.** A fit takes seconds, and the server may overwrite
the inbox entry during that window. Renaming into `working/` first means the
overwrite lands as a new inbox entry for the next pass instead of being
discarded unfitted at the end of this one.

Everything the worker needs is in the job file. That is the whole interface.

## Input — `/workdir/in/<job_id>.json`

```json
{
  "job_id":     "KXBTCD-1757800000",
  "series":     "KXBTCD",
  "close_time": "2026-09-13T06:00:00Z",
  "created_at": "2026-09-13T06:00:00Z",
  "observations": [
    {"ticker": "KXBTCD-26SEP1302-T67599.99",
     "strike": 67600.0,
     "mid":    0.97,
     "bid":    0.96,
     "ask":    0.98}
  ]
}
```

`mid` is the market's implied probability that settlement lands at or above
`strike`. `bid`/`ask` bound it; their width is the observation noise. The server
excludes markets quoting neither side, so every observation carries information.

## Output — `POST $SERVER_URL/api/posterior`

```json
{
  "job_id":     "KXBTCD-1757800000",
  "series":     "KXBTCD",
  "close_time": "2026-09-13T06:00:00Z",
  "model":      "lognormal-cdf/v1",
  "fitted_at":  "2026-09-13T06:01:12Z",
  "data_at":    "2026-09-13T06:00:00Z",
  "elapsed_ms": 8300,
  "ok":         true,
  "diagnostics": {"r_hat_max": 1.003, "divergences": 0, "ess_bulk_min": 812},
  "params":     {"median": 77300.0, "sigma": 0.0123},
  "curve":  [{"strike": 67600.0, "mean": 0.971, "lo": 0.958, "hi": 0.982}],
  "edges":  [{"ticker": "KXBTCD-...", "strike": 67600.0,
              "market": 0.97, "model": 0.971, "edge_cents": 0.1,
              "prob_market_too_low": 0.54}]
}
```

`data_at` is the job's `created_at`, echoed back. `fitted_at` says when the
sampler ran; `data_at` says how old the quotes it ran on were. Reporting only
the former would let a stale ladder be presented as a fresh fit.

`ok` is the worker's own verdict on the fit. **A result with `ok: false` is
stored but never drawn** — MCMC that did not converge produces a confident,
wrong curve, and a dashboard that renders it is worse than one that renders
nothing. The server decides what to do with a bad fit; the worker's job is to
report honestly, not to hide it.

`curve` is the posterior CDF with a credible band, for plotting. `edges` is the
same information per contract, expressed as the thing a person actually wants:
where the model disagrees with the market, and how sure it is.

## Modes

Same image, two modes:

```bash
fit.py --watch    # default: poll /workdir/in, process, sleep (a sidecar)
fit.py --once     # process what is present, exit (a CronJob or a one-shot)
```

## Failure

A job that raises leaves a traceback in `/workdir/failed/` and the worker
continues.

A result that cannot be posted is **dropped**, after three quick attempts. This
is deliberate: a quote ladder is time-sensitive, the server being unreachable
means it is restarting, and by the time it is back a fresh job is worth more
than this one. Retrying would mean re-posting a stale fit stamped with the
current time — the failure this design exists to avoid.
