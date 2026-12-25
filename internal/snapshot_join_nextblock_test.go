// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// storedNextBlock runs the startup gate on db.
func storedNextBlock(t *testing.T, db kv.RoDB) *block.Block {
	t.Helper()
	var blk *block.Block
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		var err error
		blk, err = snapshotjoin.StoredNextBlock(tx)
		return err
	}); err != nil {
		t.Fatalf("StoredNextBlock: %v", err)
	}
	return blk
}

// nextBlockWith rebuilds block P+1 of the fixture around a changed body
// (the header, and so the hash, stays block P+1's).
func (f *p1Fixture) nextBlockWith(mutate func(*block.Body)) *block.Block {
	orig := f.blocks[f.pivot]
	src := orig.Body().(*block.Body)
	body := &block.Body{Txs: append(src.Txs[:0:0], src.Txs...), Rewards: append(src.Rewards[:0:0], src.Rewards...)}
	mutate(body)
	h := orig.Header().(*block.Header)
	return block.NewBlockFromStorage(h.Hash(), h, body)
}

// A bundle exported from a source holding block P+1 carries next-block.rlp;
// the import stores P+1 without making it canonical or moving the head, and
// the startup insert executes it to the source's result, once.
func TestSnapshotJoinNextBlock(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	raw, err := os.ReadFile(filepath.Join(f.bundle, snapshotjoin.FileManifest))
	if err != nil {
		t.Fatal(err)
	}
	var m snapshotjoin.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Files[snapshotjoin.FileNextBlock]; !ok {
		t.Fatalf("the manifest does not list %s", snapshotjoin.FileNextBlock)
	}
	if _, err := os.Stat(filepath.Join(f.bundle, snapshotjoin.FileNextBlock)); err != nil {
		t.Fatalf("export wrote no %s: %v", snapshotjoin.FileNextBlock, err)
	}
	// The gate does not act on a genesis-synced node.
	if blk := storedNextBlock(t, f.src.db); blk != nil {
		t.Fatalf("the gate acted on the genesis-synced source: block %d", blk.Number64().Uint64())
	}

	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	res, err := f.importInto(t, db, f.bundle, nil)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if !res.NextBlockStored {
		t.Fatal("the import did not store block P+1")
	}
	next := f.blocks[f.pivot]
	pivotHash := f.blocks[f.pivot-1].Hash()
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if h, _ := rawdb.ReadCanonicalHash(tx, f.pivot+1); h != (types.Hash{}) {
			t.Fatalf("block P+1 is canonical after the import: %x", h)
		}
		if td, _ := rawdb.ReadTd(tx, next.Hash(), f.pivot+1); td != nil {
			t.Fatalf("block P+1 has a td after the import: %s", td)
		}
		if h := rawdb.ReadHeadBlockHash(tx); h != pivotHash {
			t.Fatalf("head %x after the import, want P %x", h, pivotHash)
		}
		n, h, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok || n != f.pivot || types.Hash(h) != pivotHash {
			t.Fatalf("applied %d %x %v %v, want P", n, h, ok, err)
		}
		stored := rawdb.ReadBlock(tx, next.Hash(), f.pivot+1)
		if stored == nil || stored.Hash() != next.Hash() || len(stored.Transactions()) != len(next.Transactions()) {
			t.Fatalf("block P+1 not stored with its body: %v", stored)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The gate acts: applied is P and P+1 is stored.
	if blk := storedNextBlock(t, db); blk == nil || blk.Hash() != next.Hash() {
		t.Fatalf("the gate did not find block P+1: %v", blk)
	}

	node := startP1Node(t, db, f.genesis, f.cfg, f.b.hs)
	done, err := snapshotjoin.InsertStoredNextBlock(context.Background(), node.bc, db, nil)
	if err != nil || !done {
		t.Fatalf("startup insert: done %v err %v", done, err)
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		n, h, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok || n != f.pivot+1 || types.Hash(h) != next.Hash() {
			t.Fatalf("applied %d %x %v %v, want P+1", n, h, ok, err)
		}
		r, ok, err := rawdb.ReadExecutedResult(tx, next.Hash())
		if err != nil || !ok || r != f.results[f.pivot] {
			t.Fatalf("P+1 executed to %+v (ok %v err %v), the source to %+v", r, ok, err, f.results[f.pivot])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The success path keeps the block.
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if !rawdb.HasHeader(tx, next.Hash(), f.pivot+1) || !rawdb.HasBlock(tx, next.Hash(), f.pivot+1) {
			t.Fatal("block P+1 is gone after a successful start insert")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Idempotent: applied is above P now, the gate does not act.
	if blk := storedNextBlock(t, db); blk != nil {
		t.Fatalf("the gate acted after P+1 executed: block %d", blk.Number64().Uint64())
	}
	if done, err := snapshotjoin.InsertStoredNextBlock(context.Background(), node.bc, db, nil); done || err != nil {
		t.Fatalf("second startup insert: done %v err %v", done, err)
	}
	// The joiner continues from P+1 like the source.
	if err := node.bc.CommitToCanonical(f.blocks[f.pivot-1].Hash()); err != nil {
		t.Fatalf("joiner commit %d: %v", f.pivot, err)
	}
	for i := int(f.pivot) + 1; i < len(f.blocks); i++ {
		if got := node.insert(t, f.blocks[i]); got != f.results[i] {
			t.Fatalf("block %d executed to %+v on the joiner, %+v on the source", i+1, got, f.results[i])
		}
		if err := node.bc.CommitToCanonical(f.blocks[i-1].Hash()); err != nil {
			t.Fatalf("joiner commit %d: %v", i, err)
		}
	}
}

// A bundle of the first layout without the entry imports as before: nothing above P is stored
// and the gate does not act.
func TestSnapshotJoinWithoutNextBlock(t *testing.T) {
	f := buildSnapshotJoinFixtureAs(t, snapshotjoin.ManifestFormat1)
	dir := copyBundle(t, f.bundle)
	if err := os.Remove(filepath.Join(dir, snapshotjoin.FileNextBlock)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, snapshotjoin.FileManifest))
	if err != nil {
		t.Fatal(err)
	}
	var m snapshotjoin.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	delete(m.Files, snapshotjoin.FileNextBlock)
	raw, _ = json.MarshalIndent(&m, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, snapshotjoin.FileManifest), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	res, err := f.importInto(t, db, dir, nil)
	if err != nil {
		t.Fatalf("import without %s: %v", snapshotjoin.FileNextBlock, err)
	}
	if res.NextBlockStored {
		t.Fatal("NextBlockStored without the entry")
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if rawdb.HasBlock(tx, f.blocks[f.pivot].Hash(), f.pivot+1) {
			t.Fatal("block P+1 stored from a bundle without the entry")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if blk := storedNextBlock(t, db); blk != nil {
		t.Fatalf("the gate acted without a stored P+1: block %d", blk.Number64().Uint64())
	}
	// The joiner takes P+1 the old way (from a peer: here, InsertChain).
	node := startP1Node(t, db, f.genesis, f.cfg, f.b.hs)
	if got := node.insert(t, f.blocks[f.pivot]); got != f.results[f.pivot] {
		t.Fatalf("block P+1 executed to %+v, the source to %+v", got, f.results[f.pivot])
	}
}

func TestSnapshotJoinNextBlockRefusals(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	enc := func(b *block.Block) []byte {
		data, err := rlp.EncodeToBytes(b)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	other := f.blocks[f.pivot+1] // block P+2: has transactions other than P+1's
	cases := []struct {
		name   string
		tamper func(dir string)
		want   string
	}{
		{"not-listed", func(dir string) {
			path := filepath.Join(dir, snapshotjoin.FileManifest)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var m snapshotjoin.Manifest
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			m.Format = snapshotjoin.ManifestFormat1
			delete(m.Files, snapshotjoin.FileNextBlock)
			if raw, err = json.Marshal(&m); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
		}, snapshotjoin.FileNextBlock + " is in the bundle and not listed"},
		{"hash-differs", func(dir string) {
			rewrite(t, dir, snapshotjoin.FileNextBlock, enc(other))
		}, "is block"},
		{"tx-root", func(dir string) {
			rewrite(t, dir, snapshotjoin.FileNextBlock, enc(f.nextBlockWith(func(b *block.Body) { b.Txs = other.Transactions() })))
		}, "transactions root"},
		{"rewards-root", func(dir string) {
			rewrite(t, dir, snapshotjoin.FileNextBlock, enc(f.nextBlockWith(func(b *block.Body) {
				b.Rewards = append(b.Rewards[:0:0], &block.Reward{Address: b.Rewards[0].Address, Amount: uint256.NewInt(1)})
			})))
		}, "rewards root"},
		{"verifier", func(dir string) {
			rewrite(t, dir, snapshotjoin.FileNextBlock, enc(f.nextBlockWith(func(b *block.Body) {
				b.Verifiers = []*block.Verify{{Address: types.Address{0x01}}}
			})))
		}, "carries verifiers"},
		{"fifth-slot", func(dir string) {
			rewrite(t, dir, snapshotjoin.FileNextBlock, enc(f.nextBlockWith(func(b *block.Body) { b.ZkProof = []byte{1} })))
		}, "fifth slot"},
		{"listed-but-missing", func(dir string) {
			if err := os.Remove(filepath.Join(dir, snapshotjoin.FileNextBlock)); err != nil {
				t.Fatal(err)
			}
		}, "the manifest lists " + snapshotjoin.FileNextBlock},
		{"digest", func(dir string) {
			data, err := os.ReadFile(filepath.Join(dir, snapshotjoin.FileNextBlock))
			if err != nil {
				t.Fatal(err)
			}
			data[len(data)-1] ^= 1
			if err := os.WriteFile(filepath.Join(dir, snapshotjoin.FileNextBlock), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}, "damaged copy"},
		{"not-rlp", func(dir string) {
			rewrite(t, dir, snapshotjoin.FileNextBlock, []byte{0xc0, 0x01})
		}, snapshotjoin.FileNextBlock},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := copyBundle(t, f.bundle)
			c.tamper(dir)
			db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
			_, err := f.importInto(t, db, dir, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error containing %q", err, c.want)
			}
			if err := db.View(context.Background(), func(tx kv.Tx) error {
				if h, _ := rawdb.ReadCanonicalHash(tx, 0); h != (types.Hash{}) {
					t.Fatal("a refused import left a genesis behind")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}

	// (c) cannot be reached through a bundle (a changed header is another
	// block, refused by the anchor), so the check is driven directly: a
	// block whose header carries the empty-list ommers hash, and the B3 zero.
	next := f.blocks[f.pivot]
	h := block.CopyHeader(next.Header().(*block.Header))
	h.UncleHash = hash.EmptyUncleHash
	h.ResetHashCache()
	bad := block.NewBlockFromStorage(h.Hash(), h, next.Body().(*block.Body))
	if err := snapshotjoin.CheckNextBlock(f.cfg, bad, h); err == nil || !strings.Contains(err.Error(), "ommersHash is not zero") {
		t.Fatalf("non-zero ommers hash: got %v", err)
	}
	if err := snapshotjoin.CheckNextBlock(f.cfg, next, next.Header().(*block.Header)); err != nil {
		t.Fatalf("block P+1 itself: %v", err)
	}
	// (d) without a withdrawals root, a body with rewards is refused.
	h2 := block.CopyHeader(next.Header().(*block.Header))
	h2.WithdrawalsHash = nil
	h2.ResetHashCache()
	noRoot := block.NewBlockFromStorage(h2.Hash(), h2, next.Body().(*block.Body))
	if err := snapshotjoin.CheckNextBlock(f.cfg, noRoot, h2); err == nil || !strings.Contains(err.Error(), "no withdrawalsRoot") {
		t.Fatalf("rewards without a withdrawals root: got %v", err)
	}
}

// failingChain is the real chain whose authorized insert fails (or, with
// err nil, returns success without executing anything).
type failingChain struct {
	*BlockChain
	err   error
	calls int
}

func (c *failingChain) InsertChainAuthorized([]block.IBlock) (int, error) {
	c.calls++
	return 0, c.err
}

// A failed start insert removes the stored P+1, so a peer's copy is taken
// the normal way (push/gossip/catch-up skip stored blocks).
func TestSnapshotJoinNextBlockFailedStartInsert(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	next := f.blocks[f.pivot]
	for _, c := range []struct {
		name string
		err  error
	}{{"insert-error", errors.New("injected insert failure")}, {"not-applied", nil}} {
		t.Run(c.name, func(t *testing.T) {
			db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
			if _, err := f.importInto(t, db, f.bundle, nil); err != nil {
				t.Fatalf("import: %v", err)
			}
			node := startP1Node(t, db, f.genesis, f.cfg, f.b.hs)
			// Cache the stored block the way a reader would: the removal
			// must drop the cached copy too.
			if b, _ := node.bc.GetBlockByHash(next.Hash()); b == nil {
				t.Fatal("stored P+1 not readable before the start insert")
			}
			fc := &failingChain{BlockChain: node.bc, err: c.err}
			done, err := snapshotjoin.InsertStoredNextBlock(context.Background(), fc, db, nil)
			if done || err == nil || fc.calls != 1 {
				t.Fatalf("failed start insert: done %v err %v calls %d", done, err, fc.calls)
			}
			if err := db.View(context.Background(), func(tx kv.Tx) error {
				if rawdb.HasBlock(tx, next.Hash(), f.pivot+1) || rawdb.HasHeader(tx, next.Hash(), f.pivot+1) {
					t.Fatal("block P+1 still stored after a failed start insert")
				}
				if n := rawdb.ReadHeaderNumber(tx, next.Hash()); n != nil {
					t.Fatalf("hash->number of P+1 left behind: %d", *n)
				}
				if h, _ := rawdb.ReadCanonicalHash(tx, f.pivot); h != f.blocks[f.pivot-1].Hash() {
					t.Fatalf("canonical P changed: %x", h)
				}
				if !rawdb.HasBlock(tx, f.blocks[f.pivot-1].Hash(), f.pivot) {
					t.Fatal("block P lost its body")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if node.bc.HasBlock(next.Hash(), f.pivot+1) {
				t.Fatal("the chain still reports P+1 as stored (cache)")
			}
			if blk := storedNextBlock(t, db); blk != nil {
				t.Fatal("the gate still finds P+1")
			}
			// The peer way: P+1 arrives and executes to the source's result.
			if got := node.insert(t, next); got != f.results[f.pivot] {
				t.Fatalf("P+1 from a peer executed to %+v, the source to %+v", got, f.results[f.pivot])
			}
		})
	}
}

// The exporter refuses a stored P+1 whose body does not match header P+1,
// and publishes nothing; the same stage finishes once the body is right.
func TestSnapshotJoinExportRefusesBadNextBlock(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	raw, err := os.ReadFile(filepath.Join(f.bundle, snapshotjoin.FileManifest))
	if err != nil {
		t.Fatal(err)
	}
	var m snapshotjoin.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	// A stage of the fixture's state half (what StageState wrote).
	stage := t.TempDir()
	st := snapshotjoin.StagedState{
		Format:  m.Format,
		ChainID: m.ChainID, GenesisHash: types.HexToHash(m.GenesisHash), PivotNumber: m.PivotNumber,
		PivotHash: types.HexToHash(m.PivotHash), Root: types.HexToHash(m.PostStateRoot), NextSlot: m.NextSlot,
		LiveLeaves: m.LiveLeaves, Accounts: m.Accounts, StorageSlots: m.StorageSlots, Files: map[string]string{},
	}
	for _, name := range []string{snapshotjoin.FileState, snapshotjoin.FileQMDB, snapshotjoin.FileHeader, snapshotjoin.FileBlock, snapshotjoin.FileCodes} {
		data, err := os.ReadFile(filepath.Join(f.bundle, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		st.Files[name] = m.Files[name]
	}
	enc, _ := json.Marshal(&st)
	if err := os.WriteFile(filepath.Join(stage, snapshotjoin.FileStage), enc, 0o644); err != nil {
		t.Fatal(err)
	}
	next := f.blocks[f.pivot]
	rewards := next.Body().(*block.Body).Rewards
	setRewards := func(r []*block.Reward) {
		if err := f.src.db.Update(context.Background(), func(tx kv.RwTx) error {
			return rawdb.WriteRewards(tx, next.Hash(), f.pivot+1, r)
		}); err != nil {
			t.Fatal(err)
		}
	}
	setRewards([]*block.Reward{{Address: rewards[0].Address, Amount: uint256.NewInt(1)}})
	bad := filepath.Join(t.TempDir(), "bad")
	if _, err := snapshotjoin.FinishBundle(context.Background(), f.src.db, stage, bad, snapshotjoin.ExportOptions{}); err == nil || !strings.Contains(err.Error(), "rewards root") {
		t.Fatalf("export of a bad stored P+1: %v", err)
	}
	if entries, _ := os.ReadDir(bad); len(entries) != 0 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("a refused export published %v", names)
	}
	setRewards(rewards)
	good := filepath.Join(t.TempDir(), "good")
	gm, err := snapshotjoin.FinishBundle(context.Background(), f.src.db, stage, good, snapshotjoin.ExportOptions{})
	if err != nil {
		t.Fatalf("export after the repair: %v", err)
	}
	if gm.Files[snapshotjoin.FileNextBlock] != m.Files[snapshotjoin.FileNextBlock] {
		t.Fatalf("next-block.rlp digest %s, the fixture's %s", gm.Files[snapshotjoin.FileNextBlock], m.Files[snapshotjoin.FileNextBlock])
	}
}

// Without the process globals NewBlockChain sets (init-snapshot imports
// before any BlockChain exists), the profile-1 tx-root rule still holds.
func TestCheckNextBlockWithoutTxRootGlobals(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	next := f.blocks[f.pivot]
	saved, savedB3 := block.UseEthereumTxRoot, block.TxRootBlake3Time
	t.Cleanup(func() { block.UseEthereumTxRoot, block.TxRootBlake3Time = saved, savedB3 })
	block.UseEthereumTxRoot, block.TxRootBlake3Time = false, 0
	if err := snapshotjoin.CheckNextBlock(f.cfg, next, next.Header().(*block.Header)); err != nil {
		t.Fatalf("profile-1 block P+1 with zero tx-root globals: %v", err)
	}
}
