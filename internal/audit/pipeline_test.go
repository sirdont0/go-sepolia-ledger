package audit_test

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
	"github.com/sirdont0/sepolia-ledger/internal/httpapi"
	"github.com/sirdont0/sepolia-ledger/internal/postgres"
	"github.com/sirdont0/sepolia-ledger/internal/scanner"
)

// This fixture exercises the actual JSON-RPC client and commitment verifier.
// It does not claim consensus validity, testnet inclusion, or use funded keys.
type fixtureBlock struct {
	header   *types.Header
	txs      types.Transactions
	receipts types.Receipts
}
type fixtureRPC struct {
	blocks            map[uint64]fixtureBlock
	finalized, latest atomic.Uint64
	fault             atomic.Int32
	headerCalls       atomic.Uint64
}

const (
	rpcOK int32 = iota
	rpcRateLimited
	rpcMissingReceipts
	rpcTamperedReceipt
	rpcFinalizedTagConflict
	rpcReceiverCode
	rpcTamperedHeaderHash
)

func (f *fixtureRPC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mode := f.fault.Load()
	if mode == rpcRateLimited {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	var req struct {
		ID     json.RawMessage
		Method string
		Params []json.RawMessage
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad fixture request", http.StatusBadRequest)
		return
	}
	var result any
	var rpcErr string
	var selector string
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params[0], &selector)
	}
	switch req.Method {
	case "eth_chainId":
		result = "0xaa36a7"
	case "eth_getCode":
		result = "0x"
		if mode == rpcReceiverCode {
			result = "0x6000"
		}
	case "eth_getBlockByNumber":
		f.headerCalls.Add(1)
		var height uint64
		switch selector {
		case "latest", "safe":
			height = f.latest.Load()
		case "finalized":
			height = f.finalized.Load()
		default:
			height, _ = hexutil.DecodeUint64(selector)
		}
		if b, ok := f.blocks[height]; ok {
			header := b.header
			if selector == "finalized" && mode == rpcFinalizedTagConflict {
				header = types.CopyHeader(header)
				header.Extra = []byte("conflicting tag")
			}
			raw, _ := json.Marshal(header)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			body["hash"] = header.Hash().Hex()
			if mode == rpcTamperedHeaderHash {
				body["hash"] = common.Hash{0x99}.Hex()
			}
			body["uncles"] = []string{}
			body["transactions"] = []string{}
			if len(req.Params) == 2 && string(req.Params[1]) == "true" {
				body["transactions"] = b.txs
			}
			result = body
		}
	case "eth_getBlockReceipts":
		if selector == "" && len(req.Params) > 0 {
			var arg struct{ BlockNumber string }
			_ = json.Unmarshal(req.Params[0], &arg)
			selector = arg.BlockNumber
		}
		height, _ := hexutil.DecodeUint64(selector)
		if b, ok := f.blocks[height]; ok && mode != rpcMissingReceipts {
			receipts := b.receipts
			if mode == rpcTamperedReceipt && len(receipts) > 0 {
				receipts = append(types.Receipts(nil), receipts...)
				bad := *receipts[0]
				bad.Status ^= 1
				receipts[0] = &bad
			}
			result = receipts
		}
	default:
		rpcErr = "unsupported fixture method"
	}
	w.Header().Set("Content-Type", "application/json")
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
	if rpcErr != "" {
		delete(resp, "result")
		resp["error"] = map[string]any{"code": -32601, "message": rpcErr}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func genesisHeader(t *testing.T) *types.Header {
	t.Helper()
	h := &types.Header{
		UncleHash: types.EmptyUncleHash, TxHash: types.EmptyTxsHash, ReceiptHash: types.EmptyReceiptsHash,
		Root:       common.HexToHash("0x5eb6e371a698b8d68f665192350ffcecbbbf322916f4b51bd79bb6887da3f494"),
		Difficulty: big.NewInt(0x20000), Number: big.NewInt(0), GasLimit: 0x1c9c380, Time: 0x6159af19,
		Extra: []byte("Sepolia, Athens, Attica, Greece!"), BaseFee: big.NewInt(1000000000),
	}
	if h.Hash() != params.SepoliaGenesisHash {
		t.Fatal("genesis fixture does not match pinned Sepolia genesis")
	}
	return h
}

type fixtureBuilder struct {
	t      *testing.T
	key    *ecdsa.PrivateKey
	nonce  uint64
	blocks map[uint64]fixtureBlock
	now    uint64
}
type payment struct {
	to     common.Address
	wei    int64
	status uint64
}

func (b *fixtureBuilder) append(height uint64, payments ...payment) {
	b.t.Helper()
	txs := make(types.Transactions, 0, len(payments))
	receipts := make(types.Receipts, 0, len(payments))
	for i, p := range payments {
		tx, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: b.nonce, To: &p.to, Value: big.NewInt(p.wei), Gas: 21000, GasPrice: big.NewInt(1)}), types.LatestSignerForChainID(big.NewInt(11155111)), b.key)
		if err != nil {
			b.t.Fatal(err)
		}
		b.nonce++
		txs = append(txs, tx)
		receipts = append(receipts, &types.Receipt{Type: tx.Type(), Status: p.status, TxHash: tx.Hash(), BlockNumber: new(big.Int).SetUint64(height), TransactionIndex: uint(i), GasUsed: 21000, CumulativeGasUsed: uint64(i+1) * 21000, Logs: []*types.Log{}})
	}
	parent := common.Hash{1}
	if prev, ok := b.blocks[height-1]; ok {
		parent = prev.header.Hash()
	}
	h := &types.Header{ParentHash: parent, UncleHash: types.EmptyUncleHash, Root: common.Hash{2}, TxHash: types.DeriveSha(txs, trie.NewStackTrie(nil)), ReceiptHash: types.DeriveSha(receipts, trie.NewStackTrie(nil)), Difficulty: big.NewInt(0), Number: new(big.Int).SetUint64(height), GasLimit: 30000000, GasUsed: uint64(len(txs)) * 21000, Time: b.now, BaseFee: big.NewInt(1)}
	for _, receipt := range receipts {
		receipt.BlockHash = h.Hash()
	}
	b.blocks[height] = fixtureBlock{h, txs, receipts}
}

