// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/internal/frame/frametest"
	"github.com/n42blockchain/N42/internal/frame/store"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// k1MinerEngine is the lag build's test engine with a root step, a
// deterministic time like HotStuff's and a leader prediction.
type k1MinerEngine struct {
	lagTestEngine
	leads *atomic.Bool
}

func (e k1MinerEngine) ExpectsToLeadChildOf(*block.Header) bool { return e.leads.Load() }

func (e k1MinerEngine) Prepare(chain consensus.ChainHeaderReader, header block.IHeader) error {
	if err := e.lagTestEngine.Prepare(chain, header); err != nil {
		return err
	}
	h := header.(*block.Header)
	h.Time = 1 + 10*h.Number.Uint64()
	return nil
}

func (k1MinerEngine) Finalize(_ consensus.ChainHeaderReader, _ block.IHeader, ibs *state.IntraBlockState, _ []*transaction.Transaction, _ []block.IHeader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
	ibs.IntermediateRoot()
	return nil, nil, nil
}

type k1Miner struct {
	t     *testing.T
	w     *worker
	bc    *internal.BlockChain
	st    *store.Store
	fb    *frametest.Builder
	pool  *mnTStubTxsPool
	leads *atomic.Bool
	local *ecdsa.PrivateKey // funded; its transactions come from the pool
}

func newK1Miner(t *testing.T) *k1Miner {
	t.Helper()
	t.Cleanup(internal.SetFrameBlocksForTest(true))
	t.Cleanup(block.SetVoteOnAvailabilityForTest(true))
	t.Cleanup(block.SetDeferredDepthForTest(1, 0))
	t.Cleanup(block.SetK1PipelineForTest(true))
	t.Cleanup(commitment.SetQMDBStateReadModeForTest(commitment.QMDBReadOn))
	t.Cleanup(internal.SetLagPipelineForTest(true))
	t.Cleanup(internal.SetLagGateAppliedForTest(true))
	prev := block.DeferredExecutionTime
	t.Cleanup(func() { block.DeferredExecutionTime = prev })

	keys := frametest.Keys(t, 33, 61)
	leads := &atomic.Bool{}
	leads.Store(true)
	engine := k1MinerEngine{leads: leads}
	f := mnTNewChainFixtureWithEngine(t, engine, func(cfg *params.ChainConfig, alloc conf.GenesisAlloc) {
		cfg.ShanghaiBlock, cfg.CancunBlock = big.NewInt(0), big.NewInt(0)
		cfg.StateScheme = string(params.StateCommitmentPresetQMDB)
		cfg.DeferredExecutionTime = big.NewInt(1)
		for _, k := range keys[1:] {
			alloc[crypto.PubkeyToAddress(k.PublicKey)] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000"}
		}
	})
	rc := commitment.NewQMDBRootComputer()
	rtx, err := f.DB.BeginRo(context.Background())
	require.NoError(t, err)
	rc.SetCold(rtx)
	require.NoError(t, rc.LoadFrom(rtx))
	rtx.Rollback()
	rc.SetCold(nil)
	rc.EnableUndoRecording()
	f.Chain.SetQMDBRootComputer(rc)
	f.Chain.SetParallelEVM(true)
	m := &k1Miner{t: t, bc: f.Chain, st: store.NewWithKeep(64<<20, 16), pool: &mnTStubTxsPool{}, leads: leads,
		local: keys[32], fb: frametest.NewBuilder(keys[0], f.Config.ChainID, keys[1:32])}
	f.Chain.SetFrameStore(m.st)
	m.w = mnTBareWorker(t, f, m.pool)
	m.w.coinbase = f.Coinbase
	atomic.StoreInt32(&m.w.running, 1)
	m.w.attachDrafts()
	t.Cleanup(func() {
		// A live draft's run holds a read transaction.
		f.Chain.SetDraftHook(nil)
		m.w.drafts.mu.Lock()
		md := m.w.drafts.cur
		m.w.drafts.mu.Unlock()
		if md != nil {
			<-md.done
			f.Chain.DropDraftNotSealed(md.d)
		}
		require.Eventually(t, func() bool { _, _, _, open := f.Chain.LagPipelineStats(); return open == 0 }, 10*time.Second, time.Millisecond)
	})
	return m
}

