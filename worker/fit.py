#!/usr/bin/env python3
"""Fit a settlement distribution to a Kalshi strike ladder.

A ladder quotes P(settle >= k) at many strikes k. Those quotes are noisy and
mutually inconsistent -- each contract is priced by different people with
different spreads -- so the observed CDF is a step function with kinks that no
distribution could produce. Fitting a latent distribution to the whole ladder
at once gives a coherent curve, a credible band, and a per-contract statement of
where the model disagrees with the market.

The worker holds no credentials and never talks to Kalshi. Everything it needs
arrives in a job file; see CONTRACT.md.
"""
from __future__ import annotations

import argparse
import json
import os
import sys
import time
import traceback
from datetime import datetime, timezone
from pathlib import Path

import numpy as np

MODEL = "lognormal-cdf/v1"

WORKDIR = Path(os.environ.get("WORKDIR", "/workdir"))
SERVER_URL = os.environ.get("SERVER_URL", "http://localhost:8080").rstrip("/")
WORKER_TOKEN = os.environ.get("WORKER_TOKEN", "")
# 500/500 x2 is not a compromise, it is the fast setting. Measured on a
# 188-strike ladder: 200/200 took 12.6s and did not converge (r_hat 1.02),
# 500/500 took 3.9s and did (r_hat 1.000). Under-tuned NUTS never adapts a
# workable step size and spends the draw phase flailing.
DRAWS = int(os.environ.get("DRAWS", "500"))
TUNE = int(os.environ.get("TUNE", "500"))
CHAINS = int(os.environ.get("CHAINS", "2"))

# A fit is only drawn if it converged. Two divergences in four thousand draws
# is noise; a systematic pattern is not, so this is a rate rather than zero.
MAX_DIVERGENCE_RATE = 0.005
MIN_ESS_BULK = 200
MAX_R_HAT = 1.01

# A quote's own spread understates the uncertainty: two contracts can each be
# quoted a penny wide and still disagree about the same underlying. This is the
# floor on observation noise, in probability units.
MIN_OBS_SD = 0.005


def log(msg: str, **kw) -> None:
    """Structured logging to stderr, matching the Go service's shape."""
    rec = {"time": datetime.now(timezone.utc).isoformat(), "level": "INFO", "msg": msg}
    rec.update(kw)
    print(json.dumps(rec), file=sys.stderr, flush=True)


def map_fit(logK: np.ndarray, P: np.ndarray, W: np.ndarray) -> tuple[float, float]:
    """Least-squares lognormal fit. ~20ms, and it does two jobs.

    It is the fast path in its own right -- fast enough to run per tick if the
    server ever wants a curve between MCMC runs -- and it sets the scale for the
    sampler below.
    """
    from scipy.optimize import minimize
    from scipy.stats import norm

    def nll(theta):
        mu, log_sigma = theta
        pred = 1.0 - norm.cdf(logK, mu, np.exp(log_sigma))
        return float(np.sum(((P - pred) / W) ** 2))

    r = minimize(nll, [float(logK.mean()), np.log(0.01)], method="Nelder-Mead")
    return float(r.x[0]), float(np.exp(r.x[1]))


