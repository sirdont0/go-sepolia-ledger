package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
)

var (
	ErrUnavailable     = errors.New("sepolia data temporarily unavailable")
	ErrIntegrity       = errors.New("sepolia integrity verification failed")
	ErrPolicyViolation = errors.New("receiver policy violation")
	ErrNotInitialized  = errors.New("ledger has not been initialized")
	sepoliaChainID     = big.NewInt(11155111)
	sepoliaGenesis     = params.SepoliaGenesisHash
)

type Header struct {
	Number      uint64
	Hash        domain.Hash
	ParentHash  domain.Hash
	TxRoot      domain.Hash
	ReceiptRoot domain.Hash
	Timestamp   uint64
}

type Candidate struct {
	TxHash    domain.Hash
	BlockHash domain.Hash
	From      domain.Address
	To        domain.Address
	Amount    domain.Wei
	TxIndex   uint64
	ReceiptOK bool
}

type VerifiedBlock struct {
	Header           Header
	TransactionCount uint64
	ReceiptsVerified bool
	Candidates       []Candidate
}

type FinalizedRange struct {
	Height uint64
	Header Header
}

type ActivationAnchor struct {
	Header          Header
	Source          string
	ProviderAHeight uint64
	ProviderBHeight uint64
	ObservedAt      time.Time
}

type ClientSet struct {
	a        *Endpoint
	b        *Endpoint
	receiver common.Address
}

func NewClientSet(a, b *Endpoint, receiver domain.Address) *ClientSet {
	return &ClientSet{a: a, b: b, receiver: common.BytesToAddress(receiver[:])}
}

func (c *ClientSet) Close() {
	if c.a != nil {
		c.a.Close()
	}
	if c.b != nil {
		c.b.Close()
	}
}

func (c *ClientSet) CheckIdentity(ctx context.Context) error {
	for _, endpoint := range []*Endpoint{c.a, c.b} {
		genesis, err := endpoint.Identity(ctx)
		if err != nil {
			if errors.Is(err, ErrIntegrity) {
				return err
			}
			return fmt.Errorf("%w: identity check failed for %s", ErrUnavailable, endpoint.name)
		}
		if genesis != sepoliaGenesis {
			return fmt.Errorf("%w: %s genesis hash mismatch", ErrIntegrity, endpoint.name)
		}
	}
	if sepoliaChainID.Cmp(params.SepoliaChainConfig.ChainID) != 0 {
		return fmt.Errorf("%w: bundled Sepolia chain configuration mismatch", ErrIntegrity)
	}
	return nil
}

func (c *ClientSet) FinalizedRange(ctx context.Context) (FinalizedRange, error) {
	result, err := c.finalizedRangeOnce(ctx)
	if err == nil || !errors.Is(err, ErrIntegrity) {
		return result, err
	}
	// A disagreement at a common finalized height gets exactly one fresh,
	// bounded re-query. A transport failure on the retry remains WAIT, not HALT.
	retryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return c.finalizedRangeOnce(retryCtx)
}

func (c *ClientSet) finalizedRangeOnce(ctx context.Context) (FinalizedRange, error) {
	ha, err := c.a.headerByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil || ha == nil || ha.Number == nil {
		if errors.Is(err, ErrIntegrity) {
			return FinalizedRange{}, err
		}
		return FinalizedRange{}, fmt.Errorf("%w: finalized head from %s", ErrUnavailable, c.a.name)
	}
	hb, err := c.b.headerByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil || hb == nil || hb.Number == nil {
		if errors.Is(err, ErrIntegrity) {
			return FinalizedRange{}, err
		}
		return FinalizedRange{}, fmt.Errorf("%w: finalized head from %s", ErrUnavailable, c.b.name)
	}
	na, nb := ha.Number.Uint64(), hb.Number.Uint64()
	if ha.Number.Sign() < 0 || hb.Number.Sign() < 0 || ha.Number.BitLen() > 63 || hb.Number.BitLen() > 63 {
		return FinalizedRange{}, fmt.Errorf("%w: finalized height overflow", ErrIntegrity)
	}
	height := na
	if nb < height {
		height = nb
	}
	header, err := c.agreeHeaderOnce(ctx, height)
	if err != nil {
		return FinalizedRange{}, err
	}
	// A numbered query must not silently contradict the finalized tag that
	// authorized processing at this height.
	if (na == height && domain.Hash(ha.Hash()) != header.Hash) ||
		(nb == height && domain.Hash(hb.Hash()) != header.Hash) {
		return FinalizedRange{}, fmt.Errorf("%w: finalized tag contradicts numbered header %d", ErrIntegrity, height)
	}
	if header.Timestamp > math.MaxInt64 {
		return FinalizedRange{}, fmt.Errorf("%w: finalized timestamp overflow", ErrIntegrity)
	}
	now := time.Now()
	blockTime := time.Unix(int64(header.Timestamp), 0)
	if blockTime.After(now.Add(30 * time.Second)) {
		return FinalizedRange{}, fmt.Errorf("%w: finalized timestamp is in the future", ErrIntegrity)
	}
	if now.Sub(blockTime) > 30*time.Minute {
		return FinalizedRange{}, fmt.Errorf("%w: finalized head is stale", ErrUnavailable)
	}
	return FinalizedRange{Height: height, Header: header}, nil
}

