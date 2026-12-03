// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/blspool"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// TestQMDBImportReclaimsDeadRowsThroughLiveTx is the node-level regression of
// the mxcut2 follower stall (block 53, 18,462 txs, 55.8 s in qflush). A
// follower's import executes on a read tx that evmRecord rolls back before
// the block write; the write's FlushTo then reclaimed dead entry rows with the
// QMDB tree's leaf store and cold reader still on that finished tx. Every read
// failed, each sealed twig was taken for blob-less, its rebuild from equally
// unreadable rows mismatched, and the twig's dead rows were held (and then
// orphaned) with a warning per dead slot.
//
// Here the node imports, through InsertChain, enough transfers to fresh
// accounts to seal and evict twigs created during the import, then a block
// paying every other one of them again, so slot deaths interleave across those
// evicted twigs. Every import must succeed and every dead row below the
// flushed cursor must be gone from the entry log.
func TestQMDBImportReclaimsDeadRowsThroughLiveTx(t *testing.T) {
	if testing.Short() {
		t.Skip("imports ~7,000 transfers")
	}
	saved := block.UseEthereumTxRoot
	t.Cleanup(func() { block.UseEthereumTxRoot = saved })
	modules.N42Init()
	prevCfg := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	g := cupGenesis(t)
	cfg := g.Config
	db := openP1DB(t, cupScratch(t, "follower"))
	var genesis *block.Block
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		var err error
		if genesis, _, err = (&GenesisBlock{GenesisConfig: g}).Write(tx); err != nil {
			return err
		}
		return rawdb.WriteChainConfig(tx, genesis.Hash(), cfg)
	}); err != nil {
		t.Fatal(err)
	}
	hs := hotstuff.New(cfg.HotStuff, cfg)
	cp := cfg.HotStuff.CommitteePool
	seed, err := hexutil.Decode(cp.SeedHex)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := blspool.NewSimulatedPool(blspool.PoolConfig{Seed: [32]byte(seed), PoolSize: cp.PoolSize, CommitteeSize: cp.CommitteeSize, RampBlocks: cp.RampBlocks})
	if err != nil {
		t.Fatal(err)
	}
	hs.SetCommitteeEvidence(pool, nil)
	hs.SetRewardFunc(func(*params.ChainConfig, *state.IntraBlockState, *block.Header, consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
		return nil, nil, nil
	})
	key, _ := v3Key(t)
	b := &p1Builder{t: t, cfg: cfg, hs: hs, pool: pool, sks: v1SecretKeys(t),
		identity: hotstuff.H2V4ChainIdentity{ChainID: cfg.ChainID.Uint64(), GenesisHash: genesis.Hash()},
		key:      key, signer: transaction.LatestSignerForChainID(cfg.ChainID)}
	node := startP1Node(t, db, genesis, cfg, hs)

	chainID, _ := uint256.FromBig(cfg.ChainID)
	transfer := func(to types.Address) *transaction.Transaction {
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: chainID, Nonce: b.nonce, GasTipCap: uint256.NewInt(v3TipCap), GasFeeCap: uint256.NewInt(v3FeeCap),
			// Creating an account costs state gas (EIP-8037): ~184k here.
			Gas: 400_000, To: &to, Value: uint256.NewInt(1),
		}), b.signer, b.key)
		if err != nil {
			t.Fatal(err)
		}
		b.nonce++
		return tx
	}
	recipient := func(i int) types.Address {
		var a types.Address
		a[0], a[1] = 0xd5, 0x7e
		binary.BigEndian.PutUint32(a[16:], uint32(i))
		return a
	}

	parent := genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	var blocks []*block.Block
	importBlock := func(txs []*transaction.Transaction) {
		blk := b.child(parent, carried, txs)
		carried = node.insert(t, blk)
		if len(blocks) > 0 {
			if err := node.bc.CommitToCanonical(blocks[len(blocks)-1].Hash()); err != nil {
				t.Fatalf("commit %d: %v", len(blocks), err)
			}
		}
		blocks = append(blocks, blk)
		parent = blk.Header().(*block.Header)
	}

	// Fresh accounts: about two and a half twigs of new slots, flushed and
	// evicted block by block.
	const fresh, perBlock = 5000, 1000
	for start := 0; start < fresh; start += perBlock {
		txs := make([]*transaction.Transaction, 0, perBlock)
		for i := start; i < start+perBlock; i++ {
			txs = append(txs, transfer(recipient(i)))
		}
		importBlock(txs)
	}
	tree := node.bc.qmdbRootComputer.Tree()
	if tree.NumTwigs() < 3 || tree.ResidentTwigLeaves() >= tree.NumTwigs() {
		t.Fatalf("precondition: %d twigs, %d resident -- no evicted sealed twigs", tree.NumTwigs(), tree.ResidentTwigLeaves())
	}
	// Pay every other fresh account again: their slots die, interleaved (by
	// key hash) across the evicted twigs that hold them.
	txs := make([]*transaction.Transaction, 0, fresh/2)
	for i := 0; i < fresh; i += 2 {
		txs = append(txs, transfer(recipient(i)))
	}
	importBlock(txs)

	requireDeadRowsReclaimed(t, node, "serial")

	// The same blocks through the range catch-up pipeline. Its flush is
	// captured on the importing goroutine (seal) after the previous batch's
	// write committed; the last batch is sealed by drain, after the last
	// import's read tx ended. The capture must read through a tx that is
	// live and sees the batch just joined.
	pipe := cupOpen(t, cupScratch(t, "pipe"), &cupChain{cfg: cfg, genesis: genesis, hs: hs, blocks: blocks})
	pipe.bc.SetCatchUpPipeline(true)
	pipe.bc.SetCatchUpPipelineBatch(5) // block 6 (the deaths) goes out through drain, after the last import's tx ended
	if done, err := cupPipe(t, pipe, &cupChain{blocks: blocks}, 0, len(blocks), len(blocks), nil); err != nil || done != len(blocks) {
		t.Fatalf("pipelined import: %d of %d, %v", done, len(blocks), err)
	}
	if got, want := pipe.bc.qmdbRootComputer.Root(), node.bc.qmdbRootComputer.Root(); got != want {
		t.Fatalf("pipelined live root %x, serial %x", got, want)
	}
	requireDeadRowsReclaimed(t, pipe, "pipelined")
}