type auditSnapshot struct {
	Scanner     struct{ Status, CursorHeight string }
	Balances    struct{ ClientWei, UnrecognizedWei, AssetDebitWei string }
	Deposits    []struct{ TxHash, AmountWei, CreditAccount, Reason string }
	ActiveOrder *struct{ ID, ActivationHeight string }
}

func decodeSnapshot(raw []byte) (auditSnapshot, error) {
	var v auditSnapshot
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, err
	}
	a, okA := new(big.Int).SetString(v.Balances.ClientWei, 10)
	b, okB := new(big.Int).SetString(v.Balances.UnrecognizedWei, 10)
	c, okC := new(big.Int).SetString(v.Balances.AssetDebitWei, 10)
	if !okA || !okB || !okC || a.Sign() < 0 || b.Sign() < 0 || new(big.Int).Add(a, b).Cmp(c) != 0 {
		return v, errors.New("snapshot conservation failed")
	}
	return v, nil
}

type lostACKStore struct {
	*postgres.ScannerRepository
	lost atomic.Bool
}

func (s *lostACKStore) ApplyBlock(ctx context.Context, state postgres.ScannerState, block chain.VerifiedBlock) (string, error) {
	result, err := s.ScannerRepository.ApplyBlock(ctx, state, block)
	if err == nil && result == "applied" && block.Header.Number == 101 && s.lost.CompareAndSwap(false, true) {
		return "", errors.New("injected post-commit response loss")
	}
	return result, err
}

