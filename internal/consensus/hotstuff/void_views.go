// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The void views of a chain (--consensus.void-views, profile 1): one range
// (L, F] of views in which the chain has no certificate and no block. L is the
// view of the CommitQC on the head H that the chain goes on from, F the vote
// floor of its members. A certificate, a vote or a block of a view in the range is
// refused by whatever road it comes, without a halt and at no charge to the
// peer. Timeouts, NewViews and TCs of these views stay valid as long as their high
// QC is at or below L: the members walk through the range by them. Outside the
// range nothing changes.

package hotstuff

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
)

var (
	// ErrVoidView: a certificate, a vote or a block of a void view. It says nothing
	// against the peer that sent it, and the block is not marked bad.
	ErrVoidView = consensus.ErrVoidView
	// ErrVoidViews: the setting does not fit this start.
	ErrVoidViews = errors.New("consensus.void-views refused")
)

var metricVoidRefused = promauto.NewCounter(prometheus.CounterOpts{
	Name: "n42_hotstuff_void_views_refused_total",
	Help: "Certificates, votes and blocks refused because their view is one of the chain's void views.",
})

const voidWarnEvery = time.Minute

// VoidViews is the range (Low, High] behind the head Number, Hash.
type VoidViews struct {
	Number    uint64
	Hash      types.Hash
	Low, High ViewNumber
}

// ParseVoidViews reads <H number>:<H hash>:<L>:<F>, the numbers in decimal and the
// full 0x hash.
func ParseVoidViews(s string) (VoidViews, error) {
	bad := func(why string) (VoidViews, error) {
		return VoidViews{}, fmt.Errorf("%w: %q: %s; want <head number>:<head hash>:<view of the head's CommitQC>:<vote floor>", ErrVoidViews, s, why)
	}
	parts := strings.Split(s, ":")
	if len(parts) != 4 {
		return bad("not four values")
	}
	var v VoidViews
	for i, to := range map[int]*uint64{0: &v.Number, 2: &v.Low, 3: &v.High} {
		n, err := strconv.ParseUint(parts[i], 10, 64)
		if err != nil || strconv.FormatUint(n, 10) != parts[i] {
			return bad(fmt.Sprintf("%q is not a plain decimal number", parts[i]))
		}
		*to = n
	}
	digits, prefixed := strings.CutPrefix(parts[1], "0x")
	b, err := hex.DecodeString(digits)
	if !prefixed || err != nil || len(b) != types.HashLength {
		return bad("the hash is not 0x and 64 hex digits")
	}
	v.Hash = types.BytesToHash(b)
	return v, v.check()
}

func (v VoidViews) check() error {
	switch {
	case v.Number == 0 || v.Hash == (types.Hash{}) || v.Low == 0:
		return fmt.Errorf("%w: the head's number, hash and view must not be zero", ErrVoidViews)
	case v.High <= v.Low || !certViewValid(v.High):
		return fmt.Errorf("%w: the vote floor %d is not above the head's view %d", ErrVoidViews, v.High, v.Low)
	}
	return nil
}

// String is the setting as ParseVoidViews reads it.
func (v VoidViews) String() string {
	return fmt.Sprintf("%d:%#x:%d:%d", v.Number, v.Hash[:], v.Low, v.High)
}

// Has reports whether view is void.
func (v VoidViews) Has(view ViewNumber) bool { return view > v.Low && view <= v.High }

// voidGuard refuses by the range of this node. A nil guard refuses nothing.
type voidGuard struct {
	VoidViews
	// headSeen: Low was compared with a verified CommitQC on the head.
	headSeen atomic.Bool
	wrong    atomic.Pointer[error]
	onWrong  func(error)

	mu     sync.Mutex
	since  uint64 // refused since the last line
	warned time.Time
}

// voidError is an ErrVoidView with the view of what was refused.
type voidError struct {
	what string
	view ViewNumber
}

