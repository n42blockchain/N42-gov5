// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/roaring64"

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
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"

	"github.com/holiman/uint256"
)

// cupChain is a profile-1 (QMDB, deferred execution at depth 1) chain built
// and executed by a source node through the serial InsertChain: blocks[i] is
// block i+1, results[i] its executed result, and block i+1 carries the
// commit QC of block i.
type cupChain struct {
	cfg     *params.ChainConfig
	genesis *block.Block
	hs      *hotstuff.HotStuff
	blocks  []*block.Block
	results []rawdb.ExecutedResult
	b       *p1Builder
}

func cupGenesis(t *testing.T) *conf.Genesis {
	t.Helper()
	g := new(conf.Genesis)
	if err := json.Unmarshal(v1GenesisJSON(t), g); err != nil {
		t.Fatal(err)
	}
	_, sender := v3Key(t)
	g.Alloc[sender] = conf.GenesisAccount{Balance: v3SenderBalanceWei}
	return g
}

// cupOpen opens dir as a profile-1 node: the genesis is written on first use.
func cupOpen(t *testing.T, dir string, c *cupChain) *p1Node {
	t.Helper()
	db := openP1DB(t, dir)
	var stored types.Hash
	_ = db.View(context.Background(), func(tx kv.Tx) error {
		stored, _ = rawdb.ReadCanonicalHash(tx, 0)
		return nil
	})
	if stored == (types.Hash{}) {
		g := cupGenesis(t)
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

// cupHashDepths are the ancestors the probe contract asks for: the parent, the
// grandparent, and older ones that are unwritten in a batch or already stored.
var cupHashDepths = []uint16{1, 2, 3, 4, 5, 9}

// hashProbeInitcode deploys a contract that stores BLOCKHASH(NUMBER-k) in slot
// k for each depth k.
func hashProbeInitcode(depths []uint16) []byte {
	var run []byte
	for _, k := range depths {
		hi, lo := byte(k>>8), byte(k)
		// PUSH2 k NUMBER SUB BLOCKHASH PUSH2 k SSTORE
		run = append(run, 0x61, hi, lo, 0x43, 0x03, 0x40, 0x61, hi, lo, 0x55)
	}
	run = append(run, 0x00)
	n := byte(len(run))
	// CODECOPY(0, 12, n) RETURN(0, n)
	return append([]byte{0x60, n, 0x60, 12, 0x60, 0, 0x39, 0x60, n, 0x60, 0, 0xf3}, run...)
}

// recreateFactoryInit deploys a factory: CREATE2(CALLVALUE, calldata,
// salt NUMBER/5), so two blocks of one group of five create at one address.
var recreateFactoryInit = []byte{
	0x60, 18, 0x60, 12, 0x60, 0, 0x39, 0x60, 18, 0x60, 0, 0xf3, // CODECOPY(0, 12, 18) RETURN(0, 18)
	0x36, 0x60, 0, 0x60, 0, 0x37, // CALLDATACOPY(0, 0, CALLDATASIZE)
	0x60, 5, 0x43, 0x04, 0x36, 0x60, 0, 0x34, 0xf5, // CREATE2(CALLVALUE, 0, CALLDATASIZE, NUMBER/5)
	0x50, 0x00, // POP STOP
}

// recreateInit stores 0x11 in slot 1 and self-destructs when it is created
// without value; with value it stores 0x22 in slot 2 and stays.
var recreateInit = []byte{
	0x34, 0x60, 0x0c, 0x57, // JUMPI(12, CALLVALUE)
	0x60, 0x11, 0x60, 1, 0x55, // SSTORE(1, 0x11)
	0x60, 0, 0xff, // SELFDESTRUCT(0)
	0x5b,                      // 12: JUMPDEST
	0x60, 0x22, 0x60, 2, 0x55, // SSTORE(2, 0x22)
	0x60, 1, 0x60, 0, 0xf3, // RETURN(0, 1)
}

// requireRecreated checks the contract that blocks[i-1] created and destroyed
// and blocks[i], the newest block, created again.
func requireRecreated(t *testing.T, n *p1Node, factory types.Address, i int) {
	t.Helper()
	salt := types.Hash{31: byte((i + 1) / 5)}
	a := crypto.CreateAddress2(factory, salt, crypto.Keccak256(recreateInit))
	if err := n.db.View(context.Background(), func(tx kv.Tx) error {
		rc := commitment.NewQMDBRootComputer()
		rc.SetCold(tx)
		if err := rc.LoadFrom(tx); err != nil {
			return err
		}
		for slot, want := range map[byte]uint64{1: 0, 2: 0x22} {
			key := types.Hash{31: slot}
			v, err := tx.GetOne(modules.Storage, append(a.Bytes(), key.Bytes()...))
			if err != nil {
				return err
			}
			plain := new(uint256.Int).SetBytes(v).Uint64()
			v, _ = rc.Tree().Get(qmdb.Hash(commitment.StorageKeyHash(a, key)))
			leaf := new(uint256.Int).SetBytes(v).Uint64()
			if plain != want || leaf != want {
				return fmt.Errorf("slot %d is %#x in the state and %#x in the tree, want %#x", slot, plain, leaf, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("block %d, contract created again: %v", i+1, err)
	}
}

// buildCupChain builds n blocks: contract storage written, overwritten and
// cleared (a block reading the slot its parent wrote), new accounts, a
// contract that self-destructs in its creation, one that does and is created
// again at its address by the next block, a contract that stores the hashes of recent ancestors, empty blocks, and the
// profile-1 system calls every block makes on empty system accounts.
func buildCupChain(t *testing.T, n int) *cupChain {
	t.Helper()
	saved := block.UseEthereumTxRoot
	t.Cleanup(func() { block.UseEthereumTxRoot = saved })
	modules.N42Init()
	prevCfg := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	g := cupGenesis(t)
	cfg := g.Config
	var genesis *block.Block
	srcDB := openP1DB(t, cupScratch(t, "src"))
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
	c := &cupChain{cfg: cfg, genesis: genesis, hs: hs, b: b}
	src := startP1Node(t, srcDB, genesis, cfg, hs)

	contract := crypto.CreateAddress(sender, 0)
	hashes := crypto.CreateAddress(sender, 1)
	factory := crypto.CreateAddress(sender, 2)
	fresh := func(i int) *types.Address { a := types.Address{0xcc, byte(i), byte(i >> 8)}; return &a }
	parent := genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	for i := 0; i < n; i++ {
		var txs []*transaction.Transaction
		slot := uint64(i % 7)
		switch {
		case i == 0:
			txs = append(txs, b.sign(nil, 0, v3StoreInitcode), b.sign(nil, 0, hashProbeInitcode(cupHashDepths)), b.sign(nil, 0, recreateFactoryInit))
		case i%5 == 1:
			txs = append(txs, b.sign(&contract, 0, storeCall(slot, uint64(i))), b.sign(fresh(i), 7, nil), b.sign(&factory, 0, recreateInit))
		case i%5 == 2:
			// Overwrites the slot the parent wrote, then clears another.
			txs = append(txs, b.sign(&contract, 0, storeCall(uint64((i-1)%7), uint64(i)*3)), b.sign(&contract, 0, storeCall(slot, 0)), b.sign(&factory, 1, recreateInit))
		case i%5 == 3:
			// CALLER SELFDESTRUCT in the initcode: created and destroyed
			// in one transaction.
			txs = append(txs, b.sign(nil, 1, []byte{0x33, 0xff}), b.sign(fresh(i-2), 1, nil))
		case i%5 == 4:
			// empty block
		default:
			txs = append(txs, b.sign(fresh(i), 2, nil), b.sign(&contract, 0, storeCall(slot, 9)))
		}
		if i > 0 && i%5 != 4 {
			txs = append(txs, b.sign(&hashes, 0, nil))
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
		if i > 0 && i%5 != 4 {
			requireAncestorHashes(t, src.db, c.genesis, c.blocks, hashes, i, cupHashDepths)
		}
		if i%5 == 2 {
			requireRecreated(t, src, factory, i)
		}
	}
	return c
}

// requireAncestorHashes checks what the probe stored in blocks[i], the newest
// block of db (blocks[0] is block 1).
func requireAncestorHashes(t *testing.T, db kv.RwDB, genesis *block.Block, blocks []*block.Block, probe types.Address, i int, depths []uint16) {
	t.Helper()
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		r := state.NewPlainStateReader(tx)
		for _, k := range depths {
			var want types.Hash
			switch a := i - int(k); {
			case k > 256:
			case a >= 0:
				want = blocks[a].Hash()
			case a == -1:
				want = genesis.Hash()
			}
			slot := types.Hash{30: byte(k >> 8), 31: byte(k)}
			got, err := r.ReadAccountStorage(probe, &slot)
			if err != nil {
				return err
			}
			if types.BytesToHash(got) != want {
				return fmt.Errorf("block %d: BLOCKHASH(N-%d) stored %x, want %x", i+1, k, got, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// cupSerial imports blocks[from:] one at a time through InsertChain and runs
// the header-QC commit after each, as the serial catch-up loop and
// NotifyBlockImported do.
func cupSerial(t *testing.T, n *p1Node, c *cupChain, from int) {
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

// cupNotice is one onDurable call as the test's notifier saw it.
type cupNotice struct {
	index   int    // in c.blocks
	applied uint64 // the store's applied marker when the notice was queued
}

// cupPipe imports blocks[from:to] through InsertChainCatchUpPipelined in
// calls of at most chunk blocks, delivering each durable notice on its own
// goroutine (the header-QC commit of the parent), as the sync layer does,
// and draining the notices before the next call.
func cupPipe(t *testing.T, n *p1Node, c *cupChain, from, to, chunk int, notices *[]cupNotice) (int, error) {
	t.Helper()
	done := from
	for start := from; start < to; {
		end := start + chunk
		if end > to {
			end = to
		}
		seg := make([]block.IBlock, 0, end-start)
		for _, b := range c.blocks[start:end] {
			seg = append(seg, b)
		}
		ch := make(chan int, len(seg))
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for g := range ch {
				if cupCoalesce && len(ch) > 0 {
					continue // 2c: the newest queued notice canonicalizes the run
				}
				if g > 0 {
					if err := n.bc.CommitToCanonical(c.blocks[g-1].Hash()); err != nil {
						t.Errorf("pipelined commit %d: %v", g, err)
					}
				}
			}
		}()
		k, err := n.bc.InsertChainCatchUpPipelined(seg, false, func(i int) {
			g := start + i
			var applied uint64
			_ = n.db.View(context.Background(), func(tx kv.Tx) error {
				applied, _, _, _ = rawdb.ReadQMDBApplied(tx)
				return nil
			})
			if notices != nil {
				*notices = append(*notices, cupNotice{index: g, applied: applied})
			}
			ch <- g
		})
		close(ch)
		wg.Wait()
		done = start + k
		if err != nil {
			return done, err
		}
		start = end
	}
	return done, nil
}

// cupCoalesce makes cupPipe's notifier canonicalize only through the newest
// of the notices queued together (2c), as the sync layer does with
// --sync.catchup-coalesce-commit.
var cupCoalesce bool

// cupDump returns every row of every chaindata table.
func cupDump(t *testing.T, db kv.RwDB) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		for table := range kv.ChaindataTablesCfg {
			var rows []string
			if err := tx.ForEach(table, nil, func(k, v []byte) error {
				rows = append(rows, fmt.Sprintf("%x=%x", k, v))
				return nil
			}); err != nil {
				continue // table not created in this database
			}
			if len(rows) > 0 {
				out[table] = rows
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// sameHistoryRow reports whether two history index rows ("key=value" in hex)
// have the same key and the same block numbers. The writer of one block and the
// backfill can encode one bitmap as an array and as runs.
func sameHistoryRow(t *testing.T, a, b string) bool {
	t.Helper()
	ka, va, _ := strings.Cut(a, "=")
	kb, vb, _ := strings.Cut(b, "=")
	decode := func(v string) *roaring64.Bitmap {
		m := roaring64.New()
		if _, err := m.FromUnsafeBytes(types.Hex2Bytes(v)); err != nil {
			t.Fatalf("history row %s: %v", a, err)
		}
		return m
	}
	return ka == kb && decode(va).Equals(decode(vb))
}

// Two encodings of the same numbers are equal; a missing number, another number
// or another key is not.
func TestSameHistoryRow(t *testing.T) {
	row := func(key string, runs bool, numbers ...uint64) string {
		m := roaring64.BitmapOf(numbers...)
		if runs {
			m.RunOptimize()
		}
		v, err := m.ToBytes()
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s=%x", key, v)
	}
	array := row("aa", false, 3, 4, 5, 6, 7, 8, 9)
	runs := row("aa", true, 3, 4, 5, 6, 7, 8, 9)
	if array == runs {
		t.Fatal("the two encodings do not differ")
	}
	for _, c := range []struct {
		name, a, b string
		same       bool
	}{
		{"two encodings", array, runs, true},
		{"last missing", array, row("aa", true, 3, 4, 5, 6, 7, 8), false},
		{"middle missing", array, row("aa", true, 3, 4, 5, 7, 8, 9), false},
		{"another number", array, row("aa", true, 3, 4, 5, 6, 7, 8, 10), false},
		{"another key", array, row("ab", true, 3, 4, 5, 6, 7, 8, 9), false},
	} {
		if sameHistoryRow(t, c.a, c.b) != c.same || sameHistoryRow(t, c.b, c.a) != c.same {
			t.Errorf("%s: want same %v", c.name, c.same)
		}
	}
}

func cupRequireSameTables(t *testing.T, want, got map[string][]string) {
	t.Helper()
	tables := make([]string, 0, len(want))
	for table := range want {
		tables = append(tables, table)
	}
	for table := range got {
		if _, ok := want[table]; !ok {
			tables = append(tables, table)
		}
	}
	sort.Strings(tables)
	for _, table := range tables {
		w, g := want[table], got[table]
		if len(w) != len(g) {
			t.Fatalf("table %s: %d rows serial, %d pipelined", table, len(w), len(g))
		}
		for i := range w {
			if w[i] != g[i] {
				if (table == modules.AccountsHistory || table == modules.StorageHistory) && sameHistoryRow(t, w[i], g[i]) {
					continue
				}
				t.Fatalf("table %s row %d differs:\n serial    %s\n pipelined %s", table, i, w[i], g[i])
			}
		}
	}
	for _, table := range []string{kv.HeaderCanonical, kv.TxLookup, modules.Storage, modules.Account} {
		if len(got[table]) == 0 {
			t.Fatalf("table %s not dumped", table)
		}
	}
}

func cupApplied(t *testing.T, n *p1Node) (uint64, types.Hash) {
	t.Helper()
	var num uint64
	var h types.Hash
	_ = n.db.View(context.Background(), func(tx kv.Tx) error {
		an, ah, _, _ := rawdb.ReadQMDBApplied(tx)
		num, h = an, types.Hash(ah)
		return nil
	})
	return num, h
}

const cupBlocks = 24

// TestCatchUpPipelineMatchesSerial range-imports one profile-1 chain
// serially and pipelined (in calls of several sizes) and requires every
// chaindata table -- QMDB entries, twigs, leaves, undo and applied marker,
// executed results, changesets, history, lookups -- byte-identical. It also
// checks the AM35 order: each notice after its block's commit, in block
// order, and no early executed hook.
func TestCatchUpPipelineMatchesSerial(t *testing.T) {
	c := buildCupChain(t, cupBlocks)

	serial := cupOpen(t, filepath.Join(t.TempDir(), "serial"), c)
	cupSerial(t, serial, c, 0)
	want := cupDump(t, serial.db)

	for _, tc := range []struct {
		k, chunk int
		coalesce bool
	}{
		{1, cupBlocks, false}, {1, 7, false}, {1, 1, false}, {3, cupBlocks, false}, {3, 7, false},
		{8, cupBlocks, false}, {8, 7, false}, {8, cupBlocks, true}, {8, 7, true},
	} {
		k, chunk := tc.k, tc.chunk
		t.Run(fmt.Sprintf("batch%d/chunk%d/coalesce=%v", k, chunk, tc.coalesce), func(t *testing.T) {
			cupCoalesce = tc.coalesce
			defer func() { cupCoalesce = false }()
			n := cupOpen(t, filepath.Join(t.TempDir(), "pipe"), c)
			n.bc.SetCatchUpPipeline(true)
			n.bc.SetCatchUpPipelineBatch(k)
			var early atomic.Int32
			n.bc.SetExecutedHook(func(_, _, _ types.Hash, _ uint64, _ []byte) { early.Add(1) })
			layered0 := catchUpPipeLayered.Load()
			var notices []cupNotice
			done, err := cupPipe(t, n, c, 0, len(c.blocks), chunk, &notices)
			if err != nil || done != len(c.blocks) {
				t.Fatalf("pipelined import: %d of %d, %v", done, len(c.blocks), err)
			}
			if early.Load() != 0 {
				t.Fatalf("the early executed hook fired %d times on the pipelined path", early.Load())
			}
			if len(notices) != len(c.blocks) {
				t.Fatalf("%d notices for %d blocks", len(notices), len(c.blocks))
			}
			for k, nt := range notices {
				if nt.index != k {
					t.Fatalf("notice %d is for block index %d: out of order", k, nt.index)
				}
				if nt.applied < c.blocks[k].Number64().Uint64() {
					t.Fatalf("notice for block %d before its write committed (applied %d)", k+1, nt.applied)
				}
			}
			if chunk > 1 && catchUpPipeLayered.Load() == layered0 {
				t.Fatal("no block executed on a layered post-state: nothing overlapped")
			}
			cupRequireSameTables(t, want, cupDump(t, n.db))
			if got, want := n.bc.qmdbRootComputer.Root(), c.results[len(c.results)-1].Root; got != want {
				t.Fatalf("live tree root %x, want %x", got, want)
			}
		})
	}
}

// TestCatchUpPipelineOffByDefault: without the switch the chain refuses the
// pipelined call (the sync layer then imports serially).
func TestCatchUpPipelineOffByDefault(t *testing.T) {
	c := buildCupChain(t, 3)
	n := cupOpen(t, filepath.Join(t.TempDir(), "n"), c)
	if n.bc.CatchUpPipelineEnabled() {
		t.Fatal("catch-up pipelining is on by default")
	}
}

var errCupInjected = errors.New("injected write failure")

// TestCatchUpPipelineWriteFailure fails block K's write while K+1 executes:
// K+1 is discarded, the tree is reloaded, the store stays at K-1, nothing
// from K on is reported, and a retry imports to the end with tables
// identical to the serial import's.
func TestCatchUpPipelineWriteFailure(t *testing.T) {
	c := buildCupChain(t, 14)
	serial := cupOpen(t, filepath.Join(t.TempDir(), "serial"), c)
	cupSerial(t, serial, c, 0)
	want := cupDump(t, serial.db)
	// Batches of 3 end at blocks 3, 6, 9: the failed batch is 7-9 and the
	// open batch 10-12 executing on it is discarded.
	for _, k := range []int{1, 3} {
		t.Run(fmt.Sprintf("batch%d", k), func(t *testing.T) { cupWriteFailure(t, c, want, k) })
	}
}

func cupWriteFailure(t *testing.T, c *cupChain, want map[string][]string, k int) {
	const failIdx = 8 // block 9, the last of its batch for k = 1 and 3
	n := cupOpen(t, filepath.Join(t.TempDir(), "pipe"), c)
	n.bc.SetCatchUpPipeline(true)
	n.bc.SetCatchUpPipelineBatch(k)
	durable := failIdx - failIdx%k
	failNum := c.blocks[failIdx].Number64().Uint64()
	catchUpPipeBeforeCommitForTest = func(num uint64) error {
		if num == failNum {
			return errCupInjected
		}
		return nil
	}
	defer func() { catchUpPipeBeforeCommitForTest = nil }()
	var notices []cupNotice
	done, err := cupPipe(t, n, c, 0, len(c.blocks), len(c.blocks), &notices)
	if !errors.Is(err, errCupInjected) || done != durable {
		t.Fatalf("pipelined import returned %d, %v; want %d, the injected failure", done, err, durable)
	}
	if len(notices) != durable || notices[len(notices)-1].index != durable-1 {
		t.Fatalf("notices %+v: want blocks 1..%d only", notices, durable)
	}
	for i := durable; i < len(c.blocks); i++ {
		if n.bc.HasBlock(c.blocks[i].Hash(), c.blocks[i].Number64().Uint64()) {
			t.Fatalf("block %d of the failed or discarded batch looks stored", i+1)
		}
	}
	if an, ah := cupApplied(t, n); an != uint64(durable) || ah != c.blocks[durable-1].Hash() {
		t.Fatalf("store applied at %d %x, want block %d", an, ah, durable)
	}
	if got, want := n.bc.qmdbRootComputer.Root(), c.results[durable-1].Root; got != want {
		t.Fatalf("tree after the reload at %x, want block %d's root %x", got, durable, want)
	}
	if n.bc.qmdbRootComputer.LastUndo() != nil {
		t.Fatal("an undo record survived the reload")
	}
	catchUpPipeBeforeCommitForTest = nil
	if done, err = cupPipe(t, n, c, durable, len(c.blocks), len(c.blocks), nil); err != nil || done != len(c.blocks) {
		t.Fatalf("retry: %d, %v", done, err)
	}
	cupRequireSameTables(t, want, cupDump(t, n.db))
}

// TestCatchUpPipelineExecFailure: block K+1 fails execution (its header
// carries a wrong deferred result) while K's write is in flight. K is made
// durable and reported, K+1 goes to the serial path, which rejects it as
// invalid, and the tree stays at K.
func TestCatchUpPipelineExecFailure(t *testing.T) {
	c := buildCupChain(t, 10)
	const goodIdx = 6
	// A sealed sibling of block goodIdx+2 that carries a wrong result of its
	// parent: it verifies as a header and fails the deferred check.
	bad := cupBadChild(t, c, goodIdx)
	// Batch 3: blocks 1-3 and 4-6 written, 7 open when 8 fails (a shorter
	// batch); batch 8: all seven good blocks still open.
	for _, k := range []int{1, 3, 8} {
		t.Run(fmt.Sprintf("batch%d", k), func(t *testing.T) { cupExecFailure(t, c, bad, goodIdx, k) })
	}
}

func cupExecFailure(t *testing.T, c *cupChain, bad *block.Block, goodIdx, k int) {
	n := cupOpen(t, filepath.Join(t.TempDir(), "pipe"), c)
	n.bc.SetCatchUpPipeline(true)
	n.bc.SetCatchUpPipelineBatch(k)
	var early atomic.Int32
	n.bc.SetExecutedHook(func(_, _, _ types.Hash, _ uint64, _ []byte) { early.Add(1) })
	chain := make([]block.IBlock, 0, goodIdx+2)
	for _, b := range c.blocks[:goodIdx+1] {
		chain = append(chain, b)
	}
	chain = append(chain, bad)
	var notified []int
	done, err := n.bc.InsertChainCatchUpPipelined(chain, false, func(i int) { notified = append(notified, i) })
	if !errors.Is(err, ErrCatchUpPipeFallback) || done != goodIdx+1 {
		t.Fatalf("pipelined call returned %d, %v; want %d and a hand-over to the serial path", done, err, goodIdx+1)
	}
	if len(notified) != goodIdx+1 || notified[goodIdx] != goodIdx {
		t.Fatalf("notices %v: want 0..%d", notified, goodIdx)
	}
	if early.Load() != 0 {
		t.Fatal("early executed hook fired on the pipelined path")
	}
	if an, ah := cupApplied(t, n); an != c.blocks[goodIdx].Number64().Uint64() || ah != c.blocks[goodIdx].Hash() {
		t.Fatalf("applied %d %x, want block %d", an, ah, goodIdx+1)
	}
	if got, want := n.bc.qmdbRootComputer.Root(), c.results[goodIdx].Root; got != want {
		t.Fatalf("tree at %x, want the last durable block's root %x", got, want)
	}
	// The serial path's verdict on the bad block.
	if _, err := n.bc.InsertChain([]block.IBlock{bad}); !errors.Is(err, consensus.ErrExecutionInvalid) {
		t.Fatalf("serial import of the bad block: %v, want ErrExecutionInvalid", err)
	}
	if got, want := n.bc.qmdbRootComputer.Root(), c.results[goodIdx].Root; got != want {
		t.Fatalf("tree at %x after the bad block, want %x", got, want)
	}
	// And the good chain continues pipelined.
	if done, err := cupPipe(t, n, c, goodIdx+1, len(c.blocks), len(c.blocks), nil); err != nil || done != len(c.blocks) {
		t.Fatalf("continue: %d, %v", done, err)
	}
}

// cupBadChild seals a child of blocks[idx] whose header carries a deferred
// result that is not the parent's (gas used off by one).
func cupBadChild(t *testing.T, c *cupChain, idx int) *block.Block {
	t.Helper()
	g := cupGenesis(t)
	cp := g.Config.HotStuff.CommitteePool
	seed, err := hexutil.Decode(cp.SeedHex)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := blspool.NewSimulatedPool(blspool.PoolConfig{Seed: [32]byte(seed), PoolSize: cp.PoolSize, CommitteeSize: cp.CommitteeSize, RampBlocks: cp.RampBlocks})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := v3Key(t)
	b := &p1Builder{t: t, cfg: c.cfg, hs: c.hs, pool: pool, sks: v1SecretKeys(t),
		identity: hotstuff.H2V4ChainIdentity{ChainID: c.cfg.ChainID.Uint64(), GenesisHash: c.genesis.Hash()},
		key:      key, signer: transaction.LatestSignerForChainID(c.cfg.ChainID)}
	wrong := c.results[idx]
	wrong.GasUsed++
	return b.child(c.blocks[idx].Header().(*block.Header), wrong, nil)
}

const (
	cupCrashDirEnv   = "N42_CUP_CRASH_DIR"
	cupCrashDeferEnv = "N42_CUP_CRASH_DEFER"
	cupCrashBatchEnv = "N42_CUP_CRASH_BATCH"
	cupCrashStopEnv  = "N42_CUP_CRASH_STOP" // stand still at this block's notice
	cupCrashBlocks   = 40
)

// TestCatchUpPipelineCrashChild is the child process of
// TestCatchUpPipelineCrash: it imports pipelined into a durable MDBX
// directory, resuming at the applied marker, printing each durable block,
// until it is killed. Writes are held open a little so kills land inside
// them.
func TestCatchUpPipelineCrashChild(t *testing.T) {
	dir := os.Getenv(cupCrashDirEnv)
	if dir == "" {
		t.Skip("child process of TestCatchUpPipelineCrash")
	}
	c := buildCupChain(t, cupCrashBlocks)
	fmt.Printf("tip %x\n", c.blocks[len(c.blocks)-1].Hash())
	n := cupOpen(t, dir, c)
	n.bc.SetCatchUpPipeline(true)
	if os.Getenv(cupCrashDeferEnv) != "" {
		// --sync.defer-history: every block stages its changesets.
		n.bc.SetCatchUpDeferHistory(true)
		defer n.bc.DeferHistoryForCatchUp()()
	}
	k, _ := strconv.Atoi(os.Getenv(cupCrashBatchEnv))
	stop, _ := strconv.Atoi(os.Getenv(cupCrashStopEnv))
	n.bc.SetCatchUpPipelineBatch(k)
	an, _ := cupApplied(t, n)
	fmt.Printf("resume %d\n", an)
	// Kill points: inside a batch transaction after some of its blocks,
	// just before its commit, and around the notices after it.
	catchUpPipeBlockWrittenForTest = func(num uint64) {
		fmt.Printf("inbatch %d\n", num)
		time.Sleep(time.Millisecond)
	}
	catchUpPipeBeforeCommitForTest = func(num uint64) error {
		fmt.Printf("precommit %d\n", num)
		time.Sleep(3 * time.Millisecond)
		return nil
	}
	seglen := 12
	if 2*k > seglen {
		seglen = 2 * k
	}
	start := int(an)
	for start < len(c.blocks) {
		end := start + seglen
		if end > len(c.blocks) {
			end = len(c.blocks)
		}
		seg := make([]block.IBlock, 0, end-start)
		for _, b := range c.blocks[start:end] {
			seg = append(seg, b)
		}
		s0 := start
		k, err := n.bc.InsertChainCatchUpPipelined(seg, false, func(i int) {
			g := s0 + i
			if g > 0 && g+1 == stop {
				fmt.Printf("stopped %d\n", stop)
				time.Sleep(time.Hour)
			}
			if g > 0 {
				_ = n.bc.CommitToCanonical(c.blocks[g-1].Hash())
			}
			fmt.Printf("durable %d\n", g+1)
		})
		if err != nil {
			fmt.Printf("error %v\n", err)
			t.Fatal(err)
		}
		start += k
	}
	// A kill between the last batch's transaction and its notices leaves the
	// resumed run nothing to import, and so nothing that commits. A node
	// commits with the next block; here the newest commit is repeated.
	_ = n.bc.CommitToCanonical(c.blocks[len(c.blocks)-2].Hash())
	fmt.Println("done")
	time.Sleep(time.Hour)
}

// cupCrashCheck reopens dir and checks it is consistent: the applied
// marker names a stored block whose executed result is the reloaded tree's
// root; the canonical head is committed, linked and indexed below it.
func cupCrashCheck(t *testing.T, dir string, c *cupChain) uint64 {
	t.Helper()
	db, err := mdbx.NewMDBX(log.New()).Path(dir).Label(kv.ChainDB).
		WithTableCfg(func(kv.TableCfg) kv.TableCfg { return modules.N42TableCfg }).Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	bcI, err := NewBlockChain(context.Background(), c.genesis, c.hs, db, nil, c.cfg)
	if err != nil {
		t.Fatal(err)
	}
	bc := bcI.(*BlockChain)
	defer bc.Close()
	rc := commitment.NewQMDBRootComputer()
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		return rc.LoadFrom(tx)
	}); err != nil {
		t.Fatalf("reload QMDB forest: %v", err)
	}
	rc.EnableUndoRecording()
	bc.SetQMDBRootComputer(rc)
	n := &p1Node{db: db, bc: bc}
	an, ah := cupApplied(t, n)
	if an > 0 {
		if ah != c.blocks[an-1].Hash() {
			t.Fatalf("applied marker %d %x is not the chain's block", an, ah)
		}
		if got, want := n.bc.qmdbRootComputer.Root(), c.results[an-1].Root; got != want {
			t.Fatalf("reloaded tree root %x, want block %d's executed root %x", got, an, want)
		}
	}
	if err := n.db.View(context.Background(), func(tx kv.Tx) error {
		if an > 0 {
			r, ok, err := rawdb.ReadExecutedResult(tx, ah)
			if err != nil || !ok || r != c.results[an-1] {
				t.Fatalf("executed result of block %d: %+v %v %v", an, r, ok, err)
			}
		}
		// Data and progress commit together: every block up to the applied
		// one is stored with its executed result, none above it is.
		for _, b := range c.blocks {
			num := b.Number64().Uint64()
			_, haveRes, _ := rawdb.ReadExecutedResult(tx, b.Hash())
			stored := rawdb.ReadBlock(tx, b.Hash(), num) != nil
			if num <= an && (!stored || !haveRes) {
				t.Fatalf("block %d at or below the applied block %d: stored %v, executed result %v", num, an, stored, haveRes)
			}
			if num > an && (stored || haveRes || rawdb.HasHeader(tx, b.Hash(), num)) {
				t.Fatalf("block %d above the applied block %d has data: stored %v, executed result %v", num, an, stored, haveRes)
			}
		}
		head := rawdb.ReadHeadBlockHash(tx)
		hn := rawdb.ReadHeaderNumber(tx, head)
		if hn == nil {
			t.Fatal("head header missing")
		}
		if *hn > an {
			t.Fatalf("canonical head %d above the applied block %d", *hn, an)
		}
		var prev types.Hash
		for i := uint64(0); i <= *hn; i++ {
			h, err := rawdb.ReadCanonicalHash(tx, i)
			if err != nil {
				return err
			}
			b := rawdb.ReadBlock(tx, h, i)
			if b == nil {
				t.Fatalf("canonical block %d not stored", i)
			}
			if i > 0 {
				if b.ParentHash() != prev {
					t.Fatalf("canonical %d not linked", i)
				}
				for _, txn := range b.Transactions() {
					num, lerr := rawdb.ReadTxLookupEntry(tx, txn.Hash())
					if lerr != nil || num == nil || *num != i {
						t.Fatalf("lookup for block %d: %v %v", i, num, lerr)
					}
				}
			}
			prev = h
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return an
}

// TestCatchUpPipelineCrash SIGKILLs a pipelined range import several times,
// between and inside block writes, reopens the database after each kill and
// checks it, resumes to the end, and requires the final tables to equal a
// serial import's.
func TestCatchUpPipelineCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns child processes")
	}
	// Registered first, so it runs last: after every t.TempDir() is gone,
	// no crash child may have left a directory of its own behind.
	started := time.Now()
	t.Cleanup(func() { cupRequireNoChildTempDirs(t, started) })
	c := buildCupChain(t, cupCrashBlocks)
	for _, k := range []int{1, 8} {
		for _, deferHist := range []bool{false, true} {
			t.Run(fmt.Sprintf("batch%d/deferHistory=%v", k, deferHist), func(t *testing.T) { cupCrash(t, c, k, deferHist) })
		}
	}
}

func cupCrash(t *testing.T, c *cupChain, k int, deferHist bool) {
	tip := fmt.Sprintf("%x", c.blocks[len(c.blocks)-1].Hash())
	dir := filepath.Join(t.TempDir(), "crash")
	run := func(event string, killAfter int, delay time.Duration) (finished bool) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCatchUpPipelineCrashChild$", "-test.v")
		cmd.Env = append(os.Environ(), cupCrashDirEnv+"="+dir, fmt.Sprintf("%s=%d", cupCrashBatchEnv, k))
		if deferHist {
			cmd.Env = append(cmd.Env, cupCrashDeferEnv+"=1")
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cmd.Process.Signal(syscall.SIGKILL)
			_ = cmd.Wait()
		}()
		sc := bufio.NewScanner(out)
		seen := 0
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "tip "):
				if strings.TrimPrefix(line, "tip ") != tip {
					t.Fatalf("child built a different chain: %s", line)
				}
			case strings.HasPrefix(line, "error "):
				t.Fatalf("child: %s", line)
			case line == "done":
				return true
			case strings.HasPrefix(line, event+" "):
				seen++
				if seen >= killAfter {
					time.Sleep(delay)
					_ = cmd.Process.Signal(syscall.SIGKILL)
					return false
				}
			}
		}
		return false
	}
	var last uint64
	type kill struct {
		event string
		after int
		delay time.Duration
	}
	kills := []kill{{"durable", 4, 0}, {"durable", 3, 1 * time.Millisecond}, {"durable", 5, 2500 * time.Microsecond},
		{"durable", 2, 4 * time.Millisecond}, {"durable", 6, 1500 * time.Microsecond}, {"durable", 3, 0}}
	if k > 1 {
		// Inside a batch: after its 3rd and 6th block are in the open
		// transaction, during the pause before its commit, as the commit
		// returns (the first notice) and among its notices, and while the
		// next batch is written.
		kills = []kill{{"inbatch", 3, 0}, {"inbatch", 6, 500 * time.Microsecond}, {"precommit", 1, time.Millisecond},
			{"durable", 1, 0}, {"durable", 4, 0}, {"inbatch", k + 2, 0}, {"precommit", 2, 2 * time.Millisecond}}
	}
	for i, k := range kills {
		if run(k.event, k.after, k.delay) {
			t.Fatalf("child finished before kill %d", i)
		}
		an := cupCrashCheck(t, dir, c)
		if an < last {
			t.Fatalf("applied block went back from %d to %d after kill %d", last, an, i)
		}
		last = an
	}
	if !run("durable", 1<<30, 0) {
		t.Fatal("resumed import did not finish")
	}
	if an := cupCrashCheck(t, dir, c); an != uint64(cupCrashBlocks) {
		t.Fatalf("applied %d after the last run, want %d", an, cupCrashBlocks)
	}
	serial := cupOpen(t, filepath.Join(t.TempDir(), "serial"), c)
	if deferHist {
		serial.bc.SetCatchUpDeferHistory(true)
		defer serial.bc.DeferHistoryForCatchUp()()
	}
	cupSerial(t, serial, c, 0)
	want := cupDump(t, serial.db)
	db := openP1DB(t, dir)
	cupRequireSameTables(t, want, cupDump(t, db))
}

// TestCatchUpPipelineCrashBeforeCommits kills the import when its last batch is
// durable and none of that batch's blocks is committed yet. After the restart
// nothing is left to import. The committed head then stands below the applied
// block, and the lookup rows end at it; the next commit fills both.
func TestCatchUpPipelineCrashBeforeCommits(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns child processes")
	}
	c := buildCupChain(t, cupCrashBlocks)
	for _, k := range []int{1, 8} {
		t.Run(fmt.Sprintf("batch%d", k), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "crash")
			// With batches the notice of the first block of the last one, else
			// that of the last block.
			at := cupCrashBlocks
			if k > 1 {
				at = cupCrashBlocks - k + 1
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestCatchUpPipelineCrashChild$", "-test.v")
			cmd.Env = append(os.Environ(), cupCrashDirEnv+"="+dir, fmt.Sprintf("%s=%d", cupCrashBatchEnv, k), fmt.Sprintf("%s=%d", cupCrashStopEnv, at))
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			seen := false
			for sc := bufio.NewScanner(out); !seen && sc.Scan(); {
				seen = sc.Text() == fmt.Sprintf("stopped %d", at)
			}
			_ = cmd.Process.Signal(syscall.SIGKILL)
			_ = cmd.Wait()
			if !seen {
				t.Fatalf("the child never reached the notice of block %d", at)
			}
			if an := cupCrashCheck(t, dir, c); an != uint64(cupCrashBlocks) {
				t.Fatalf("applied %d, want %d", an, cupCrashBlocks)
			}
			serial := cupOpen(t, filepath.Join(t.TempDir(), "serial"), c)
			cupSerial(t, serial, c, 0)
			want := cupDump(t, serial.db)

			n := cupOpen(t, dir, c)
			if head := n.bc.CurrentBlock().Number64().Uint64(); head != uint64(at-2) {
				t.Fatalf("committed head %d after the kill, want %d", head, at-2)
			}
			if got := len(cupDump(t, n.db)[modules.TxLookup]); got >= len(want[modules.TxLookup]) {
				t.Fatalf("%d lookup rows after the kill, a serial import has %d: the kill missed its place", got, len(want[modules.TxLookup]))
			}
			if err := n.bc.CommitToCanonical(c.blocks[cupCrashBlocks-2].Hash()); err != nil {
				t.Fatal(err)
			}
			cupRequireSameTables(t, want, cupDump(t, n.db))
		})
	}
}

// TestCatchUpPipelineDeferredHistory: with --sync.defer-history as well, the
// pipelined import writes each block's staged changeset row and the history
// lag marker in that block's own transaction on the writer: its tables equal
// a serial deferred import's, and after the gap backfill they equal a plain
// serial import's.
func TestCatchUpPipelineDeferredHistory(t *testing.T) {
	c := buildCupChain(t, cupBlocks)

	plain := cupOpen(t, filepath.Join(t.TempDir(), "plain"), c)
	cupSerial(t, plain, c, 0)
	wantPlain := cupDump(t, plain.db)

	deferred := cupOpen(t, filepath.Join(t.TempDir(), "deferred"), c)
	deferred.bc.SetCatchUpDeferHistory(true)
	release := deferred.bc.DeferHistoryForCatchUp()
	cupSerial(t, deferred, c, 0)
	release()
	wantDeferred := cupDump(t, deferred.db)
	if len(wantDeferred[modules.ChangeSetStaged]) == 0 {
		t.Fatal("the serial deferred import staged nothing")
	}

	for _, chunk := range []int{cupBlocks, 7} {
		t.Run(fmt.Sprintf("chunk%d", chunk), func(t *testing.T) {
			n := cupOpen(t, filepath.Join(t.TempDir(), "pipe"), c)
			n.bc.SetCatchUpPipeline(true)
			n.bc.SetCatchUpDeferHistory(true)
			release := n.bc.DeferHistoryForCatchUp()
			var notices []cupNotice
			done, err := cupPipe(t, n, c, 0, len(c.blocks), chunk, &notices)
			release()
			if err != nil || done != len(c.blocks) {
				t.Fatalf("pipelined import: %d of %d, %v", done, len(c.blocks), err)
			}
			for k, nt := range notices {
				if nt.index != k || nt.applied < c.blocks[k].Number64().Uint64() {
					t.Fatalf("notice %d: %+v", k, nt)
				}
			}
			cupRequireSameTables(t, wantDeferred, cupDump(t, n.db))

			bf := NewHistoryGapBackfiller(n.db, func() bool { return false })
			for i := 0; ; i++ {
				k, err := bf.Step()
				if err != nil {
					t.Fatalf("backfill step %d: %v", i, err)
				}
				if k == 0 {
					break
				}
				if i > 10000 {
					t.Fatal("backfill does not finish")
				}
			}
			cupRequireSameTables(t, wantPlain, cupDump(t, n.db))
		})
	}
}

// cupScratch is a fresh directory for a test database. In the crash child it
// lies under the parent's t.TempDir() (the directory the parent passed in
// N42_CUP_CRASH_DIR), never under the child's own t.TempDir(): a SIGKILLed
// child runs no cleanup, and every leaked chain is ~2 GB.
func cupScratch(t *testing.T, name string) string {
	t.Helper()
	if dir := os.Getenv(cupCrashDirEnv); dir != "" {
		p := filepath.Join(filepath.Dir(dir), fmt.Sprintf("child-%d-%s", os.Getpid(), name))
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return filepath.Join(t.TempDir(), name)
}

// cupRequireNoChildTempDirs fails if a crash child of this run left a
// directory of its own in the temp root.
func cupRequireNoChildTempDirs(t *testing.T, since time.Time) {
	left, _ := filepath.Glob(filepath.Join(os.TempDir(), "TestCatchUpPipelineCrashChild*"))
	for _, d := range left {
		if fi, err := os.Stat(d); err == nil && !fi.ModTime().Before(since) {
			t.Errorf("crash child left %s behind", d)
		}
	}
}

// TestCatchUpPipelineBatchInvisibleUntilCommit: while a batch of 8 is in its
// write transaction -- the moment an anchor QC for one of its blocks could
// arrive and the node be asked to vote -- none of its blocks is applied,
// stored or reported: the vote's durability checks (the applied probe,
// NotifyBlockImported) see nothing of it until the one commit, after which
// all eight are reported in order.
func TestCatchUpPipelineBatchInvisibleUntilCommit(t *testing.T) {
	c := buildCupChain(t, 16)
	n := cupOpen(t, filepath.Join(t.TempDir(), "pipe"), c)
	n.bc.SetCatchUpPipeline(true)
	n.bc.SetCatchUpPipelineBatch(8)
	var early atomic.Int32
	n.bc.SetExecutedHook(func(_, _, _ types.Hash, _ uint64, _ []byte) { early.Add(1) })
	var mu sync.Mutex
	var notices []cupNotice
	probed := 0
	catchUpPipeBeforeCommitForTest = func(last uint64) error {
		mu.Lock()
		delivered := len(notices)
		mu.Unlock()
		first := int(last) - 8 // index of the batch's first block
		// Probe from another goroutine, as the consensus engine would.
		errc := make(chan error, 1)
		go func() {
			for i := first; i < int(last); i++ {
				b := c.blocks[i]
				num := b.Number64().Uint64()
				if n.bc.HasAppliedBlock(b.Hash(), num) {
					errc <- fmt.Errorf("block %d applied before its batch committed", num)
					return
				}
				if n.bc.HasBlock(b.Hash(), num) {
					errc <- fmt.Errorf("block %d stored before its batch committed", num)
					return
				}
			}
			errc <- nil
		}()
		if err := <-errc; err != nil {
			t.Error(err)
		}
		if delivered != first {
			t.Errorf("batch ending at %d: %d notices delivered before its commit, want %d", last, delivered, first)
		}
		if early.Load() != 0 {
			t.Error("early executed hook fired")
		}
		probed++
		return nil
	}
	defer func() { catchUpPipeBeforeCommitForTest = nil }()
	seg := make([]block.IBlock, 0, len(c.blocks))
	for _, b := range c.blocks {
		seg = append(seg, b)
	}
	done, err := n.bc.InsertChainCatchUpPipelined(seg, false, func(i int) {
		var applied uint64
		_ = n.db.View(context.Background(), func(tx kv.Tx) error {
			applied, _, _, _ = rawdb.ReadQMDBApplied(tx)
			return nil
		})
		mu.Lock()
		notices = append(notices, cupNotice{index: i, applied: applied})
		mu.Unlock()
	})
	if err != nil || done != len(c.blocks) {
		t.Fatalf("pipelined import: %d, %v", done, err)
	}
	if probed != 2 {
		t.Fatalf("%d batch commits, want 2", probed)
	}
	for k, nt := range notices {
		// Each notice follows the commit of its whole batch.
		if nt.index != k || nt.applied != uint64((k/8+1)*8) {
			t.Fatalf("notice %d: %+v, want block index %d after the commit of blocks to %d", k, nt, k, (k/8+1)*8)
		}
	}
}
