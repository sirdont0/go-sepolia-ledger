package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/params"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
)

var (
	uuidPattern                = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)
	ErrReconciliationInvariant = errors.New("reconciliation invariant failed")
)

type ScannerState struct {
	ChainID        int64
	GenesisHash    domain.Hash
	Receiver       domain.Address
	AnchorNumber   uint64
	AnchorHash     domain.Hash
	CursorNumber   uint64
	CursorHash     domain.Hash
	Status         string
	IntegrityError string
}

type ScannerRepository struct{ pool *pgxpool.Pool }
type APIRepository struct{ pool *pgxpool.Pool }

func NewScannerRepository(pool *pgxpool.Pool) *ScannerRepository {
	return &ScannerRepository{pool: pool}
}
func NewAPIRepository(pool *pgxpool.Pool) *APIRepository { return &APIRepository{pool: pool} }

func (r *ScannerRepository) ReadState(ctx context.Context) (ScannerState, error) {
	var state ScannerState
	var genesis, receiver, anchorHash, cursorHash []byte
	var anchorNumber, cursorNumber int64
	err := r.pool.QueryRow(ctx, `SELECT chain_id, genesis_hash, recipient, anchor_number, anchor_hash,
		cursor_number, cursor_hash, status, coalesce(integrity_error, '')
		FROM ledger.scanner_state WHERE singleton`).Scan(
		&state.ChainID, &genesis, &receiver, &anchorNumber, &anchorHash,
		&cursorNumber, &cursorHash, &state.Status, &state.IntegrityError,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScannerState{}, chain.ErrNotInitialized
	}
	if err != nil {
		return ScannerState{}, dbFailure("read scanner state", err)
	}
	if len(genesis) != 32 || len(receiver) != 20 || len(anchorHash) != 32 || len(cursorHash) != 32 || anchorNumber < 0 || cursorNumber < 0 {
		return ScannerState{}, errors.New("persisted scanner state is malformed")
	}
	copy(state.GenesisHash[:], genesis)
	copy(state.Receiver[:], receiver)
	copy(state.AnchorHash[:], anchorHash)
	copy(state.CursorHash[:], cursorHash)
	state.AnchorNumber = uint64(anchorNumber)
	state.CursorNumber = uint64(cursorNumber)
	return state, nil
}

func (r *ScannerRepository) Initialize(ctx context.Context, anchor chain.Header, receiver domain.Address) error {
	if anchor.Number > math.MaxInt64 {
		return errors.New("initial anchor exceeds PostgreSQL bigint range")
	}
	_, err := r.pool.Exec(ctx, `SELECT ledger.initialize_scanner($1, $2, $3, $4, $5)`,
		int64(params.SepoliaChainConfig.ChainID.Int64()), params.SepoliaGenesisHash.Bytes(), receiver.Bytes(),
		int64(anchor.Number), anchor.Hash.Bytes())
	if err != nil {
		return dbFailure("initialize scanner state", err)
	}
	return nil
}

func (r *ScannerRepository) ApplyBlock(ctx context.Context, expected ScannerState, block chain.VerifiedBlock) (string, error) {
	if !block.ReceiptsVerified {
		return "", errors.New("block without a verified receipts root cannot enter the ledger")
	}
	if expected.CursorNumber > math.MaxInt64 || block.Header.Number > math.MaxInt64 || block.Header.Timestamp > math.MaxInt64 || block.TransactionCount > math.MaxInt32 {
		return "", errors.New("verified block exceeds PostgreSQL numeric limits")
	}
	candidates := make([]map[string]any, 0, len(block.Candidates))
	for _, candidate := range block.Candidates {
		if !candidate.ReceiptOK {
			return "", errors.New("candidate without successful receipt cannot enter the ledger")
		}
		if candidate.TxIndex > math.MaxInt32 {
			return "", errors.New("transaction index exceeds PostgreSQL integer range")
		}
		candidates = append(candidates, map[string]any{
			"txHash": candidate.TxHash.String(), "blockHash": candidate.BlockHash.String(),
			"from": candidate.From.String(), "to": candidate.To.String(),
			"amountWei": candidate.Amount.String(), "txIndex": candidate.TxIndex,
			"receiptStatus": 1,
		})
	}
	encoded, err := json.Marshal(candidates)
	if err != nil {
		return "", fmt.Errorf("encode verified candidates: %w", err)
	}
	var result string
	err = r.pool.QueryRow(ctx, `SELECT ledger.apply_block($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::jsonb)`,
		int64(expected.CursorNumber), expected.CursorHash.Bytes(), int64(block.Header.Number), block.Header.Hash.Bytes(),
		block.Header.ParentHash.Bytes(), block.Header.TxRoot.Bytes(), block.Header.ReceiptRoot.Bytes(),
		int64(block.Header.Timestamp), int32(block.TransactionCount), block.ReceiptsVerified, string(encoded)).Scan(&result)
	if err != nil {
		return "", dbFailure(fmt.Sprintf("apply verified block %d", block.Header.Number), err)
	}
	return result, nil
}

