// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"strings"
	"testing"
)

func TestProofComplete(t *testing.T) {
	for _, c := range []struct {
		name                                  string
		blocks, targets, headers, result, row uint64
		rowsOn                                bool
		want                                  string
	}{
		{"complete", 100, 98, 98, 100, 100, true, ""},
		{"rows not asked for", 100, 98, 98, 100, 0, false, ""},
		{"no stored result found", 100, 98, 98, 0, 100, true, "stored result was checked for 0 of 100"},
		{"rows missing", 100, 98, 98, 100, 99, true, "rows were checked for 99 of 100"},
		{"headers missing", 100, 98, 97, 100, 100, true, "97 of 98 headers"},
		{"no header names a result", 100, 0, 0, 100, 100, true, "no header"},
		{"nothing replayed", 0, 0, 0, 0, 0, true, "no block"},
	} {
		err := proofComplete(c.blocks, c.targets, c.headers, c.result, c.row, c.rowsOn)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
