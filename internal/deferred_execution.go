// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// Deferred execution (ChainConfig.DeferredExecutionTime; agreed cross-client
// in n42-rs docs/PHASE_D_DEFERRED_EXECUTION.md): from the fork, a header's
// Root, ReceiptHash, Bloom and GasUsed are the PARENT's executed values, and
// on profile 1 so is RequestsHash (AM25: the EIP-7685 requests hash).
// Every node stores its own execution result of each block it applies
// (rawdb.ExecutedResult); the next header is checked against it, and the
// builder stamps it into the header it builds on top. The first deferred
// header carries the same Root as its parent, which executed under the old
// rule -- ExecutedResultOfHeader returns a pre-fork header's own fields, so
// the invariant needs no special case.

// ExecutedResultOfHeader returns the execution result of the block whose
// header is h, as this node knows it: the header's own fields before the
// fork, the stored result after it.
func ExecutedResultOfHeader(config *params.ChainConfig, tx kv.Getter, h *block.Header) (rawdb.ExecutedResult, error) {
	if config == nil || !config.IsDeferredExecution(h.Time) || h.Number.Uint64() == 0 {
		// Before the fork a header carries its own result; so does the
		// genesis header (nothing executed before it, and nothing stores a
		// result for it).
		// The requests hash likewise (sha256("") on a profile-1 genesis,
		// which block 1 carries).
		rh := rawdb.EmptyRequestsHash
		if h.RequestsHash != nil {
			rh = *h.RequestsHash
		}
		return rawdb.ExecutedResult{Root: h.Root, ReceiptHash: h.ReceiptHash, Bloom: h.Bloom, GasUsed: h.GasUsed, RequestsHash: rh}, nil
	}
	r, ok, err := rawdb.ReadExecutedResult(tx, h.Hash())
	if err != nil {
		return r, err
	}
	if !ok {
		return r, fmt.Errorf("%w: execution result of block %d (%x) not stored on this node", ErrDeferredResultUnknown, h.Number.Uint64(), h.Hash().Bytes()[:8])
	}
	return r, nil
}

// executedOrSeededResult is ExecutedResultOfHeader with the reseeded-node
// fallback: a node started from a state snapshot has no applied marker and
// may lack the stored result of the blocks below its head, whose state it
// never executed but holds (the snapshot's state is the head's post-state).
// For a canonical block below the head, the result is then what its
// canonical child carries: the snapshot's history was written at depth 1.
// Only while no block has been applied here; any import writes the marker
// and the rule is off from then on.
func executedOrSeededResult(config *params.ChainConfig, tx kv.Getter, h *block.Header) (rawdb.ExecutedResult, error) {
	r, err := ExecutedResultOfHeader(config, tx, h)
	if err == nil || !errors.Is(err, ErrDeferredResultUnknown) {
		return r, err
	}
	if sr, ok := seededResult(tx, h); ok {
		return sr, nil
	}
	return r, err
}

func seededResult(tx kv.Getter, h *block.Header) (rawdb.ExecutedResult, bool) {
	if _, _, ok, err := rawdb.ReadQMDBApplied(tx); err != nil || ok {
		return rawdb.ExecutedResult{}, false
	}
	n := h.Number.Uint64()
	if c, err := rawdb.ReadCanonicalHash(tx, n); err != nil || c != h.Hash() {
		return rawdb.ExecutedResult{}, false
	}
	ch, err := rawdb.ReadCanonicalHash(tx, n+1)
	if err != nil || ch == (types.Hash{}) {
		return rawdb.ExecutedResult{}, false
	}
	child := rawdb.ReadHeader(tx, ch, n+1)
	if child == nil || child.ParentHash != h.Hash() {
		return rawdb.ExecutedResult{}, false
	}
	rh := rawdb.EmptyRequestsHash
	if child.RequestsHash != nil {
		rh = *child.RequestsHash
	}
	return rawdb.ExecutedResult{Root: child.Root, ReceiptHash: child.ReceiptHash, Bloom: child.Bloom, GasUsed: child.GasUsed, RequestsHash: rh}, true
}

