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

// HeaderView implements sync.HeaderViewGate: only profile-1 headers carry a
// view that is bounded. One without a readable view, or with view 0, belongs
// to no block a member may store: the genesis is not fetched.
func (s *Service) HeaderView(h block.IHeader) (uint64, bool) {
	if ce := s.engine.Engine(); ce == nil || !ce.profile1() {
		return 0, false
	}
	hdr, ok := h.(*block.Header)
	if !ok || hdr == nil {
		return math.MaxUint64, true
	}
	if view, _, _, err := decodeProfile1Extra(hdr.Extra); err == nil && view > 0 {
		return uint64(view), true
	}
	return math.MaxUint64, true
}

// UnaskedViewLimit implements sync.HeaderViewGate. The QC in the header is
// verified only when it decides, and only as a header may carry it: a CommitQC
// of a view below the header's.
func (s *Service) UnaskedViewLimit(h block.IHeader) uint64 {
	ce := s.engine.Engine()
	if ce == nil || !ce.profile1() {
		return math.MaxUint64
	}
	limit := satAdd(uint64(ce.CurrentView()), unaskedViewWindow)
	hdr, ok := h.(*block.Header)
	if !ok || hdr == nil {
		return limit
	}
	view, qc, _, err := decodeProfile1Extra(hdr.Extra)
	if err != nil || uint64(view) <= limit || qc == nil || qc.View == 0 || qc.View >= view {
		return limit
	}
	if byQC := satAdd(uint64(qc.View), 1+unaskedViewWindow); uint64(view) <= byQC && ce.verifyCommitQCWithSet(qc, ce.p1Set) == nil {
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
