// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A committed block that the own execution refuses is named only after it was refused
// again and its parent was executed again. What this node could not read, a body of
// another block and a fault that has passed are no verdict.
func TestOwnExecutionDiffers(t *testing.T) {
	c := buildCupChain(t, 9)
	const parent = 6 // of c.blocks: block 7, with transactions; block 8 names its result
	child, above := c.blocks[parent+1], c.blocks[parent+2]
	store := func(t *testing.T, n *p1Node, r rawdb.ExecutedResult) {
		t.Helper()
		if err := n.db.Update(context.Background(), func(tx kv.RwTx) error {
			return rawdb.WriteExecutedResult(tx, c.blocks[parent].Hash(), r)
		}); err != nil {
			t.Fatal(err)
		}
	}
	atParent := func(t *testing.T) *p1Node {
		t.Helper()
		n := cupOpen(t, cupScratch(t, "own"), c)
		short := *c
		short.blocks = c.blocks[:parent+1]
		cupSerial(t, n, &short, 0)
		return n
	}
	refuse := func(t *testing.T, n *p1Node, b *block.Block) {
		t.Helper()
		defer func() {
			if refused, _, err := n.bc.RefusedCommit([]types.Hash{b.Hash()}); !n.bc.HasRefusedBlocks() || refused != b.Hash() || err != nil {
				t.Fatalf("refused before a check: %s, %v", refused.Hex(), err)
			}
		}()
		if _, err := n.bc.InsertChain([]block.IBlock{b}); !errors.Is(err, consensus.ErrExecutionInvalid) {
			t.Fatalf("a block with another result of its parent: %v", err)
		}
	}
	// other is a block of the quorum that names another result of the parent.
	other := func(change func(*rawdb.ExecutedResult)) *block.Block {
		r := c.results[parent]
		change(&r)
		return c.b.child(c.blocks[parent].Header().(*block.Header), r, nil)
	}
	otherRoot := func(r *rawdb.ExecutedResult) { r.Root = types.Hash{0xbb} }
	moreGas := func(r *rawdb.ExecutedResult) { r.GasUsed++ }
	differs := func(t *testing.T, n *p1Node, b *block.Block) {
		t.Helper()
		root := n.bc.qmdbRootComputer.Root()
		above := types.Hash{0xab}
		n.bc.strayHeaders.Add(above, strayHeader{number: b.Number64().Uint64() + 1, parent: b.Hash()})
		if refused, by, _, err := n.bc.OwnExecutionDiffers([]types.Hash{b.Hash(), {0xef}}); err != nil || refused != b.Hash() || by != refused {
			t.Fatalf("below a commit without a header: %s, named by %s, %v", refused.Hex(), by.Hex(), err)
		}
		for _, commit := range []types.Hash{b.Hash(), above, b.Hash()} { // the question may be asked again
			refused, by, evidence, err := n.bc.OwnExecutionDiffers([]types.Hash{commit})
			if err != nil || refused != b.Hash() || by != commit {
				t.Fatalf("refused %s, named by %s, %v", refused.Hex(), by.Hex(), err)
			}
			for _, want := range []string{b.Hash().Hex(), c.blocks[parent].Hash().Hex(), "executed again"} {
				if !strings.Contains(evidence, want) {
					t.Fatalf("evidence %q, want %q in it", evidence, want)
				}
			}
		}
		for commit, unknown := range map[types.Hash]error{c.blocks[parent].Hash(): nil, {0xcd}: errRefusedUnknown} {
			if refused, _, _, err := n.bc.OwnExecutionDiffers([]types.Hash{commit}); refused != (types.Hash{}) || !errors.Is(err, unknown) {
				t.Fatalf("for a block that is not above it: %s, %v, want %v", refused.Hex(), err, unknown)
			}
		}
		if got := n.bc.qmdbRootComputer.Root(); got != root {
			t.Fatalf("the tree moved from %x to %x", root, got)
		}
	}
	for name, change := range map[string]func(*rawdb.ExecutedResult){
		"root":     otherRoot,
		"receipts": func(r *rawdb.ExecutedResult) { r.ReceiptHash = types.Hash{0xbb} },
		"gas":      moreGas,
		"bloom":    func(r *rawdb.ExecutedResult) { r.Bloom[3] ^= 1 },
		"requests": func(r *rawdb.ExecutedResult) { r.RequestsHash = types.Hash{0xbb} },
	} {
		t.Run(name, func(t *testing.T) {
			n, b := atParent(t), other(change)
			refuse(t, n, b)
			differs(t, n, b)
		})
	}
	stored := func(t *testing.T, n *p1Node) {
		t.Helper()
		r := c.results[parent]
		moreGas(&r)
		store(t, n, r)
		refuse(t, n, child)
	}
	t.Run("a transaction", func(t *testing.T) {
		n := atParent(t)
		b := c.b.child(c.blocks[parent].Header().(*block.Header), c.results[parent], c.blocks[1].Transactions())
		refuse(t, n, b)
		refused, _, evidence, err := n.bc.OwnExecutionDiffers([]types.Hash{b.Hash()})
		if err != nil || refused != b.Hash() || !strings.Contains(evidence, "nonce too low") || strings.Contains(evidence, "executed again") {
			t.Fatalf("%s, %q, %v", refused.Hex(), evidence, err)
		}
	})
	t.Run("the stored result only", func(t *testing.T) {
		n := atParent(t)
		stored(t, n)
		differs(t, n, child)
	})
	t.Run("a fault that has passed", func(t *testing.T) {
		n := atParent(t)
		stored(t, n)
		store(t, n, c.results[parent])
		if refused, _, evidence, err := n.bc.OwnExecutionDiffers([]types.Hash{child.Hash()}); refused != (types.Hash{}) || evidence != "" || err != nil {
			t.Fatalf("%s, %q, %v", refused.Hex(), evidence, err)
		}
		if n.bc.HasRefusedBlocks() {
			t.Fatal("still among the refused blocks")
		}
		if _, err := n.bc.InsertChain([]block.IBlock{above}); err != nil {
			t.Fatalf("the next block: %v", err)
		}
	})
	t.Run("the result is not here", func(t *testing.T) {
		n := atParent(t)
		stored(t, n)
		if err := n.db.Update(context.Background(), func(tx kv.RwTx) error {
			return tx.Delete(modules.ExecutedResult, c.blocks[parent].Hash().Bytes())
		}); err != nil {
			t.Fatal(err)
		}
		if refused, _, evidence, _ := n.bc.OwnExecutionDiffers([]types.Hash{child.Hash()}); evidence != "" {
			t.Fatalf("%s, %q", refused.Hex(), evidence)
		}
	})
	t.Run("the state before the parent is not here", func(t *testing.T) {
		n := atParent(t)
		b := other(otherRoot)
		refuse(t, n, b)
		if err := n.db.Update(context.Background(), func(tx kv.RwTx) error {
			for _, table := range []string{modules.AccountsHistory, modules.StorageHistory} {
				if err := tx.ClearBucket(table); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			refused, _, evidence, err := n.bc.OwnExecutionDiffers([]types.Hash{b.Hash()})
			if refused != b.Hash() || evidence != "" || err == nil {
				t.Fatalf("%s, %q, %v, want it named and not judged", refused.Hex(), evidence, err)
			}
		}
	})
	t.Run("its parent is not applied", func(t *testing.T) {
		n := cupOpen(t, cupScratch(t, "own"), c)
		n.bc.refused.note(child)
		for range 2 {
			refused, _, evidence, err := n.bc.OwnExecutionDiffers([]types.Hash{child.Hash()})
			if refused != child.Hash() || evidence != "" || err == nil {
				t.Fatalf("%s, %q, %v, want it named and not judged", refused.Hex(), evidence, err)
			}
		}
	})
	// at returns refused blocks of one height, each with another result.
	at := func(from, count int, on *block.Block) (blocks []*block.Block) {
		for i := range count {
			r := c.results[parent]
			r.GasUsed += uint64(from + i)
			blocks = append(blocks, c.b.child(on.Header().(*block.Header), r, nil))
		}
		return blocks
	}
	t.Run("many refused blocks above it", func(t *testing.T) {
		n := atParent(t)
		b := other(otherRoot)
		refuse(t, n, b)
		for _, o := range at(1, 2*refusedBlocksKept, b) {
			n.bc.refused.note(o)
		}
		differs(t, n, b)
	})
	t.Run("many refused blocks beside it", func(t *testing.T) {
		n := atParent(t)
		b := other(otherRoot)
		refuse(t, n, b)
		beside := at(1, 2*refusedBlocksKept, c.blocks[parent])
		differs(t, n, b) // a commit names it
		for _, o := range beside {
			n.bc.refused.note(o)
		}
		differs(t, n, b)
		last := beside[len(beside)-1]
		refused, _, evidence, err := n.bc.OwnExecutionDiffers([]types.Hash{last.Hash()})
		if refused != last.Hash() || evidence != "" || err == nil {
			t.Fatalf("without a body: %s, %q, %v, want it named and not judged", refused.Hex(), evidence, err)
		}
	})
	t.Run("refused blocks below the committed head", func(t *testing.T) {
		n := atParent(t)
		for i := range parent {
			for _, o := range at(1, 1, c.blocks[i]) {
				n.bc.refused.note(o)
			}
		}
		if err := n.bc.CommitToCanonical(c.blocks[parent].Hash()); err != nil {
			t.Fatal(err)
		}
		b := other(otherRoot)
		refuse(t, n, b)
		differs(t, n, b)
	})
	t.Run("another body", func(t *testing.T) {
		n := atParent(t)
		n.bc.refused.note(wrongCopy(child))
		if refused, _, evidence, err := n.bc.OwnExecutionDiffers([]types.Hash{child.Hash()}); refused != (types.Hash{}) || evidence != "" || err == nil {
			t.Fatalf("%s, %q, %v", refused.Hex(), evidence, err)
		}
		if _, err := n.bc.InsertChain([]block.IBlock{child}); err != nil {
			t.Fatalf("the true body: %v", err)
		}
	})
}

// A search that ends at a limit does not say that no committed block was refused, and
// without a refused block no limit counts.
func TestRefusedCommitAtTheLimits(t *testing.T) {
	c := buildCupChain(t, 9)
	const parent = 6
	refused := c.blocks[parent+1]
	h, num := refused.Hash(), refused.Number64().Uint64()
	name := func(i int) (h types.Hash) {
		h[0], h[1], h[2], h[3] = 0x77, byte(i>>16), byte(i>>8), byte(i)
		return h
	}
	open := func(t *testing.T) *p1Node {
		n := cupOpen(t, cupScratch(t, "limits"), c)
		short := *c
		short.blocks = c.blocks[:parent+1]
		cupSerial(t, n, &short, 0)
		if err := n.bc.CommitToCanonical(c.blocks[parent].Hash()); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// above notes the headers of count blocks on refused and returns the last names.
	above := func(n *p1Node, count int) (commits []types.Hash) {
		prev := h
		for i := 1; i <= count; i++ {
			n.bc.strayHeaders.Add(name(i), strayHeader{number: num + uint64(i), parent: prev})
			prev = name(i)
			commits = append(commits, prev)
		}
		return commits[max(0, count-1024):]
	}
	refusedAt := func(i int, height uint64) refusedBlock {
		h := name(i)
		h[0] = 0x99
		return refusedBlock{hash: h, number: height}
	}
	is := func(t *testing.T, n *p1Node, commits []types.Hash, want types.Hash, unknown error) {
		t.Helper()
		if got, _, err := n.bc.RefusedCommit(commits); got != want || !errors.Is(err, unknown) {
			t.Fatalf("%s, %v, want %s, %v", got.Hex(), err, want.Hex(), unknown)
		}
	}
	t.Run("headers", func(t *testing.T) {
		n := open(t)
		n.bc.refused.note(refused)
		is(t, n, above(n, refusedAncestry-1), h, nil)
		commits := above(n, refusedAncestry)
		is(t, n, commits, types.Hash{}, errRefusedUnknown)
		is(t, n, append([]types.Hash{h}, commits...), h, nil) // a commit names it
	})
	t.Run("headers pushed out", func(t *testing.T) {
		n := open(t)
		n.bc.refused.note(refused)
		commits := above(n, 3)
		for i := range maxStrayHeaders {
			n.bc.strayHeaders.Add(name(1<<20+i), strayHeader{number: num + 9})
		}
		is(t, n, commits, types.Hash{}, errRefusedUnknown)
	})
	t.Run("nothing was refused", func(t *testing.T) {
		n := open(t)
		is(t, n, above(n, 2*refusedAncestry), types.Hash{}, nil)
		if n.bc.HasRefusedBlocks() {
			t.Fatal("refused blocks")
		}
	})
	t.Run("names", func(t *testing.T) {
		n := open(t)
		n.bc.refused.note(refused)
		for i := range refusedNamesKept - 1 {
			n.bc.refused.list = append(n.bc.refused.list, refusedAt(i, num+1))
		}
		n.bc.refused.note(c.blocks[parent+2])
		is(t, n, []types.Hash{h}, h, nil) // the lowest stays
		is(t, n, []types.Hash{c.blocks[parent+2].Hash()}, types.Hash{}, errRefusedUnknown)
		is(t, n, []types.Hash{c.blocks[parent].Hash()}, types.Hash{}, nil) // executed here
		n.bc.refused.list = nil
		is(t, n, []types.Hash{c.blocks[parent+2].Hash()}, types.Hash{}, errRefusedUnknown)

		// None of them was committed: the next blocks are executed and committed.
		if _, err := n.bc.InsertChain([]block.IBlock{refused, c.blocks[parent+2]}); err != nil {
			t.Fatal(err)
		}
		is(t, n, []types.Hash{c.blocks[parent+2].Hash()}, types.Hash{}, nil)
		if err := n.bc.CommitToCanonical(c.blocks[parent+2].Hash()); err != nil {
			t.Fatal(err)
		}
		is(t, n, []types.Hash{c.blocks[parent+2].Hash()}, types.Hash{}, nil)
		if n.bc.HasRefusedBlocks() {
			t.Fatal("refused blocks below the committed head")
		}
	})
	t.Run("bodies", func(t *testing.T) {
		sibling := func(i int) *block.Block {
			r := c.results[parent]
			r.GasUsed += uint64(i)
			return c.b.child(c.blocks[parent].Header().(*block.Header), r, nil)
		}
		n := open(t)
		n.bc.refused.note(refused)
		for i := 1; i <= 2*refusedBlocksKept; i++ {
			n.bc.refused.note(sibling(i))
		}
		if got, _, evidence, err := n.bc.OwnExecutionDiffers([]types.Hash{h}); got != (types.Hash{}) || evidence != "" || err != nil {
			t.Fatalf("a good block after its siblings: %s, %q, %v", got.Hex(), evidence, err)
		}
		if here, err := n.bc.ExecutedHere(h); !here || err != nil {
			t.Fatalf("not executed: %v", err)
		}
		// Refused after them: a commit has it fetched again, and then it keeps its body.
		n = open(t)
		for i := 1; i <= refusedBlocksKept; i++ {
			n.bc.refused.note(sibling(i))
		}
		n.bc.refused.note(refused)
		before := n.bc.RefusedBlocksAgain()
		if got, _, _, err := n.bc.OwnExecutionDiffers([]types.Hash{h}); got != h || err == nil || n.bc.RefusedBlocksAgain() == before {
			t.Fatalf("without a body: %s, %v", got.Hex(), err)
		}
		n.bc.refused.note(refused)
		if got, _, _, err := n.bc.OwnExecutionDiffers([]types.Hash{h}); got != (types.Hash{}) || err != nil {
			t.Fatalf("with its body: %s, %v", got.Hex(), err)
		}
	})
}

// Only a block above the pivot of a snapshot was executed here.
func TestExecutedHere(t *testing.T) {
	s := NewSnapshotJoinForTest(t)
	bc := s.Joiner(t, s.Pivot+2)
	for n, want := range map[uint64]bool{s.Pivot - 1: false, s.Pivot: false, s.Pivot + 1: true, s.Pivot + 2: true, s.Pivot + 3: false} {
		if here, err := bc.ExecutedHere(s.Blocks[n-1].Hash()); err != nil || here != want {
			t.Errorf("block %d, pivot %d: executed %v, %v", n, s.Pivot, here, err)
		}
	}
	if onChain, err := bc.CommitLineage(s.Blocks[s.Pivot-1].Hash()); err != nil || !onChain {
		t.Errorf("the pivot is on the chain: %v, %v", onChain, err)
	}
}

// The committed head can pass a refused block that a commit names before it is forgotten:
// the import takes it and those on it all the same.
func TestCommittedHeadPassesARefusedBlock(t *testing.T) {
	for _, named := range []bool{true, false} {
		r := refusedBlocks{list: []refusedBlock{{hash: types.Hash{1}, number: 7, named: named}}}
		r.committed(6)
		if len(r.list) != 1 || r.again.Load() != 0 {
			t.Fatalf("named %v: head 6: %+v, again %d", named, r.list, r.again.Load())
		}
		r.committed(7)
		if len(r.list) != 0 || (r.again.Load() != 0) != named {
			t.Fatalf("named %v: head 7: %+v, again %d", named, r.list, r.again.Load())
		}
	}
}
