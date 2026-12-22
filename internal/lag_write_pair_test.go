// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/frame/frametest"
	"github.com/n42blockchain/N42/internal/frame/store"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// pairChainBlocks is a depth-2 chain of frame blocks to import, with a
// sibling of some of them.
type pairChainBlocks struct {
	keys   []*ecdsa.PrivateKey
	blks   []*block.Block          // blks[i] is block i+1
	sibs   map[uint64]*block.Block // by height, on the same parent
	result map[types.Hash]rawdb.ExecutedResult
}

// pairTestModes is the setup every test here shares; it returns the restore.
func pairTestModes(t *testing.T) func() {
	t.Helper()
	prevGas := lagChainGasLimit
	lagChainGasLimit = 1_000_000_000
	restores := []func(){
		SetFrameBlocksForTest(true),
		block.SetVoteOnAvailabilityForTest(true),
		block.SetDeferredDepthForTest(2, 0),
		SetLagWriteAsyncForTest(true),
		SetLagWritePrepareForTest(true),
		SetLagPipelineForTest(true),
		SetLagWriteTxnEarlyForTest(true),
		SetLagWritePairForTest(true),
		commitment.SetQMDBStateReadModeForTest(commitment.QMDBReadOn),
	}
	return func() {
		for i := len(restores) - 1; i >= 0; i-- {
			restores[i]()
		}
		lagChainGasLimit = prevGas
		lagPairDecideForTest, lagPairBeforeCommitForTest = nil, nil
		blockWritePhasesHook = nil
	}
}

// buildPairChain builds n blocks of frames x perFrame transfers, executing
// them serially, each written alone; sibsAt names the heights that get a
// sibling (same parent, other transfers).
func buildPairChain(t *testing.T, n, frames, perFrame int, sibsAt ...uint64) *pairChainBlocks {
	t.Helper()
	defer SetLagWritePairForTest(false)()
	all := frametest.Keys(t, 33, 97)
	out := &pairChainBlocks{keys: all[1:], sibs: map[uint64]*block.Block{}, result: map[types.Hash]rawdb.ExecutedResult{}}
	lc := newLagChainEngine(t, out.keys, importBenchEngine{})
	st := store.New(1 << 28)
	lc.bc.SetFrameStore(st)
	fb := frametest.NewBuilder(all[0], lc.cfg.ChainID, out.keys)
	// A few thousand accounts, each paid again every few blocks: slots of
	// the block below, of older blocks and of sealed twigs all die.
	accounts := uint64(frames*perFrame*2 + 7)
	fb.ToFn = func(k uint64) types.Address {
		k %= accounts
		var a types.Address
		a[0], a[1], a[18], a[19] = byte(k*167), 0xd1, byte(k>>8), byte(k)
		return a
	}
	put := func(raws [][]byte, hashes []types.Hash) {
		for j := range raws {
			require.True(t, st.Put(hashes[j], raws[j]))
		}
	}
	parent := lc.bc.genesisBlock.Header().(*block.Header)
	for i := uint64(1); i <= uint64(n); i++ {
		for _, at := range sibsAt {
			if at == i {
				// The sibling spends the same nonces; it goes to one account.
				sb := *fb
				sb.Nonces = append([]uint64(nil), fb.Nonces...)
				sb.ToFn, sb.To = nil, types.Address{0x51, byte(i)}
				raws, hashes, _ := sb.Frames(t, frames, perFrame)
				put(raws, hashes)
				out.sibs[i] = lagBuild(t, lc, parent, hashes, raws)
			}
		}
		raws, hashes, _ := fb.Frames(t, frames, perFrame)
		put(raws, hashes)
		b := lagBuild(t, lc, parent, hashes, raws)
		out.blks = append(out.blks, b)
		checked, _, err := lc.bc.CheckDeferredBlock(overWire(t, b))
		require.True(t, checked)
		require.NoError(t, err)
		waitLagWritten(t, lc.bc, i)
		out.result[b.Hash()] = lc.result(b.Hash())
		parent = b.Header().(*block.Header)
	}
	require.NoError(t, lc.bc.Close())
	return out
}

// newPairChain opens an empty chain that can import pc's blocks ahead.
func newPairChain(t *testing.T, pc *pairChainBlocks) *lagChain {
	t.Helper()
	lc := newLagChainEngine(t, pc.keys, importBenchEngine{})
	lc.bc.SetParallelEVM(true)
	setPairFrames(t, lc, pc)
	return lc
}