// LatestHeader records the highest observed head from two providers. Using the
// maximum height makes any already-mined transfer in either observed range
// ineligible for a later activation. Provider divergence is tightly bounded.
func (c *ClientSet) LatestHeader(ctx context.Context) (ActivationAnchor, error) {
	ha, err := c.a.headerByNumber(ctx, big.NewInt(int64(rpc.LatestBlockNumber)))
	if err != nil || ha == nil || ha.Number == nil {
		if errors.Is(err, ErrIntegrity) {
			return ActivationAnchor{}, err
		}
		return ActivationAnchor{}, fmt.Errorf("%w: latest head from %s", ErrUnavailable, c.a.name)
	}
	hb, err := c.b.headerByNumber(ctx, big.NewInt(int64(rpc.LatestBlockNumber)))
	if err != nil || hb == nil || hb.Number == nil {
		if errors.Is(err, ErrIntegrity) {
			return ActivationAnchor{}, err
		}
		return ActivationAnchor{}, fmt.Errorf("%w: latest head from %s", ErrUnavailable, c.b.name)
	}
	if ha.Number.Sign() < 0 || hb.Number.Sign() < 0 || ha.Number.BitLen() > 63 || hb.Number.BitLen() > 63 {
		return ActivationAnchor{}, fmt.Errorf("%w: latest height overflow", ErrIntegrity)
	}
	heightA, heightB := ha.Number.Uint64(), hb.Number.Uint64()
	if heightA > heightB+8 || heightB > heightA+8 {
		return ActivationAnchor{}, fmt.Errorf("%w: latest provider heads diverge by more than eight blocks", ErrUnavailable)
	}
	selected, source := ha, c.a.name
	if heightB > heightA {
		selected, source = hb, c.b.name
	}
	// Activation is a financial boundary: a single provider's latest tag must
	// not be sufficient to move the order's eligibility cutoff. Re-query the
	// selected height from both providers and require the sampled latest header
	// to remain identical to that common numbered header.
	agreed, err := c.AgreeHeader(ctx, selected.Number.Uint64())
	if err != nil {
		return ActivationAnchor{}, err
	}
	if agreed.Hash != domain.Hash(selected.Hash().Bytes()) {
		return ActivationAnchor{}, fmt.Errorf("%w: selected latest head changed before provider agreement", ErrIntegrity)
	}
	now := time.Now().UTC()
	for _, latest := range []*types.Header{ha, hb} {
		if latest.Time > math.MaxInt64 {
			return ActivationAnchor{}, fmt.Errorf("%w: latest head timestamp overflow", ErrIntegrity)
		}
		blockTime := time.Unix(int64(latest.Time), 0)
		if blockTime.After(now.Add(30 * time.Second)) {
			return ActivationAnchor{}, fmt.Errorf("%w: latest head timestamp is in the future", ErrIntegrity)
		}
		if now.Sub(blockTime) > 3*time.Minute {
			return ActivationAnchor{}, fmt.Errorf("%w: latest head is stale", ErrUnavailable)
		}
	}
	return ActivationAnchor{
		Header: agreed, Source: source,
		ProviderAHeight: heightA, ProviderBHeight: heightB,
		ObservedAt: now,
	}, nil
}

func (c *ClientSet) AgreeHeader(ctx context.Context, height uint64) (Header, error) {
	header, err := c.agreeHeaderOnce(ctx, height)
	if err == nil || !errors.Is(err, ErrIntegrity) {
		return header, err
	}
	// A common-height disagreement is retried once with fresh bounded RPC
	// requests. Persistent disagreement is an integrity halt condition.
	retryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return c.agreeHeaderOnce(retryCtx, height)
}

