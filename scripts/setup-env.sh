#!/bin/bash
set -Eeuo pipefail

receiver="${1:-}"
if [[ ! "$receiver" =~ ^0x[0-9a-fA-F]{40}$ ]]; then
  echo "Usage: $0 0x<40-hex-character-Sepolia-receiver-address>" >&2
  exit 2
fi
if [[ -e .env ]]; then
  echo ".env already exists; refusing to overwrite secrets" >&2
  exit 1
fi
if ! command -v openssl >/dev/null 2>&1; then
  echo "openssl is required to generate database passwords" >&2
  exit 1
fi

owner_password="$(openssl rand -hex 32)"
migrator_password="$(openssl rand -hex 32)"
scanner_password="$(openssl rand -hex 32)"
api_password="$(openssl rand -hex 32)"
reconcile_password="$(openssl rand -hex 32)"
backup_password="$(openssl rand -hex 32)"
umask 077
cat > .env <<EOF
LEDGER_RECEIVER=$receiver
POSTGRES_USER=postgres
POSTGRES_PASSWORD=$owner_password
POSTGRES_DB=sepolia_ledger
LEDGER_MIGRATOR_PASSWORD=$migrator_password
SCANNER_DB_PASSWORD=$scanner_password
API_DB_PASSWORD=$api_password
RECONCILE_DB_PASSWORD=$reconcile_password
BACKUP_DB_PASSWORD=$backup_password
LEDGER_POLL_INTERVAL=10s
LEDGER_RPC_TIMEOUT=10s
EOF
chmod 600 .env
echo "Created .env with random database credentials (mode 0600). Keep it private."