func setPairFrames(t *testing.T, lc *lagChain, pc *pairChainBlocks) {
	t.Helper()
	st := store.New(1 << 28)
	lc.bc.SetFrameStore(st)
	put := func(b *block.Block) {
		body := b.Body().(*block.Body)
		for j, h := range body.FrameHashes {
			require.True(t, st.Put(h, body.FrameData[j]))
		}
	}
	for _, b := range pc.blks {
		put(b)
	}
	for _, b := range pc.sibs {
		put(b)
	}
}

// queue hands blocks from..to (heights) to the lag executor at once, so that
// each one's child is there when it executes.
func (pc *pairChainBlocks) queue(t *testing.T, lc *lagChain, from, to int) {
	t.Helper()
	lagStepPausedForTest.Store(true)
	defer lagStepPausedForTest.Store(false)
	for n := from; n <= to; n++ {
		w := overWire(t, pc.blks[n-1])
		checked, retry, err := lc.bc.CheckDeferredBlock(w)
		require.True(t, checked)
		require.False(t, retry)
		require.NoError(t, err)
	}
}

// waitOffer waits, on the writer of block n, until block n+1 stands in its
// hand-off with everything prepared.
func waitOffer(lc *lagChain, n uint64) bool {
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Microsecond) {
		o := lc.bc.lagWrite.offer.Load()
		if o == nil || o.first.number != n {
			continue
		}
		if o.prep != nil {
			<-o.prep.done
		}
		if o.logs != nil {
			<-o.logs.done
		}
		if o.frames != nil {
			<-o.frames.done
		}
		return true
	}
	return false
}

func settleWrites(t *testing.T, lc *lagChain) {
	t.Helper()
	lc.bc.lock.Lock()
	defer lc.bc.lock.Unlock()
	require.NoError(t, lc.bc.joinLagWrite())
}

func appliedNumber(t *testing.T, lc *lagChain) uint64 {
	t.Helper()
	var n uint64
	require.NoError(t, lc.db.View(context.Background(), func(tx kv.Tx) error {
		an, _, _, err := rawdb.ReadQMDBApplied(tx)
		n = an
		return err
	}))
	return n
}

