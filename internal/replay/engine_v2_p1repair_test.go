// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

func TestP1AllocDeltaRoundTrip(t *testing.T) {
	d := NewP1AllocDelta()
	a := types.HexToAddress("0xaa")
	b := types.HexToAddress("0xbb")
	d.AddPrecreate(a, 7)
	d.AddTopup(a, uint256.NewInt(100), 9)
	d.AddTopup(b, uint256.NewInt(5), 3)
	d.AddTopup(b, uint256.NewInt(6), 4)

	path := filepath.Join(t.TempDir(), "delta.json")
	if err := WriteP1AllocDelta(path, d); err != nil {
		t.Fatal(err)
	}
	got, err := ReadP1AllocDelta(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(got.Entries))
	}
	ea := got.Entries[a]
	if ea.Wei.Uint64() != 101 || !ea.Precreate || ea.Topups != 1 || ea.FirstBlock != 7 {
		t.Fatalf("a = %+v", ea)
	}
	eb := got.Entries[b]
	if eb.Wei.Uint64() != 11 || eb.Precreate || eb.Topups != 2 || eb.FirstBlock != 3 {
		t.Fatalf("b = %+v", eb)
	}
	if got.Total().Uint64() != 112 {
		t.Fatalf("total = %s", got.Total().Dec())
	}
	if got.SourceTo != 0 {
		t.Fatalf("sourceTo = %d, want 0", got.SourceTo)
	}
	// A reward delta carries its source head.
	d.SourceTo = 42
	if err := WriteP1AllocDelta(path, d); err != nil {
		t.Fatal(err)
	}
	if got, err = ReadP1AllocDelta(path); err != nil || got.SourceTo != 42 {
		t.Fatalf("sourceTo round trip: %v %+v", err, got)
	}
}