// requireDeadRowsReclaimed checks that the node's dead slots span at least two
// import-sealed twigs and that none of their entry rows is left on disk.
func requireDeadRowsReclaimed(t *testing.T, node *p1Node, mode string) {
	t.Helper()
	db := node.db
	tree := node.bc.qmdbRootComputer.Tree()
	deadByTwig := map[uint64]int{}
	held := 0
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		for s := uint64(0); s < tree.NextSlot(); s++ {
			active, ok := tree.SlotActive(s)
			if !ok || active {
				continue
			}
			deadByTwig[s/qmdb.TwigSize]++
			var k [8]byte
			binary.BigEndian.PutUint64(k[:], s)
			v, err := tx.GetOne(qmdb.EntryTable, k[:])
			if err != nil {
				return err
			}
			if len(v) != 0 {
				held++
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	twigsWithDeaths := 0
	for id, n := range deadByTwig {
		if id >= 1 && n >= 100 {
			twigsWithDeaths++
		}
	}
	if twigsWithDeaths < 2 {
		t.Fatalf("%s precondition: dead slots per twig %v -- want deaths across at least two import-sealed twigs", mode, deadByTwig)
	}
	if held != 0 {
		t.Fatalf("%s: %d dead entry rows still on disk after the import (dead per twig %v): the flush's reclaim did not read through a live tx", mode, held, deadByTwig)
	}
}
