#!/bin/bash
set -Eeuo pipefail

: "${LEDGER_MIGRATOR_PASSWORD:?LEDGER_MIGRATOR_PASSWORD is required}"
: "${SCANNER_DB_PASSWORD:?SCANNER_DB_PASSWORD is required}"
: "${API_DB_PASSWORD:?API_DB_PASSWORD is required}"
: "${RECONCILE_DB_PASSWORD:?RECONCILE_DB_PASSWORD is required}"
: "${BACKUP_DB_PASSWORD:?BACKUP_DB_PASSWORD is required}"

psql --set=ON_ERROR_STOP=1 \
  --username "$POSTGRES_USER" \
  --dbname "$POSTGRES_DB" \
  --set=database_name="$POSTGRES_DB" \
  --set=migrator_password="$LEDGER_MIGRATOR_PASSWORD" \
  --set=scanner_password="$SCANNER_DB_PASSWORD" \
  --set=api_password="$API_DB_PASSWORD" \
  --set=reconcile_password="$RECONCILE_DB_PASSWORD" \
  --set=backup_password="$BACKUP_DB_PASSWORD" <<'SQL'
SELECT 'CREATE ROLE ledger_owner NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE'
WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'ledger_owner')
\gexec
ALTER ROLE ledger_owner NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;

SELECT format('CREATE ROLE ledger_migrator LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'migrator_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'ledger_migrator')
\gexec
SELECT format('ALTER ROLE ledger_migrator LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'migrator_password')
\gexec
GRANT ledger_owner TO ledger_migrator;

SELECT format('CREATE ROLE ledger_scanner LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'scanner_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'ledger_scanner')
\gexec
SELECT format('ALTER ROLE ledger_scanner LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'scanner_password')
\gexec

SELECT format('CREATE ROLE ledger_api LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'api_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'ledger_api')
\gexec
SELECT format('ALTER ROLE ledger_api LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'api_password')
\gexec

SELECT format('CREATE ROLE ledger_reconcile LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'reconcile_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'ledger_reconcile')
\gexec
SELECT format('ALTER ROLE ledger_reconcile LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'reconcile_password')
\gexec

SELECT format('CREATE ROLE ledger_backup LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'backup_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'ledger_backup')
\gexec
SELECT format('ALTER ROLE ledger_backup LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'backup_password')
\gexec
REVOKE pg_read_all_data FROM ledger_backup;

CREATE SCHEMA IF NOT EXISTS ledger_meta AUTHORIZATION ledger_migrator;
ALTER SCHEMA ledger_meta OWNER TO ledger_migrator;
REVOKE ALL ON SCHEMA ledger_meta FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA ledger_meta TO ledger_migrator;
GRANT USAGE ON SCHEMA ledger_meta TO ledger_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE ledger_migrator IN SCHEMA ledger_meta
  GRANT SELECT ON TABLES TO ledger_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE ledger_migrator IN SCHEMA ledger_meta
  GRANT USAGE, SELECT ON SEQUENCES TO ledger_backup;
GRANT CONNECT ON DATABASE :"database_name" TO ledger_migrator, ledger_scanner, ledger_api, ledger_reconcile, ledger_backup;
GRANT CREATE ON DATABASE :"database_name" TO ledger_owner;
SQL
