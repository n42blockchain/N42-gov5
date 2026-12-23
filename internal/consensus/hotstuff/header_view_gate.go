// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"github.com/n42blockchain/N42/common/block"
)

// unaskedViewWindow is W of rule 5e (iii): how far above the view this member
// is in, or can enter by the QC in the header, a block may be that arrives
// without a request.
const unaskedViewWindow = 50

// HeaderView implements sync.HeaderViewGate: only profile-1 headers carry a
// view that is bounded.
func (s *Service) HeaderView(h block.IHeader) (uint64, bool) {
	if ce := s.engine.Engine(); ce == nil || !ce.profile1() {
		return 0, false
	}
	return catchUpHeaderView(h)
}

// UnaskedViewLimit implements sync.HeaderViewGate. The QC in the header is
// verified only when the block is above the window of the own view.
func (s *Service) UnaskedViewLimit(h block.IHeader) uint64 {
	ce := s.engine.Engine()
	if ce == nil || !ce.profile1() {
		return ^uint64(0)
	}
	limit := satAdd(uint64(ce.CurrentView()), unaskedViewWindow)
	hdr, ok := h.(*block.Header)
	if !ok || hdr == nil {
		return limit
	}
	view, qc, _, err := decodeProfile1Extra(hdr.Extra)
	if err != nil || uint64(view) <= limit || qc == nil || qc.View == 0 {
		return limit
	}
	if byQC := satAdd(uint64(qc.View), 1+unaskedViewWindow); byQC > limit && ce.verifyQCAnyDomainWithSet(qc, ce.p1Set) == nil {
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
