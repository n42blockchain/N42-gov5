// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"crypto/ecdsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/internal/frame/frametest"
	"github.com/n42blockchain/N42/internal/frame/store"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

const (
	k1Frames   = 4
	k1PerFrame = 60
)

type k1FrameSet struct {
	raws   [][]byte
	hashes []types.Hash
}

// k1Rig is a leader's chain at depth 1 with N42_K1_PIPELINE on, driven the
// way the miner drives it: a draft on each queued block, sealed once the
// parent's result is known.
type k1Rig struct {
	*lagChain
	st     *store.Store
	fb     *frametest.Builder // funded senders
	poor   *frametest.Builder // senders the genesis does not know
	caller *ecdsa.PrivateKey  // sends the contract creations
	nonce  uint64
	drafts []*Draft
}

func k1Switches(t *testing.T) {
	t.Helper()
	t.Cleanup(SetFrameBlocksForTest(true))
	t.Cleanup(block.SetVoteOnAvailabilityForTest(true))
	t.Cleanup(block.SetDeferredDepthForTest(1, 0))
	t.Cleanup(block.SetK1PipelineForTest(true))
	t.Cleanup(commitment.SetQMDBStateReadModeForTest(commitment.QMDBReadOn))
	t.Cleanup(SetLagPipelineForTest(true))
	t.Cleanup(SetLagWriteAsyncForTest(true))
	t.Cleanup(SetLagResultEarlyForTest(true))
	t.Cleanup(SetLagGateAppliedForTest(true))
	prevGas := lagChainGasLimit
	lagChainGasLimit = 1_000_000_000
	t.Cleanup(func() { lagChainGasLimit = prevGas })
}

func k1Keys(t *testing.T) []*ecdsa.PrivateKey { return frametest.Keys(t, 66, 41) }

func newK1Rig(t *testing.T) *k1Rig {
	t.Helper()
	k1Switches(t)
	keys := k1Keys(t)
	lc := newLagChainEngine(t, keys[1:], importBenchEngine{})
	lc.bc.SetParallelEVM(true)
	r := &k1Rig{lagChain: lc, st: store.NewWithKeep(64<<20, 16), caller: keys[65],
		fb:   frametest.NewBuilder(keys[0], lc.cfg.ChainID, keys[1:65]),
		poor: frametest.NewBuilder(frametest.Keys(t, 1, 43)[0], lc.cfg.ChainID, frametest.Keys(t, 8, 44))}
	lc.bc.SetFrameStore(r.st)
	t.Cleanup(r.quiesce)
	return r
}

// frames makes the frames of one block: transfers, among them (mixed) stale
// ones and ones of unfunded senders, and a contract creation whose code
// stores and logs what it sees of its block.
func (r *k1Rig) frames(mixed bool) k1FrameSet {
	r.t.Helper()
	raws, hashes, _ := r.fb.Frames(r.t, k1Frames-1, k1PerFrame)
	var last []*transaction.Transaction
	for i := 0; i < k1PerFrame; i++ {
		switch {
		case mixed && i%5 == 1:
			last = append(last, r.poor.Tx(r.t, 0))
		case mixed && i%5 == 2:
			last = append(last, r.fb.Tx(r.t, -1))
		default:
			last = append(last, r.fb.Tx(r.t, 0))
		}
	}
	// SSTORE(0, TIMESTAMP), SSTORE(1, BLOCKHASH(NUMBER-1)),
	// SSTORE(2, PREVRANDAO), SSTORE(3, COINBASE), SSTORE(4, GASLIMIT),
	// SSTORE(5, BASEFEE); LOG1(0, 32, NUMBER).
	code := []byte{0x42, 0x60, 0, 0x55, 0x60, 1, 0x43, 0x03, 0x40, 0x60, 1, 0x55, 0x44, 0x60, 2, 0x55,
		0x41, 0x60, 3, 0x55, 0x45, 0x60, 4, 0x55, 0x48, 0x60, 5, 0x55, 0x43, 0x60, 0x20, 0x60, 0, 0xa1, 0x00}
	tx, err := transaction.SignNewTx(r.caller, r.signer, &transaction.DynamicFeeTx{
		ChainID: uint256.MustFromBig(r.cfg.ChainID), Nonce: r.nonce, GasTipCap: uint256.NewInt(1),
		GasFeeCap: uint256.NewInt(1e10), Gas: 400_000, Value: new(uint256.Int), Data: code,
	})
	require.NoError(r.t, err)
	r.nonce++
	raw, h := r.fb.Frame(r.t, append(last, tx))
	raws, hashes = append(raws, raw), append(hashes, h)
	for i := range raws {
		require.True(r.t, r.st.Put(hashes[i], raws[i]))
	}
	return k1FrameSet{raws, hashes}
}

