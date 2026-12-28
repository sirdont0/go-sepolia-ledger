package audit_test

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
	"github.com/sirdont0/sepolia-ledger/internal/postgres"
	"github.com/sirdont0/sepolia-ledger/internal/scanner"
)

// Two independent processes use the same public synthetic fixture chain,
// before pg_dump and after pg_restore. The fixture key is not a funded wallet.
func TestRestoreContinuation(t *testing.T) {
	stage := os.Getenv("LEDGER_TEST_RESTORE_STAGE")
	if stage == "" {
		t.Skip("run scripts/test-postgres.sh recovery")
	}
	if stage != "source" && stage != "restored" {
		t.Fatal("unknown recovery stage")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := postgres.Migrate(ctx, os.Getenv("LEDGER_TEST_MIGRATOR_DSN")); err != nil {
		t.Fatal(err)
	}
	open := func(env string) *pgxpool.Pool {
		t.Helper()
		dsn := os.Getenv(env)
		if dsn == "" {
			t.Fatalf("%s is required", env)
		}
		p, err := postgres.OpenPool(ctx, dsn, "ledger-restore-audit", 3)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	admin, scanPool, apiPool := open("LEDGER_TEST_ADMIN_DSN"), open("LEDGER_TEST_SCANNER_DSN"), open("LEDGER_TEST_API_DSN")
	repo, api := postgres.NewScannerRepository(scanPool), postgres.NewAPIRepository(apiPool)
	timestamp, err := strconv.ParseUint(os.Getenv("LEDGER_TEST_FIXTURE_TIME"), 10, 64)
	if err != nil || timestamp == 0 {
		t.Fatal("missing recovery fixture timestamp")
	}
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte("sepolia-ledger/recovery/synthetic-test-only/v1")))
	if err != nil {
		t.Fatal(err)
	}
	receiver := common.Address{0x42}
	b := fixtureBuilder{t: t, key: key, now: timestamp, blocks: map[uint64]fixtureBlock{0: {header: genesisHeader(t)}}}
	b.append(100)
	b.append(101, payment{receiver, 10_000_000_000_000_000, 1})
	b.append(102, payment{receiver, 20_000_000_000_000_000, 1})
	a, bb := &fixtureRPC{blocks: b.blocks}, &fixtureRPC{blocks: b.blocks}
	head := func(n uint64) {
		for _, f := range []*fixtureRPC{a, bb} {
			f.latest.Store(n)
			f.finalized.Store(n)
		}
	}
	head(100)
	sa, sb := httptest.NewServer(a), httptest.NewServer(bb)
	defer sa.Close()
	defer sb.Close()
	ea, err := chain.DialEndpoint(ctx, "rpc-a", sa.URL, time.Second, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer ea.Close()
	eb, err := chain.DialEndpoint(ctx, "rpc-b", sb.URL, time.Second, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer eb.Close()
	clients := chain.NewClientSet(ea, eb, domain.Address(receiver))
	const orderKey = "11111111-2222-4333-8444-555555555555"
	check := func(height uint64, client, unrecognized, asset string, count int) {
		t.Helper()
		state, err := repo.ReadState(ctx)
		if err != nil || state.AnchorNumber != 100 || state.AnchorHash != domain.Hash(b.blocks[100].header.Hash()) || state.CursorNumber != height || state.CursorHash != domain.Hash(b.blocks[height].header.Hash()) || state.Status != "READY" {
			t.Fatalf("unexpected durable checkpoint: %+v %v", state, err)
		}
		raw, err := api.ReadSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := decodeSnapshot(raw)
		if err != nil {
			t.Fatal(err)
		}
		if snap.Balances.ClientWei != client || snap.Balances.UnrecognizedWei != unrecognized || snap.Balances.AssetDebitWei != asset || len(snap.Deposits) != count || snap.ActiveOrder != nil {
			t.Fatalf("unexpected balances or history: %+v", snap)
		}
		var deposits, postings, blocks, closed int
		if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM ledger.deposits),(SELECT count(*) FROM ledger.postings),(SELECT count(*) FROM ledger.blocks),(SELECT count(*) FROM ledger.orders WHERE state='CLOSED')`).Scan(&deposits, &postings, &blocks, &closed); err != nil {
			t.Fatal(err)
		}
		if deposits != count || postings != count || blocks != int(height-100) || closed != 1 {
			t.Fatalf("unexpected journal counts %d/%d/%d/%d", deposits, postings, blocks, closed)
		}
		for h := uint64(101); h <= height; h++ {
			verified, err := clients.VerifyBlock(ctx, h)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.VerifyStoredBlock(ctx, verified); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := repo.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	run := func() (func(), <-chan error) {
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- scanner.New(clients, repo, domain.Address(receiver), 20*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil))).Run(runCtx)
		}()
		return stop, done
	}
	wait := func(height uint64, done <-chan error) {
		t.Helper()
		for {
			state, err := repo.ReadState(ctx)
			if err == nil && state.CursorNumber == height && state.Status == "READY" {
				return
			}
			if err == nil && state.Status == "HALTED" {
				t.Fatalf("unexpected halt: %+v", state)
			}
			select {
			case err := <-done:
				t.Fatalf("scanner stopped before height %d: %v", height, err)
			case <-ctx.Done():
				t.Fatal("recovery timeout")
			case <-time.After(15 * time.Millisecond):
			}
		}
	}
	stopAndJoin := func(stop func(), done <-chan error) {
		t.Helper()
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("scanner did not stop")
		}
	}
	if stage == "source" {
		stop, done := run()
		defer stop()
		wait(100, done)
		anchor, err := clients.LatestHeader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, height, replayed, err := api.ActivateOrder(ctx, orderKey, anchor); err != nil || replayed || height != 100 {
			t.Fatalf("activation: %d %v %v", height, replayed, err)
		}
		head(101)
		wait(101, done)
		stopAndJoin(stop, done)
		check(101, "10000000000000000", "0", "10000000000000000", 1)
		t.Log("source checkpoint: anchor=100 cursor=101, one matched deposit, exact reconciliation")
		return
	}
	head(101)
	check(101, "10000000000000000", "0", "10000000000000000", 1)
	originalID, _, found, err := api.LookupActivation(ctx, orderKey)
	if err != nil || !found || originalID == "" {
		t.Fatalf("restored activation missing: %v", err)
	}
	head(102)
	stop, done := run()
	defer stop()
	wait(102, done)
	stopAndJoin(stop, done)
	check(102, "10000000000000000", "20000000000000000", "30000000000000000", 2)
	stop2, done2 := run()
	defer stop2()
	wait(102, done2)
	// Observe at least one full additional scanner polling cycle.
	select {
	case err := <-done2:
		t.Fatalf("restart failed: %v", err)
	case <-time.After(100 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stopAndJoin(stop2, done2)
	check(102, "10000000000000000", "20000000000000000", "30000000000000000", 2)
	id, _, found, err := api.LookupActivation(ctx, orderKey)
	if err != nil || !found || id != originalID {
		t.Fatal("order identity changed after recovery")
	}
	t.Log("restored scanner: anchor=100, cursor 101 -> 102; restart preserved both deposits, postings, order and exact 0.01/0.02/0.03 ETH")
}
