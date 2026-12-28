package chain

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
)

func TestSetCodeAuthorizationPolicy(t *testing.T) {
	sender, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	receiverKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	receiver := crypto.PubkeyToAddress(receiverKey.PublicKey)
	delegate := common.Address{1}
	valid, err := types.SignSetCode(receiverKey, types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(11155111), Address: delegate,
	})
	if err != nil {
		t.Fatal(err)
	}
	invalid := valid
	invalid.R = *uint256.NewInt(0)
	makeTx := func(auths ...types.SetCodeAuthorization) *types.Transaction {
		t.Helper()
		tx, err := types.SignTx(types.NewTx(&types.SetCodeTx{
			ChainID: uint256.NewInt(11155111), Gas: 100000, GasTipCap: uint256.NewInt(1),
			GasFeeCap: uint256.NewInt(1), To: delegate, Value: uint256.NewInt(0), AuthList: auths,
		}), types.LatestSignerForChainID(sepoliaChainID), sender)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	if _, err := discoverCandidates([]*types.Transaction{makeTx(invalid)}, Header{}, receiver); err != nil {
		t.Fatalf("invalid unrelated authorization halted scanning: %v", err)
	}
	if _, err := discoverCandidates([]*types.Transaction{makeTx(invalid, valid)}, Header{}, receiver); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("receiver authorization not detected after invalid tuple: %v", err)
	}
}

func TestDepositDiscoveryExcludesFailedAndUnrelatedTransfers(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	receiver := common.HexToAddress("0x1234567890123456789012345678901234567890")
	other := common.HexToAddress("0x1234567890123456789012345678901234567891")
	amount := big.NewInt(10_000_000_000_000_000)
	signer := types.LatestSignerForChainID(sepoliaChainID)
	makeTx := func(index uint64, to *common.Address, value *big.Int) *types.Transaction {
		t.Helper()
		tx, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: index, To: to, Value: value, Gas: 21000, GasPrice: big.NewInt(1)}), signer, key)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	txs := []*types.Transaction{
		makeTx(0, &receiver, amount), makeTx(1, &receiver, amount),
		makeTx(2, &other, amount), makeTx(3, nil, amount), makeTx(4, &receiver, big.NewInt(0)),
	}
	header := Header{Number: 42, Hash: domain.Hash{1}}
	receipts := make([]*types.Receipt, len(txs))
	for i, tx := range txs {
		receipts[i] = &types.Receipt{Type: tx.Type(), Status: types.ReceiptStatusSuccessful, TxHash: tx.Hash(), BlockHash: common.Hash(header.Hash), BlockNumber: big.NewInt(42), TransactionIndex: uint(i), CumulativeGasUsed: uint64(i+1) * 21000, Logs: []*types.Log{}}
	}
	receipts[1].Status = types.ReceiptStatusFailed
	header.TxRoot = domain.Hash(types.DeriveSha(types.Transactions(txs), trie.NewStackTrie(nil)))
	header.ReceiptRoot = domain.Hash(types.DeriveSha(types.Receipts(receipts), trie.NewStackTrie(nil)))
	if err := validateBlockTransactions(txs, header); err != nil {
		t.Fatal(err)
	}
	if err := validateBlockReceipts(txs, receipts, header); err != nil {
		t.Fatal(err)
	}
	candidates, err := discoverCandidates(txs, header, receiver)
	if err != nil || len(candidates) != 2 {
		t.Fatalf("unexpected candidates: %v err=%v", candidates, err)
	}
	accepted, err := successfulCandidates(candidates, receipts)
	if err != nil || len(accepted) != 1 || accepted[0].TxHash != domain.Hash(txs[0].Hash()) || accepted[0].Amount.String() != amount.String() || !accepted[0].ReceiptOK {
		t.Fatalf("incorrect accepted set: %v err=%v", accepted, err)
	}
	if _, err := discoverCandidates(txs, header, crypto.PubkeyToAddress(key.PublicKey)); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("outgoing receiver transaction was not rejected: %v", err)
	}
}

func TestCheckIdentityRejectsWrongChainAndRedactsRPCError(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		want           error
	}{
		{"wrong chain", `"result":"0x1"`, ErrIntegrity},
		{"upstream error", `"error":{"code":-32000,"message":"synthetic-sensitive-marker"}`, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					ID json.RawMessage `json:"id"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,`+tc.response+`}`)
			}))
			defer srv.Close()
			ctx := context.Background()
			ep, err := DialEndpoint(ctx, "test-rpc", srv.URL, time.Second, 1024)
			if err != nil {
				t.Fatal(err)
			}
			defer ep.Close()
			err = NewClientSet(ep, ep, domain.Address{1}).CheckIdentity(ctx)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "synthetic-sensitive-marker") {
				t.Fatalf("unexpected identity error: %v", err)
			}
		})
	}
}

