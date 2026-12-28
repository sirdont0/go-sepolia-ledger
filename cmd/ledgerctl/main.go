package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/config"
	"github.com/sirdont0/sepolia-ledger/internal/postgres"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("ledgerctl failed", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: ledgerctl {bootstrap|migrate|init|reconcile|verify-chain|rpc-smoke|health}")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	switch args[0] {
	case "bootstrap":
		if cfg.MigratorDSN == "" {
			return errors.New("DATABASE_MIGRATOR_URL is required for bootstrap")
		}
		if err := postgres.Migrate(ctx, cfg.MigratorDSN); err != nil {
			return err
		}
		return initialize(ctx, cfg)
	case "migrate":
		if cfg.MigratorDSN == "" {
			return errors.New("DATABASE_MIGRATOR_URL is required for migrations")
		}
		if err := postgres.Migrate(ctx, cfg.MigratorDSN); err != nil {
			return err
		}
		fmt.Println("migrations applied")
		return nil
	case "init":
		return initialize(ctx, cfg)
	case "reconcile":
		if cfg.ReconcileDSN == "" {
			return errors.New("DATABASE_RECONCILE_URL is required for reconciliation")
		}
		pool, err := postgres.OpenPool(ctx, cfg.ReconcileDSN, "sepolia-ledger-reconcile", 1)
		if err != nil {
			return err
		}
		defer pool.Close()
		report, err := postgres.NewScannerRepository(pool).Reconcile(ctx)
		if len(report) > 0 {
			fmt.Println(string(report))
		}
		return err
	case "verify-chain":
		return verifyChain(ctx, cfg)
	case "rpc-smoke":
		return rpcSmoke(ctx, cfg)
	case "health":
		_, port, err := net.SplitHostPort(cfg.ListenAddr)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/healthz", nil)
		if err != nil {
			return err
		}
		response, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("health endpoint returned %s", response.Status)
		}
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func initialize(ctx context.Context, cfg config.Config) error {
	if cfg.ScannerDSN == "" {
		return errors.New("DATABASE_SCANNER_URL is required for initialization")
	}
	pool, err := postgres.OpenPool(ctx, cfg.ScannerDSN, "sepolia-ledger-init", 1)
	if err != nil {
		return err
	}
	defer pool.Close()
	repo := postgres.NewScannerRepository(pool)
	state, err := repo.ReadState(ctx)
	if err == nil {
		if state.ChainID != 11155111 || state.Receiver != cfg.Receiver {
			return errors.New("configured network or receiver differs from immutable initialized ledger identity")
		}
		fmt.Printf("already initialized: anchor=%d cursor=%d status=%s\n", state.AnchorNumber, state.CursorNumber, state.Status)
		return nil
	}
	if !errors.Is(err, chain.ErrNotInitialized) {
		return err
	}
	chainClient, err := dialChain(ctx, cfg)
	if err != nil {
		return err
	}
	defer chainClient.Close()
	anchor, err := chainClient.InitialAnchor(ctx)
	if err != nil {
		return err
	}
	if err := repo.Initialize(ctx, anchor, cfg.Receiver); err != nil {
		return err
	}
	fmt.Printf("initialized Sepolia ledger at finalized anchor %d (%s)\n", anchor.Number, anchor.Hash.String())
	return nil
}

