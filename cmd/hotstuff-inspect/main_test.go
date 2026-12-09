package main

import (
	"testing"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
)

func TestMaxView(t *testing.T) {
	cases := []struct {
		name string
		set  func(*hotstuff.ConsensusState)
	}{
		{"View", func(s *hotstuff.ConsensusState) { s.View = 99 }},
		{"LastVotedView", func(s *hotstuff.ConsensusState) { s.LastVotedView = 99 }},
		{"LastCommitVotedView", func(s *hotstuff.ConsensusState) { s.LastCommitVotedView = 99 }},
		{"HighestTimeoutView", func(s *hotstuff.ConsensusState) { s.HighestTimeoutView = 99 }},
		{"SealReservedView", func(s *hotstuff.ConsensusState) { s.SealReservedView = 99 }},
		{"LockedQC", func(s *hotstuff.ConsensusState) { s.LockedQC.View = 99 }},
		{"LastCommittedQC", func(s *hotstuff.ConsensusState) { s.LastCommittedQC.View = 99 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &hotstuff.ConsensusState{
				View: 1, LastVotedView: 2, LastCommitVotedView: 3, HighestTimeoutView: 4,
				SealReservedView: 5,
			}
			s.LockedQC.View = 6
			s.LastCommittedQC.View = 7
			c.set(s)
			if got := maxView(s); got != 99 {
				t.Fatalf("maxView = %d, want 99", got)
			}
		})
	}
	if got := maxView(&hotstuff.ConsensusState{}); got != 0 {
		t.Fatalf("all zero: maxView = %d, want 0", got)
	}
}