func (m *k1Miner) frames(n int) []types.Hash {
	m.t.Helper()
	raws, hashes, _ := m.fb.Frames(m.t, n, 20)
	for i, raw := range raws {
		require.True(m.t, m.st.PutEntry(hashes[i], store.Entry{Raw: raw, Gas: 20 * 21000, Txs: 20}))
	}
	return hashes
}

// build runs the leader's build on parent once the gate is open.
func (m *k1Miner) build(parent types.Hash) *task {
	m.t.Helper()
	require.Eventually(m.t, func() bool {
		ready, _, err := m.bc.LagReady(parent)
		return err == nil && ready
	}, 20*time.Second, time.Millisecond, "the leader gate never opened")
	require.NoError(m.t, m.w.commitWork(nil, false, time.Now().Unix(), parent, false, time.Now()))
	select {
	case tk := <-m.w.taskCh:
		return tk
	default:
		m.t.Fatal("no task handed to the sealer")
		return nil
	}
}

// seal seals tk as HotStuff does (the extra data changes) and hands it on.
func (m *k1Miner) seal(tk *task, view byte) *block.Block {
	m.t.Helper()
	h := block.CopyHeader(tk.block.Header().(*block.Header))
	h.Extra = append([]byte("sealed"), view)
	h.ResetHashCache()
	b := tk.block.(*block.Block).WithSeal(h)
	m.w.mu.Lock()
	m.w.pendingTasks[m.w.engine.SealHash(b.Header())] = tk
	m.w.mu.Unlock()
	m.w.handleSealed(b)
	return b
}

// draft waits for the draft on parent.
func (m *k1Miner) draft(parent types.Hash) *minerDraft {
	m.t.Helper()
	var md *minerDraft
	require.Eventually(m.t, func() bool {
		m.w.drafts.mu.Lock()
		defer m.w.drafts.mu.Unlock()
		md = m.w.drafts.cur
		return md != nil && md.parent == parent
	}, 10*time.Second, time.Millisecond, "no draft was built")
	<-md.done
	return md
}

func (m *k1Miner) imported(n uint64) {
	m.t.Helper()
	require.Eventually(m.t, func() bool { _, last, _ := m.bc.LagStats(); return last >= n }, 20*time.Second, time.Millisecond)
}

func framesOf(b block.IBlock) []types.Hash { return b.Body().(*block.Body).FrameHashes }

// TestK1MinerSealsDrafts: each block after the first is drafted when its
// parent is queued, with the frames held by then (a frame that arrives later
// goes to the next block), and is sealed from the draft. Only the seal marks
// the frames in flight and stores the pool's local frame.
func TestK1MinerSealsDrafts(t *testing.T) {
	m := newK1Miner(t)
	m.w.SetLocalFrameSigner(frame.KeySigner(frametest.Keys(t, 1, 62)[0]))

	want := m.frames(2)
	tk := m.build(m.bc.CurrentBlock().Hash())
	require.Equal(t, want, framesOf(tk.block))
	require.Nil(t, tk.draft, "nothing is queued before the first block")
	var late []types.Hash
	const blocks = 6
	for n := uint64(2); n <= blocks; n++ {
		// Held when block n-1 is sealed.
		want = append(late, m.frames(2)...)
		if n == 4 {
			m.pool.pending = map[types.Address][]*transaction.Transaction{
				crypto.PubkeyToAddress(m.local.PublicKey): {m.poolTx(0)},
			}
		}
		seq, size := m.w.localFrames.seq.Load(), m.st.Len()
		b := m.seal(tk, byte(n))
		require.Equal(t, n-1, b.Number64().Uint64())
		md := m.draft(b.Hash())
		require.NotNil(t, md.d, "block %d has no draft", n)
		require.Equal(t, want, md.gw.hashes)
		in := m.bc.FramesInFlight()
		for _, h := range md.hashes {
			require.False(t, in(h), "a draft's frame is in flight")
		}
		require.Equal(t, seq, m.w.localFrames.seq.Load(), "a draft took a local sequence number")
		require.Equal(t, size, m.st.Len(), "a draft stored a frame")
		require.Equal(t, n == 4, len(md.locals) == 1)
		late = m.frames(1)

		tk = m.build(b.Hash())
		require.Equal(t, md.d, tk.draft)
		require.Equal(t, md.hashes, framesOf(tk.block))
		require.NotContains(t, framesOf(tk.block), late[0])
		in = m.bc.FramesInFlight()
		for _, h := range md.hashes {
			require.True(t, in(h) && m.st.Has(h), "a sealed frame must be in flight and stored")
		}
		require.Equal(t, seq+uint64(len(md.locals)), m.w.localFrames.seq.Load())
		m.pool.pending = nil
	}
	m.leads.Store(false)
	m.seal(tk, blocks+1)
	m.imported(blocks)
	s := m.bc.DraftStats()
	require.Equal(t, uint64(blocks-1), s.Bound, "%+v", s)
	require.Equal(t, uint64(blocks-1), s.Used, "%+v", s)
}

