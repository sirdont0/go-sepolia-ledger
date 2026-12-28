#!/bin/bash
set -Eeuo pipefail

envfile="${LEDGER_ENV_FILE:-.env}"
if [[ ! -f "$envfile" ]]; then
  echo "Missing .env; run make setup RECEIVER=0x... first" >&2
  exit 1
fi
set -a
source "$envfile"
set +a
umask 077
backup_dir="${LEDGER_BACKUP_DIR:-backups}"
mkdir -p "$backup_dir"
timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
target="$backup_dir/sepolia-ledger-$timestamp-$(openssl rand -hex 4).dump"
tmp="$(mktemp "$target.XXXXXX")"
checksum_tmp="$(mktemp "$target.sha256.XXXXXX")"
trap 'rm -f "$tmp" "$checksum_tmp"' EXIT
docker compose --env-file "$envfile" exec -T db env PGPASSWORD="$BACKUP_DB_PASSWORD" pg_dump \
  --host=127.0.0.1 \
  --username ledger_backup \
  --dbname "$POSTGRES_DB" \
  --format=custom > "$tmp"
test -s "$tmp"
digest="$(openssl dgst -sha256 -r "$tmp" | awk '{print $1}')"
[[ "$digest" =~ ^[0-9a-f]{64}$ ]] || { echo "could not calculate backup checksum" >&2; exit 1; }
printf '%s\n' "$digest" > "$checksum_tmp"
chmod 600 "$tmp" "$checksum_tmp"
mv "$tmp" "$target"
mv "$checksum_tmp" "$target.sha256"
trap - EXIT
echo "Backup written: $target (SHA-256 sidecar: $target.sha256)"
