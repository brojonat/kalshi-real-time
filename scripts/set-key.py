#!/usr/bin/env python3
"""Install a Kalshi credential into .env and .env.prod.

The key id and the private key are one credential and always change together,
so this sets both. Setting only the key -- which an earlier version of this
script did -- leaves the id behind and produces a 401 that looks like a bad key
rather than a mismatched pair.
"""
import base64
import pathlib
import sys

ENV_FILES = (".env", ".env.prod")


def main() -> int:
    pem_path = pathlib.Path(sys.argv[1]).expanduser()
    key_id = sys.argv[2] if len(sys.argv) > 2 and sys.argv[2] else None

    pem = pem_path.read_bytes()
    if b"-----BEGIN" not in pem:
        print(f"{pem_path} does not look like a PEM", file=sys.stderr)
        return 1
    encoded = base64.b64encode(pem).decode()

    # Without an explicit id, take whichever the env files already agree on --
    # and refuse to guess when they disagree, because guessing wrong is a 401
    # in production.
    if key_id is None:
        ids = {f: read_value(f, "KALSHI_KEY_ID") for f in ENV_FILES}
        distinct = {v for v in ids.values() if v}
        if len(distinct) > 1:
            print("KALSHI_KEY_ID differs between env files:", file=sys.stderr)
            for f, v in ids.items():
                print(f"  {f}: {(v or '(unset)')[:13]}...", file=sys.stderr)
            print("pass ID=<key-id> to set both", file=sys.stderr)
            return 1
        key_id = distinct.pop() if distinct else None

    for f in ENV_FILES:
        p = pathlib.Path(f)
        kept = [
            line for line in p.read_text().splitlines()
            if line.split("=", 1)[0] not in ("KALSHI_PRIVATE_KEY", "KALSHI_KEY_ID")
        ]
        if key_id:
            kept.append(f"KALSHI_KEY_ID={key_id}")
        kept.append(f"KALSHI_PRIVATE_KEY={encoded}")
        p.write_text("\n".join(kept) + "\n")
        p.chmod(0o600)

    shown = f"{key_id[:13]}..." if key_id else "(unchanged)"
    print(f"  key id {shown} and private key written to {', '.join(ENV_FILES)}")
    print("  next: make smoke && make deploy")
    return 0


def read_value(path: str, key: str) -> str | None:
    for line in pathlib.Path(path).read_text().splitlines():
        if line.startswith(key + "="):
            return line.split("=", 1)[1]
    return None


if __name__ == "__main__":
    sys.exit(main())
