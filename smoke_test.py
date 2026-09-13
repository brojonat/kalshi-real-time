#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.11"
# dependencies = ["httpx", "cryptography", "websockets"]
# ///
"""Smoke test connectivity to the Kalshi API.

Unauthenticated checks run always. If KALSHI_KEY_ID and KALSHI_PRIVATE_KEY_PATH
are set, signed REST + WebSocket checks run too.

    ./smoke_test.py                 # production
    ./smoke_test.py --env demo      # demo
    ./smoke_test.py --json          # machine-readable results on stdout
"""

import argparse
import asyncio
import base64
import json
import os
import sys
import time

import httpx
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding

ENVS = {
    "prod": {
        "rest": "https://external-api.kalshi.com/trade-api/v2",
        "ws": "wss://external-api-ws.kalshi.com/trade-api/ws/v2",
    },
    "demo": {
        "rest": "https://external-api.demo.kalshi.co/trade-api/v2",
        "ws": "wss://external-api-ws.demo.kalshi.co/trade-api/ws/v2",
    },
}

API_PREFIX = "/trade-api/v2"


def log(msg: str) -> None:
    print(msg, file=sys.stderr)


def load_private_key():
    """Read the key the same way the server does: env first, then a file.

    These used to disagree -- the server accepted KALSHI_PRIVATE_KEY while this
    only looked for a path -- so a correctly configured deployment made the
    smoke test quietly skip every signed check and still report success.
    """
    key_id = os.environ.get("KALSHI_KEY_ID")
    if not key_id:
        return None, None

    raw = os.environ.get("KALSHI_PRIVATE_KEY")
    if raw:
        # A PEM is multi-line and env files are not, so base64 is accepted too.
        pem = raw.encode() if "-----BEGIN" in raw else base64.b64decode(raw.strip())
        return key_id, serialization.load_pem_private_key(pem, password=None)

    path = os.environ.get("KALSHI_PRIVATE_KEY_PATH")
    if not path:
        return None, None
    with open(os.path.expanduser(path), "rb") as f:
        return key_id, serialization.load_pem_private_key(f.read(), password=None)


def auth_headers(key_id: str, key, method: str, path: str) -> dict[str, str]:
    """Sign timestamp_ms + METHOD + path (path from API root, no query string)."""
    ts = str(int(time.time() * 1000))
    msg = f"{ts}{method}{path}".encode()
    sig = key.sign(
        msg,
        padding.PSS(mgf=padding.MGF1(hashes.SHA256()), salt_length=padding.PSS.DIGEST_LENGTH),
        hashes.SHA256(),
    )
    return {
        "KALSHI-ACCESS-KEY": key_id,
        "KALSHI-ACCESS-TIMESTAMP": ts,
        "KALSHI-ACCESS-SIGNATURE": base64.b64encode(sig).decode(),
    }


def check(client: httpx.Client, name: str, path: str, params=None, headers=None) -> dict:
    started = time.monotonic()
    try:
        r = client.get(path, params=params, headers=headers or {})
        elapsed = round((time.monotonic() - started) * 1000)
        body = r.json() if r.headers.get("content-type", "").startswith("application/json") else {}
        ok = r.status_code == 200
        log(f"{'ok ' if ok else 'FAIL'} {name}: HTTP {r.status_code} in {elapsed}ms")
        if not ok:
            log(f"     {r.text[:300]}")
        return {"name": name, "ok": ok, "status": r.status_code, "ms": elapsed, "body": body}
    except Exception as e:  # noqa: BLE001 - smoke test, report anything
        elapsed = round((time.monotonic() - started) * 1000)
        log(f"FAIL {name}: {type(e).__name__}: {e}")
        return {"name": name, "ok": False, "error": f"{type(e).__name__}: {e}", "ms": elapsed}


async def check_ws(url: str, key_id: str, key) -> dict:
    import websockets

    # The WS path is /trade-api/ws/v2 -- it does NOT carry the /v2 that the
    # REST prefix does, and signing the REST-shaped path yields a 401.
    path = "/trade-api/ws/v2"
    started = time.monotonic()
    try:
        headers = auth_headers(key_id, key, "GET", path)
        async with websockets.connect(url, additional_headers=headers) as ws:
            await ws.send(json.dumps({"id": 1, "cmd": "subscribe", "params": {"channels": ["ticker"]}}))
            msg = json.loads(await asyncio.wait_for(ws.recv(), timeout=10))
            elapsed = round((time.monotonic() - started) * 1000)
            ok = msg.get("type") != "error"
            log(f"{'ok ' if ok else 'FAIL'} websocket subscribe: {msg.get('type')} in {elapsed}ms")
            return {"name": "websocket", "ok": ok, "ms": elapsed, "first_message": msg}
    except Exception as e:  # noqa: BLE001
        elapsed = round((time.monotonic() - started) * 1000)
        log(f"FAIL websocket: {type(e).__name__}: {e}")
        return {"name": "websocket", "ok": False, "error": f"{type(e).__name__}: {e}", "ms": elapsed}


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--env", choices=ENVS, default="prod")
    ap.add_argument("--json", action="store_true", help="dump full results as JSON on stdout")
    args = ap.parse_args()

    env = ENVS[args.env]
    log(f"--- kalshi smoke test [{args.env}] {env['rest']}")

    results = []
    with httpx.Client(base_url=env["rest"], timeout=15) as client:
        results.append(check(client, "exchange status", "/exchange/status"))
        results.append(check(client, "list markets", "/markets", params={"limit": 5, "status": "open"}))

        markets = next((r["body"].get("markets", []) for r in results if r["name"] == "list markets" and r["ok"]), [])
        if markets:
            ticker = markets[0]["ticker"]
            results.append(check(client, f"orderbook {ticker}", f"/markets/{ticker}/orderbook"))

        key_id, key = load_private_key()
        if key_id:
            log(f"--- credentials found (key id {key_id[:13]}...), running signed checks")
            path = f"{API_PREFIX}/portfolio/balance"
            results.append(
                check(client, "portfolio balance", "/portfolio/balance", headers=auth_headers(key_id, key, "GET", path))
            )
        else:
            log("--- no credentials (set KALSHI_KEY_ID and KALSHI_PRIVATE_KEY"
                " or KALSHI_PRIVATE_KEY_PATH), skipping signed checks")

    if key_id:
        results.append(asyncio.run(check_ws(env["ws"], key_id, key)))

    failed = [r for r in results if not r["ok"]]

    # A 401 here is almost always a mismatched pair rather than a bad key, and
    # Kalshi's "NOT_FOUND" detail points nowhere useful. Say what to check.
    if key_id and any(r.get("status") == 401 or "401" in str(r.get("error", "")) for r in results):
        log("")
        log(f"    The signed checks failed with the key id {key_id[:13]}...")
        log("    Kalshi issues a new key id with every key, so a new PEM paired")
        log("    with a previous id fails exactly like this. Check the id against")
        log("    the one shown next to this key in the Kalshi dashboard:")
        log("")
        log("        make set-key PEM=<path> ID=<key-id-from-dashboard>")
    if args.json:
        json.dump({"env": args.env, "results": results}, sys.stdout, indent=2)
        print()
    log(f"--- {len(results) - len(failed)}/{len(results)} checks passed")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
