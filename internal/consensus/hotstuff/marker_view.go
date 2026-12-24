// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The view that the committed-head marker counts with, profile 1 only.
//
// It is the view of a verified CommitQC of the marker's own block, the lowest one if there
// are several. Only while none of these is at hand, the highest one of a later block whose
// headers lead down to the marker stands in for it. A member that joined from a snapshot has
// the certificate of the snapshot for that, which is a known commit besides. The view in the
// marker's header is never taken for it: the block can have been committed in a later one.
//
// Where no such certificate is here the view is not known. A verified commit without a
// header may then be below the marker or above it, so it holds the votes. One of three
// things ends that: its header, a certificate that covers the marker, or its hash among the
// headers below the marker. All three are asked for, and the log says what an operator can
// do. It is no fork and no halt.

package hotstuff

import (
	"slices"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// markerCover is what is known of the commit of one marker.
type markerCover struct {
	marker types.Hash
	own    ViewNumber // the lowest one of a certificate of its block
	later  coverView
}

// coverView is the highest certificate of a later block on the marker: its block and view. It
// stands in for the marker's own view where commits without a place are sorted, and is never
// a certificate of the marker.
type coverView struct {
	by   types.Hash
	view ViewNumber
}

// snapshotCommit is the certificate that a member joined with. on are the blocks it covers:
// its own block and those below it down to the block of the join.
type snapshotCommit struct {
	cert coverView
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
			c.later = e.ch.snapshot.cert
		}
	}
	if v := e.ownViews(marker).low; v != 0 && (c.own == 0 || v < c.own) {
		c.own = v
	}
	return c
}

// markerCommitView is the view the marker counts with, 0 if it is not known. The own
// certificate comes first: a commit of a view between that and a later certificate is above
// the marker, and the headers of the later one show whether it is on that chain
// (later_certificate.go). Caller must hold e.mu.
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
	return c.later.view
}

// noteCover takes the highest commit for the marker when its headers were followed down to
// it. Caller must hold e.mu.
func (e *ConsensusEngine) noteCover(marker types.Hash) {
	if k := e.ch.src.known; k.hash == e.ch.aboveMarker && e.ch.aboveWalk.next == marker {
		if c := e.coverOf(marker); k.view > c.later.view {
			c.later = coverView{k.hash, k.view}
		}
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
// block down to the child of the block of the join, highest first. Call before Start.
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

// takeSnapshotCommit makes the certificate a known commit like any other until the marker is
// above its block, at each start. With its headers whole down to the marker it has its place
// and no vote waits for it. With a header missing it is a commit with a gap below it.
func (e *ConsensusEngine) takeSnapshotCommit(qc *QuorumCertificate, headers []*block.Header) error {
	links := boundLinks(qc.BlockHash, headers)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkCommitQCLocked(qc); err != nil {
		return err
	}
	if e.ch.chain == nil {
		return nil
	}
	on := map[types.Hash]struct{}{qc.BlockHash: {}}
	for _, l := range links {
		on[l.parent] = struct{}{}
	}
	e.ch.snapshot, e.ch.cover = snapshotCommit{cert: coverView{qc.BlockHash, qc.View}, on: on}, markerCover{}
	n, _, placed := e.ch.chain.HeaderInfo(qc.BlockHash)
	if top, linked := links[qc.BlockHash]; !placed && linked {
		n, placed = top.num, true
	}
	if num, _, present, err := e.readMarker(); err == nil && present && placed && num > n {
		return nil // passed
	}
	if e.ch.links.known == nil {
		e.ch.links.known = make(map[types.Hash]headerLink)
	}
	for h, l := range links {
		e.ch.links.known[h] = l
	}
	e.noteCommitted(qc)
	return nil
}

// boundLinks are the links of the headers from top down, as far as each one is the parent
// of the one before by its hash and height.
func boundLinks(top types.Hash, headers []*block.Header) map[types.Hash]headerLink {
	links := make(map[types.Hash]headerLink, len(headers))
	next, num := top, uint64(0)
	for i, h := range headers {
		if h == nil || h.Number == nil || !h.Number.IsUint64() || block.CopyHeader(h).Hash() != next || i > 0 && h.Number.Uint64()+1 != num {
			break
		}
		num = h.Number.Uint64()
		links[next] = headerLink{num: num, parent: h.ParentHash}
		next = h.ParentHash
	}
	return links
}

// maxNotedCommits bounds the commits whose views are kept.
const maxNotedCommits = 1024

// commitViews are the lowest and the highest view of the verified CommitQCs of one block,
// each its own certificate's, never one that stands in for it (markerCover.later).
type commitViews struct {
	low, high ViewNumber
}

// notedCommits are the views of the commits noted last, by block. A later certificate never
// replaces the lowest view. The marker can come to a block long after its certificate, and
// the vote rule has let go of the commit then.
type notedCommits struct {
	views   map[types.Hash]commitViews
	order   []types.Hash
	changes uint64
}

// widens reports whether view is outside the views known of h.
func (n *notedCommits) widens(h types.Hash, view ViewNumber) bool {
	v, ok := n.views[h]
	return !ok || view < v.low || view > v.high
}

// note keeps view for h. Past the bound the oldest block goes that held does not name.
func (n *notedCommits) note(h types.Hash, view ViewNumber, held func(types.Hash) bool) {
	if !n.widens(h, view) {
		return
	}
	n.changes++
	v, ok := n.views[h]
	if !ok {
		if n.views == nil {
			n.views = make(map[types.Hash]commitViews)
		}
		if len(n.order) >= maxNotedCommits {
			i := max(0, slices.IndexFunc(n.order, func(o types.Hash) bool { return !held(o) }))
			delete(n.views, n.order[i])
			n.order = slices.Delete(n.order, i, i+1)
		}
		n.order = append(n.order, h)
		v = commitViews{view, view}
	}
	n.views[h] = commitViews{min(v.low, view), max(v.high, view)}
}
