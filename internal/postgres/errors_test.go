package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestDatabaseFailuresDoNotExposeSecrets(t *testing.T) {
	const secret = "synthetic-sensitive-marker"
	for _, cause := range []error{
		errors.New("postgres://user:" + secret + "@host/database"),
		&pgconn.PgError{Code: "23505", Message: secret, Detail: secret},
		&pgconn.PgError{Code: "P0001", Message: "ledger_halted " + secret},
	} {
		err := dbFailure("query", cause)
		if strings.Contains(err.Error(), secret) || !errors.Is(err, cause) || IsOrderConflict(err) {
			t.Fatalf("unsafe diagnostic or incorrect classification: %v", err)
		}
	}
	halted := dbFailure("activate", &pgconn.PgError{Code: "P0001", Message: "ledger_halted", Detail: secret})
	if !IsOrderConflict(halted) || !IsLedgerHalted(halted) || strings.Contains(halted.Error(), secret) {
		t.Fatalf("known conflict not safely classified: %v", halted)
	}
	if err := dbFailure("query", context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("deadline classification lost")
	}
}