func (c *ClientSet) agreeHeaderOnce(ctx context.Context, height uint64) (Header, error) {
	if height > uint64(^uint64(0)>>1) {
		return Header{}, fmt.Errorf("%w: block height exceeds supported RPC range", ErrIntegrity)
	}
	arg := new(big.Int).SetUint64(height)
	ha, err := c.a.headerByNumber(ctx, arg)
	if err != nil || ha == nil {
		if errors.Is(err, ErrIntegrity) {
			return Header{}, err
		}
		return Header{}, fmt.Errorf("%w: header %d from %s", ErrUnavailable, height, c.a.name)
	}
	hb, err := c.b.headerByNumber(ctx, arg)
	if err != nil || hb == nil {
		if errors.Is(err, ErrIntegrity) {
			return Header{}, err
		}
		return Header{}, fmt.Errorf("%w: header %d from %s", ErrUnavailable, height, c.b.name)
	}
	if ha.Number == nil || hb.Number == nil || ha.Number.Cmp(arg) != 0 || hb.Number.Cmp(arg) != 0 {
		return Header{}, fmt.Errorf("%w: provider returned wrong block number", ErrIntegrity)
	}
	if ha.Hash() != hb.Hash() {
		return Header{}, fmt.Errorf("%w: providers disagree on finalized header %d", ErrIntegrity, height)
	}
	return headerFromGeth(ha), nil
}

func (c *ClientSet) InitialAnchor(ctx context.Context) (Header, error) {
	if err := c.CheckIdentity(ctx); err != nil {
		return Header{}, err
	}
	rangeInfo, err := c.FinalizedRange(ctx)
	if err != nil {
		return Header{}, err
	}
	if rangeInfo.Height == 0 {
		return Header{}, fmt.Errorf("%w: finalized height is zero", ErrIntegrity)
	}
	if err := c.ensureReceiverHasNoCode(ctx, rangeInfo.Height); err != nil {
		return Header{}, err
	}
	return rangeInfo.Header, nil
}

func (c *ClientSet) VerifyBlock(ctx context.Context, height uint64) (VerifiedBlock, error) {
	agreed, err := c.AgreeHeader(ctx, height)
	if err != nil {
		return VerifiedBlock{}, err
	}
	var firstErr, secondErr error
	if block, err := c.verifyWith(ctx, c.a, agreed); err == nil {
		return block, nil
	} else {
		firstErr = err
		if errors.Is(err, ErrPolicyViolation) {
			return VerifiedBlock{}, err
		}
	}
	if block, err := c.verifyWith(ctx, c.b, agreed); err == nil {
		return block, nil
	} else {
		secondErr = err
		if errors.Is(err, ErrPolicyViolation) {
			return VerifiedBlock{}, err
		}
	}
	if errors.Is(firstErr, ErrIntegrity) && errors.Is(secondErr, ErrIntegrity) {
		return VerifiedBlock{}, fmt.Errorf("%w: both providers failed block %d verification", ErrIntegrity, height)
	}
	return VerifiedBlock{}, fmt.Errorf("%w: block %d could not be verified by either provider", ErrUnavailable, height)
}

func (c *ClientSet) verifyWith(ctx context.Context, endpoint *Endpoint, agreed Header) (VerifiedBlock, error) {
	block, err := endpoint.eth.BlockByNumber(ctx, new(big.Int).SetUint64(agreed.Number))
	if err != nil || block == nil {
		return VerifiedBlock{}, fmt.Errorf("%w: %s full block", ErrUnavailable, endpoint.name)
	}
	if block.NumberU64() != agreed.Number || block.Hash() != common.BytesToHash(agreed.Hash[:]) {
		return VerifiedBlock{}, fmt.Errorf("%w: %s block/header mismatch at %d", ErrIntegrity, endpoint.name, agreed.Number)
	}
	txs := block.Transactions()
	if err := validateBlockTransactions(txs, agreed); err != nil {
		return VerifiedBlock{}, fmt.Errorf("%s block %d transactions: %w", endpoint.name, agreed.Number, err)
	}

	preCandidates, err := discoverCandidates(txs, agreed, c.receiver)
	if err != nil {
		return VerifiedBlock{}, err
	}

	verified := VerifiedBlock{
		Header: agreed, TransactionCount: uint64(len(txs)),
		Candidates: make([]Candidate, 0, len(preCandidates)),
	}
	receipts, err := endpoint.blockReceipts(ctx, agreed.Number)
	if err != nil {
		if errors.Is(err, ErrIntegrity) {
			return VerifiedBlock{}, fmt.Errorf("%s block %d receipts: %w", endpoint.name, agreed.Number, err)
		}
		return VerifiedBlock{}, fmt.Errorf("%w: %s block receipts", ErrUnavailable, endpoint.name)
	}
	if err := validateBlockReceipts(txs, receipts, agreed); err != nil {
		return VerifiedBlock{}, fmt.Errorf("%s block %d receipts: %w", endpoint.name, agreed.Number, err)
	}
	verified.ReceiptsVerified = true
	if len(preCandidates) == 0 {
		return verified, nil
	}
	if err := c.ensureReceiverHasNoCode(ctx, agreed.Number); err != nil {
		return VerifiedBlock{}, err
	}
	verified.Candidates, err = successfulCandidates(preCandidates, receipts)
	if err != nil {
		return VerifiedBlock{}, err
	}
	return verified, nil
}

