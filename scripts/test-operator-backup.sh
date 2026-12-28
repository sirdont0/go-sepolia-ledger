#!/bin/bash
set -Eeuo pipefail
cd "$(dirname "$0")/.."
umask 077
tmpdir="$(mktemp -d)"
envfile="$tmpdir/test.env"
project="ledger-backup-audit-$(openssl rand -hex 5)"
compose() { docker compose --env-file "$envfile" --project-name "$project" "$@"; }
cleanup() { compose down --volumes --remove-orphans >/dev/null 2>&1 || true; rm -rf "$tmpdir"; }
trap cleanup EXIT
{
  echo 'LEDGER_RECEIVER=0x4200000000000000000000000000000000000000'
  echo 'POSTGRES_USER=postgres'
  echo 'POSTGRES_DB=sepolia_ledger'
  for name in POSTGRES_PASSWORD LEDGER_MIGRATOR_PASSWORD SCANNER_DB_PASSWORD API_DB_PASSWORD RECONCILE_DB_PASSWORD BACKUP_DB_PASSWORD; do
    echo "$name=$(openssl rand -hex 32)"
  done
} > "$envfile"
set -a
source "$envfile"
set +a
# DB-only Compose; no public RPC or live transfers are involved.
compose up -d --wait db
compose run --rm --build bootstrap migrate
# Synthetic SQL evidence intentionally tests the authorized scanner routine.
# Real commitment verification is covered by TestRestoreContinuation.
result="$(compose exec -T db env PGPASSWORD="$SCANNER_DB_PASSWORD" psql --host=127.0.0.1 --username ledger_scanner --dbname "$POSTGRES_DB" --no-psqlrc --no-align --tuples-only --set=ON_ERROR_STOP=1 <<'SQL'
SELECT ledger.initialize_scanner(11155111,decode('25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9','hex'),decode('42'||repeat('00',19),'hex'),100,decode(repeat('11',32),'hex'));
SELECT ledger.apply_block(100,decode(repeat('11',32),'hex'),101,decode(repeat('22',32),'hex'),decode(repeat('11',32),'hex'),decode(repeat('33',32),'hex'),decode(repeat('44',32),'hex'),1700000000,1,true,
jsonb_build_array(jsonb_build_object('txHash','0x'||repeat('55',32),'blockHash','0x'||repeat('22',32),'from','0x43'||repeat('00',19),'to','0x42'||repeat('00',19),'amountWei','1','txIndex',0,'receiptStatus',1)));
SQL
)"
grep -qx applied <<< "$result"
COMPOSE_PROJECT_NAME="$project" LEDGER_ENV_FILE="$envfile" LEDGER_BACKUP_DIR="$tmpdir" bash ./scripts/backup.sh
dumps=("$tmpdir"/*.dump)
[[ "${#dumps[@]}" == 1 && -s "${dumps[0]}.sha256" ]]
report="$(COMPOSE_PROJECT_NAME="$project" LEDGER_ENV_FILE="$envfile" bash ./scripts/restore-test.sh "${dumps[0]}")"
printf '%s\n' "$report"
printf '%s\n' "$report" | head -1 | python3 -c 'import json,sys;r=json.load(sys.stdin);assert r["depositCount"]==1 and r["postingCount"]==1 and r["clientWei"]=="0" and r["unrecognizedWei"]=="1" and r["assetWei"]=="1"'
cp "${dumps[0]}" "$tmpdir/tampered.dump"
cp "${dumps[0]}.sha256" "$tmpdir/tampered.dump.sha256"
printf 'tamper' >> "$tmpdir/tampered.dump"
if COMPOSE_PROJECT_NAME="$project" LEDGER_ENV_FILE="$envfile" bash ./scripts/restore-test.sh "$tmpdir/tampered.dump" > "$tmpdir/tamper.log" 2>&1; then
  echo "corrupted backup accepted" >&2; exit 1
fi
grep -q 'Backup SHA-256 mismatch' "$tmpdir/tamper.log"
rm "$tmpdir/tampered.dump.sha256"
if COMPOSE_PROJECT_NAME="$project" LEDGER_ENV_FILE="$envfile" bash ./scripts/restore-test.sh "$tmpdir/tampered.dump" > "$tmpdir/missing.log" 2>&1; then
  echo "backup without sidecar accepted" >&2; exit 1
fi
grep -q 'Missing backup SHA-256 sidecar' "$tmpdir/missing.log"
echo "operator backup/restore: exact balance, checksum, corrupt and missing-sidecar rejection passed"
