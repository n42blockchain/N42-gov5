// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"sync"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

const (
	// maxNamedBlocks bounds each of the two records of named blocks, the lowest
	// view out first. A proposal is recorded once per view near this member's
	// own, a certificate only when it verified.
	maxNamedBlocks = 1024
	// lateNameWindow is how many views back a proposal still names its block.
	lateNameWindow = lateProposalWindow
)

// nameSet holds block hashes with the highest view that named each.
type nameSet map[types.Hash]ViewNumber

// add reports whether hash is new.
func (s nameSet) add(hash types.Hash, view ViewNumber) (fresh bool) {
	if old, ok := s[hash]; ok {
		s[hash] = max(old, view)
		return false
	}
	if len(s) >= maxNamedBlocks {
		lowest, at := MaxCertView, types.Hash{}
		for h, v := range s {
			if v < lowest {
				lowest, at = v, h
			}
		}
		if view < lowest {
			return false // old history, as a range import brings it
		}
		delete(s, at)
	}
	s[hash] = view
	return true
}

// namedBlocks records the hashes of the blocks that were named: by the first
// signed proposal of a view, by a verified certificate, or by this member's own
// journal. The two kinds have room of their own: only a certificate passes the
// name on to the parent. The sync layer does that and orders the execution of
// blocks by the names (internal/sync/unnamed_gate.go).
//
// mu is a leaf lock: nothing is called with it held, and e.mu may be held or
// not. wake has room for one signal; the service passes it on.
type namedBlocks struct {
	mu        sync.Mutex
	proposed  nameSet
	certified nameSet
	first     map[ViewNumber]types.Hash // the block of a view's first proposal
	wake      chan struct{}
}

func newNamedBlocks() *namedBlocks {
	return &namedBlocks{
		proposed:  make(nameSet),
		certified: make(nameSet),
		first:     make(map[ViewNumber]types.Hash),
		wake:      make(chan struct{}, 1),
	}
}