func discoverCandidates(txs []*types.Transaction, agreed Header, receiver common.Address) ([]Candidate, error) {
	candidates := make([]Candidate, 0)
	signer := types.LatestSignerForChainID(sepoliaChainID)
	for index, tx := range txs {
		sender, err := types.Sender(signer, tx)
		if err != nil {
			return nil, fmt.Errorf("%w: cannot recover sender for transaction %s", ErrIntegrity, tx.Hash())
		}
		if sender == receiver {
			return nil, fmt.Errorf("%w: configured receiver sent transaction %s", ErrPolicyViolation, tx.Hash())
		}
		for _, authorization := range tx.SetCodeAuthorizations() {
			authority, err := authorization.Authority()
			if err != nil {
				// EIP-7702 skips a tuple with an invalid signature; a valid
				// finalized transaction can contain one. It cannot authorize
				// our receiver, so do not let an unrelated tuple halt indexing.
				continue
			}
			if authority == receiver {
				return nil, fmt.Errorf("%w: receiver is an EIP-7702 authority in %s", ErrPolicyViolation, tx.Hash())
			}
		}
		to := tx.To()
		if to == nil || *to != receiver || tx.Value().Sign() <= 0 {
			continue
		}
		if tx.Value().BitLen() > 256 {
			return nil, fmt.Errorf("%w: transaction value exceeds uint256", ErrIntegrity)
		}
		from := domain.Address(sender)
		toDomain := domain.Address(*to)
		amount, err := domain.WeiFromBigInt(tx.Value(), false)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid transaction value", ErrIntegrity)
		}
		var hash domain.Hash
		copy(hash[:], tx.Hash().Bytes())
		candidates = append(candidates, Candidate{
			TxHash: hash, BlockHash: agreed.Hash, From: from, To: toDomain,
			Amount: amount, TxIndex: uint64(index),
		})
	}

	return candidates, nil
}

// The receipts have already been checked against the agreed header commitment.
func successfulCandidates(candidates []Candidate, receipts []*types.Receipt) ([]Candidate, error) {
	accepted := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.TxIndex >= uint64(len(receipts)) || receipts[candidate.TxIndex] == nil {
			return nil, fmt.Errorf("%w: candidate receipt index out of range or missing", ErrIntegrity)
		}
		if receipts[candidate.TxIndex].Status == types.ReceiptStatusSuccessful {
			candidate.ReceiptOK = true
			accepted = append(accepted, candidate)
		}
	}
	return accepted, nil
}

func validateBlockTransactions(txs []*types.Transaction, header Header) error {
	for index, tx := range txs {
		if tx == nil {
			return fmt.Errorf("%w: nil transaction at index %d", ErrIntegrity, index)
		}
	}
	txRoot := types.DeriveSha(types.Transactions(txs), trie.NewStackTrie(nil))
	if txRoot != common.BytesToHash(header.TxRoot[:]) {
		return fmt.Errorf("%w: transactions root mismatch", ErrIntegrity)
	}
	return nil
}

func validateBlockReceipts(txs []*types.Transaction, receipts []*types.Receipt, header Header) error {
	if len(receipts) != len(txs) {
		return fmt.Errorf("%w: receipt/transaction cardinality mismatch", ErrIntegrity)
	}
	blockHash := common.BytesToHash(header.Hash[:])
	for index, receipt := range receipts {
		tx := txs[index]
		if tx == nil || receipt == nil {
			return fmt.Errorf("%w: nil transaction or receipt at index %d", ErrIntegrity, index)
		}
		if receipt.TxHash != tx.Hash() || receipt.BlockHash != blockHash || receipt.BlockNumber == nil || receipt.BlockNumber.Sign() < 0 || receipt.BlockNumber.BitLen() > 64 || receipt.BlockNumber.Uint64() != header.Number || receipt.TransactionIndex != uint(index) || receipt.Type != tx.Type() {
			return fmt.Errorf("%w: receipt metadata mismatch at index %d", ErrIntegrity, index)
		}
		// Sepolia has used EIP-658 status receipts from genesis. A non-empty
		// legacy PostState shadows Status in geth's consensus RLP encoding.
		// Without this check a provider could change the application-visible
		// status while preserving the exact receipt trie root.
		if len(receipt.PostState) != 0 {
			return fmt.Errorf("%w: legacy receipt post-state at index %d", ErrIntegrity, index)
		}
		if receipt.Status != types.ReceiptStatusSuccessful && receipt.Status != types.ReceiptStatusFailed {
			return fmt.Errorf("%w: unsupported receipt status at index %d", ErrIntegrity, index)
		}
	}
	receiptRoot := types.DeriveSha(types.Receipts(receipts), trie.NewStackTrie(nil))
	if receiptRoot != common.BytesToHash(header.ReceiptRoot[:]) {
		return fmt.Errorf("%w: receipts root mismatch", ErrIntegrity)
	}
	return nil
}

