// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package consensus

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// A line about a hash comes at once and then every ten minutes at most.
func TestRareLog(t *testing.T) {
	var r RareLog
	t0 := time.Unix(1, 0)
	for _, c := range []struct {
		hash  byte
		after time.Duration
		want  bool
	}{{1, 0, true}, {1, time.Second, false}, {2, time.Second, true}, {1, 9 * time.Minute, false}, {1, 10 * time.Minute, true}, {1, 11 * time.Minute, false}} {
		if got := r.dueAt(types.Hash{c.hash}, t0.Add(c.after)); got != c.want {
			t.Fatalf("hash %d after %v: %v", c.hash, c.after, got)
		}
	}
	for i := range 1000 {
		r.dueAt(types.BytesToHash([]byte{byte(i >> 8), byte(i)}), t0)
	}
	if len(r.last) > 256 {
		t.Fatalf("%d hashes kept", len(r.last))
	}
}
