// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// TestZeroCreditDetachedMatchesPlain: a zero credit to an account that was
// not loaded (a STATICCALL, a SELFDESTRUCT without balance) is a touch, and
// EIP-161 removes an empty account it leaves. A FinalizeTx that keeps credits
// pending for the detached root must hand the root the same accounts as one
// that does not.
func TestZeroCreditDetachedMatchesPlain(t *testing.T) {
	absent, empty, funded := testAddr("absent", 0), testAddr("empty", 0), testAddr("funded", 0)
	later, reverted, noJournal := testAddr("later", 0), testAddr("reverted", 0), testAddr("fold", 0)
	run := func(detach bool) (map[types.Address]*account.StateAccount, []string) {
		e, f := account.NewAccount(), account.NewAccount()
		e.Initialised, f.Initialised = true, true
		f.Balance.SetUint64(9)
		pf := NewAccountPrefetch(mapStateReader{accts: map[types.Address]*account.StateAccount{empty: &e, funded: &f}})
		ibs := New(pf)
		ibs.SetAccountPrefetch(pf)
		ibs.SetDetachedPendingCredits(detach)
		rc := &capturingRootComputer{}
		ibs.SetRootComputer(rc)
		rules := &params.Rules{IsSpuriousDragon: true, IsByzantium: true, IsLondon: true}
		finalize := func() {
			t.Helper()
			if err := ibs.FinalizeTx(rules, NewNoopWriter()); err != nil {
				t.Fatal(err)
			}
		}
		zero := new(uint256.Int)
		for _, a := range []types.Address{absent, empty, funded, later} {
			ibs.AddBalance(a, zero)
		}
		snap := ibs.Snapshot()
		ibs.AddBalance(reverted, zero)
		ibs.RevertToSnapshot(snap)
		if detach {
			ibs.foldCreditNoJournal(noJournal, zero)
		} else {
			ibs.AddBalance(noJournal, zero)
		}
		finalize()
		ibs.AddBalance(later, uint256.NewInt(5))
		finalize()
		ibs.IntermediateRoot()
		w := &recordingWriter{}
		if err := ibs.CommitBlock(rules, w); err != nil {
			t.Fatal(err)
		}
		return rc.accts, w.log
	}
	plain, _ := run(false)
	detached, _ := run(true)
	for name, a := range map[string]types.Address{"absent": absent, "empty": empty, "funded": funded,
		"later": later, "reverted": reverted, "no-journal fold": noJournal} {
		p, d := plain[a], detached[a]
		if (p == nil) != (d == nil) || (p != nil && !p.Balance.Eq(&d.Balance)) {
			t.Errorf("%s: root account detached %+v, plain %+v", name, d, p)
		}
	}
	for name, a := range map[string]types.Address{"absent": absent, "empty": empty, "no-journal fold": noJournal} {
		if acc := detached[a]; acc != nil {
			t.Errorf("%s: the root writes a live empty account %+v", name, acc)
		}
	}
	if acc := detached[later]; acc == nil || acc.Balance.Uint64() != 5 {
		t.Errorf("later credit lost: %+v", acc)
	}
}