func (r *ScannerRepository) LatchIntegrityFailure(ctx context.Context, reason string) error {
	if len(reason) > 500 {
		reason = reason[:500]
	}
	_, err := r.pool.Exec(ctx, `SELECT ledger.latch_integrity_failure($1)`, reason)
	if err != nil {
		return dbFailure("persist integrity halt", err)
	}
	return nil
}

func (r *ScannerRepository) SetStatus(ctx context.Context, status string) error {
	if status != "READY" && status != "DEGRADED" {
		return errors.New("invalid scanner status")
	}
	_, err := r.pool.Exec(ctx, `SELECT ledger.set_scanner_status($1)`, status)
	if err != nil {
		return dbFailure("set scanner status", err)
	}
	return nil
}

func (r *ScannerRepository) ReadStoredBlockHash(ctx context.Context, height uint64) (domain.Hash, error) {
	var result domain.Hash
	if height > math.MaxInt64 {
		return result, errors.New("block height exceeds PostgreSQL bigint range")
	}
	var raw []byte
	if err := r.pool.QueryRow(ctx, `SELECT block_hash FROM ledger.blocks WHERE block_number = $1`, int64(height)).Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, fmt.Errorf("%w: stored block %d missing", chain.ErrIntegrity, height)
		}
		return result, dbFailure("read stored block hash", err)
	}
	if len(raw) != len(result) {
		return result, fmt.Errorf("%w: stored block hash has invalid length", chain.ErrIntegrity)
	}
	copy(result[:], raw)
	return result, nil
}

// VerifyStoredBlock compares the entire persisted commitment and ordered deposit
// candidate set against independently verified RPC evidence, without modifying it.
func (r *ScannerRepository) VerifyStoredBlock(ctx context.Context, block chain.VerifiedBlock) error {
	if block.Header.Number > math.MaxInt64 || !block.ReceiptsVerified {
		return fmt.Errorf("%w: invalid block verification evidence", chain.ErrIntegrity)
	}
	candidates := make([]map[string]any, 0, len(block.Candidates))
	for _, candidate := range block.Candidates {
		if !candidate.ReceiptOK {
			return fmt.Errorf("%w: unverified candidate receipt", chain.ErrIntegrity)
		}
		candidates = append(candidates, map[string]any{
			"txHash": candidate.TxHash.String(), "blockHash": candidate.BlockHash.String(),
			"from": strings.ToLower(candidate.From.String()), "to": strings.ToLower(candidate.To.String()),
			"amountWei": candidate.Amount.String(), "txIndex": candidate.TxIndex, "receiptStatus": 1,
		})
	}
	expected, err := json.Marshal(map[string]any{
		"number": strconv.FormatUint(block.Header.Number, 10), "hash": block.Header.Hash.String(),
		"parentHash": block.Header.ParentHash.String(), "transactionsRoot": block.Header.TxRoot.String(),
		"receiptsRoot": block.Header.ReceiptRoot.String(), "timestamp": strconv.FormatUint(block.Header.Timestamp, 10),
		"transactionCount": strconv.FormatUint(block.TransactionCount, 10), "receiptsVerified": true,
		"candidates": candidates,
	})
	if err != nil {
		return fmt.Errorf("encode independent block evidence: %w", err)
	}
	var matches bool
	if err := r.pool.QueryRow(ctx, `SELECT coalesce(ledger.read_block($1) = $2::jsonb, false)`, int64(block.Header.Number), string(expected)).Scan(&matches); err != nil {
		return dbFailure(fmt.Sprintf("compare stored block %d", block.Header.Number), err)
	}
	if !matches {
		return fmt.Errorf("%w: stored block commitment or deposit candidate set mismatch at %d", chain.ErrIntegrity, block.Header.Number)
	}
	return nil
}

