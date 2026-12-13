// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"os"
	"testing"
)

func TestFrameLogSyncMode(t *testing.T) {
	defer SetFrameLogSyncMode("")
	for _, c := range []struct {
		v       string
		reduced bool
		name    string
	}{{"", false, ""}, {"off", true, "off"}, {"every:4", true, "every:4"}, {"every:1", false, ""}, {"bogus", false, ""}} {
		SetFrameLogSyncMode(c.v)
		if r, n := FrameLogSyncReduced(); r != c.reduced || n != c.name {
			t.Errorf("%q: got %v %q", c.v, r, n)
		}
	}
	// off never syncs; every:3 reaches the real sync on the 3rd append only.
	f, err := os.CreateTemp(t.TempDir(), "fl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	SetFrameLogSyncMode("off")
	if err := frameLogSyncMaybe(f); err != nil {
		t.Fatal(err)
	}
	SetFrameLogSyncMode("every:3")
	for i := 0; i < 6; i++ {
		if err := frameLogSyncMaybe(f); err != nil {
			t.Fatal(err)
		}
	}
	if got := frameLogSyncSeq.Load(); got != 6 {
		t.Errorf("seq %d, want 6", got)
	}
}
