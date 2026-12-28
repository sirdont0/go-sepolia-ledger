#!/bin/bash
set -Eeuo pipefail

cd "$(dirname "$0")/.."
command -v docker >/dev/null 2>&1 || { echo "docker is required" >&2; exit 1; }
command -v openssl >/dev/null 2>&1 || { echo "openssl is required" >&2; exit 1; }
command -v python3 >/dev/null 2>&1 || { echo "python3 is required" >&2; exit 1; }

umask 077
name="sepolia-ledger-integration-$$"
restore_db="ledger_restore_test_$$"
root_pw="$(openssl rand -hex 16)"
migrator_pw="$(openssl rand -hex 16)"
scanner_pw="$(openssl rand -hex 16)"
api_pw="$(openssl rand -hex 16)"
reconcile_pw="$(openssl rand -hex 16)"
backup_pw="$(openssl rand -hex 16)"
tmpdir="$(mktemp -d)"
dump="$tmpdir/ledger.dump"

cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  rm -rf "$tmpdir"
}
trap cleanup EXIT

docker run -d --name "$name" -p 127.0.0.1::5432 \
  -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD="$root_pw" -e POSTGRES_DB=sepolia_ledger \
  -e LEDGER_MIGRATOR_PASSWORD="$migrator_pw" -e SCANNER_DB_PASSWORD="$scanner_pw" \
  -e API_DB_PASSWORD="$api_pw" -e RECONCILE_DB_PASSWORD="$reconcile_pw" -e BACKUP_DB_PASSWORD="$backup_pw" \
  -e POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256 \
  -v "$PWD/scripts/01-create-roles.sh:/docker-entrypoint-initdb.d/01-create-roles.sh:ro" \
  postgres:18.7-alpine@sha256:8b91ad9fee480dd9c050dd82285299bd6922db2a7cf19afb00fdb936ec561ce5 >/dev/null

for attempt in $(seq 1 60); do
  if docker exec "$name" pg_isready -U postgres -d sepolia_ledger >/dev/null 2>&1; then
    break
  fi
  if [[ "$attempt" -eq 60 ]]; then
    docker logs "$name" >&2
    echo "temporary PostgreSQL did not become ready" >&2
    exit 1
  fi
  sleep 1
done

port="$(docker port "$name" 5432/tcp | sed -E 's/.*:([0-9]+)$/\1/')"
export LEDGER_TEST_MIGRATOR_DSN="postgres://ledger_migrator:${migrator_pw}@127.0.0.1:${port}/sepolia_ledger?sslmode=disable"
export LEDGER_TEST_ADMIN_DSN="postgres://postgres:${root_pw}@127.0.0.1:${port}/sepolia_ledger?sslmode=disable"
export LEDGER_TEST_SCANNER_DSN="postgres://ledger_scanner:${scanner_pw}@127.0.0.1:${port}/sepolia_ledger?sslmode=disable"
export LEDGER_TEST_API_DSN="postgres://ledger_api:${api_pw}@127.0.0.1:${port}/sepolia_ledger?sslmode=disable"
export LEDGER_TEST_RECONCILE_DSN="postgres://ledger_reconcile:${reconcile_pw}@127.0.0.1:${port}/sepolia_ledger?sslmode=disable"
export LEDGER_TEST_BACKUP_DSN="postgres://ledger_backup:${backup_pw}@127.0.0.1:${port}/sepolia_ledger?sslmode=disable"

case "${1:-integration}" in
  integration) GOTOOLCHAIN=go1.27.5 go test -count=1 -v ./internal/postgres -run '^TestPostgresIntegration$' ;;
  audit) GOTOOLCHAIN=go1.27.5 go test -race -count=1 -v ./internal/audit -run '^TestPipelineAudit$' ;;
  recovery)
    export LEDGER_TEST_FIXTURE_TIME="$(date +%s)"
    LEDGER_TEST_RESTORE_STAGE=source GOTOOLCHAIN=go1.27.5 go test -race -count=1 -v ./internal/audit -run '^TestRestoreContinuation$'
    ;;
  *) echo "Usage: $0 [integration|audit|recovery]" >&2; exit 2 ;;
