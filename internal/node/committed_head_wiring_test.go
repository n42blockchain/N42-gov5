// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"go/ast"
	"go/parser"
	"go/token"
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