// TestLagWritePairSameTables: the same chain imported with every block
// written alone (switch off, and on without a pair) and with pairs at random
// ends with the same rows in every table -- blocks, receipts, state,
// changesets, QMDB entries, twigs, leaves and undo records -- the same
// executed results and the same tree, also after a reload.
func TestLagWritePairSameTables(t *testing.T) {
	type mode struct {
		name             string
		frames, perFrame int
		lean, frameDB    bool
		early, fold      bool
		qflush           bool
	}
	modes := []mode{
		{name: "plain", frames: 2, perFrame: 40},
		{name: "legOptions", frames: 2, perFrame: 40, lean: true, frameDB: true, early: true, fold: true, qflush: true},
	}
	if !testing.Short() {
		modes = append(modes, mode{name: "wide", frames: 6, perFrame: 500, lean: true, frameDB: true, early: true, fold: true, qflush: true})
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			defer pairTestModes(t)()
			defer SetLagHandoffLeanForTest(m.lean)()
			defer SetLagResultEarlyForTest(m.early)()
			defer SetLagWriteQFlushReadyForTest(m.qflush)()
			defer state.SetFoldNoJournalForTest(m.fold)()
			const blocks = 24
			pc := buildPairChain(t, blocks, m.frames, m.perFrame)

			run := func(on bool, pick func(n uint64) bool) (tables map[string]string, pairs int) {
				defer SetLagWritePairForTest(on)()
				if m.frameDB {
					fdb := memdb.New(t.TempDir())
					defer fdb.Close()
					defer rawdb.SetFrameStore(fdb)()
				}
				lc := newPairChain(t, pc)
				var mu sync.Mutex
				pos := map[uint64]int{}
				blockWritePhasesHook = func(n uint64, ph blockWritePhases) {
					mu.Lock()
					defer mu.Unlock()
					pos[n] = ph.PairPos
					if ph.PairPos == 1 && ph.Commit != 0 {
						t.Errorf("block %d: the shared commit is counted twice", n)
					}
				}
				lagPairDecideForTest = func(n uint64) bool {
					return pick(n) && n < blocks && waitOffer(lc, n)
				}
				before, _ := LagWritePairStats()
				pc.queue(t, lc, 1, blocks)
				waitLagWritten(t, lc.bc, blocks)
				settleWrites(t, lc)
				_, failed, _ := lc.bc.LagWriteStats()
				require.Zero(t, failed)
				_, used, _, _ := lc.bc.LagPipelineStats()
				require.GreaterOrEqual(t, used, uint64(blocks-2), "blocks did not execute ahead")
				mu.Lock()
				require.Len(t, pos, blocks)
				for n := uint64(1); n <= blocks; n++ {
					if pos[n] == 1 {
						pairs++
						require.Equal(t, 2, pos[n+1], "block %d has no second", n)
					}
				}
				mu.Unlock()
				after, _ := LagWritePairStats()
				require.Equal(t, uint64(pairs), after-before)
				for _, b := range pc.blks {
					require.Equal(t, pc.result[b.Hash()], lc.result(b.Hash()), "block %d", b.Number64().Uint64())
				}
				last := lc.result(pc.blks[blocks-1].Hash()).Root
				require.Equal(t, last, lc.bc.qmdbRootComputer.Root())
				tables = dumpTables(t, lc.db)
				require.NoError(t, lc.bc.Close())
				require.Equal(t, last, reopenLagChain(t, lc).bc.qmdbRootComputer.Root())
				return tables, pairs
			}

			off, n := run(false, func(uint64) bool { return true })
			require.Zero(t, n)
			alone, n := run(true, func(uint64) bool { return false })
			require.Zero(t, n)
			requireSameTables(t, off, alone, "switch on, no pair")
			every, n := run(true, func(uint64) bool { return true })
			require.GreaterOrEqual(t, n, blocks/2-1)
			requireSameTables(t, off, every, "every block paired")
			for seed := int64(1); seed <= 3; seed++ {
				r := rand.New(rand.NewSource(seed))
				var mu sync.Mutex
				got, n := run(true, func(uint64) bool { mu.Lock(); defer mu.Unlock(); return r.Intn(2) == 0 })
				require.NotZero(t, n)
				requireSameTables(t, off, got, fmt.Sprintf("seed %d", seed))
			}
		})
	}
}