esac

# The backup identity must be sufficient for pg_dump and must restore into a
# fresh isolated database that still passes the independent reconciliation.
docker exec "$name" env PGPASSWORD="$backup_pw" pg_dump \
  --host=127.0.0.1 --username=ledger_backup --dbname=sepolia_ledger --format=custom > "$dump"
test -s "$dump"
docker exec "$name" env PGPASSWORD="$root_pw" createdb \
  --host=127.0.0.1 --username=postgres "$restore_db"
docker exec -i "$name" env PGPASSWORD="$root_pw" pg_restore --exit-on-error \
  --host=127.0.0.1 --username=postgres --dbname="$restore_db" < "$dump"
# Verify restored state and permissions using the same least-privilege roles.
for database in sepolia_ledger "$restore_db"; do
  docker exec "$name" env PGPASSWORD="$api_pw" psql \
    --host=127.0.0.1 --username=ledger_api --dbname="$database" \
    --no-psqlrc --no-align --tuples-only --set=ON_ERROR_STOP=1 \
    --command 'SELECT ledger.read_snapshot()' > "$tmpdir/$database.snapshot"
  docker exec "$name" env PGPASSWORD="$reconcile_pw" psql \
    --host=127.0.0.1 --username=ledger_reconcile --dbname="$database" \
    --no-psqlrc --no-align --tuples-only --set=ON_ERROR_STOP=1 \
    --command 'SELECT ledger.reconcile()' > "$tmpdir/$database.reconcile"
done
cmp "$tmpdir/sepolia_ledger.snapshot" "$tmpdir/$restore_db.snapshot"
cmp "$tmpdir/sepolia_ledger.reconcile" "$tmpdir/$restore_db.reconcile"
if docker exec "$name" env PGPASSWORD="$api_pw" psql --host=127.0.0.1 --username=ledger_api --dbname="$restore_db" --no-psqlrc --set=ON_ERROR_STOP=1 --command 'SELECT count(*) FROM ledger.orders' >/dev/null 2>&1; then
  echo 'restored API role unexpectedly granted direct order access' >&2; exit 1
fi
echo 'Restored API snapshot and reconciliation identical; runtime grants preserved.'
report="$(cat "$tmpdir/$restore_db.reconcile")"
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
        raise SystemExit(f"restored database invariant failed: {key}={r[key]}")
if not r["cursorBlockMatches"] or not r["blockCountMatches"]:
    raise SystemExit("restored database cursor/continuity invariant failed")
if int(r["clientWei"]) + int(r["unrecognizedWei"]) != int(r["assetWei"]):
    raise SystemExit("restored database double-entry conservation failed")
if int(r["assetWei"]) != int(r["depositWei"]):
    raise SystemExit("restored database posting/deposit conservation failed")
if int(r["depositCount"]) != int(r["postingCount"]):
    raise SystemExit("restored database posting/deposit count mismatch")
PY

if [[ "${1:-integration}" == recovery ]]; then
  export LEDGER_TEST_MIGRATOR_DSN="postgres://ledger_migrator:${migrator_pw}@127.0.0.1:${port}/${restore_db}?sslmode=disable"
  export LEDGER_TEST_ADMIN_DSN="postgres://postgres:${root_pw}@127.0.0.1:${port}/${restore_db}?sslmode=disable"
  export LEDGER_TEST_SCANNER_DSN="postgres://ledger_scanner:${scanner_pw}@127.0.0.1:${port}/${restore_db}?sslmode=disable"
  export LEDGER_TEST_API_DSN="postgres://ledger_api:${api_pw}@127.0.0.1:${port}/${restore_db}?sslmode=disable"
  LEDGER_TEST_RESTORE_STAGE=restored GOTOOLCHAIN=go1.27.5 go test -race -count=1 -v ./internal/audit -run '^TestRestoreContinuation$'
fi

echo "PostgreSQL integration, backup, isolated restore, and reconciliation passed."