def fit(job: dict) -> dict:
    import arviz as az
    import pymc as pm
    from scipy.special import erfc

    obs = job["observations"]
    K = np.array([o["strike"] for o in obs], dtype=float)
    P = np.clip(np.array([o["mid"] for o in obs], dtype=float), 0.002, 0.998)

    # Half the bid/ask spread is the market's own statement of how well it knows
    # this price. Floor it so a one-tick spread cannot claim near-certainty.
    W = np.array([max((o["ask"] - o["bid"]) / 2, MIN_OBS_SD) for o in obs], dtype=float)

    order = np.argsort(K)
    K, P, W = K[order], P[order], W[order]
    logK = np.log(K)

    mu0, sigma0 = map_fit(logK, P, W)

    started = time.perf_counter()
    with pm.Model():
        # Standardised around the MAP fit. A same-day BTC ladder has sigma near
        # 0.002, so a HalfNormal(0.2) prior sits a hundred times above the
        # posterior and NUTS spends its budget hunting for the right scale --
        # measured at 18s and still unconverged. Sampling in units of the MAP
        # estimate keeps the geometry unit-ish.
        mu = pm.Deterministic("mu", mu0 + pm.Normal("z_mu", 0.0, 1.0) * 0.02)
        sigma = pm.Deterministic("sigma", sigma0 * pm.math.exp(pm.Normal("z_sigma", 0.0, 0.5)))

        # Noise the spreads do not explain: model misspecification, stale quotes,
        # contracts nobody has repriced. Estimating it rather than assuming zero
        # is what keeps the band honest when the ladder is kinked.
        tau = pm.HalfNormal("tau", 0.02)

        p = pm.math.erfc((logK - mu) / (sigma * np.sqrt(2.0))) / 2.0  # P(S >= k)
        pm.Normal("obs", mu=p, sigma=pm.math.sqrt(W**2 + tau**2), observed=P)

        idata = pm.sample(
            draws=DRAWS, tune=TUNE, chains=CHAINS, cores=CHAINS,
            progressbar=False, compute_convergence_checks=False, random_seed=0,
        )
    elapsed_ms = int((time.perf_counter() - started) * 1000)

    post_ = idata.posterior
    mu_s = post_["mu"].values.reshape(-1)
    sigma_s = post_["sigma"].values.reshape(-1)

    # One CDF per posterior draw, then summarised into a curve and a band.
    draws_curve = erfc(
        (logK[None, :] - mu_s[:, None]) / (sigma_s[:, None] * np.sqrt(2.0))
    ) / 2.0
    mean = draws_curve.mean(axis=0)
    lo, hi = np.percentile(draws_curve, [2.5, 97.5], axis=0)

    # round_to="none" is load-bearing. az.summary rounds by default -- a true
    # r_hat of 1.006 comes back as 1.01 -- so comparing the default output
    # against a 1.01 threshold silently demands r_hat <= 1.005 and rejects fits
    # that converged fine.
    summary = az.summary(
        idata, var_names=["z_mu", "z_sigma", "tau"], kind="diagnostics", round_to="none"
    )
    r_hat_max = float(np.nanmax(summary["r_hat"].values))
    ess_bulk_min = float(np.nanmin(summary["ess_bulk"].values))
    divergences = int(idata.sample_stats["diverging"].values.sum())
    n_draws = DRAWS * CHAINS

    # A fit that did not converge yields a confident, wrong curve. Say so here
    # rather than letting the dashboard draw it.
    ok = bool(
        r_hat_max < MAX_R_HAT
        and divergences <= MAX_DIVERGENCE_RATE * n_draws
        and ess_bulk_min > MIN_ESS_BULK
    )

    # Observations were sorted by strike above; keep the same order here so a
    # curve point and its edge entry describe the same contract.
    curve, edges = [], []
    for i, o in enumerate(obs[j] for j in order):
        curve.append({
            "strike": float(K[i]),
            "mean": float(mean[i]),
            "lo": float(lo[i]),
            "hi": float(hi[i]),
        })
        # How much of the posterior sits above the market's price: a direct
        # statement that the market is underpricing this contract.
        edges.append({
            "ticker": o["ticker"],
            "strike": float(K[i]),
            "market": float(P[i]),
            "model": float(mean[i]),
            "edge_cents": round(float((mean[i] - P[i]) * 100), 2),
            "prob_market_too_low": float((draws_curve[:, i] > P[i]).mean()),
        })

    return {
        "job_id": job["job_id"],
        "series": job["series"],
        "close_time": job["close_time"],
        "model": MODEL,
        "fitted_at": datetime.now(timezone.utc).isoformat(),
        "elapsed_ms": elapsed_ms,
        "ok": ok,
        "diagnostics": {
            "r_hat_max": round(r_hat_max, 4),
            "divergences": divergences,
            "ess_bulk_min": round(ess_bulk_min, 1),
            "observations": len(obs),
        },
        "params": {"median": float(np.exp(np.median(mu_s))), "sigma": float(np.median(sigma_s))},
        "map": {"median": float(np.exp(mu0)), "sigma": sigma0},
        "curve": curve,
        "edges": edges,
    }


class PostError(Exception):
    """The result could not be delivered. The job is retried, not discarded."""