// header is the header of parent's child without its result fields.
func (r *k1Rig) header(parent *block.Header, fs k1FrameSet, extra byte) *block.Header {
	hdr := &block.Header{ParentHash: parent.Hash(), Number: parent.Number.Clone(), GasLimit: parent.GasLimit,
		Time: parent.Time + 10, BaseFee: parent.BaseFee.Clone(), Difficulty: parentDifficulty(parent),
		Coinbase: types.HexToAddress("0x1111111111111111111111111111111111111111"), Extra: []byte{extra}}
	hdr.Number.AddUint64(hdr.Number, 1)
	if bf := misc.CalcBaseFee(r.cfg, parent); bf != nil {
		hdr.BaseFee.SetFromBig(bf)
	}
	hdr.SetFrameTxRoot(block.FrameTxRoot(fs.hashes))
	return hdr
}

// draft starts the draft of parent's child.
func (r *k1Rig) draft(parent *block.Block, fs k1FrameSet) *Draft {
	r.t.Helper()
	d, err := r.bc.StartDraft(block.NewLaggedBlock(r.header(parent.Header().(*block.Header), fs, 0xD), fs.hashes, fs.raws), time.Now())
	require.NoError(r.t, err)
	r.drafts = append(r.drafts, d)
	return d
}

// quiesce ends everything the rig's drafts started: the switches the tests
// restore are read by those goroutines.
func (r *k1Rig) quiesce() {
	r.bc.StopInsert()
	r.bc.stopDrafts()
	r.bc.lagPipeReset()
	for _, d := range r.drafts {
		<-d.settled
		if d.run != nil {
			<-d.run.done
		}
		r.bc.dropAheadPrep(d.hash)
		if pr := d.prep; pr != nil && pr.state.Load() != prepCancelled {
			<-pr.done
			if pr.base != nil {
				<-pr.base.done
			}
		}
	}
	r.settled()
}

// seal builds parent's child once the parent's result is known, as the
// leader's build does; edit may change its header.
func (r *k1Rig) seal(parent *block.Block, fs k1FrameSet, edit func(h *block.Header)) *block.Block {
	r.t.Helper()
	hdr := r.header(parent.Header().(*block.Header), fs, 0xE)
	waitLagReady(r.t, r.bc, parent.Hash())
	rtx, err := r.db.BeginRo(r.bc.ctx)
	require.NoError(r.t, err)
	defer rtx.Rollback()
	target, err := r.bc.LaggedTarget(rtx, hdr, nil)
	require.NoError(r.t, err)
	require.Equal(r.t, parent.Hash(), target.Hash(), "depth 1: header N carries the result of N-1")
	res, err := r.bc.ExecutedOrSeededResult(rtx, target)
	require.NoError(r.t, err)
	hdr.Root, hdr.ReceiptHash, hdr.Bloom, hdr.GasUsed = res.Root, res.ReceiptHash, res.Bloom, res.GasUsed
	if edit != nil {
		edit(hdr)
	}
	return block.NewLaggedBlock(hdr, fs.hashes, fs.raws)
}

func (r *k1Rig) propose(b *block.Block) {
	r.bc.RememberAvailable(b)
	r.bc.EnqueueLagImport(b)
}

func (r *k1Rig) genesis() *block.Block { return r.bc.genesisBlock.(*block.Block) }

// first proposes block 1 (nothing runs ahead of a chain's first block).
func (r *k1Rig) first() *block.Block {
	b := r.seal(r.genesis(), r.frames(false), nil)
	r.propose(b)
	return b
}