// TestLagWritePairHoldsUntilTheCommit holds the shared commit of blocks 3
// and 4 and looks at everything that waits for block 3's commit without the
// switch: none of it moved, for either block, nor block 5's vote and result,
// although block 5 has executed. After the release all of it comes, in
// order.
func TestLagWritePairHoldsUntilTheCommit(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("resultEarly=%v", early), func(t *testing.T) {
			defer pairTestModes(t)()
			defer SetLagResultEarlyForTest(early)()
			defer SetCanonFoldForTest(true)()
			defer SetCatchUpSkipAppliedForTest(true)()
			const blocks, first = 6, 3
			pc := buildPairChain(t, blocks, 2, 30)
			lc := newPairChain(t, pc)
			h := func(n int) types.Hash { return pc.blks[n-1].Hash() }

			var mu sync.Mutex
			var imported []types.Hash
			lc.bc.SetLagImportedHook(func(hash, _ types.Hash) {
				mu.Lock()
				imported = append(imported, hash)
				mu.Unlock()
			})
			voted := map[types.Hash]bool{}
			lc.bc.SetExecutedHook(func(hash, _, _ types.Hash, _ uint64, _ []byte) {
				mu.Lock()
				voted[hash] = true
				mu.Unlock()
			})
			told := map[types.Hash]bool{}
			lc.bc.SetLagResultHook(func(hash types.Hash) {
				mu.Lock()
				told[hash] = true
				mu.Unlock()
			})
			reached, release := make(chan struct{}), make(chan struct{})
			commits := make(chan error, 1)
			lagPairDecideForTest = func(n uint64) bool {
				if n != first || !waitOffer(lc, n) {
					return false
				}
				return true
			}
			lagPairBeforeCommitForTest = func(a, b uint64) error {
				if a != first || b != first+1 {
					return fmt.Errorf("paired %d with %d", a, b)
				}
				close(reached)
				<-release
				return nil
			}
			held := lagPairStats.hooksHeld.Load()
			pc.queue(t, lc, 1, blocks)
			<-reached
			// Block 5 executes on top of the pair and stops at its hand-off.
			require.Eventually(t, func() bool { return lagPairStats.hooksHeld.Load() == held+1 }, 20*time.Second, time.Millisecond,
				"block 5 did not execute while the pair was in flight")
			// A commit of block 4 arriving now (consensus loop, with its hook).
			go func() { commits <- lc.bc.CommitToCanonicalWith(h(4), func(kv.RwTx) error { return nil }) }()
			time.Sleep(50 * time.Millisecond)

			require.Equal(t, uint64(first-1), appliedNumber(t, lc))
			mu.Lock()
			require.Equal(t, []types.Hash{h(1), h(2)}, imported, "the imported hook ran before the commit")
			require.False(t, voted[h(5)], "block 5's executed hook ran before the commit")
			require.False(t, told[h(5)], "block 5's result was announced before the commit")
			if !early {
				require.False(t, told[h(4)], "block 4's result was announced before the commit")
			}
			mu.Unlock()
			_, last, _ := lc.bc.LagStats()
			require.Equal(t, uint64(first-1), last)
			for n := first; n <= first+1; n++ {
				require.False(t, lc.bc.HasAppliedBlock(h(n), uint64(n)))
				require.False(t, lc.bc.AppliedHeadIsExactly(h(n), uint64(n)))
				require.False(t, lc.bc.blockCache.Contains(h(n)))
				_, ok := lc.bc.tdCache.Get(h(n))
				require.False(t, ok)
				require.NotNil(t, lc.bc.AvailableBlock(h(n)), "block %d forgotten before it is durable", n)
				job := lc.bc.lagWritePending(h(n))
				require.NotNil(t, job)
				require.False(t, chanClosed(job.done))
			}
			_, ok, err := lc.bc.e1Result(h(4))
			require.NoError(t, err)
			require.Equal(t, early, ok, "block 4's result (out before its hand-off only with N42_LAG_RESULT_EARLY)")
			_, ok = lc.bc.pendingExecutedResult(h(4))
			require.Equal(t, early, ok)
			_, ok, err = lc.bc.e1Result(h(5))
			require.NoError(t, err)
			require.False(t, ok, "block 5's result is served before its grandparent is durable")
			// The QMDB flush position and the eviction wait too.
			rc := lc.bc.qmdbRootComputer
			job4 := lc.bc.lagWritePending(h(4))
			require.LessOrEqual(t, rc.FlushedThrough(), job4.first.undo.PrevNextSlot)
			require.Zero(t, lc.bc.CurrentBlock().Number64().Uint64(), "the head moved")
			require.True(t, lc.bc.HasBlock(h(3), 3) && lc.bc.HasBlock(h(4), 4))
			// A catch-up import of the second block waits for the commit.
			require.False(t, lc.bc.chainAppliedOrInFlightLocked([]block.IBlock{pc.blks[3]}))
			require.True(t, lc.bc.chainAppliedOrInFlightLocked([]block.IBlock{pc.blks[2]}))
			select {
			case err := <-commits:
				require.Error(t, err, "block 4's commit was confirmed before it is durable")
			default:
			}

			close(release)
			waitLagWritten(t, lc.bc, blocks)
			settleWrites(t, lc)
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(imported) == blocks && voted[h(5)] && (!early || told[h(4)] && told[h(5)])
			}, 10*time.Second, time.Millisecond, "a held step never ran")
			mu.Lock()
			for i, got := range imported {
				require.Equal(t, h(i+1), got, "reports out of order")
			}
			mu.Unlock()
			r, ok, err := lc.bc.e1Result(h(4))
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, pc.result[h(4)], r)
			require.Equal(t, uint64(blocks), appliedNumber(t, lc))
		})
	}
}