func verifyChain(ctx context.Context, cfg config.Config) error {
	if cfg.ScannerDSN == "" {
		return errors.New("DATABASE_SCANNER_URL is required for chain verification")
	}
	pool, err := postgres.OpenPool(ctx, cfg.ScannerDSN, "sepolia-ledger-verify", 2)
	if err != nil {
		return err
	}
	defer pool.Close()
	repo := postgres.NewScannerRepository(pool)
	state, err := repo.ReadState(ctx)
	if err != nil {
		return err
	}
	if state.ChainID != 11155111 || state.GenesisHash.String() != "0x25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9" || state.Receiver != cfg.Receiver {
		return errors.New("configured chain identity or receiver differs from persisted ledger identity")
	}
	chainClient, err := dialChain(ctx, cfg)
	if err != nil {
		return err
	}
	defer chainClient.Close()
	if err := chainClient.CheckIdentity(ctx); err != nil {
		return err
	}
	finalized, err := chainClient.FinalizedRange(ctx)
	if err != nil {
		return err
	}
	if finalized.Height < state.CursorNumber {
		return fmt.Errorf("agreed finalized height %d is behind persisted cursor %d", finalized.Height, state.CursorNumber)
	}
	anchor, err := chainClient.AgreeHeader(ctx, state.AnchorNumber)
	if err != nil {
		return err
	}
	if anchor.Hash != state.AnchorHash {
		return fmt.Errorf("initial anchor mismatch at %d", state.AnchorNumber)
	}
	previous := state.AnchorHash
	var verified uint64
	for height := state.AnchorNumber + 1; height <= state.CursorNumber; height++ {
		block, err := chainClient.VerifyBlock(ctx, height)
		if err != nil {
			return fmt.Errorf("verify block %d: %w", height, err)
		}
		if block.Header.ParentHash != previous {
			return fmt.Errorf("parent hash mismatch at block %d", height)
		}
		if err := repo.VerifyStoredBlock(ctx, block); err != nil {
			return err
		}
		previous = block.Header.Hash
		verified++
		if height == ^uint64(0) {
			break
		}
	}
	if previous != state.CursorHash {
		return errors.New("verified chain range does not terminate at persisted cursor hash")
	}
	if report, err := repo.Reconcile(ctx); err != nil {
		if len(report) > 0 {
			fmt.Fprintln(os.Stderr, string(report))
		}
		return err
	}
	fmt.Printf("verified %s finalized blocks; anchor=%d cursor=%d\n", strconv.FormatUint(verified, 10), state.AnchorNumber, state.CursorNumber)
	return nil
}

func rpcSmoke(ctx context.Context, cfg config.Config) error {
	chainClient, err := dialChain(ctx, cfg)
	if err != nil {
		return err
	}
	defer chainClient.Close()
	if err := chainClient.CheckIdentity(ctx); err != nil {
		return err
	}
	finalized, err := chainClient.FinalizedRange(ctx)
	if err != nil {
		return err
	}
	verified, err := chainClient.VerifyBlock(ctx, finalized.Height)
	if err != nil {
		return fmt.Errorf("verify finalized block %d: %w", finalized.Height, err)
	}
	result := map[string]any{
		"chainId":         "11155111",
		"genesisHash":     "0x25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9",
		"finalizedHeight": strconv.FormatUint(finalized.Height, 10),
		"finalizedHash":   finalized.Header.Hash.String(),
		"receiver":        cfg.Receiver.String(),
		"verifiedBlock": map[string]any{
			"number":           strconv.FormatUint(verified.Header.Number, 10),
			"hash":             verified.Header.Hash.String(),
			"transactionCount": strconv.FormatUint(verified.TransactionCount, 10),
			"receiptsVerified": verified.ReceiptsVerified,
			"candidateCount":   len(verified.Candidates),
		},
	}
	encoded, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(encoded))
	return nil
}

func dialChain(ctx context.Context, cfg config.Config) (*chain.ClientSet, error) {
	endpointA, err := chain.DialEndpoint(ctx, "rpc-a", cfg.RPCURLA, cfg.RequestTimeout, cfg.MaxResponseBytes)
	if err != nil {
		return nil, err
	}
	endpointB, err := chain.DialEndpoint(ctx, "rpc-b", cfg.RPCURLB, cfg.RequestTimeout, cfg.MaxResponseBytes)
	if err != nil {
		endpointA.Close()
		return nil, err
	}
	return chain.NewClientSet(endpointA, endpointB, cfg.Receiver), nil
}
