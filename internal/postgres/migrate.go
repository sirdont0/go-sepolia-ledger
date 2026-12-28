package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

func Migrate(ctx context.Context, databaseURL string) error {
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return dbFailure("connect migration database", err)
	}
	defer conn.Close(context.Background())

	tx, err := conn.Begin(ctx)
	if err != nil {
		return dbFailure("begin migration transaction", err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `SELECT pg_catalog.pg_advisory_xact_lock(684237231)`); err != nil {
		return dbFailure("lock migrations", err)
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS ledger_meta.schema_migrations (
		version text PRIMARY KEY,
			checksum bytea NOT NULL CHECK (octet_length(checksum) = 32),
		applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
	)`); err != nil {
		return dbFailure("create migration table", err)
	}
	if _, err := tx.Exec(ctx, `GRANT USAGE ON SCHEMA ledger_meta TO ledger_backup`); err != nil {
		return dbFailure("grant backup schema access", err)
	}
	if _, err := tx.Exec(ctx, `GRANT SELECT ON ledger_meta.schema_migrations TO ledger_backup`); err != nil {
		return dbFailure("grant backup migration-history access", err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE ledger_meta.schema_migrations ADD COLUMN IF NOT EXISTS checksum bytea`); err != nil {
		return dbFailure("upgrade migration checksum metadata", err)
	}
	if _, err := tx.Exec(ctx, `DO $block$ BEGIN
		IF EXISTS (SELECT 1 FROM ledger_meta.schema_migrations WHERE checksum IS NULL) THEN
			RAISE EXCEPTION 'migration history has rows without checksums; reconcile it manually before continuing';
		END IF;
	END $block$`); err != nil {
		return dbFailure("validate migration checksum history", err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE ledger_meta.schema_migrations ALTER COLUMN checksum SET NOT NULL`); err != nil {
		return dbFailure("enforce migration checksums", err)
	}
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			files = append(files, entry.Name())
		}
	}
	sort.Strings(files)
	// Refuse a downgrade or a missing entry in an applied migration prefix.
	// Replaying old migrations over an unknown schema is not a recovery path.
	rows, err := tx.Query(ctx, `SELECT version FROM ledger_meta.schema_migrations ORDER BY version`)
	if err != nil {
		return dbFailure("read applied migration versions", err)
	}
	applied := 0
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			rows.Close()
			return dbFailure("read applied migration version", err)
		}
		if applied >= len(files) || version != files[applied] {
			rows.Close()
			return errors.New("applied migration history is not a known contiguous prefix; refusing downgrade or repair")
		}
		applied++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return dbFailure("read applied migration history", err)
	}
	for _, name := range files {
		contents, err := fs.ReadFile(migrationFS, "migrations/"+name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		checksum := sha256.Sum256(contents)
		var existingChecksum []byte
		err = tx.QueryRow(ctx, `SELECT checksum FROM ledger_meta.schema_migrations WHERE version = $1`, name).Scan(&existingChecksum)
		if err == nil {
			if !bytes.Equal(existingChecksum, checksum[:]) {
				return fmt.Errorf("migration %s checksum mismatch; applied migrations are immutable", name)
			}
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return dbFailure(fmt.Sprintf("check migration %s", name), err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE ledger_owner`); err != nil {
			return dbFailure(fmt.Sprintf("assume ledger owner for migration %s", name), err)
		}
		if _, err := tx.Exec(ctx, string(contents)); err != nil {
			return dbFailure(fmt.Sprintf("apply migration %s", name), err)
		}
		if _, err := tx.Exec(ctx, `RESET ROLE`); err != nil {
			return dbFailure(fmt.Sprintf("reset migration role after %s", name), err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ledger_meta.schema_migrations(version, checksum) VALUES ($1, $2)`, name, checksum[:]); err != nil {
			return dbFailure(fmt.Sprintf("record migration %s", name), err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return dbFailure("commit migrations", err)
	}
	return nil
}
