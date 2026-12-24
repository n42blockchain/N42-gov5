// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

type executionTestFetcher struct {
	applied    bool
	lastHash   types.Hash
	lastNumber uint64
	targetCh   chan uint64
}

type executionHashTargetFetcher struct {
	*executionTestFetcher
	hashCh   chan types.Hash
	parentCh chan types.Hash
}

func (f *executionHashTargetFetcher) CatchUpToParent(hash types.Hash) {
	f.parentCh <- hash
}

func (f *executionHashTargetFetcher) CatchUpToHash(hash types.Hash) {
	f.hashCh <- hash
}

func (f *executionTestFetcher) FetchBlockByHash(types.Hash) {}
func (f *executionTestFetcher) CatchUp()                    {}
func (f *executionTestFetcher) HeightBehind() uint64        { return 0 }
func (f *executionTestFetcher) CatchUpTo(number uint64) {
	if f.targetCh != nil {
		f.targetCh <- number
	}
}
func (f *executionTestFetcher) BlockApplied(hash types.Hash, number uint64) bool {
	f.lastHash = hash
	f.lastNumber = number
	return f.applied
}

type executionTestProducer struct {
	parents []types.Hash
}

func (p *executionTestProducer) TriggerBlockProduction(parentHash types.Hash) {
	p.parents = append(p.parents, parentHash)
}
func (p *executionTestProducer) CommitToCanonical(types.Hash) error { return nil }

func newExecutionTestService(t *testing.T, applied bool) (*Service, *executionTestFetcher, types.Hash) {
	t.Helper()
	db := memdb.NewTestDB(t)
	header := &block.Header{
		Number:     uint256.NewInt(42),
		Difficulty: uint256.NewInt(0),
	}
	err := db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, header)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fetcher := &executionTestFetcher{applied: applied}
	return &Service{
		db:           db,
		ctx:          context.Background(),
		blockFetcher: fetcher,
	}, fetcher, header.Hash()
}

func TestCommittedUnexecutedRaisesMetricAndTracksFailure(t *testing.T) {
	svc, fetcher, hash := newExecutionTestService(t, false)
	before := metricCommittedUnexecuted.Get()

	applied, failures, number := svc.observeCommittedExecution(hash, true)
	if applied || failures != 1 {
		t.Fatalf("observeCommittedExecution() = (%v, %d), want (false, 1)", applied, failures)
	}
	if number != 42 {
		t.Fatalf("committed block number = %d, want 42", number)
	}
	if got := metricCommittedUnexecuted.Get(); got != before+1 {
		t.Fatalf("hotstuff_committed_unexecuted_total = %d, want %d", got, before+1)
	}
	if fetcher.lastHash != hash || fetcher.lastNumber != 42 {
		t.Fatalf("BlockApplied called with (%s, %d), want (%s, 42)", fetcher.lastHash, fetcher.lastNumber, hash)
	}
	if svc.unexecutedCommitHash != hash || svc.unexecutedCommitFailures != 1 {
		t.Fatal("unexecuted committed block was not tracked")
	}
}

func TestDistinctUnexecutedCommitsAccumulateFailureStreak(t *testing.T) {
	svc, _, first := newExecutionTestService(t, false)
	writeHeader := func(number uint64, parent types.Hash) types.Hash {
		t.Helper()
		header := &block.Header{
			ParentHash: parent,
			Number:     uint256.NewInt(number),
			Difficulty: uint256.NewInt(0),
		}
		if err := svc.db.Update(context.Background(), func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, header)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return header.Hash()
	}
	second := writeHeader(43, first)
	third := writeHeader(44, second)

	for i, hash := range []types.Hash{first, second, third} {
		applied, failures, _ := svc.observeCommittedExecution(hash, true)
		if applied || failures != uint8(i+1) {
			t.Fatalf("commit %d observation = (%v, %d), want (false, %d)", i, applied, failures, i+1)
		}
	}

	producer := new(executionTestProducer)
	svc.blockProducer = producer
	svc.triggerBlockProduction(10, third)
	if len(producer.parents) != 0 {
		t.Fatalf("produced on the third consecutively unexecuted commit %s", producer.parents[0])
	}
}

