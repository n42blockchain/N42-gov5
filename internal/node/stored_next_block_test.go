// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// fakeNextInserter stands in for the chain: on success it moves the
// applied marker to the block, as an executed insert does.
type fakeNextInserter struct {
	db    kv.RwDB
	err   error
	calls int
}

func (f *fakeNextInserter) InsertChainAuthorized(chain []block.IBlock) (int, error) {
	f.calls++
	if f.err != nil {
		return 0, f.err
	}
	b := chain[0]
	return 1, f.db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteQMDBApplied(tx, b.Number64().Uint64(), b.Hash())
	})
}

// snapshotStartDB is a snapshot-installed database at pivot 5: block 5
// canonical and applied, block 6 stored (not canonical), the pivot marker.
// withPivot false leaves out the marker (a genesis-synced node).
func snapshotStartDB(t *testing.T, withPivot bool) (kv.RwDB, *block.Block) {
	t.Helper()
	db := memdb.NewTestDB(t)
	const pivot = 5
	ph := &block.Header{Number: uint256.NewInt(pivot), Difficulty: uint256.NewInt(0), GasLimit: 30_000_000, Time: 100}
	nh := &block.Header{ParentHash: ph.Hash(), Number: uint256.NewInt(pivot + 1), Difficulty: uint256.NewInt(0), GasLimit: 30_000_000, Time: 102}
	pb := block.NewBlockFromStorage(ph.Hash(), ph, &block.Body{})
	nb := block.NewBlockFromStorage(nh.Hash(), nh, &block.Body{})
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := rawdb.WriteBlock(tx, pb); err != nil {
			return err
		}
		if err := rawdb.WriteCanonicalHash(tx, pb.Hash(), pivot); err != nil {
			return err
		}
		if err := rawdb.WriteQMDBApplied(tx, pivot, pb.Hash()); err != nil {
			return err
		}
		if err := rawdb.WriteBlock(tx, nb); err != nil {
			return err
		}
		if withPivot {
			return rawdb.WriteSnapshotPivot(tx, pivot, nb.Hash())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return db, nb
}

func hasStored(t *testing.T, db kv.RoDB, b *block.Block) bool {
	t.Helper()
	var ok bool
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		n := b.Number64().Uint64()
		ok = rawdb.HasHeader(tx, b.Hash(), n) || rawdb.HasBlock(tx, b.Hash(), n)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestStartStoredNextBlock(t *testing.T) {
	ctx := context.Background()

	t.Run("executes-once", func(t *testing.T) {
		db, next := snapshotStartDB(t, true)
		chain := &fakeNextInserter{db: db}
		if !startStoredNextBlock(ctx, chain, db) || chain.calls != 1 {
			t.Fatalf("first start: calls %d", chain.calls)
		}
		if !hasStored(t, db, next) {
			t.Fatal("a successful start insert removed the block")
		}
		// Applied is P+1 now: a later start does nothing.
		if startStoredNextBlock(ctx, chain, db) || chain.calls != 1 {
			t.Fatalf("second start: calls %d", chain.calls)
		}
	})

	t.Run("failure-removes-the-block", func(t *testing.T) {
		db, next := snapshotStartDB(t, true)
		chain := &fakeNextInserter{db: db, err: errors.New("injected")}
		if startStoredNextBlock(ctx, chain, db) || chain.calls != 1 {
			t.Fatalf("failed start: calls %d", chain.calls)
		}
		if hasStored(t, db, next) {
			t.Fatal("the failed block is still stored")
		}
		// Block P is untouched.
		if err := db.View(ctx, func(tx kv.Tx) error {
			h, err := rawdb.ReadCanonicalHash(tx, 5)
			if err != nil || h == (types.Hash{}) || !rawdb.HasBlock(tx, h, 5) {
				t.Fatalf("block P damaged: %x %v", h, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("genesis-synced", func(t *testing.T) {
		db, next := snapshotStartDB(t, false)
		chain := &fakeNextInserter{db: db}
		if startStoredNextBlock(ctx, chain, db) || chain.calls != 0 {
			t.Fatalf("acted without a pivot marker: calls %d", chain.calls)
		}
		if !hasStored(t, db, next) {
			t.Fatal("block removed on a genesis-synced node")
		}
	})

	t.Run("not-an-inserter", func(t *testing.T) {
		db, _ := snapshotStartDB(t, true)
		if startStoredNextBlock(ctx, struct{}{}, db) {
			t.Fatal("acted on a chain without InsertChainAuthorized")
		}
	})
}

// Node.Start runs startStoredNextBlock after the block chain starts and
// before the miner and sync start.
//
// This is an AST check of the call order in node.go's (*Node).Start, not a
// run of Node.Start: starting a full node (p2p, sync, consensus, RPC, a
// datadir with a profile-1 chain) is too heavy for a unit test. The step's
// behaviour itself is covered by TestStartStoredNextBlock and, on a real
// chain, by internal's TestSnapshotJoinNextBlock*.
func TestNodeStartCallsStoredNextBlock(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "node.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var start *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "Start" && fd.Recv != nil && len(fd.Recv.List) == 1 {
			if star, ok := fd.Recv.List[0].Type.(*ast.StarExpr); ok {
				if id, ok := star.X.(*ast.Ident); ok && id.Name == "Node" {
					start = fd
				}
			}
		}
	}
	if start == nil {
		t.Fatal("no (*Node).Start in node.go")
	}
	pos := map[string]token.Pos{}
	ast.Inspect(start.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			name = fn.Name
		case *ast.SelectorExpr:
			if inner, ok := fn.X.(*ast.SelectorExpr); ok {
				name = inner.Sel.Name + "." + fn.Sel.Name
			}
		}
		if name != "" {
			if _, seen := pos[name]; !seen {
				pos[name] = call.Pos()
			}
		}
		return true
	})
	call, ok := pos["startStoredNextBlock"]
	if !ok {
		t.Fatal("Node.Start does not call startStoredNextBlock")
	}
	for _, before := range []string{"blockChain.Start"} {
		if p, ok := pos[before]; !ok || p > call {
			t.Fatalf("%s must run before startStoredNextBlock", before)
		}
	}
	for _, after := range []string{"miner.Start", "sync.Start", "p2p.Start"} {
		if p, ok := pos[after]; !ok || p < call {
			t.Fatalf("%s must run after startStoredNextBlock", after)
		}
	}
}
