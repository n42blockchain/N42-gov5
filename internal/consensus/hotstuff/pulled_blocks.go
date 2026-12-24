// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Each block compared just before it is executed, whatever road it came by, profile 1 only.
// The chain's execute gate asks (internal/execute_gate.go).
//
// The committed head follows a pull at its next commit, so the commit's own comparison
// comes after the blocks were executed. Here a block is compared before that with the
// highest known commit whose header is here: up to its height with the chain that its
// headers show below it, above it by the pulled chain's own block at that height. Nothing
// at or above that height is executed when the two differ. Where a header is missing the
// blocks below that height go on, since the commit may be on their chain. So blocks of
// another chain can have been executed below it: the halt names the lowest and the highest.
//
// A pulled range whose last block is at or below a certified one is announced first: for its
// blocks a difference is two commits on two chains, and the member halts. A block that came
// otherwise is the word of a peer, or a block of a view that ended, and is refused only. A
// halted member executes nothing.
//
// A marker that was read and names no block with a header here counts as none. If the read of
// the database fails the import fails as internal, and the block is tried again.
//
// The import waits for the engine mutex with the chain lock held. Nothing that holds the
// engine mutex waits for the chain lock.

package hotstuff

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
)

// maxPulledHashes is how many of the last blocks are kept by hash. The older ones
// are stored.
const maxPulledHashes = 1024

// pulledBlocks are the last blocks let through, each the child of the one before, and
// what is known of the chain they are compared with. Guarded by the engine mutex.
type pulledBlocks struct {
	from, to uint64
	last     []types.Hash // the highest ones, up to to

	commit types.Hash            // the commit compared with
	chain  map[uint64]types.Hash // its chain, as far down as its headers are here
	next   types.Hash            // the block to go on at, below chain
	nextAt uint64

	certified map[types.Hash]struct{} // the blocks of the range announced last
	top       types.Hash              // its last one
	anchor    namedCert               // the certificate that anchors it
	cert      *QuorumCertificate      // that one, if it is here
	said      [2]types.Hash           // the commit and the block named in the last line
}

func (p *pulledBlocks) highest() (h types.Hash) {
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
	if len(p.last) > 0 && p.last[len(p.last)-1] == h {
		return // asked about twice
	}
	if len(p.last) == 0 || p.highest() != parent {
		p.from, p.last = num, nil
	}
	if len(p.last) >= 2*maxPulledHashes {
		p.last = slices.Clone(p.last[len(p.last)-maxPulledHashes:])
	}
	p.last, p.to = append(p.last, h), num
}

// String is the line of a halt about them, empty before the first one.
func (p *pulledBlocks) String() string {
	if len(p.last) == 0 {
		return ""
	}
	return fmt.Sprintf("\nlet through for execution one after the other: number %d to %d, last block %s; they may not belong to the own chain",
		p.from, p.to, p.highest().Hex())
}

// linkOf gives the height and the parent of a block whose header is known.
type linkOf func(h types.Hash) (num uint64, parent types.Hash, ok bool)

// commitAt is the block at height n of the chain of the commit c, which is at height num.
func (p *pulledBlocks) commitAt(link linkOf, c types.Hash, num, n uint64) (types.Hash, bool) {
	if p.commit != c {
		p.commit, p.chain, p.next, p.nextAt = c, make(map[uint64]types.Hash), c, num
	}
	for steps := 0; p.nextAt >= n && steps <= chMaxWalk; steps++ {
		p.chain[p.nextAt] = p.next // its child names it, its own header need not be here
		got, parent, ok := link(p.next)
		if !ok || got != p.nextAt || got == 0 {
			break
		}
		p.next, p.nextAt = parent, got-1
	}
	h, ok := p.chain[n]
	return h, ok
}

// pulledAt is the block at height n on the chain of parent, whose child is at height num.
func (p *pulledBlocks) pulledAt(link linkOf, parent types.Hash, num, n uint64) (types.Hash, bool) {
	h, at := parent, num-1
	if len(p.last) > 0 && p.highest() == parent {
		if got, ok := p.at(n); ok {
			return got, true
		}
		h, at = p.last[0], p.to+1-uint64(len(p.last))
	}
	for steps := 0; at > n && steps <= chMaxWalk; steps++ {
		_, up, ok := link(h)
		if !ok {
			return types.Hash{}, false
		}
		h, at = up, at-1
	}
	return h, at == n
}