func (r *k1Rig) launchedWithin(d *Draft, wait time.Duration) bool {
	for deadline := time.Now().Add(wait); ; time.Sleep(200 * time.Microsecond) {
		r.bc.lagPipe.mu.Lock()
		a := d.run
		r.bc.lagPipe.mu.Unlock()
		if a != nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// settled waits until nothing runs ahead, reads the store ahead or cleans up.
func (r *k1Rig) settled() {
	r.t.Helper()
	require.Eventually(r.t, func() bool {
		_, _, _, open := r.bc.LagPipelineStats()
		return open == 0
	}, 10*time.Second, time.Millisecond, "ahead executions left read transactions open")
}

// k1Serial imports the wire blocks on a fresh chain with every switch of the
// pipeline off and returns it.
func k1Serial(t *testing.T, r *k1Rig, wire []*block.Block) *lagChain {
	t.Helper()
	defer block.SetK1PipelineForTest(false)()
	defer SetLagPipelineForTest(false)()
	defer SetLagWriteAsyncForTest(false)()
	defer SetLagEarlySnapshotForTest(false)()
	defer SetLagResultEarlyForTest(false)()
	serial := newLagChainEngine(t, k1Keys(t)[1:], importBenchEngine{})
	st := store.NewWithKeep(64<<20, 64)
	serial.bc.SetFrameStore(st)
	for _, w := range wire {
		body := w.Body().(*block.Body)
		for i, h := range body.FrameHashes {
			raw, ok := r.st.Get(h)
			if !ok {
				raw = body.FrameData[i]
			}
			require.True(t, st.Put(h, raw))
		}
		o := overWire(t, w)
		checked, retry, err := serial.bc.CheckDeferredBlock(o)
		require.True(t, checked)
		require.False(t, retry)
		require.NoError(t, err)
		// One at a time: each header is checked against the stored result of
		// the block before it.
		waitLagWritten(t, serial.bc, w.Number64().Uint64())
	}
	return serial
}

func (r *k1Rig) requireSerial(wire []*block.Block) {
	r.t.Helper()
	want, got := r.requireSerialResults(wire)
	k1RequireSameRows(r.t, want, got)
}

// k1RequireSameRows compares every table but qmdbEntries, whose rows of dead
// slots the ordered writer may reclaim a flush later than the serial write,
// with or without a draft. The tree itself is compared by its twigs and meta
// rows and by every block's root.
func k1RequireSameRows(t *testing.T, want, got map[string]string) {
	t.Helper()
	require.NotEmpty(t, want["qmdbEntries"])
	delete(want, "qmdbEntries")
	delete(got, "qmdbEntries")
	requireSameTables(t, want, got, "k1 pipeline")
}

// requireSerialResults compares every executed result and header with the
// serial chain's and returns both chains' tables.
func (r *k1Rig) requireSerialResults(wire []*block.Block) (want, got map[string]string) {
	r.t.Helper()
	waitLagWritten(r.t, r.bc, uint64(len(wire)))
	r.settled()
	r.bc.lock.Lock()
	require.NoError(r.t, r.bc.joinLagWrite())
	r.bc.lock.Unlock()
	serial := k1Serial(r.t, r, wire)
	for i, w := range wire {
		want := serial.result(w.Hash())
		require.Equal(r.t, want, r.result(w.Hash()), "block %d: result", i+1)
		if i+1 < len(wire) {
			h := wire[i+1].Header().(*block.Header)
			require.Equal(r.t, want.Root, h.Root, "header %d must carry block %d's root", i+2, i+1)
			require.Equal(r.t, want.ReceiptHash, h.ReceiptHash)
			require.Equal(r.t, want.Bloom, h.Bloom)
			require.Equal(r.t, want.GasUsed, h.GasUsed)
		}
	}
	return dumpTables(r.t, serial.db), dumpTables(r.t, r.db)
}

// TestK1PipelineMatchesSerial: a chain of blocks with stale and unfunded
// transactions and with contract creations that record their block's
// environment, each block from the second on executed as a draft before its
// parent's root (awaited there), has the results, headers and rows of the
// serial path. The sealed block's extra data differs from the draft's.
func TestK1PipelineMatchesSerial(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(map[bool]string{false: "rootHook", true: "earlySnapshot"}[early], func(t *testing.T) {
			defer SetLagEarlySnapshotForTest(early)()
			defer SetLagEarlyRetryForTest(early)()
			defer SetLagEarlyDepth2ForTest(early)()
			defer SetLagEarlyPrefillForTest(early)()
			defer SetOwnBlockPrepForTest(true)()
			r := newK1Rig(t)
			const blocks = 10
			var drafts []*Draft
			// Every parent's snapshot point waits for its child's draft; its
			// root starts only once the draft has executed.
			var last atomic.Pointer[types.Hash]
			if !early {
				lagPipeBeforePublishForTest = func(h types.Hash) {
					for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
						r.bc.lagPipe.mu.Lock()
						ok := r.bc.lagPipe.draft != nil && r.bc.lagPipe.draft.parent == h
						r.bc.lagPipe.mu.Unlock()
						if l := last.Load(); ok || (l != nil && *l == h) {
							return
						}
					}
				}
				lagPipeAwaitAheadForTest = true
				defer func() { lagPipeBeforePublishForTest, lagPipeAwaitAheadForTest = nil, false }()
			}

			sets := make([]k1FrameSet, blocks+1)
			for n := 1; n <= blocks; n++ {
				sets[n] = r.frames(n >= 2)
			}
			b := r.seal(r.genesis(), sets[1], nil)
			wire := []*block.Block{overWire(t, b)}
			r.propose(b)
			for n := 2; n <= blocks; n++ {
				d := r.draft(b, sets[n])
				next := r.seal(b, sets[n], nil)
				if !early {
					require.True(t, r.launchedWithin(d, 0), "block %d was sealed before its draft ran", n)
					select {
					case <-d.run.done:
					default:
						t.Fatalf("block %d: the parent's root ended before the draft's execution", n)
					}
				} else {
					require.True(t, r.launchedWithin(d, 10*time.Second), "the draft of block %d did not run", n)
				}
				require.NotEqual(t, d.hash, next.Hash())
				drafts = append(drafts, d)
				if n == blocks {
					h := next.Hash()
					last.Store(&h)
				}
				require.True(t, r.bc.BindDraft(d, next), "draft of block %d dropped: %s", n, d.dropped)
				wire = append(wire, overWire(t, next))
				r.propose(next)
				b = next
			}
			waitLagWritten(t, r.bc, blocks)
			s := r.bc.DraftStats()
			require.Equal(t, uint64(blocks-1), s.Made)
			require.Equal(t, uint64(blocks-1), s.Bound)
			require.Equal(t, uint64(blocks-1), s.Used+s.Lost)
			require.Empty(t, s.Dropped)
			if !early {
				require.Zero(t, s.Lost)
			}
			t.Logf("drafts: %+v", s)
			// 24 of the last frame's transfers are stale or unfunded.
			gas := r.result(b.Hash()).GasUsed
			require.Greater(t, gas, uint64((k1Frames*k1PerFrame-24)*21000), "the transfers did not execute")
			require.Less(t, gas, uint64((k1Frames*k1PerFrame-24)*21000+400_000))
			r.requireSerial(wire)
			for i, d := range drafts {
				if d.lost != "" {
					continue
				}
				logs := 0
				for _, rc := range d.run.run.Receipts {
					for _, l := range rc.Logs {
						require.Equal(t, wire[i+1].Hash(), l.BlockHash, "a log must name the sealed block")
						logs++
					}
				}
				require.NotZero(t, logs)
			}
		})
	}
}

