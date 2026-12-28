package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
	"github.com/sirdont0/sepolia-ledger/internal/postgres"
)

type Chain interface {
	CheckIdentity(context.Context) error
	InitialAnchor(context.Context) (chain.Header, error)
	FinalizedRange(context.Context) (chain.FinalizedRange, error)
	AgreeHeader(context.Context, uint64) (chain.Header, error)
	VerifyBlock(context.Context, uint64) (chain.VerifiedBlock, error)
}

type Store interface {
	ReadState(context.Context) (postgres.ScannerState, error)
	ReadStoredBlockHash(context.Context, uint64) (domain.Hash, error)
	VerifyStoredBlock(context.Context, chain.VerifiedBlock) error
	Initialize(context.Context, chain.Header, domain.Address) error
	ApplyBlock(context.Context, postgres.ScannerState, chain.VerifiedBlock) (string, error)
	LatchIntegrityFailure(context.Context, string) error
	SetStatus(context.Context, string) error
	Reconcile(context.Context) (json.RawMessage, error)
}

type Service struct {
	chain             Chain
	store             Store
	receiver          domain.Address
	poll              time.Duration
	reconcileInterval time.Duration
	logger            *slog.Logger
	readinessCallback func(bool)
}

const maxFinalizedPreflightBlocks = uint64(250_000)

var errAlreadyHalted = errors.New("scanner already durably halted")

func New(chainClient Chain, store Store, receiver domain.Address, poll time.Duration, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	if poll <= 0 {
		poll = 10 * time.Second
	}
	return &Service{
		chain: chainClient, store: store, receiver: receiver, poll: poll,
		reconcileInterval: time.Minute, logger: logger,
	}
}

// SetReadinessCallback connects scanner lifecycle to the process-local HTTP gate.
// The callback is always invoked before the scanner can accept new activations.
func (s *Service) SetReadinessCallback(callback func(bool)) {
	s.readinessCallback = callback
}

func (s *Service) setProcessReady(ready bool) {
	if s.readinessCallback != nil {
		s.readinessCallback(ready)
	}
}