func (e *Endpoint) blockReceipts(ctx context.Context, height uint64) ([]*types.Receipt, error) {
	if height > math.MaxInt64 {
		return nil, fmt.Errorf("%w: receipt block height exceeds RPC range", ErrIntegrity)
	}
	var raw json.RawMessage
	err := e.rpc.CallContext(ctx, &raw, "eth_getBlockReceipts", rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(height)))
	if err != nil {
		return nil, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%w: malformed receipt array", ErrIntegrity)
	}
	if items == nil {
		return nil, ErrUnavailable
	}
	receipts := make([]*types.Receipt, len(items))
	for i, item := range items {
		receipt, err := decodeStrictReceipt(item)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed receipt %d", ErrIntegrity, i)
		}
		receipts[i] = receipt
	}
	return receipts, nil
}

func decodeStrictReceipt(raw json.RawMessage) (*types.Receipt, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("receipt must be a JSON object")
	}
	for _, key := range []string{"status", "transactionHash", "blockHash", "blockNumber", "transactionIndex", "cumulativeGasUsed", "logsBloom", "logs", "gasUsed"} {
		value, ok := fields[key]
		if !ok || strings.TrimSpace(string(value)) == "null" {
			return nil, fmt.Errorf("missing required field %q", key)
		}
	}
	var status hexutil.Uint64
	if err := json.Unmarshal(fields["status"], &status); err != nil || (uint64(status) != 0 && uint64(status) != 1) {
		return nil, errors.New("invalid receipt status")
	}
	if rawType, ok := fields["type"]; ok {
		var txType hexutil.Uint64
		if err := json.Unmarshal(rawType, &txType); err != nil || uint64(txType) > 255 {
			return nil, errors.New("invalid receipt type")
		}
	}
	var receipt types.Receipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, fmt.Errorf("decode receipt: %w", err)
	}
	if receipt.BlockNumber == nil || receipt.BlockNumber.Sign() < 0 {
		return nil, errors.New("missing receipt block number")
	}
	if len(receipt.PostState) != 0 {
		return nil, errors.New("unexpected legacy receipt post-state")
	}
	return &receipt, nil
}

func (c *ClientSet) ensureReceiverHasNoCode(ctx context.Context, height uint64) error {
	if height == 0 {
		return nil
	}
	for _, number := range []uint64{height - 1, height} {
		codeA, err := c.a.eth.CodeAt(ctx, c.receiver, new(big.Int).SetUint64(number))
		if err != nil {
			return fmt.Errorf("%w: receiver code at %d from %s", ErrUnavailable, number, c.a.name)
		}
		codeB, err := c.b.eth.CodeAt(ctx, c.receiver, new(big.Int).SetUint64(number))
		if err != nil {
			return fmt.Errorf("%w: receiver code at %d from %s", ErrUnavailable, number, c.b.name)
		}
		if !bytes.Equal(codeA, codeB) {
			return fmt.Errorf("%w: providers disagree on receiver code at %d", ErrIntegrity, number)
		}
		if len(codeA) != 0 {
			return fmt.Errorf("%w: receiver has code at block %d", ErrPolicyViolation, number)
		}
	}
	return nil
}

func headerFromGeth(header *types.Header) Header {
	var result Header
	if header == nil || header.Number == nil {
		return result
	}
	result.Number = header.Number.Uint64()
	copy(result.Hash[:], header.Hash().Bytes())
	copy(result.ParentHash[:], header.ParentHash.Bytes())
	copy(result.TxRoot[:], header.TxHash.Bytes())
	copy(result.ReceiptRoot[:], header.ReceiptHash.Bytes())
	result.Timestamp = header.Time
	return result
}