func (r *ScannerRepository) Reconcile(ctx context.Context) (json.RawMessage, error) {
	var raw []byte
	if err := r.pool.QueryRow(ctx, `SELECT ledger.reconcile()`).Scan(&raw); err != nil {
		return nil, dbFailure("read reconciliation report", err)
	}
	var report map[string]json.RawMessage
	if err := json.Unmarshal(raw, &report); err != nil {
		return raw, fmt.Errorf("%w: malformed report: %v", ErrReconciliationInvariant, err)
	}
	for _, key := range []string{
		"missingPostings", "orphanPostings", "closedOrdersWithoutDeposit", "clientDepositsWithoutClosedOrder",
		"postingAccountMismatches", "orderMatchMismatches", "unrecognizedShapeMismatches", "brokenBlockLinks",
		"unverifiedBlocks", "depositsBeyondCursor", "depositBlockMismatches",
		"identityMismatches", "auditCoverageMismatches", "orphanAuditEvents", "blockEvidenceMismatches",
		"reasonClassificationMismatches", "firstEligibleDepositMismatches",
		"activationAnchorMismatches", "activationAuditMismatches", "initializationAuditMismatches",
	} {
		var count *int64
		if err := json.Unmarshal(report[key], &count); err != nil || count == nil {
			return raw, fmt.Errorf("%w: %s is malformed", ErrReconciliationInvariant, key)
		}
		if *count != 0 {
			return raw, fmt.Errorf("%w: %s=%d", ErrReconciliationInvariant, key, *count)
		}
	}
	var depositCount, postingCount *int64
	if err := json.Unmarshal(report["depositCount"], &depositCount); err != nil || depositCount == nil || *depositCount < 0 {
		return raw, fmt.Errorf("%w: invalid deposit count", ErrReconciliationInvariant)
	}
	if err := json.Unmarshal(report["postingCount"], &postingCount); err != nil || postingCount == nil || *postingCount != *depositCount {
		return raw, fmt.Errorf("%w: posting/deposit count mismatch", ErrReconciliationInvariant)
	}
	var cursorMatches bool
	if err := json.Unmarshal(report["cursorBlockMatches"], &cursorMatches); err != nil || !cursorMatches {
		return raw, fmt.Errorf("%w: cursor/block invariant failed", ErrReconciliationInvariant)
	}
	var blockCountMatches bool
	if err := json.Unmarshal(report["blockCountMatches"], &blockCountMatches); err != nil || !blockCountMatches {
		return raw, fmt.Errorf("%w: block count/continuity invariant failed", ErrReconciliationInvariant)
	}
	client, err := jsonStringInteger(report["clientWei"])
	if err != nil {
		return raw, fmt.Errorf("%w: clientWei: %v", ErrReconciliationInvariant, err)
	}
	unrecognized, err := jsonStringInteger(report["unrecognizedWei"])
	if err != nil {
		return raw, fmt.Errorf("%w: unrecognizedWei: %v", ErrReconciliationInvariant, err)
	}
	asset, err := jsonStringInteger(report["assetWei"])
	if err != nil {
		return raw, fmt.Errorf("%w: assetWei: %v", ErrReconciliationInvariant, err)
	}
	deposits, err := jsonStringInteger(report["depositWei"])
	if err != nil {
		return raw, fmt.Errorf("%w: depositWei: %v", ErrReconciliationInvariant, err)
	}
	if new(big.Int).Add(client, unrecognized).Cmp(asset) != 0 {
		return raw, fmt.Errorf("%w: double-entry conservation", ErrReconciliationInvariant)
	}
	if asset.Cmp(deposits) != 0 {
		return raw, fmt.Errorf("%w: posting/deposit amount conservation", ErrReconciliationInvariant)
	}
	return raw, nil
}