// TestLagWritePairCrashBeforeTheCommit: the process dies with block 3's rows
// (then: both blocks' rows) put and the shared transaction not committed.
// The store is exactly the one after block 2, the reloaded tree has block
// 2's root, and the lost blocks import again.
func TestLagWritePairCrashBeforeTheCommit(t *testing.T) {
	for _, both := range []bool{false, true} {
		t.Run(fmt.Sprintf("secondPut=%v", both), func(t *testing.T) {
			defer pairTestModes(t)()
			const blocks, first = 6, 3
			pc := buildPairChain(t, blocks, 2, 30)
			lc := newPairChain(t, pc)
			var before map[string]string
			dump := func() {
				// Another goroutine: this one's thread holds the writer.
				done := make(chan struct{})
				go func() { defer close(done); before = dumpTables(t, lc.db) }()
				<-done
			}
			reached, release := make(chan struct{}), make(chan struct{})
			crash := func() error {
				dump()
				close(reached)
				<-release
				return errLagWriteInjected
			}
			lagPairDecideForTest = func(n uint64) bool { return n == first && waitOffer(lc, n) }
			if both {
				lagPairBeforeCommitForTest = func(uint64, uint64) error { return crash() }
			} else {
				// Block 4's rows are being put.
				lagWriteTxnEarlyMidForTest = func(n uint64) error {
					if n != first+1 {
						return nil
					}
					return crash()
				}
				defer func() { lagWriteTxnEarlyMidForTest = nil }()
			}
			pc.queue(t, lc, 1, blocks)
			<-reached
			job := lc.bc.lagWritePending(pc.blks[first].Hash())
			require.NotNil(t, job)
			require.NotNil(t, job.first)
			// The crash: nothing is imported or written any more.
			lagStepPausedForTest.Store(true)
			defer lagStepPausedForTest.Store(false)
			close(release)
			<-job.done
			require.ErrorIs(t, job.err, errLagWriteInjected)
			require.ErrorIs(t, job.first.err, errLagWriteInjected)
			require.NoError(t, lc.bc.Close())
			requireSameTables(t, before, dumpTables(t, lc.db), "store after the crash")
			require.Equal(t, uint64(first-1), appliedNumber(t, lc))
			lagPairBeforeCommitForTest, lagWriteTxnEarlyMidForTest = nil, nil

			re := reopenLagChain(t, lc)
			re.bc.SetParallelEVM(true)
			setPairFrames(t, re, pc)
			require.Equal(t, pc.result[pc.blks[first-2].Hash()].Root, re.bc.qmdbRootComputer.Root(), "reloaded root")
			lagPairDecideForTest = func(n uint64) bool { return n == first && waitOffer(re, n) }
			pc.queue(t, re, first, blocks)
			waitLagWritten(t, re.bc, blocks)
			settleWrites(t, re)
			for _, b := range pc.blks {
				require.Equal(t, pc.result[b.Hash()], re.result(b.Hash()))
			}
			require.Equal(t, pc.result[pc.blks[blocks-1].Hash()].Root, re.bc.qmdbRootComputer.Root())
		})
	}
}

// commitFailsDB fails the commit of the write transactions armed names: the
// closure ran in full, the transaction rolls back.
type commitFailsDB struct {
	kv.RwDB
	armed atomic.Bool
	fired atomic.Int32
}

func (db *commitFailsDB) Update(ctx context.Context, f func(kv.RwTx) error) error {
	return db.RwDB.Update(ctx, func(tx kv.RwTx) error {
		if err := f(tx); err != nil {
			return err
		}
		if db.armed.CompareAndSwap(true, false) {
			db.fired.Add(1)
			return errors.New("injected commit failure")
		}
		return nil
	})
}

