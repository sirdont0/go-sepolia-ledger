package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
	"github.com/sirdont0/sepolia-ledger/internal/postgres"
)

type fakeChain struct {
	anchor       chain.Header
	finalized    chain.FinalizedRange
	headers      map[uint64]chain.Header
	blocks       map[uint64]chain.VerifiedBlock
	finalizedErr error
	verifyErr    error
	agreeDelay   time.Duration
}

func (f *fakeChain) CheckIdentity(context.Context) error                 { return nil }
func (f *fakeChain) InitialAnchor(context.Context) (chain.Header, error) { return f.anchor, nil }
func (f *fakeChain) FinalizedRange(context.Context) (chain.FinalizedRange, error) {
	return f.finalized, f.finalizedErr
}
func (f *fakeChain) AgreeHeader(ctx context.Context, height uint64) (chain.Header, error) {
	if f.agreeDelay > 0 {
		timer := time.NewTimer(f.agreeDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return chain.Header{}, ctx.Err()
		case <-timer.C:
		}
	}
	header, ok := f.headers[height]
	if !ok {
		return chain.Header{}, errors.New("header not found")
	}
	return header, nil
}
func (f *fakeChain) VerifyBlock(_ context.Context, height uint64) (chain.VerifiedBlock, error) {
	if f.verifyErr != nil {
		return chain.VerifiedBlock{}, f.verifyErr
	}
	block, ok := f.blocks[height]
	if !ok {
		return chain.VerifiedBlock{}, errors.New("block not found")
	}
	return block, nil
}

type fakeStore struct {
	state                postgres.ScannerState
	initialized          bool
	blocks               map[uint64]domain.Hash
	applyResult          string
	applyReplayCommit    bool
	applyErr             error
	applyErrAfterCommit  bool
	storedHashErr        error
	verifyStoredErr      error
	verifyStoredCalls    int
	storedBlocks         map[uint64]chain.VerifiedBlock
	reconcileErr         error
	reconcileErrSequence []error
	reconcileCalls       int
	latchReason          string
	latchErrSequence     []error
	latchCalls           int
	applyCancel          context.CancelFunc
}

func (f *fakeStore) ReadState(context.Context) (postgres.ScannerState, error) {
	if !f.initialized {
		return postgres.ScannerState{}, chain.ErrNotInitialized
	}
	return f.state, nil
}
func (f *fakeStore) ReadStoredBlockHash(_ context.Context, height uint64) (domain.Hash, error) {
	if f.storedHashErr != nil {
		return domain.Hash{}, f.storedHashErr
	}
	hash, ok := f.blocks[height]
	if !ok {
		return domain.Hash{}, errors.New("stored block not found")
	}
	return hash, nil
}
func (f *fakeStore) VerifyStoredBlock(_ context.Context, expected chain.VerifiedBlock) error {
	f.verifyStoredCalls++
	if f.verifyStoredErr != nil {
		return f.verifyStoredErr
	}
	stored, ok := f.storedBlocks[expected.Header.Number]
	if !ok || !reflect.DeepEqual(stored, expected) {
		return chain.ErrIntegrity
	}
	return nil
}
func (f *fakeStore) Initialize(_ context.Context, anchor chain.Header, receiver domain.Address) error {
	genesis, _ := domain.ParseHash("0x25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9")
	f.state = postgres.ScannerState{
		ChainID: 11155111, GenesisHash: genesis, Receiver: receiver,
		AnchorNumber: anchor.Number, AnchorHash: anchor.Hash,
		CursorNumber: anchor.Number, CursorHash: anchor.Hash, Status: "READY",
	}
	f.initialized = true
	return nil
}
func (f *fakeStore) ApplyBlock(_ context.Context, _ postgres.ScannerState, block chain.VerifiedBlock) (string, error) {
	if f.applyErr != nil {
		if f.applyErrAfterCommit {
			f.commitBlock(block)
		}
		if f.applyCancel != nil {
			f.applyCancel()
		}
		return "", f.applyErr
	}
	result := f.applyResult
	if result == "" {
		result = "applied"
	}
	if result == "applied" {
		f.commitBlock(block)
	} else if result == "replay" && f.applyReplayCommit {
		// Model a concurrent scanner that committed the same block after this
		// service read its older cursor but before ApplyBlock acquired the lock.
		f.commitBlock(block)
	}
	if f.applyCancel != nil {
		f.applyCancel()
	}
	return result, nil
}
func (f *fakeStore) commitBlock(block chain.VerifiedBlock) {
	f.state.CursorNumber = block.Header.Number
	f.state.CursorHash = block.Header.Hash
	f.state.Status = "READY"
	if f.blocks == nil {
		f.blocks = make(map[uint64]domain.Hash)
	}
	f.blocks[block.Header.Number] = block.Header.Hash
	if f.storedBlocks == nil {
		f.storedBlocks = make(map[uint64]chain.VerifiedBlock)
	}
	f.storedBlocks[block.Header.Number] = block
}
func (f *fakeStore) LatchIntegrityFailure(_ context.Context, reason string) error {
	f.latchCalls++
	if f.latchCalls <= len(f.latchErrSequence) && f.latchErrSequence[f.latchCalls-1] != nil {
		return f.latchErrSequence[f.latchCalls-1]
	}
	f.latchReason = reason
	f.state.Status = "HALTED"
	f.state.IntegrityError = reason
	return nil
}
func (f *fakeStore) SetStatus(_ context.Context, status string) error {
	if f.state.Status != "HALTED" {
		f.state.Status = status
	}
	return nil
}
func (f *fakeStore) Reconcile(context.Context) (json.RawMessage, error) {
	f.reconcileCalls++
	if f.reconcileCalls <= len(f.reconcileErrSequence) {
		return json.RawMessage(`{}`), f.reconcileErrSequence[f.reconcileCalls-1]
	}
	return json.RawMessage(`{}`), f.reconcileErr
}

