// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Tree-specific glue for the liveness harness (zz_liveness_*_test.go).

package hotstuff

import (
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// ltSetRestoreSink wires the restore failure sink, as rsNet does.
func ltSetRestoreSink(e *ConsensusEngine, s *Service) {
	e.SetRestoreFailureSink(s.restoreFailureSink)
}

// ltProcess hands one inbound message to the service's ingress, as the
// gossip loop does after a topic-validator-decoded message (service.go
// subscribeMessages -> processConsensusMsg).
func ltProcess(s *Service, msg *ConsensusMsg, from peer.ID) {
	_ = s.processConsensusMsg(msg, from, time.Time{}, time.Time{}, "gossip")
}

// ltHotStuff wraps an engine as the service's HotStuff (rsNet style); p1
// gives it a profile-1 chain config (Service.durableCommitVote reads it).
func ltHotStuff(e *ConsensusEngine, dir string, p1 bool) *HotStuff {
	h := &HotStuff{engine: e, dataDir: dir}
	if p1 {
		h.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1}
	}
	return h
}

// ltNoteHeader records a checked header's view (and parent, where this tree
// tracks it), the engine step VoteGateHeaderCheck and the seal path take.
func ltNoteHeader(e *ConsensusEngine, h types.Hash, v ViewNumber, parent types.Hash) {
	e.noteProfile1Header(h, v, parent)
}