// ExecutedOrSeededResult is executedOrSeededResult for the block builder.
// A block applied here whose write is still in flight has its result in
// memory (lag_gate_applied.go); one written after tx began is read again
// in a fresh transaction.
func (bc *BlockChain) ExecutedOrSeededResult(tx kv.Getter, h *block.Header) (rawdb.ExecutedResult, error) {
	r, err := executedOrSeededResult(bc.chainConfig, tx, h)
	if err == nil || !errors.Is(err, ErrDeferredResultUnknown) || !lagGateApplied {
		return r, err
	}
	if pr, ok := bc.pendingExecutedResult(h.Hash()); ok {
		return pr, nil
	}
	if bc.ChainDB != nil {
		var r2 rawdb.ExecutedResult
		var err2 error
		if verr := bc.ChainDB.View(bc.ctx, func(tx2 kv.Tx) error {
			r2, err2 = executedOrSeededResult(bc.chainConfig, tx2, h)
			return nil
		}); verr == nil && err2 == nil {
			return r2, nil
		}
	}
	return r, err
}

// ErrDeferredResultUnknown: the parent's execution result is not on this
// node (the parent was not applied here yet).
var ErrDeferredResultUnknown = fmt.Errorf("deferred execution: parent result unknown")

// checkDeferredHeader verifies that header's execution fields are this
// node's result of the block they report: the parent at depth 1, the
// ancestor DeferredDepthAt(header)-1 levels above the parent at depth k
// (block.DeferredDepthAt; N42_DEFERRED_DEPTH). parent is the parent's
// header; the ancestors above it are read from tx. A mismatch at depth k is
// the lagged equivocation P2a detects when header N+k arrives.
func checkDeferredHeader(config *params.ChainConfig, tx kv.Getter, header, parent *block.Header) error {
	target, err := deferredTarget(header, parent, func(h types.Hash, n uint64) *block.Header { return rawdb.ReadHeader(tx, h, n) })
	if err != nil {
		return err
	}
	want, err := executedOrSeededResult(config, tx, target)
	if err != nil {
		return err
	}
	if err := compareDeferredResult(config, header, target, want); err != nil {
		if target != parent {
			reportLaggedEquivocation(header, target, err)
		}
		return err
	}
	return nil
}

// checkDeferredHeaderAgainst is checkDeferredHeader at depth 1 with the
// parent's stored result supplied by stored (range catch-up pipelining: the
// parent's write is in flight and its result is the one the hand-off
// computed). A parent before the fork, or the genesis, still answers with its
// own header fields.
func checkDeferredHeaderAgainst(config *params.ChainConfig, header, parent *block.Header, stored func() (rawdb.ExecutedResult, error)) error {
	var want rawdb.ExecutedResult
	var err error
	if config == nil || !config.IsDeferredExecution(parent.Time) || parent.Number.Uint64() == 0 {
		want, err = ExecutedResultOfHeader(config, nil, parent)
	} else {
		want, err = stored()
	}
	if err != nil {
		return err
	}
	return compareDeferredResult(config, header, parent, want)
}

// compareDeferredResult compares header's execution fields with want, this
// node's result of target (the block header reports).
func compareDeferredResult(config *params.ChainConfig, header, target *block.Header, want rawdb.ExecutedResult) error {
	// Cross-client divergence log, one line per differing field; the
	// verdict below is unchanged.
	logDeferredMismatches(config, header, target, want)
	if header.Root != want.Root {
		return fmt.Errorf("deferred execution: header %d carries state root %x, this node executed %x", header.Number.Uint64(), header.Root[:8], want.Root[:8])
	}
	if header.ReceiptHash != want.ReceiptHash {
		return fmt.Errorf("deferred execution: header %d carries receipts root %x, this node executed %x", header.Number.Uint64(), header.ReceiptHash[:8], want.ReceiptHash[:8])
	}
	if header.Bloom != want.Bloom {
		return fmt.Errorf("deferred execution: header %d carries a bloom that differs from this node's", header.Number.Uint64())
	}
	if header.GasUsed != want.GasUsed {
		return fmt.Errorf("deferred execution: header %d carries parent gas used %d, this node executed %d", header.Number.Uint64(), header.GasUsed, want.GasUsed)
	}
	if RequestsHashDeferred(config, header.Time) && (header.RequestsHash == nil || *header.RequestsHash != want.RequestsHash) {
		got := "absent"
		if header.RequestsHash != nil {
			got = header.RequestsHash.Hex()
		}
		return fmt.Errorf("%w: header %d carries %s, this node executed %s", ErrDeferredRequestsHash, header.Number.Uint64(), got, want.RequestsHash.Hex())
	}
	return nil
}

