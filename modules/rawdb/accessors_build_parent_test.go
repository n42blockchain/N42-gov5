// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// The committed chain is c0 to c4; s2 and s3 leave it above c1.
func TestReadParentPassed(t *testing.T) {
	_, tx := memdb.NewTestTx(t)
	store := func(n uint64, parent types.Hash, tag byte) types.Hash {
		h := &block.Header{ParentHash: parent, Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0), Root: types.Hash{tag}}
		WriteHeader(tx, h)
		return h.Hash()
	}
	var c [6]types.Hash
	parent := types.Hash{}
	for n := range c {
		c[n] = store(uint64(n), parent, 0xc0)
		parent = c[n]
	}
	commit := func(n int) CommittedBase {
		for i := 0; i <= n; i++ {
			if err := WriteCanonicalHash(tx, c[i], uint64(i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := WriteHotStuffCommittedHead(tx, c[n]); err != nil {
			t.Fatal(err)
		}
		return ReadCommittedBase(tx)
	}
	none := ReadCommittedBase(tx)
	at1, at2, at4 := commit(1), commit(2), commit(4)
	s2 := store(2, c[1], 0x50)
	s3 := store(3, s2, 0x50)
	lost := store(3, types.Hash{0xee}, 0x51)

	for name, k := range map[string]struct {
		parent types.Hash
		base   CommittedBase
		by     uint64 // 0: not passed
	}{
		"below the head":                      {c[1], at1, 2},
		"below the head, asked for after it":  {c[1], at4, 2},
		"below the head, base not known":      {c[3], CommittedBase{}, 4},
		"the head":                            {c[4], at4, 0},
		"above the head":                      {c[5], at4, 0},
		"beside, committed later":             {s2, at1, 2},
		"beside, two blocks":                  {s3, at1, 2},
		"beside, nothing committed before":    {s2, none, 2},
		"beside, committed before":            {s2, at2, 0},
		"beside, committed long before":       {s3, at4, 0},
		"beside, base not known":              {s2, CommittedBase{}, 0},
		"beside, base without a header":       {s2, CommittedBase{hash: types.Hash{1}, known: true}, 0},
		"a parent without a header":           {types.Hash{2}, at1, 0},
		"a parent whose ancestors are absent": {lost, at1, 0},
	} {
		by, ok := ReadParentPassed(tx, k.parent, k.base)
		if ok != (k.by != 0) || by.Number != k.by || ok && by.Hash != c[k.by] {
			t.Errorf("%s: passed %v by block %d, want %d", name, ok, by.Number, k.by)
		}
	}

	// The canonical row of a block below the head names one beside the chain.
	x := store(3, c[2], 0x53)
	x4 := store(4, x, 0x53)
	if err := WriteCanonicalHash(tx, x, 3); err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string]types.Hash{"the block of the row": x, "its child": x4} {
		if by, ok := ReadParentPassed(tx, h, at1); ok {
			t.Errorf("wrong row below the head: %s passed by %d %x", name, by.Number, by.Hash[:4])
		}
	}
	if err := WriteCanonicalHash(tx, c[3], 3); err != nil {
		t.Fatal(err)
	}

	// The canonical row of the head names another block, and there is a row above.
	other := store(4, c[3], 0x52)
	for n, h := range map[uint64]types.Hash{4: other, 5: c[5]} {
		if err := WriteCanonicalHash(tx, h, n); err != nil {
			t.Fatal(err)
		}
	}
	for name, h := range map[string]types.Hash{"the head": c[4], "above the head": c[5], "the block of the row": other} {
		if by, ok := ReadParentPassed(tx, h, at1); ok {
			t.Errorf("wrong row at the head: %s passed by %d %x", name, by.Number, by.Hash[:4])
		}
	}
}
