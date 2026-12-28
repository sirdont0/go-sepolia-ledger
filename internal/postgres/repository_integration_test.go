package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
)

func TestPostgresIntegration(t *testing.T) {
	migratorDSN := os.Getenv("LEDGER_TEST_MIGRATOR_DSN")
	if migratorDSN == "" {
		t.Skip("set LEDGER_TEST_MIGRATOR_DSN to run disposable-PostgreSQL integration tests")
	}
	adminDSN := requiredTestEnv(t, "LEDGER_TEST_ADMIN_DSN")
	scannerDSN := requiredTestEnv(t, "LEDGER_TEST_SCANNER_DSN")
	apiDSN := requiredTestEnv(t, "LEDGER_TEST_API_DSN")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	adminPool := openIntegrationPool(t, ctx, adminDSN, "ledger-integration-admin", 4)
	defer adminPool.Close()
	// Real PostgreSQL DDL fault inside the migration transaction, before the
	// first successful migration. No migration record or partial schema survives.
	if _, err := adminPool.Exec(ctx, `
		CREATE FUNCTION public.ledger_test_migration_fault() RETURNS event_trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF EXISTS (SELECT 1 FROM pg_event_trigger_ddl_commands() WHERE object_identity = 'ledger.orders') THEN
				RAISE EXCEPTION USING ERRCODE = '40001', MESSAGE = 'injected migration failure';
			END IF;
		END $$;
		CREATE EVENT TRIGGER ledger_test_migration_fault ON ddl_command_end
		WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION public.ledger_test_migration_fault();
	`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, migratorDSN); err == nil {
		t.Fatal("injected migration failure was not observed")
	}
	var migrationRolledBack bool
	if err := adminPool.QueryRow(ctx, `SELECT to_regnamespace('ledger') IS NULL AND to_regclass('ledger_meta.schema_migrations') IS NULL`).Scan(&migrationRolledBack); err != nil || !migrationRolledBack {
		t.Fatalf("migration left partial DDL/history: %v %v", migrationRolledBack, err)
	}
	if _, err := adminPool.Exec(ctx, `DROP EVENT TRIGGER ledger_test_migration_fault; DROP FUNCTION public.ledger_test_migration_fault()`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, migratorDSN); err != nil {
		t.Fatalf("first migration run: %v", err)
	}
	if err := Migrate(ctx, migratorDSN); err != nil {
		t.Fatalf("idempotent migration run: %v", err)
	}

	var checksum []byte
	if err := adminPool.QueryRow(ctx, `SELECT checksum FROM ledger_meta.schema_migrations WHERE version='001_init.sql'`).Scan(&checksum); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `UPDATE ledger_meta.schema_migrations SET checksum=$1 WHERE version='001_init.sql'`, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, migratorDSN); err == nil {
		t.Fatal("altered applied checksum accepted")
	}
	if _, err := adminPool.Exec(ctx, `UPDATE ledger_meta.schema_migrations SET checksum=$1 WHERE version='001_init.sql'`, checksum); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `INSERT INTO ledger_meta.schema_migrations(version,checksum) VALUES ('999_future.sql',decode(repeat('00',32),'hex'))`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, migratorDSN); err == nil {
		t.Fatal("unknown future migration accepted")
	}
	if _, err := adminPool.Exec(ctx, `DELETE FROM ledger_meta.schema_migrations WHERE version='999_future.sql'`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, migratorDSN); err != nil {
		t.Fatalf("restored migration history: %v", err)
	}
	scannerPool := openIntegrationPool(t, ctx, scannerDSN, "ledger-integration-scanner", 4)
	defer scannerPool.Close()
	apiPool := openIntegrationPool(t, ctx, apiDSN, "ledger-integration-api", 4)
	defer apiPool.Close()
	scannerRepo := NewScannerRepository(scannerPool)
	apiRepo := NewAPIRepository(apiPool)
	reconcilePool := openIntegrationPool(t, ctx, requiredTestEnv(t, "LEDGER_TEST_RECONCILE_DSN"), "ledger-integration-reconcile", 1)
	defer reconcilePool.Close()
	backupPool := openIntegrationPool(t, ctx, requiredTestEnv(t, "LEDGER_TEST_BACKUP_DSN"), "ledger-integration-backup", 1)
	defer backupPool.Close()
	for name, p := range map[string]*pgxpool.Pool{"api": apiPool, "scanner": scannerPool, "reconcile": reconcilePool, "backup": backupPool} {
		for _, sql := range []string{
			"SET ROLE ledger_owner",
			"CREATE TABLE ledger.audit_probe(id integer)",
			"ALTER TABLE ledger.orders ADD COLUMN audit_probe integer",
			"INSERT INTO ledger.audit_events(event_type) VALUES ('AUDIT_PROBE')",
			"UPDATE ledger.scanner_state SET cursor_number=0",
			"DELETE FROM ledger.deposits",
		} {
			tx, err := p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, denied := tx.Exec(ctx, sql)
			_ = tx.Rollback(ctx)
			if denied == nil {
				t.Fatalf("%s unexpectedly allowed: %s", name, sql)
			}
		}
	}
	for _, malformed := range []any{nil, "NaN", "Infinity", "-Infinity", "-1", "0", "1.5", "1.0", "115792089237316195423570985008687907853269984665640564039457584007913129639936"} {
		if _, err := adminPool.Exec(ctx, `SELECT $1::text::numeric::ledger.wei_positive`, malformed); err == nil {
			t.Fatalf("invalid Wei accepted by PostgreSQL domain: %v", malformed)
		}
	}
	if _, err := adminPool.Exec(ctx, `SELECT '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric::ledger.wei_positive`); err != nil {
		t.Fatalf("uint256 max rejected: %v", err)
	}

	var apiCanReadOrders, apiCanApplyBlock, scannerCanActivate, backupCanReadOrders, backupHasGlobalRead bool
	var scannerCanReconcile, reconcileCanReconcile, apiCanReconcile, backupCanReconcile bool
	var scannerCanReconcileCore, reconcileCanReconcileCore, scannerCanReconcileExtended, reconcileCanReconcileExtended bool
	err := adminPool.QueryRow(ctx, `SELECT
		has_table_privilege('ledger_api', 'ledger.orders', 'SELECT'),
		has_function_privilege('ledger_api', 'ledger.apply_block(bigint,bytea,bigint,bytea,bytea,bytea,bytea,bigint,integer,boolean,jsonb)'::regprocedure, 'EXECUTE'),
		has_function_privilege('ledger_scanner', 'ledger.activate_order(uuid,uuid,bigint,bytea,text,bigint,bigint,timestamptz)'::regprocedure, 'EXECUTE'),
		has_table_privilege('ledger_backup', 'ledger.orders', 'SELECT'),
		has_function_privilege('ledger_scanner', 'ledger.reconcile()', 'EXECUTE'),
		has_function_privilege('ledger_reconcile', 'ledger.reconcile()', 'EXECUTE'),
		has_function_privilege('ledger_api', 'ledger.reconcile()', 'EXECUTE'),
		has_function_privilege('ledger_backup', 'ledger.reconcile()', 'EXECUTE'),
		has_function_privilege('ledger_scanner', 'ledger.reconcile_core()', 'EXECUTE'),
		has_function_privilege('ledger_reconcile', 'ledger.reconcile_core()', 'EXECUTE'),
		has_function_privilege('ledger_scanner', 'ledger.reconcile_extended()', 'EXECUTE'),
		has_function_privilege('ledger_reconcile', 'ledger.reconcile_extended()', 'EXECUTE'),
		pg_has_role('ledger_backup', 'pg_read_all_data', 'MEMBER')`).Scan(
		&apiCanReadOrders, &apiCanApplyBlock, &scannerCanActivate, &backupCanReadOrders,
		&scannerCanReconcile, &reconcileCanReconcile, &apiCanReconcile, &backupCanReconcile,
		&scannerCanReconcileCore, &reconcileCanReconcileCore, &scannerCanReconcileExtended, &reconcileCanReconcileExtended,
		&backupHasGlobalRead,
	)
	if err != nil {
		t.Fatalf("inspect database grants: %v", err)
	}
	if apiCanReadOrders || apiCanApplyBlock || scannerCanActivate || !backupCanReadOrders || backupHasGlobalRead ||
		!scannerCanReconcile || !reconcileCanReconcile || apiCanReconcile || backupCanReconcile ||
		scannerCanReconcileCore || reconcileCanReconcileCore || scannerCanReconcileExtended || reconcileCanReconcileExtended {
		t.Fatalf("unexpected role privileges: apiRead=%v apiApply=%v scannerActivate=%v backupRead=%v backupGlobal=%v reconcile=%v/%v/%v/%v core=%v/%v extended=%v/%v",
			apiCanReadOrders, apiCanApplyBlock, scannerCanActivate, backupCanReadOrders, backupHasGlobalRead,
			scannerCanReconcile, reconcileCanReconcile, apiCanReconcile, backupCanReconcile,
			scannerCanReconcileCore, reconcileCanReconcileCore, scannerCanReconcileExtended, reconcileCanReconcileExtended)
	}
	if _, err := apiPool.Exec(ctx, `SELECT * FROM ledger.orders`); err == nil {
		t.Fatal("API role unexpectedly read the orders table directly")
	}
	if _, err := apiPool.Exec(ctx, `SELECT ledger.read_block(101)`); err == nil {
		t.Fatal("API role unexpectedly accessed block evidence function")
	}
	var evidenceGrantsOK bool
	if err := adminPool.QueryRow(ctx, `SELECT
		has_function_privilege('ledger_scanner', 'ledger.read_block(bigint)', 'EXECUTE')
		AND NOT has_function_privilege('ledger_reconcile', 'ledger.read_block(bigint)', 'EXECUTE')
		AND NOT has_function_privilege('ledger_backup', 'ledger.read_block(bigint)', 'EXECUTE')
		AND (SELECT pg_get_userbyid(proowner) = 'ledger_owner' AND prosecdef
			AND proconfig = ARRAY['search_path=pg_catalog, ledger, pg_temp']
			FROM pg_proc WHERE oid = 'ledger.read_block(bigint)'::regprocedure)`).Scan(&evidenceGrantsOK); err != nil || !evidenceGrantsOK {
		t.Fatalf("unexpected block evidence privileges or owner: ok=%v err=%v", evidenceGrantsOK, err)
	}
	if _, err := scannerPool.Exec(ctx, `INSERT INTO ledger.blocks(block_number, block_hash, parent_hash, transactions_root, receipts_root, block_timestamp, transaction_count, receipts_verified) VALUES (999, decode(repeat('01',32),'hex'), decode(repeat('02',32),'hex'), decode(repeat('03',32),'hex'), decode(repeat('04',32),'hex'), 1, 0, true)`); err == nil {
		t.Fatal("scanner role unexpectedly inserted directly into the block journal")
	}

	receiver := integrationAddress(t, "0x0000000000000000000000000000000000000001")
	anchor := chain.Header{Number: 100, Hash: integrationHash(100)}
	if err := scannerRepo.Initialize(ctx, anchor, receiver); err != nil {
		t.Fatalf("initialize ledger: %v", err)
	}
	state, err := scannerRepo.ReadState(ctx)
	if err != nil {
		t.Fatalf("read initialized state: %v", err)
	}
	if state.Status != "DEGRADED" {
		t.Fatalf("unverified initial state marked ready: %s", state.Status)
	}
	if _, err := adminPool.Exec(ctx, `UPDATE ledger.scanner_state SET cursor_hash=$1 WHERE singleton`, integrationHash(99).Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := scannerRepo.Reconcile(ctx); !errors.Is(err, ErrReconciliationInvariant) {
		t.Fatalf("corrupted anchor cursor not detected: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `UPDATE ledger.scanner_state SET cursor_hash=anchor_hash WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	for height := uint64(101); height <= 105; height++ {
		block := integrationBlock(height, state.CursorHash, nil)
		result, err := scannerRepo.ApplyBlock(ctx, state, block)
		if err != nil || result != "applied" {
			t.Fatalf("apply empty block %d: result=%q err=%v", height, result, err)
		}
		if err := scannerRepo.VerifyStoredBlock(ctx, block); err != nil {
			t.Fatalf("verify empty block %d: %v", height, err)
		}
		state.CursorNumber, state.CursorHash = height, block.Header.Hash
	}
	if err := scannerRepo.SetStatus(ctx, "READY"); err != nil {
		t.Fatal(err)
	}

	// A database lock timeout is operational, not evidence of corrupt ledger
	// state. It must not be converted into a durable HALTED transition.
	lockCfg, err := pgxpool.ParseConfig(scannerDSN)
	if err != nil {
		t.Fatal(err)
	}
	lockCfg.MaxConns = 1
	lockCfg.ConnConfig.RuntimeParams["lock_timeout"] = "50ms"
	lockCfg.ConnConfig.RuntimeParams["statement_timeout"] = "5s"
	lockPool, err := pgxpool.NewWithConfig(ctx, lockCfg)
	if err != nil {
		t.Fatalf("open short-lock-timeout pool: %v", err)
	}
	defer lockPool.Close()
	lockTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, `SELECT singleton FROM ledger.scanner_state WHERE singleton FOR UPDATE`); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatalf("lock scanner state for timeout test: %v", err)
	}
	blockedBlock := integrationBlock(106, state.CursorHash, nil)
	if _, err := NewScannerRepository(lockPool).ApplyBlock(ctx, state, blockedBlock); err == nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal("expected lock timeout while scanner_state was locked")
	}
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatalf("release scanner-state lock: %v", err)
	}
	state, err = scannerRepo.ReadState(ctx)
	if err != nil || state.Status == "HALTED" || state.CursorNumber != 105 {
		t.Fatalf("transient lock timeout changed ledger state: state=%#v err=%v", state, err)
	}

	key := "11111111-1111-4111-8111-111111111111"
	if _, _, found, err := apiRepo.LookupActivation(ctx, key); err != nil || found {
		t.Fatalf("initial idempotency lookup: found=%v err=%v", found, err)
	}
	activation := chain.ActivationAnchor{
		Header:          chain.Header{Number: 105, Hash: state.CursorHash},
		Source:          "rpc-a",
		ProviderAHeight: 105,
		ProviderBHeight: 104,
		ObservedAt:      time.Now().UTC(),
	}
	if err := scannerRepo.SetStatus(ctx, "DEGRADED"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := apiRepo.ActivateOrder(ctx, key, activation); !IsLedgerNotReady(err) {
		t.Fatalf("degraded ledger activation: %v", err)
	}
	if err := scannerRepo.SetStatus(ctx, "READY"); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `UPDATE ledger.scanner_state SET updated_at=clock_timestamp()-interval '4 minutes' WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := apiRepo.ActivateOrder(ctx, key, activation); !IsLedgerNotReady(err) {
		t.Fatalf("stale heartbeat activation: %v", err)
	}
	if err := scannerRepo.SetStatus(ctx, "READY"); err != nil {
		t.Fatal(err)
	}
	staleAnchor := activation
	staleAnchor.ObservedAt = time.Now().Add(-30 * time.Second)
	if _, _, _, err := apiRepo.ActivateOrder(ctx, key, staleAnchor); !IsOrderConflict(err) {
		t.Fatalf("stale activation anchor accepted: %v", err)
	}
	activation.ObservedAt = time.Now().UTC()
	type activationResult struct {
		id       string
		height   uint64
		replayed bool
		err      error
	}
	results := make([]activationResult, 2)
	var group sync.WaitGroup
	for i := range results {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			results[index].id, results[index].height, results[index].replayed, results[index].err = apiRepo.ActivateOrder(ctx, key, activation)
		}(i)
	}
	group.Wait()
	for i, result := range results {
		if result.err != nil || result.height != 105 || result.id == "" {
			t.Fatalf("concurrent activation %d failed: %#v", i, result)
		}
	}
	if results[0].id != results[1].id || results[0].replayed == results[1].replayed {
		t.Fatalf("same idempotency key did not converge to one activation: %#v", results)
	}
	orderID := results[0].id

	amount01, err := domain.ParseWei("10000000000000000", false)
	if err != nil {
		t.Fatal(err)
	}
	fromA := integrationAddress(t, "0x0000000000000000000000000000000000000002")
	block106 := integrationBlock(106, state.CursorHash, []chain.Candidate{{
		TxHash: integrationHash(201), BlockHash: integrationHash(106), From: fromA, To: receiver, Amount: amount01, TxIndex: 0, ReceiptOK: true,
	}})
	// Raw SQL, not just Go input validation: each missing/null evidence field
	// must be rejected before the cursor or financial journal can change.
	candidate := block106.Candidates[0]
	candidatePayload := map[string]any{"txHash": candidate.TxHash.String(), "blockHash": candidate.BlockHash.String(), "from": candidate.From.String(), "to": candidate.To.String(), "amountWei": candidate.Amount.String(), "txIndex": 0, "receiptStatus": 1}
	applyRaw := func(tx pgx.Tx, payload []map[string]any) (string, error) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		var result string
		err = tx.QueryRow(ctx, `SELECT ledger.apply_block($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb)`, int64(state.CursorNumber), state.CursorHash.Bytes(), int64(block106.Header.Number), block106.Header.Hash.Bytes(), block106.Header.ParentHash.Bytes(), block106.Header.TxRoot.Bytes(), block106.Header.ReceiptRoot.Bytes(), int64(block106.Header.Timestamp), int32(1), true, string(raw)).Scan(&result)
		return result, err
	}
	for _, field := range []string{"blockHash", "txHash", "from", "to", "amountWei", "txIndex", "receiptStatus"} {
		for _, useNull := range []bool{false, true} {
			invalid := make(map[string]any)
			for k, v := range candidatePayload {
				invalid[k] = v
			}
			if useNull {
				invalid[field] = nil
			} else {
				delete(invalid, field)
			}
			tx, err := scannerPool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			result, err := applyRaw(tx, []map[string]any{invalid})
			_ = tx.Rollback(ctx)
			if err != nil || result != "halted" {
				t.Fatalf("invalid field %s (null=%v) accepted: %q %v", field, useNull, result, err)
			}
		}
	}
	staleState := state
	staleState.CursorNumber--
	if result, err := scannerRepo.ApplyBlock(ctx, staleState, block106); err != nil || result != "stale" {
		t.Fatalf("stale CAS result: %s %v", result, err)
	}
	// Trigger after each actual mutation raises a transient SQLSTATE. Assert
	// no partial committed block, deposit, posting, closure, audit or cursor.
	before, err := apiRepo.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var auditBefore int
	if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM ledger.audit_events`).Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `CREATE FUNCTION ledger.audit_test_fault() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF TG_NARGS=0 THEN
			RAISE EXCEPTION USING ERRCODE='40001',MESSAGE='injected mutation fault';
		ELSIF NEW.event_type=TG_ARGV[0] THEN
			RAISE EXCEPTION USING ERRCODE='40001',MESSAGE='injected audit fault';
		END IF;
		RETURN NEW;
	END $$`); err != nil {
		t.Fatal(err)
	}
	for _, fault := range []struct{ table, op, args string }{
		{"blocks", "INSERT", ""}, {"deposits", "INSERT", ""}, {"postings", "INSERT", ""},
		{"orders", "UPDATE", ""}, {"audit_events", "INSERT", "'DEPOSIT_POSTED'"},
		{"audit_events", "INSERT", "'ORDER_CLOSED'"}, {"scanner_state", "UPDATE", ""},
		{"audit_events", "INSERT", "'BLOCK_APPLIED'"},
	} {
		// All SQL identifiers/arguments here are a fixed test-only enumeration.
		if _, err := adminPool.Exec(ctx, "CREATE TRIGGER audit_test_fault AFTER "+fault.op+" ON ledger."+fault.table+" FOR EACH ROW EXECUTE FUNCTION ledger.audit_test_fault("+fault.args+")"); err != nil {
			t.Fatal(err)
		}
		if _, err := scannerRepo.ApplyBlock(ctx, state, block106); err == nil {
			t.Fatalf("fault did not abort %s %s", fault.table, fault.args)
		}
		if _, err := adminPool.Exec(ctx, "DROP TRIGGER audit_test_fault ON ledger."+fault.table); err != nil {
			t.Fatal(err)
		}
		after, err := apiRepo.ReadSnapshot(ctx)
		if err != nil || string(after) != string(before) {
			t.Fatalf("partial snapshot after fault %s %s: %v", fault.table, fault.args, err)
		}
		var auditAfter int
		if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM ledger.audit_events`).Scan(&auditAfter); err != nil || auditAfter != auditBefore {
			t.Fatalf("partial audit after fault %s: %d %v", fault.table, auditAfter, err)
		}
	}
	if _, err := adminPool.Exec(ctx, `DROP FUNCTION ledger.audit_test_fault()`); err != nil {
		t.Fatal(err)
	}
	// Failure before COMMIT, after the entire SQL routine has succeeded.
	tx, err := scannerPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := applyRaw(tx, []map[string]any{candidatePayload}); err != nil || result != "applied" {
		_ = tx.Rollback(ctx)
		t.Fatalf("uncommitted apply: %q %v", result, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	afterRollback, err := apiRepo.ReadSnapshot(ctx)
	if err != nil || string(afterRollback) != string(before) {
		t.Fatalf("pre-COMMIT rollback leaked partial state: %v", err)
	}
	t.Log("SQL fault injection: eight mutation points plus pre-COMMIT rollback, 14 missing/null evidence cases; no partial state or audit")
	// Physically terminate a disposable PostgreSQL backend while COMMIT is
	// blocked in a deferred constraint trigger. This is not a mocked error:
	// pg_stat_activity must prove the backend is executing COMMIT and waiting.
	if _, err := adminPool.Exec(ctx, `CREATE FUNCTION ledger.audit_test_commit_gate() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN
        PERFORM pg_advisory_xact_lock(270034);
        RETURN NEW;
    END $$;
    CREATE CONSTRAINT TRIGGER audit_test_commit_gate AFTER INSERT ON ledger.blocks
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.audit_test_commit_gate()`); err != nil {
		t.Fatal(err)
	}
	gate, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(ctx) }()
	if _, err := gate.Exec(ctx, `SELECT pg_advisory_xact_lock(270034)`); err != nil {
		t.Fatal(err)
	}
	interrupted, err := scannerPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := applyRaw(interrupted, []map[string]any{candidatePayload}); err != nil || result != "applied" {
		_ = interrupted.Rollback(ctx)
		t.Fatalf("interrupted apply: %s %v", result, err)
	}
	pid := interrupted.Conn().PgConn().PID()
	commitDone := make(chan error, 1)
	commitCtx, cancelCommit := context.WithTimeout(ctx, 10*time.Second)
	defer cancelCommit()
	go func() { commitDone <- interrupted.Commit(commitCtx) }()
	commitWaiting := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := adminPool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid=$1 AND lower(query)='commit' AND wait_event_type='Lock' AND wait_event='advisory')`, pid).Scan(&commitWaiting); err != nil {
			t.Fatal(err)
		}
		if commitWaiting {
			break
		}
		select {
		case err := <-commitDone:
			t.Fatalf("commit returned before observed gate: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !commitWaiting {
		t.Fatal("did not observe blocked COMMIT")
	}
	// Other sessions must not observe uncommitted financial changes.
	whileWaiting, err := apiRepo.ReadSnapshot(ctx)
	if err != nil || string(whileWaiting) != string(before) {
		t.Fatalf("uncommitted snapshot visible: %v", err)
	}
	var terminated bool
	if err := adminPool.QueryRow(ctx, `SELECT pg_terminate_backend($1,5000)`, pid).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("backend termination: %v %v", terminated, err)
	}
	select {
	case err := <-commitDone:
		if err == nil {
			t.Fatal("terminated COMMIT reported success")
		}
	case <-commitCtx.Done():
		t.Fatal("terminated COMMIT did not return")
	}
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `DROP TRIGGER audit_test_commit_gate ON ledger.blocks; DROP FUNCTION ledger.audit_test_commit_gate()`); err != nil {
		t.Fatal(err)
	}
	afterTermination, err := apiRepo.ReadSnapshot(ctx)
	if err != nil || string(afterTermination) != string(before) {
		t.Fatalf("terminated COMMIT changed durable snapshot: %v", err)
	}
	var auditAfterTermination int
	if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM ledger.audit_events`).Scan(&auditAfterTermination); err != nil || auditAfterTermination != auditBefore {
		t.Fatalf("terminated COMMIT changed audit: %d %v", auditAfterTermination, err)
	}
	t.Log("actual PostgreSQL backend termination during observed COMMIT: no partial journal, cursor, or audit; retry follows")
	result, err := scannerRepo.ApplyBlock(ctx, state, block106)
	if err != nil || result != "applied" {
		t.Fatalf("apply matching deposit block: result=%q err=%v", result, err)
	}
	if err := scannerRepo.VerifyStoredBlock(ctx, block106); err != nil {
		t.Fatalf("verify stored candidate: %v", err)
	}
	for _, mutate := range []func(*chain.VerifiedBlock){
		func(b *chain.VerifiedBlock) { b.Header.ReceiptRoot = integrationHash(99) },
		func(b *chain.VerifiedBlock) { b.Header.Number = 999 },
		func(b *chain.VerifiedBlock) { b.Candidates = nil },
		func(b *chain.VerifiedBlock) { b.Candidates[0].Amount = domain.Wei{} },
	} {
		changed := block106
		changed.Candidates = append([]chain.Candidate(nil), block106.Candidates...)
		mutate(&changed)
		if err := scannerRepo.VerifyStoredBlock(ctx, changed); !errors.Is(err, chain.ErrIntegrity) {
			t.Fatalf("mismatched evidence not rejected: %v", err)
		}
	}
	result, err = scannerRepo.ApplyBlock(ctx, state, block106)
	if err != nil || result != "replay" {
		t.Fatalf("exact block replay: result=%q err=%v", result, err)
	}
	state.CursorNumber, state.CursorHash = 106, block106.Header.Hash

	amount02, err := domain.ParseWei("20000000000000000", false)
	if err != nil {
		t.Fatal(err)
	}
	block107 := integrationBlock(107, state.CursorHash, []chain.Candidate{{
		TxHash: integrationHash(202), BlockHash: integrationHash(107), From: integrationAddress(t, "0x0000000000000000000000000000000000000003"),
		To: receiver, Amount: amount02, TxIndex: 0, ReceiptOK: true,
	}})
	result, err = scannerRepo.ApplyBlock(ctx, state, block107)
	if err != nil || result != "applied" {
		t.Fatalf("apply unrecognized deposit block: result=%q err=%v", result, err)
	}
	state.CursorNumber, state.CursorHash = 107, block107.Header.Hash

	snapshot, err := apiRepo.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("read financial snapshot: %v", err)
	}
	var view struct {
		Scanner struct {
			Status       string `json:"status"`
			CursorHeight string `json:"cursorHeight"`
		} `json:"scanner"`
		Balances struct {
			ClientWei       string `json:"clientWei"`
			UnrecognizedWei string `json:"unrecognizedWei"`
			AssetWei        string `json:"assetDebitWei"`
		} `json:"balances"`
		Orders []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"orders"`
	}
	if err := json.Unmarshal(snapshot, &view); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if view.Scanner.CursorHeight != "107" || view.Balances.ClientWei != "10000000000000000" ||
		view.Balances.UnrecognizedWei != "20000000000000000" || view.Balances.AssetWei != "30000000000000000" {
		t.Fatalf("financial balances/cursor mismatch: %#v", view)
	}
	if len(view.Orders) != 1 || view.Orders[0].ID != orderID || view.Orders[0].State != "CLOSED" {
		t.Fatalf("matched order was not closed exactly once: %#v", view.Orders)
	}
	if _, _, replayed, err := apiRepo.ActivateOrder(ctx, key, activation); err != nil || !replayed {
		t.Fatalf("closed-order idempotent replay failed: replayed=%v err=%v", replayed, err)
	}
	if _, err := scannerRepo.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile after financial postings: %v", err)
	}

	// Reconciliation must distinguish a proven invariant mismatch from an
	// unavailable database so the scanner can make the correct state transition.
	var clientDepositID int64
	if err := adminPool.QueryRow(ctx, `SELECT id FROM ledger.deposits WHERE tx_hash = $1`, integrationHash(201).Bytes()).Scan(&clientDepositID); err != nil {
		t.Fatalf("find client deposit for reconciliation fault: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `UPDATE ledger.postings SET credit_account = 'LIABILITY_UNRECOGNIZED' WHERE deposit_id = $1`, clientDepositID); err != nil {
		t.Fatalf("inject isolated reconciliation fault: %v", err)
	}
	if _, err := scannerRepo.Reconcile(ctx); !errors.Is(err, ErrReconciliationInvariant) {
		t.Fatalf("reconciliation mismatch was not classified as an invariant: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `UPDATE ledger.postings SET credit_account = 'LIABILITY_CLIENT' WHERE deposit_id = $1`, clientDepositID); err != nil {
		t.Fatalf("restore isolated reconciliation fixture: %v", err)
	}
	if _, err := scannerRepo.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile after fixture restoration: %v", err)
	}

	// Two matching transfers in one block: the transaction index decides which
	// closes the active order. Concurrent duplicate block attempts must converge.
	activation.Header = block107.Header
	activation.ProviderAHeight, activation.ProviderBHeight = 107, 107
	activation.ObservedAt = time.Now().UTC()
	secondKeys := []string{"33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"}
	distinct := make([]activationResult, len(secondKeys))
	for i := range distinct {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			distinct[index].id, distinct[index].height, distinct[index].replayed, distinct[index].err = apiRepo.ActivateOrder(ctx, secondKeys[index], activation)
		}(i)
	}
	group.Wait()
	created, conflicts := 0, 0
	var secondOrderID string
	for _, result := range distinct {
		if result.err == nil && !result.replayed && result.id != "" && result.height == 107 {
			created++
			secondOrderID = result.id
		} else if IsOrderConflict(result.err) {
			conflicts++
		} else {
			t.Fatalf("unexpected concurrent distinct-key result: %#v", result)
		}
	}
	if created != 1 || conflicts != 1 || secondOrderID == orderID {
		t.Fatalf("distinct-key activation: created=%d conflicts=%d", created, conflicts)
	}
	if id, height, replayed, err := apiRepo.ActivateOrder(ctx, key, activation); err != nil || !replayed || id != orderID || height != 105 {
		t.Fatalf("old activation replay after new order: %s %d %v %v", id, height, replayed, err)
	}
	var activeID string
	if err := adminPool.QueryRow(ctx, `SELECT id::text FROM ledger.orders WHERE state='ACTIVE'`).Scan(&activeID); err != nil || activeID != secondOrderID {
		t.Fatalf("old replay changed active order: %s %v", activeID, err)
	}
	block108 := integrationBlock(108, state.CursorHash, []chain.Candidate{
		{TxHash: integrationHash(204), BlockHash: integrationHash(108), From: fromA, To: receiver, Amount: amount01, TxIndex: 0, ReceiptOK: true},
		{TxHash: integrationHash(205), BlockHash: integrationHash(108), From: fromA, To: receiver, Amount: amount01, TxIndex: 1, ReceiptOK: true},
	})
	type applyOutcome struct {
		result string
		err    error
	}
	outcomes := make(chan applyOutcome, 100)
	for i := 0; i < cap(outcomes); i++ {
		go func() {
			result, err := scannerRepo.ApplyBlock(ctx, state, block108)
			outcomes <- applyOutcome{result, err}
		}()
	}
	applied := 0
	for i := 0; i < cap(outcomes); i++ {
		outcome := <-outcomes
		if outcome.err != nil || (outcome.result != "applied" && outcome.result != "replay") {
			t.Fatalf("concurrent apply failed: %#v", outcome)
		}
		if outcome.result == "applied" {
			applied++
		}
	}
	if applied != 1 {
		t.Fatalf("expected exactly one block commit, got %d", applied)
	}
	state.CursorNumber, state.CursorHash = 108, block108.Header.Hash
	var credits []string
	if err := adminPool.QueryRow(ctx, `SELECT array_agg(credit_account ORDER BY tx_index) FROM ledger.deposits WHERE block_number = 108`).Scan(&credits); err != nil || len(credits) != 2 || credits[0] != "LIABILITY_CLIENT" || credits[1] != "LIABILITY_UNRECOGNIZED" {
		t.Fatalf("wrong deterministic deposit order: %v err=%v", credits, err)
	}
	if err := scannerRepo.VerifyStoredBlock(ctx, block108); err != nil {
		t.Fatalf("verify two candidate block: %v", err)
	}
	reversed := block108
	reversed.Candidates = []chain.Candidate{block108.Candidates[1], block108.Candidates[0]}
	if err := scannerRepo.VerifyStoredBlock(ctx, reversed); !errors.Is(err, chain.ErrIntegrity) {
		t.Fatalf("reversed evidence not rejected: %v", err)
	}

	// A repeated copy of candidate 0 must not impersonate the full two-candidate
	// replay. Use an isolated SQL transaction to roll back the intentional halt.
	duplicateReplay := block108.Candidates[0]
	encodedReplay, err := json.Marshal([]map[string]any{
		{"txHash": duplicateReplay.TxHash.String(), "blockHash": duplicateReplay.BlockHash.String(), "from": duplicateReplay.From.String(), "to": duplicateReplay.To.String(), "amountWei": duplicateReplay.Amount.String(), "txIndex": 0, "receiptStatus": 1},
		{"txHash": duplicateReplay.TxHash.String(), "blockHash": duplicateReplay.BlockHash.String(), "from": duplicateReplay.From.String(), "to": duplicateReplay.To.String(), "amountWei": duplicateReplay.Amount.String(), "txIndex": 0, "receiptStatus": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	replayTx, err := scannerPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer replayTx.Rollback(ctx)
	if err := replayTx.QueryRow(ctx, `SELECT ledger.apply_block($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb)`, int64(state.CursorNumber), state.CursorHash.Bytes(), int64(108), block108.Header.Hash.Bytes(), block108.Header.ParentHash.Bytes(), block108.Header.TxRoot.Bytes(), block108.Header.ReceiptRoot.Bytes(), int64(block108.Header.Timestamp), int32(2), true, string(encodedReplay)).Scan(&result); err != nil || result != "halted" {
		t.Fatalf("duplicate candidate replay not rejected: %q err=%v", result, err)
	}
	if err := replayTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := scannerRepo.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile after concurrency: %v", err)
	}

	// The expanded reconciliation must detect evidence metadata drift and
	// orphaned audit events, not just balance/posting inconsistencies.
	blockEvidenceTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blockEvidenceTx.Exec(ctx, `UPDATE ledger.audit_events
		SET metadata=jsonb_set(metadata, '{candidateCount}', '999'::jsonb)
		WHERE event_type='BLOCK_APPLIED' AND block_number=108`); err != nil {
		_ = blockEvidenceTx.Rollback(ctx)
		t.Fatal(err)
	}
	var evidenceMismatches int
	if err := blockEvidenceTx.QueryRow(ctx, `SELECT (ledger.reconcile()->>'blockEvidenceMismatches')::integer`).Scan(&evidenceMismatches); err != nil || evidenceMismatches == 0 {
		_ = blockEvidenceTx.Rollback(ctx)
		t.Fatalf("candidate-count evidence drift not detected: %d %v", evidenceMismatches, err)
	}
	if err := blockEvidenceTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	orphanAuditTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var orphanDepositID int64
	if err := orphanAuditTx.QueryRow(ctx, `SELECT id FROM ledger.deposits WHERE tx_hash=$1`, integrationHash(202).Bytes()).Scan(&orphanDepositID); err != nil {
		_ = orphanAuditTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := orphanAuditTx.Exec(ctx, `DELETE FROM ledger.postings WHERE deposit_id=$1`, orphanDepositID); err != nil {
		_ = orphanAuditTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := orphanAuditTx.Exec(ctx, `DELETE FROM ledger.deposits WHERE id=$1`, orphanDepositID); err != nil {
		_ = orphanAuditTx.Rollback(ctx)
		t.Fatal(err)
	}
	var orphanAuditEvents int
	if err := orphanAuditTx.QueryRow(ctx, `SELECT (ledger.reconcile()->>'orphanAuditEvents')::integer`).Scan(&orphanAuditEvents); err != nil || orphanAuditEvents == 0 {
		_ = orphanAuditTx.Rollback(ctx)
		t.Fatalf("orphan DEPOSIT_POSTED event not detected: %d %v", orphanAuditEvents, err)
	}
	if err := orphanAuditTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// An unrecognized deposit processed before any order activation must retain
	// NO_ACTIVE_ORDER even after a later order exists.
	reasonTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reasonDepositID int64
	if err := reasonTx.QueryRow(ctx, `SELECT id FROM ledger.deposits WHERE tx_hash=$1`, integrationHash(202).Bytes()).Scan(&reasonDepositID); err != nil {
		_ = reasonTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := reasonTx.Exec(ctx, `UPDATE ledger.deposits SET reason='AMOUNT_MISMATCH' WHERE id=$1`, reasonDepositID); err != nil {
		_ = reasonTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := reasonTx.Exec(ctx, `UPDATE ledger.audit_events SET metadata=jsonb_set(metadata, '{reason}', '"AMOUNT_MISMATCH"'::jsonb)
		WHERE event_type='DEPOSIT_POSTED' AND object_id=$1`, fmt.Sprint(reasonDepositID)); err != nil {
		_ = reasonTx.Rollback(ctx)
		t.Fatal(err)
	}
	var reasonMismatches int
	if err := reasonTx.QueryRow(ctx, `SELECT (ledger.reconcile()->>'reasonClassificationMismatches')::integer`).Scan(&reasonMismatches); err != nil || reasonMismatches == 0 {
		_ = reasonTx.Rollback(ctx)
		t.Fatalf("incorrect reason priority not detected: %d %v", reasonMismatches, err)
	}
	if err := reasonTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// Simulate a previously eligible exact candidate incorrectly left as
	// unrecognized before the order's actual matched deposit. Reconciliation
	// must detect that the later client credit was not the first eligible one.
	firstEligibleTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var matchedDepositID, laterUnrecognizedID int64
	if err := firstEligibleTx.QueryRow(ctx, `SELECT id FROM ledger.deposits WHERE tx_hash=$1`, integrationHash(204).Bytes()).Scan(&matchedDepositID); err != nil {
		_ = firstEligibleTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := firstEligibleTx.QueryRow(ctx, `SELECT id FROM ledger.deposits WHERE tx_hash=$1`, integrationHash(205).Bytes()).Scan(&laterUnrecognizedID); err != nil {
		_ = firstEligibleTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := firstEligibleTx.Exec(ctx, `UPDATE ledger.deposits SET tx_index=2 WHERE id=$1`, matchedDepositID); err != nil {
		_ = firstEligibleTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := firstEligibleTx.Exec(ctx, `UPDATE ledger.deposits SET tx_index=0 WHERE id=$1`, laterUnrecognizedID); err != nil {
		_ = firstEligibleTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := firstEligibleTx.Exec(ctx, `UPDATE ledger.deposits SET tx_index=1 WHERE id=$1`, matchedDepositID); err != nil {
		_ = firstEligibleTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := firstEligibleTx.Exec(ctx, `UPDATE ledger.audit_events earlier SET created_at=(
		SELECT activated.created_at + (closed.created_at-activated.created_at)/2
		FROM ledger.audit_events activated JOIN ledger.audit_events closed ON closed.object_id=activated.object_id
		WHERE activated.event_type='ORDER_ACTIVATED' AND closed.event_type='ORDER_CLOSED'
		AND closed.object_id=(SELECT order_id::text FROM ledger.deposits WHERE id=$1)
	) WHERE earlier.event_type='DEPOSIT_POSTED' AND earlier.object_id=$2`, matchedDepositID, fmt.Sprint(laterUnrecognizedID)); err != nil {
		_ = firstEligibleTx.Rollback(ctx)
		t.Fatal(err)
	}
	var firstEligibleMismatches int
	if err := firstEligibleTx.QueryRow(ctx, `SELECT (ledger.reconcile()->>'firstEligibleDepositMismatches')::integer`).Scan(&firstEligibleMismatches); err != nil || firstEligibleMismatches == 0 {
		_ = firstEligibleTx.Rollback(ctx)
		t.Fatalf("earlier eligible deposit not detected: %d %v", firstEligibleMismatches, err)
	}
	if err := firstEligibleTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// Direct constraint checks use separate rolled-back administrator transactions.
	for name, query := range map[string]string{
		"duplicate posting PK":  `INSERT INTO ledger.postings SELECT * FROM ledger.postings LIMIT 1`,
		"duplicate tx hash":     `UPDATE ledger.deposits SET tx_hash=(SELECT tx_hash FROM ledger.deposits WHERE block_number=108 AND tx_index=0) WHERE block_number=108 AND tx_index=1`,
		"duplicate position":    `UPDATE ledger.deposits SET tx_index=0 WHERE block_number=108 AND tx_index=1`,
		"wrong block FK":        `UPDATE ledger.deposits SET block_number=999999 WHERE block_number=108 AND tx_index=0`,
		"wrong order FK":        `UPDATE ledger.deposits SET order_id='ffffffff-ffff-4fff-8fff-ffffffffffff' WHERE block_number=108 AND tx_index=0`,
		"invalid order state":   `UPDATE ledger.orders SET state='INVALID'`,
		"invalid debit account": `UPDATE ledger.postings SET debit_account='INVALID'`,
		"invalid null evidence": `UPDATE ledger.deposits SET amount_wei=NULL WHERE block_number=108 AND tx_index=0`,
	} {
		tx, err := adminPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, rejected := tx.Exec(ctx, query)
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if rejected == nil {
			t.Fatalf("database constraint accepted %s", name)
		}
	}
	missingTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missingTx.Exec(ctx, `DELETE FROM ledger.postings WHERE deposit_id=(SELECT id FROM ledger.deposits WHERE block_number=108 AND tx_index=0)`); err != nil {
		_ = missingTx.Rollback(ctx)
		t.Fatal(err)
	}
	var missing int
	if err := missingTx.QueryRow(ctx, `SELECT (ledger.reconcile()->>'missingPostings')::integer`).Scan(&missing); err != nil || missing != 1 {
		_ = missingTx.Rollback(ctx)
		t.Fatalf("missing posting not detected: %d %v", missing, err)
	}
	if err := missingTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	activationAnchorTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := activationAnchorTx.Exec(ctx, `UPDATE ledger.orders SET provider_a_height=107 WHERE id=$1`, orderID); err != nil {
		_ = activationAnchorTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := activationAnchorTx.Exec(ctx, `UPDATE ledger.audit_events
		SET metadata=jsonb_set(metadata, '{providerAHeight}', to_jsonb(107::bigint))
		WHERE event_type='ORDER_ACTIVATED' AND object_id=$1`, orderID); err != nil {
		_ = activationAnchorTx.Rollback(ctx)
		t.Fatal(err)
	}
	var anchorMismatches, activationAuditMismatches int
	if err := activationAnchorTx.QueryRow(ctx, `SELECT
		(ledger.reconcile()->>'activationAnchorMismatches')::integer,
		(ledger.reconcile()->>'activationAuditMismatches')::integer`).Scan(&anchorMismatches, &activationAuditMismatches); err != nil || anchorMismatches != 1 || activationAuditMismatches != 0 {
		_ = activationAnchorTx.Rollback(ctx)
		t.Fatalf("activation anchor invariant not isolated: anchor=%d audit=%d err=%v", anchorMismatches, activationAuditMismatches, err)
	}
	if err := activationAnchorTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	activationAuditTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := activationAuditTx.Exec(ctx, `UPDATE ledger.audit_events
		SET metadata=jsonb_set(metadata, '{activationHash}', to_jsonb(repeat('ff', 32)))
		WHERE event_type='ORDER_ACTIVATED' AND object_id=$1`, orderID); err != nil {
		_ = activationAuditTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := activationAuditTx.QueryRow(ctx, `SELECT (ledger.reconcile()->>'activationAuditMismatches')::integer`).Scan(&activationAuditMismatches); err != nil || activationAuditMismatches != 1 {
		_ = activationAuditTx.Rollback(ctx)
		t.Fatalf("activation audit metadata tampering not detected: %d %v", activationAuditMismatches, err)
	}
	if err := activationAuditTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	invalidObservedAtTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := invalidObservedAtTx.Exec(ctx, `UPDATE ledger.audit_events
		SET metadata=jsonb_set(metadata, '{observedAt}', to_jsonb('not-a-timestamp'::text))
		WHERE event_type='ORDER_ACTIVATED' AND object_id=$1`, orderID); err != nil {
		_ = invalidObservedAtTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := invalidObservedAtTx.QueryRow(ctx, `SELECT (ledger.reconcile()->>'activationAuditMismatches')::integer`).Scan(&activationAuditMismatches); err != nil || activationAuditMismatches != 1 {
		_ = invalidObservedAtTx.Rollback(ctx)
		t.Fatalf("invalid activation observedAt must be reported as an audit mismatch, not abort reconciliation: %d %v", activationAuditMismatches, err)
	}
	if err := invalidObservedAtTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	initializationAuditTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := initializationAuditTx.Exec(ctx, `UPDATE ledger.audit_events
		SET metadata=jsonb_set(metadata, '{anchorHash}', to_jsonb(repeat('ff', 32)))
		WHERE event_type='LEDGER_INITIALIZED'`); err != nil {
		_ = initializationAuditTx.Rollback(ctx)
		t.Fatal(err)
	}
	var initializationAuditMismatches int
	if err := initializationAuditTx.QueryRow(ctx, `SELECT (ledger.reconcile()->>'initializationAuditMismatches')::integer`).Scan(&initializationAuditMismatches); err != nil || initializationAuditMismatches != 1 {
		_ = initializationAuditTx.Rollback(ctx)
		t.Fatalf("initialization audit tampering not detected: %d %v", initializationAuditMismatches, err)
	}
	if err := initializationAuditTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	beforeConflicts, err := apiRepo.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, conflict := range []string{"changed amount", "different hash at same position", "same hash at next block"} {
		height := int64(108)
		h := block108.Header
		count := int32(2)
		candidates := make([]map[string]any, 0, 2)
		for _, c := range block108.Candidates {
			candidates = append(candidates, map[string]any{"txHash": c.TxHash.String(), "blockHash": c.BlockHash.String(), "from": c.From.String(), "to": c.To.String(), "amountWei": c.Amount.String(), "txIndex": c.TxIndex, "receiptStatus": 1})
		}
		switch conflict {
		case "changed amount":
			candidates[0]["amountWei"] = "1"
		case "different hash at same position":
			candidates[0]["txHash"] = integrationHash(250).String()
		case "same hash at next block":
			height = 109
			h = integrationBlock(109, state.CursorHash, nil).Header
			count = 1
			candidates = candidates[:1]
			candidates[0]["blockHash"] = h.Hash.String()
		}
		payload, err := json.Marshal(candidates)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := scannerPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var outcome string
		err = tx.QueryRow(ctx, `SELECT ledger.apply_block($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb)`, int64(state.CursorNumber), state.CursorHash.Bytes(), height, h.Hash.Bytes(), h.ParentHash.Bytes(), h.TxRoot.Bytes(), h.ReceiptRoot.Bytes(), int64(h.Timestamp), count, true, string(payload)).Scan(&outcome)
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
			t.Fatal(rollbackErr)
		}
		if err != nil || outcome != "halted" {
			t.Fatalf("%s: conflicting evidence not halted: %s %v", conflict, outcome, err)
		}
	}
	afterConflicts, err := apiRepo.ReadSnapshot(ctx)
	if err != nil || string(beforeConflicts) != string(afterConflicts) {
		t.Fatalf("conflict tests changed durable snapshot: %v", err)
	}
	t.Log("SQL constraint matrix, replay conflicts, and audit-evidence tampering checks passed")

	// Force an integrity exception while an API worker is queued on the
	// scanner_state row. The lock acquired before the exception subtransaction
	// must remain held until HALTED and its audit event are committed.
	if err := scannerRepo.SetStatus(ctx, "READY"); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `CREATE FUNCTION ledger.audit_test_halt_gate() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		PERFORM pg_sleep(0.8);
		RAISE EXCEPTION USING ERRCODE='22023', MESSAGE='invalid_deposit_candidate';
	END $$;
	CREATE TRIGGER audit_test_halt_gate BEFORE INSERT ON ledger.blocks
	FOR EACH ROW EXECUTE FUNCTION ledger.audit_test_halt_gate()`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = adminPool.Exec(context.Background(), `DROP TRIGGER IF EXISTS audit_test_halt_gate ON ledger.blocks; DROP FUNCTION IF EXISTS ledger.audit_test_halt_gate()`)
	}()
	wrongRecipient := integrationAddress(t, "0x0000000000000000000000000000000000000004")
	badBlock := integrationBlock(109, state.CursorHash, []chain.Candidate{{
		TxHash: integrationHash(203), BlockHash: integrationHash(109), From: fromA, To: wrongRecipient,
		Amount: amount01, TxIndex: 0, ReceiptOK: true,
	}})
	type blockApplyResult struct {
		result string
		err    error
	}
	applyDone := make(chan blockApplyResult, 1)
	go func() {
		result, err := scannerRepo.ApplyBlock(ctx, state, badBlock)
		applyDone <- blockApplyResult{result: result, err: err}
	}()
	waitActivity := func(applicationName, queryPart, waitType, waitEvent string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			var waiting bool
			if err := adminPool.QueryRow(ctx, `SELECT EXISTS(
				SELECT 1 FROM pg_stat_activity WHERE application_name=$1
				AND query ILIKE '%' || $2 || '%' AND wait_event_type=$3
				AND ($4='' OR wait_event=$4))`, applicationName, queryPart, waitType, waitEvent).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				return
			}
			select {
			case outcome := <-applyDone:
				t.Fatalf("block apply finished before %s wait was observed: %#v", applicationName, outcome)
			default:
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("did not observe %s waiting on %s/%s", applicationName, waitType, waitEvent)
	}
	waitActivity("ledger-integration-scanner", "ledger.apply_block", "Timeout", "PgSleep")
	haltActivation := activation
	haltActivation.Header = block108.Header
	haltActivation.ProviderAHeight, haltActivation.ProviderBHeight = 108, 108
	haltActivation.ObservedAt = time.Now().UTC()
	concurrentActivation := make(chan error, 1)
	go func() {
		_, _, _, err := apiRepo.ActivateOrder(ctx, "55555555-5555-4555-8555-555555555555", haltActivation)
		concurrentActivation <- err
	}()
	waitActivity("ledger-integration-api", "ledger.activate_order", "Lock", "")
	haltApplyResult := <-applyDone
	if haltApplyResult.err != nil || haltApplyResult.result != "halted" {
		t.Fatalf("integrity exception did not commit HALTED: result=%q err=%v", haltApplyResult.result, haltApplyResult.err)
	}
	if activationErr := <-concurrentActivation; !IsLedgerHalted(activationErr) {
		t.Fatalf("concurrent activation escaped the HALTED serialization gate: %v", activationErr)
	}
	t.Log("concurrent API activation remained blocked through SQL exception rollback and was rejected after durable HALTED commit")
	state, err = scannerRepo.ReadState(ctx)
	if err != nil || state.Status != "HALTED" || state.CursorNumber != 108 {
		t.Fatalf("integrity halt was not durable/atomic: state=%#v err=%v", state, err)
	}
	var badBlockCount, badDepositCount int
	if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM ledger.blocks WHERE block_number = 109`).Scan(&badBlockCount); err != nil {
		t.Fatal(err)
	}
	if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM ledger.deposits WHERE tx_hash = $1`, integrationHash(203).Bytes()).Scan(&badDepositCount); err != nil {
		t.Fatal(err)
	}
	if badBlockCount != 0 || badDepositCount != 0 {
		t.Fatalf("failed block left partial financial writes: blocks=%d deposits=%d", badBlockCount, badDepositCount)
	}
	if _, _, found, err := apiRepo.LookupActivation(ctx, key); err != nil || !found {
		t.Fatalf("idempotent lookup failed after durable halt: found=%v err=%v", found, err)
	}
	newKey := "22222222-2222-4222-8222-222222222222"
	if _, _, _, err := apiRepo.ActivateOrder(ctx, newKey, activation); err == nil || !IsOrderConflict(err) {
		t.Fatalf("new activation was not rejected after durable halt: %v", err)
	}
	if _, err := scannerRepo.Reconcile(ctx); err != nil {
		t.Fatalf("reconciliation after rolled-back bad block: %v", err)
	}
}

func requiredTestEnv(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Fatalf("%s is required when LEDGER_TEST_MIGRATOR_DSN is set", name)
	}
	return value
}

func openIntegrationPool(t *testing.T, ctx context.Context, dsn, applicationName string, maxConnections int32) *pgxpool.Pool {
	t.Helper()
	pool, err := OpenPool(ctx, dsn, applicationName, maxConnections)
	if err != nil {
		t.Fatalf("open %s pool: %v", applicationName, err)
	}
	return pool
}

func integrationHash(value byte) domain.Hash {
	var hash domain.Hash
	for i := range hash {
		hash[i] = value
	}
	return hash
}

func integrationAddress(t *testing.T, value string) domain.Address {
	t.Helper()
	address, err := domain.ParseAddress(value)
	if err != nil {
		t.Fatal(err)
	}
	return address
}

func integrationBlock(height uint64, parent domain.Hash, candidates []chain.Candidate) chain.VerifiedBlock {
	return chain.VerifiedBlock{
		Header: chain.Header{
			Number: height, Hash: integrationHash(byte(height)), ParentHash: parent,
			TxRoot: integrationHash(0x31), ReceiptRoot: integrationHash(0x32), Timestamp: 1_700_000_000 + height,
		},
		TransactionCount: uint64(len(candidates)), ReceiptsVerified: true, Candidates: candidates,
	}
}
