#!/bin/bash
set -Eeuo pipefail

backup="${1:-}"
if [[ -z "$backup" || ! -s "$backup" ]]; then
  echo "Usage: $0 backups/<verified-backup>.dump" >&2
  exit 2
fi
# Verify before connecting to any database. Do not silently restore a dump
# with missing or corrupted integrity evidence.
if [[ ! -s "$backup.sha256" ]]; then
  echo "Missing backup SHA-256 sidecar: $backup.sha256" >&2
  exit 1
fi
expected="$(cat "$backup.sha256")"
actual="$(openssl dgst -sha256 -r "$backup" | awk '{print $1}')"
if [[ ! "$expected" =~ ^[0-9a-f]{64}$ || "$expected" != "$actual" ]]; then
  echo "Backup SHA-256 mismatch" >&2
  exit 1
fi
envfile="${LEDGER_ENV_FILE:-.env}"
if [[ ! -f "$envfile" ]]; then
  echo "Missing .env" >&2
  exit 1
fi
set -a
source "$envfile"
set +a

suffix="$(openssl rand -hex 4)"
restore_db="ledger_restore_test_$suffix"
created=0
cleanup() {
  if [[ "$created" == "1" ]]; then
    docker compose --env-file "$envfile" exec -T db env PGPASSWORD="$POSTGRES_PASSWORD" dropdb --host=127.0.0.1 --if-exists --force --username "$POSTGRES_USER" "$restore_db" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

docker compose --env-file "$envfile" exec -T db env PGPASSWORD="$POSTGRES_PASSWORD" createdb --host=127.0.0.1 --username "$POSTGRES_USER" "$restore_db"
created=1
docker compose --env-file "$envfile" exec -T db env PGPASSWORD="$POSTGRES_PASSWORD" pg_restore --exit-on-error \
  --host=127.0.0.1 --username "$POSTGRES_USER" --dbname "$restore_db" < "$backup"
report="$(docker compose --env-file "$envfile" exec -T db env PGPASSWORD="$RECONCILE_DB_PASSWORD" psql --host=127.0.0.1 --no-align --tuples-only --set=ON_ERROR_STOP=1 \
  --username ledger_reconcile --dbname "$restore_db" \
  --command 'SELECT ledger.reconcile()')"
printf '%s\n' "$report"
python3 - "$report" <<'PY'
import json, sys
r = json.loads(sys.argv[1])
for key in ("missingPostings", "orphanPostings", "closedOrdersWithoutDeposit", "clientDepositsWithoutClosedOrder",
            "postingAccountMismatches", "orderMatchMismatches", "unrecognizedShapeMismatches", "brokenBlockLinks",
            "unverifiedBlocks", "depositsBeyondCursor", "depositBlockMismatches", "identityMismatches",
            "auditCoverageMismatches", "orphanAuditEvents", "blockEvidenceMismatches", "reasonClassificationMismatches",
            "firstEligibleDepositMismatches", "activationAnchorMismatches", "activationAuditMismatches",
            "initializationAuditMismatches"):
    if int(r[key]) != 0:
        raise SystemExit(f"restore invariant failed: {key}={r[key]}")
if not r["cursorBlockMatches"]:
    raise SystemExit("restore invariant failed: cursorBlockMatches=false")
if not r["blockCountMatches"]:
    raise SystemExit("restore invariant failed: blockCountMatches=false")
if int(r["clientWei"]) + int(r["unrecognizedWei"]) != int(r["assetWei"]):
    raise SystemExit("restore invariant failed: double-entry conservation")
if int(r["assetWei"]) != int(r["depositWei"]):
    raise SystemExit("restore invariant failed: posting/deposit amount conservation")
if int(r["depositCount"]) != int(r["postingCount"]):
    raise SystemExit("restore invariant failed: posting/deposit count mismatch")
PY
echo "Restore test passed in isolated database $restore_db"
