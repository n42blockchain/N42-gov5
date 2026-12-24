// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// N42_PREHOOK_CREDIT_INDEX=1: the detached credits of a block (accounts it
// only credited and never loaded) don't go into the root's account map. The
// detach delivers them sorted by address with their final accounts; a table
// over the first 16 address bits makes that list searchable, and the map holds
// the live objects alone. A reader asks the map, then the index
// (RootAccounts.get), and the QMDB root takes ranges of the index where it had
// to walk the map on one goroutine.
//
// At 291,000 credited accounts a block the inserts took 37 ms of one thread
// before the post-state hook. Needs N42_FINALIZE_FAST and detachMinPending
// detached credits; every other block, and a root computer that doesn't take
// the index (RootAccountsComputer), gets the full map. Default off.
var prehookCreditIndex = parseFinalizeFast(os.Getenv("N42_PREHOOK_CREDIT_INDEX"))

// PrehookCreditIndexOn reports N42_PREHOOK_CREDIT_INDEX.
func PrehookCreditIndexOn() bool { return prehookCreditIndex }

// SetPrehookCreditIndexForTest switches N42_PREHOOK_CREDIT_INDEX and returns
// the restore.
func SetPrehookCreditIndexForTest(on bool) func() {
	prev := prehookCreditIndex
	prehookCreditIndex = on
	return func() { prehookCreditIndex = prev }
}

// indexCredits indexes d's credits for a root whose sorted dirty set is dirty,
// and lists the ones that end empty. nil: the caller puts them into the map as
// before. That is so when d isn't in address order, or holds a dirty address
// (the detach leaves those out): a map would settle such a double entry, two
// lists would give the root two operations for one key.
func (s *IntraBlockState) indexCredits(d *pendingCredits, dirty []types.Address) (*CreditIndex, []types.Address) {
	t0 := time.Now()
	x, empty := newCreditIndex(d.addrs, d.accts)
	if x == nil || x.holdsAny(dirty) {
		creditIndexRefused.Add(1)
		return nil, nil
	}
	s.rootPrep.Credits, s.rootPrep.CredIndex = x.Len(), time.Since(t0)
	creditIndexTaken.Add(1)
	return x, empty
}

// creditIndexTaken counts the roots with an index, creditIndexRefused those
// whose credits were unfit for one (indexCredits), which must stay 0.
var creditIndexTaken, creditIndexRefused atomic.Uint64

// CreditIndexStats returns how many roots kept their credits in an index, and
// how many could not because the credits were unfit for one (since start).
func CreditIndexStats() (taken, refused uint64) {
	return creditIndexTaken.Load(), creditIndexRefused.Load()
}

// CreditIndex is a read-only set of accounts, sorted by address. Any number of
// goroutines may read it.
type CreditIndex struct {
	addrs []types.Address
	accts []*account.StateAccount // never nil
	// starts[p] is the first position whose address begins with the 16 bits p
	// or more: the addresses that begin with p are [starts[p], starts[p+1]).
	starts []uint32
}

const creditIndexPrefixes = 1 << 16

func creditPrefix(a *types.Address) int { return int(a[0])<<8 | int(a[1]) }

