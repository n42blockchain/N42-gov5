// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile-1 view-timer anchor (amendment AM46, slot-anchored view timer):
// the first timer of a view entered by QC or TC starts at the slot the
// leader of that view proposes in, not at the member's entry time.

package params

import "math/bits"

// Profile1AnchorGuardMs returns AM46's follower guard
// delta = min(1000, floor(I/4)) in milliseconds.
func Profile1AnchorGuardMs(intervalMs uint64) uint64 {
	return min(1000, intervalMs/4)
}

// Profile1ViewAnchorMs returns the AM46 anchor of a view entered at entryMs
// (unix ms) whose highQC certifies a block stamped parentTime (seconds; 0
// when the member does not hold that header), on the grid of genesis time
// genesis (seconds) and interval intervalMs:
//
//	sP     = floor((P - G) * 1000 / I)  if I % 1000 == 0
//	       = ceil((P - G) * 1000 / I)   otherwise (AM27a)
//	       = 0                          if P <= G
//	delta  = min(1000, floor(I / 4))
//	s      = max(sP + 1, ceil((entry + delta - G*1000) / I))
//	         (only sP + 1 when entry + delta <= G*1000)
//	anchor = min(G*1000 + s*I, entry + I)
//
// so entry <= anchor <= entry + I. intervalMs = 0 gives entry (the AM45
// timer). The arithmetic is exact and saturates at the uint64 maximum; the
// entry + I cap bounds any saturated intermediate.
func Profile1ViewAnchorMs(genesis, intervalMs, parentTime, entryMs uint64) uint64 {
	if intervalMs == 0 {
		return entryMs
	}
	return min(profile1UncappedAnchorMs(genesis, intervalMs, parentTime, entryMs), satAdd(entryMs, intervalMs))
}

// profile1ParentSlotAM46 is AM46's sP: the slot of a parent stamped
// parentTime, derived from the timestamp only (floor on a whole-second
// grid, ceil otherwise, 0 at or before genesis). intervalMs > 0.
func profile1ParentSlotAM46(genesis, intervalMs, parentTime uint64) uint64 {
	if parentTime <= genesis {
		return 0
	}
	hi, lo := bits.Mul64(parentTime-genesis, 1000)
	if hi >= intervalMs {
		return ^uint64(0) // quotient above 2^64: saturate
	}
	q, r := bits.Div64(hi, lo, intervalMs)
	if r != 0 && intervalMs%1000 != 0 {
		q = satAdd(q, 1) // ceil (AM27a)
	}
	return q
}

// profile1UncappedAnchorMs is G*1000 + s*I before the entry + I cap.
// intervalMs > 0.
func profile1UncappedAnchorMs(genesis, intervalMs, parentTime, entryMs uint64) uint64 {
	s := satAdd(profile1ParentSlotAM46(genesis, intervalMs, parentTime), 1)
	gMs := satMulU64(genesis, 1000)
	if e := satAdd(entryMs, Profile1AnchorGuardMs(intervalMs)); e > gMs {
		d := e - gMs
		sNow := d / intervalMs
		if d%intervalMs != 0 {
			sNow++
		}
		s = max(s, sNow)
	}
	return satAdd(gMs, satMulU64(s, intervalMs))
}

func satMulU64(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return ^uint64(0)
	}
	return lo
}
