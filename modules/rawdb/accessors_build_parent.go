// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// maxParentPassedWalk bounds the headers read down from a build's parent.
const maxParentPassedWalk = 256

// CommittedBase is the committed head at the time a build was asked for. The
// zero value stands for "not known".
type CommittedBase struct {
	hash  types.Hash
	known bool
}

// ReadCommittedBase returns the present committed head as the base of a build.
func ReadCommittedBase(tx kv.Tx) CommittedBase {
	return CommittedBase{hash: ReadHotStuffCommittedHead(tx), known: true}
}

// PassedBy is the committed block that a build on a parent would compete with.
type PassedBy struct {
	Number uint64
	Hash   types.Hash
}

// ReadParentPassed reports whether the committed chain passed parent, so that a
// build on it is of no use any more though no chains conflict:
//   - parent is on the committed chain below its head, or
//   - parent is beside the committed chain, and extended the committed head when
//     the build was asked for (base): the commit beside it came later.
//
// The committed head and what extends it are not passed, whatever the canonical
// rows say. A parent that was beside the committed chain already at base gives
// false too: that is left to the caller's refusal, which reports it. So does
// anything that cannot be read or is further than maxParentPassedWalk away.
func ReadParentPassed(tx kv.Tx, parent types.Hash, base CommittedBase) (PassedBy, bool) {
	head := ReadHotStuffCommittedHead(tx)
	committed := ReadHeaderNumber(tx, head)
	number := ReadHeaderNumber(tx, parent)
	if committed == nil || number == nil {
		return PassedBy{}, false
	}
	// Down to the block where the parent's chain leaves the committed one.
	at, cur := *number, parent
	for steps := 0; ; steps++ {
		if cur == head {
			return PassedBy{}, false
		}
		if at <= *committed {
			row, err := ReadCanonicalHash(tx, at)
			if err != nil {
				return PassedBy{}, false
			}
			if row == cur {
				break
			}
		}
		h := ReadHeader(tx, cur, at)
		if h == nil || at == 0 || steps == maxParentPassedWalk {
			return PassedBy{}, false
		}
		at, cur = at-1, h.ParentHash
	}
	if at == *committed {
		return PassedBy{}, false // the row of the head names another block
	}
	if at != *number {
		if !base.known {
			return PassedBy{}, false
		}
		if base.hash != (types.Hash{}) { // else nothing was committed yet
			row := ReadHeaderNumber(tx, base.hash)
			if row == nil || *row > at {
				return PassedBy{}, false
			}
		}
	}
	by, err := ReadCanonicalHash(tx, at+1)
	if err != nil {
		return PassedBy{}, false
	}
	// The committed chain goes on from cur, or the row of cur is a wrong one.
	if h := ReadHeader(tx, by, at+1); h == nil || h.ParentHash != cur {
		return PassedBy{}, false
	}
	return PassedBy{Number: at + 1, Hash: by}, true
}