// compare compares the block h at height num with the commit c at height cNum, at the lower
// of the two heights. On a difference the blocks there are want and got; got is zero if a
// header is missing between.
func (p *pulledBlocks) compare(link linkOf, c types.Hash, cNum uint64, h, parent types.Hash, num uint64) (at uint64, want, got types.Hash, err error) {
	at = min(num, cNum)
	want, shown := p.commitAt(link, c, cNum, at)
	got, ok := h, true
	if num > cNum {
		got, ok = p.pulledAt(link, parent, num, at)
	}
	switch {
	case !ok:
		return at, want, types.Hash{}, fmt.Errorf("%w: the header at %d below the block %d is missing", consensus.ErrBesideCommit, at, num)
	case shown && got != want:
		return at, want, got, fmt.Errorf("%w: commit %s at %d, block %s at %d", consensus.ErrBesideCommit, c.Hex(), cNum, got.Hex(), at)
	}
	return at, want, got, nil
}

// noteCertified takes the blocks of a range whose last one is at or below a certified one, and
// that certificate.
func (p *pulledBlocks) noteCertified(hashes []types.Hash, anchor namedCert, cert *QuorumCertificate) {
	if len(hashes) == 0 {
		return
	}
	p.certified, p.top = make(map[types.Hash]struct{}, len(hashes)), hashes[len(hashes)-1]
	p.anchor, p.cert = anchor, cert
	for _, h := range hashes {
		p.certified[h] = struct{}{}
	}
}

// certifiedTop is the last block of the certified range that h is in, else zero.
func (p *pulledBlocks) certifiedTop(h types.Hash) (top types.Hash) {
	if _, ok := p.certified[h]; ok {
		top = p.top
	}
	return top
}

// sayOnce reports whether the difference is another one than the last one said.
func (p *pulledBlocks) sayOnce(commit, got types.Hash) bool {
	pair := [2]types.Hash{commit, got}
	fresh := p.said != pair
	p.said = pair
	return fresh
}

// takePulled reports, with a nil error, that the block may be executed.
func (e *ConsensusEngine) takePulled(hdr *block.Header) error {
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
	if markerIsDamaged(err) {
		// The block is compared with the known commits as without a marker. The next commit writes
		// a marker of zero bytes anew. One that names a block without a header here stays the floor
		// of the chain: no commit is carried out until that header comes (commit_conflict.go).
		if errors.Is(err, errCommittedHeadHeaderMissing) {
			e.sayMarkerWithoutHeader(marker)
		}
		markerNum, marker = 0, types.Hash{}
	} else if err != nil {
		return fmt.Errorf("%w: compare with the committed head: %w", consensus.ErrInternal, err)
	}
	var known waitingCommit
	for _, c := range e.openCommits(types.Hash{}, marker) {
		if n, _, ok := e.headerOrLink(c.hash); ok && n > max(markerNum, known.num) {
			known = c
			known.num = n
		}
	}
	if known.num != 0 {
		at, _, got, err := e.ch.pulled.compare(e.headerOrLink, known.hash, known.num, h, hdr.ParentHash, num)
		if err != nil {
			if got != (types.Hash{}) {
				e.pulledBeside(known, at, got, e.ch.pulled.certifiedTop(h))
			}
			return err
		}
	}
	e.ch.pulled.add(h, hdr.ParentHash, num)
	return nil
}

// sayMarkerWithoutHeader says what a marker without a header means, at most once in
// holdLogEvery. Caller must hold e.mu.
func (e *ConsensusEngine) sayMarkerWithoutHeader(marker types.Hash) {
	if time.Since(e.ch.markerSaid) < holdLogEvery {
		return
	}
	e.ch.markerSaid = time.Now()
	log.Error("hotstuff: the committed-head marker names a block without a header here: blocks are executed, but no commit is carried out until that header comes. "+
		"If it does not come, the marker is damaged: report it, and leave the data directory as it is. Do not change or delete the marker or the consensus record, and start nothing else with this key.",
		"marker", marker)
}

