// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The commits known here, and a block that another verified certificate names, profile 1
// only.
//
// Such a block is fetched to find its place. The vote rule gets its header first, whatever
// its height: two chains are found by it, and the block is not imported. A commit whose
// place is not known holds nothing: it may be on the same chain, and a member that catches
// up has to go on. It is kept and its header is asked for, and the two are compared once it
// has its place. A block that has no place itself is held while a commit has one and is not
// executed: its import would execute the blocks up to it. Its missing headers are asked
// for, so it gets its place.

package hotstuff

import (
	"slices"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// openCommits are the commits the vote rule holds, without h and the marker. Caller must
// hold e.mu.
func (e *ConsensusEngine) openCommits(h, marker types.Hash) (open []waitingCommit) {
	for _, c := range append(slices.Clone(e.ch.waiting.list), waitingCommit{hash: e.ch.aboveMarker, view: e.ch.aboveView}) {
		if c.hash != (types.Hash{}) && c.hash != h && c.hash != marker {
			open = append(open, c)
		}
	}
	return open
}

// notOnOneChain returns the commits of open that are shown to stand on the marker, while h
// is neither shown to stand on them nor to be below them. If h stands on the marker too,
// these are two chains. Caller must hold e.mu.
func (e *ConsensusEngine) notOnOneChain(h, marker types.Hash, markerNum uint64, open []waitingCommit) []waitingCommit {
	if len(open) == 0 {
		return nil
	}
	placed, above := e.standOn(marker, open, markerNum), e.standOn(h, open, markerNum)
	open = slices.DeleteFunc(open, func(c waitingCommit) bool { return !placed[c.hash] || above[c.hash] })
	return e.followDown(h, open, markerNum)
}

// followDown follows the known links from h down to the marker, at most chMaxWalk of them,
// and returns the commits of open that were not met. Caller must hold e.mu.
func (e *ConsensusEngine) followDown(h types.Hash, open []waitingCommit, markerNum uint64) (rest []waitingCommit) {
	rest = slices.Clone(open)
	for steps := 0; len(rest) > 0 && steps <= chMaxWalk; steps++ {
		rest = slices.DeleteFunc(rest, func(c waitingCommit) bool { return c.hash == h })
		n, parent, ok := e.headerOrLink(h)
		if ok && n <= markerNum {
			break
		}
		if !ok {
			if parent, ok = e.headParent(h); !ok {
				break
			}
		}
		h = parent
	}
	return rest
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
	rest := e.notOnOneChain(h, marker, num, open)
	if len(rest) == 0 {
		return false, false
	}
	log.Info("hotstuff: a fetched block is not shown to be on the chain of a known commit, it is not imported yet",
		"block", h, "number", hdr.Number, "commit", rest[0].hash, "commitView", rest[0].view)
	return true, !e.standsOn(h, marker)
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