func (e voidError) Error() string {
	return fmt.Sprintf("%v: %s of view %d", ErrVoidView, e.what, e.view)
}
func (e voidError) Unwrap() error { return ErrVoidView }

func voidErr(what string, view ViewNumber) error { return voidError{what, view} }

func (g *voidGuard) qc(what string, qc *QuorumCertificate) error {
	if g == nil || qc == nil || !g.Has(qc.View) {
		return nil
	}
	return voidErr(what, qc.View)
}

func (g *voidGuard) tc(what string, tc *TimeoutCertificate) error {
	if g == nil || tc == nil {
		return nil
	}
	return g.qc(what+" with a high QC", &tc.HighQC)
}

// report refuses a view report as a whole by the certificate it carries.
func (g *voidGuard) report(rep *VerifiedViewReport) error {
	if g == nil || rep == nil {
		return nil
	}
	return g.cert(fmt.Sprintf("member %d", rep.Member), rep.QC, rep.TC)
}

// cert refuses an answer from a peer that brings qc or tc.
func (g *voidGuard) cert(from string, qc *QuorumCertificate, tc *TimeoutCertificate) error {
	err := g.qc("QC in an answer", qc)
	if err == nil {
		err = g.tc("TC in an answer", tc)
	}
	g.note(err, from)
	return err
}

// message refuses msg as a whole when it, or a certificate it carries, is of a void
// view.
func (g *voidGuard) message(msg *ConsensusMsg) error {
	if g == nil || msg == nil {
		return nil
	}
	of := func(what string, view ViewNumber, errs ...error) error {
		if g.Has(view) {
			return voidErr(what, view)
		}
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
		return nil
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		return of("proposal", p.View, g.qc("justify QC", &p.JustifyQC), g.qc("PrepareQC", p.PrepareQC))
	case *Vote:
		return of("vote", p.View, g.tc("vote's TC", p.HighTC))
	case *CommitVote:
		return of("commit vote", p.View, g.tc("commit vote's TC", p.HighTC))
	case *PrepareQCMsg:
		return of("PrepareQC", p.View, g.qc("PrepareQC", &p.QC))
	case *Decide:
		return of("CommitQC", p.View, g.qc("CommitQC", &p.CommitQC))
	case *TimeoutMessage:
		return of("", 0, g.qc("Timeout's high QC", &p.HighQC), g.tc("Timeout's TC", p.HighTC))
	case *NewViewMsg:
		return of("", 0, g.tc("NewView's TC", &p.TimeoutCert))
	}
	return nil
}

// A direct child identifies the head even when sync or a snapshot starts above it.
func (v *VoidViews) wrongParent(h *block.Header) bool {
	return h.Number != nil && h.Number.IsUint64() && h.Number.Uint64() > v.Number &&
		h.Number.Uint64()-1 == v.Number && h.ParentHash != v.Hash
}

// header refuses another head or its direct child, and above it a block of a void
// view and one with a certificate of a void view in it. Up to the head there are no
// blocks of void views, unless Low is wrong: checkProfile1QC finds that out.
func (g *voidGuard) header(h block.IHeader) error {
	hdr, ok := h.(*block.Header)
	if g == nil || !ok || hdr == nil {
		return nil
	}
	if g.wrongParent(hdr) {
		return voidErr("block with another head as parent", profile1HeaderView(hdr))
	}
	upToHead := g.upToHead(hdr)
	if upToHead && hdr.Number.Uint64() == g.Number {
		if hash := block.CopyHeader(hdr).Hash(); hash != g.Hash {
			return voidErr(fmt.Sprintf("another block %x at the height %d of the head", hash[:4], g.Number), profile1HeaderView(hdr))
		}
	}
	view, qc, _, err := decodeProfile1Extra(hdr.Extra)
	if err != nil {
		return nil // for the checks of the header
	}
	if upToHead {
		return nil
	}
	if g.Has(view) {
		return voidErr("block", view)
	}
	if g.unseenHead(qc) {
		return nil // checkProfile1QC compares it with Low
	}
	return g.qc("certificate in a header", qc)
}

