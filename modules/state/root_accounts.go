// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// RootAccounts is the set of accounts one block's root applies, which is also
// the accounts of the post-state published before it (PostState). It is not
// written once the root's hooks run. Its readers ask it and not the map behind
// it, so that a set kept in another form has only these places to answer at.
type RootAccounts struct {
	live map[types.Address]*account.StateAccount // nil account: deleted
}

// get returns addr's account in the set (nil: deleted), and whether addr is in
// the set at all.
func (a *RootAccounts) get(addr types.Address) (acc *account.StateAccount, ok bool) {
	if a == nil {
		return nil, false
	}
	acc, ok = a.live[addr]
	return acc, ok
}

// Len is the number of accounts in the set.
func (a *RootAccounts) Len() int {
	if a == nil {
		return 0
	}
	return len(a.live)
}

// Map returns the whole set as one map, nil for no set. It is shared: the
// caller must not change it.
func (a *RootAccounts) Map() map[types.Address]*account.StateAccount {
	if a == nil {
		return nil
	}
	return a.live
}
