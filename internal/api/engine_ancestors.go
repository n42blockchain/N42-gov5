// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"errors"
	"fmt"
	"sync"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// payloadAncestors finds the headers of a payload's ancestors by hash. A
// payload can extend a branch that forkchoice has not chosen: its ancestors are
// then only staged in the overlay, and the canonical row of the same height
// names a block of another branch.
type payloadAncestors struct {
	tx     kv.Tx
	cfg    *params.ChainConfig
	staged func(hash types.Hash) *block.Header // nil when nothing is staged
}

// header returns the header whose Engine API hash is hash, nil if this node
// does not have it.
func (p payloadAncestors) header(hash types.Hash, number uint64) *block.Header {
	if p.staged != nil {
		if h := p.staged(hash); h != nil {
			return h
		}
	}
	if h := rawdb.ReadHeader(p.tx, hash, number); h != nil {
		return h
	}
	// The stored hash of a canonical block can differ from its Engine API hash.
	stored, err := rawdb.ReadCanonicalHash(p.tx, number)
	if err != nil || stored == (types.Hash{}) || stored == hash {
		return nil
	}
	if h := rawdb.ReadHeader(p.tx, stored, number); h != nil && ethCompatibleHeaderHash(h, p.cfg) == hash {
		return h
	}
	return nil
}

// freezerBlockHashes answers BLOCKHASH from the canonical rows, and where the
// database has none from the stored hashes of the header freezer. A branch that
// is not canonical is walked by hash down to the first block that one of the two
// has. After a reorg below the freezer's head they hold different branches: a
// branch that meets the freezer is answered by the freezer alone from there.
type freezerBlockHashes struct {
	ref       *block.Header
	reader    headerHashReader
	ancestors payloadAncestors

	mu sync.Mutex
	// branch[i] is the hash of block ref-1-i; the last one is canonical once
	// joined is set.
	branch []types.Hash
	joined bool
	frozen bool // the branch met the freezer where there is no canonical row
	err    error
}

// blockHashSource answers BLOCKHASH; Err says whether a hash was missing.
type blockHashSource interface {
	Get(n uint64) types.Hash
	Err() error
}

// newFreezerBlockHashes returns the source for ref. onCanonical says that ref
// extends the canonical head, so that no branch has to be walked.
func newFreezerBlockHashes(ref *block.Header, reader headerHashReader, ancestors payloadAncestors, onCanonical bool) *freezerBlockHashes {
	return &freezerBlockHashes{ref: ref, reader: reader, ancestors: ancestors, branch: []types.Hash{ref.ParentHash}, joined: onCanonical}
}

// canonical returns the hash of block n below the point where the branch joined,
// and whether it is the freezer's.
func (f *freezerBlockHashes) canonical(n uint64) (hash types.Hash, frozen bool) {
	if !f.frozen {
		// The row first: after a reorg below the freezer's head the freezer
		// still holds the abandoned branch. A failed read is no answer either.
		hash, err := rawdb.ReadCanonicalHash(f.ancestors.tx, n)
		if err != nil || hash != (types.Hash{}) {
			return hash, false
		}
	}
	if h, err := f.reader.ReadHeader(n); err == nil && h != nil {
		return h.Hash(), true
	}
	return types.Hash{}, false
}

// join reports whether hash is block n of the canonical rows or of the freezer,
// and remembers which.
func (f *freezerBlockHashes) join(hash types.Hash, n uint64) bool {
	stored, frozen := f.canonical(n)
	if stored == (types.Hash{}) {
		return false
	}
	if stored != hash {
		h := rawdb.ReadHeader(f.ancestors.tx, stored, n)
		if h == nil || ethCompatibleHeaderHash(h, f.ancestors.cfg) != hash {
			return false
		}
	}
	f.joined, f.frozen = true, frozen
	return true
}

// Err returns the first hash that could not be found, wrapped in
// ErrAncestorHashUnknown, or nil.
func (f *freezerBlockHashes) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// Get returns the hash of block n: zero outside the window, and zero with Err
// set when it is inside and unknown.
func (f *freezerBlockHashes) Get(n uint64) types.Hash {
	f.mu.Lock()
	defer f.mu.Unlock()
	num := f.ref.Number.Uint64()
	if n >= num || num-n > 256 {
		return types.Hash{}
	}
	idx := num - 1 - n
	for !f.joined && uint64(len(f.branch)) <= idx {
		last := uint64(len(f.branch)) - 1
		hash, number := f.branch[last], num-1-last
		if f.join(hash, number) {
			break
		}
		h := f.ancestors.header(hash, number)
		if h == nil {
			return f.fail(n, fmt.Sprintf("header %d (%x) of the branch not found", number, hash[:8]))
		}
		f.branch = append(f.branch, h.ParentHash)
	}
	if idx < uint64(len(f.branch)) && f.branch[idx] != (types.Hash{}) {
		return f.branch[idx]
	}
	if hash, _ := f.canonical(n); hash != (types.Hash{}) {
		return hash
	}
	return f.fail(n, "neither the header freezer nor a canonical row has it")
}

func (f *freezerBlockHashes) fail(n uint64, why string) types.Hash {
	if f.err == nil {
		f.err = fmt.Errorf("%w: BLOCKHASH(%d): %s", internalcore.ErrAncestorHashUnknown, n, why)
	}
	return types.Hash{}
}

// noPayloadVerdict reports, and tells the operator, that err comes from a header
// this node lacks: it says nothing about the payload.
func noPayloadVerdict(err error) bool {
	if !errors.Is(err, internalcore.ErrAncestorHashUnknown) {
		return false
	}
	internalcore.ReportAncestorHashUnknown("newPayload", err)
	return true
}