// ErrDeferredRequestsHash: on profile 1 (AM25) a header's requestsHash is not
// the EIP-7685 requests hash of this node's execution of the parent.
var ErrDeferredRequestsHash = errors.New("deferred execution: requestsHash is not the parent's executed EIP-7685 requests hash")

// ReceiptsRootFor is the receipts root a header carries for receipts, the
// rule ValidateState checks against: the native concat root, or the
// Ethereum receipt trie on Ethereum-EL chains past Byzantium.
func ReceiptsRootFor(config *params.ChainConfig, number uint64, receipts []*block.Receipt) types.Hash {
	if ethereumReceiptRoot(config, number) {
		return block.EthereumReceiptRoot(receipts, true)
	}
	root, _, _ := block.ReceiptsDigest(receipts, true, false)
	return root
}

// ethereumReceiptRoot reports whether ReceiptsRootFor uses the Ethereum
// receipt trie (rather than the native concat root) for block number.
func ethereumReceiptRoot(config *params.ChainConfig, number uint64) bool {
	return config != nil && config.EthereumReceiptEncoding() && config.IsByzantium(number)
}

// receiptsResultAndRow is ExecutedResultFor (Root unset) plus, when
// wantRow, the block's Receipts row, from a single pass over receipts
// where the encodings allow it.
func receiptsResultAndRow(config *params.ChainConfig, number uint64, receipts []*block.Receipt, wantRow bool) (rawdb.ExecutedResult, []byte) {
	native := !ethereumReceiptRoot(config, number)
	compact := wantRow && rawdb.CompactReceiptWrites
	root, bloom, row := block.ReceiptsDigest(receipts, native, compact)
	if !native {
		root = block.EthereumReceiptRoot(receipts, true)
	}
	if wantRow && !compact {
		if enc, err := rawdb.EncodeReceiptsForStorage(receipts); err == nil {
			row = enc
		}
	}
	var gasUsed uint64
	if n := len(receipts); n > 0 {
		gasUsed = receipts[n-1].CumulativeGasUsed
	}
	return rawdb.ExecutedResult{ReceiptHash: root, Bloom: bloom, GasUsed: gasUsed}, row
}

// ExecutedResultFor assembles the stored result of a block from what
// executing it produced. gasUsed is the block's header gas figure
// (HeaderGasUsed): under Amsterdam the EIP-8037 max(block regular gas, block
// state gas) without refunds, which is not the receipts' cumulative gas.
// requestsHash is the block's EIP-7685 requests hash (ExecutionRequestsHash
// of what ProcessExecutionBlockEnd returned; sha256("") without requests).
func ExecutedResultFor(config *params.ChainConfig, number uint64, root types.Hash, receipts []*block.Receipt, gasUsed uint64, requestsHash types.Hash) rawdb.ExecutedResult {
	r, _ := receiptsResultAndRow(config, number, receipts, false)
	r.Root, r.GasUsed, r.RequestsHash = root, gasUsed, requestsHash
	return r
}