func (r *APIRepository) ReadSnapshot(ctx context.Context) (json.RawMessage, error) {
	var raw []byte
	if err := r.pool.QueryRow(ctx, `SELECT ledger.read_snapshot()`).Scan(&raw); err != nil {
		return nil, dbFailure("read API snapshot", err)
	}
	if !json.Valid(raw) {
		return nil, errors.New("database returned invalid snapshot JSON")
	}
	return json.RawMessage(raw), nil
}

func (r *APIRepository) ReadDepositPage(ctx context.Context, beforeBlock *int64, beforeIndex *int32) (json.RawMessage, error) {
	var raw []byte
	if err := r.pool.QueryRow(ctx, `SELECT ledger.read_deposit_page($1, $2)`, beforeBlock, beforeIndex).Scan(&raw); err != nil {
		return nil, dbFailure("read deposit page", err)
	}
	if !json.Valid(raw) {
		return nil, errors.New("database returned invalid page JSON")
	}
	return json.RawMessage(raw), nil
}

func (r *APIRepository) LookupActivation(ctx context.Context, idempotencyKey string) (string, uint64, bool, error) {
	if !uuidPattern.MatchString(idempotencyKey) {
		return "", 0, false, errors.New("invalid order idempotency key")
	}
	var orderID string
	var activationHeight int64
	err := r.pool.QueryRow(ctx, `SELECT order_id, activation_height FROM ledger.lookup_activation($1::uuid)`, idempotencyKey).Scan(&orderID, &activationHeight)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, dbFailure("lookup order activation", err)
	}
	if activationHeight < 0 {
		return "", 0, false, errors.New("database returned invalid activation height")
	}
	return orderID, uint64(activationHeight), true, nil
}

func (r *APIRepository) ActivateOrder(ctx context.Context, idempotencyKey string, anchor chain.ActivationAnchor) (string, uint64, bool, error) {
	if !uuidPattern.MatchString(idempotencyKey) || anchor.Header.Number > math.MaxInt64 || anchor.ProviderAHeight > math.MaxInt64 || anchor.ProviderBHeight > math.MaxInt64 {
		return "", 0, false, errors.New("invalid order activation request")
	}
	orderID, err := newUUID()
	if err != nil {
		return "", 0, false, fmt.Errorf("generate order id: %w", err)
	}
	var result string
	var activationHeight int64
	var replayed bool
	err = r.pool.QueryRow(ctx, `SELECT order_id, activation_height, replayed
		FROM ledger.activate_order($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8)`,
		orderID, idempotencyKey, int64(anchor.Header.Number), anchor.Header.Hash.Bytes(), anchor.Source,
		int64(anchor.ProviderAHeight), int64(anchor.ProviderBHeight), anchor.ObservedAt).Scan(&result, &activationHeight, &replayed)
	if err != nil {
		return "", 0, false, dbFailure("activate order", err)
	}
	if activationHeight < 0 {
		return "", 0, false, errors.New("database returned invalid activation height")
	}
	return result, uint64(activationHeight), replayed, nil
}

func newUUID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw[:])
	return strings.Join([]string{encoded[:8], encoded[8:12], encoded[12:16], encoded[16:20], encoded[20:]}, "-"), nil
}

func jsonStringInteger(raw json.RawMessage) (*big.Int, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, errors.New("reconciliation amount is not a decimal string")
	}
	n, ok := new(big.Int).SetString(value, 10)
	if !ok || n.Sign() < 0 {
		return nil, errors.New("reconciliation amount is invalid")
	}
	return n, nil
}

func IsOrderConflict(err error) bool {
	return orderConflictReason(err) != ""
}

func IsNotInitialized(err error) bool { return errors.Is(err, chain.ErrNotInitialized) }

func ParseUUID(value string) bool { return uuidPattern.MatchString(value) }

func ParseHashBytes(value []byte) (domain.Hash, error) {
	var result domain.Hash
	if len(value) != len(result) {
		return result, errors.New("invalid hash length")
	}
	copy(result[:], value)
	return result, nil
}

func ParseAddressBytes(value []byte) (domain.Address, error) {
	var result domain.Address
	if len(value) != len(result) {
		return result, errors.New("invalid address length")
	}
	copy(result[:], value)
	return result, nil
}

func ParseUint64(value string) (uint64, error) { return strconv.ParseUint(value, 10, 64) }
