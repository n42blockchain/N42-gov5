// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package consensus

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// ErrConflictingCommit marks a commit (a CommitQC target handed to
// canonicalization) that does not extend this node's committed chain: it
// names a different block at or below the committed height, or descends from
// one. With a correct quorum this cannot happen; it is evidence of a safety
// failure upstream and must fail closed (refuse, alert, stop participating),
// never rewrite committed history.
var ErrConflictingCommit = errors.New("commit conflicts with the committed chain")

// ErrCommitLinkUnknown marks a commit that is neither shown to extend this node's
// committed chain nor to conflict with it: a header between the two is not here.
// The commit waits and is tried again.
var ErrCommitLinkUnknown = errors.New("the link of the commit to the committed chain is not known here")

// MissingLinkError is ErrCommitLinkUnknown with the header that is missing. Number
// is zero when the height of that header is not known.
type MissingLinkError struct {
	Number uint64
	Hash   types.Hash
}

func (e *MissingLinkError) Error() string {
	return fmt.Sprintf("%v: header %d %x is missing", ErrCommitLinkUnknown, e.Number, e.Hash)
}

// Unwrap lets errors.Is(err, ErrCommitLinkUnknown) match.
func (e *MissingLinkError) Unwrap() error { return ErrCommitLinkUnknown }

// ForkedMemberAction is what an operator does when consensus names a branch
// this node never applied. Clearing the consensus state is not it: the member
// would forget its votes and could sign a second block in a view, and nothing
// would show that the chain had forked.
const ForkedMemberAction = "Operator action: stop this node, keep its data, and compare its committed head with the other members' " +
	"before any restart. If they differ, the chain has forked: stop them too. Do NOT clear the consensus state of a validator."

// ConflictingCommitError carries the evidence of a conflicting commit.
type ConflictingCommitError struct {
	// Target is the block the incoming commit names, at TargetNumber.
	Target       types.Hash
	TargetNumber uint64
	// At Height the committed chain holds Committed while the incoming
	// commit's lineage holds Incoming.
	Height    uint64
	Committed types.Hash
	Incoming  types.Hash
	// CommittedHead is the QC-backed committed head (HotStuffCommittedHead).
	CommittedHead       types.Hash
	CommittedHeadNumber uint64
}

func (e *ConflictingCommitError) Error() string {
	return fmt.Sprintf("%v: commit of %d/%x conflicts at height %d (committed %x, incoming lineage %x; committed head %d/%x)",
		ErrConflictingCommit, e.TargetNumber, e.Target[:8], e.Height, e.Committed[:8], e.Incoming[:8],
		e.CommittedHeadNumber, e.CommittedHead[:8])
}

// Unwrap lets errors.Is(err, ErrConflictingCommit) match.
func (e *ConflictingCommitError) Unwrap() error { return ErrConflictingCommit }

// rareLogEvery is the least time between two lines of a RareLog about one hash.
const rareLogEvery = 10 * time.Minute

// RareLog limits a log line that names a hash and would come at every attempt.
// Its zero value is ready.
type RareLog struct {
	mu   sync.Mutex
	last map[types.Hash]time.Time
}

// Due reports whether a line about hash may be written now, and counts it as
// written.
func (r *RareLog) Due(hash types.Hash) bool { return r.dueAt(hash, time.Now()) }

func (r *RareLog) dueAt(hash types.Hash, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at, ok := r.last[hash]; ok && now.Sub(at) < rareLogEvery {
		return false
	}
	if r.last == nil || len(r.last) >= 256 {
		r.last = make(map[types.Hash]time.Time)
	}
	r.last[hash] = now
	return true
}