// k1Trace is everything a discarded draft could have touched.
type k1Trace struct {
	tables             map[string]string
	store              store.Stats
	inFlight, claimed  int
	preps, jobs, dones int
	blockCache, tds    int
	headers, avail     int
	queued             int
	head, root         types.Hash
	nextSlot           uint64
	leaves             int
	tree               commitment.QMDBAppliedState
}

func (r *k1Rig) trace(fs k1FrameSet) k1Trace {
	r.t.Helper()
	bc := r.bc
	tr := k1Trace{tables: dumpTables(r.t, r.db), store: r.st.Stats(), head: bc.CurrentBlock().Hash()}
	in := bc.FramesInFlight()
	for _, h := range fs.hashes {
		if in(h) {
			tr.inFlight++
		}
		if r.st.RecoverInfoOf(h).Claimed {
			tr.claimed++
		}
	}
	bc.aheadPreps.mu.Lock()
	tr.preps = len(bc.aheadPreps.m)
	bc.aheadPreps.mu.Unlock()
	js := &bc.senderJobs
	js.mu.Lock()
	tr.jobs, tr.dones = len(js.m), len(js.done)
	js.mu.Unlock()
	tr.blockCache, tr.tds, tr.headers = bc.blockCache.Len(), bc.tdCache.Len(), bc.headerCache.Len()
	bc.avail.mu.Lock()
	tr.avail = len(bc.avail.m)
	bc.avail.mu.Unlock()
	_, _, tr.queued = bc.LagStats()
	bc.lock.Lock()
	rc := bc.qmdbRootComputer
	tr.root, tr.nextSlot, tr.leaves, tr.tree = rc.Root(), rc.NextSlot(), rc.ResidentTwigLeaves(), rc.AppliedState()
	bc.lock.Unlock()
	return tr
}

