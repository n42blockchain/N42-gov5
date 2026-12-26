// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// The committed head rule fetches through FetchForCommittedHead, as the tests of the whole
// member do. Like TestNodeStartCallsStoredNextBlock this reads node.go.
func TestCommittedHeadRuleHasItsOwnFetch(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "node.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if fn, ok := call.Fun.(*ast.SelectorExpr); !ok || fn.Sel.Name != "SetCommitQCSource" {
			return true
		}
		calls++
		if len(call.Args) != 3 {
			t.Fatalf("%d arguments", len(call.Args))
		}
		if arg, ok := call.Args[2].(*ast.SelectorExpr); !ok || arg.Sel.Name != "FetchForCommittedHead" {
			t.Error("the rule's fetch is not FetchForCommittedHead")
		}
		return true
	})
	if calls != 1 {
		t.Fatalf("SetCommitQCSource is called %d times", calls)
	}
}

// The service has its block fetcher before it starts. The chain reports executed blocks to
// it only after a start that succeeded, and after the imports are reported.
func TestNodeConnectsConsensusInOrder(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "node.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	order := []string{"svc.SetBlockFetcher(n.sync)", "n.guardedService.Store(svc)", "svc.Start()", "n.sync.SetBlockImportNotifier(svc)", "realBC.SetExecutedHook(svc.NotifyBlockExecuted)"}
	at := map[string][]token.Pos{}
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			s := types.ExprString(call)
			at[s] = append(at[s], call.Pos())
		}
		return true
	})
	var last token.Pos
	for _, name := range order {
		found := at[name]
		if name == "svc.Start()" { // other services are started by this name too
			for len(found) > 0 && found[0] < last {
				found = found[1:]
			}
			found = found[:min(1, len(found))]
		}
		if len(found) != 1 || found[0] < last {
			t.Fatalf("%s: %d calls, or not in this order", name, len(found))
		}
		last = found[0]
	}
}
