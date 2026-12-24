// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The blocks of a pulled range, each compared just before it is executed, profile 1 only.
//
// The committed head follows a pull at its next commit, so the commit's own comparison
// comes after the blocks were executed. Here a block is compared before that with the
// highest known commit whose header is here: up to its height with the chain that its
// headers show below it, above it by the pulled chain's own block at that height. Nothing
// at or above that height is executed when the two differ. Where a header is missing the
// blocks below that height go on, since the commit may be on their chain. So blocks of
// another chain can have been executed below it: the halt names the lowest and the highest.
//
// The pull waits for the engine mutex with the chain lock held. Nothing that holds the
// engine mutex waits for the chain lock.

package hotstuff

import (
	"errors"
	"fmt"
	"slices"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

var (
	errPullHalted = errors.New("hotstuff: this member is halted, no pulled block is executed")
	errPullBeside = errors.New("hotstuff: the pulled chain is not shown to be the one of a known commit")
)

// maxPulledHashes is how many of the last pulled blocks are kept by hash. The older ones
// are stored.
const maxPulledHashes = 1024

// pulledBlocks are blocks that a pull may execute, each the child of the one before, and
// what is known of the chain they are compared with. Guarded by the engine mutex.
type pulledBlocks struct {
	from, to uint64
	last     []types.Hash // the highest ones, up to to

	commit types.Hash            // the commit compared with
	chain  map[uint64]types.Hash // its chain, as far down as its headers are here
	next   types.Hash            // the block to go on at, below chain
	nextAt uint64
}

func (p *pulledBlocks) top() (h types.Hash) {
	if n := len(p.last); n > 0 {
		h = p.last[n-1]
	}
	return h
}

// at is the pulled block at height n.
func (p *pulledBlocks) at(n uint64) (types.Hash, bool) {
	if len(p.last) == 0 || n > p.to || p.to-n >= uint64(len(p.last)) {
		return types.Hash{}, false
	}
	return p.last[uint64(len(p.last))-1-(p.to-n)], true
}

func (p *pulledBlocks) add(h, parent types.Hash, num uint64) {
	if len(p.last) == 0 || p.top() != parent {
		p.from, p.last = num, nil
	}
	if len(p.last) >= 2*maxPulledHashes {
		p.last = slices.Clone(p.last[len(p.last)-maxPulledHashes:])
	}
	p.last, p.to = append(p.last, h), num
}

// String is the line of a halt about them, empty before the first pull.
func (p *pulledBlocks) String() string {
	if len(p.last) == 0 {
		return ""
	}
	return fmt.Sprintf("\nexecuted in the last pull: number %d to %d, last block %s; they may not belong to the chain of this member",
		p.from, p.to, p.top().Hex())
}

// commitAt is the block at height n of the chain of the commit c, which is at height num.
// Caller must hold e.mu.
func (e *ConsensusEngine) commitAt(c types.Hash, num, n uint64) (types.Hash, bool) {
	p := &e.ch.pulled
	if p.commit != c {
		p.commit, p.chain, p.next, p.nextAt = c, make(map[uint64]types.Hash), c, num
	}
	for steps := 0; p.nextAt >= n && steps <= chMaxWalk; steps++ {
		p.chain[p.nextAt] = p.next // its child names it, its own header need not be here
		got, parent, ok := e.headerOrLink(p.next)
		if !ok || got != p.nextAt || got == 0 {
			break
		}
		p.next, p.nextAt = parent, got-1
	}
	h, ok := p.chain[n]
	return h, ok
}

// pulledAt is the block at height n on the chain of parent, whose child is at height num.
// Caller must hold e.mu.
func (e *ConsensusEngine) pulledAt(parent types.Hash, num, n uint64) (types.Hash, bool) {
	h, at := parent, num-1
	if p := &e.ch.pulled; len(p.last) > 0 && p.top() == parent {
		if got, ok := p.at(n); ok {
			return got, true
		}
		h, at = p.last[0], p.to+1-uint64(len(p.last))
	}
	for steps := 0; at > n && steps <= chMaxWalk; steps++ {
		_, up, ok := e.headerOrLink(h)
		if !ok {
			return types.Hash{}, false
		}
		h, at = up, at-1
	}
	return h, at == n
}

// takePulled reports, with a nil error, that the block may be executed. top is a block of
// the pulled chain at or below one that a verified CommitQC names, zero if none is known:
// with it a difference is two commits on two chains, and the member halts.
func (e *ConsensusEngine) takePulled(hdr *block.Header, top types.Hash) error {
	if hdr.Number == nil || !hdr.Number.IsUint64() || hdr.Number.IsZero() {
		return nil // refused by the import
	}
	h, num := block.CopyHeader(hdr).Hash(), hdr.Number.Uint64()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil {
		return nil
	}
	markerNum, marker, _, err := e.readMarker()
	if err != nil {
		return err
	}
	var known waitingCommit
	for _, c := range e.openCommits(types.Hash{}, marker) {
		if n, _, ok := e.headerOrLink(c.hash); ok && n > max(markerNum, known.num) {
			known = c
			known.num = n
		}
	}
	if known.num != 0 {
		at := min(num, known.num)
		want, shown := e.commitAt(known.hash, known.num, at)
		got, ok := h, true
		if num > known.num {
			got, ok = e.pulledAt(hdr.ParentHash, num, at)
		}
		switch {
		case !ok:
			return fmt.Errorf("%w: the header at %d below the pulled block %d is missing", errPullBeside, at, num)
		case shown && got != want:
			e.pulledBeside(known, at, got, top)
			return fmt.Errorf("%w: commit %s at %d, pulled block %s at %d", errPullBeside, known.hash.Hex(), known.num, got.Hex(), at)
		}
	}
	e.ch.pulled.add(h, hdr.ParentHash, num)
	return nil
}

// pulledBeside records that the pulled chain has the block got at a height where the known
// commit c has another one. Which chain is the own one is not decided, so the record keeps
// c, and a start without the halt file holds the votes for it. Caller must hold e.mu.
func (e *ConsensusEngine) pulledBeside(c waitingCommit, at uint64, got, top types.Hash) {
	if e.ch.forked != (types.Hash{}) {
		return
	}
	log.Error("hotstuff: a pulled chain is beside a known commit, the pull ends",
		"committedBlock", c.hash, "committedNumber", c.num, "number", at, "pulledBlock", got, "certified", top != types.Hash{},
		"executedFrom", e.ch.pulled.from, "executedTo", e.ch.pulled.to)
	if top == (types.Hash{}) {
		return // the word of a peer
	}
	e.ch.fork.said = fmt.Sprintf("source: a pulled chain beside a known commit\ncommit: block %s view %d number %d\n"+
		"pulled chain: block %s at number %d, on the way to block %s, which a verified CommitQC names or stands on",
		c.hash.Hex(), uint64(c.view), c.num, got.Hex(), at, top.Hex())
	e.noteForkedCommit(c.hash, at, got, top)
}

// TakePulledBlock implements sync.PulledBlockTaker.
func (s *Service) TakePulledBlock(header block.IHeader, top types.Hash) (halted bool, err error) {
	hdr, ok := header.(*block.Header)
	ce := s.consensusEngine()
	if !ok || hdr == nil || ce == nil || !ce.isProfile1() {
		return false, nil
	}
	if !s.safetyHalted.Load() {
		err = ce.takePulled(hdr, top)
	}
	if s.safetyHalted.Load() { // also since the block was compared
		return true, errPullHalted
	}
	return false, err
}