// TestK1DraftDiscardLeavesNoTrace: a draft that ran to its end on its
// parent's post-state and is then discarded -- by a view change, by a rival
// of its parent, by an environment that differs -- leaves the store, the
// frame store, the in-flight set, the caches and the tree as they were, and
// the next block has the serial path's result.
func TestK1DraftDiscardLeavesNoTrace(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		discard      func(r *k1Rig, d *Draft, parent *block.Block, fs k1FrameSet)
	}{
		{"viewChange", "notSealed", func(r *k1Rig, d *Draft, _ *block.Block, _ k1FrameSet) { r.bc.DropDraftNotSealed(d) }},
		{"parentReplaced", "parentForgotten", func(r *k1Rig, _ *Draft, parent *block.Block, _ k1FrameSet) {
			r.bc.lagPipeForget(parent.Hash())
		}},
		{"environment", "environment", func(r *k1Rig, d *Draft, parent *block.Block, fs k1FrameSet) {
			b := r.seal(parent, fs, func(h *block.Header) { h.Time++ })
			require.False(r.t, r.bc.BindDraft(d, b))
			require.Nil(r.t, b.Body().(*block.Body).Txs, "a refused block must not take the draft's transactions")
		}},
		{"framesTaken", "frames", func(r *k1Rig, d *Draft, _ *block.Block, _ k1FrameSet) { r.bc.DropDraftFrames(d) }},
		{"reset", "reset", func(r *k1Rig, _ *Draft, _ *block.Block, _ k1FrameSet) { r.bc.lagPipeReset() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newK1Rig(t)
			b1 := r.first()
			waitLagWritten(t, r.bc, 1)
			fs := r.frames(true)
			before := r.trace(fs)
			d := r.draft(b1, fs)
			require.True(t, r.launchedWithin(d, 10*time.Second), "the draft did not run on its settled parent")
			<-d.run.done
			require.NoError(t, d.run.err)
			tc.discard(r, d, b1, fs)
			require.Equal(t, tc.reason, d.dropped)
			require.Equal(t, map[string]uint64{tc.reason: 1}, r.bc.DraftStats().Dropped)
			require.False(t, r.bc.BindDraft(d, r.seal(b1, fs, nil)), "a dropped draft must not bind")
			r.settled()
			require.Eventually(t, func() bool {
				bc := r.bc
				bc.senderJobs.mu.Lock()
				defer bc.senderJobs.mu.Unlock()
				_, job := bc.senderJobs.m[d.hash]
				_, done := bc.senderJobs.done[d.hash]
				return !job && !done
			}, 10*time.Second, time.Millisecond, "the draft's sender records stayed")
			after := r.trace(fs)
			// The one trace: the senders recovered for the draft stay with
			// their frames in the frame store. They are a function of the
			// frame's bytes, and recovered again they are the same.
			require.Equal(t, before.store.WithSenders+k1Frames, after.store.WithSenders)
			after.store.WithSenders, after.store.ReadyLocal = before.store.WithSenders, before.store.ReadyLocal
			require.Equal(t, before, after)
			for i, h := range fs.hashes {
				per, dropped, err := frame.DecodeFramesEachWith(fs.raws[i:i+1], 0, func(int, []*transaction.Transaction) {})
				require.NoError(t, err)
				require.Zero(t, dropped)
				txs, ss := per[0], r.st.Senders(h)
				require.Len(t, ss.Addrs, len(txs))
				for j, tx := range txs {
					from, err := transaction.Sender(r.signer, tx)
					require.NoError(t, err)
					require.Equal(t, from, ss.Addrs[j])
				}
			}

			// The same frames in another block of the same height.
			b2 := r.seal(b1, fs, func(h *block.Header) { h.Time += 3 })
			r.propose(b2)
			waitLagWritten(t, r.bc, 2)
			r.requireSerial([]*block.Block{b1, b2})
		})
	}
}

// TestK1DraftSibling: another block on the draft's parent, queued first,
// takes the draft's place; the draft is dropped whether it ran or not.
func TestK1DraftSibling(t *testing.T) {
	r := newK1Rig(t)
	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	d := r.draft(b1, r.frames(true))
	require.True(t, r.launchedWithin(d, 10*time.Second))
	other := r.frames(false)
	b2 := r.seal(b1, other, nil)
	_, _, err := r.bc.CheckDeferredBlock(b2)
	require.NoError(t, err)
	require.Equal(t, "sibling", d.dropped)
	waitLagWritten(t, r.bc, 2)
	_, err = r.bc.StartDraft(block.NewLaggedBlock(r.header(b2.Header().(*block.Header), k1FrameSet{}, 1), nil, nil), time.Now())
	require.ErrorIs(t, err, errDraftUnusable, "an empty draft is refused")
	r.requireSerial([]*block.Block{b1, b2})
}

// TestK1DraftParentFails: block 2's import fails after its draft child ran
// on its post-state, before block 2 has a result. The draft goes with it, no
// block 3 can be sealed on that attempt, and the retried import of 2 gives a
// chain equal to the serial one.
func TestK1DraftParentFails(t *testing.T) {
	// The rows of a chain whose import failed once are those of the same
	// failure without a draft: the tree is loaded again and appends its
	// entries again.
	want := testK1ParentFails(t, false)
	requireSameTables(t, want, testK1ParentFails(t, true), "k1 pipeline, failed parent")
}