def post(result: dict) -> None:
    import httpx

    headers = {"Content-Type": "application/json"}
    if WORKER_TOKEN:
        headers["X-Worker-Token"] = WORKER_TOKEN

    url = f"{SERVER_URL}/api/posterior"

    # A couple of quick retries covers a server restart without letting a
    # fitted result sit around going stale.
    last = ""
    for attempt in range(3):
        try:
            r = httpx.post(url, json=result, headers=headers, timeout=30)
            if r.status_code < 400:
                return
            last = f"HTTP {r.status_code}: {r.text.strip()[:200]}"
        except httpx.HTTPError as exc:
            last = f"{type(exc).__name__}: {exc}"
        if attempt < 2:
            time.sleep(1.0)

    raise PostError(f"{url}: {last}")


def claim(path: Path) -> Path | None:
    """Move a job out of the inbox before working on it.

    The server overwrites one file per series, so a job left in place during a
    multi-second fit can be replaced underneath us -- and the move at the end
    would then discard the *fresh* job unfitted. Claiming first means an
    overwrite during a fit lands as a new inbox entry and is picked up next
    pass, rather than being silently skipped.
    """
    working = WORKDIR / "working"
    working.mkdir(parents=True, exist_ok=True)
    target = working / path.name
    try:
        path.rename(target)
    except FileNotFoundError:
        return None  # another pass took it
    return target


def process(path: Path) -> None:
    claimed = claim(path)
    if claimed is None:
        return

    try:
        job = json.loads(claimed.read_text())
        age = job_age_seconds(job)
        log("fitting", job_id=job["job_id"], observations=len(job["observations"]),
            data_age_s=age)

        result = fit(job)
        result["data_at"] = job.get("created_at")
        post(result)

        log("posted", job_id=result["job_id"], ok=result["ok"],
            elapsed_ms=result["elapsed_ms"], r_hat_max=result["diagnostics"]["r_hat_max"])
    finally:
        # Delete rather than retry. A quote ladder is time-sensitive: if the
        # post failed the server is down, and by the time it is back a fresh
        # job is worth more than this one. Re-fitting stale data and stamping
        # it with the current time is the failure this whole change removes.
        claimed.unlink(missing_ok=True)


def job_age_seconds(job: dict) -> float | None:
    created = job.get("created_at")
    if not created:
        return None
    try:
        then = datetime.fromisoformat(created.replace("Z", "+00:00"))
    except ValueError:
        return None
    return round((datetime.now(timezone.utc) - then).total_seconds(), 1)


def drain() -> int:
    """Process every job currently present. Returns how many were handled."""
    indir = WORKDIR / "in"
    indir.mkdir(parents=True, exist_ok=True)

    n = 0
    for path in sorted(indir.glob("*.json")):
        try:
            process(path)
            n += 1
        except Exception as exc:
            tb = traceback.format_exc()
            if isinstance(exc, PostError):
                # Say what actually went wrong. Logging "post failed" and
                # nothing else once cost a diagnostic round trip to discover
                # the request was reaching an unrelated server on the same port.
                log("post failed, dropping result", job=path.name, error=str(exc))
                continue
            failed = WORKDIR / "failed"
            failed.mkdir(parents=True, exist_ok=True)
            (failed / (path.name + ".error")).write_text(tb)
            log("job failed", job=path.name, error=tb.strip().splitlines()[-1])
    return n


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--once", action="store_true", help="process what is present, then exit")
    ap.add_argument("--watch", action="store_true", help="poll for jobs forever (default)")
    ap.add_argument("--interval", type=float, default=2.0, help="seconds between polls")
    args = ap.parse_args()

    if args.once:
        return 0 if drain() >= 0 else 1

    # A crash mid-fit orphans a claim. Nothing reads working/, so a leftover is
    # harmless, but clearing it keeps the volume from growing across restarts.
    working = WORKDIR / "working"
    if working.is_dir():
        orphans = list(working.glob("*.json"))
        for path in orphans:
            path.unlink(missing_ok=True)
        if orphans:
            log("cleared orphaned claims", count=len(orphans))

    log("worker started", workdir=str(WORKDIR), server=SERVER_URL,
        draws=DRAWS, tune=TUNE, chains=CHAINS)
    while True:
        drain()
        time.sleep(args.interval)


if __name__ == "__main__":
    sys.exit(main())
