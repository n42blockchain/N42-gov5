// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Header links, profile 1 only. The walk below the committed-head marker needs the
// height and the parent of every block on its way. Where a header is missing there,
// or that of the highest verified commit, the block is fetched by its hash
// (commit_ask.go), and its height and parent are kept here in memory. Nothing is
// written to the database and nothing is executed.
//
// A link answers the walk and the placing of a commit, nothing else. It says neither
// that the block is stored nor that it was imported: the lock's block, the votes'
// own conditions and the build do not read it. A conflict found through a link is
// the same alarm as one found through a stored header.
//
// A link that is needed is always taken: no wait can depend on room for it. When there
// are many, those go whose header is stored by now, and those the marker has passed and no
// open question reaches. The rest are blocks between the marker and verified commits that
// are not here, so their number is bounded by how far this member is behind. After a
// restart they are asked for again.

package hotstuff

import (
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// maxHeaderLinks is the number of links from which on those of no use are given up, and of
// first requests remembered.
const maxHeaderLinks = 1024

type headerLink struct {
	num    uint64
	parent types.Hash
}

// headerLinks is guarded by the engine mutex.
type headerLinks struct {
	known map[types.Hash]headerLink
	// asked: the blocks whose first request was logged.
	asked map[types.Hash]struct{}
	// kept: how many were left when some were given up last.
	kept int
}

// headerOrLink is the stored header's height and parent, or else the link's. Caller
// must hold e.mu.
func (e *ConsensusEngine) headerOrLink(h types.Hash) (num uint64, parent types.Hash, ok bool) {
	if num, parent, ok = e.ch.chain.HeaderInfo(h); ok {
		return num, parent, true
	}
	l, ok := e.ch.links.known[h]
	return l.num, l.parent, ok
}

// parentForWalk is headParentOrStored falling back to the links. Caller must hold
// e.mu.
func (e *ConsensusEngine) parentForWalk(h types.Hash) (types.Hash, bool) {
	if p, ok := e.headParentOrStored(h); ok {
		return p, true
	}
	l, ok := e.ch.links.known[h]
	return l.parent, ok
}

// askForHeader adds h to the blocks to fetch, unless no link can be taken any more.
// num is its height, 0 if not known. Caller must hold e.mu.
func (e *ConsensusEngine) askForHeader(need []types.Hash, h types.Hash, num uint64) []types.Hash {
	l := &e.ch.links
	if _, ok := l.asked[h]; !ok {
		if len(l.asked) >= maxHeaderLinks {
			clear(l.asked) // those still missing are asked for again
		}
		if l.asked == nil {
			l.asked = make(map[types.Hash]struct{})
		}
		l.asked[h] = struct{}{}
		log.Info("hotstuff: a header the committed head rule needs is missing, its block is fetched", "block", h, "number", num)
	}
	return append(need, h)
}

// NotifyCommittedHeader implements sync.CommittedHeaderNotifier.
func (s *Service) NotifyCommittedHeader(header block.IHeader) {
	hdr, ok := header.(*block.Header)
	if ce := s.consensusEngine(); ok && hdr != nil && ce != nil {
		ce.takeHeaderLink(hdr)
	}
}

// takeHeaderLink takes the header of a block at or below the marker that the walk
// asked for: the one at a gap, at its height, or a verified commit. The
// hash is computed here, so whoever sent the header chose neither height nor parent.
func (e *ConsensusEngine) takeHeaderLink(hdr *block.Header) { e.takeHeader(hdr, false) }

// takeHeader is takeHeaderLink that with above also takes a header above the marker:
// of a verified commit, or one that was asked for below it. It returns the block's hash, ok if the header can be used.
func (e *ConsensusEngine) takeHeader(hdr *block.Header, above bool) (h types.Hash, ok bool) {
	if hdr.Number == nil || !hdr.Number.IsUint64() || hdr.ParentHash == (types.Hash{}) {
		return h, false
	}
	h = block.CopyHeader(hdr).Hash()
	num := hdr.Number.Uint64()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil || h == (types.Hash{}) {
		return h, false
	}
	atGap := h == e.ch.gap && num == e.ch.gapNum
	if late, lateNum := e.lateGap(); h == late && num == lateNum {
		atGap = true
	}
	l := &e.ch.links
	_, waits := e.ch.waiting.index[h]
	_, asked := l.asked[h]
	if !atGap && !waits && h != e.ch.aboveMarker && !(above && asked) {
		return h, true
	}
	if _, _, known := e.headerOrLink(h); known {
		return h, true
	}
	if markerNum, _, _, err := e.readMarker(); err != nil || num > markerNum && !above {
		return h, true
	}
	if l.known == nil {
		l.known = make(map[types.Hash]headerLink)
	}
	if len(l.known) >= max(maxHeaderLinks, 2*l.kept) {
		e.dropLinks()
	}
	delete(l.asked, h)
	l.known[h] = headerLink{num: num, parent: hdr.ParentHash}
	if h == e.ch.gap {
		e.ch.gap = types.Hash{}
	}
	e.committedHead() // goes on with the walk, up to the next gap
	e.proveFork()
	e.retryCommittedHeadWaits("header link")
	log.Info("hotstuff: took the height and parent of a missing header from its fetched block", "block", h, "number", num,
		"waitEnded", e.ch.gap == (types.Hash{}) && e.ch.aboveMarker == (types.Hash{}) && len(e.ch.waiting.list) == 0 && e.ch.forked == (types.Hash{}))
	return h, true
}

// dropLinks gives up the links that are of no use any more. Caller must hold e.mu.
func (e *ConsensusEngine) dropLinks() {
	c := &e.ch
	markerNum, _, present, err := e.readMarker()
	if err != nil || !present {
		return
	}
	// Below the marker the walks go down to the lowest commit, or certificate held, that is
	// compared there. Two chains found: everything stays for the evidence.
	lowest := markerNum
	if c.gap != (types.Hash{}) {
		lowest = min(lowest, c.gapNum)
	}
	open := []types.Hash{c.aboveMarker, c.src.known.hash, c.slot.BlockHash, e.roundState.LockedQC().BlockHash, e.roundState.LastCommittedQC().BlockHash}
	for _, w := range c.waiting.list {
		open = append(open, w.hash)
	}
	for _, h := range open {
		if n, _, ok := e.headerOrLink(h); ok && h != (types.Hash{}) {
			lowest = min(lowest, n)
		}
	}
	if c.forked != (types.Hash{}) || c.src.conflict != nil || e.others.Load() != nil {
		lowest = 0
	}
	for h, l := range c.links.known {
		if _, _, stored := c.chain.HeaderInfo(h); stored || l.num < lowest {
			delete(c.links.known, h)
		}
	}
	c.links.kept = len(c.links.known)
	log.Info("hotstuff: header links of no use any more were given up", "kept", c.links.kept)
}
