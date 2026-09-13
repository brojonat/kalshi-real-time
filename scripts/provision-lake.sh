#!/usr/bin/env bash
#
# Provision the DuckLake backing store: an R2 bucket for Parquet, a PlanetScale
# Postgres database for the catalog.
#
# Secrets are written straight into .env.prod (gitignored) and never printed.
# The only thing this cannot do is mint an R2 S3 access key -- wrangler has no
# subcommand for it -- so that pair is added by hand at the end.
#
#   ./scripts/provision-lake.sh
set -euo pipefail

BUCKET="${BUCKET:-kalshi-lake}"
DB="${DB:-kalshi-lake}"
BRANCH="${BRANCH:-main}"
ENV_FILE="${ENV_FILE:-.env.prod}"

say() { printf '  %s\n' "$*" >&2; }
have() { command -v "$1" >/dev/null 2>&1; }

# --- preflight -------------------------------------------------------------
if ! npx --no-install wrangler whoami >/dev/null 2>&1; then
    echo "wrangler is not logged in. Run:  npx wrangler login" >&2; exit 1
fi
if ! pscale auth check --format json >/dev/null 2>&1; then
    echo "pscale is not logged in. Run:  pscale auth login" >&2; exit 1
fi

ORG="${ORG:-$(pscale org list --format json | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["name"])')}"
say "planetscale org: $ORG"

# --- R2 --------------------------------------------------------------------
if npx --no-install wrangler r2 bucket info "$BUCKET" >/dev/null 2>&1; then
    say "r2 bucket $BUCKET already exists"
else
    npx --no-install wrangler r2 bucket create "$BUCKET" >/dev/null
    say "r2 bucket $BUCKET created"
fi

ACCOUNT_ID="$(npx --no-install wrangler whoami 2>/dev/null \
    | grep -oE '[0-9a-f]{32}' | head -1)"
[ -n "$ACCOUNT_ID" ] || { echo "could not determine Cloudflare account id" >&2; exit 1; }

# --- PlanetScale -----------------------------------------------------------
if pscale database show "$DB" --org "$ORG" --format json >/dev/null 2>&1; then
    say "planetscale database $DB already exists"
else
    pscale database create "$DB" --org "$ORG" --format json >/dev/null
    say "planetscale database $DB created"
fi

say "waiting for branch $BRANCH to be ready"
for _ in $(seq 1 60); do
    ready="$(pscale branch list "$DB" --org "$ORG" --format json 2>/dev/null \
        | python3 -c "
import json,sys
try: bs=json.load(sys.stdin)
except Exception: print('false'); raise SystemExit
print(str(any(b.get('name')=='$BRANCH' and b.get('ready') for b in bs)).lower())" || echo false)"
    [ "$ready" = "true" ] && break
    sleep 5
done
[ "${ready:-false}" = "true" ] || { echo "branch $BRANCH never became ready" >&2; exit 1; }

# The DIRECT connection, not the PgBouncer one. DuckLake's catalog work uses
# transactions and prepared statements, which a pooler in transaction mode
# breaks in ways that surface as sporadic, confusing errors.
DSN="$(pscale role default "$DB" "$BRANCH" --org "$ORG" --format json \
    | python3 -c 'import json,sys; print(json.load(sys.stdin).get("database_url",""))')"
[ -n "$DSN" ] || { echo "could not read a database_url from pscale role default" >&2; exit 1; }

# --- write the env ---------------------------------------------------------
python3 - "$ENV_FILE" "$DSN" "$ACCOUNT_ID" "$BUCKET" <<'PY'
import sys, pathlib, urllib.parse
env, dsn, account, bucket = sys.argv[1:5]

u = urllib.parse.urlparse(dsn)
# DuckDB's postgres extension wants libpq keyword form, not a URL.
libpq = " ".join(filter(None, [
    f"host={u.hostname}" if u.hostname else "",
    f"port={u.port or 5432}",
    f"dbname={(u.path or '/').lstrip('/')}",
    f"user={urllib.parse.unquote(u.username or '')}",
    f"password={urllib.parse.unquote(u.password or '')}",
    "sslmode=require",
]))

values = {
    "LAKE_CATALOG": f"ducklake:postgres:{libpq}",
    "LAKE_DATA_PATH": f"s3://{bucket}/data/",
    "LAKE_S3_ENDPOINT": f"{account}.r2.cloudflarestorage.com",
}

path = pathlib.Path(env)
lines = path.read_text().splitlines() if path.exists() else []
kept = [l for l in lines if l.split("=", 1)[0] not in values]
kept += [f"{k}={v}" for k, v in values.items()]
path.write_text("\n".join(kept) + "\n")
path.chmod(0o600)
print("  wrote to " + env + ": " + ", ".join(values), file=sys.stderr)
PY

cat >&2 <<'NOTE'

  One thing left, and it cannot be scripted: wrangler has no command to mint an
  R2 S3 access key. Create one in the Cloudflare dashboard under
  R2 -> API -> Manage API Tokens (Object Read & Write, scoped to this bucket),
  then append the pair to .env.prod yourself:

      LAKE_S3_ACCESS_KEY=...
      LAKE_S3_SECRET_KEY=...

  Do not paste them into a chat -- .env.prod is gitignored and is read directly.
NOTE