func (s *Service) Run(ctx context.Context) error {
	s.setProcessReady(false)
	defer s.setProcessReady(false)
	for {
		if err := s.initializeOrVerify(ctx); err == nil {
			break
		} else {
			if errors.Is(err, errAlreadyHalted) {
				return err
			}
			if isIntegrity(err) {
				return s.halt(ctx, err)
			}
			s.degrade(ctx, err)
			if !s.wait(ctx) {
				return nil
			}
		}
	}
	lastReconcile := time.Now()

	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		state, err := s.store.ReadState(ctx)
		if err != nil {
			if errors.Is(err, chain.ErrNotInitialized) {
				return err
			}
			s.setProcessReady(false)
			s.logger.Warn("scanner state unavailable", "error", safeError(err))
			if !s.wait(ctx) {
				return nil
			}
			continue
		}
		if state.Status == "HALTED" {
			s.setProcessReady(false)
			return fmt.Errorf("scanner halted: %s", state.IntegrityError)
		}
		if time.Since(lastReconcile) >= s.reconcileInterval {
			if err := s.reconcile(ctx); err != nil {
				if isIntegrity(err) {
					return s.halt(ctx, err)
				}
				s.degrade(ctx, err)
				if !s.wait(ctx) {
					return nil
				}
				continue
			}
			lastReconcile = time.Now()
		}

		finalized, err := s.chain.FinalizedRange(ctx)
		if err != nil {
			if isIntegrity(err) {
				return s.halt(ctx, err)
			}
			s.degrade(ctx, err)
			if !s.wait(ctx) {
				return nil
			}
			continue
		}
		if finalized.Height < state.CursorNumber {
			s.degrade(ctx, fmt.Errorf("finalized head %d is behind durable cursor %d", finalized.Height, state.CursorNumber))
			if !s.wait(ctx) {
				return nil
			}
			continue
		}
		if finalized.Height == state.CursorNumber && finalized.Header.Hash != state.CursorHash {
			return s.halt(ctx, fmt.Errorf("%w: agreed finalized head differs from durable cursor", chain.ErrIntegrity))
		}

		if finalized.Height > state.CursorNumber {
			s.setProcessReady(false)
			// A backfill is not a healthy synchronized head. The SQL apply
			// routine preserves this status until the entire range is caught up.
			if err := s.store.SetStatus(ctx, "DEGRADED"); err != nil {
				s.degrade(ctx, err)
				if !s.wait(ctx) {
					return nil
				}
				continue
			}
		}
		var finalizedHashes []domain.Hash
		preflightCursor := state.CursorNumber
		if finalized.Height > state.CursorNumber {
			finalizedHashes, err = s.verifyFinalizedPrefix(ctx, state, finalized)
			if err != nil {
				if isIntegrity(err) {
					return s.halt(ctx, err)
				}
				s.degrade(ctx, err)
				if !s.wait(ctx) {
					return nil
				}
				continue
			}
		}
		cycleDegraded := false
	catchup:
		for height := state.CursorNumber + 1; height <= finalized.Height; height++ {
			if err := ctx.Err(); err != nil {
				return nil
			}
			// Reconcile during long catch-up without discarding the already
			// preflighted finalized hashes. Restarting preflight every interval
			// can otherwise prevent progress when RPC latency exceeds the interval.
			if s.reconcileInterval > 0 && time.Since(lastReconcile) >= s.reconcileInterval {
				if err := s.reconcile(ctx); err != nil {
					if isIntegrity(err) {
						return s.halt(ctx, err)
					}
					cycleDegraded = true
					s.degrade(ctx, err)
					break catchup
				}
				lastReconcile = time.Now()
			}
			verified, err := s.chain.VerifyBlock(ctx, height)
			if err != nil {
				if isIntegrity(err) {
					return s.halt(ctx, err)
				}
				cycleDegraded = true
				s.degrade(ctx, err)
				break
			}
			if verified.Header.Number != height || verified.Header.ParentHash != state.CursorHash {
				return s.halt(ctx, fmt.Errorf("%w: block %d does not extend durable cursor %d", chain.ErrIntegrity, height, state.CursorNumber))
			}
			if index := height - preflightCursor - 1; index >= uint64(len(finalizedHashes)) || verified.Header.Hash != finalizedHashes[index] {
				return s.halt(ctx, fmt.Errorf("%w: verified block %d differs from the preflighted finalized prefix", chain.ErrIntegrity, height))
			}
			result, err := s.store.ApplyBlock(ctx, state, verified)
			if err != nil {
				if isIntegrity(err) {
					return s.halt(ctx, err)
				}
				fresh, readErr := s.store.ReadState(ctx)
				if readErr == nil && fresh.Status == "HALTED" {
					s.setProcessReady(false)
					return fmt.Errorf("scanner halted after block apply failure: %s", fresh.IntegrityError)
				}
				if readErr == nil && fresh.CursorNumber >= height {
					if fresh.CursorNumber == height && fresh.CursorHash != verified.Header.Hash {
						return s.halt(ctx, fmt.Errorf("%w: cursor advanced after ambiguous commit with a different block hash", chain.ErrIntegrity))
					}
					if verifyErr := s.store.VerifyStoredBlock(ctx, verified); verifyErr != nil {
						if isIntegrity(verifyErr) {
							return s.halt(ctx, verifyErr)
						}
						cycleDegraded = true
						s.degrade(ctx, verifyErr)
						break catchup
					}
					s.logger.Warn("resolved ambiguous block commit by immutable evidence readback", "height", height)
					state = fresh
					break catchup
				}
				if readErr != nil {
					cycleDegraded = true
					s.degrade(ctx, readErr)
				} else {
					cycleDegraded = true
					s.degrade(ctx, err)
				}
				break
			}
			switch result {
			case "applied":
				state.CursorNumber = height
				state.CursorHash = verified.Header.Hash
				s.logger.Info("finalized block committed", "height", height, "hash", verified.Header.Hash.String(), "deposits", len(verified.Candidates))
			case "replay":
				fresh, readErr := s.store.ReadState(ctx)
				if readErr != nil {
					cycleDegraded = true
					s.degrade(ctx, readErr)
					break catchup
				}
				if fresh.Status == "HALTED" {
					return fmt.Errorf("scanner halted during replay verification: %s", fresh.IntegrityError)
				}
				if fresh.CursorNumber < height {
					return s.halt(ctx, fmt.Errorf("%w: replay reported for a block beyond the durable cursor", chain.ErrIntegrity))
				}
				if fresh.CursorNumber == height && fresh.CursorHash != verified.Header.Hash {
					return s.halt(ctx, fmt.Errorf("%w: replay cursor hash differs from verified block", chain.ErrIntegrity))
				}
				if verifyErr := s.store.VerifyStoredBlock(ctx, verified); verifyErr != nil {
					if isIntegrity(verifyErr) {
						return s.halt(ctx, verifyErr)
					}
					cycleDegraded = true
					s.degrade(ctx, verifyErr)
					break catchup
				}
				state = fresh
				break catchup
			case "stale":
				fresh, readErr := s.store.ReadState(ctx)
				if readErr != nil {
					cycleDegraded = true
					s.degrade(ctx, readErr)
					break catchup
				}
				state = fresh
				if state.Status == "HALTED" {
					return fmt.Errorf("scanner halted during stale apply result: %s", state.IntegrityError)
				}
				break catchup
			case "halted":
				s.setProcessReady(false)
				fresh, _ := s.store.ReadState(ctx)
				if fresh.IntegrityError != "" {
					return fmt.Errorf("scanner halted by database invariant: %s", fresh.IntegrityError)
				}
				return errors.New("database rejected verified block and halted the scanner")
			case "not_initialized":
				return chain.ErrNotInitialized
			default:
				return fmt.Errorf("unexpected ApplyBlock result %q", result)
			}
		}

		fresh, err := s.store.ReadState(ctx)
		if err != nil {
			s.degrade(ctx, err)
			if !s.wait(ctx) {
				return nil
			}
			continue
		}
		if fresh.Status != "HALTED" {
			nextStatus := "DEGRADED"
			if fresh.CursorNumber == finalized.Height {
				if fresh.CursorHash != finalized.Header.Hash {
					return s.halt(ctx, fmt.Errorf("%w: committed cursor contradicts sampled finalized head", chain.ErrIntegrity))
				}
				if !cycleDegraded {
					nextStatus = "READY"
				}
			}
			if err := s.store.SetStatus(ctx, nextStatus); err != nil {
				s.setProcessReady(false)
				s.logger.Warn("could not persist scanner status", "error", safeError(err))
			} else {
				s.setProcessReady(nextStatus == "READY")
			}
		} else {
			s.setProcessReady(false)
		}
		if !s.wait(ctx) {
			return nil
		}
	}
}

