package main

import (
	"context"
	"fmt"
	"sync"

	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
)

// Keep RPC response memory bounded while allowing independent block evidence
// to be fetched concurrently. Parent-chain and database checks remain ordered.
const verifyChainWorkers = 4

type verifyBlockFunc func(context.Context, uint64) (chain.VerifiedBlock, error)
type verifyStoredBlockFunc func(context.Context, chain.VerifiedBlock) error
type verifyProgressFunc func(done, total, lastHeight uint64)

func verifyChainRange(
	ctx context.Context,
	start, end uint64,
	previous domain.Hash,
	verifyBlock verifyBlockFunc,
	verifyStoredBlock verifyStoredBlockFunc,
	progress verifyProgressFunc,
) (domain.Hash, uint64, error) {
	if start > end {
		return previous, 0, nil
	}

	total := end - start + 1
	var verified uint64
	for batchStart := start; ; {
		batchSize := verifyChainWorkers
		batchEnd := end
		if remaining := end - batchStart; remaining < uint64(verifyChainWorkers-1) {
			// The conversion is safe because remaining is bounded by workers-2.
			batchSize = int(remaining) + 1
		} else {
			batchEnd = batchStart + uint64(verifyChainWorkers-1)
		}
		blocks := make([]chain.VerifiedBlock, batchSize)
		errs := make([]error, batchSize)

		var workers sync.WaitGroup
		workers.Add(batchSize)
		for index := 0; index < batchSize; index++ {
			height := batchStart + uint64(index)
			go func(index int, height uint64) {
				defer workers.Done()
				blocks[index], errs[index] = verifyBlock(ctx, height)
			}(index, height)
		}
		workers.Wait()

		// Results are consumed in height order even when RPC responses arrive
		// out of order. This keeps continuity and persisted-evidence checks
		// deterministic and prevents later blocks from masking an earlier error.
		for index, block := range blocks {
			height := batchStart + uint64(index)
			if errs[index] != nil {
				return previous, verified, fmt.Errorf("verify block %d: %w", height, errs[index])
			}
			if block.Header.Number != height {
				return previous, verified, fmt.Errorf("verify block %d: provider returned block %d", height, block.Header.Number)
			}
			if block.Header.ParentHash != previous {
				return previous, verified, fmt.Errorf("parent hash mismatch at block %d", height)
			}
			if err := verifyStoredBlock(ctx, block); err != nil {
				return previous, verified, fmt.Errorf("verify stored block %d: %w", height, err)
			}
			previous = block.Header.Hash
			verified++
			if progress != nil && (verified%256 == 0 || verified == total) {
				progress(verified, total, height)
			}
		}

		if batchEnd == end {
			break
		}
		batchStart = batchEnd + 1
	}
	return previous, verified, nil
}
