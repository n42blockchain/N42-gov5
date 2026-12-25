// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
)

// executing are the functions that execute a block or write one with its state, and who may
// call them. A road is asked for in roadsAsking, or it ends in one that is.
var executing = map[string][]string{
	"executeImportBlock":      {"insertChain", "importOne"},
	"writeBlockWithState":     {"insertChain", "WriteBlockWithState"},
	"writeBlockWithStateMode": {"writeBlockWithState", "runPipeWrite"}, // runPipeWrite writes what importOne executed
	"Process":                 {"executeImportBlock", "ProcessParallel", "parentAgain"}, // parentAgain writes nothing
	"ProcessParallel":         {"executeImportBlock"},
}

// roadsAsking have to call the gate themselves.
var roadsAsking = []string{"insertChain", "importOne", "WriteBlockWithState"}

// Every road that executes a block asks the gate. A new one, or one that lost its question,
// is red here: let it call mayExecute before anything is executed or reverted, and list it.
func TestEveryRoadAsksTheGate(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	callers, asks := map[string][]string{}, map[string]token.Pos{}
	first := map[string]token.Pos{} // the first call in a road that executes or reverts
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr) // a call, or the function handed on
				if !ok {
					return true
				}
				called, in := sel.Sel.Name, fn.Name.Name
				if _, ok := executing[called]; ok && !slices.Contains(callers[called], in) {
					callers[called] = append(callers[called], in)
				}
				if _, ok := executing[called]; ok || called == "unwindForReimport" {
					if first[in] == token.NoPos || sel.Pos() < first[in] {
						first[in] = sel.Pos()
					}
				}
				if called == "mayExecute" && asks[in] == token.NoPos {
					asks[in] = sel.Pos()
				}
				return true
			})
		}
	}
	for called, want := range executing {
		if len(callers[called]) == 0 {
			t.Errorf("%s is not called any more: the list is out of date", called)
		}
		for _, in := range callers[called] {
			if !slices.Contains(want, in) {
				t.Errorf("%s calls %s and is not listed: does it ask the gate?", in, called)
			}
		}
	}
	for _, road := range roadsAsking {
		if asks[road] == token.NoPos {
			t.Errorf("%s does not ask the gate", road)
		} else if first[road] != token.NoPos && first[road] < asks[road] {
			t.Errorf("%s executes or reverts before it asks, at %s", road, fset.Position(first[road]))
		}
	}
}

// Whatever road brings a block, a refusal leaves the applied head where it is, the block is
// not reported as a bad one, and the same block goes in once the gate lets it.
func TestRefusedBlockIsNotExecuted(t *testing.T) {
	c := buildCupChain(t, 6)
	refusal := errors.New("refused")
	for name, insert := range map[string]func(bc *BlockChain, blocks []block.IBlock) error{
		"plain": func(bc *BlockChain, blocks []block.IBlock) error { _, err := bc.InsertChain(blocks); return err },
		"authorized": func(bc *BlockChain, blocks []block.IBlock) error {
			_, err := bc.InsertChainAuthorized(blocks)
			return err
		},
		"range": func(bc *BlockChain, blocks []block.IBlock) error { _, err := bc.InsertChainCatchUp(blocks); return err },
		"pipelined": func(bc *BlockChain, blocks []block.IBlock) error {
			bc.SetCatchUpPipeline(true)
			_, err := bc.InsertChainCatchUpPipelined(blocks, false, func(int) {})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			node := cupOpen(t, cupScratch(t, "g"), c)
			defer func() { node.bc.Close(); node.db.Close() }()
			blocks := make([]block.IBlock, 0, len(c.blocks))
			for _, b := range c.blocks {
				blocks = append(blocks, b)
			}
			refused, asked := c.blocks[3].Hash(), 0
			node.bc.SetExecuteGate(func(h block.IHeader) error {
				if h.(*block.Header).Hash() != refused {
					return nil
				}
				asked++
				return errors.Join(refusal, consensus.ErrBesideCommit)
			})
			if err := insert(node.bc, blocks); !errors.Is(err, refusal) {
				t.Fatalf("the refusal is not returned: %v", err)
			}
			if n, h := node.bc.AppliedHeadForTest(); n != 3 || h != c.blocks[2].Hash() || asked == 0 {
				t.Fatalf("applied %d %x, asked %d times", n, h, asked)
			}
			node.bc.SetExecuteGate(nil)
			if err := insert(node.bc, blocks[3:]); err != nil {
				t.Fatal(err)
			}
			if n, h := node.bc.AppliedHeadForTest(); n != 6 || h != types.Hash(c.blocks[5].Hash()) {
				t.Fatalf("applied %d %x without the gate", n, h)
			}
		})
	}
}

// SetHeaderRefusal holds on every road too, before the block is looked up.
func TestHeaderRefusal(t *testing.T) {
	c := buildCupChain(t, 4)
	node := cupOpen(t, cupScratch(t, "g"), c)
	defer func() { node.bc.Close(); node.db.Close() }()
	refused := c.blocks[2].Hash()
	if err := node.bc.RefusesHeader(c.blocks[2].Header()); err != nil {
		t.Fatal(err)
	}
	node.bc.SetHeaderRefusal(func(h block.IHeader) error {
		if h.Hash() == refused {
			return consensus.ErrVoidView
		}
		return nil
	})
	var blocks []block.IBlock
	for _, b := range c.blocks {
		blocks = append(blocks, b)
	}
	if _, err := node.bc.InsertChainAuthorized(blocks); !errors.Is(err, consensus.ErrVoidView) {
		t.Fatalf("the refusal is not returned: %v", err)
	}
	if n, _ := node.bc.AppliedHeadForTest(); n != 2 {
		t.Fatalf("applied %d, want 2", n)
	}
}