// poke tells the service that a name or the view is new.
func (n *namedBlocks) poke() {
	if n == nil {
		return
	}
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// has reports whether the block is named, and whether by a certificate.
func (n *namedBlocks) has(hash types.Hash) (named, certified bool) {
	if n == nil {
		return false, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	_, certified = n.certified[hash]
	_, proposed := n.proposed[hash]
	return certified || proposed, certified
}

// add records a name. A block that a proposal named before is raised by a
// certificate, and that is news too.
func (n *namedBlocks) add(hash types.Hash, view ViewNumber, certified bool) {
	if n == nil || hash == (types.Hash{}) {
		return
	}
	n.mu.Lock()
	to := n.proposed
	if certified {
		to = n.certified
	}
	fresh := to.add(hash, view)
	n.mu.Unlock()
	if fresh {
		n.poke()
	}
}

// addProposal records the block of a view's first proposal; a second,
// different one names nothing. current is this member's view.
func (n *namedBlocks) addProposal(view ViewNumber, hash types.Hash, current ViewNumber) {
	if n == nil {
		return
	}
	n.mu.Lock()
	_, seen := n.first[view]
	if !seen {
		for v := range n.first {
			if v < current && current-v > lateNameWindow {
				delete(n.first, v)
			}
		}
		n.first[view] = hash
	}
	n.mu.Unlock()
	if !seen {
		n.add(hash, view, false)
	}
}

// nearViews returns C, the view this member is in, and E, the last view of the
// tenure after C's. It needs no lock; first is 0 before the view is known.
func (e *ConsensusEngine) nearViews() (first, last ViewNumber) {
	first = e.viewHint.Load()
	tenure := max(e.leaderTenure, 1)
	window := first / tenure
	if window > (MaxCertView-1)/tenure-2 {
		return first, MaxCertView - 1
	}
	return first, (window+2)*tenure - 1
}

// nameByCert records the block of a certificate that verified, now or before:
// every check of a certificate ends here, also one the cache answers, because
// the name may have been pushed out since.
func (e *ConsensusEngine) nameByCert(qc *QuorumCertificate) {
	if e.p1SetHint.Load() != nil && qc != nil && qc.View > 0 {
		e.named.add(qc.BlockHash, qc.View, true)
	}
}

// nameByProposal records the block of a proposal whose leader and signature
// were checked. One for a view that is not near yet names its block when the
// view becomes near (nameHeldProposals). Caller must hold e.mu, so that
// proposals name in the order in which the engine takes them.
func (e *ConsensusEngine) nameByProposal(p *Proposal) {
	if e.p1Set == nil {
		return
	}
	current, last := e.nearViews()
	if p.View > last || p.View < current && current-p.View > lateNameWindow {
		return
	}
	e.named.addProposal(p.View, p.BlockHash, current)
}

// nameHeldProposals names the blocks of the held proposals whose views the
// step to another view has brought near. Caller must hold e.mu.
func (e *ConsensusEngine) nameHeldProposals() {
	for _, fm := range e.futureMsgBuffer {
		if p, ok := fm.msg.Payload.(*Proposal); ok && fm.verified {
			e.nameByProposal(p)
		}
	}
}

// nameByLateProposal is nameByProposal for a view this member has left. The
// signature was checked at arrival, so this finds it in the store of good
// ones. Caller must hold e.mu.
func (e *ConsensusEngine) nameByLateProposal(p *Proposal) {
	if e.p1Set == nil || p.Proposer != e.LeaderForView(p.View, e.p1Set) {
		return
	}
	if current := e.roundState.CurrentView(); p.View >= current || current-p.View > lateNameWindow {
		return
	}
	if e.verifySender(&ConsensusMsg{Type: MsgProposal, Payload: p}) == nil {
		e.nameByProposal(p)
	}
}

// NamedBlock, CertifiedBlock, NearViews, CheckBlockSeal and WatchNamedBlocks
// implement sync.BlockNamer. None of them takes e.mu.

// NamedBlock reports whether the block was named.
func (s *Service) NamedBlock(hash types.Hash) bool {
	ce := s.consensusEngine()
	if ce == nil {
		return false
	}
	named, _ := ce.named.has(hash)
	return named
}

// ProposedIn returns the last view whose signed proposal, or this member's journal,
// named the block; false: none did.
func (s *Service) ProposedIn(hash types.Hash) (view uint64, ok bool) {
	ce := s.consensusEngine()
	if ce == nil || ce.named == nil {
		return 0, false
	}
	ce.named.mu.Lock()
	defer ce.named.mu.Unlock()
	v, ok := ce.named.proposed[hash]
	return uint64(v), ok
}

// CertifiedBlock reports whether a verified certificate named the block.
func (s *Service) CertifiedBlock(hash types.Hash) bool {
	ce := s.consensusEngine()
	if ce == nil {
		return false
	}
	_, certified := ce.named.has(hash)
	return certified
}

// NearViews returns the views in which a block that is not named may be
// executed; first is 0 while the view is not known.
func (s *Service) NearViews() (first, last uint64) {
	ce := s.consensusEngine()
	if ce == nil {
		return 0, 0
	}
	return ce.nearViews()
}

// CheckBlockProposer checks, without a signature, that the header names the
// leader of its view.
func (s *Service) CheckBlockProposer(h block.IHeader) error { return s.engine.checkBlockProposer(h) }

// LeaderIndex is the index in the fixed set of the validator that leads view;
// false on a chain without such a set.
func (s *Service) LeaderIndex(view uint64) (int, bool) { return s.engine.profile1Leader(view) }

// CheckBlockSeal checks that the header is sealed by the leader of its view.
// It needs no parent.
func (s *Service) CheckBlockSeal(h block.IHeader) error {
	hdr, ok := h.(*block.Header)
	if !ok || hdr == nil {
		return errors.New("hotstuff: not a block header")
	}
	view, _, seal, err := decodeProfile1Extra(hdr.Extra)
	if err != nil {
		return err
	}
	return s.engine.verifyProfile1Seal(hdr, view, seal)
}

// WatchNamedBlocks calls changed after a block was named or the view moved,
// never with a lock held. One call may stand for several changes. It reports
// false when there is no engine to watch. Call it once, after Start.
func (s *Service) WatchNamedBlocks(changed func()) bool {
	ce := s.consensusEngine()
	if ce == nil || ce.named == nil {
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ce.named.wake:
				changed()
			}
		}
	}()
	ce.named.poke()
	return true
}