func testK1ParentFails(t *testing.T, withDraft bool) map[string]string {
	r := newK1Rig(t)
	defer SetLagResultEarlyForTest(false)()
	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	b2 := r.seal(b1, r.frames(true), nil)
	h2 := b2.Hash()
	lagPipeFailWriteForTest.Store(&h2)
	defer lagPipeFailWriteForTest.Store(nil)
	fs := r.frames(true)
	hold := make(chan struct{})
	var once sync.Once
	lagPipeBeforePublishForTest = func(h types.Hash) {
		if h == h2 {
			once.Do(func() { <-hold })
		}
	}
	lagPipeAwaitAheadForTest = true
	defer func() { lagPipeBeforePublishForTest, lagPipeAwaitAheadForTest = nil, false }()
	r.propose(b2)
	var d *Draft
	if withDraft {
		d = r.draft(b2, fs)
	}
	ready, _, err := r.bc.LagReady(h2)
	require.NoError(t, err)
	require.False(t, ready, "block 3 may not be built before block 2 has a result")
	close(hold)
	if withDraft {
		require.Eventually(t, func() bool { return !r.bc.DraftLive(d) }, 20*time.Second, time.Millisecond)
		require.Equal(t, "parentFailed", d.dropped)
		require.NotNil(t, d.run, "the draft ran on the failed parent's post-state")
	}
	b3 := r.seal(b2, fs, nil) // waits for the retried import's result
	require.False(t, r.bc.BindDraft(d, b3))
	require.Zero(t, r.bc.DraftStats().Bound)
	r.propose(b3)
	waitLagWritten(t, r.bc, 3)
	_, got := r.requireSerialResults([]*block.Block{b1, b2, b3})
	return got
}

// TestK1DraftParentNeverValid: a parent whose own header reports a wrong
// result fails for good: its draft is dropped, the gate never opens, and
// nothing is sealed on it.
func TestK1DraftParentNeverValid(t *testing.T) {
	r := newK1Rig(t)
	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	bad := r.seal(b1, r.frames(true), func(h *block.Header) { h.Root[0] ^= 1 })
	_, _, err := r.bc.CheckDeferredBlock(overWire(t, bad))
	require.Error(t, err, "a full node holding block 1's result refuses the header at the check")
	lagStepPausedForTest.Store(true)
	defer lagStepPausedForTest.Store(false)
	r.propose(bad)
	d := r.draft(bad, r.frames(true))
	lagStepPausedForTest.Store(false)
	require.Eventually(t, func() bool { return !r.bc.DraftLive(d) }, 20*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return !r.bc.LagImportQueued(bad.Hash()) }, 20*time.Second, time.Millisecond)
	ready, _, err := r.bc.LagReady(bad.Hash())
	require.True(t, !ready || err != nil, "the leader gate opened on an invalid parent")
	require.Zero(t, r.bc.DraftStats().Bound)
	require.False(t, r.bc.blockStored(bad.Hash(), 2))
}

// TestK1DraftShutdown: Close drops the draft and its run and takes no more.
func TestK1DraftShutdown(t *testing.T) {
	r := newK1Rig(t)
	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	d := r.draft(b1, r.frames(true))
	require.True(t, r.launchedWithin(d, 10*time.Second))
	r.bc.stopDrafts()
	require.Equal(t, "shutdown", d.dropped)
	_, _, _, open := r.bc.LagPipelineStats()
	require.Zero(t, open, "the draft still reads the store")
	fs := r.frames(true)
	_, err := r.bc.StartDraft(block.NewLaggedBlock(r.header(b1.Header().(*block.Header), fs, 1), fs.hashes, fs.raws), time.Now())
	require.ErrorIs(t, err, errDraftUnusable)
}

// TestK1DraftSwitchOff: without the switch no draft is taken.
func TestK1DraftSwitchOff(t *testing.T) {
	r := newK1Rig(t)
	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	defer block.SetK1PipelineForTest(false)()
	called := make(chan struct{}, 1)
	r.bc.SetDraftHook(func(*block.Block) { called <- struct{}{} })
	fs := r.frames(false)
	_, err := r.bc.StartDraft(block.NewLaggedBlock(r.header(b1.Header().(*block.Header), fs, 1), fs.hashes, fs.raws), time.Now())
	require.ErrorIs(t, err, errDraftUnusable)
	r.propose(r.seal(b1, fs, nil))
	waitLagWritten(t, r.bc, 2)
	require.Empty(t, called)
	require.Equal(t, DraftStats{Dropped: map[string]uint64{}}, r.bc.DraftStats())
}

// k1Change gives v another value.
func k1Change(t *testing.T, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.Uint64, reflect.Uint8:
		v.SetUint(v.Uint() + 1)
	case reflect.Int:
		v.SetInt(v.Int() + 1)
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Array, reflect.Struct:
		// The last element or field of an array or an optional.
		if v.Kind() == reflect.Array {
			k1Change(t, v.Index(v.Len()-1))
			return
		}
		k1Change(t, v.Field(v.NumField()-1))
	default:
		t.Fatalf("ExecEnv has a field of kind %s: teach k1Change about it", v.Kind())
	}
}