// pulledBeside records that the pulled chain has the block got at a height where the known
// commit c has another one. Which chain is the own one is not decided, so the record keeps
// c. The evidence has both certificates, that of the range too. Caller must hold e.mu.
func (e *ConsensusEngine) pulledBeside(c waitingCommit, at uint64, got, top types.Hash) {
	if e.ch.forked != (types.Hash{}) {
		return
	}
	if top == (types.Hash{}) {
		if e.ch.pulled.sayOnce(c.hash, got) {
			log.Warn("hotstuff: a block's chain is beside a known commit, it is not executed",
				"committedBlock", c.hash, "committedNumber", c.num, "number", at, "block", got)
		}
		return
	}
	log.Error("hotstuff: a pulled chain is beside a known commit, the pull ends",
		"committedBlock", c.hash, "committedNumber", c.num, "number", at, "pulledBlock", got,
		"executedFrom", e.ch.pulled.from, "executedTo", e.ch.pulled.to)
	e.ch.fork.said = fmt.Sprintf("source: a pulled chain beside a known commit\ncommit: block %s view %d number %d\n"+
		"pulled chain: block %s at number %d, on the way to block %s, which a verified CommitQC names or stands on",
		c.hash.Hex(), uint64(c.view), c.num, got.Hex(), at, top.Hex())
	other := namedCert{hash: top}
	if p := &e.ch.pulled; p.anchor.hash != (types.Hash{}) {
		other = p.anchor
		e.ch.fork.said += fmt.Sprintf("\ncertificate of the pulled chain: block %s view %d", other.hash.Hex(), uint64(other.view))
	}
	e.ch.fork.pair = [2]namedCert{{c.hash, c.view}, other}
	e.noteForkedCommit(c.hash, at, got, top)
}

// NoteCertifiedRange implements sync.CertifiedRangeTaker.
func (s *Service) NoteCertifiedRange(hashes []types.Hash, anchor types.Hash) {
	ce := s.consensusEngine()
	if ce == nil || len(hashes) == 0 || !ce.isProfile1() {
		return
	}
	by, cert := namedCert{hash: anchor}, s.anchorCerts.get(anchor)
	if cert != nil {
		by.view = cert.View
	}
	ce.mu.Lock()
	defer ce.mu.Unlock()
	ce.ch.pulled.noteCertified(hashes, by, cert)
}

// MayExecuteBlock is the chain's execute gate: nil lets the block through.
func (s *Service) MayExecuteBlock(header block.IHeader) error {
	hdr, ok := header.(*block.Header)
	ce := s.consensusEngine()
	if !ok || hdr == nil || ce == nil || !ce.isProfile1() {
		return nil
	}
	var err error
	if !s.safetyHalted.Load() {
		err = ce.takePulled(hdr)
	}
	if s.safetyHalted.Load() { // also since the block was compared
		return consensus.ErrMemberHalted
	}
	return err
}

// maxAnchorCerts bounds the certificates kept for the ranges to come.
const maxAnchorCerts = 64

// anchorCerts are the last verified CommitQCs that the sync importer had checked, by block. The
// one of a range that is beside a known commit is evidence.
type anchorCerts struct {
	mu    sync.Mutex
	certs []QuorumCertificate
}

func (a *anchorCerts) note(qc *QuorumCertificate) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.certs = slices.DeleteFunc(a.certs, func(c QuorumCertificate) bool { return c.BlockHash == qc.BlockHash })
	if len(a.certs) >= maxAnchorCerts {
		a.certs = slices.Delete(a.certs, 0, 1)
	}
	a.certs = append(a.certs, qc.Clone())
}

func (a *anchorCerts) get(h types.Hash) *QuorumCertificate {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.certs, func(c QuorumCertificate) bool { return c.BlockHash == h })
	if i < 0 {
		return nil
	}
	c := a.certs[i].Clone()
	return &c
}
