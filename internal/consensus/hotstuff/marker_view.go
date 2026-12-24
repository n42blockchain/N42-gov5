// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The view that the committed-head marker counts with, profile 1 only.
//
// It is the view of a verified CommitQC: of the marker's own block, or, where none of that
// is at hand, of a later block whose headers lead down to the marker. A member that joined
// from a snapshot has the certificate of the snapshot for that. The view in the marker's
// header is never taken for it: the block can have been committed in a later one.
//
// Where no such certificate is here the view is not known. A verified commit without a
// header may then be below the marker or above it, so it holds the votes. One of three
// things ends that: its header, a certificate that covers the marker, or its hash among the
// headers below the marker. All three are asked for, and the log says what an operator can
// do. It is no fork and no halt.

package hotstuff

import (
	"errors"
	"fmt"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// markerCover is what is known of the commit of one marker.
type markerCover struct {
	marker types.Hash
	own    ViewNumber // of a certificate of its block
	later  ViewNumber // the highest one of a later block on it
}

// snapshotCommit is the certificate that a member joined with. on are the blocks it covers:
// its own block and those below it down to the block of the join. The headers between are
// links (header_links.go), so that a commit of one of these blocks has its place.
type snapshotCommit struct {
	view ViewNumber
	on   map[types.Hash]struct{}
}

// unknownMarker is a commit that holds the votes while the view of the marker is not known,
// and since when.
type unknownMarker struct {
	commit, marker types.Hash
	since          time.Time
}

// coverOf is what is known of marker, begun anew when the marker moved. Caller must hold e.mu.
func (e *ConsensusEngine) coverOf(marker types.Hash) *markerCover {
	c := &e.ch.cover
	if c.marker != marker {
		*c = markerCover{marker: marker}
		if _, ok := e.ch.snapshot.on[marker]; ok {
			c.later = e.ch.snapshot.view
		}
	}
	certs := []waitingCommit{{hash: e.persistedCommitted.BlockHash, view: e.persistedCommitted.View}, e.ch.src.knownCommit()}
	if qc := e.roundState.LastCommittedQC(); qc != nil {
		certs = append(certs, waitingCommit{hash: qc.BlockHash, view: qc.View})
	}
	for _, q := range certs {
		if q.hash == marker {
			c.own = max(c.own, q.view)
		}
	}
	return c
}

func (s *commitSources) knownCommit() waitingCommit {
	return waitingCommit{hash: s.known.hash, view: s.known.view}
}

// markerCommitView is the view the marker counts with, 0 if it is not known. The own
// certificate comes first: a commit of a view between that and a later certificate is above
// the marker, and the headers of the later one show whether it is on that chain
// (passedOver). Caller must hold e.mu.
func (e *ConsensusEngine) markerCommitView() ViewNumber {
	if e.ch.chain == nil {
		return 0
	}
	_, marker, present, err := e.readMarker()
	if err != nil || !present {
		return 0
	}
	c := e.coverOf(marker)
	if c.own != 0 {
		return c.own
	}
	return c.later
}

// noteCover takes the highest commit for the marker when its headers were followed down to
// it. Caller must hold e.mu.
func (e *ConsensusEngine) noteCover(marker types.Hash) {
	if k := e.ch.src.known; k.hash == e.ch.aboveMarker && e.ch.aboveWalk.next == marker {
		c := e.coverOf(marker)
		c.later = max(c.later, k.view)
	}
}

// heldWithoutView returns the lowest commit without a header that holds the votes while the
// view of the marker is not known. Caller must hold e.mu.
func (e *ConsensusEngine) heldWithoutView() (c waitingCommit, marker types.Hash, held bool) {
	if !e.profile1() || e.ch.chain == nil || e.ch.forked != (types.Hash{}) {
		return c, marker, false
	}
	_, marker, present, err := e.readMarker()
	if err != nil || !present {
		return c, marker, false
	}
	for _, c := range e.openCommits(types.Hash{}, marker) {
		if _, _, here := e.headerOrLink(c.hash); !here && !c.late {
			return c, marker, e.markerCommitView() == 0
		}
	}
	return c, marker, false
}

// notesUnknownMarker keeps since when a commit holds the votes that way. A marker that moves
// on, as in a pull, begins it anew. Caller must hold e.mu.
func (e *ConsensusEngine) notesUnknownMarker() {
	c, marker, held := e.heldWithoutView()
	if u := &e.ch.unknown; !held {
		*u = unknownMarker{}
	} else if u.commit != c.hash || u.marker != marker {
		*u = unknownMarker{c.hash, marker, time.Now()}
	}
}

func (e *ConsensusEngine) holdsWithoutView() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, _, held := e.heldWithoutView()
	return held
}

