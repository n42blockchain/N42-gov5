// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The signing latch of the disk guard: a member whose disk runs low signs
// nothing more before it stops. It is held in memory only, so that no later
// start obeys it, and setting it takes no lock and asks no disk.

package hotstuff

import "errors"

// ErrDiskSpaceLatched is what every signature returns once the latch is set.
var ErrDiskSpaceLatched = errors.New("hotstuff: nothing is signed, the disk of this node is low")

// LatchDiskSpace stops all signing of this member until the process ends.
func (h *HotStuff) LatchDiskSpace() { h.diskLow.Store(true) }

// DiskSpaceLatched reports whether LatchDiskSpace was called.
func (h *HotStuff) DiskSpaceLatched() bool { return h.diskLow.Load() }

// HasSigningKey reports whether this node holds a consensus key.
func (h *HotStuff) HasSigningKey() bool {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.secretKey != nil
}

func (e *ConsensusEngine) diskLatched() bool { return e.diskLow != nil && e.diskLow.Load() }

// EvidenceUnwritten reports whether this member holds evidence of a halt that
// is not on disk yet. It takes no lock and asks no disk.
func (s *Service) EvidenceUnwritten() bool {
	if s.haltRecording.Load() > 0 || s.kindsUnwritten.Load() > 0 {
		return true
	}
	r := s.haltUnwritten.Load()
	return r != nil && r != s.haltOnDisk.Load()
}
