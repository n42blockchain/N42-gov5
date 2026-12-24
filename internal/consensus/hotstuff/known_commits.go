// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The commits known here and not executed yet, and a block that another verified
// certificate names, profile 1 only.
//
// Such a block is fetched to find its place. The vote rule gets its header first, whatever
// its height: two chains are found by it, and the block is not imported. It is imported if
// it is shown to stand on every commit that was known before it, or is an ancestor of one,
// or if those are executed already. Until then the member asks again every few seconds: for
// the header of the other commit, and for this block.
//
// Without that order nothing would be imported where two commits come before their blocks.
// So a commit does not wait for one that became known after it with a later view.

package hotstuff

import (
	"math"
	"slices"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// headerViewReader is a CommittedChainReader that reads the view in a stored header.
type headerViewReader interface {
	HeaderView(hash types.Hash) (view ViewNumber, ok bool)
}

// HeaderView implements headerViewReader.
func (c *DBCommittedChain) HeaderView(hash types.Hash) (view ViewNumber, ok bool) {
	_ = c.db.View(c.ctx, func(tx kv.Tx) error {
		n := rawdb.ReadHeaderNumber(tx, hash)
		if n == nil {
			return nil
		}
		if hdr := rawdb.ReadHeader(tx, hash, *n); hdr != nil {
			v, _, _, err := decodeProfile1Extra(hdr.Extra)
			view, ok = v, err == nil
		}
		return nil
	})
	return view, ok
}

// markerCert is the highest view a lock on the marker had.
type markerCert struct {
	marker types.Hash
	view   ViewNumber
}

// markerView is a view not above the one the marker's block was committed in, 0 if
// nothing tells. Caller must hold e.mu.
func (e *ConsensusEngine) markerView(marker types.Hash) (view ViewNumber) {
	if c, ok := e.ch.chain.(headerViewReader); ok {
		view, _ = c.HeaderView(marker)
	}
	m := &e.ch.markerCert
	if m.marker != marker {
		*m = markerCert{marker: marker}
	}
	if lock := e.roundState.LockedQC(); lock.BlockHash == marker {
		m.view = max(m.view, lock.View) // kept when the lock moves on
	}
	return max(view, m.view)
}

// openCommits are the commits the vote rule holds that are of a later view than the
// marker's and not h. Caller must hold e.mu.
func (e *ConsensusEngine) openCommits(h, marker types.Hash) (open []waitingCommit) {
	base := e.markerView(marker)
	add := func(c waitingCommit) {
		if c.hash != (types.Hash{}) && c.hash != h && c.hash != marker && c.view > base {
			open = append(open, c)
		}
	}
	for _, c := range e.ch.waiting.list {
		add(c)
	}
	add(waitingCommit{hash: e.ch.aboveMarker, view: e.ch.aboveView})
	return open
}

// followDown follows the known links from h down to the marker, at most chMaxWalk of them,
// and returns the commits of open that were not met. reached: the marker's height was
// reached, so the rest is not on this chain. Caller must hold e.mu.
func (e *ConsensusEngine) followDown(h types.Hash, open []waitingCommit, markerNum uint64) (rest []waitingCommit, reached bool) {
	rest, _, reached = e.followOn(h, slices.Clone(open), markerNum)
	return rest, reached
}

// followOn is followDown that changes open and also returns the place reached. Caller must
// hold e.mu.
func (e *ConsensusEngine) followOn(h types.Hash, open []waitingCommit, markerNum uint64) (rest []waitingCommit, at types.Hash, reached bool) {
	for steps := 0; len(open) > 0 && steps <= chMaxWalk; steps++ {
		open = slices.DeleteFunc(open, func(c waitingCommit) bool { return c.hash == h })
		n, parent, ok := e.headerOrLink(h)
		if ok && n <= markerNum {
			return open, h, true
		}
		if !ok {
			if parent, ok = e.headParent(h); !ok {
				break
			}
		}
		h = parent
	}
	return open, h, false
}

// standOn returns the commits of open whose known links lead to h above the marker. A block
// is read once, however many of them have it in their chain. Caller must hold e.mu.
func (e *ConsensusEngine) standOn(h types.Hash, open []waitingCommit, markerNum uint64) map[types.Hash]bool {
	seen := map[types.Hash]bool{h: true} // whether it stands on h
	steps := 0
	for _, c := range open {
		var way []types.Hash
		at := c.hash
		met, known := seen[at]
		for ; !known && steps <= chMaxWalk; steps++ {
			way = append(way, at)
			n, parent, ok := e.headerOrLink(at)
			if ok && n <= markerNum {
				break
			}
			if !ok {
				if parent, ok = e.headParent(at); !ok {
					break
				}
			}
			at = parent
			met, known = seen[at]
		}
		for _, b := range way {
			seen[b] = met
		}
	}
	return seen
}

// executedHere reports whether h was executed here and its write is finished. Caller must
// hold e.mu.
func (e *ConsensusEngine) executedHere(h types.Hash) bool {
	return e.ownCommitted == h || e.importedBlocks[h] && !e.notDurable[h]
}

// foundBeside reports whether h, not the marker, is refused as a commit since two chains
// were found: one of the two verified commits, or any commit that is not shown to stand on
// the marker while the marker shows which chain is the other one. Caller must hold e.mu.
func (e *ConsensusEngine) foundBeside(h types.Hash) bool {
	c := &e.ch
	var pair []types.Hash
	if c.forked != (types.Hash{}) {
		pair = append(pair, c.forked, c.fork.b)
	}
	switch {
	case h == e.canonicalHeadHash():
		return false
	case slices.Contains(c.refused, h) || slices.Contains(pair, h):
		return true
	case c.src.conflict != nil:
		pair = append(pair, c.src.known.hash, e.highestLock().BlockHash)
	case len(c.refused) != 0:
		pair = append(pair, c.refused...)
	case !c.fork.beside:
		return false
	}
	_, marker, present, err := e.readMarker()
	return err != nil || !present || !slices.ContainsFunc(pair, e.onOtherChain) || e.onOtherChain(h) || !e.standsOn(h, marker)
}

// HoldCommittedBlock takes the header of a block that was fetched for a verified commit and
// reports whether the block is not to be imported. follow: its place is not known, so the
// blocks up to it are asked for.
func (e *ConsensusEngine) HoldCommittedBlock(hdr *block.Header) (hold, follow bool) {
	h, taken := e.takeHeader(hdr, true)
	if !taken {
		return false, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.foundBeside(h) {
		return true, false
	}
	num, marker, present, err := e.readMarker()
	if err != nil || !present {
		return false, false
	}
	open := slices.DeleteFunc(e.openCommits(h, marker), func(c waitingCommit) bool { return e.executedHere(c.hash) })
	// The first commit that needs the block, itself or one above it, does not wait for a
	// commit that became known later with a later view.
	first := ViewNumber(math.MaxUint64)
	if at, view, late := e.heldCommit(h); at && !late {
		first = view
	}
	above := e.standOn(h, open, num)
	open = slices.DeleteFunc(open, func(c waitingCommit) bool {
		if !above[c.hash] {
			return false
		}
		if _, _, late := e.heldCommit(c.hash); !late {
			first = min(first, c.view)
		}
		return true // h is its ancestor
	})
	open = slices.DeleteFunc(open, func(c waitingCommit) bool { return c.view > first })
	rest, reached := e.followDown(hdr.ParentHash, open, num)
	reached = reached || hdr.Number.Uint64() <= num+1 // the parent is at the marker's height
	if len(rest) == 0 {
		return false, false
	}
	log.Info("hotstuff: a fetched block is not shown to stand on a commit known before it, it is not imported yet",
		"block", h, "number", hdr.Number, "commit", rest[0].hash, "commitView", rest[0].view)
	return true, !reached
}

// heldCommit reports whether the vote rule holds h as a commit, its view, and whether a
// commit of a later view was known before it. Caller must hold e.mu.
func (e *ConsensusEngine) heldCommit(h types.Hash) (held bool, view ViewNumber, late bool) {
	if h != (types.Hash{}) && h == e.ch.aboveMarker {
		return true, e.ch.aboveView, false
	}
	for _, c := range e.ch.waiting.list {
		if c.hash == h {
			return true, c.view, c.late
		}
	}
	return false, 0, false
}

// onlyLinked reports whether of h, above the marker, nothing but the header is here, as a
// link: its block is still to be imported. Caller must hold e.mu.
func (e *ConsensusEngine) onlyLinked(h types.Hash) bool {
	l, linked := e.ch.links.known[h]
	if !linked {
		return false
	}
	if _, _, stored := e.ch.chain.HeaderInfo(h); stored {
		return false
	}
	num, _, present, err := e.readMarker()
	return err == nil && present && l.num > num
}

// missingLink is the first block below h, above the marker, whose header is not here, if h
// is held back (onlyLinked). Its header may show where h stands. Caller must hold e.mu.
func (e *ConsensusEngine) missingLink(h types.Hash) types.Hash {
	if !e.onlyLinked(h) {
		return types.Hash{}
	}
	num, _, _, err := e.readMarker()
	if err != nil {
		return types.Hash{}
	}
	for steps := 0; steps <= chMaxWalk; steps++ {
		n, parent, ok := e.headerOrLink(h)
		if !ok {
			return h
		}
		if n <= num+1 {
			break // its parent is at the marker's height
		}
		h = parent
	}
	return types.Hash{}
}

// HoldCommittedBlock implements sync.CommittedBlockHolder.
func (s *Service) HoldCommittedBlock(header block.IHeader) (hold, follow bool) {
	hdr, ok := header.(*block.Header)
	if ce := s.consensusEngine(); ok && hdr != nil && ce != nil {
		return ce.HoldCommittedBlock(hdr)
	}
	return false, false
}