// asksForMarkerView reports whether the peers are asked for a certificate that covers the
// marker: a commit holds the votes that way since the last round.
func (e *ConsensusEngine) asksForMarkerView() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	u := e.ch.unknown
	return u.commit != (types.Hash{}) && time.Since(u.since) >= commitAskInterval
}

// sayUnknownMarker names both blocks and the remedy once that has lasted. Caller must hold
// e.mu.
func (e *ConsensusEngine) sayUnknownMarker() bool {
	u := e.ch.unknown
	if u.commit == (types.Hash{}) || time.Since(u.since) < holdLogEvery {
		return false
	}
	num, _, _, _ := e.readMarker()
	log.Error("hotstuff: a verified commit has no header here, and no certificate here covers the committed head, so it is not known which of the two is the later one; no vote is given. The header, a certificate and the headers below the committed head are asked for. If none comes, install again from a snapshot that carries a commit certificate for its block",
		"commit", u.commit, "commitView", e.commitView(u.commit), "committedHead", u.marker, "number", num, "since", u.since)
	return true
}

// SetSnapshotCommit gives the CommitQC that a member joined with and the headers from its
// block down to the child of the block of the join, highest first. They are only used for
// the view of the marker. Call before Start.
func (s *Service) SetSnapshotCommit(qc *QuorumCertificate, headers []*block.Header) {
	s.snapshotQC, s.snapshotHeaders = qc, headers
}

func (s *Service) takeSnapshotCommit(ce *ConsensusEngine) {
	if s.snapshotQC == nil || !ce.isProfile1() {
		return
	}
	if err := ce.takeSnapshotCommit(s.snapshotQC, s.snapshotHeaders); err != nil {
		log.Error("hotstuff: the certificate of the snapshot is not used", "view", s.snapshotQC.View, "block", s.snapshotQC.BlockHash, "err", err)
	}
}

func (e *ConsensusEngine) takeSnapshotCommit(qc *QuorumCertificate, headers []*block.Header) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkCommitQCLocked(qc); err != nil {
		return err
	}
	if len(headers) == 0 {
		return errors.New("no header")
	}
	on, next := make(map[types.Hash]struct{}, len(headers)+1), qc.BlockHash
	for i, h := range headers {
		if got := block.CopyHeader(h).Hash(); got != next {
			return fmt.Errorf("header %d is %x, want %x", i, got, next)
		}
		if h.Number == nil || !h.Number.IsUint64() {
			return fmt.Errorf("header %d has no number", i)
		}
		on[next], next = struct{}{}, h.ParentHash
	}
	on[next] = struct{}{}
	if e.ch.chain != nil && e.canonicalHeadIn(on) {
		if e.ch.links.known == nil {
			e.ch.links.known = make(map[types.Hash]headerLink)
		}
		at := qc.BlockHash
		for _, h := range headers {
			e.ch.links.known[at] = headerLink{num: h.Number.Uint64(), parent: h.ParentHash}
			at = h.ParentHash
		}
	}
	e.ch.snapshot = snapshotCommit{view: qc.View, on: on}
	e.ch.cover = markerCover{}
	return nil
}

// canonicalHeadIn reports whether the marker is one of blocks. Caller must hold e.mu.
func (e *ConsensusEngine) canonicalHeadIn(blocks map[types.Hash]struct{}) bool {
	_, ok := blocks[e.canonicalHeadHash()]
	return ok
}
