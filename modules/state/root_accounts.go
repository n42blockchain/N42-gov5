// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"sync"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// RootAccounts is the set of accounts one block's root applies, which is also
// the accounts of the post-state published before it (PostState). It is not
// written once the root's hooks run. Its readers ask it and not the map behind
// it: under N42_PREHOOK_CREDIT_INDEX the map holds only a part of the set.
type RootAccounts struct {
	live    map[types.Address]*account.StateAccount // nil account: deleted
	credits *CreditIndex                            // accounts not in live; nil: live is all

	once sync.Once
	full map[types.Address]*account.StateAccount // Map's, when credits is set
}

// get returns addr's account in the set (nil: deleted), and whether addr is in
// the set at all.
func (a *RootAccounts) get(addr types.Address) (acc *account.StateAccount, ok bool) {
	if a == nil {
		return nil, false
	}
	if acc, ok = a.live[addr]; ok || a.credits == nil {
		return acc, ok
	}
	acc = a.credits.get(addr)
	return acc, acc != nil
}

// Len is the number of accounts in the set.
func (a *RootAccounts) Len() int {
	if a == nil {
		return 0
	}
	return len(a.live) + a.credits.Len()
}

// Parts returns the set as it is kept: a map, and an index of the accounts the
// map doesn't hold (nil: the map is the whole set). Both are shared: the caller
// must not change them.
func (a *RootAccounts) Parts() (live map[types.Address]*account.StateAccount, credits *CreditIndex) {
	if a == nil {
		return nil, nil
	}
	return a.live, a.credits
}

// Map returns the whole set as one map, nil for no set. With an index it is
// built by the first call (a block-sized map: not for the import's path). It is
// shared: the caller must not change it. Safe for concurrent use.
func (a *RootAccounts) Map() map[types.Address]*account.StateAccount {
	if a == nil {
		return nil
	}
	if a.credits == nil {
		return a.live
	}
	a.once.Do(func() {
		m := make(map[types.Address]*account.StateAccount, a.Len())
		for i, addr := range a.credits.addrs {
			m[addr] = a.credits.accts[i]
		}
		for addr, acc := range a.live {
			m[addr] = acc
		}
		a.full = m
	})
	return a.full
}