// receiptsResultFuture is ExecutedResultFor's receipts part (receipts root,
// bloom) of one block, computed on its own goroutine as soon as the receipts
// are final. At 163k transactions it is ~45 ms of hashing that otherwise ran
// serially inside the write. Its GasUsed is the receipts' cumulative gas and
// its RequestsHash is unset: every user puts the block's own figures in
// (executedResultFrom, pendingResult).
//
// It also encodes the block's Receipts row, which the write appends before
// anything else, in the same pass over the receipts.
type receiptsResultFuture struct {
	hash     types.Hash
	receipts []*block.Receipt
	done     chan struct{}
	result   rawdb.ExecutedResult // Root and RequestsHash unset

	// encodedDone closes when encoded is set. With the split on it may close
	// after (or before) done: nothing may assume one implies the other.
	encodedDone chan struct{}
	encoded     []byte // nil: encode inline

	// startedAt and the durations (microseconds since it) at which done and
	// encodedDone closed; 0 until they have.
	startedAt time.Time
	resUs     atomic.Int64
	rowUs     atomic.Int64
}

// receiptsResultSplit (N42_RECEIPTS_RESULT_SPLIT) computes the receipts
// result (root, bloom, gas used) and the storage row on separate goroutines,
// so done no longer waits for the row, and builds root and bloom with
// block.ReceiptsRootBloomParallel on the native path.
var receiptsResultSplit = os.Getenv("N42_RECEIPTS_RESULT_SPLIT") == "1"

// receiptsResultWorkers is the parallel root/bloom worker count
// (N42_RECEIPTS_RESULT_WORKERS, default 8).
var receiptsResultWorkers = func() int {
	if n, err := strconv.Atoi(os.Getenv("N42_RECEIPTS_RESULT_WORKERS")); err == nil && n > 0 {
		return n
	}
	return 8
}()

// SetReceiptsResultSplitForTest switches the split and returns the restore.
func SetReceiptsResultSplitForTest(on bool) func() {
	prev := receiptsResultSplit
	receiptsResultSplit = on
	return func() { receiptsResultSplit = prev }
}

// startReceiptsResult starts computing the receipts part of hash's result.
// receipts must not change afterwards (they are final once execution and
// collection are done; the write only reads them).
func startReceiptsResult(config *params.ChainConfig, number uint64, hash types.Hash, receipts []*block.Receipt) *receiptsResultFuture {
	f := &receiptsResultFuture{hash: hash, receipts: receipts, done: make(chan struct{}), encodedDone: make(chan struct{}), startedAt: time.Now()}
	if receiptsResultSplit {
		go f.runRow(config, number)
		go f.runResult(config, number)
		return f
	}
	go func() {
		defer close(f.done)
		// One pass yields the row, root and bloom together: three
		// separate walks over 163k receipts were cache-miss bound.
		f.result, f.encoded = receiptsResultAndRow(config, number, receipts, true)
		us := time.Since(f.startedAt).Microseconds()
		f.rowUs.Store(us)
		close(f.encodedDone)
		f.resUs.Store(us)
	}()
	return f
}

// runRow computes the storage row alone and closes encodedDone.
func (f *receiptsResultFuture) runRow(config *params.ChainConfig, number uint64) {
	if rawdb.CompactReceiptWrites {
		_, _, f.encoded = block.ReceiptsDigest(f.receipts, false, true)
	} else if enc, err := rawdb.EncodeReceiptsForStorage(f.receipts); err == nil {
		f.encoded = enc
	}
	f.rowUs.Store(time.Since(f.startedAt).Microseconds())
	close(f.encodedDone)
}

// runResult computes root, bloom and gas used and closes done.
func (f *receiptsResultFuture) runResult(config *params.ChainConfig, number uint64) {
	defer close(f.done)
	var res rawdb.ExecutedResult
	if ethereumReceiptRoot(config, number) {
		res.ReceiptHash = block.EthereumReceiptRoot(f.receipts, true)
		res.Bloom = block.CreateBloom(f.receipts)
	} else {
		res.ReceiptHash, res.Bloom = block.ReceiptsRootBloomParallel(f.receipts, receiptsResultWorkers)
	}
	if n := len(f.receipts); n > 0 {
		res.GasUsed = f.receipts[n-1].CumulativeGasUsed
	}
	f.result = res
	f.resUs.Store(time.Since(f.startedAt).Microseconds())
}