// TestK1DraftEveryEnvFieldDiscards: a sealed block that differs from its
// draft in any one field of the environment, a field added later included,
// discards it; so does an optional field present on one side only.
func TestK1DraftEveryEnvFieldDiscards(t *testing.T) {
	r := newK1Rig(t)
	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	fs := r.frames(true)
	sealed := r.seal(b1, fs, nil)
	defer func() { draftSealedEnvForTest = nil }()
	try := func(name string, change func(env reflect.Value)) {
		d := r.draft(b1, fs)
		draftSealedEnvForTest = func(env *ExecEnv) { change(reflect.ValueOf(env).Elem()) }
		require.False(t, r.bc.BindDraft(d, sealed), "%s: the draft was used", name)
		require.Equal(t, "environment", d.dropped, name)
	}
	typ := reflect.TypeOf(ExecEnv{})
	for i := 0; i < typ.NumField(); i++ {
		i := i
		try(typ.Field(i).Name, func(env reflect.Value) { k1Change(t, env.Field(i)) })
		if set := typ.Field(i).Type; set.Kind() == reflect.Struct {
			if _, ok := set.FieldByName("Set"); ok {
				try(typ.Field(i).Name+" presence", func(env reflect.Value) { k1Change(t, env.Field(i).FieldByName("Set")) })
			}
		}
	}
	require.Equal(t, uint64(0), r.bc.DraftStats().Bound)
	r.settled()
	// Unchanged it binds.
	draftSealedEnvForTest = nil
	d := r.draft(b1, fs)
	require.True(t, r.launchedWithin(d, 10*time.Second))
	require.True(t, r.bc.BindDraft(d, sealed), d.dropped)
}

// TestExecEnvCoversTheHeader: changing any header field changes the
// environment, except the four result fields and the extra data, which no
// execution reads (k1_exec_env.go). A header field added later fails here
// until it is put in one of the two.
func TestExecEnvCoversTheHeader(t *testing.T) {
	excluded := map[string]bool{"Root": true, "ReceiptHash": true, "Bloom": true, "GasUsed": true, "Extra": true}
	base := func() *block.Header {
		return &block.Header{Number: uint256.NewInt(5), Difficulty: uint256.NewInt(1), BaseFee: uint256.NewInt(7), Extra: []byte{1}}
	}
	envOf := func(h *block.Header) ExecEnv {
		env, ok := execEnvOf(block.NewLaggedBlock(h, nil, nil))
		require.True(t, ok)
		return env
	}
	want := envOf(base())
	typ := reflect.TypeOf(block.Header{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			// The hash cache and the frame transactions root, which TxHash
			// repeats (checked below).
			require.Contains(t, []string{"hash", "frameTxRoot"}, f.Name, "new unexported header field: does the execution read it?")
			continue
		}
		h := base()
		v := reflect.ValueOf(h).Elem().Field(i)
		switch {
		case f.Type == reflect.TypeOf(&uint256.Int{}):
			v.Set(reflect.ValueOf(uint256.NewInt(99)))
		case f.Type.Kind() == reflect.Ptr:
			v.Set(reflect.New(f.Type.Elem()))
		case f.Type.Kind() == reflect.Slice:
			v.SetBytes([]byte{9, 9})
		default:
			k1Change(t, v)
		}
		if f.Name == "TxHash" {
			// An assembled frame block's TxHash is its frame root.
			h = base()
			h.SetFrameTxRoot(types.Hash{3})
			b := block.NewLaggedBlock(h, []types.Hash{{3}}, [][]byte{{1}})
			env, ok := execEnvOf(b)
			require.True(t, ok)
			require.NotEqual(t, want.TxHash, env.TxHash)
			continue
		}
		require.Equal(t, excluded[f.Name], envOf(h) == want, "header field %s", f.Name)
	}
}

// TestK1ParentWriteFailsAfterSeal: block 3 is sealed from its draft on block
// 2's result in memory, then block 2's write fails. Both execute again; the
// result block 3 reports stays right and the chain equals the serial one.
func TestK1ParentWriteFailsAfterSeal(t *testing.T) {
	r := newK1Rig(t)
	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	fs2, fs3 := r.frames(true), r.frames(true)
	sealed := make(chan struct{})
	var failed atomic.Bool
	lagWriteBeforeCommitForTest = func(n uint64) error {
		if n == 2 && failed.CompareAndSwap(false, true) {
			<-sealed
			return errors.New("injected write failure")
		}
		return nil
	}
	defer func() { lagWriteBeforeCommitForTest = nil }()
	b2 := r.seal(b1, fs2, nil)
	r.propose(b2)
	d := r.draft(b2, fs3)
	b3 := r.seal(b2, fs3, nil)
	require.True(t, r.launchedWithin(d, 10*time.Second))
	require.True(t, r.bc.BindDraft(d, b3), d.dropped)
	require.False(t, r.bc.blockStored(b2.Hash(), 2), "block 2 must not be durable yet")
	r.propose(b3)
	close(sealed)
	waitLagWritten(t, r.bc, 3)
	require.True(t, failed.Load())
	r.requireSerialResults([]*block.Block{b1, b2, b3})
}

