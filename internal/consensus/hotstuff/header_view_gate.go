// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"math"

	"github.com/n42blockchain/N42/common/block"
)

// unaskedViewWindow is W of rule 5e (iii): how far above the view this member
// is in, or can enter by the QC in the header, a block may be that arrives
// without a request.
const unaskedViewWindow = 50

// staleViewWindow is how far below the highest known commit the header view of a
// block may be that is passed on from the topic: two tenures of 8 views. A block
// proposed again keeps its header view, within its tenure.
const staleViewWindow = 16

// HeaderView implements sync.HeaderViewGate: only profile-1 headers carry a
// view that is bounded. One without a readable view, or with view 0, belongs
// to no block a member may store: the genesis is not fetched.
func (s *Service) HeaderView(h block.IHeader) (uint64, bool) {
	if ce := s.engine.Engine(); ce == nil || !ce.profile1() {
		return 0, false
	}
	return profile1HeaderView(h), true
}

// UnaskedViewLimit implements sync.HeaderViewGate. The QC in the header is
// verified only when it decides, and only as a header may carry it: a CommitQC
// of a view below the header's.
func (s *Service) UnaskedViewLimit(h block.IHeader) uint64 {
	ce := s.engine.Engine()
	if ce == nil || !ce.profile1() {
		return math.MaxUint64
	}
	return unaskedViewLimit(ce.viewHint.Load(), h, func(qc *QuorumCertificate) bool {
		return ce.verifyCommitQCWithSet(qc, ce.p1Set) == nil
	})
}

// GossipViewWindow implements sync's gate of the block topic: the lowest header
// view passed on, counted from the highest commit, the highest one without a look
// at the certificate in h, and the highest one if that certificate is right. It
// checks no signature and takes no lock of the engine.
func (s *Service) GossipViewWindow(h block.IHeader) (low, sure, high uint64) {
	ce := s.engine.Engine()
	if ce == nil || !ce.profile1() {
		return 0, math.MaxUint64, math.MaxUint64
	}
	current := ce.viewHint.Load()
	return staleViewLimit(ce.committedHint.Load()), satAdd(current, unaskedViewWindow), unaskedViewLimit(current, h, anyQC)
}

func anyQC(*QuorumCertificate) bool { return true }

// staleViewLimit is the lowest header view that is passed on when the highest
// known commit is of view committed.
func staleViewLimit(committed ViewNumber) uint64 {
	if committed <= staleViewWindow {
		return 0
	}
	return committed - staleViewWindow
}

// profile1HeaderView is the view of a profile-1 header, math.MaxUint64 when it
// has none that can be read or it is 0.
func profile1HeaderView(h block.IHeader) uint64 {
	hdr, ok := h.(*block.Header)
	if !ok || hdr == nil {
		return math.MaxUint64
	}
	if view, _, _, err := decodeProfile1Extra(hdr.Extra); err == nil && view > 0 {
		return view
	}
	return math.MaxUint64
}

// unaskedViewLimit is the highest header view with which h may be stored when
// nobody asked for it: current plus the window, or the window above the QC in
// the header. verify is called only when that QC decides.
func unaskedViewLimit(current ViewNumber, h block.IHeader, verify func(*QuorumCertificate) bool) uint64 {
	limit := satAdd(current, unaskedViewWindow)
	hdr, ok := h.(*block.Header)
	if !ok || hdr == nil {
		return limit
	}
	view, qc, _, err := decodeProfile1Extra(hdr.Extra)
	if err != nil || view <= limit || qc == nil || qc.View == 0 || qc.View >= view {
		return limit
	}
	if byQC := satAdd(qc.View, 1+unaskedViewWindow); view <= byQC && verify(qc) {
		return byQC
	}
	return limit
}

func satAdd(a, b uint64) uint64 {
	if a > ^uint64(0)-b {
		return ^uint64(0)
	}
	return a + b
}
