package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
)

func TestVerifyChainRangeFetchesInParallelAndChecksInOrder(t *testing.T) {
	const start, end = uint64(100), uint64(116)
	initial := testVerifyHash(1)
	blocks := make(map[uint64]chain.VerifiedBlock, end-start+1)
	previous := initial
	for height := start; height <= end; height++ {
		hash := testVerifyHash(byte(height - start + 2))
		blocks[height] = chain.VerifiedBlock{Header: chain.Header{Number: height, Hash: hash, ParentHash: previous}}
		previous = hash
	}

	var active, maximum atomic.Int32
	var stored []uint64
	var progressCalls int
	lastHash, count, err := verifyChainRange(
		context.Background(), start, end, initial,
		func(_ context.Context, height uint64) (chain.VerifiedBlock, error) {
			current := active.Add(1)
			for observed := maximum.Load(); current > observed && !maximum.CompareAndSwap(observed, current); observed = maximum.Load() {
			}
			defer active.Add(-1)
			// Deliberately finish some later heights first.
			time.Sleep(time.Duration((end-height)%4+1) * time.Millisecond)
			return blocks[height], nil
		},
		func(_ context.Context, block chain.VerifiedBlock) error {
			stored = append(stored, block.Header.Number)
			return nil
		},
		func(done, total, lastHeight uint64) {
			progressCalls++
			if done != total || total != end-start+1 || lastHeight != end {
				t.Errorf("unexpected final progress: done=%d total=%d last=%d", done, total, lastHeight)
			}
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if count != end-start+1 || lastHash != previous {
		t.Fatalf("range result = count %d hash %s; want count %d hash %s", count, lastHash, end-start+1, previous)
	}
	if got := maximum.Load(); got < 2 || got > verifyChainWorkers {
		t.Fatalf("maximum concurrent RPC calls = %d; want 2..%d", got, verifyChainWorkers)
	}
	if len(stored) != int(count) {
		t.Fatalf("stored block count = %d; want %d", len(stored), count)
	}
	for index, height := range stored {
		if want := start + uint64(index); height != want {
			t.Fatalf("stored block at index %d = %d; want %d", index, height, want)
		}
	}
	if progressCalls != 1 {
		t.Fatalf("progress calls = %d; want final callback once", progressCalls)
	}
}

func TestVerifyChainRangeStopsAtFirstOrderedProviderError(t *testing.T) {
	initial := testVerifyHash(1)
	blocks := linearVerifyBlocks(10, 13, initial)
	var stored []uint64
	_, count, err := verifyChainRange(
		context.Background(), 10, 13, initial,
		func(_ context.Context, height uint64) (chain.VerifiedBlock, error) {
			if height == 12 {
				return chain.VerifiedBlock{}, errors.New("RPC unavailable")
			}
			return blocks[height], nil
		},
		func(_ context.Context, block chain.VerifiedBlock) error {
			stored = append(stored, block.Header.Number)
			return nil
		}, nil,
	)
	if err == nil || !strings.Contains(err.Error(), "verify block 12: RPC unavailable") {
		t.Fatalf("verify error = %v; want height-specific RPC error", err)
	}
	if count != 2 || fmt.Sprint(stored) != "[10 11]" {
		t.Fatalf("verified=%d stored=%v; want 2 and [10 11]", count, stored)
	}
}

func TestVerifyChainRangeRejectsBrokenParentAndWrongHeight(t *testing.T) {
	t.Run("parent mismatch", func(t *testing.T) {
		initial := testVerifyHash(1)
		blocks := linearVerifyBlocks(20, 22, initial)
		broken := blocks[21]
		broken.Header.ParentHash = testVerifyHash(99)
		blocks[21] = broken
		_, count, err := verifyChainRange(context.Background(), 20, 22, initial,
			func(_ context.Context, height uint64) (chain.VerifiedBlock, error) { return blocks[height], nil },
			func(context.Context, chain.VerifiedBlock) error { return nil }, nil)
		if err == nil || !strings.Contains(err.Error(), "parent hash mismatch at block 21") || count != 1 {
			t.Fatalf("count=%d error=%v; want one verified block and parent mismatch at 21", count, err)
		}
	})

	t.Run("wrong height", func(t *testing.T) {
		initial := testVerifyHash(1)
		blocks := linearVerifyBlocks(30, 30, initial)
		block := blocks[30]
		block.Header.Number = 31
		blocks[30] = block
		_, count, err := verifyChainRange(context.Background(), 30, 30, initial,
			func(_ context.Context, height uint64) (chain.VerifiedBlock, error) { return blocks[height], nil },
			func(context.Context, chain.VerifiedBlock) error { return nil }, nil)
		if err == nil || !strings.Contains(err.Error(), "provider returned block 31") || count != 0 {
			t.Fatalf("count=%d error=%v; want wrong-height error", count, err)
		}
	})
}

func TestVerifyChainRangeAllowsEmptyRange(t *testing.T) {
	initial := testVerifyHash(1)
	hash, count, err := verifyChainRange(context.Background(), 5, 4, initial,
		func(context.Context, uint64) (chain.VerifiedBlock, error) {
			t.Fatal("verifyBlock called for empty range")
			return chain.VerifiedBlock{}, nil
		},
		func(context.Context, chain.VerifiedBlock) error {
			t.Fatal("verifyStoredBlock called for empty range")
			return nil
		}, nil)
	if err != nil || count != 0 || hash != initial {
		t.Fatalf("empty range = hash %s count %d err %v", hash, count, err)
	}
}

func linearVerifyBlocks(start, end uint64, initial domain.Hash) map[uint64]chain.VerifiedBlock {
	blocks := make(map[uint64]chain.VerifiedBlock, end-start+1)
	previous := initial
	for height := start; height <= end; height++ {
		hash := testVerifyHash(byte(height - start + 2))
		blocks[height] = chain.VerifiedBlock{Header: chain.Header{Number: height, Hash: hash, ParentHash: previous}}
		previous = hash
	}
	return blocks
}

func testVerifyHash(value byte) domain.Hash {
	var hash domain.Hash
	hash[len(hash)-1] = value
	return hash
}