// encodedFor returns the encoded Receipts row when the future is for hash
// and exactly these receipts (waiting for it), nil otherwise.
func (f *receiptsResultFuture) encodedFor(hash types.Hash, receipts []*block.Receipt) []byte {
	if !f.matches(hash, receipts) {
		return nil
	}
	<-f.encodedDone
	return f.encoded
}

// timings returns the microseconds from start to done and to encodedDone
// (0 while either is pending, or for a nil future).
func (f *receiptsResultFuture) timings() (resUs, rowUs int64) {
	if f == nil {
		return 0, 0
	}
	return f.resUs.Load(), f.rowUs.Load()
}

func (f *receiptsResultFuture) matches(hash types.Hash, receipts []*block.Receipt) bool {
	return f != nil && f.hash == hash && len(f.receipts) == len(receipts) &&
		(len(receipts) == 0 || f.receipts[0] == receipts[0])
}

// resultFor returns the block's executed result with root, waiting for the
// receipts part, when the future is for hash and exactly these receipts;
// ok=false otherwise (the caller derives it inline).
func (f *receiptsResultFuture) resultFor(hash types.Hash, root types.Hash, receipts []*block.Receipt) (rawdb.ExecutedResult, bool) {
	if !f.matches(hash, receipts) {
		return rawdb.ExecutedResult{}, false
	}
	<-f.done
	r := f.result
	r.Root = root
	return r, true
}

// ReceiptsGasUsed is the last receipt's cumulative gas: the header gas
// figure of a block before Amsterdam.
func ReceiptsGasUsed(receipts []*block.Receipt) uint64 {
	if n := len(receipts); n > 0 && receipts[n-1] != nil {
		return receipts[n-1].CumulativeGasUsed
	}
	return 0
}

// executedGasForWrite is the gas figure stored with a block's deferred
// result when the leader's hint does not apply: the figure execution
// returned (blockGas), else the hint's (it is the same block's
// transactions; only the root disagreed), else, before Amsterdam, the
// receipts' cumulative gas. An Amsterdam block with neither has no figure.
func executedGasForWrite(config *params.ChainConfig, header *block.Header, receipts []*block.Receipt, blockGas *uint64, hint rawdb.ExecutedResult, hinted bool) (uint64, error) {
	switch {
	case blockGas != nil:
		return *blockGas, nil
	case hinted:
		return hint.GasUsed, nil
	case config == nil || !config.IsGlamsterdam(header.Time):
		return ReceiptsGasUsed(receipts), nil
	}
	return 0, fmt.Errorf("deferred execution: block %d has no EIP-8037 gas figure to store", header.Number.Uint64())
}

// executedRequestsHashForWrite is the requests hash stored with a block's
// deferred result when the leader's hint does not apply: what the block's
// end-of-block processing recorded on its state (own), else the hint's,
// else, where no header carries it deferred (not profile 1), the value of no
// requests. A profile-1 block with neither has no figure.
func executedRequestsHashForWrite(config *params.ChainConfig, header *block.Header, own types.Hash, ownSet bool, hint rawdb.ExecutedResult, hinted bool) (types.Hash, error) {
	switch {
	case ownSet:
		return own, nil
	case hinted:
		return hint.RequestsHash, nil
	case !RequestsHashDeferred(config, header.Time):
		return rawdb.EmptyRequestsHash, nil
	}
	return types.Hash{}, fmt.Errorf("deferred execution: block %d has no EIP-7685 requests hash to store", header.Number.Uint64())
}

// RememberExecutedResult hands a sealed block's write the execution result
// the leader's build already computed for it, so the write does not derive
// the receipts root and bloom a second time.
func (bc *BlockChain) RememberExecutedResult(hash types.Hash, r rawdb.ExecutedResult) {
	bc.executedHints.Store(hash, r)
}

// takeExecutedResultHint returns and forgets the result remembered for hash.
func (bc *BlockChain) takeExecutedResultHint(hash types.Hash) (rawdb.ExecutedResult, bool) {
	v, ok := bc.executedHints.LoadAndDelete(hash)
	if !ok {
		return rawdb.ExecutedResult{}, false
	}
	r, ok := v.(rawdb.ExecutedResult)
	return r, ok
}