func (m *k1Miner) poolTx(nonce uint64) *transaction.Transaction {
	to := types.Address{0xab}
	tx, err := transaction.SignNewTx(m.local, transaction.LatestSignerForChainID(m.fb.ChainID), &transaction.DynamicFeeTx{
		ChainID: uint256.MustFromBig(m.fb.ChainID), Nonce: nonce, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(1e10),
		Gas: 21000, To: &to, Value: uint256.NewInt(1)})
	require.NoError(m.t, err)
	return tx
}

// secondBlock seals block 1, waits for its import, and drafts block 2 on it.
func (m *k1Miner) secondBlock() (*block.Block, *minerDraft, []types.Hash) {
	m.t.Helper()
	m.frames(2)
	b := m.seal(m.build(m.bc.CurrentBlock().Hash()), 1)
	m.draft(b.Hash())
	m.imported(1)
	hs := m.frames(3)
	m.w.buildDraft(b)
	md := m.draft(b.Hash())
	require.NotNil(m.t, md.d)
	return b, md, hs
}

// TestK1MinerDiscards: what makes the build drop the draft, and that the
// block it builds instead is the one it builds without drafts.
func TestK1MinerDiscards(t *testing.T) {
	t.Run("frameTaken", func(t *testing.T) {
		m := newK1Miner(t)
		b, md, hs := m.secondBlock()
		m.bc.MarkFramesInFlight(hs[:1], 2)
		tk := m.build(b.Hash())
		require.Nil(t, tk.draft)
		require.Equal(t, hs[1:], framesOf(tk.block))
		require.False(t, m.bc.DraftLive(md.d))
		require.Equal(t, map[string]uint64{"frames": 1}, m.bc.DraftStats().Dropped)
	})
	t.Run("frameGone", func(t *testing.T) {
		m := newK1Miner(t)
		b, _, hs := m.secondBlock()
		m.st.Remove(hs[2:])
		require.Equal(t, hs[:2], framesOf(m.build(b.Hash()).block))
		require.Equal(t, map[string]uint64{"frames": 1}, m.bc.DraftStats().Dropped)
	})
	t.Run("environment", func(t *testing.T) {
		m := newK1Miner(t)
		b, _, hs := m.secondBlock()
		m.w.coinbase = types.Address{0x77}
		tk := m.build(b.Hash())
		require.Nil(t, tk.draft)
		require.Equal(t, hs, framesOf(tk.block))
		require.Equal(t, map[string]uint64{"environment": 1}, m.bc.DraftStats().Dropped)
	})
	t.Run("sealedByAnotherBuild", func(t *testing.T) {
		m := newK1Miner(t)
		b, md, _ := m.secondBlock()
		tk := m.build(b.Hash())
		require.NotNil(t, tk.draft)
		// The task is lost (a view change); another block is sealed on the
		// parent.
		m.w.releaseLostFrames(tk.block, nil)
		tk.draft = nil
		m.seal(tk, 9)
		require.False(t, m.bc.DraftLive(md.d))
		m.imported(2)
		require.Zero(t, m.bc.DraftStats().Used)
	})
	t.Run("notLeading", func(t *testing.T) {
		m := newK1Miner(t)
		m.leads.Store(false)
		m.frames(2)
		b := m.seal(m.build(m.bc.CurrentBlock().Hash()), 1)
		m.imported(1)
		m.frames(2)
		m.w.buildDraft(b)
		require.Nil(t, m.w.takeDraft(b.Hash()))
		require.Zero(t, m.bc.DraftStats().Made)
	})
	t.Run("switchOff", func(t *testing.T) {
		m := newK1Miner(t)
		defer block.SetK1PipelineForTest(false)()
		w := &worker{chain: m.bc, engine: m.w.engine}
		w.attachDrafts()
		require.False(t, m.w.lagBuildEnabled(), "depth 1 without the switch builds as before")
		require.Nil(t, m.w.takeDraft(m.bc.CurrentBlock().Hash()))
	})
}