// TestK1ImportRefusesWrongInflightResult: a block that reports a wrong result
// of its parent passes the availability check of a node without that result,
// and its import, beside the parent's write, refuses it against the result in
// memory.
func TestK1ImportRefusesWrongInflightResult(t *testing.T) {
	r := newK1Rig(t)
	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	b2 := r.seal(b1, r.frames(true), nil)
	hold := make(chan struct{})
	lagWriteBeforeCommitForTest = func(n uint64) error {
		if n == 2 {
			<-hold
		}
		return nil
	}
	defer func() { lagWriteBeforeCommitForTest = nil }()
	lagStepPausedForTest.Store(true)
	defer lagStepPausedForTest.Store(false)
	r.propose(b2)
	fs := r.frames(true)
	hdr := r.header(b2.Header().(*block.Header), fs, 1)
	hdr.Root, hdr.ReceiptHash = types.Hash{0xba, 0xd}, types.Hash{0xba, 0xd}
	bad := block.NewLaggedBlock(hdr, fs.hashes, fs.raws)
	_, retry, err := r.bc.CheckDeferredBlock(bad)
	require.NoError(t, err, "without block 2's result the check has nothing to compare")
	require.False(t, retry)
	lagStepPausedForTest.Store(false)
	require.Eventually(t, func() bool { return r.bc.BadSibling(bad.Hash()) }, 20*time.Second, time.Millisecond, "not refused")
	require.False(t, r.bc.blockStored(b2.Hash(), 2), "block 2's write must still be in flight")
	close(hold)
	waitLagWritten(t, r.bc, 2)
	require.Eventually(t, func() bool { return !r.bc.LagImportQueued(bad.Hash()) }, 20*time.Second, time.Millisecond)
	require.False(t, r.bc.blockStored(bad.Hash(), 3))
	b3 := r.seal(b2, fs, nil)
	r.propose(b3)
	waitLagWritten(t, r.bc, 3)
	r.requireSerialResults([]*block.Block{b1, b2, b3})
}

// TestK1LightNodeCheck pins what an E=1 light node does at depth 1: it
// refuses a header against its parent's result when it holds that result,
// and accepts it unchecked, without waiting, when it does not. It takes no
// drafts.
func TestK1LightNodeCheck(t *testing.T) {
	r := newK1Rig(t)
	srv := httptest.NewServer(http.HandlerFunc(r.bc.serveE1Result))
	defer srv.Close()
	light := newLagChainEngine(t, k1Keys(t)[1:], importBenchEngine{})
	light.bc.SetParallelEVM(true)
	light.bc.SetFrameStore(r.st)
	light.bc.SetE1SourceForTest(srv.URL)
	require.False(t, light.bc.lagPipeUsable())

	b1 := r.first()
	waitLagWritten(t, r.bc, 1)
	fs := r.frames(true)
	bad := func(extra byte) *block.Block {
		hdr := r.header(b1.Header().(*block.Header), fs, extra)
		hdr.Root = types.Hash{0xba, 0xd}
		return block.NewLaggedBlock(hdr, fs.hashes, fs.raws)
	}
	lagStepPausedForTest.Store(true)
	defer lagStepPausedForTest.Store(false)
	_, _, err := light.bc.CheckDeferredBlock(overWire(t, b1))
	require.NoError(t, err)
	early := bad(1)
	_, retry, err := light.bc.CheckDeferredBlock(overWire(t, early))
	require.NoError(t, err, "no result of block 1 here: the check passes")
	require.False(t, retry)
	lagStepPausedForTest.Store(false)
	waitLagWritten(t, light.bc, 1)
	require.Equal(t, r.result(b1.Hash()), light.result(b1.Hash()))
	_, _, err = light.bc.CheckDeferredBlock(overWire(t, bad(2)))
	require.Error(t, err, "with block 1's result stored the header is refused")
	require.False(t, light.bc.blockStored(early.Hash(), 2), "the executor has no result of an invalid block to serve")
	light.bc.StopInsert()
	light.bc.lagForget(early.Hash())
}