// newCreditIndex indexes accts by addrs (which it keeps, both) and lists the
// addresses whose account is empty. It returns nil unless every address is
// above the one before it and has an account.
func newCreditIndex(addrs []types.Address, accts []*account.StateAccount) (*CreditIndex, []types.Address) {
	n := len(addrs)
	if n == 0 || n != len(accts) {
		return nil, nil
	}
	x := &CreditIndex{addrs: addrs, accts: accts, starts: make([]uint32, creditIndexPrefixes+1)}
	parts := creditIndexParts(n)
	empties := make([][]types.Address, len(parts))
	var bad atomic.Bool
	var wg sync.WaitGroup
	for w, r := range parts {
		wg.Add(1)
		go func(w, lo, hi int) {
			defer wg.Done()
			// The prefixes above the previous address's, up to this one's, start
			// here; no two positions share one, so no two workers write one.
			prev := -1
			if lo > 0 {
				prev = creditPrefix(&addrs[lo-1])
			}
			for i := lo; i < hi; i++ {
				if accts[i] == nil || (i > 0 && compareAddresses(addrs[i-1], addrs[i]) >= 0) {
					bad.Store(true)
					return
				}
				for p := creditPrefix(&addrs[i]); prev < p; {
					prev++
					x.starts[prev] = uint32(i)
				}
				if accountIsEmpty(accts[i]) {
					empties[w] = append(empties[w], addrs[i])
				}
			}
		}(w, r[0], r[1])
	}
	wg.Wait()
	if bad.Load() {
		return nil, nil
	}
	for p := creditPrefix(&addrs[n-1]) + 1; p <= creditIndexPrefixes; p++ {
		x.starts[p] = uint32(n)
	}
	var empty []types.Address
	for _, e := range empties {
		empty = append(empty, e...)
	}
	return x, empty
}

// creditIndexParts cuts n positions into one range a worker.
func creditIndexParts(n int) [][2]int {
	workers := max(1, min(runtime.GOMAXPROCS(0), finalizeWorkerCap(), n/1024))
	per := (n + workers - 1) / workers
	var parts [][2]int
	for lo := 0; lo < n; lo += per {
		parts = append(parts, [2]int{lo, min(lo+per, n)})
	}
	return parts
}

// Len is the number of accounts in the index; 0 for none.
func (x *CreditIndex) Len() int {
	if x == nil {
		return 0
	}
	return len(x.addrs)
}

// Range returns the addresses and accounts of positions [lo, hi). They are
// shared: the caller must not change them.
func (x *CreditIndex) Range(lo, hi int) ([]types.Address, []*account.StateAccount) {
	if x == nil {
		return nil, nil
	}
	return x.addrs[lo:hi:hi], x.accts[lo:hi:hi]
}

// get returns addr's account, nil when the index doesn't hold it. Addresses
// chosen to share their first bits only make the search a binary one over more
// of them.
func (x *CreditIndex) get(addr types.Address) *account.StateAccount {
	if x == nil {
		return nil
	}
	p := creditPrefix(&addr)
	lo, hi := x.starts[p], x.starts[p+1]
	for lo < hi {
		mid := (lo + hi) / 2
		switch c := compareAddresses(x.addrs[mid], addr); {
		case c == 0:
			return x.accts[mid]
		case c < 0:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return nil
}

// holdsAny reports whether the index holds one of addrs.
func (x *CreditIndex) holdsAny(addrs []types.Address) bool {
	if x == nil || len(addrs) == 0 {
		return false
	}
	var found atomic.Bool
	var wg sync.WaitGroup
	for _, r := range creditIndexParts(len(addrs)) {
		wg.Add(1)
		go func(addrs []types.Address) {
			defer wg.Done()
			for i := range addrs {
				if x.get(addrs[i]) != nil {
					found.Store(true)
					return
				}
			}
		}(addrs[r[0]:r[1]])
	}
	wg.Wait()
	return found.Load()
}

// creditIndexReads counts, for one address in sixteen, which part of a
// post-state with an index answered an account read: the map, the index, or
// neither (the reader's base did).
var creditIndexReads struct{ live, index, base atomic.Uint64 }

// CreditIndexReads returns the account reads of post-states with an index that
// the map, the index and neither answered since start. Only addresses whose
// last four bits are zero are counted, about one in sixteen.
func CreditIndexReads() (live, index, base uint64) {
	return creditIndexReads.live.Load(), creditIndexReads.index.Load(), creditIndexReads.base.Load()
}

// noteRead counts one account read (CreditIndexReads).
func (a *RootAccounts) noteRead(addr types.Address, found bool) {
	if a == nil || a.credits == nil || addr[len(addr)-1]&15 != 0 {
		return
	}
	if !found {
		creditIndexReads.base.Add(1)
	} else if _, ok := a.live[addr]; ok {
		creditIndexReads.live.Add(1)
	} else {
		creditIndexReads.index.Add(1)
	}
}
