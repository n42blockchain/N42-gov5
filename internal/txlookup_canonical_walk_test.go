// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/blspool"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// TestCommitToCanonicalIndexesWalkedAncestors: a node imports block N and
// dies before N's own canonical commit (which the notice of N+1 runs: it
// commits N, the target of N+1's header QC). After the restart the next
// commit targets N+1 and its walk makes N canonical: N's transactions must
// get their TxLookup rows in that commit, or eth_getTransactionByHash and
// the receipt lookup never find them.
func TestCommitToCanonicalIndexesWalkedAncestors(t *testing.T) {
	c := tlwBuildChain(t, 8)
	n := tlwOpen(t, filepath.Join(t.TempDir(), "n"), c)
	// The skipped commit: the first block after 2 that carries transactions.
	skip := -1
	for i := 2; i < len(c.blocks)-1; i++ {
		if len(c.blocks[i].Transactions()) > 0 {
			skip = i
			break
		}
	}
	if skip < 0 {
		t.Fatal("no block with transactions to skip")
	}
	for i, b := range c.blocks {
		if _, err := n.bc.InsertChain([]block.IBlock{b}); err != nil {
			t.Fatalf("insert %d: %v", i+1, err)
		}
		// The notice of block i commits block i-1; the crash window drops
		// the commit of block skip (the notice of block skip+1).
		if i > 0 && i-1 != skip {
			if err := n.bc.CommitToCanonical(c.blocks[i-1].Hash()); err != nil {
				t.Fatalf("commit %d: %v", i, err)
			}
		}
	}
	if err := n.db.View(context.Background(), func(tx kv.Tx) error {
		for i, b := range c.blocks[:len(c.blocks)-1] {
			num := b.Number64().Uint64()
			if h, _ := rawdb.ReadCanonicalHash(tx, num); h != b.Hash() {
				t.Fatalf("block %d not canonical", num)
			}
			for _, txn := range b.Transactions() {
				got, err := rawdb.ReadTxLookupEntry(tx, txn.Hash())
				if err != nil || got == nil || *got != num {
					t.Fatalf("block %d (index %d, commit skipped: %v): transaction %x not indexed (%v, %v)",
						num, i, i == skip, txn.Hash(), got, err)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type tlwChain struct {
	cfg     *params.ChainConfig
	genesis *block.Block
	hs      *hotstuff.HotStuff
	blocks  []*block.Block
	results []rawdb.ExecutedResult
}

func tlwGenesis(t *testing.T) *conf.Genesis {
	t.Helper()
	g := new(conf.Genesis)
	if err := json.Unmarshal(v1GenesisJSON(t), g); err != nil {
		t.Fatal(err)
	}
	_, sender := v3Key(t)
	g.Alloc[sender] = conf.GenesisAccount{Balance: v3SenderBalanceWei}
	return g
}

// tlwOpen opens dir as a profile-1 node: the genesis is written on first use.
func tlwOpen(t *testing.T, dir string, c *tlwChain) *p1Node {
	t.Helper()
	db := openP1DB(t, dir)
	var stored types.Hash
	_ = db.View(context.Background(), func(tx kv.Tx) error {
		stored, _ = rawdb.ReadCanonicalHash(tx, 0)
		return nil
	})
	if stored == (types.Hash{}) {
		g := tlwGenesis(t)
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			gb, _, err := (&GenesisBlock{GenesisConfig: g}).Write(tx)
			if err != nil {
				return err
			}
			if c != nil && gb.Hash() != c.genesis.Hash() {
				return fmt.Errorf("genesis %x differs from the chain's %x", gb.Hash(), c.genesis.Hash())
			}
			return rawdb.WriteChainConfig(tx, gb.Hash(), g.Config)
		}); err != nil {
			t.Fatal(err)
		}
	}
	return startP1Node(t, db, c.genesis, c.cfg, c.hs)
}

// tlwBuildChain builds n blocks: contract storage written, overwritten and
// cleared (a block reading the slot its parent wrote), new accounts, a
// contract that self-destructs in its creation, empty blocks, and the
// profile-1 system calls every block makes on empty system accounts.
func tlwBuildChain(t *testing.T, n int) *tlwChain {
	t.Helper()
	saved := block.UseEthereumTxRoot
	t.Cleanup(func() { block.UseEthereumTxRoot = saved })
	modules.N42Init()
	prevCfg := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	g := tlwGenesis(t)
	cfg := g.Config
	var genesis *block.Block
	srcDB := openP1DB(t, filepath.Join(t.TempDir(), "src"))
	if err := srcDB.Update(context.Background(), func(tx kv.RwTx) error {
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
	key, sender := v3Key(t)
	b := &p1Builder{t: t, cfg: cfg, hs: hs, pool: pool, sks: v1SecretKeys(t),
		identity: hotstuff.H2V4ChainIdentity{ChainID: cfg.ChainID.Uint64(), GenesisHash: genesis.Hash()},
		key:      key, signer: transaction.LatestSignerForChainID(cfg.ChainID)}
	c := &tlwChain{cfg: cfg, genesis: genesis, hs: hs}
	src := startP1Node(t, srcDB, genesis, cfg, hs)

	contract := crypto.CreateAddress(sender, 0)
	fresh := func(i int) *types.Address { a := types.Address{0xcc, byte(i), byte(i >> 8)}; return &a }
	parent := genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	for i := 0; i < n; i++ {
		var txs []*transaction.Transaction
		slot := uint64(i % 7)
		switch {
		case i == 0:
			txs = append(txs, b.sign(nil, 0, v3StoreInitcode))
		case i%5 == 1:
			txs = append(txs, b.sign(&contract, 0, storeCall(slot, uint64(i))), b.sign(fresh(i), 7, nil))
		case i%5 == 2:
			// Overwrites the slot the parent wrote, then clears another.
			txs = append(txs, b.sign(&contract, 0, storeCall(uint64((i-1)%7), uint64(i)*3)), b.sign(&contract, 0, storeCall(slot, 0)))
		case i%5 == 3:
			// CALLER SELFDESTRUCT in the initcode: created and destroyed
			// in one transaction.
			txs = append(txs, b.sign(nil, 1, []byte{0x33, 0xff}), b.sign(fresh(i-2), 1, nil))
		case i%5 == 4:
			// empty block
		default:
			txs = append(txs, b.sign(fresh(i), 2, nil), b.sign(&contract, 0, storeCall(slot, 9)))
		}
		blk := b.child(parent, carried, txs)
		c.blocks = append(c.blocks, blk)
		parent = blk.Header().(*block.Header)
		carried = src.insert(t, blk)
		c.results = append(c.results, carried)
		if i > 0 {
			if err := src.bc.CommitToCanonical(c.blocks[i-1].Hash()); err != nil {
				t.Fatalf("source commit %d: %v", i, err)
			}
		}
	}
	return c
}

// tlwSerial imports blocks[from:] one at a time through InsertChain and runs
// the header-QC commit after each, as the serial catch-up loop and
// NotifyBlockImported do.
func tlwSerial(t *testing.T, n *p1Node, c *tlwChain, from int) {
	t.Helper()
	for i := from; i < len(c.blocks); i++ {
		if _, err := n.bc.InsertChain([]block.IBlock{c.blocks[i]}); err != nil {
			t.Fatalf("serial insert %d: %v", i+1, err)
		}
		if i > 0 {
			if err := n.bc.CommitToCanonical(c.blocks[i-1].Hash()); err != nil {
				t.Fatalf("serial commit %d: %v", i, err)
			}
		}
	}
}

// tlwRecorder is a TxIndexer that records every Add.
type tlwRecorder struct {
	nums   []uint64
	hashes map[uint64][]types.Hash
}

func (r *tlwRecorder) Add(number uint64, hashes []types.Hash) {
	r.nums = append(r.nums, number)
	if r.hashes == nil {
		r.hashes = make(map[uint64][]types.Hash)
	}
	r.hashes[number] = append([]types.Hash(nil), hashes...)
}

// tlwFirstWithTxs returns the first block index >= from that carries
// transactions, or -1.
func tlwFirstWithTxs(c *tlwChain, from, below int) int {
	for i := from; i < below; i++ {
		if len(c.blocks[i].Transactions()) > 0 {
			return i
		}
	}
	return -1
}

// TestCommitToCanonicalTailIndexerGetsWalkedAncestors: the same crash window
// as TestCommitToCanonicalIndexesWalkedAncestors, with the tail tier
// attached. The indexer must receive every block the walk made canonical, in
// ascending order and once each: a skipped height is a gap, which resets the
// tail and drops every unsealed block it held. A repeated commit of the head
// must not add it again.
func TestCommitToCanonicalTailIndexerGetsWalkedAncestors(t *testing.T) {
	c := tlwBuildChain(t, 8)
	n := tlwOpen(t, filepath.Join(t.TempDir(), "n"), c)
	rec := &tlwRecorder{}
	n.bc.SetTxIndexer(rec)
	skip := tlwFirstWithTxs(c, 2, len(c.blocks)-1)
	if skip < 0 {
		t.Fatal("no block with transactions to skip")
	}
	for i, b := range c.blocks {
		if _, err := n.bc.InsertChain([]block.IBlock{b}); err != nil {
			t.Fatalf("insert %d: %v", i+1, err)
		}
		if i > 0 && i-1 != skip {
			if err := n.bc.CommitToCanonical(c.blocks[i-1].Hash()); err != nil {
				t.Fatalf("commit %d: %v", i, err)
			}
		}
	}
	head := c.blocks[len(c.blocks)-2]
	if err := n.bc.CommitToCanonical(head.Hash()); err != nil {
		t.Fatalf("repeated commit: %v", err)
	}
	want := len(c.blocks) - 1
	if len(rec.nums) != want {
		t.Fatalf("indexer got %d adds %v, want %d (one per committed block)", len(rec.nums), rec.nums, want)
	}
	for i, num := range rec.nums {
		b := c.blocks[i]
		if num != b.Number64().Uint64() {
			t.Fatalf("add %d is block %d, want %d (adds %v)", i, num, b.Number64().Uint64(), rec.nums)
		}
		txs := b.Transactions()
		if len(rec.hashes[num]) != len(txs) {
			t.Fatalf("block %d: indexer got %d hashes, want %d", num, len(rec.hashes[num]), len(txs))
		}
		for j, txn := range txs {
			if rec.hashes[num][j] != txn.Hash() {
				t.Fatalf("block %d tx %d: hash mismatch", num, j)
			}
		}
	}
}

// TestCommitToCanonicalWalkRemovesDisplacedRows: a canonical row at a height
// names a block that is not on the committed lineage (a legacy import-time
// writer stamped it, with its TxLookup rows). The next commit's walk replaces
// it; the displaced block's rows must not keep pointing at that height, while
// a transaction both blocks carry must resolve to the new block.
func TestCommitToCanonicalWalkRemovesDisplacedRows(t *testing.T) {
	c := tlwBuildChain(t, 8)
	n := tlwOpen(t, filepath.Join(t.TempDir(), "n"), c)
	// blocks[0] committed; blocks[1] is displaced-then-walked; blocks[2] is
	// committed; later carries a transaction the stale block took.
	mid, top := c.blocks[1], c.blocks[2]
	later := c.blocks[tlwFirstWithTxs(c, 3, len(c.blocks))]
	if len(mid.Transactions()) == 0 || len(later.Transactions()) == 0 {
		t.Fatal("chain shape changed: need transactions in blocks 1 and later")
	}
	for i, b := range c.blocks {
		if _, err := n.bc.InsertChain([]block.IBlock{b}); err != nil {
			t.Fatalf("insert %d: %v", i+1, err)
		}
		if i == 1 {
			if err := n.bc.CommitToCanonical(c.blocks[0].Hash()); err != nil {
				t.Fatal(err)
			}
		}
	}
	num := mid.Number64().Uint64()
	shared := mid.Transactions()[0]
	moved := later.Transactions()[0]
	staleHdr := *mid.Header().(*block.Header)
	staleHdr.Extra = append(append([]byte(nil), staleHdr.Extra...), 0x5a)
	stale := block.NewBlockFromStorage(staleHdr.Hash(), &staleHdr, &block.Body{Txs: []*transaction.Transaction{shared, moved}})
	if err := n.db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := rawdb.WriteBlock(tx, stale); err != nil {
			return err
		}
		if err := rawdb.WriteCanonicalHash(tx, stale.Hash(), num); err != nil {
			return err
		}
		rawdb.WriteTxLookupEntries(tx, stale)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := n.bc.CommitToCanonical(top.Hash()); err != nil {
		t.Fatalf("commit over the stale row: %v", err)
	}
	if err := n.db.View(context.Background(), func(tx kv.Tx) error {
		if h, _ := rawdb.ReadCanonicalHash(tx, num); h != mid.Hash() {
			t.Fatalf("height %d canonical %x, want the committed lineage's %x", num, h, mid.Hash())
		}
		if v, _ := tx.GetOne(modules.TxLookup, moved.Hash().Bytes()); len(v) != 0 {
			t.Fatalf("displaced block's transaction %x still has a row (%x)", moved.Hash(), v)
		}
		for _, b := range []*block.Block{mid, top} {
			bn := b.Number64().Uint64()
			for _, txn := range b.Transactions() {
				got, err := rawdb.ReadTxLookupEntry(tx, txn.Hash())
				if err != nil || got == nil || *got != bn {
					t.Fatalf("block %d transaction %x: row %v %v", bn, txn.Hash(), got, err)
				}
			}
		}
		if got, _ := rawdb.ReadTxLookupEntry(tx, shared.Hash()); got == nil || *got != num {
			t.Fatalf("shared transaction lost its row: %v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRepairTxLookupHealsCrashDatadir: a datadir left by the pre-fix commit
// path, where the walk made the crash-skipped block canonical without its
// TxLookup rows. The startup repair fills them, and a second run fills none.
func TestRepairTxLookupHealsCrashDatadir(t *testing.T) {
	c := tlwBuildChain(t, 8)
	n := tlwOpen(t, filepath.Join(t.TempDir(), "n"), c)
	skip := tlwFirstWithTxs(c, 2, len(c.blocks)-1)
	for i, b := range c.blocks {
		if _, err := n.bc.InsertChain([]block.IBlock{b}); err != nil {
			t.Fatalf("insert %d: %v", i+1, err)
		}
		if i > 0 && i-1 != skip {
			if err := n.bc.CommitToCanonical(c.blocks[i-1].Hash()); err != nil {
				t.Fatalf("commit %d: %v", i, err)
			}
		}
	}
	// The pre-fix walk wrote no rows for the skipped block: remove the ones
	// the fixed walk wrote, leaving the table exactly as the old code did.
	lost := c.blocks[skip]
	num := lost.Number64().Uint64()
	ctx := context.Background()
	if err := n.db.Update(ctx, func(tx kv.RwTx) error {
		for _, txn := range lost.Transactions() {
			if err := rawdb.DeleteTxLookupEntry(tx, txn.Hash()); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	head := c.blocks[len(c.blocks)-2].Number64().Uint64()
	st, err := rawdb.RepairTxLookup(ctx, n.db, 1, head)
	if err != nil {
		t.Fatal(err)
	}
	if st.FilledBlocks != 1 || st.FilledEntries != uint64(len(lost.Transactions())) {
		t.Fatalf("repair %+v, want block %d's %d entries", st, num, len(lost.Transactions()))
	}
	if err := n.db.View(ctx, func(tx kv.Tx) error {
		for _, txn := range lost.Transactions() {
			found, _, bn, _, err := rawdb.ReadTransactionByHash(tx, txn.Hash())
			if err != nil || found == nil || bn != num {
				t.Fatalf("transaction %x of block %d not found after repair: %v", txn.Hash(), num, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st, err = rawdb.RepairTxLookup(ctx, n.db, 1, head); err != nil || st.FilledEntries != 0 || st.FilledBlocks != 0 {
		t.Fatalf("second run: %+v %v, want nothing filled", st, err)
	}
}
