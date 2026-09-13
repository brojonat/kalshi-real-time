# Worker contract

The worker is a batch job in a container. It has no HTTP server, no Kalshi
credentials, and no knowledge of the exchange. It reads a job file, fits a
model, posts the result back, and forgets everything.

```
server  --writes-->  /workdir/in/<job_id>.json
worker  --reads--->  /workdir/in/<job_id>.json
worker  --POST---->  $SERVER_URL/api/posterior      (X-Worker-Token)
worker  --moves--->  /workdir/done/<job_id>.json
```

Everything the worker needs is in the job file. That is the whole interface.

## Input — `/workdir/in/<job_id>.json`

```json
{
  "job_id":     "KXBTCD-20260913T060000Z-1757800000",
  "series":     "KXBTCD",
  "close_time": "2026-09-13T06:00:00Z",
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
  "job_id":     "KXBTCD-20260913T060000Z-1757800000",
  "series":     "KXBTCD",
  "close_time": "2026-09-13T06:00:00Z",
  "model":      "lognormal-cdf/v1",
  "fitted_at":  "2026-09-13T06:01:12Z",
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

A job that raises is moved to `/workdir/failed/` with a `.error` sibling
containing the traceback, and the worker continues. A job that cannot be posted
is left in `/workdir/in/` to be retried on the next pass, so a server restart
does not lose work.