// verifyFinalizedPrefix pins every block header between the durable cursor and
// the sampled finalized head before any financial mutation is allowed. The
// later full block/receipt verification must reproduce these exact hashes.
func (s *Service) verifyFinalizedPrefix(ctx context.Context, state postgres.ScannerState, finalized chain.FinalizedRange) ([]domain.Hash, error) {
	if finalized.Height <= state.CursorNumber {
		return nil, nil
	}
	if finalized.Header.Number != finalized.Height {
		return nil, fmt.Errorf("%w: sampled finalized header number does not match its height", chain.ErrIntegrity)
	}
	delta := finalized.Height - state.CursorNumber
	if delta > maxFinalizedPreflightBlocks {
		return nil, fmt.Errorf("%w: finalized catch-up range %d exceeds safe preflight limit %d", chain.ErrUnavailable, delta, maxFinalizedPreflightBlocks)
	}
	hashes := make([]domain.Hash, int(delta))
	var child chain.Header
	for height := finalized.Height; height > state.CursorNumber; height-- {
		header, err := s.chain.AgreeHeader(ctx, height)
		if err != nil {
			return nil, err
		}
		if header.Number != height {
			return nil, fmt.Errorf("%w: provider returned wrong preflight header number at %d", chain.ErrIntegrity, height)
		}
		if height == finalized.Height {
			if header.Hash != finalized.Header.Hash {
				return nil, fmt.Errorf("%w: finalized head changed during prefix preflight", chain.ErrIntegrity)
			}
		} else if child.ParentHash != header.Hash {
			return nil, fmt.Errorf("%w: finalized prefix is discontinuous between blocks %d and %d", chain.ErrIntegrity, height, height+1)
		}
		hashes[height-state.CursorNumber-1] = header.Hash
		child = header
	}
	if child.ParentHash != state.CursorHash {
		return nil, fmt.Errorf("%w: preflighted finalized prefix does not descend from durable cursor %d", chain.ErrIntegrity, state.CursorNumber)
	}
	return hashes, nil
}

