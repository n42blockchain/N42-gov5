// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// TestPendingCreditsRandom compares a state that keeps credits pending
// (SetDetachedPendingCredits, the import path) with the plain
// per-transaction finalize over random transactions: the root inputs and
// the CommitBlock writes must be equal. The reader hides empty accounts, as
// the QMDB and post-state readers do.
//
// TestUnfoldedCreditOnStoredEmptyAccount uses a reader that returns an empty
// account: a credit parked for it, folded by a call and un-folded by the
// revert, must survive the finalize.

package state

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

var pendCreditRules = &params.Rules{IsSpuriousDragon: true, IsByzantium: true, IsLondon: true}

func pendCreditRender(m map[types.Address]*account.StateAccount) map[types.Address]string {
	out := make(map[types.Address]string, len(m))
	for a, acc := range m {
		if acc == nil {
			out[a] = "deleted"
		} else {
			out[a] = fmt.Sprintf("n=%d b=%s c=%x", acc.Nonce, acc.Balance.String(), acc.CodeHash)
		}
	}
	return out
}

func pendCreditRun(t *testing.T, seed int64, detach, skipUnchanged bool, filler int) (map[types.Address]string, []string) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	const nAddrs = 12
	addrs := make([]types.Address, nAddrs)
	store := map[types.Address]*account.StateAccount{}
	for i := range addrs {
		addrs[i] = testAddr("zz", i)
		if i%2 == 0 {
			acc := account.NewAccount()
			acc.Initialised = true
			acc.Balance.SetUint64(uint64(100 + i))
			acc.Nonce = uint64(i % 4)
			store[addrs[i]] = &acc
		}
	}
	addrs = append(addrs, ripemd, SystemAddress)
	pf := NewAccountPrefetch(mapStateReader{accts: store})
	ibs := New(pf)
	ibs.SetAccountPrefetch(pf)
	seeded := map[types.Address]*account.StateAccount{}
	for i := 0; i < filler; i++ {
		seeded[testAddr("zzfill", i)] = nil
	}
	pf.Seed(seeded)
	ibs.SetDetachedPendingCredits(detach)
	ibs.SetSkipUnchangedAccounts(skipUnchanged)
	rc := &capturingRootComputer{}
	ibs.SetRootComputer(rc)

	var frame func(depth int)
	frame = func(depth int) {
		for n := 1 + rng.Intn(5); n > 0; n-- {
			a := addrs[rng.Intn(len(addrs))]
			switch op := rng.Intn(12); {
			case op < 4:
				ibs.AddBalance(a, new(uint256.Int))
			case op < 6:
				ibs.AddBalance(a, uint256.NewInt(uint64(1+rng.Intn(9))))
			case op == 6:
				ibs.GetBalance(a)
			case op == 7:
				ibs.SubBalance(a, new(uint256.Int))
			case op == 8:
				if b := ibs.GetBalance(a); !b.IsZero() {
					ibs.SubBalance(a, new(uint256.Int).Set(b)) // drain
				}
			case op == 9:
				b := addrs[rng.Intn(len(addrs))]
				ibs.AddBalance(b, new(uint256.Int).Set(ibs.GetBalance(a)))
				if rng.Intn(2) == 0 {
					ibs.Selfdestruct(a)
				} else {
					ibs.Selfdestruct6780(a, b)
				}
			case op == 10:
				if !ibs.Exist(a) {
					ibs.CreateAccount(a, rng.Intn(2) == 0)
				}
			default:
				if depth < 3 {
					snap := ibs.Snapshot()
					frame(depth + 1)
					if rng.Intn(2) == 0 {
						ibs.RevertToSnapshot(snap)
					}
				}
			}
		}
	}
	for tx := 1 + rng.Intn(6); tx > 0; tx-- {
		frame(0)
		if err := ibs.FinalizeTx(pendCreditRules, NewNoopWriter()); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < filler; i++ {
		ibs.AddBalance(testAddr("zzfill", i), uint256.NewInt(3))
	}
	// Rewards: credits after the last finalize, zero included.
	ibs.AddBalance(addrs[rng.Intn(len(addrs))], uint256.NewInt(uint64(rng.Intn(3))))
	ibs.IntermediateRoot()
	w := &recordingWriter{}
	if err := ibs.CommitBlock(pendCreditRules, w); err != nil {
		t.Fatal(err)
	}
	return pendCreditRender(rc.accts), w.log
}

func TestPendingCreditsRandom(t *testing.T) {
	for seed := int64(1); seed <= 20000; seed++ {
		skip := seed%2 == 0
		filler := 0
		if seed%200 == 0 {
			filler = 5000 // enough pending credits for the root to detach
		}
		pr, pl := pendCreditRun(t, seed, false, skip, filler)
		dr, dl := pendCreditRun(t, seed, true, skip, filler)
		for a, v := range pr {
			if dr[a] != v {
				t.Fatalf("seed %d: root input %x: plain %q detached %q", seed, a, v, dr[a])
			}
		}
		for a, v := range dr {
			if _, ok := pr[a]; !ok {
				t.Fatalf("seed %d: root input %x only in detached: %q", seed, a, v)
			}
		}
		if fmt.Sprint(pl) != fmt.Sprint(dl) {
			t.Fatalf("seed %d: CommitBlock writes differ\nplain    %v\ndetached %v", seed, pl, dl)
		}
	}
}

func TestUnfoldedCreditOnStoredEmptyAccount(t *testing.T) {
	addr := testAddr("readable-empty", 0)
	run := func(detach bool) string {
		e := account.NewAccount()
		e.Initialised = true
		pf := NewAccountPrefetch(mapStateReader{accts: map[types.Address]*account.StateAccount{addr: &e}})
		ibs := New(pf)
		ibs.SetAccountPrefetch(pf)
		ibs.SetDetachedPendingCredits(detach)
		rc := &capturingRootComputer{}
		ibs.SetRootComputer(rc)
		ibs.AddBalance(addr, uint256.NewInt(5))
		snap := ibs.Snapshot()
		ibs.GetBalance(addr) // loads the account and folds the credit
		ibs.RevertToSnapshot(snap)
		if err := ibs.FinalizeTx(pendCreditRules, NewNoopWriter()); err != nil {
			t.Fatal(err)
		}
		ibs.IntermediateRoot()
		return pendCreditRender(rc.accts)[addr]
	}
	if p, d := run(false), run(true); p != d {
		t.Fatalf("plain %q, detached %q", p, d)
	}
}
