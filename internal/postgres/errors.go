package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// databaseFailure retains the original cause for errors.Is/As while ensuring
// that user-facing diagnostics never print DSNs, SQL parameters or server detail.
type databaseFailure struct {
	operation string
	cause     error
}

func (e databaseFailure) Unwrap() error { return e.cause }

func (e databaseFailure) Error() string {
	if reason := orderConflictReason(e.cause); reason != "" {
		return e.operation + ": " + reason
	}
	var pgErr *pgconn.PgError
	if errors.As(e.cause, &pgErr) {
		return fmt.Sprintf("%s: PostgreSQL SQLSTATE %s", e.operation, pgErr.Code)
	}
	if errors.Is(e.cause, context.Canceled) {
		return e.operation + ": canceled"
	}
	if errors.Is(e.cause, context.DeadlineExceeded) {
		return e.operation + ": deadline exceeded"
	}
	return e.operation + ": database operation failed"
}

func dbFailure(operation string, cause error) error {
	return databaseFailure{operation: operation, cause: cause}
}

func orderConflictReason(err error) string {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" {
		return ""
	}
	switch pgErr.Message {
	case "active_order_exists", "ledger_halted", "ledger_not_ready", "stale_or_invalid_activation_anchor", "active_order_exists_or_idempotency_conflict", "idempotency_conflict":
		return pgErr.Message
	default:
		return ""
	}
}

func IsLedgerHalted(err error) bool   { return orderConflictReason(err) == "ledger_halted" }
func IsLedgerNotReady(err error) bool { return orderConflictReason(err) == "ledger_not_ready" }