func TestLatestHeaderRequiresAgreementAtSelectedHeight(t *testing.T) {
	now := uint64(time.Now().Unix())
	makeHeader := func(number int64, marker byte) *types.Header {
		return &types.Header{Number: big.NewInt(number), Difficulty: big.NewInt(1), Time: now, Extra: []byte{marker}}
	}
	latestA := makeHeader(200, 1)
	latestB := makeHeader(198, 3)
	matching := makeHeader(200, 1)
	forked := makeHeader(200, 2)

	newRPC := func(t *testing.T, latest, numbered *types.Header) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				ID     json.RawMessage   `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if request.Method != "eth_getBlockByNumber" || len(request.Params) != 2 {
				t.Errorf("unexpected RPC request: method=%q params=%s", request.Method, request.Params)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var tag string
			if err := json.Unmarshal(request.Params[0], &tag); err != nil {
				t.Errorf("decode block tag: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var header *types.Header
			switch tag {
			case "latest":
				header = latest
			case "0xc8": // selected height 200
				header = numbered
			default:
				t.Errorf("unexpected block tag %q", tag)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var result any
			if header != nil {
				raw, err := json.Marshal(header)
				if err != nil {
					t.Errorf("marshal fixture header: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				var fields map[string]any
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Errorf("decode fixture header: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				fields["hash"] = header.Hash().Hex()
				result = fields
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		}))
	}

	tests := []struct {
		name      string
		aNumbered *types.Header
		bNumbered *types.Header
		wantErr   error
	}{
		{name: "both providers agree", aNumbered: matching, bNumbered: matching},
		{name: "providers disagree at selected height", aNumbered: matching, bNumbered: forked, wantErr: ErrIntegrity},
		{name: "sampled latest header changes before agreement", aNumbered: forked, bNumbered: forked, wantErr: ErrIntegrity},
		{name: "second provider has not indexed selected height", aNumbered: matching, bNumbered: nil, wantErr: ErrUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			serverA := newRPC(t, latestA, test.aNumbered)
			defer serverA.Close()
			serverB := newRPC(t, latestB, test.bNumbered)
			defer serverB.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			a, err := DialEndpoint(ctx, "rpc-a", serverA.URL, time.Second, 16<<10)
			if err != nil {
				t.Fatal(err)
			}
			b, err := DialEndpoint(ctx, "rpc-b", serverB.URL, time.Second, 16<<10)
			if err != nil {
				a.Close()
				t.Fatal(err)
			}
			clients := NewClientSet(a, b, domain.Address{1})
			defer clients.Close()

			anchor, err := clients.LatestHeader(ctx)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("LatestHeader error = %v, want %v", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LatestHeader rejected common head: %v", err)
			}
			if anchor.Header.Hash != domain.Hash(matching.Hash().Bytes()) || anchor.Header.Number != 200 ||
				anchor.Source != "rpc-a" || anchor.ProviderAHeight != 200 || anchor.ProviderBHeight != 198 {
				t.Fatalf("unexpected activation anchor: %#v", anchor)
			}
		})
	}
}

func TestDecodeStrictReceipt(t *testing.T) {
	receipt := types.Receipt{
		Type: types.LegacyTxType, Status: types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 21000, GasUsed: 21000,
		TxHash: common.HexToHash("0x01"), BlockHash: common.HexToHash("0x02"),
		BlockNumber: big.NewInt(42), TransactionIndex: 3,
		Logs: []*types.Log{},
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeStrictReceipt(encoded)
	if err != nil {
		t.Fatalf("valid receipt rejected: %v; raw=%s", err, encoded)
	}
	if decoded.Status != types.ReceiptStatusSuccessful || decoded.TxHash != receipt.TxHash || decoded.BlockNumber.Uint64() != 42 {
		t.Fatalf("decoded receipt differs: %#v", decoded)
	}
}

func TestDecodeStrictReceiptRejectsMissingOrInvalidStatus(t *testing.T) {
	base := map[string]any{
		"transactionHash":   common.HexToHash("0x01"),
		"blockHash":         common.HexToHash("0x02"),
		"blockNumber":       "0x2a",
		"transactionIndex":  "0x0",
		"cumulativeGasUsed": "0x5208",
		"gasUsed":           "0x5208",
		"logsBloom":         types.Bloom{},
		"logs":              []any{},
	}
	for name, status := range map[string]any{"missing": nil, "null": nil, "invalid": "0x2"} {
		fields := make(map[string]any, len(base)+1)
		for key, value := range base {
			fields[key] = value
		}
		if name != "missing" {
			fields["status"] = status
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeStrictReceipt(encoded); err == nil {
			t.Errorf("%s receipt status accepted", name)
		}
	}
}

func TestValidateBlockReceiptsVerifiesEmptyAndNonEmptyBlocks(t *testing.T) {
	emptyHeader := Header{Number: 42, Hash: domain.Hash{1}}
	copy(emptyHeader.ReceiptRoot[:], types.EmptyRootHash[:])
	if err := validateBlockReceipts(nil, nil, emptyHeader); err != nil {
		t.Fatalf("valid empty block receipts rejected: %v", err)
	}

	to := common.HexToAddress("0x0000000000000000000000000000000000000001")
	tx := types.NewTx(&types.LegacyTx{
		Nonce: 1, GasPrice: big.NewInt(1), Gas: 21_000, To: &to, Value: big.NewInt(1),
	})
	header := Header{Number: 43, Hash: domain.Hash{2}}
	receipt := &types.Receipt{
		Type: tx.Type(), Status: types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 21_000, GasUsed: 21_000,
		TxHash: tx.Hash(), BlockHash: common.BytesToHash(header.Hash[:]),
		BlockNumber: big.NewInt(43), TransactionIndex: 0, Logs: []*types.Log{},
	}
	root := types.DeriveSha(types.Receipts{receipt}, trie.NewStackTrie(nil))
	copy(header.ReceiptRoot[:], root[:])
	if err := validateBlockReceipts([]*types.Transaction{tx}, []*types.Receipt{receipt}, header); err != nil {
		t.Fatalf("valid block receipts rejected: %v", err)
	}

	tamperedHeader := header
	tamperedHeader.ReceiptRoot[0] ^= 0xff
	if err := validateBlockReceipts([]*types.Transaction{tx}, []*types.Receipt{receipt}, tamperedHeader); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("tampered receipt root error = %v", err)
	}
	if err := validateBlockReceipts([]*types.Transaction{tx}, nil, header); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("missing receipt error = %v", err)
	}

	for _, receipts := range [][]*types.Receipt{{nil}, {receipt, receipt}} {
		if err := validateBlockReceipts([]*types.Transaction{tx}, receipts, header); !errors.Is(err, ErrIntegrity) {
			t.Fatalf("invalid receipt vector accepted: %v", err)
		}
	}

	wrongMetadata := *receipt
	wrongMetadata.TransactionIndex = 1
	if err := validateBlockReceipts([]*types.Transaction{tx}, []*types.Receipt{&wrongMetadata}, header); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("tampered receipt metadata error = %v", err)
	}
}

func TestValidateBlockTransactionsVerifiesOrderedRootAndRejectsNil(t *testing.T) {
	toA := common.HexToAddress("0x0000000000000000000000000000000000000001")
	toB := common.HexToAddress("0x0000000000000000000000000000000000000002")
	txA := types.NewTx(&types.LegacyTx{Nonce: 1, GasPrice: big.NewInt(1), Gas: 21_000, To: &toA, Value: big.NewInt(10)})
	txB := types.NewTx(&types.LegacyTx{Nonce: 2, GasPrice: big.NewInt(1), Gas: 21_000, To: &toB, Value: big.NewInt(20)})
	txs := []*types.Transaction{txA, txB}
	root := types.DeriveSha(types.Transactions(txs), trie.NewStackTrie(nil))
	header := Header{TxRoot: domain.Hash(root)}

	if err := validateBlockTransactions(txs, header); err != nil {
		t.Fatalf("valid ordered transaction root rejected: %v", err)
	}
	if err := validateBlockTransactions([]*types.Transaction{txB, txA}, header); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("reordered transactions were not rejected: %v", err)
	}
	if err := validateBlockTransactions([]*types.Transaction{txA}, header); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("missing transaction was not rejected: %v", err)
	}
	if err := validateBlockTransactions([]*types.Transaction{nil, txB}, header); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("nil transaction was not rejected safely: %v", err)
	}
	if err := validateBlockTransactions(nil, Header{TxRoot: domain.Hash(types.EmptyRootHash)}); err != nil {
		t.Fatalf("valid empty-block transaction root rejected: %v", err)
	}
}

func TestValidateBlockReceiptsRejectsTamperedMetadataAndRoot(t *testing.T) {
	to := common.HexToAddress("0x0000000000000000000000000000000000000001")
	tx := types.NewTx(&types.LegacyTx{Nonce: 1, GasPrice: big.NewInt(1), Gas: 21_000, To: &to, Value: big.NewInt(1)})
	header := Header{Number: 43, Hash: domain.Hash{2}}
	receipt := &types.Receipt{
		Type: tx.Type(), Status: types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 21_000, GasUsed: 21_000,
		TxHash: tx.Hash(), BlockHash: common.BytesToHash(header.Hash[:]),
		BlockNumber: big.NewInt(43), TransactionIndex: 0, Logs: []*types.Log{},
	}
	root := types.DeriveSha(types.Receipts{receipt}, trie.NewStackTrie(nil))
	copy(header.ReceiptRoot[:], root[:])

	tests := []struct {
		name   string
		mutate func(*types.Receipt, *Header)
	}{
		{name: "transaction hash", mutate: func(r *types.Receipt, _ *Header) { r.TxHash = common.HexToHash("0x99") }},
		{name: "block hash", mutate: func(r *types.Receipt, _ *Header) { r.BlockHash = common.HexToHash("0x99") }},
		{name: "block number", mutate: func(r *types.Receipt, _ *Header) { r.BlockNumber = big.NewInt(44) }},
		{name: "transaction index", mutate: func(r *types.Receipt, _ *Header) { r.TransactionIndex = 1 }},
		{name: "receipt type", mutate: func(r *types.Receipt, _ *Header) { r.Type = types.AccessListTxType }},
		{name: "status changes consensus root", mutate: func(r *types.Receipt, _ *Header) { r.Status = types.ReceiptStatusFailed }},
		{name: "status shadowed by legacy post-state", mutate: func(r *types.Receipt, _ *Header) {
			r.Status = types.ReceiptStatusFailed
			r.PostState = []byte{1}
		}},
		{name: "negative block number", mutate: func(r *types.Receipt, _ *Header) { r.BlockNumber = big.NewInt(-43) }},
		{name: "header receipt root", mutate: func(_ *types.Receipt, h *Header) { h.ReceiptRoot[0] ^= 0xff }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mutatedReceipt := *receipt
			mutatedReceipt.BlockNumber = new(big.Int).Set(receipt.BlockNumber)
			mutatedHeader := header
			test.mutate(&mutatedReceipt, &mutatedHeader)
			if err := validateBlockReceipts([]*types.Transaction{tx}, []*types.Receipt{&mutatedReceipt}, mutatedHeader); !errors.Is(err, ErrIntegrity) {
				t.Fatalf("tampered receipt accepted: %v", err)
			}
		})
	}
}

func TestResponseLimitTransport(t *testing.T) {
	transport := &responseLimitTransport{next: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("123456")), Header: make(http.Header)}, nil
	}), maxBytes: 5}
	response, err := transport.RoundTrip(httptestRequest())
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(response.Body)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("oversized response error = %v", err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func httptestRequest() *http.Request {
	request, _ := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	return request
}

func TestCheckIdentityRejectsWrongGenesis(t *testing.T) {
	wrongGenesis := &types.Header{Number: big.NewInt(0), Difficulty: big.NewInt(1), Extra: []byte{1}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		var result any
		switch req.Method {
		case "eth_chainId":
			result = "0xaa36a7"
		case "eth_getBlockByNumber":
			raw, _ := json.Marshal(wrongGenesis)
			var header map[string]any
			_ = json.Unmarshal(raw, &header)
			header["hash"] = wrongGenesis.Hash().Hex()
			result = header
		default:
			t.Errorf("unexpected RPC method %s", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()
	ctx := context.Background()
	ep, err := DialEndpoint(ctx, "wrong-genesis", srv.URL, time.Second, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	if err = NewClientSet(ep, ep, domain.Address{1}).CheckIdentity(ctx); !errors.Is(err, ErrIntegrity) || !strings.Contains(err.Error(), "genesis hash mismatch") {
		t.Fatalf("wrong genesis: %v", err)
	}
}