func (s *Service) initializeOrVerify(ctx context.Context) error {
	state, err := s.store.ReadState(ctx)
	if err == nil {
		if state.Status == "HALTED" {
			return errAlreadyHalted
		}
		if statusErr := s.store.SetStatus(ctx, "DEGRADED"); statusErr != nil {
			return statusErr
		}
	} else if !errors.Is(err, chain.ErrNotInitialized) {
		return fmt.Errorf("read durable ledger state: %w", err)
	}
	if err := s.chain.CheckIdentity(ctx); err != nil {
		return err
	}
	if errors.Is(err, chain.ErrNotInitialized) {
		anchor, anchorErr := s.chain.InitialAnchor(ctx)
		if anchorErr != nil {
			return anchorErr
		}
		if err := s.store.Initialize(ctx, anchor, s.receiver); err != nil {
			return err
		}
		state, err = s.store.ReadState(ctx)
	}
	if err != nil {
		return fmt.Errorf("read initialized ledger state: %w", err)
	}
	if state.ChainID != 11155111 || state.GenesisHash.String() != "0x25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9" || state.Receiver != s.receiver {
		return fmt.Errorf("%w: configured chain identity or receiver differs from durable ledger identity", chain.ErrIntegrity)
	}
	if state.Status == "HALTED" {
		return errAlreadyHalted
	}
	anchor, err := s.chain.AgreeHeader(ctx, state.AnchorNumber)
	if err != nil {
		return err
	}
	if anchor.Hash != state.AnchorHash {
		return fmt.Errorf("%w: initial anchor hash changed", chain.ErrIntegrity)
	}
	cursor, err := s.chain.AgreeHeader(ctx, state.CursorNumber)
	if err != nil {
		return err
	}
	if cursor.Hash != state.CursorHash {
		return fmt.Errorf("%w: durable cursor hash differs from agreed chain", chain.ErrIntegrity)
	}
	if err := s.reconcile(ctx); err != nil {
		return fmt.Errorf("startup %w", err)
	}
	return nil
}

func (s *Service) reconcile(ctx context.Context) error {
	if _, err := s.store.Reconcile(ctx); err != nil {
		if errors.Is(err, postgres.ErrReconciliationInvariant) {
			return fmt.Errorf("%w: reconciliation: %v", chain.ErrIntegrity, err)
		}
		return fmt.Errorf("reconciliation unavailable: %w", err)
	}
	return nil
}

func (s *Service) halt(ctx context.Context, cause error) error {
	s.setProcessReady(false)
	for {
		// Use a bounded independent attempt so shutdown still gets one chance to
		// persist HALTED. While the process remains live, retry until the durable
		// latch succeeds; the process-local gate stays closed throughout.
		haltCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := s.store.LatchIntegrityFailure(haltCtx, cause.Error())
		cancel()
		if err == nil {
			s.logger.Error("scanner entered durable integrity halt", "error", safeError(cause))
			return cause
		}
		s.logger.Error("failed to persist integrity halt; activation remains process-gated", "cause", safeError(cause), "database_error", safeError(err))
		if ctx.Err() != nil || !s.wait(ctx) {
			return fmt.Errorf("%w; additionally failed to persist halt: %v", cause, err)
		}
	}
}

func (s *Service) degrade(ctx context.Context, cause error) {
	s.setProcessReady(false)
	if err := s.store.SetStatus(ctx, "DEGRADED"); err != nil {
		s.logger.Warn("could not persist degraded status", "error", safeError(err))
	}
	s.logger.Warn("scanner degraded; no unsafe fallback will be used", "error", safeError(cause))
}

func (s *Service) wait(ctx context.Context) bool {
	timer := time.NewTimer(s.poll)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func isIntegrity(err error) bool {
	return errors.Is(err, chain.ErrIntegrity) || errors.Is(err, chain.ErrPolicyViolation)
}

func safeError(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if len(message) > 240 {
		message = message[:240]
	}
	return message
}
