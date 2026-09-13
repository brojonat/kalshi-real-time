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

    # An id and a key are one credential. Installing a new key while silently
    # keeping the old id produces a 401 that reads like a bad key, so refuse
    # rather than guess. ID=keep is the explicit way to say the id is unchanged.
    ids = {f: read_value(f, "KALSHI_KEY_ID") for f in ENV_FILES}
    distinct = {v for v in ids.values() if v}

    if key_id == "keep":
        if len(distinct) > 1:
            print("ID=keep but the env files disagree:", file=sys.stderr)
            for f, v in ids.items():
                print(f"  {f}: {(v or '(unset)')[:13]}...", file=sys.stderr)
            return 1
        key_id = distinct.pop() if distinct else None
    elif key_id is None:
        current = (distinct.pop() if len(distinct) == 1 else None)
        print("refusing to install a key without its key id.", file=sys.stderr)
        print(f"  current id: {(current or '(unset)')[:13]}...", file=sys.stderr)
        print("  Kalshi issues a new id with every key, and pairing a new key", file=sys.stderr)
        print("  with an old id fails as an unhelpful 401.", file=sys.stderr)
        print("", file=sys.stderr)
        print("  make set-key PEM=... ID=<new-key-id>   # normal rotation", file=sys.stderr)
        print("  make set-key PEM=... ID=keep           # same id, re-encode only", file=sys.stderr)
        return 1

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