func TestPipelineAudit(t *testing.T) {
	migratorDSN := os.Getenv("LEDGER_TEST_MIGRATOR_DSN")
	if migratorDSN == "" {
		t.Skip("run scripts/test-postgres.sh audit for an isolated PostgreSQL database")
	}
	soakSeconds := 0
	if raw := os.Getenv("LEDGER_AUDIT_SOAK_SECONDS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 60 || n > 1800 {
			t.Fatal("LEDGER_AUDIT_SOAK_SECONDS must be in [60,1800]")
		}
		soakSeconds = n
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute+time.Duration(soakSeconds)*time.Second)
	defer cancel()
	if err := postgres.Migrate(ctx, migratorDSN); err != nil {
		t.Fatal(err)
	}
	pool := func(env string, n int32) *pgxpool.Pool {
		t.Helper()
		dsn := os.Getenv(env)
		if dsn == "" {
			t.Fatalf("%s missing", env)
		}
		p, err := postgres.OpenPool(ctx, dsn, "ledger-audit", n)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	admin := pool("LEDGER_TEST_ADMIN_DSN", 2)
	scanPool := pool("LEDGER_TEST_SCANNER_DSN", 4)
	apiPool := pool("LEDGER_TEST_API_DSN", 8)
	repo := postgres.NewScannerRepository(scanPool)
	apiRepo := postgres.NewAPIRepository(apiPool)
	receiver := common.Address{0x42}
	other := common.Address{0x43}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	b := fixtureBuilder{t: t, key: key, now: uint64(time.Now().Unix()), blocks: map[uint64]fixtureBlock{0: {header: genesisHeader(t)}}}
	const amount01 int64 = 10_000_000_000_000_000
	const amount02 int64 = 20_000_000_000_000_000
	b.append(100)
	b.append(101, payment{receiver, amount01, 1}, payment{receiver, amount01, 0}, payment{other, amount01, 1}, payment{receiver, 0, 1})
	b.append(102, payment{receiver, amount02, 1})
	b.append(103, payment{receiver, amount01, 1})
	b.append(104, payment{receiver, amount02, 1})
	// At activation height, a wrong amount is still BEFORE_ACTIVATION by the
	// specified priority. After activation, a wrong amount is AMOUNT_MISMATCH;
	// the next exact transfer matches and the following one is NO_ACTIVE_ORDER.
	b.append(105, payment{receiver, amount02, 1}, payment{receiver, amount01, 1}, payment{receiver, amount01, 1})
	// Cross the 999/1000 height boundary in the default regression run.
	stressBlocks := 1000
	if raw := os.Getenv("LEDGER_AUDIT_STRESS_BLOCKS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 128 || n > 2000 {
			t.Fatal("LEDGER_AUDIT_STRESS_BLOCKS must be in [128,2000]")
		}
		stressBlocks = n
	}
	const perBlock = 8
	for height := uint64(106); height < uint64(106+stressBlocks+soakSeconds); height++ {
		payments := make([]payment, perBlock)
		for i := range payments {
			payments[i] = payment{receiver, 1, 1}
		}
		b.append(height, payments...)
	}
	a, bRPC := &fixtureRPC{blocks: b.blocks}, &fixtureRPC{blocks: b.blocks}
	for _, f := range []*fixtureRPC{a, bRPC} {
		f.latest.Store(100)
		f.finalized.Store(100)
	}
	srvA, srvB := httptest.NewServer(a), httptest.NewServer(bRPC)
	defer srvA.Close()
	defer srvB.Close()
	endA, err := chain.DialEndpoint(ctx, "rpc-a", srvA.URL, time.Second, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer endA.Close()
	endB, err := chain.DialEndpoint(ctx, "rpc-b", srvB.URL, time.Second, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer endB.Close()
	clients := chain.NewClientSet(endA, endB, domain.Address(receiver))
	if err := clients.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	a.fault.Store(rpcFinalizedTagConflict)
	if _, err := clients.FinalizedRange(ctx); !errors.Is(err, chain.ErrIntegrity) {
		t.Fatalf("contradictory finalized tag accepted: %v", err)
	}
	a.fault.Store(rpcOK)
	a.fault.Store(rpcReceiverCode)
	bRPC.fault.Store(rpcReceiverCode)
	if _, err := clients.VerifyBlock(ctx, 101); !errors.Is(err, chain.ErrPolicyViolation) {
		t.Fatalf("receiver code not rejected: %v", err)
	}
	a.fault.Store(rpcOK)
	bRPC.fault.Store(rpcOK)
	// A JSON-RPC header's declared hash is not part of types.Header. The client
	// must compare it explicitly with the hash computed from decoded fields and
	// retry a common-height integrity disagreement exactly once.
	a.fault.Store(rpcTamperedHeaderHash)
	headerCallsBefore := a.headerCalls.Load()
	if _, err := clients.AgreeHeader(ctx, 100); !errors.Is(err, chain.ErrIntegrity) {
		t.Fatalf("RPC-declared header hash mismatch was accepted: %v", err)
	}
	if got := a.headerCalls.Load() - headerCallsBefore; got != 2 {
		t.Fatalf("header disagreement retry count = %d, want one fresh retry", got)
	}
	a.fault.Store(rpcOK)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ack := &lostACKStore{ScannerRepository: repo}
	runScanner := func(store scanner.Store) (context.CancelFunc, <-chan error) {
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- scanner.New(clients, store, domain.Address(receiver), 15*time.Millisecond, logger).Run(runCtx)
		}()
		return stop, done
	}
	stop, done := runScanner(ack)
	defer stop()
	waitStateWithin := func(height uint64, status string, budget time.Duration) {
		t.Helper()
		deadline := time.Now().Add(budget)
		for time.Now().Before(deadline) {
			state, err := repo.ReadState(ctx)
			if err == nil && state.CursorNumber == height && state.Status == status {
				return
			}
			if err == nil && state.Status == "HALTED" && status != "HALTED" {
				t.Fatalf("unexpected halt at %d: %s", state.CursorNumber, state.IntegrityError)
			}
			select {
			case <-ctx.Done():
				t.Fatal("audit deadline")
			case <-time.After(10 * time.Millisecond):
			}
		}
		state, err := repo.ReadState(ctx)
		t.Fatalf("want cursor %d status %s; got %d %s err=%v", height, status, state.CursorNumber, state.Status, err)
	}
	waitState := func(height uint64, status string) {
		t.Helper()
		waitStateWithin(height, status, time.Duration(45+stressBlocks/25)*time.Second)
	}
	waitState(100, "READY")
	server := httptest.NewUnstartedServer(nil)
	api, err := httpapi.New(apiRepo, clients, server.Listener.Addr().String(), logger)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = api.Handler()
	server.Start()
	defer server.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := server.Client()
	httpClient.Jar = jar
	httpClient.Timeout = 3 * time.Second
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, key string, expected int) []byte {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader("{}")
		}
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", server.URL)
			req.Header.Set("Idempotency-Key", key)
			for _, cookie := range jar.Cookies(u) {
				if cookie.Name == "ledger_csrf" {
					req.Header.Set("X-CSRF-Token", cookie.Value)
				}
			}
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != expected {
			t.Fatalf("%s %s: got %d want %d", method, path, resp.StatusCode, expected)
		}
		return raw
	}
	snapshot := func(client, unrecognized, asset string, count int) auditSnapshot {
		t.Helper()
		v, err := decodeSnapshot(request(http.MethodGet, "/api/v1/state", "", 200))
		if err != nil {
			t.Fatal(err)
		}
		if v.Balances.ClientWei != client || v.Balances.UnrecognizedWei != unrecognized || v.Balances.AssetDebitWei != asset || len(v.Deposits) != count {
			t.Fatalf("wrong API balances/deposits: %#v count=%d", v.Balances, len(v.Deposits))
		}
		return v
	}
	request(http.MethodGet, "/", "", 200)
	const key1 = "11111111-1111-4111-8111-111111111111"
	const key2 = "22222222-2222-4222-8222-222222222222"
	var activated map[string]any
	if err := json.Unmarshal(request(http.MethodPost, "/api/v1/orders", key1, 201), &activated); err != nil {
		t.Fatal(err)
	}
	a.latest.Store(101)
	bRPC.latest.Store(101)
	time.Sleep(100 * time.Millisecond)
	snapshot("0", "0", "0", 0)
	a.finalized.Store(101)
	bRPC.fault.Store(rpcRateLimited)
	waitState(100, "DEGRADED")
	snapshot("0", "0", "0", 0)
	bRPC.finalized.Store(101)
	a.fault.Store(rpcMissingReceipts)
	bRPC.fault.Store(rpcMissingReceipts)
	time.Sleep(100 * time.Millisecond)
	waitState(100, "DEGRADED")
	snapshot("0", "0", "0", 0)
	a.fault.Store(rpcTamperedReceipt)
	bRPC.fault.Store(rpcOK)
	waitState(101, "READY")
	v := snapshot("10000000000000000", "0", "10000000000000000", 1)
	if !ack.lost.Load() || v.ActiveOrder != nil || v.Deposits[0].TxHash != b.blocks[101].txs[0].Hash().Hex() {
		t.Fatal("accepted set/closed order/commit loss mismatch")
	}
	a.fault.Store(rpcOK)
	a.latest.Store(102)
	bRPC.latest.Store(102)
	a.finalized.Store(102)
	time.Sleep(100 * time.Millisecond)
	waitState(101, "READY")
	bRPC.finalized.Store(102)
	waitState(102, "READY")
	snapshot("10000000000000000", "20000000000000000", "30000000000000000", 2)
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// New service instance, same durable journal and independent on-chain replay.
	stop2, done2 := runScanner(repo)
	defer stop2()
	waitState(102, "READY")
	verified, err := clients.VerifyBlock(ctx, 101)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyStoredBlock(ctx, verified); err != nil {
		t.Fatal(err)
	}
	state, err := repo.ReadState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := repo.ApplyBlock(ctx, state, verified); err != nil || result != "replay" {
		t.Fatalf("post-restart replay: %s %v", result, err)
	}
	bRPC.fault.Store(rpcRateLimited)
	var replay map[string]any
	if err := json.Unmarshal(request(http.MethodPost, "/api/v1/orders", key1, 200), &replay); err != nil {
		t.Fatal(err)
	}
	if replay["orderId"] != activated["orderId"] || replay["replayed"] != true {
		t.Fatal("lost activation response retry changed order")
	}
	bRPC.fault.Store(rpcOK)
	a.latest.Store(104)
	bRPC.latest.Store(104)
	waitState(102, "READY")
	request(http.MethodPost, "/api/v1/orders", key2, 201)
	a.latest.Store(105)
	bRPC.latest.Store(105)
	a.finalized.Store(105)
	bRPC.finalized.Store(105)
	waitState(105, "READY")
	v = snapshot("20000000000000000", "80000000000000000", "100000000000000000", 7)
	if v.ActiveOrder != nil {
		t.Fatal("second order still active")
	}
	reasons := map[string]string{}
	for _, d := range v.Deposits {
		reasons[d.TxHash] = d.Reason
	}
	if reasons[b.blocks[103].txs[0].Hash().Hex()] != "BEFORE_ACTIVATION" ||
		reasons[b.blocks[104].txs[0].Hash().Hex()] != "BEFORE_ACTIVATION" ||
		reasons[b.blocks[105].txs[0].Hash().Hex()] != "AMOUNT_MISMATCH" ||
		reasons[b.blocks[105].txs[2].Hash().Hex()] != "NO_ACTIVE_ORDER" {
		t.Fatalf("wrong classification: %v", reasons)
	}

	// Parallel read snapshots throughout the configured backlog.
	readCtx, stopReads := context.WithCancel(ctx)
	defer stopReads()
	var reads atomic.Uint64
	var readWG sync.WaitGroup
	readErrors := make(chan error, 4)
	for i := 0; i < 4; i++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for readCtx.Err() == nil {
				raw, err := apiRepo.ReadSnapshot(readCtx)
				if err != nil {
					if readCtx.Err() != nil {
						return
					}
					readErrors <- err
					return
				}
				if _, err := decodeSnapshot(raw); err != nil {
					readErrors <- err
					return
				}
				reads.Add(1)
				select {
				case <-readCtx.Done():
					return
				case <-time.After(25 * time.Millisecond):
				}
			}
		}()
	}
	endHeight := uint64(105 + stressBlocks)
	started := time.Now()
	a.latest.Store(endHeight)
	bRPC.latest.Store(endHeight)
	a.finalized.Store(endHeight)
	bRPC.finalized.Store(endHeight)
	waitStateWithin(endHeight, "READY", 5*time.Minute+time.Duration(stressBlocks/5)*time.Second)
	elapsed := time.Since(started)
	stopReads()
	readWG.Wait()
	close(readErrors)
	for err := range readErrors {
		t.Fatal(err)
	}
	if reads.Load() < 100 {
		t.Fatalf("insufficient parallel snapshot reads: %d", reads.Load())
	}
	var deposits, postings, blocks, closed int
	if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM ledger.deposits),(SELECT count(*) FROM ledger.postings),(SELECT count(*) FROM ledger.blocks),(SELECT count(*) FROM ledger.orders WHERE state='CLOSED')`).Scan(&deposits, &postings, &blocks, &closed); err != nil {
		t.Fatal(err)
	}
	if deposits != 7+stressBlocks*perBlock || postings != deposits || blocks != 5+stressBlocks || closed != 2 {
		t.Fatalf("wrong journal counts: %d %d %d %d", deposits, postings, blocks, closed)
	}
	snapshot("20000000000000000", fmt.Sprint(8*amount01+int64(stressBlocks*perBlock)), fmt.Sprint(10*amount01+int64(stressBlocks*perBlock)), 100)
	// Traverse the complete immutable journal, not just the snapshot's first page.
	var beforeBlock *int64
	var beforeIndex *int32
	seen := map[string]bool{}
	pages := 0
	for {
		raw, err := apiRepo.ReadDepositPage(ctx, beforeBlock, beforeIndex)
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Items []struct {
				TxHash      string
				BlockNumber string
				TxIndex     int32
			}
			HasMore         bool
			NextBeforeBlock string
			NextBeforeIndex int32
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		pages++
		if len(page.Items) > 100 || len(page.Items) == 0 {
			t.Fatal("invalid page size")
		}
		for _, item := range page.Items {
			b, err := strconv.ParseInt(item.BlockNumber, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			if seen[item.TxHash] || (beforeBlock != nil && (b > *beforeBlock || (b == *beforeBlock && item.TxIndex >= *beforeIndex))) {
				t.Fatal("duplicate or unordered page")
			}
			seen[item.TxHash] = true
			idx := item.TxIndex
			beforeBlock, beforeIndex = &b, &idx
		}
		if !page.HasMore {
			break
		}
		if page.NextBeforeBlock != strconv.FormatInt(*beforeBlock, 10) || page.NextBeforeIndex != *beforeIndex {
			t.Fatalf("page %d: next cursor %s/%d, expected %d/%d", pages, page.NextBeforeBlock, page.NextBeforeIndex, *beforeBlock, *beforeIndex)
		}
		if pages >= (6+stressBlocks*perBlock+99)/100 {
			t.Fatal("pagination loop")
		}
	}
	if len(seen) != deposits {
		t.Fatalf("history lost deposits: %d / %d", len(seen), deposits)
	}
	request(http.MethodGet, "/api/v1/deposits?beforeBlock=106&beforeIndex=0", "", 200)
	if stressBlocks >= 900 {
		// HTTP regression at the numeric width change, separate from the complete repository traversal.
		var boundary struct {
			Items []struct {
				BlockNumber string
				TxIndex     int32
			}
			HasMore         bool
			NextBeforeBlock string
			NextBeforeIndex int32
		}
		if err := json.Unmarshal(request(http.MethodGet, "/api/v1/deposits?beforeBlock=1005&beforeIndex=0", "", 200), &boundary); err != nil {
			t.Fatal(err)
		}
		if len(boundary.Items) != 100 || !boundary.HasMore {
			t.Fatal("wrong boundary page size")
		}
		last := boundary.Items[len(boundary.Items)-1]
		if boundary.Items[0].BlockNumber != "1004" || last.BlockNumber != "992" || boundary.NextBeforeBlock != last.BlockNumber || boundary.NextBeforeIndex != last.TxIndex {
			t.Fatalf("numeric HTTP boundary cursor mismatch: first=%s last=%s next=%s/%d", boundary.Items[0].BlockNumber, last.BlockNumber, boundary.NextBeforeBlock, boundary.NextBeforeIndex)
		}
	}

	t.Logf("keyset history: %d unique deposits, %d pages", len(seen), pages)
	if _, err := repo.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("backfill: %d blocks, %d deposits, %d parallel coherent snapshots, elapsed=%s, blocks/s=%.1f", stressBlocks, stressBlocks*perBlock, reads.Load(), elapsed, float64(stressBlocks)/elapsed.Seconds())
	if soakSeconds > 0 {
		// Pre-built fixture is immutable; only finalized/latest heads advance.
		// Measure after GC to distinguish live memory from transient garbage.
		sample := func() (uint64, int) {
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return m.HeapAlloc, runtime.NumGoroutine()
		}
		baselineHeap, baselineGoroutines := sample()
		maxHeap, maxGoroutines := baselineHeap, baselineGoroutines
		var maxScannerConns, maxAPIConns int32
		var outageCount int
		soakStart := time.Now()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for round := 1; round <= soakSeconds; round++ {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-ticker.C:
			}
			target := endHeight + uint64(round)
			outage := round%30 == 15
			if outage {
				bRPC.fault.Store(rpcRateLimited)
			}
			a.latest.Store(target)
			bRPC.latest.Store(target)
			a.finalized.Store(target)
			bRPC.finalized.Store(target)
			if outage {
				waitState(target-1, "DEGRADED")
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(200 * time.Millisecond):
				}
				waitState(target-1, "DEGRADED")
				bRPC.fault.Store(rpcOK)
				outageCount++
			}
			waitState(target, "READY")
			newDeposits := int64((stressBlocks + round) * perBlock)
			// The public API intentionally permits 30 state/history reads per
			// minute. Check the same snapshot at DB level every second and
			// exercise HTTP every ten seconds without disabling rate limits.
			wantUnrecognized, wantAsset := fmt.Sprint(8*amount01+newDeposits), fmt.Sprint(10*amount01+newDeposits)
			raw, err := apiRepo.ReadSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			v, err := decodeSnapshot(raw)
			if err != nil || v.Balances.ClientWei != "20000000000000000" || v.Balances.UnrecognizedWei != wantUnrecognized || v.Balances.AssetDebitWei != wantAsset || len(v.Deposits) != 100 || v.ActiveOrder != nil {
				t.Fatalf("soak snapshot at %d: %+v %v", target, v, err)
			}
			if round%10 == 0 || round == soakSeconds {
				snapshot("20000000000000000", wantUnrecognized, wantAsset, 100)
			}
			if round%30 == 0 || round == soakSeconds {
				verified, err := clients.VerifyBlock(ctx, target)
				if err != nil {
					t.Fatal(err)
				}
				if err := repo.VerifyStoredBlock(ctx, verified); err != nil {
					t.Fatal(err)
				}
				if _, err := repo.Reconcile(ctx); err != nil {
					t.Fatal(err)
				}
			}
			sc, ac := scanPool.Stat().TotalConns(), apiPool.Stat().TotalConns()
			maxScannerConns = max(maxScannerConns, sc)
			maxAPIConns = max(maxAPIConns, ac)
			if sc > 4 || ac > 8 {
				t.Fatal("configured DB connection limit exceeded")
			}
			if round%15 == 0 || round == soakSeconds {
				heap, gs := sample()
				maxHeap, maxGoroutines = max(maxHeap, heap), max(maxGoroutines, gs)
				if heap > baselineHeap+64*1024*1024 || gs > baselineGoroutines+32 {
					t.Fatalf("resource growth exceeded fixture budget: heap=%d baseline=%d goroutines=%d baseline=%d", heap, baselineHeap, gs, baselineGoroutines)
				}
				t.Logf("soak %d/%d: cursor=%d live_heap=%d goroutines=%d scanner_conns=%d api_conns=%d", round, soakSeconds, target, heap, gs, sc, ac)
			}
		}
		endHeight += uint64(soakSeconds)
		if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM ledger.deposits),(SELECT count(*) FROM ledger.postings),(SELECT count(*) FROM ledger.blocks),(SELECT count(*) FROM ledger.orders WHERE state='CLOSED')`).Scan(&deposits, &postings, &blocks, &closed); err != nil {
			t.Fatal(err)
		}
		if deposits != 7+(stressBlocks+soakSeconds)*perBlock || postings != deposits || blocks != 5+stressBlocks+soakSeconds || closed != 2 {
			t.Fatalf("soak journal counts: %d %d %d %d", deposits, postings, blocks, closed)
		}
		t.Logf("soak completed: elapsed=%s, additional blocks=%d, deposits=%d, outages/recoveries=%d, live heap baseline/peak=%d/%d bytes, goroutines baseline/peak=%d/%d, max DB connections scanner/api=%d/%d", time.Since(soakStart), soakSeconds, soakSeconds*perBlock, outageCount, baselineHeap, maxHeap, baselineGoroutines, maxGoroutines, maxScannerConns, maxAPIConns)
	}
	// A contradictory finalized tag now has to latch HALTED without advancing.
	a.fault.Store(rpcFinalizedTagConflict)
	waitState(endHeight, "HALTED")
	if err := <-done2; !errors.Is(err, chain.ErrIntegrity) {
		t.Fatalf("scanner did not return integrity error: %v", err)
	}
	request(http.MethodGet, "/readyz", "", 503)
	a.fault.Store(rpcOK)
	stop3, done3 := runScanner(repo)
	defer stop3()
	select {
	case err := <-done3:
		if err == nil {
			t.Fatal("durable halt cleared after restart")
		}
	case <-time.After(time.Second):
		t.Fatal("halted scanner did not stop")
	}
	waitState(endHeight, "HALTED")
	if _, err := repo.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	t.Log("RPC -> roots -> scanner -> actual PostgreSQL -> actual HTTP: synthetic .01/.02, failed/unrelated/zero, 429, missing receipts, tampered provider fallback, lag, post-commit response loss, restart/replay, activation classification, durable halt all verified")
}
