// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSlashingExecutorNotWired fails if any non-test .go file in the module
// calls NewSlashingExecutor or SetSlashingExecutor. The executor deletes
// validator deposits; it has no production caller today, and the downgrade
// note in docs/engineering/OPERATIONS_RUNBOOK.md assumes so. Declarations are
// not calls and do not trip the guard.
func TestSlashingExecutorNotWired(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	guarded := map[string]bool{"NewSlashingExecutor": true, "SetSlashingExecutor": true}

	var hits []string
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path == root {
				return nil
			}
			if name == "vendor" || name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			// A nested go.mod is another module (or a nested worktree).
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// Cheap prefilter: parse only files that mention the names.
		if !bytes.Contains(src, []byte("SlashingExecutor(")) {
			return nil
		}
		f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var fn string
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				fn = fun.Name
			case *ast.SelectorExpr:
				fn = fun.Sel.Name
			}
			if guarded[fn] {
				hits = append(hits, fset.Position(call.Pos()).String()+": "+fn)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(hits) > 0 {
		t.Fatalf("wiring the slashing executor starts real slashing; this change needs coordinator approval first, and the downgrade note in OPERATIONS_RUNBOOK.md becomes mandatory\ncalls found:\n  %s",
			strings.Join(hits, "\n  "))
	}
}
