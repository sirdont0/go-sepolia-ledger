#!/bin/bash
set -Eeuo pipefail

if [[ ! -f .env ]]; then
  echo "Missing .env; run make setup RECEIVER=0x... first" >&2
  exit 1
fi
set -a
source .env
set +a

docker compose exec -T db env PGPASSWORD="$POSTGRES_PASSWORD" psql \
  --host=127.0.0.1 \
  --username "$POSTGRES_USER" \
  --dbname "$POSTGRES_DB" \
  --set=database_name="$POSTGRES_DB" \
  --set=ON_ERROR_STOP=1 <<'SQL'
ALTER ROLE ledger_backup LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
REVOKE pg_read_all_data FROM ledger_backup;
GRANT CONNECT ON DATABASE :"database_name" TO ledger_backup;
GRANT USAGE ON SCHEMA ledger, ledger_meta TO ledger_backup;
GRANT SELECT ON ALL TABLES IN SCHEMA ledger, ledger_meta TO ledger_backup;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ledger, ledger_meta TO ledger_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE ledger_owner IN SCHEMA ledger
  GRANT SELECT ON TABLES TO ledger_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE ledger_owner IN SCHEMA ledger
  GRANT USAGE, SELECT ON SEQUENCES TO ledger_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE ledger_migrator IN SCHEMA ledger_meta
  GRANT SELECT ON TABLES TO ledger_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE ledger_migrator IN SCHEMA ledger_meta
  GRANT USAGE, SELECT ON SEQUENCES TO ledger_backup;
SQL

echo "Backup role restricted to ledger and migration-history data."