func (g *voidGuard) upToHead(hdr *block.Header) bool {
	return g != nil && hdr.Number != nil && hdr.Number.IsUint64() && hdr.Number.Uint64() <= g.Number
}

// unseenHead reports whether qc names the head while Low was not compared yet: such a
// certificate goes on to where it is verified, so that a wrong Low is found.
func (g *voidGuard) unseenHead(qc *QuorumCertificate) bool {
	return g != nil && qc != nil && qc.BlockHash == g.Hash && !g.headSeen.Load()
}

// noteHead compares Low with the first verified CommitQC on the head. The caller
// asks before the range itself is applied, as a wrong Low moves its border.
func (g *voidGuard) noteHead(qc *QuorumCertificate, verified func() bool) {
	if g == nil || qc == nil || qc.BlockHash != g.Hash || g.headSeen.Load() || !verified() || g.headSeen.Swap(true) {
		return
	}
	if qc.View == g.Low {
		log.Info("hotstuff: void views: the CommitQC on the head is of the view that the setting names", "number", g.Number, "view", g.Low)
		return
	}
	g.stop(fmt.Errorf("%w: the CommitQC on block %d %#x is of view %d, the setting says %d", ErrVoidViews, g.Number, g.Hash[:], qc.View, g.Low))
}

// noteBelowHead takes a verified CommitQC on a block below the head. The head was
// committed later, so Low can't be below its view.
func (g *voidGuard) noteBelowHead(number uint64, qc *QuorumCertificate) {
	if g == nil || number >= g.Number || !g.Has(qc.View) || g.headSeen.Swap(true) {
		return
	}
	g.stop(fmt.Errorf("%w: block %d below the head %d has a CommitQC of view %d, the setting says %d for the head", ErrVoidViews, number, g.Number, qc.View, g.Low))
}

func (g *voidGuard) stop(err error) {
	g.wrong.Store(&err)
	log.Error("hotstuff: STOP: --consensus.void-views does not fit this chain. Make a new data directory and give the right values", "err", err)
	if g.onWrong != nil {
		go g.onWrong(err)
	}
}

// note counts a refusal and says it at most once a minute.
func (g *voidGuard) note(err error, from string) {
	if g == nil || err == nil {
		return
	}
	metricVoidRefused.Inc()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.since++
	if now := time.Now(); now.Sub(g.warned) >= voidWarnEvery {
		var last voidError
		errors.As(err, &last)
		log.Warn(fmt.Sprintf("void views: refused %d certificates or blocks of views %d to %d, the last of view %d from %s",
			g.since, g.Low+1, g.High, last.view, from), "last", err)
		g.since, g.warned = 0, now
	}
}

// SetVoidViews puts the range in force for this node. Call it before anything is taken
// from the network. headSeen: Low was checked. onWrong is called once if Low turns out
// wrong later.
func (h *HotStuff) SetVoidViews(v VoidViews, headSeen bool, onWrong func(error)) {
	g := &voidGuard{VoidViews: v, onWrong: onWrong}
	g.headSeen.Store(headSeen)
	h.voids.Store(g)
	if e := h.Engine(); e != nil {
		e.voids.Store(g)
	}
}

// RefusesHeader reports why no block with this header is taken from anybody, stored,
// executed or passed on; nil without void views.
func (h *HotStuff) RefusesHeader(hdr block.IHeader) error {
	g := h.voids.Load()
	err := g.header(hdr)
	g.note(err, "a peer with blocks")
	return err
}

// raiseFloorOverVoid makes high the least vote floor: a floor in force is raised to
// it, and one that is still to come will be.
func (e *ConsensusEngine) raiseFloorOverVoid(high ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.floorPending {
		e.leastFloor = max(e.leastFloor, high)
		return
	}
	e.voteFloor = max(e.voteFloor, high)
}
