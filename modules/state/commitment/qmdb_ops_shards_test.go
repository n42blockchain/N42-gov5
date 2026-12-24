// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"math/rand"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// TestShardedOpsAreTodays: any number of workers gives the ops of the serial
// build, deletes, empty accounts and storage included.
func TestShardedOpsAreTodays(t *testing.T) {
	defer SetRootOpsWorkersForTest(0)()
	rng := rand.New(rand.NewSource(5))
	accounts := map[types.Address]*account.StateAccount{}
	storage := map[types.Address]map[types.Hash]*uint256.Int{}
	for i := 0; i < 20000; i++ {
		var a types.Address
		rng.Read(a[:])
		switch i % 9 {
		case 0:
			accounts[a] = nil
		case 1:
			accounts[a] = &account.StateAccount{Initialised: true, CodeHash: emptyCodeHashForTest}
		default:
			s := &account.StateAccount{Initialised: true, CodeHash: emptyCodeHashForTest, Nonce: rng.Uint64()}
			s.Balance.SetUint64(rng.Uint64())
			accounts[a] = s
		}
		if i%50 == 0 {
			var k types.Hash
			rng.Read(k[:])
			storage[a] = map[types.Hash]*uint256.Int{k: uint256.NewInt(uint64(i)), {1}: nil}
		}
	}
	want := buildRootOpsToday(accounts, nil, storage)
	for _, w := range []int{2, 3, 16, 64} {
		SetRootOpsWorkersForTest(w)
		if d := diffOps(want, buildRootOpsToday(accounts, nil, storage)); d != "" {
			t.Fatalf("%d workers: %s", w, d)
		}
		SetRootOpsWorkersForTest(0)
	}
}

// TestOpsBucketSortEqualPrefix: keys that agree in their first eight bytes
// are ordered by the rest.
func TestOpsBucketSortEqualPrefix(t *testing.T) {
	rng := rand.New(rand.NewSource(6))
	ops := buildAccountOps(map[types.Address]*account.StateAccount{}, nil, 300)
	for i := 0; i < 300; i++ {
		op := accountOp(types.Address{byte(i), byte(i >> 8)}, nil)
		copy(op.KeyHash[:8], []byte{7, 1, 2, 3, 4, 5, 6, byte(rng.Intn(3))})
		ops = append(ops, op)
	}
	var s opsBucketScratch
	s.sort(ops)
	for i := 1; i < len(ops); i++ {
		if compareOps(ops[i-1], ops[i]) >= 0 {
			t.Fatalf("ops %d and %d are out of order", i-1, i)
		}
	}
}