// TestLagWritePairFailures: the second block's rows fail (once, or every
// time it is written), or the shared commit fails. Both blocks fail as one
// block does today and execute again; neither is paired again, so the first
// lands alone even when the second keeps failing. The chain ends with the
// results and the state of one that never failed, and block 5, which had
// executed on the failed pair, sent no vote before it stood on durable
// blocks.
func TestLagWritePairFailures(t *testing.T) {
	for _, c := range []string{"secondOnce", "secondThrice", "commit"} {
		t.Run(c, func(t *testing.T) {
			defer pairTestModes(t)()
			const blocks, first = 8, 3
			pc := buildPairChain(t, blocks, 2, 30)
			lc := newPairChain(t, pc)
			db := &commitFailsDB{RwDB: lc.db}
			lc.bc.ChainDB = db
			h := func(n int) types.Hash { return pc.blks[n-1].Hash() }

			var early atomic.Bool
			lc.bc.SetExecutedHook(func(hash, _, _ types.Hash, n uint64, _ []byte) {
				if n >= 3 && appliedNumber(t, lc) < n-2 {
					early.Store(true)
				}
			})
			var mu sync.Mutex
			alone := map[uint64]bool{}
			blockWritePhasesHook = func(n uint64, ph blockWritePhases) {
				mu.Lock()
				alone[n] = ph.PairPos == 0
				mu.Unlock()
			}
			var pairsTried, midFails atomic.Int32
			lagPairDecideForTest = func(n uint64) bool {
				if n != first || pairsTried.Load() > 0 {
					return true // whatever is offered, without waiting for it
				}
				pairsTried.Add(1)
				return waitOffer(lc, n)
			}
			times := map[string]int32{"secondOnce": 1, "secondThrice": 3}[c]
			lagWriteTxnEarlyMidForTest = func(n uint64) error {
				if n == first+1 && midFails.Load() < times {
					midFails.Add(1)
					return errors.New("injected failure of the second block")
				}
				return nil
			}
			defer func() { lagWriteTxnEarlyMidForTest = nil }()
			lagPairBeforeCommitForTest = func(a, _ uint64) error {
				if c == "commit" && a == first && db.fired.Load() == 0 {
					db.armed.Store(true)
				}
				return nil
			}
			together := lagPairStats.failedTogether.Load()
			pc.queue(t, lc, 1, blocks)
			waitLagWritten(t, lc.bc, blocks)
			settleWrites(t, lc)

			require.Equal(t, together+1, lagPairStats.failedTogether.Load())
			_, failed, _ := lc.bc.LagWriteStats()
			want := uint64(2)
			if times > 1 {
				want += uint64(times - 1) // block 4 alone
			}
			require.Equal(t, want, failed)
			mu.Lock()
			require.True(t, alone[first] && alone[first+1], "a failed pair was paired again")
			mu.Unlock()
			require.False(t, early.Load(), "a vote left on a block that was not durable")
			for _, b := range pc.blks {
				require.Equal(t, pc.result[b.Hash()], lc.result(b.Hash()), "block %d", b.Number64().Uint64())
			}
			require.Equal(t, pc.result[h(blocks)].Root, lc.bc.qmdbRootComputer.Root())
			require.NoError(t, lc.bc.Close())
			require.Equal(t, pc.result[h(blocks)].Root, reopenLagChain(t, lc).bc.qmdbRootComputer.Root())
		})
	}
}

