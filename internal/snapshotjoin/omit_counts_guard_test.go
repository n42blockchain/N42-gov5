// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOmitEmptyCountsOnlyInTests fails if any non-test Go file other than
// export.go (which defines and reads the option) mentions OmitEmptyCounts.
// The option writes the pin-shape manifest without the empty-account
// counters; it exists only to keep the frozen v2 cross-client vector
// reproducible and must never reach a real export.
func TestOmitEmptyCountsOnlyInTests(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repository root not found at %s: %v", root, err)
	}
	definition := filepath.Join(root, "internal", "snapshotjoin", "export.go")

	var offenders []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "build" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || path == definition {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "OmitEmptyCounts") {
			rel, _ := filepath.Rel(root, path)
			offenders = append(offenders, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(offenders) > 0 {
		t.Fatalf("OmitEmptyCounts is test-only (pin-shape v2 vector); set in non-test files: %v", offenders)
	}
}