func TestCommittedExecutionRecoveryUsesAuthenticatedTarget(t *testing.T) {
	svc, fetcher, hash := newExecutionTestService(t, false)
	fetcher.targetCh = make(chan uint64, 1)
	// Simulate CommitQC arriving before its block-number probe. The body fetch
	// makes the already-present test header discoverable, and the bounded retry
	// must still convert it into a targeted range catch-up.
	svc.requestCommittedCatchUp(hash, 0)

	select {
	case target := <-fetcher.targetCh:
		if target != 42 {
			t.Fatalf("CatchUpTo target = %d, want 42", target)
		}
	case <-time.After(time.Second):
		t.Fatal("CatchUpTo was not requested")
	}
}

func TestCommittedExecutionRecoveryDelegatesMissingBodyHash(t *testing.T) {
	svc, fetcher, hash := newExecutionTestService(t, false)
	byHash := &executionHashTargetFetcher{
		executionTestFetcher: fetcher,
		hashCh:               make(chan types.Hash, 1),
	}
	svc.blockFetcher = byHash
	svc.requestCommittedCatchUp(hash, 0)

	select {
	case got := <-byHash.hashCh:
		if got != hash {
			t.Fatalf("CatchUpToHash hash = %s, want %s", got, hash)
		}
	case <-time.After(time.Second):
		t.Fatal("CatchUpToHash was not requested")
	}
}

// The parent a leader builds on is not asked for as a committed block.
func TestParentToBuildOnIsNoCommit(t *testing.T) {
	svc, fetcher, _ := newExecutionTestService(t, false)
	f := &executionHashTargetFetcher{fetcher, make(chan types.Hash, 1), make(chan types.Hash, 1)}
	svc.blockFetcher = f
	svc.unexecutedCommitFailures = committedUnexecutedRetryLimit
	parent := types.Hash{0xAB} // no header here
	if !svc.committedParentBlocked(parent) {
		t.Fatal("not blocked")
	}
	if len(f.hashCh) != 0 || len(f.parentCh) != 1 || <-f.parentCh != parent {
		t.Fatalf("%d requests as a commit", len(f.hashCh))
	}
}

func TestBlockProductionRejectsPersistentlyUnexecutedCommittedParent(t *testing.T) {
	svc, _, hash := newExecutionTestService(t, false)
	producer := new(executionTestProducer)
	svc.blockProducer = producer
	svc.unexecutedCommitHash = hash
	svc.unexecutedCommitFailures = committedUnexecutedRetryLimit - 1

	svc.triggerBlockProduction(10, hash)
	if len(producer.parents) != 0 {
		t.Fatalf("produced on unexecuted committed parent %s", producer.parents[0])
	}
	if svc.unexecutedCommitFailures != committedUnexecutedRetryLimit {
		t.Fatalf("failure count = %d, want %d", svc.unexecutedCommitFailures, committedUnexecutedRetryLimit)
	}
}

func TestBlockProductionPreservesAppliedParentBehavior(t *testing.T) {
	svc, _, hash := newExecutionTestService(t, true)
	producer := new(executionTestProducer)
	svc.blockProducer = producer
	svc.unexecutedCommitHash = hash
	svc.unexecutedCommitFailures = committedUnexecutedRetryLimit - 1

	svc.triggerBlockProduction(10, hash)
	if len(producer.parents) != 1 || producer.parents[0] != hash {
		t.Fatalf("production parents = %v, want [%s]", producer.parents, hash)
	}
	if svc.unexecutedCommitHash != (types.Hash{}) || svc.unexecutedCommitFailures != 0 {
		t.Fatal("successful applied probe did not clear execution guard")
	}
}