// TestLagWritePairRollback: with blocks 3 and 4 written by one transaction,
// an authorized import of a sibling of block 4 rolls back to the first of
// the pair, and one of block 3 through both. Asked for while the commit is
// still held, the switch waits for it. The results are those of a chain that
// never held the pair.
func TestLagWritePairRollback(t *testing.T) {
	for _, at := range []uint64{4, 3} {
		t.Run(fmt.Sprintf("siblingOf%d", at), func(t *testing.T) {
			defer pairTestModes(t)()
			const first = 3
			pc := buildPairChain(t, 4, 2, 30, 3, 4)
			sib := pc.sibs[at]

			// The straight chain: the blocks below, then the sibling.
			var want map[string]string
			var wantRes rawdb.ExecutedResult
			func() {
				defer SetLagWritePairForTest(false)()
				ref := newPairChain(t, pc)
				pc.queue(t, ref, 1, int(at)-1)
				waitLagWritten(t, ref.bc, at-1)
				_, err := ref.bc.InsertChainAuthorized([]block.IBlock{overWire(t, sib)})
				require.NoError(t, err)
				settleWrites(t, ref)
				wantRes = ref.result(sib.Hash())
				want = dumpTables(t, ref.db)
			}()

			lc := newPairChain(t, pc)
			reached, release := make(chan struct{}), make(chan struct{})
			lagPairDecideForTest = func(n uint64) bool { return n == first && waitOffer(lc, n) }
			lagPairBeforeCommitForTest = func(uint64, uint64) error {
				close(reached)
				<-release
				return nil
			}
			pc.queue(t, lc, 1, 4)
			<-reached
			switched := make(chan error, 1)
			go func() {
				_, err := lc.bc.InsertChainAuthorized([]block.IBlock{overWire(t, sib)})
				switched <- err
			}()
			select {
			case err := <-switched:
				t.Fatalf("the switch did not wait for the pair (err %v)", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			require.NoError(t, <-switched)
			settleWrites(t, lc)
			require.True(t, lc.bc.HasAppliedBlock(sib.Hash(), at))
			require.True(t, lc.bc.HasAppliedBlock(pc.blks[at-2].Hash(), at-1))
			require.False(t, lc.bc.HasAppliedBlock(pc.blks[at-1].Hash(), at))
			require.Equal(t, wantRes, lc.result(sib.Hash()))
			require.Equal(t, wantRes.Root, lc.bc.qmdbRootComputer.Root())
			got := dumpTables(t, lc.db)
			for _, name := range []string{modules.Account, modules.Storage, modules.AccountChangeSet,
				modules.StorageChangeSet, qmdb.MetaTable} {
				require.Equal(t, want[name], got[name], "table %s", name)
			}
			require.NoError(t, lc.bc.Close())
			require.Equal(t, wantRes.Root, reopenLagChain(t, lc).bc.qmdbRootComputer.Root())
		})
	}
}

// TestLagWritePairChildFails: block 5 executed on the pair of 3 and 4 and
// then fails before its write. Its appends are peeled off the tree the pair
// left, and it imports again.
func TestLagWritePairChildFails(t *testing.T) {
	defer pairTestModes(t)()
	const blocks, first = 7, 3
	pc := buildPairChain(t, blocks, 2, 30)
	lc := newPairChain(t, pc)
	lc.bc.SetExecutedHook(func(_, _, _ types.Hash, _ uint64, _ []byte) {})
	lagPairDecideForTest = func(n uint64) bool { return n == first && waitOffer(lc, n) }
	held := lagPairStats.hooksHeld.Load()
	lagPairBeforeCommitForTest = func(uint64, uint64) error {
		for deadline := time.Now().Add(20 * time.Second); lagPairStats.hooksHeld.Load() == held && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		return nil
	}
	h := pc.blks[4].Hash()
	lagPipeFailWriteForTest.Store(&h)
	defer lagPipeFailWriteForTest.Store(nil)
	pc.queue(t, lc, 1, blocks)
	waitLagWritten(t, lc.bc, blocks)
	settleWrites(t, lc)
	require.Greater(t, lagPairStats.hooksHeld.Load(), held)
	require.Nil(t, lagPipeFailWriteForTest.Load(), "the injected failure never fired")
	for _, b := range pc.blks {
		require.Equal(t, pc.result[b.Hash()], lc.result(b.Hash()))
	}
	require.Equal(t, pc.result[pc.blks[blocks-1].Hash()].Root, lc.bc.qmdbRootComputer.Root())
}

// TestLagWritePairNeverWaits: a writer that finds no child in its hand-off,
// or one whose rows or frames are not ready, commits alone at once.
func TestLagWritePairNeverWaits(t *testing.T) {
	defer pairTestModes(t)()
	bc := &BlockChain{}
	j := &lagWriteJob{number: 7, done: make(chan struct{})}
	require.Nil(t, bc.lagPairTake(j, nil))
	closed := make(chan struct{})
	close(closed)
	for name, o := range map[string]*lagPairOffer{
		"other parent":  {first: &lagWriteJob{}},
		"prep running":  {first: j, prep: &stateWritePrep{done: make(chan struct{})}},
		"prep failed":   {first: j, prep: &stateWritePrep{done: closed, err: errLagWriteInjected}},
		"logs running":  {first: j, logs: &logsPrep{done: make(chan struct{})}},
		"frames flying": {first: j, frames: &framesWrite{done: make(chan struct{})}},
		"frames failed": {first: j, frames: &framesWrite{done: closed, err: errLagWriteInjected}},
	} {
		o.accept = make(chan struct{})
		bc.lagWrite.offer.Store(o)
		require.Nil(t, bc.lagPairTake(j, nil), name)
		require.False(t, chanClosed(o.accept), name)
	}
}

func TestLagWritePairRefusesProfile1AndChain94(t *testing.T) {
	cfg := func(id int64, profile uint64) *params.ChainConfig {
		return &params.ChainConfig{ChainID: big.NewInt(id), N42Profile: profile}
	}
	defer SetLagWritePairForTest(false)()
	require.NoError(t, checkPerfLagWritePair(cfg(94, 1)), "the default must not refuse")
	defer SetLagWritePairForTest(true)()
	require.Error(t, checkPerfLagWritePair(cfg(94, 0)))
	require.Error(t, checkPerfLagWritePair(cfg(5, 1)))
	require.NoError(t, checkPerfLagWritePair(cfg(9442, 0)))
	require.NoError(t, checkPerfLagWritePair(nil))
}