func testFixtures(t *testing.T) (*fakeChain, *fakeStore, domain.Address, chain.Header, chain.VerifiedBlock) {
	t.Helper()
	receiver, err := domain.ParseAddress("0x0000000000000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	anchorHash, _ := domain.ParseHash("0x0000000000000000000000000000000000000000000000000000000000000010")
	blockHash, _ := domain.ParseHash("0x0000000000000000000000000000000000000000000000000000000000000020")
	anchor := chain.Header{Number: 10, Hash: anchorHash}
	header := chain.Header{Number: 11, Hash: blockHash, ParentHash: anchorHash}
	block := chain.VerifiedBlock{Header: header, TransactionCount: 1}
	chainClient := &fakeChain{
		anchor:    anchor,
		finalized: chain.FinalizedRange{Height: 11, Header: header},
		headers:   map[uint64]chain.Header{10: anchor, 11: header},
		blocks:    map[uint64]chain.VerifiedBlock{11: block},
	}
	store := &fakeStore{blocks: make(map[uint64]domain.Hash)}
	store.state = postgres.ScannerState{
		ChainID:     11155111,
		GenesisHash: mustHash(t, "0x25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9"),
		Receiver:    receiver, AnchorNumber: 10, AnchorHash: anchorHash,
		CursorNumber: 10, CursorHash: anchorHash, Status: "READY",
	}
	store.initialized = true
	return chainClient, store, receiver, anchor, block
}

func mustHash(t *testing.T, value string) domain.Hash {
	t.Helper()
	hash, err := domain.ParseHash(value)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestRunCommitsVerifiedBlockAndStopsOnCancellation(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	ctx, cancel := context.WithCancel(context.Background())
	store.applyCancel = cancel
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	if err := service.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if store.state.CursorNumber != 11 || store.state.CursorHash != chainClient.finalized.Header.Hash {
		t.Fatalf("durable cursor not advanced: %#v", store.state)
	}
	if store.state.Status != "READY" {
		t.Fatalf("scanner status = %s", store.state.Status)
	}
}

func TestCatchupReconcilesWithoutDiscardingPreflightWhenRPCIsSlow(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	chainClient.agreeDelay = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	service.reconcileInterval = time.Millisecond
	becameReady := false
	service.SetReadinessCallback(func(ready bool) {
		if ready {
			becameReady = true
			cancel()
		}
	})
	if err := service.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if !becameReady || store.state.CursorNumber != 11 || store.state.Status != "READY" {
		t.Fatalf("slow preflight prevented catch-up: ready=%v state=%#v reconcileCalls=%d", becameReady, store.state, store.reconcileCalls)
	}
	if store.reconcileCalls < 2 {
		t.Fatalf("periodic reconciliation was skipped during catch-up: calls=%d", store.reconcileCalls)
	}
}

func TestRunDurablyHaltsOnIntegrityFailure(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	chainClient.verifyErr = chain.ErrIntegrity
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	err := service.Run(context.Background())
	if !errors.Is(err, chain.ErrIntegrity) {
		t.Fatalf("Run error = %v, want integrity error", err)
	}
	if store.state.Status != "HALTED" || store.latchReason == "" {
		t.Fatalf("integrity failure was not durably latched: %#v", store.state)
	}
}

func TestHaltRetriesUntilDurablePersistenceRecovers(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	chainClient.verifyErr = chain.ErrIntegrity
	store.latchErrSequence = []error{errors.New("postgres unavailable"), nil}
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	err := service.Run(context.Background())
	if !errors.Is(err, chain.ErrIntegrity) || store.state.Status != "HALTED" || store.latchCalls != 2 {
		t.Fatalf("halt was not retried and persisted: err=%v state=%#v latchCalls=%d", err, store.state, store.latchCalls)
	}
}

func TestRunRetriesTransientRPCFailureWithoutAdvancing(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	chainClient.finalizedErr = chain.ErrUnavailable
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(8*time.Millisecond, cancel)
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	if err := service.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if store.state.CursorNumber != 10 || store.state.Status != "DEGRADED" {
		t.Fatalf("transient failure changed cursor/status: %#v", store.state)
	}
}

func TestRunInitializesOnlyAnEmptyLedger(t *testing.T) {
	chainClient, store, receiver, anchor, _ := testFixtures(t)
	store.initialized = false
	chainClient.finalized = chain.FinalizedRange{Height: anchor.Number, Header: anchor}
	chainClient.headers = map[uint64]chain.Header{anchor.Number: anchor}
	chainClient.blocks = map[uint64]chain.VerifiedBlock{}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(8*time.Millisecond, cancel)
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	if err := service.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if !store.initialized || store.state.AnchorNumber != anchor.Number || store.state.CursorNumber != anchor.Number {
		t.Fatalf("empty ledger not initialized at agreed anchor: %#v", store.state)
	}
}

func TestStartupReconciliationInvariantHalts(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	store.reconcileErr = errors.Join(postgres.ErrReconciliationInvariant, errors.New("posting missing"))
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	err := service.Run(context.Background())
	if !errors.Is(err, chain.ErrIntegrity) || store.state.Status != "HALTED" {
		t.Fatalf("startup reconciliation failure did not halt: err=%v state=%#v", err, store.state)
	}
}

func TestStartupReconciliationUnavailableRetriesWithoutHalting(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	store.reconcileErr = errors.New("database connection refused")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(8*time.Millisecond, cancel)
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	if err := service.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if store.state.Status == "HALTED" || store.state.CursorNumber != 10 {
		t.Fatalf("transient reconciliation outage changed durable state: %#v", store.state)
	}
	if store.state.Status != "DEGRADED" || store.reconcileCalls < 2 {
		t.Fatalf("scanner did not retry in DEGRADED state: status=%s reconcileCalls=%d", store.state.Status, store.reconcileCalls)
	}
}

func TestPeriodicReconciliationInvariantDurablyHalts(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	store.reconcileErrSequence = []error{
		nil,
		errors.Join(postgres.ErrReconciliationInvariant, errors.New("posting account mismatch")),
	}
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	service.reconcileInterval = 0
	err := service.Run(context.Background())
	if !errors.Is(err, chain.ErrIntegrity) || store.state.Status != "HALTED" {
		t.Fatalf("periodic reconciliation invariant did not halt: err=%v state=%#v", err, store.state)
	}
	if store.reconcileCalls != 2 {
		t.Fatalf("periodic reconciliation calls = %d, want startup + one periodic check", store.reconcileCalls)
	}
}

func TestPeriodicReconciliationUnavailableRecovers(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	store.reconcileErrSequence = []error{nil, errors.New("temporary database outage"), nil}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	store.applyCancel = cancel
	service := New(chainClient, store, receiver, time.Millisecond, testLogger())
	service.reconcileInterval = 0
	if err := service.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if store.reconcileCalls < 3 || store.state.CursorNumber != 11 || store.state.Status != "READY" {
		t.Fatalf("scanner did not recover after reconciliation outage: calls=%d state=%#v", store.reconcileCalls, store.state)
	}
}

func TestReplayReadUnavailableDoesNotHalt(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	store.applyResult = "replay"
	store.applyReplayCommit = true
	store.verifyStoredErr = errors.New("temporary database outage")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store.applyCancel = cancel
	if err := New(chainClient, store, receiver, time.Millisecond, testLogger()).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if store.state.Status == "HALTED" || store.latchReason != "" {
		t.Fatal("transient replay read failure caused integrity halt")
	}
}

func TestFinalizedCursorHashMismatchHalts(t *testing.T) {
	chainClient, store, receiver, anchor, block := testFixtures(t)
	chainClient.finalized = chain.FinalizedRange{Height: anchor.Number, Header: block.Header}
	err := New(chainClient, store, receiver, time.Millisecond, testLogger()).Run(context.Background())
	if !errors.Is(err, chain.ErrIntegrity) || store.state.Status != "HALTED" {
		t.Fatalf("finalized hash conflict was not halted: %v", err)
	}
}

func TestSampledFinalizedHeadMismatchHaltsBeforeCommit(t *testing.T) {
	chainClient, store, receiver, anchor, block := testFixtures(t)
	block.Header.Hash = domain.Hash{99}
	chainClient.blocks[block.Header.Number] = block
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := New(chainClient, store, receiver, time.Millisecond, testLogger()).Run(ctx)
	if !errors.Is(err, chain.ErrIntegrity) || store.state.Status != "HALTED" ||
		store.state.CursorNumber != anchor.Number || len(store.blocks) != 0 {
		t.Fatalf("conflicting finalized block committed: err=%v state=%#v", err, store.state)
	}
}

func TestFinalizedPrefixIsPreflightedBeforeAnyBlockCommit(t *testing.T) {
	chainClient, store, receiver, anchor, block11 := testFixtures(t)
	hash12 := mustHash(t, "0x0000000000000000000000000000000000000000000000000000000000000030")
	divergent11 := mustHash(t, "0x0000000000000000000000000000000000000000000000000000000000000021")
	header12 := chain.Header{Number: 12, Hash: hash12, ParentHash: block11.Header.Hash}
	block12 := chain.VerifiedBlock{Header: header12, TransactionCount: 1}
	chainClient.finalized = chain.FinalizedRange{Height: 12, Header: header12}
	chainClient.headers[12] = header12
	chainClient.headers[11] = chain.Header{Number: 11, Hash: divergent11, ParentHash: anchor.Hash}
	chainClient.blocks[12] = block12
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := New(chainClient, store, receiver, time.Millisecond, testLogger()).Run(ctx)
	if !errors.Is(err, chain.ErrIntegrity) || store.state.Status != "HALTED" || store.state.CursorNumber != anchor.Number || len(store.blocks) != 0 {
		t.Fatalf("divergent finalized prefix was not rejected before mutation: err=%v state=%#v blocks=%v", err, store.state, store.blocks)
	}
}

func TestAmbiguousCommitRequiresFullStoredEvidenceReadback(t *testing.T) {
	chainClient, store, receiver, _, block := testFixtures(t)
	store.applyErr = errors.New("connection lost while acknowledging COMMIT")
	store.applyErrAfterCommit = true
	ctx, cancel := context.WithCancel(context.Background())
	store.applyCancel = cancel
	defer cancel()
	if err := New(chainClient, store, receiver, time.Millisecond, testLogger()).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if store.state.CursorNumber != block.Header.Number || store.state.CursorHash != block.Header.Hash || store.verifyStoredCalls != 1 {
		t.Fatalf("ambiguous commit was not resolved by full readback: state=%#v verifyCalls=%d", store.state, store.verifyStoredCalls)
	}
}

func TestAmbiguousCommitWithConflictingStoredEvidenceHalts(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	store.applyErr = errors.New("connection lost while acknowledging COMMIT")
	store.applyErrAfterCommit = true
	store.verifyStoredErr = chain.ErrIntegrity
	err := New(chainClient, store, receiver, time.Millisecond, testLogger()).Run(context.Background())
	if !errors.Is(err, chain.ErrIntegrity) || store.state.Status != "HALTED" || store.verifyStoredCalls != 1 {
		t.Fatalf("conflicting persisted evidence did not durably halt: err=%v state=%#v verifyCalls=%d", err, store.state, store.verifyStoredCalls)
	}
}

func TestRestartDoesNotClearDurableHalt(t *testing.T) {
	chainClient, store, receiver, _, _ := testFixtures(t)
	store.state.Status = "HALTED"
	store.state.IntegrityError = "previous integrity violation"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := New(chainClient, store, receiver, time.Millisecond, testLogger()).Run(ctx)
	if !errors.Is(err, errAlreadyHalted) || store.state.Status != "HALTED" || store.state.IntegrityError != "previous integrity violation" {
		t.Fatalf("restart did not preserve halt: err=%v state=%#v", err, store.state)
	}
}

func TestRestartRejectsChangedDurableIdentity(t *testing.T) {
	for _, field := range []string{"receiver", "chain", "genesis", "anchor"} {
		t.Run(field, func(t *testing.T) {
			client, store, receiver, anchor, _ := testFixtures(t)
			switch field {
			case "receiver":
				receiver[0] ^= 1
			case "chain":
				store.state.ChainID = 1
			case "genesis":
				store.state.GenesisHash[0] ^= 1
			case "anchor":
				anchor.Hash[0] ^= 1
				client.headers[anchor.Number] = anchor
			}
			before := store.state
			err := New(client, store, receiver, time.Millisecond, testLogger()).Run(context.Background())
			if !errors.Is(err, chain.ErrIntegrity) || store.state.Status != "HALTED" || store.state.CursorNumber != before.CursorNumber || store.state.CursorHash != before.CursorHash || store.state.AnchorHash != before.AnchorHash {
				t.Fatalf("changed identity not halted atomically: %v %#v", err, store.state)
			}
		})
	}
}
